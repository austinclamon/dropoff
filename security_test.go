package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientIPUsesProxyAddedEntry(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.2:4000"
	r.Header.Add("X-Forwarded-For", "1.2.3.4, 198.51.100.7") // first entry faked by the visitor
	if got := clientIP(r, true); got != "198.51.100.7" {
		t.Errorf("X-Forwarded-For: got %s", got)
	}
	r.Header.Set("X-Real-IP", "1.2.3.4") // passed through by proxies that don't set it
	if got := clientIP(r, true); got != "198.51.100.7" {
		t.Errorf("X-Real-IP should not win over X-Forwarded-For: got %s", got)
	}
	r.Header.Del("X-Forwarded-For")
	if got := clientIP(r, true); got != "1.2.3.4" {
		t.Errorf("X-Real-IP alone: got %s", got)
	}
	if got := clientIP(r, false); got != "10.0.0.2" {
		t.Errorf("untrusted: got %s", got)
	}
}

func TestOddFileNames(t *testing.T) {
	a := newTestApp(t, nil)
	names := []string{"Résumé final (1).pdf", "#plan? 50%.txt", "folder with space/a&b.txt"}
	var files []upFile
	for i, n := range names {
		files = append(files, upFile{n, strings.Repeat("x", i+1)})
	}
	id := a.upload(files, nil)
	page := readAll(t, a.do("GET", "/d/"+id, nil))
	for _, want := range []string{"Résumé final (1).pdf", "#plan_ 50%.txt", "a&amp;b.txt"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	for i, p := range []string{"Résumé final (1).pdf", "#plan_ 50%.txt", "folder with space/a&b.txt"} {
		var parts []string
		for _, seg := range strings.Split(p, "/") {
			parts = append(parts, url.PathEscape(seg))
		}
		res := a.do("GET", "/d/"+id+"/f/"+strings.Join(parts, "/"), nil)
		if body := readAll(t, res); res.StatusCode != 200 || len(body) != i+1 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
		if cd := res.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
			t.Errorf("%s: Content-Disposition %q", p, cd)
		}
	}
}

func TestSymlinksAreNotFollowed(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{"a.txt", "a"}}, nil)
	dir, _, _ := a.srv.store.Share(id)
	secret := filepath.Join(t.TempDir(), "secret")
	os.MkdirAll(secret, 0o755)
	os.WriteFile(filepath.Join(secret, "key.txt"), []byte("secret"), 0o644)
	if err := os.Symlink(secret, filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks not available:", err)
	}
	os.Symlink(filepath.Join(secret, "key.txt"), filepath.Join(dir, "key.txt"))
	for _, p := range []string{"/d/" + id + "/f/link/key.txt", "/d/" + id + "/f/key.txt", "/d/" + id + "/zip/link.zip"} {
		res := a.do("GET", p, nil)
		if body := readAll(t, res); res.StatusCode == 200 || strings.Contains(body, "secret") {
			t.Errorf("%s served through a link", p)
		}
	}
	if page := readAll(t, a.do("GET", "/d/"+id, nil)); strings.Contains(page, "key.txt") {
		t.Error("links should not be listed")
	}
}

func TestOpenUploadLimitAndIdleReservations(t *testing.T) {
	a := newTestApp(t, map[string]string{"MAX_TOTAL_SIZE": "1KB"})
	for i := range maxOpenPerIP {
		res, body := a.postJSON("/api/uploads", startReq([]upFile{{"a", "x"}}, nil))
		if res.StatusCode != 201 {
			t.Fatalf("upload %d: %d %v", i, res.StatusCode, body)
		}
	}
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"a", "x"}}, nil))
	if res.StatusCode != 429 || body["error"] != msgTooManyOpen {
		t.Fatalf("over the open limit: %d %v", res.StatusCode, body)
	}

	// Idle uploads stop counting, both for the limit and for reserved space.
	a.advance(reservationIdle + time.Minute)
	big := startReq([]upFile{{"big", strings.Repeat("b", 1000)}}, nil)
	if res, body := a.postJSON("/api/uploads", big); res.StatusCode != 201 {
		t.Fatalf("after idle: %d %v", res.StatusCode, body)
	}
}

func TestNoStaticListing(t *testing.T) {
	a := newTestApp(t, nil)
	res := a.do("GET", "/static/", nil)
	if body := readAll(t, res); res.StatusCode != 404 || strings.Contains(body, "app.css") {
		t.Errorf("/static/ listing: %d", res.StatusCode)
	}
	if res := a.do("GET", "/static/app.css", nil); res.StatusCode != 200 {
		t.Errorf("app.css: %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
}

func TestIdleUploadRechecksSpaceOnResume(t *testing.T) {
	a := newTestApp(t, map[string]string{"MAX_TOTAL_SIZE": "1KB"})
	_, first := a.postJSON("/api/uploads", startReq([]upFile{{"a", strings.Repeat("a", 800)}}, nil))
	old := time.Now().Add(-2 * reservationIdle)
	filepath.WalkDir(a.srv.sessionDir(first["uploadId"].(string)), func(p string, _ os.DirEntry, _ error) error {
		return os.Chtimes(p, old, old)
	})
	// The idle upload no longer holds its space, so a second one fits...
	if res, body := a.postJSON("/api/uploads", startReq([]upFile{{"b", strings.Repeat("b", 800)}}, nil)); res.StatusCode != 201 {
		t.Fatalf("second upload: %d %v", res.StatusCode, body)
	}
	// ...and the first can't resume past the cap.
	res := a.do("PATCH", "/api/uploads/"+first["uploadId"].(string)+"/0", strings.NewReader(strings.Repeat("a", 800)), "Upload-Offset", "0")
	if body := readAll(t, res); res.StatusCode != 507 || !strings.Contains(body, msgStorageFull) {
		t.Fatalf("resume over the cap: %d %s", res.StatusCode, body)
	}
}

func TestPasswordLimitIsMarked(t *testing.T) {
	a := newTestApp(t, map[string]string{"UPLOAD_PASSWORD": "right"})
	var body map[string]any
	for range 11 {
		_, body = a.postJSON("/api/uploads", startReq([]upFile{{"a", "x"}}, map[string]any{"password": "wrong"}))
	}
	if body["error"] != msgTooManyAttempts || body["password"] != true {
		t.Fatalf("got %v", body)
	}
}

// A Range header must not be a way around the download limit.
func TestRangeCannotSkipDownloadCount(t *testing.T) {
	a := newTestApp(t, map[string]string{"TRUSTED_PROXY": "true", "DOWNLOAD_LIMIT_OPTIONS": "1,3,10,0"})
	id := a.upload([]upFile{{"a.txt", "hello world"}}, map[string]any{"downloadLimit": 3, "expiry": "1h"})
	from := func(ip, rng string) *http.Response {
		if rng == "" {
			return a.do("GET", "/d/"+id+"/f/a.txt", nil, "CF-Connecting-IP", ip)
		}
		return a.do("GET", "/d/"+id+"/f/a.txt", nil, "CF-Connecting-IP", ip, "Range", rng)
	}

	// Ranges from addresses that never started the file count as downloads.
	for i, rng := range []string{"bytes=-100", "bytes=1-"} {
		res := from(fmt.Sprintf("203.0.113.%d", i+1), rng)
		readAll(t, res)
		if res.StatusCode != 206 {
			t.Fatalf("%s: %d", rng, res.StatusCode)
		}
	}
	if n := shareMeta(t, a, id).Downloads; n != 2 {
		t.Fatalf("downloads = %d; want 2", n)
	}

	// A real download, then resuming it from the same address: not counted.
	readAll(t, from("198.51.100.4", ""))
	if res := from("198.51.100.4", "bytes=6-"); res.StatusCode != 206 || readAll(t, res) != "world" {
		t.Fatalf("resume: %d", res.StatusCode)
	}
	if n := shareMeta(t, a, id).Downloads; n != 3 {
		t.Fatalf("downloads = %d; want 3", n)
	}

	// Limit reached: the starter may still resume, nobody else gets a range.
	if res := from("198.51.100.4", "bytes=-5"); res.StatusCode != 206 || readAll(t, res) != "world" {
		t.Errorf("resume after limit: %d", res.StatusCode)
	}
	res := from("192.0.2.77", "bytes=-100")
	readAll(t, res)
	if res.StatusCode != 410 {
		t.Errorf("stranger's range after limit: %d", res.StatusCode)
	}
}

// The team email's delete link: opening it only asks, the button deletes,
// and the key is required and never shown to the uploader.
func TestDeleteLink(t *testing.T) {
	a := newTestApp(t, nil)
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"bad.exe", "MZ"}}, nil))
	if res.StatusCode != 201 {
		t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	up := "/api/uploads/" + body["uploadId"].(string)
	a.do("PATCH", up+"/0", strings.NewReader("MZ"), "Upload-Offset", "0").Body.Close()
	res = a.do("POST", up+"/complete", nil)
	done := readAll(t, res)
	if strings.Contains(done, "delete") || strings.Contains(done, "key") {
		t.Errorf("completion response reveals the delete link: %s", done)
	}
	var out struct{ ID string }
	json.Unmarshal([]byte(done), &out)
	id := out.ID

	waitFor(t, func() bool { return len(a.mail.all()) > 0 })
	mail := a.mail.all()[0]
	i := strings.Index(mail.text, "https://files.example.com/d/"+id+"/delete?key=")
	if i < 0 || !strings.Contains(mail.html, "Delete these files") {
		t.Fatalf("no delete link in email:\n%s", mail.text)
	}
	link := strings.Fields(mail.text[i:])[0]
	page := strings.TrimPrefix(link, "https://files.example.com")
	key := page[strings.Index(page, "key=")+4:]

	if strings.Contains(readAll(t, a.do("GET", "/d/"+id, nil)), "delete") {
		t.Error("download page mentions delete")
	}
	// Opening the link (what email scanners do) deletes nothing.
	for range 3 {
		res := a.do("GET", page, nil)
		if body := readAll(t, res); res.StatusCode != 200 || !strings.Contains(body, "Delete these files?") || !strings.Contains(body, "1 file (2 bytes)") {
			t.Fatalf("delete page: %d", res.StatusCode)
		}
	}
	if _, _, ok := a.srv.store.Share(id); !ok {
		t.Fatal("opening the link deleted the share")
	}
	// Wrong, missing, or someone else's key: nothing happens.
	other := a.upload([]upFile{{"x.txt", "x"}}, nil)
	for _, p := range []string{
		"/d/" + id + "/delete",
		"/d/" + id + "/delete?key=",
		"/d/" + id + "/delete?key=" + strings.Repeat("A", 32),
		"/d/" + other + "/delete?key=" + key,
	} {
		res := a.do("GET", p, nil)
		if body := readAll(t, res); res.StatusCode != 404 || strings.Contains(body, "Delete these files?") {
			t.Errorf("GET %s: %d", p, res.StatusCode)
		}
	}
	post := func(shareID, k string) *http.Response {
		return a.do("POST", "/d/"+shareID+"/delete", strings.NewReader(url.Values{"key": {k}}.Encode()),
			"Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range [][2]string{{id, ""}, {id, "wrong"}, {other, key}} {
		res := post(c[0], c[1])
		readAll(t, res)
		if res.StatusCode != 404 {
			t.Errorf("POST %s with key %q: %d", c[0], c[1], res.StatusCode)
		}
	}
	if _, _, ok := a.srv.store.Share(other); !ok {
		t.Fatal("another share was deleted")
	}

	// The button deletes, even after the link has expired or been used up.
	a.advance(8 * 24 * time.Hour)
	res = post(id, key)
	if body := readAll(t, res); res.StatusCode != 200 || !strings.Contains(body, "Files deleted") {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	if _, _, ok := a.srv.store.Share(id); ok {
		t.Error("share still there")
	}
	for _, p := range []string{"/d/" + id, "/d/" + id + "/f/bad.exe", page} {
		res := a.do("GET", p, nil)
		readAll(t, res)
		if res.StatusCode != 404 {
			t.Errorf("after delete %s: %d", p, res.StatusCode)
		}
	}
}
