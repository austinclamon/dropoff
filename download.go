package main

import (
	"archive/zip"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	goqr "github.com/piglig/go-qr"
)

// rangeStart reads the first byte position of a Range header.
// ok is false when there is no usable range.
func rangeStart(h string) (start int64, ok bool) {
	spec, found := strings.CutPrefix(strings.TrimSpace(h), "bytes=")
	if !found {
		return 0, false
	}
	first, _, _ := strings.Cut(spec, ",")
	from, _, _ := strings.Cut(strings.TrimSpace(first), "-")
	if from == "" {
		return -1, true // suffix range ("last N bytes"): a resume, not a new download
	}
	n, err := strconv.ParseInt(from, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// resumeWindow is how long an address may keep resuming a file it started.
const resumeWindow = 24 * time.Hour

func (s *Server) startedRecently(key string) bool {
	v, ok := s.started.Load(key)
	return ok && s.now().Sub(v.(time.Time)) < resumeWindow
}

func attachment(name string) string {
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": name}); v != "" {
		return v
	}
	return "attachment" // the browser falls back to the name in the address
}

// loadShare finds a share and checks it may serve a new download (resume=false)
// or continue one (resume=true). It renders the gone page when not.
func (s *Server) loadShare(w http.ResponseWriter, r *http.Request, resume bool) (string, *Meta, bool) {
	dir, m, ok := s.store.Share(r.PathValue("id"))
	if !ok {
		s.renderGone(w, r, http.StatusNotFound)
		return "", nil, false
	}
	now := s.now()
	// Check expiry and limits as if not blocked, so a gone link always says so.
	free := *m
	free.Paused = nil
	if (resume && !free.ResumeAllowed(now)) || (!resume && !free.Available(now)) {
		s.renderGone(w, r, http.StatusGone)
		return "", nil, false
	}
	if m.Paused != nil {
		s.renderUnderReview(w, r, m, http.StatusForbidden)
		return "", nil, false
	}
	return dir, m, true
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("path")
	start, ranged := rangeStart(r.Header.Get("Range"))
	ip := clientIP(r, s.cfg.TrustedProxy)
	key := r.PathValue("id") + "/" + rel + "/" + ip
	// A range only continues a download this address started, so a Range
	// header can't be used to skip the download count.
	resume := ranged && start != 0 && s.startedRecently(key)
	isNew := r.Method == http.MethodGet && !resume

	dir, m, ok := s.loadShare(w, r, !isNew)
	if !ok {
		return
	}
	full := resolveInShare(dir, rel)
	if full == "" || !noSymlinks(dir, full) {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	if isNew {
		if !s.store.CountDownload(dir, s.now()) {
			s.renderGone(w, r, http.StatusGone)
			return
		}
		s.started.Store(key, s.now())
		slog.Info("download", "id", m.ID, "file", rel, "ip", ip)
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", attachment(path.Base(rel)))
	h.Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func (s *Server) handleZipAll(w http.ResponseWriter, r *http.Request) {
	s.serveZip(w, r, "", "shared-files.zip")
}

func (s *Server) handleZipFolder(w http.ResponseWriter, r *http.Request) {
	folder := strings.Trim(r.PathValue("folder"), "/")
	folder = strings.TrimSuffix(folder, ".zip")
	if folder == "" {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	s.serveZip(w, r, folder, path.Base(folder)+".zip")
}

func (s *Server) serveZip(w http.ResponseWriter, r *http.Request, folder, name string) {
	dir, m, ok := s.loadShare(w, r, r.Method == http.MethodHead)
	if !ok {
		return
	}
	root := dir
	if folder != "" {
		root = resolveInShare(dir, folder)
		if root == "" || !noSymlinks(dir, root) {
			s.renderGone(w, r, http.StatusNotFound)
			return
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			s.renderGone(w, r, http.StatusNotFound)
			return
		}
	}
	// Dropoff's own names are reserved only at the top of the share, so a
	// folder's zip keeps a sub/.meta.json the uploader sent.
	files, err := listFiles(root, folder == "")
	if err != nil || len(files) == 0 {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", attachment(name))
	h.Set("Cache-Control", "private, no-store")
	if r.Method == http.MethodHead {
		return
	}
	if !s.store.CountDownload(dir, s.now()) {
		h.Del("Content-Disposition")
		s.renderGone(w, r, http.StatusGone)
		return
	}
	slog.Info("download", "id", m.ID, "zip", name, "files", len(files), "ip", clientIP(r, s.cfg.TrustedProxy))

	zw := zip.NewWriter(w)
	for _, f := range files {
		fw, err := zw.CreateHeader(&zip.FileHeader{
			Name:     f.Path,
			Method:   zip.Store,
			Modified: f.ModTime,
		})
		if err != nil {
			return
		}
		src, err := os.Open(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			slog.Error("zip: opening file", "id", m.ID, "file", f.Path, "err", err)
			return
		}
		_, err = io.Copy(fw, src)
		src.Close()
		if err != nil {
			return // usually the downloader disconnected
		}
	}
	if err := zw.Close(); err != nil {
		slog.Warn("zip: finishing", "id", m.ID, "err", err)
	}
}

func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	_, m, ok := s.loadShare(w, r, false)
	if !ok {
		return
	}
	qr, err := goqr.EncodeText(s.shareURL(m.ID), goqr.Medium)
	if err != nil {
		http.Error(w, "QR code unavailable", http.StatusInternalServerError)
		return
	}
	svg, err := qr.ToSVGBytes(goqr.NewQrCodeImgConfig(8, 0, goqr.WithOptimalSVG()))
	if err != nil {
		http.Error(w, "QR code unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(svg)
}

// ---- Download page ----

type fileRow struct {
	Name     string // shown name (path inside its folder)
	URL      string
	Size     string
	Badge    string // "PDF", "ZIP"...
	Kind     string // css class: zip, pdf, video, image, other
	Hidden   bool   // after the first few, behind "Show n more items"
	IsDir    bool
	IsGroup  bool   // many loose files, shown as one row like a folder
	Count    string // folders: "24 files · 8.1 GB"
	ZipURL   string
	Files    []fileRow
	Folder   string // for "Show more": the folder, or "" for loose files
	More     int    // files not on the page yet, loaded 100 at a time
	MoreMsg  string
	MoreFrom int
}

const (
	topLevelShown = 20
	looseMax      = 20  // more loose files than this become one row
	pageFiles     = 100 // files per folder on the page, and per "Show more"
)

func moreMsg(left int) string {
	if left > pageFiles {
		return "Show " + formatCount(pageFiles) + " more · " + formatCount(left) + " left"
	}
	return "Show " + plural(left, "more file", "more files")
}

func fileKind(name string) (badge, kind string) {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	switch ext {
	case "zip", "7z", "rar", "gz", "tgz", "tar", "bz2", "xz", "zst":
		kind = "zip"
	case "pdf":
		kind = "pdf"
	case "mp4", "mov", "m4v", "avi", "mkv", "webm", "wmv", "mts", "mpg", "mpeg":
		kind = "video"
	case "jpg", "jpeg", "png", "gif", "heic", "heif", "webp", "tif", "tiff", "bmp", "raw", "dng", "cr2", "cr3", "nef", "arw", "svg":
		kind = "image"
	default:
		kind = "other"
	}
	if ext == "" || len(ext) > 4 {
		return "FILE", kind
	}
	return strings.ToUpper(ext), kind
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// buildRows groups files into top-level files and top-level folders. Each
// folder carries its first pageFiles files; the page loads the rest on request.
// More than looseMax loose files become one row that works like a folder.
func buildRows(id string, files []FileEntry) (rows []fileRow, totalSize int64) {
	base := "/d/" + id
	folderIdx := map[string]int{}
	folderSize := map[string]int64{}
	folderCount := map[string]int{}
	var plain []fileRow
	var plainSize int64
	plainCount := 0
	for _, f := range files {
		totalSize += f.Size
		top, rest, inFolder := strings.Cut(f.Path, "/")
		if !inFolder {
			plainSize += f.Size
			plainCount++
			if len(plain) < pageFiles {
				plain = append(plain, fileEntryRow(base, f.Path, f.Path, f.Size))
			}
			continue
		}
		i, ok := folderIdx[top]
		if !ok {
			i = len(rows)
			folderIdx[top] = i
			rows = append(rows, fileRow{Name: top, IsDir: true, Folder: top, ZipURL: base + "/zip/" + escapePath(top) + ".zip"})
		}
		folderSize[top] += f.Size
		folderCount[top]++
		if folderCount[top] <= pageFiles {
			rows[i].Files = append(rows[i].Files, fileEntryRow(base, rest, f.Path, f.Size))
		}
	}
	// Folders first, then files, keeping alphabetical order within each.
	for i := range rows {
		n := folderCount[rows[i].Name]
		rows[i].Count = plural(n, "file", "files") + " · " + formatSize(folderSize[rows[i].Name])
		setMore(&rows[i], n)
	}
	if plainCount > looseMax {
		g := fileRow{Name: "Files", IsGroup: true, Count: plural(plainCount, "file", "files") + " · " + formatSize(plainSize), Files: plain}
		setMore(&g, plainCount)
		rows = append(rows, g)
	} else {
		rows = append(rows, plain...)
	}
	for i := range rows {
		if i >= topLevelShown {
			rows[i].Hidden = true
		}
	}
	return rows, totalSize
}

// topLevelFiles lists a share's loose files, in the same order as ListFiles.
func topLevelFiles(dir string) []FileEntry {
	entries, _ := os.ReadDir(dir)
	var out []FileEntry
	for _, e := range entries {
		if !e.Type().IsRegular() || reservedTop(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil {
			out = append(out, FileEntry{Path: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return pathLess(out[i].Path, out[j].Path) })
	return out
}

func fileEntryRow(base, name, full string, size int64) fileRow {
	badge, kind := fileKind(full)
	return fileRow{Name: name, URL: base + "/f/" + escapePath(full), Size: formatSize(size), Badge: badge, Kind: kind}
}

func setMore(r *fileRow, total int) {
	if total > len(r.Files) {
		r.More = total - len(r.Files)
		r.MoreFrom = len(r.Files)
		r.MoreMsg = moreMsg(r.More)
	}
}

// handleFileList returns the next files of a folder ("folder" = its name, or
// empty for loose files) for "Show more" on the download page.
func (s *Server) handleFileList(w http.ResponseWriter, r *http.Request) {
	dir, m, ok := s.loadShare(w, r, false)
	if !ok {
		return
	}
	from, err := strconv.Atoi(r.URL.Query().Get("from"))
	if err != nil || from < 0 {
		writeError(w, http.StatusBadRequest, msgGeneric)
		return
	}
	folder := r.URL.Query().Get("folder")
	var names []FileEntry // name shown, full path
	if folder == "" {
		names = topLevelFiles(dir)
	} else {
		root := resolveInShare(dir, folder)
		if root == "" || strings.Contains(folder, "/") || !noSymlinks(dir, root) {
			writeError(w, http.StatusNotFound, msgGeneric)
			return
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			writeError(w, http.StatusNotFound, msgGeneric)
			return
		}
		names, err = listFiles(root, false)
		if err != nil {
			writeError(w, http.StatusNotFound, msgGeneric)
			return
		}
	}
	type row struct {
		Name string `json:"name"`
		URL  string `json:"url"`
		Size string `json:"size"`
	}
	rows := []row{}
	base := "/d/" + m.ID
	for i := from; i < len(names) && len(rows) < pageFiles; i++ {
		full := names[i].Path
		if folder != "" {
			full = folder + "/" + full
		}
		rows = append(rows, row{Name: names[i].Path, URL: base + "/f/" + escapePath(full), Size: formatSize(names[i].Size)})
	}
	left := max(len(names)-from-len(rows), 0)
	out := map[string]any{"rows": rows, "left": left, "next": from + len(rows)}
	if left > 0 {
		out["more"] = moreMsg(left)
	}
	writeJSONResponse(w, http.StatusOK, out)
}

// timeLeft is the friendly "Expires in" text, rounded to the nearest unit.
func timeLeft(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return plural(int(math.Round(d.Hours()/24)), "day", "days")
	case d >= 2*time.Hour:
		return plural(int(math.Round(d.Hours())), "hour", "hours")
	case d >= time.Minute:
		return plural(int(d.Minutes()), "minute", "minutes")
	default:
		return "less than a minute"
	}
}

func (s *Server) handleDownloadPage(w http.ResponseWriter, r *http.Request) {
	dir, m, ok := s.loadShare(w, r, false)
	if !ok {
		return
	}
	files, err := ListFiles(dir)
	if err != nil || len(files) == 0 {
		s.renderGone(w, r, http.StatusGone)
		return
	}
	rows, total := buildRows(m.ID, files)
	hidden := 0
	for _, row := range rows {
		if row.Hidden {
			hidden++
		}
	}
	data := map[string]any{
		"Summary":   plural(len(files), "file", "files") + " · " + formatSize(total),
		"ExpiresIn": timeLeft(m.Expires.Sub(s.now())),
		"Items":     plural(len(rows), "item", "items"),
		"Rows":      rows,
		"Hidden":    hidden,
		"HiddenMsg": "Show " + plural(hidden, "more item", "more items"),
		"AllURL":    "/d/" + m.ID + "/all.zip",
		"ListURL":   "/d/" + m.ID + "/files",
		"ReportURL": "/d/" + m.ID + "/report",
	}
	if m.DownloadLimit > 0 {
		left := max(m.DownloadLimit-m.Downloads, 0)
		data["Left"] = formatCount(left) + " of " + limitLabel(m.DownloadLimit) + " left"
	}
	s.render(w, r, http.StatusOK, "download", "Files shared with you", data)
}
