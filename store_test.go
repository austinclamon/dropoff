package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestCleanPath(t *testing.T) {
	cases := map[string]string{
		"photos/a.jpg":         "photos/a.jpg",
		"../../etc/passwd":     "etc/passwd",
		`..\..\windows\x.txt`:  "windows/x.txt",
		"./a/./b/../c.txt":     "a/b/c.txt",
		" spaced . /file. ":    "spaced/file",
		"what?.txt":            "what_.txt",
		"CON":                  "_CON",
		"aux.txt":              "_aux.txt",
		"tab\there.txt":        "tabhere.txt",
		"/":                    "",
		"..":                   "",
		"folder/.hidden/x.txt": "folder/.hidden/x.txt",
		".env":                 ".env",
		" .git/config":         ".git/config",
		"...":                  "",
		". .":                  "",
	}
	for in, want := range cases {
		if got := CleanPath(in); got != want {
			t.Errorf("CleanPath(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestUniquePaths(t *testing.T) {
	got := UniquePaths([]string{"a.txt", "A.TXT", "a.txt", "dir/.DS_Store", "../", "dir/b.txt", "dir",
		".meta.json", ".UPLOAD.idx", ".upload.json/x.txt", "sub/.meta.json", ".env"})
	want := []string{"a.txt", "A (2).TXT", "a (3).txt", "", "", "dir/b.txt", "dir (2)",
		"_.meta.json", "_.UPLOAD.idx", "_.upload.json/x.txt", "sub/.meta.json", ".env"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("UniquePaths = %q; want %q", got, want)
	}
}

func TestTruncateName(t *testing.T) {
	long := ""
	for range 300 {
		long += "é"
	}
	got := cleanSegment(long + ".pdf")
	if len(got) > 255 || filepath.Ext(got) != ".pdf" {
		t.Errorf("len %d ext %q", len(got), filepath.Ext(got))
	}
}

func TestResolveInShare(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "share")
	for _, bad := range []string{"", "../x", "a/../../x", ".meta.json", ".META.JSON", ".meta.json.tmp", ".upload.json",
		".upload.idx", ".upload.idx/x", "a/./b", ".", "..", `a\b`, "a//b"} {
		if got := resolveInShare(dir, bad); got != "" {
			t.Errorf("resolveInShare(%q) = %q; want rejected", bad, got)
		}
	}
	for _, good := range []string{".env", "a/.hidden", "sub/.meta.json"} {
		if got := resolveInShare(dir, good); got == "" {
			t.Errorf("resolveInShare(%q) rejected an uploaded hidden file", good)
		}
	}
	if got := resolveInShare(dir, "folder/file.txt"); got != filepath.Join(dir, "folder", "file.txt") {
		t.Errorf("got %q", got)
	}
}

func TestRangeStart(t *testing.T) {
	cases := []struct {
		h     string
		start int64
		ok    bool
	}{
		{"", 0, false}, {"bytes=0-", 0, true}, {"bytes=0-99", 0, true},
		{"bytes=500-", 500, true}, {"bytes=-500", -1, true}, {"bytes=100-200,300-400", 100, true}, {"items=1-2", 0, false},
	}
	for _, c := range cases {
		s, ok := rangeStart(c.h)
		if s != c.start || ok != c.ok {
			t.Errorf("rangeStart(%q) = %d, %v", c.h, s, ok)
		}
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir(), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func makeShare(t *testing.T, s *Store, id string, m Meta, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(s.dir, "2026-12-12_"+id)
	for p, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.MkdirAll(dir, 0o755)
	m.ID = id
	if err := writeJSON(filepath.Join(dir, metaFile), &m); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCountDownloadAndLimit(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	dir := makeShare(t, s, "AAAAAAAAAAAA", Meta{Created: now, Expires: now.Add(time.Hour), DownloadLimit: 2}, map[string]string{"a.txt": "a"})

	if !s.CountDownload(dir, now) || !s.CountDownload(dir, now) {
		t.Fatal("first two downloads should be allowed")
	}
	if s.CountDownload(dir, now) {
		t.Fatal("third download should be refused")
	}
	m, _ := readMeta(dir)
	if m.Downloads != 2 || m.LimitReached == nil || !m.LimitReached.Equal(now) {
		t.Fatalf("meta = %+v", m)
	}
	if !m.ResumeAllowed(now.Add(59*time.Minute)) || m.ResumeAllowed(now.Add(61*time.Minute)) {
		t.Error("resume should be allowed for one hour after the limit is reached")
	}
}

func TestCountDownloadExpired(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	dir := makeShare(t, s, "BBBBBBBBBBBB", Meta{Created: now, Expires: now.Add(time.Hour)}, map[string]string{"a.txt": "a"})
	if s.CountDownload(dir, now.Add(time.Hour)) {
		t.Fatal("download at expiry should be refused")
	}
	if !s.CountDownload(dir, now.Add(59*time.Minute)) {
		t.Fatal("unlimited share should allow downloads before expiry")
	}
}

func TestShareLookupIgnoresDatePart(t *testing.T) {
	s := newTestStore(t)
	now := time.Now()
	dir := makeShare(t, s, "CCCCCCCCCCCC", Meta{Created: now, Expires: now.Add(time.Hour)}, nil)
	renamed := filepath.Join(s.dir, "renamed by hand_CCCCCCCCCCCC")
	if err := os.Rename(dir, renamed); err != nil {
		t.Fatal(err)
	}
	if got, _, ok := s.Share("CCCCCCCCCCCC"); !ok || got != renamed {
		t.Errorf("Share = %q, %v", got, ok)
	}
	if _, _, ok := s.Share("../etc"); ok {
		t.Error("bad IDs must not match")
	}
}

func TestCleanup(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	reached := now.Add(-61 * time.Minute)
	expired := makeShare(t, s, "DDDDDDDDDDDD", Meta{Expires: now.Add(-61 * time.Minute)}, map[string]string{"a": "a"})
	grace := makeShare(t, s, "EEEEEEEEEEEE", Meta{Expires: now.Add(-59 * time.Minute)}, map[string]string{"a": "a"})
	usedUp := makeShare(t, s, "FFFFFFFFFFFF", Meta{Expires: now.Add(time.Hour), DownloadLimit: 1, Downloads: 1, LimitReached: &reached}, map[string]string{"a": "a"})
	active := makeShare(t, s, "GGGGGGGGGGGG", Meta{Expires: now.Add(time.Hour)}, map[string]string{"a": "a"})
	notShare := filepath.Join(s.dir, "my-notes")
	os.MkdirAll(notShare, 0o755)

	staleUpload := filepath.Join(s.dir, incomingDir, "stale")
	freshUpload := filepath.Join(s.dir, incomingDir, "fresh")
	os.MkdirAll(staleUpload, 0o755)
	os.MkdirAll(freshUpload, 0o755)
	os.WriteFile(filepath.Join(staleUpload, "x"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(freshUpload, "x"), []byte("x"), 0o644)
	old := now.Add(-25 * time.Hour)
	os.Chtimes(filepath.Join(staleUpload, "x"), old, old)
	os.Chtimes(staleUpload, old, old)
	recent := now.Add(-time.Hour)
	os.Chtimes(filepath.Join(freshUpload, "x"), recent, recent)
	os.Chtimes(freshUpload, recent, recent)

	s.Cleanup(now)

	for path, wantExists := range map[string]bool{
		expired: false, grace: true, usedUp: false, active: true, notShare: true, staleUpload: false, freshUpload: true,
	} {
		_, err := os.Stat(path)
		if exists := err == nil; exists != wantExists {
			t.Errorf("%s exists=%v; want %v", filepath.Base(path), exists, wantExists)
		}
	}
}

func TestListFilesKeepsHiddenFiles(t *testing.T) {
	s := newTestStore(t)
	dir := makeShare(t, s, "HHHHHHHHHHHH", Meta{}, map[string]string{
		"b.txt": "b", "A.txt": "a", "sub/c.txt": "c", ".hidden": "h", ".git/x": "x", "sub/.meta.json": "n",
		".meta.json.tmp": "own", ".upload.idx": "own",
	})
	files, err := ListFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Path)
	}
	if !reflect.DeepEqual(names, []string{".git/x", ".hidden", "A.txt", "b.txt", "sub/.meta.json", "sub/c.txt"}) {
		t.Errorf("ListFiles = %q", names)
	}
}

func TestUploaderInfo(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/uploads", nil)
	r.RemoteAddr = "10.0.0.5:5555"
	r.Header.Set("CF-Connecting-IP", "203.0.113.24")
	r.Header.Set("cf-ipcity", "Denver")
	r.Header.Set("cf-ipcountry", "US")
	r.Header.Set("Accept-Language", "en-US,en;q=0.9")
	r.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1")

	got := uploaderInfo(r, true)
	want := Uploader{IP: "203.0.113.24", Location: "Denver, US", Device: "Safari on iPhone", Language: "en-US"}
	if got != want {
		t.Errorf("trusted: %+v", got)
	}
	// Without TRUSTED_PROXY, proxy headers are ignored.
	got = uploaderInfo(r, false)
	if got.IP != "10.0.0.5" || got.Location != "" {
		t.Errorf("untrusted: %+v", got)
	}
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	if d := describeDevice(ua); d != "Chrome on Windows" {
		t.Errorf("describeDevice = %q", d)
	}
}
