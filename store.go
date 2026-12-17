package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	metaFile      = ".meta.json"
	sessionFile   = ".upload.json"
	incomingDir   = ".incoming"
	gracePeriod   = time.Hour
	staleIncoming = 24 * time.Hour
	cleanupEvery  = 5 * time.Minute
)

var shareIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{12}$`)

// Uploader describes who made an upload. Shown in emails and kept in .meta.json.
type Uploader struct {
	IP       string `json:"ip"`
	Location string `json:"location,omitempty"`
	Device   string `json:"device"`
	Language string `json:"language,omitempty"`
}

// Meta is the content of a share's .meta.json.
type Meta struct {
	ID            string     `json:"id"`
	Created       time.Time  `json:"created"`
	Expires       time.Time  `json:"expires"`
	DownloadLimit int        `json:"download_limit"`
	Downloads     int        `json:"downloads"`
	LimitReached  *time.Time `json:"limit_reached"`
	Uploader      Uploader   `json:"uploader"`
	// SHA-256 of the key in the team email's delete link.
	DeleteKeyHash string `json:"delete_key_sha256,omitempty"`
	// SHA-256 of the keys in report emails, which can delete or keep the share.
	ReviewKeyHashes []string `json:"review_keys_sha256,omitempty"`
	// Paused is set by the first report; downloads stop until the team decides.
	Paused *time.Time `json:"paused,omitempty"`
	// Kept is set when the team chose "Keep available"; later reports only email.
	Kept bool `json:"kept_available,omitempty"`
	// PausedForMalware is set when the malware check paused the share. Unblocking
	// it doesn't set Kept, so later reports still pause the link.
	PausedForMalware bool `json:"paused_for_malware,omitempty"`
	// Checking is set while the malware check runs. Downloads don't wait for it;
	// it lets a restart pick the check up again.
	Checking bool `json:"checking,omitempty"`
}

func (m *Meta) limitHit() bool { return m.DownloadLimit > 0 && m.Downloads >= m.DownloadLimit }

// Blocked reports whether downloads are on hold (reported, or known malware).
func (m *Meta) Blocked() bool { return m.Paused != nil }

// Available reports whether new downloads may start.
func (m *Meta) Available(now time.Time) bool {
	return now.Before(m.Expires) && !m.limitHit() && !m.Blocked()
}

// ResumeAllowed reports whether a download already in progress may continue.
func (m *Meta) ResumeAllowed(now time.Time) bool {
	if m.Blocked() {
		return false
	}
	end := m.Expires
	if m.LimitReached != nil && m.LimitReached.Before(end) {
		end = *m.LimitReached
	}
	return now.Before(end.Add(gracePeriod))
}

// deleteAfter is when cleanup removes the share.
func (m *Meta) deleteAfter() time.Time {
	end := m.Expires
	if m.LimitReached != nil && m.LimitReached.Before(end) {
		end = *m.LimitReached
	}
	return end.Add(gracePeriod)
}

// Store manages share folders and in-progress uploads on disk.
type Store struct {
	dir string
	loc *time.Location
	mu  sync.Mutex // guards .meta.json updates and space reservations
}

func NewStore(dir string, loc *time.Location) (*Store, error) {
	s := &Store{dir: dir, loc: loc}
	if err := os.MkdirAll(filepath.Join(dir, incomingDir), 0o755); err != nil {
		return nil, fmt.Errorf("DATA_DIR %s is not writable: %w", dir, err)
	}
	probe := filepath.Join(dir, incomingDir, ".write-test")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		return nil, fmt.Errorf("DATA_DIR %s is not writable: %w", dir, err)
	}
	os.Remove(probe)
	return s, nil
}

const idAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomID returns n crypto-random characters from A–Z a–z 0–9.
func randomID(n int) string {
	out := make([]byte, 0, n)
	buf := make([]byte, n*2)
	for len(out) < n {
		rand.Read(buf)
		for _, b := range buf {
			if b < 248 { // 248 = 4*62, keeps the choice unbiased
				out = append(out, idAlphabet[int(b)%62])
				if len(out) == n {
					break
				}
			}
		}
	}
	return string(out)
}

// shareDir finds the folder for a share ID, or "" if there is none.
func (s *Store) shareDir(id string) string {
	if !shareIDPattern.MatchString(id) {
		return ""
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() && !strings.HasPrefix(name, ".") && strings.HasSuffix(name, "_"+id) {
			dir := filepath.Join(s.dir, name)
			if _, err := os.Stat(filepath.Join(dir, metaFile)); err == nil {
				return dir
			}
		}
	}
	return ""
}

func readMeta(dir string) (*Meta, error) {
	b, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaFile), err)
	}
	return &m, nil
}

// writeJSON writes a file atomically: a temp file first, then a rename.
func writeJSON(file string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// Share loads a share by ID. ok is false when it doesn't exist.
func (s *Store) Share(id string) (dir string, m *Meta, ok bool) {
	dir = s.shareDir(id)
	if dir == "" {
		return "", nil, false
	}
	m, err := readMeta(dir)
	if err != nil {
		slog.Error("reading share", "id", id, "err", err)
		return "", nil, false
	}
	return dir, m, true
}

// CountDownload records a new download, or returns false if none are left.
func (s *Store) CountDownload(dir string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := readMeta(dir)
	if err != nil || !m.Available(now) {
		return false
	}
	m.Downloads++
	if m.limitHit() && m.LimitReached == nil {
		t := now
		m.LimitReached = &t
	}
	if err := writeJSON(filepath.Join(dir, metaFile), m); err != nil {
		slog.Error("updating download count", "dir", dir, "err", err)
		return false
	}
	return true
}

// UpdateMeta changes a share's .meta.json under the store lock. If change
// returns false, nothing is written.
func (s *Store) UpdateMeta(dir string, change func(m *Meta) bool) (*Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := readMeta(dir)
	if err != nil {
		return nil, err
	}
	if !change(m) {
		return m, nil
	}
	return m, writeJSON(filepath.Join(dir, metaFile), m)
}

// RemoveShare deletes a share folder under the store lock, so a download
// being counted can't rewrite .meta.json halfway through.
func (s *Store) RemoveShare(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.RemoveAll(dir)
}

// FileEntry is one file inside a share, with a slash-separated path.
type FileEntry struct {
	Path    string
	Size    int64
	ModTime time.Time
}

// ListFiles returns the regular files in a share folder, skipping Dropoff's
// own files and anything that isn't a plain file (like symlinks).
func ListFiles(dir string) ([]FileEntry, error) { return listFiles(dir, true) }

// listFiles lists dir. skipOwn leaves out Dropoff's own files at the top, for
// a share's top folder; a subfolder holds only uploaded files.
func listFiles(dir string, skipOwn bool) ([]FileEntry, error) {
	var out []FileEntry
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		if skipOwn && filepath.Dir(p) == dir && reservedTop(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, FileEntry{Path: filepath.ToSlash(rel), Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return pathLess(out[i].Path, out[j].Path) })
	return out, err
}

// storedBytes adds up the files in finished shares.
func (s *Store) storedBytes() int64 {
	var total int64
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		files, _ := ListFiles(filepath.Join(s.dir, e.Name()))
		for _, f := range files {
			total += f.Size
		}
	}
	return total
}

// ShareSummary is used by the storage-full email.
type ShareSummary struct {
	Active         int
	NextExpiry     time.Time
	NextExpirySize int64
}

func (s *Store) summarize() ShareSummary {
	var sum ShareSummary
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(s.dir, e.Name())
		m, err := readMeta(dir)
		if err != nil {
			continue
		}
		sum.Active++
		del := m.deleteAfter()
		if sum.NextExpiry.IsZero() || del.Before(sum.NextExpiry) {
			sum.NextExpiry = del
			files, _ := ListFiles(dir)
			sum.NextExpirySize = 0
			for _, f := range files {
				sum.NextExpirySize += f.Size
			}
		}
	}
	return sum
}

// Cleanup deletes shares past their grace period and abandoned uploads.
func (s *Store) Cleanup(now time.Time) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		slog.Error("cleanup", "err", err)
		return
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(s.dir, e.Name())
		m, err := readMeta(dir)
		if err != nil {
			continue // not a share (no .meta.json); leave it alone
		}
		if now.After(m.deleteAfter()) {
			if err := os.RemoveAll(dir); err != nil {
				slog.Error("deleting share", "id", m.ID, "err", err)
			} else {
				slog.Info("deleted share", "id", m.ID, "folder", e.Name(), "downloads", m.Downloads)
			}
		}
	}

	incoming, _ := os.ReadDir(filepath.Join(s.dir, incomingDir))
	for _, e := range incoming {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.dir, incomingDir, e.Name())
		if now.Sub(lastActivity(dir)) > staleIncoming {
			os.RemoveAll(dir)
			slog.Info("removed abandoned upload", "upload", e.Name())
		}
	}
}

func lastActivity(dir string) time.Time {
	var latest time.Time
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil {
			if info, err := d.Info(); err == nil && info.ModTime().After(latest) {
				latest = info.ModTime()
			}
		}
		return nil
	})
	return latest
}

// ---- Path cleaning ----

var junkNames = []string{".ds_store", "thumbs.db", "desktop.ini"}

func isJunk(p string) bool {
	return slices.Contains(junkNames, strings.ToLower(path.Base(p)))
}

var windowsReserved = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\..*)?$`)

// cleanSegment makes one path segment safe on Linux, Windows, and SMB shares.
func cleanSegment(seg string) string {
	var b strings.Builder
	for _, r := range seg {
		switch {
		case r < 0x20 || r == 0x7f || r == utf8.RuneError:
			continue
		case strings.ContainsRune(`<>:"|?*\/`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	// Leading dots stay (".env", ".git"). Trailing dots and spaces go, as
	// Windows and SMB drop them, which also turns "." and ".." into "".
	s := strings.TrimRight(strings.TrimLeft(b.String(), " "), " .")
	if s == "" {
		return ""
	}
	if windowsReserved.MatchString(s) {
		s = "_" + s
	}
	return truncateName(s, 255)
}

// truncateName shortens a name to max bytes, keeping the extension.
func truncateName(s string, max int) string {
	if len(s) <= max {
		return s
	}
	ext := path.Ext(s)
	if len(ext) > 20 {
		ext = ""
	}
	base := s[:len(s)-len(ext)]
	for len(base)+len(ext) > max {
		_, size := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-size]
	}
	return base + ext
}

// CleanPath turns a browser-supplied relative path into a safe one, or "".
func CleanPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	var segs []string
	for seg := range strings.SplitSeq(p, "/") {
		if c := cleanSegment(seg); c != "" {
			segs = append(segs, c)
		}
	}
	return strings.Join(segs, "/")
}

// reservedTop reports whether a path's first part could be one of Dropoff's
// own files in a share folder (.meta.json, .upload.json, .upload.idx and their
// temp files). Case is ignored, like Windows and SMB do.
func reservedTop(p string) bool {
	top, _, _ := strings.Cut(p, "/")
	top = strings.ToLower(top)
	return strings.HasPrefix(top, ".meta.") || strings.HasPrefix(top, ".upload.")
}

// UniquePaths cleans paths and renames duplicates ("name (2).ext"), ignoring
// case like Windows and SMB do. Unusable or junk paths become "". A top-level
// name that could be one of Dropoff's own files gets a "_" in front.
func UniquePaths(paths []string) []string {
	out := make([]string, len(paths))
	dirs := map[string]bool{}
	for i, p := range paths {
		if isJunk(strings.ReplaceAll(p, `\`, "/")) {
			continue
		}
		c := CleanPath(p)
		if c == "" {
			continue
		}
		if reservedTop(c) {
			c = "_" + c
		}
		out[i] = c
		for d := path.Dir(c); d != "."; d = path.Dir(d) {
			dirs[strings.ToLower(d)] = true
		}
	}
	used := map[string]bool{}
	for i, c := range out {
		if c == "" {
			continue
		}
		cand := c
		for n := 2; used[strings.ToLower(cand)] || dirs[strings.ToLower(cand)]; n++ {
			ext := path.Ext(c)
			cand = strings.TrimSuffix(c, ext) + fmt.Sprintf(" (%d)", n) + ext
		}
		used[strings.ToLower(cand)] = true
		out[i] = cand
	}
	return out
}

// resolveInShare turns a slash path from a URL into a file path inside dir.
// It returns "" for anything that could leave the folder or reach Dropoff's
// own files. Uploaded hidden files (".env") are reachable like any other.
func resolveInShare(dir, rel string) string {
	if rel == "" || strings.Contains(rel, `\`) || strings.ContainsRune(rel, 0) || reservedTop(rel) {
		return ""
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if !strings.HasPrefix(full, dir+string(filepath.Separator)) {
		return ""
	}
	return full
}

// noSymlinks reports whether full exists below dir with no symlinks on the way.
func noSymlinks(dir, full string) bool {
	rel, err := filepath.Rel(dir, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	p := dir
	for seg := range strings.SplitSeq(rel, string(filepath.Separator)) {
		p = filepath.Join(p, seg)
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

var errNotFound = errors.New("not found")

// pathLess orders paths case-insensitively, with exact case as a tie-break so
// the order never changes between requests.
func pathLess(a, b string) bool {
	la, lb := strings.ToLower(a), strings.ToLower(b)
	if la != lb {
		return la < lb
	}
	return a < b
}
