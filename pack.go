package main

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Small files travel together: one request ("pack") carries up to 16 MB or
// 1,000 files as ordinary multipart/form-data, each part named by the file's
// number in the upload. Parts never carry paths, so a pack can only fill files
// the upload already declared. Big files still go in resumable chunks.
//
// Chunks and packs may be gzip-compressed by the browser (Content-Encoding:
// gzip). The server stops reading the moment the unpacked data grows past what
// the request may hold, so a small "zip bomb" can't make it do much work.

const (
	maxPackFiles = 1000
	packSlack    = 1024 // room per file for its part headers
)

var (
	errTooMuchData = errors.New("more data than expected")
	errShortPart   = errors.New("part ended early")
)

// packBodyLimit is the most an unpacked pack may hold.
func packBodyLimit() int64 { return chunkSize + maxPackFiles*packSlack }

// gzipBodyLimit is the most a compressed body may take for limit bytes of
// data. Data that doesn't compress grows a little in gzip; this leaves room.
func gzipBodyLimit(limit int64) int64 { return limit + limit/64 + 64<<10 }

// requestGzipped reads Content-Encoding. It answers 415 for anything other
// than none or gzip, and then ok is false.
func requestGzipped(w http.ResponseWriter, r *http.Request) (gzipped, ok bool) {
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return false, true
	case "gzip":
		return true, true
	}
	writeError(w, http.StatusUnsupportedMediaType, msgGeneric)
	return false, false
}

// capReader passes on at most left bytes, then fails with errTooMuchData if
// there is more.
type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		var one [1]byte
		for {
			n, err := c.r.Read(one[:])
			if n > 0 {
				return 0, errTooMuchData
			}
			if err != nil {
				return 0, err
			}
		}
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// copyGzip unpacks a gzip body into dst: at most limit bytes, and the whole
// stream must end cleanly, which also checks gzip's checksum.
func copyGzip(dst io.Writer, body io.Reader, limit int64) (int64, error) {
	zr, err := gzip.NewReader(body)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(dst, &capReader{r: zr, left: limit})
	return n, err
}

func (s *Server) handlePack(w http.ResponseWriter, r *http.Request) {
	sess, dir, err := s.loadSession(r.PathValue("upload"))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	gzipped, ok := requestGzipped(w, r)
	if !ok {
		return
	}
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		writeError(w, http.StatusBadRequest, msgGeneric)
		return
	}
	idx, err := openIndex(filepath.Join(dir, indexFile))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	defer idx.Close()
	if !s.reserveAgain(sess, "") {
		writeError(w, http.StatusInsufficientStorage, msgStorageFull)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	var body io.Reader = http.MaxBytesReader(w, r.Body, packBodyLimit())
	if gzipped {
		zr, err := gzip.NewReader(http.MaxBytesReader(w, r.Body, gzipBodyLimit(packBodyLimit())))
		if err != nil {
			writeError(w, http.StatusBadRequest, msgGeneric)
			return
		}
		body = &capReader{r: zr, left: packBodyLimit()}
	}

	mr := multipart.NewReader(body, params["boundary"])
	seen := map[int]bool{}
	var written []string
	for {
		part, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeUploadError(w, err)
			return
		}
		name := part.FormName()
		n, err := strconv.Atoi(name)
		if err != nil || strconv.Itoa(n) != name || seen[n] || len(seen) >= maxPackFiles {
			writeError(w, http.StatusBadRequest, msgGeneric)
			return
		}
		seen[n] = true
		f, err := idx.Entry(n)
		if err != nil || f.Size > chunkSize {
			writeError(w, http.StatusBadRequest, msgGeneric)
			return
		}
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		wrote, err := s.writePackFile(sess.ID, n, p, f.Size, part)
		if err != nil {
			if os.IsNotExist(err) {
				writeError(w, http.StatusNotFound, msgUploadGone)
				return
			}
			writeUploadError(w, err)
			return
		}
		if wrote {
			written = append(written, p)
		}
	}
	if gzipped {
		// Reading to the very end checks gzip's checksum. If it fails, the
		// files this pack wrote can't be trusted, so they start over.
		if _, err := io.Copy(io.Discard, body); err != nil {
			for _, p := range written {
				os.Truncate(p, 0)
			}
			writeUploadError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// writePackFile writes one small file from a pack. A file that already has
// all its bytes is left alone, so a pack sent twice is harmless. wrote reports
// whether the file was written.
func (s *Server) writePackFile(upload string, n int, p string, size int64, src io.Reader) (wrote bool, err error) {
	lock := s.fileLock(upload, n)
	lock.Lock()
	defer lock.Unlock()
	info, err := os.Lstat(p)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, os.ErrNotExist
	}
	if info.Size() == size {
		return false, nil
	}
	fh, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return false, err
	}
	got, err := io.Copy(fh, io.LimitReader(src, size+1))
	switch {
	case err != nil:
	case got > size:
		err = errTooMuchData
	case got < size:
		err = errShortPart
	}
	if err != nil {
		fh.Truncate(0)
		fh.Close()
		return false, err
	}
	return true, fh.Close()
}

// handleSizes tells the browser how much of some files has arrived, so after
// a failed pack it resends only what's missing.
func (s *Server) handleSizes(w http.ResponseWriter, r *http.Request) {
	_, dir, err := s.loadSession(r.PathValue("upload"))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	var req struct {
		Files []int `json:"files"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Files) > maxPackFiles {
		writeError(w, http.StatusBadRequest, msgGeneric)
		return
	}
	idx, err := openIndex(filepath.Join(dir, indexFile))
	if err != nil {
		writeError(w, http.StatusNotFound, msgUploadGone)
		return
	}
	defer idx.Close()
	sizes := make([]int64, len(req.Files))
	for i, n := range req.Files {
		f, err := idx.Entry(n)
		if err != nil {
			writeError(w, http.StatusBadRequest, msgGeneric)
			return
		}
		if info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(f.Path))); err == nil && info.Mode().IsRegular() {
			sizes[i] = info.Size()
		}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{"sizes": sizes})
}
