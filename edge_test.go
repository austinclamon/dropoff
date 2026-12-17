package main

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// storedFiles lists a share's files on disk, relative to the share folder.
func storedFiles(t *testing.T, a *testApp, id string) (string, []string) {
	t.Helper()
	dir, _, ok := a.srv.store.Share(id)
	if !ok {
		t.Fatalf("share %s not found", id)
	}
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return dir, out
}

func TestHostilePathsStayInsideTheShare(t *testing.T) {
	a := newTestApp(t, nil)
	files := []upFile{
		{"../../etc/passwd", "1"},
		{"/abs/root.txt", "2"},
		{`C:\Windows\win.ini`, "3"},
		{"a/../../b.txt", "4"},
		{"CON.txt", "5"},
		{"folder./trailing dot.txt ", "6"},
		{"x\x00y.txt", "7"},
		{".env", "8"},
		{"..../...", "9"},
		{strings.Repeat("n", 300) + ".txt", "10"},
		{"same", "11"},
		{"same/inside.txt", "12"},
		{"e\u0301.txt", "13"}, // é written the macOS way
		{"\u00e9.txt", "14"},  // é written the usual way
	}
	id := a.upload(files, map[string]any{"downloadLimit": 0})
	dir, stored := storedFiles(t, a, id)
	for _, rel := range stored {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if !strings.HasPrefix(full, dir+string(filepath.Separator)) {
			t.Errorf("%q escaped the share", rel)
		}
		for _, seg := range strings.Split(rel, "/") {
			if len(seg) > 255 {
				t.Errorf("%q: segment longer than 255 bytes", rel)
			}
			if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
				t.Errorf("%q: trailing dot or space breaks SMB", rel)
			}
			if windowsReserved.MatchString(seg) {
				t.Errorf("%q: reserved Windows name", rel)
			}
		}
	}
	// Every stored file except the metadata can be downloaded by its path.
	var downloadable int
	for _, rel := range stored {
		if rel == ".meta.json" {
			continue
		}
		res := a.do("GET", "/d/"+id+"/f/"+escapePath(rel), nil)
		readAll(t, res)
		if res.StatusCode != 200 {
			t.Errorf("%q: %d", rel, res.StatusCode)
		}
		downloadable++
	}
	// "..../..." has no usable name and is dropped; everything else arrives.
	if want := len(files) - 1; downloadable != want {
		t.Errorf("stored %d files, want %d: %q", downloadable, want, stored)
	}
}

func TestShareInternalsAreNotServed(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{"docs/a.txt", "a"}}, map[string]any{"downloadLimit": 0})
	for _, p := range []string{
		"/f/.meta.json",
		"/f/docs/..%2F.meta.json",
		"/f/..%2F..%2Fconfig.go",
		"/f/docs%5C..%5C.meta.json",
		"/f/docs",
		"/zip/..%2F..%2F.zip",
		"/zip/.zip",
		"/zip/docs%2F..%2F...zip",
	} {
		res := a.do("GET", "/d/"+id+p, nil)
		body := readAll(t, res)
		if res.StatusCode == 200 {
			t.Errorf("%s: served (%d bytes)", p, len(body))
		}
	}
	res := a.do("GET", "/d/"+id+"/all.zip", nil)
	b := []byte(readAll(t, res))
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if strings.Contains(f.Name, ".meta") || strings.Contains(f.Name, "..") || strings.HasPrefix(f.Name, "/") {
			t.Errorf("zip entry %q", f.Name)
		}
	}
}

func TestEmptyFile(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{"empty.txt", ""}, {"full.txt", "x"}}, nil)
	res := a.do("GET", "/d/"+id+"/f/empty.txt", nil)
	if body := readAll(t, res); res.StatusCode != 200 || body != "" {
		t.Errorf("empty file: %d %q", res.StatusCode, body)
	}
}

func TestChunkMisuse(t *testing.T) {
	a := newTestApp(t, nil)
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"a.txt", "hello"}}, nil))
	if res.StatusCode != 201 {
		t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	up := "/api/uploads/" + body["uploadId"].(string)

	patch := func(offset, content string) int {
		r := a.do("PATCH", up+"/0", strings.NewReader(content), "Upload-Offset", offset)
		readAll(t, r)
		return r.StatusCode
	}
	if c := patch("3", "lo"); c != 409 {
		t.Errorf("wrong offset: %d", c)
	}
	if c := patch("-1", "x"); c != 409 {
		t.Errorf("negative offset: %d", c)
	}
	if c := patch("", "x"); c != 409 {
		t.Errorf("missing offset: %d", c)
	}
	if r := a.do("PATCH", up+"/7", strings.NewReader("x"), "Upload-Offset", "0"); r.StatusCode < 400 {
		t.Errorf("file index out of range: %d", r.StatusCode)
	}
	if r := a.do("PATCH", "/api/uploads/notARealUploadIdAtAll1234/0", strings.NewReader("x"), "Upload-Offset", "0"); r.StatusCode < 400 {
		t.Errorf("unknown upload: %d", r.StatusCode)
	}

	// Finishing before every byte arrived must fail and share nothing.
	if c := patch("0", "he"); c != 204 {
		t.Fatalf("first chunk: %d", c)
	}
	if res, _ := a.postJSON(up+"/complete", nil); res.StatusCode < 400 {
		t.Errorf("complete with missing bytes: %d", res.StatusCode)
	}

	// More bytes than declared: the file stops at its size.
	if c := patch("2", "llo, and then some"); c != 413 {
		t.Errorf("too many bytes: %d", c)
	}
	res, body = a.postJSON(up+"/complete", nil)
	if res.StatusCode != 200 {
		t.Fatalf("complete: %d %v", res.StatusCode, body)
	}
	got := readAll(t, a.do("GET", "/d/"+body["id"].(string)+"/f/a.txt", nil))
	if got != "hello" {
		t.Errorf("file = %q", got)
	}
	// The upload is finished: no more writes.
	if c := patch("5", "x"); c < 400 {
		t.Errorf("patch after complete: %d", c)
	}
}

func TestNamesAreEscapedOnPageAndInEmail(t *testing.T) {
	a := newTestApp(t, nil)
	names := []string{
		`x' onmouseover='alert(1)'.txt`,
		`</script><script>alert(1)</script>.txt`,
		`<img src=x onerror=alert(1)>.txt`,
		"{{.Owner}}.txt",
	}
	var files []upFile
	for i, n := range names {
		files = append(files, upFile{n, strconv.Itoa(i)})
	}
	id := a.upload(files, nil)
	page := readAll(t, a.do("GET", "/d/"+id, nil))
	waitFor(t, func() bool { return len(a.mail.all()) > 0 })
	mail := a.mail.all()[0]
	for where, html := range map[string]string{"page": page, "email": mail.html} {
		for _, bad := range []string{"<script>alert", "<img src=x", "onmouseover='alert", "onerror=alert(1)>"} {
			if strings.Contains(html, bad) {
				t.Errorf("%s contains %q", where, bad)
			}
		}
	}
	if !strings.Contains(page, "{{.Owner}}.txt") {
		t.Error("template syntax in a name should show as plain text")
	}
	if strings.ContainsAny(mail.subject, "\r\n") {
		t.Errorf("subject has a line break: %q", mail.subject)
	}
}

func TestDeepFolders(t *testing.T) {
	a := newTestApp(t, nil)
	seg := strings.Repeat("d", 200)
	deep := strings.Repeat(seg+"/", 25) + "bottom.txt" // about 5,000 bytes, past Linux's 4,096
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{deep, "x"}}, nil))
	if msg, _ := body["error"].(string); res.StatusCode != 400 || !strings.Contains(msg, `"bottom.txt" are nested too deeply`) {
		t.Errorf("deep path: %d %v", res.StatusCode, body)
	}
	// Deep but reasonable folders still work.
	ok := strings.Repeat("folder/", 40) + "file.txt"
	id := a.upload([]upFile{{ok, "x"}}, nil)
	if _, stored := storedFiles(t, a, id); len(stored) != 2 {
		t.Errorf("stored %q", stored)
	}
}

func TestOddRequests(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{"a.txt", "a"}}, nil)
	cases := []struct {
		method, path string
		body         string
		ok           func(int) bool
	}{
		{"DELETE", "/d/" + id, "", func(c int) bool { return c == 405 || c == 404 }},
		{"POST", "/d/" + id + "/f/a.txt", "", func(c int) bool { return c == 405 || c == 404 }},
		{"GET", "/d/" + strings.Repeat("A", 5000), "", func(c int) bool { return c == 404 }},
		{"GET", "/d/" + id + "/qr.svg", "", func(c int) bool { return c == 200 }},
		{"GET", "/d/nope/qr.svg", "", func(c int) bool { return c == 404 }},
		{"POST", "/api/uploads", strings.Repeat("[", 100000), func(c int) bool { return c == 400 }},
		{"POST", "/api/uploads", `{"files":[{"path":"a","size":-5}],"expiry":"7d","downloadLimit":10}`, func(c int) bool { return c == 400 }},
		{"POST", "/api/uploads", `{"files":[{"path":"a","size":1}],"expiry":"100y","downloadLimit":10}`, func(c int) bool { return c == 400 }},
		{"POST", "/api/uploads", `{"files":[{"path":"a","size":1}],"expiry":"7d","downloadLimit":-1}`, func(c int) bool { return c == 400 }},
		{"POST", "/api/uploads", `{"files":[],"expiry":"7d","downloadLimit":10}`, func(c int) bool { return c == 400 }},
		{"POST", "/api/uploads", `{"files":[{"path":"../..","size":1}],"expiry":"7d","downloadLimit":10}`, func(c int) bool { return c == 400 }},
	}
	for _, c := range cases {
		res := a.do(c.method, c.path, strings.NewReader(c.body), "Content-Type", "application/json")
		readAll(t, res)
		if !c.ok(res.StatusCode) {
			name := c.path
			if len(name) > 60 {
				name = name[:60] + "..."
			}
			t.Errorf("%s %s %.40s: %d", c.method, name, c.body, res.StatusCode)
		}
	}
	if _, err := os.Stat(filepath.Join(a.srv.cfg.DataDir, "..", "a")); err == nil {
		t.Error("something was written outside DATA_DIR")
	}
}
