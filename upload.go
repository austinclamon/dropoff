package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const chunkSize = 16 << 20 // stays well under Cloudflare's 100 MB request limit

const (
	msgWrongPassword   = "That password isn't correct. Please check it and try again."
	msgTooManyAttempts = "Too many attempts. Please wait a few minutes and try again."
	msgStorageFull     = "We can't accept uploads right now. Please try again later."
	msgTurnstile       = "We couldn't verify your browser. Please refresh the page and try again."
	msgGeneric         = "Something went wrong. Please try again."
	msgNoFiles         = "Please choose at least one file."
	msgUploadGone      = "This upload is no longer available. Please start again."
	msgIncomplete      = "Some files didn't finish uploading. Please try again."
	msgTooManyOpen     = "You have too many uploads in progress. Please finish or cancel one, then try again."
)

// maxPathBytes keeps folder paths well inside Linux's 4,096-byte limit.
const maxPathBytes = 1024

func msgPathTooLong(p string) string {
	return fmt.Sprintf("The folders around %q are nested too deeply. Please zip the folder or move the files up a few levels.", path.Base(p))
}

func msgTooLarge(size, max int64) string {
	return fmt.Sprintf("This upload is %s. The limit is %s per upload.", formatSize(size), formatSize(max))
}

func msgTooManyFiles(n, max int) string {
	return fmt.Sprintf("This upload has %s files. The limit is %s per upload. Please zip the folder or split it into smaller uploads.",
		formatCount(n), formatCount(max))
}

var uploadIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{24}$`)

// uploadSession is saved as .upload.json so uploads survive a restart. The
// file list itself is in .upload.idx (see uploadlist.go), so this file stays
// small however many files there are.
type uploadSession struct {
	ID            string    `json:"id"`
	ShareID       string    `json:"share_id"`
	Created       time.Time `json:"created"`
	ExpirySeconds int64     `json:"expiry_seconds"`
	DownloadLimit int       `json:"download_limit"`
	TotalSize     int64     `json:"total_size"`
	FileCount     int       `json:"file_count"`
	Uploader      Uploader  `json:"uploader"`
	// Files is only filled while an upload starts; it's saved in the index.
	Files []sessionEntry `json:"-"`
}

type sessionEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

func (u *uploadSession) totalSize() int64 { return u.TotalSize }

// readSession reads an upload's .upload.json.
func readSession(dir string) (*uploadSession, error) {
	b, err := os.ReadFile(filepath.Join(dir, sessionFile))
	if err != nil {
		return nil, err
	}
	var sess uploadSession
	if err := json.Unmarshal(b, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

// ownUploadFile reports whether p is one of Dropoff's own files in an upload
// folder (the details file, the list, or their temp files), not uploaded data.
func ownUploadFile(dir, p string) bool {
	return filepath.Dir(p) == dir && reservedTop(filepath.Base(p))
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSONResponse(w, status, map[string]string{"error": msg})
}

func writeJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ---- Password checks ----

func (s *Server) passwordOK(given string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(s.cfg.UploadPassword)) == 1
}

// checkPassword applies the rate limit and reports whether to continue.
func (s *Server) checkPassword(w http.ResponseWriter, ip, given string) bool {
	if s.cfg.UploadPassword == "" {
		return true
	}
	if !s.pwLimiter.Allow(ip) {
		writeJSONResponse(w, http.StatusTooManyRequests, map[string]any{"error": msgTooManyAttempts, "password": true})
		return false
	}
	if !s.passwordOK(given) {
		s.pwLimiter.Fail(ip)
		slog.Warn("wrong upload password", "ip", ip)
		writeError(w, http.StatusUnauthorized, msgWrongPassword)
		return false
	}
	return true
}

func (s *Server) handlePasswordCheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, msgGeneric)
		return
	}
	if s.checkPassword(w, clientIP(r, s.cfg.TrustedProxy), req.Password) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// rateLimiter counts failures per key within a time window.
type rateLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
	now    func() time.Time
}

func newRateLimiter(max int, window time.Duration, now func() time.Time) *rateLimiter {
	return &rateLimiter{max: max, window: window, hits: map[string][]time.Time{}, now: now}
}

func (l *rateLimiter) recent(key string) []time.Time {
	cutoff := l.now().Add(-l.window)
	kept := slices.DeleteFunc(l.hits[key], func(t time.Time) bool { return t.Before(cutoff) })
	if len(kept) == 0 {
		delete(l.hits, key)
	} else {
		l.hits[key] = kept
	}
	return kept
}

func (l *rateLimiter) prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key := range l.hits {
		l.recent(key)
	}
}

func (l *rateLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key)) < l.max
}

func (l *rateLimiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits[key] = append(l.recent(key), l.now())
}

// ---- Turnstile ----

func (s *Server) verifyTurnstile(ctx context.Context, token, ip string) bool {
	if token == "" {
		return false
	}
	form := url.Values{"secret": {s.cfg.TurnstileSecretKey}, "response": {token}, "remoteip": {ip}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.turnstileURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		slog.Error("turnstile check failed", "err", err)
		return false
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false
	}
	return out.Success
}

// ---- Space checks ----

type spaceCheck struct {
	declined bool
	used     int64 // stored + reserved by uploads in progress
	limit    int64 // MAX_TOTAL_SIZE, or the disk size we could use when the disk is the limit
	diskFull bool
}

const (
	// Uploads idle this long stop reserving their full size.
	reservationIdle = time.Hour
	maxOpenPerIP    = 5
)

type incomingStats struct {
	reserved int64          // active uploads: their declared size; idle ones: what they wrote
	pending  int64          // bytes active uploads still have to send
	openByIP map[string]int // active uploads per IP
}

// incomingTotals adds up uploads in progress.
func (s *Server) incomingTotals() incomingStats {
	st := incomingStats{openByIP: map[string]int{}}
	base := filepath.Join(s.store.dir, incomingDir)
	entries, _ := os.ReadDir(base)
	now := s.now()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(base, e.Name())
		sess, err := readSession(dir)
		if err != nil {
			continue
		}
		declared := sess.totalSize()
		written, latest := sessionUsage(dir)
		if now.Sub(latest) > reservationIdle {
			st.reserved += written
			continue
		}
		st.reserved += declared
		st.pending += max(declared-written, 0)
		st.openByIP[sess.Uploader.IP]++
	}
	return st
}

// sessionUsage returns the bytes an upload has written and when it last changed.
func sessionUsage(dir string) (written int64, latest time.Time) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := d.Info(); err == nil {
			if info.ModTime().After(latest) {
				latest = info.ModTime()
			}
			if d.Type().IsRegular() && !ownUploadFile(dir, p) {
				written += info.Size()
			}
		}
		return nil
	})
	return written, latest
}

// reserveAgain rechecks space when an idle upload resumes. file is the file
// about to be written, or "" for a pack.
func (s *Server) reserveAgain(sess *uploadSession, file string) bool {
	dir := s.sessionDir(sess.ID)
	for _, p := range []string{file, filepath.Join(dir, sessionFile)} {
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && s.now().Sub(info.ModTime()) <= reservationIdle {
			return true
		}
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	written, latest := sessionUsage(dir)
	if s.now().Sub(latest) > reservationIdle && s.checkSpace(max(sess.totalSize()-written, 0)).declined {
		return false
	}
	// Marks the upload active, so the next request takes the quick check above.
	now := s.now()
	os.Chtimes(filepath.Join(dir, sessionFile), now, now)
	return true
}

// checkSpace must be called with s.store.mu held.
func (s *Server) checkSpace(size int64) spaceCheck {
	return s.checkSpaceWith(s.incomingTotals(), size)
}

func (s *Server) checkSpaceWith(in incomingStats, size int64) spaceCheck {
	stored := s.store.storedBytes()
	reserved, pending := in.reserved, in.pending
	c := spaceCheck{used: stored + reserved, limit: s.cfg.MaxTotalSize}
	if s.cfg.MaxTotalSize > 0 && stored+reserved+size > s.cfg.MaxTotalSize {
		c.declined = true
		return c
	}
	if free, err := diskFree(s.store.dir); err == nil && free < pending+size {
		c.declined, c.diskFull = true, true
		if c.limit == 0 {
			c.limit = c.used + free - pending
		}
	}
	return c
}

// ---- Upload API ----

type startRequest struct {
	Password      string `json:"password"`
	Turnstile     string `json:"turnstile"`
	Expiry        string `json:"expiry"`
	DownloadLimit int    `json:"downloadLimit"`
	Files         []struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	} `json:"files"`
}

type startFile struct {
	Index int    `json:"index"` // position in the request's file list
	Path  string `json:"path"`
	Size  int64  `json:"size"`
}

func (s *Server) handleStartUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	var req startRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, msgGeneric)
		return
	}
	ip := clientIP(r, s.cfg.TrustedProxy)

	// 1. Turnstile, checked once per upload.
	if s.cfg.TurnstileEnabled() && !s.verifyTurnstile(r.Context(), req.Turnstile, ip) {
		writeError(w, http.StatusForbidden, msgTurnstile)
		return
	}
	// 2. Upload password.
	if !s.checkPassword(w, ip, req.Password) {
		return
	}
	if !s.cfg.PublicLinks {
		req.DownloadLimit = s.cfg.DefaultDownloadLimit // the uploader doesn't choose: nobody but the team gets the link
	}
	// 3. Expiry and download limit must be offered choices.
	expiry, err := parseDuration(req.Expiry)
	if err != nil || !slices.Contains(s.cfg.ExpiryOptions, expiry) ||
		!slices.Contains(s.cfg.DownloadLimitOptions, req.DownloadLimit) {
		writeError(w, http.StatusBadRequest, msgGeneric)
		return
	}
	// 4. File count and total size.
	if len(req.Files) == 0 {
		writeError(w, http.StatusBadRequest, msgNoFiles)
		return
	}
	if s.cfg.MaxFilesPerUpload > 0 && len(req.Files) > s.cfg.MaxFilesPerUpload {
		writeError(w, http.StatusRequestEntityTooLarge, msgTooManyFiles(len(req.Files), s.cfg.MaxFilesPerUpload))
		return
	}
	var total int64
	for _, f := range req.Files {
		if f.Size < 0 {
			writeError(w, http.StatusBadRequest, msgGeneric)
			return
		}
		total = min(total+min(f.Size, 1<<60), 1<<61) // no overflow, whatever the browser sends
	}
	if total > s.cfg.MaxUploadSize {
		writeError(w, http.StatusRequestEntityTooLarge, msgTooLarge(total, s.cfg.MaxUploadSize))
		return
	}
	// 5. Clean paths and rename duplicates.
	raw := make([]string, len(req.Files))
	for i, f := range req.Files {
		raw[i] = f.Path
	}
	clean := UniquePaths(raw)
	sess := &uploadSession{
		ID:            randomID(24),
		ShareID:       randomID(12),
		Created:       s.now(),
		ExpirySeconds: int64(expiry / time.Second),
		DownloadLimit: req.DownloadLimit,
		Uploader:      uploaderInfo(r, s.cfg.TrustedProxy),
	}
	var accepted []startFile
	for i, p := range clean {
		if p == "" {
			continue
		}
		if len(p) > maxPathBytes {
			writeError(w, http.StatusBadRequest, msgPathTooLong(p))
			return
		}
		sess.Files = append(sess.Files, sessionEntry{Path: p, Size: req.Files[i].Size})
		accepted = append(accepted, startFile{Index: i, Path: p, Size: req.Files[i].Size})
	}
	if len(sess.Files) == 0 {
		writeError(w, http.StatusBadRequest, msgNoFiles)
		return
	}
	sess.FileCount = len(sess.Files)
	for _, f := range sess.Files {
		sess.TotalSize += f.Size
	}
	total = sess.totalSize()

	// 6. Space. Checked and reserved under one lock so two uploads can't both squeeze in.
	s.store.mu.Lock()
	incoming := s.incomingTotals()
	if incoming.openByIP[sess.Uploader.IP] >= maxOpenPerIP {
		s.store.mu.Unlock()
		slog.Warn("upload declined, too many in progress", "ip", sess.Uploader.IP)
		writeError(w, http.StatusTooManyRequests, msgTooManyOpen)
		return
	}
	space := s.checkSpaceWith(incoming, total)
	if space.declined {
		s.store.mu.Unlock()
		slog.Warn("upload declined, storage full", "ip", ip, "size", total, "disk_full", space.diskFull)
		go s.sendStorageFull(sess, space)
		writeError(w, http.StatusInsufficientStorage, msgStorageFull)
		return
	}
	dir := s.sessionDir(sess.ID)
	err = s.createSession(dir, sess)
	s.store.mu.Unlock()
	if err != nil {
		os.RemoveAll(dir)
		slog.Error("starting upload", "err", err)
		writeError(w, http.StatusInternalServerError, msgGeneric)
		return
	}
	slog.Info("upload started", "upload", sess.ID, "files", len(sess.Files), "size", total, "ip", ip)
	writeJSONResponse(w, http.StatusCreated, map[string]any{
		"uploadId":  sess.ID,
		"chunkSize": chunkSize,
		"packFiles": maxPackFiles,
		"files":     accepted,
	})
}

func (s *Server) sessionDir(id string) string {
	return filepath.Join(s.store.dir, incomingDir, id)
}

func (s *Server) createSession(dir string, sess *uploadSession) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range sess.Files {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		fh, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		fh.Close()
	}
	return saveSession(dir, sess)
}

// saveSession writes the list first, then the details file, which marks the
// upload as ready.
func saveSession(dir string, sess *uploadSession) error {
	if err := writeIndex(filepath.Join(dir, indexFile), sess.Files); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, sessionFile), sess)
}

func (s *Server) loadSession(id string) (*uploadSession, string, error) {
	if !uploadIDPattern.MatchString(id) {
		return nil, "", errNotFound
	}
	dir := s.sessionDir(id)
	sess, err := readSession(dir)
	if err != nil {
		return nil, "", errNotFound
	}
	return sess, dir, nil
}

// sessionFileFor resolves the {n} path value to a file in the session.
func (s *Server) sessionFileFor(w http.ResponseWriter, r *http.Request) (*uploadSession, string, sessionEntry, bool) {
	sess, dir, err := s.loadSession(r.PathValue("upload"))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return nil, "", sessionEntry{}, false
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || strconv.Itoa(n) != r.PathValue("n") {
		writeError(w, http.StatusNotFound, msgGeneric)
		return nil, "", sessionEntry{}, false
	}
	idx, err := openIndex(filepath.Join(dir, indexFile))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return nil, "", sessionEntry{}, false
	}
	f, err := idx.Entry(n)
	idx.Close()
	if err != nil {
		writeError(w, http.StatusNotFound, msgGeneric)
		return nil, "", sessionEntry{}, false
	}
	return sess, filepath.Join(dir, filepath.FromSlash(f.Path)), f, true
}

func (s *Server) fileLock(upload string, n int) *sync.Mutex {
	m, _ := s.locks.LoadOrStore(upload+"/"+strconv.Itoa(n), &sync.Mutex{})
	return m.(*sync.Mutex)
}

func (s *Server) handleUploadOffset(w http.ResponseWriter, r *http.Request) {
	_, p, _, ok := s.sessionFileFor(w, r)
	if !ok {
		return
	}
	info, err := os.Stat(p)
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	sess, p, f, ok := s.sessionFileFor(w, r)
	if !ok {
		return
	}
	gzipped, ok := requestGzipped(w, r)
	if !ok {
		return
	}
	if !s.reserveAgain(sess, p) {
		writeError(w, http.StatusInsufficientStorage, msgStorageFull)
		return
	}
	n, _ := strconv.Atoi(r.PathValue("n"))
	lock := s.fileLock(sess.ID, n)
	lock.Lock()
	defer lock.Unlock()

	// Not O_APPEND: on Windows a file opened that way can't be cut back.
	fh, err := os.OpenFile(p, os.O_WRONLY, 0o644)
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	defer fh.Close()
	current, err := fh.Seek(0, io.SeekEnd)
	if err != nil {
		writeError(w, http.StatusInternalServerError, msgGeneric)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	offset, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset != current {
		w.Header().Set("Upload-Offset", strconv.FormatInt(current, 10))
		writeError(w, http.StatusConflict, "offset mismatch")
		return
	}
	remaining := f.Size - current

	if gzipped {
		// A compressed chunk is all or nothing: if anything goes wrong, what it
		// wrote is cut off again and the browser sends the chunk once more.
		limit := min(remaining, chunkSize)
		written, err := copyGzip(fh, http.MaxBytesReader(w, r.Body, gzipBodyLimit(limit)), limit)
		if err != nil {
			fh.Truncate(current)
			w.Header().Set("Upload-Offset", strconv.FormatInt(current, 10))
			writeUploadError(w, err)
			return
		}
		w.Header().Set("Upload-Offset", strconv.FormatInt(current+written, 10))
		w.WriteHeader(http.StatusNoContent)
		return
	}

	written, copyErr := io.Copy(fh, http.MaxBytesReader(w, r.Body, remaining))
	w.Header().Set("Upload-Offset", strconv.FormatInt(current+written, 10))
	if copyErr != nil {
		writeUploadError(w, copyErr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeUploadError answers a failed chunk or pack.
func writeUploadError(w http.ResponseWriter, err error) {
	if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig || errors.Is(err, errTooMuchData) {
		writeError(w, http.StatusRequestEntityTooLarge, msgGeneric)
		return
	}
	// Usually a dropped connection; the browser tries again.
	writeError(w, http.StatusBadRequest, msgGeneric)
}

func (s *Server) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("upload")
	lockAny, _ := s.locks.LoadOrStore(id+"/complete", &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()

	sess, dir, err := s.loadSession(id)
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	files, err := readIndex(filepath.Join(dir, indexFile))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	for _, f := range files {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(f.Path)))
		if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
			writeError(w, http.StatusConflict, msgIncomplete)
			return
		}
	}
	now := s.now().In(s.cfg.Location)
	deleteKey := randomID(32) // only ever sent to the team, never to the uploader
	meta := &Meta{
		ID:            sess.ShareID,
		Created:       now,
		Expires:       now.Add(time.Duration(sess.ExpirySeconds) * time.Second),
		DownloadLimit: sess.DownloadLimit,
		Uploader:      sess.Uploader,
		DeleteKeyHash: hashKey(deleteKey),
		Checking:      s.cfg.MalwareCheck, // the check runs in the background; downloads don't wait
	}
	if err := writeJSON(filepath.Join(dir, metaFile), meta); err != nil {
		slog.Error("finishing upload", "upload", id, "err", err)
		writeError(w, http.StatusInternalServerError, msgGeneric)
		return
	}
	os.Remove(filepath.Join(dir, sessionFile))
	os.Remove(filepath.Join(dir, indexFile))
	folder := now.In(s.cfg.Location).Format("2006-01-02") + "_" + sess.ShareID
	final := filepath.Join(s.store.dir, folder)
	if err := os.Rename(dir, final); err != nil {
		slog.Error("finishing upload", "upload", id, "err", err)
		writeError(w, http.StatusInternalServerError, msgGeneric)
		return
	}
	s.forgetLocks(id)
	total := sess.totalSize()
	slog.Info("upload complete", "id", sess.ShareID, "folder", folder, "files", len(files), "size", total, "ip", sess.Uploader.IP)

	go s.finishUpload(final, folder, meta, deleteKey)
	done := map[string]any{
		"files":    plural(len(files), "file", "files") + " · " + formatSize(total),
		"expires":  formatTime(meta.Expires, s.cfg.Location),
		"limit":    limitLabel(meta.DownloadLimit),
		"notified": s.cfg.EmailEnabled(),
	}
	if s.cfg.PublicLinks {
		done["id"] = sess.ShareID
		done["url"] = s.shareURL(sess.ShareID)
	}
	writeJSONResponse(w, http.StatusOK, done)
}

func (s *Server) handleCancelUpload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("upload")
	if _, dir, err := s.loadSession(id); err == nil {
		os.RemoveAll(dir)
		s.forgetLocks(id)
		slog.Info("upload canceled", "upload", id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// Tidy frees memory held for finished uploads and old password attempts.
func (s *Server) Tidy() {
	s.locks.Range(func(k, _ any) bool {
		id, _, _ := strings.Cut(k.(string), "/")
		if _, err := os.Stat(s.sessionDir(id)); os.IsNotExist(err) {
			s.locks.Delete(k)
		}
		return true
	})
	s.started.Range(func(k, v any) bool {
		if s.now().Sub(v.(time.Time)) >= resumeWindow {
			s.started.Delete(k)
		}
		return true
	})
	s.pwLimiter.prune()
	s.reportLimiter.prune()
	s.shareReportLimiter.prune()
}

func (s *Server) forgetLocks(id string) {
	s.locks.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), id+"/") {
			s.locks.Delete(k)
		}
		return true
	})
}

func (s *Server) shareURL(id string) string {
	return s.cfg.BaseURL + "/d/" + id
}
