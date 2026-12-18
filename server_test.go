package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeMailer struct {
	mu   sync.Mutex
	sent []sentMail
}

type sentMail struct {
	to                  []string
	subject, html, text string
}

func (f *fakeMailer) Send(to []string, subject, html, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMail{to, subject, html, text})
	return nil
}

func (f *fakeMailer) all() []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMail(nil), f.sent...)
}

type testApp struct {
	t      *testing.T
	srv    *Server
	ts     *httptest.Server
	mail   *fakeMailer
	clock  time.Time
	clockM sync.Mutex
}

func newTestApp(t *testing.T, env map[string]string) *testApp {
	t.Helper()
	base := map[string]string{
		"BASE_URL":      "https://files.example.com",
		"DATA_DIR":      t.TempDir(),
		"SMTP_HOST":     "smtp.example.com",
		"SMTP_FROM":     "Dropoff <no-reply@example.com>",
		"NOTIFY_EMAILS": "team@example.com",
		// Tests use Unlimited (0), which is no longer a default choice.
		"DOWNLOAD_LIMIT_OPTIONS": "1,5,10,0",
	}
	for k, v := range env {
		base[k] = v
	}
	cfg, err := LoadConfig(envFrom(base))
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(cfg.DataDir, cfg.Location)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	a := &testApp{t: t, srv: srv, mail: &fakeMailer{}, clock: time.Now()}
	srv.mailer = a.mail
	srv.now = func() time.Time { a.clockM.Lock(); defer a.clockM.Unlock(); return a.clock }
	a.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(a.ts.Close)
	return a
}

func (a *testApp) advance(d time.Duration) {
	a.clockM.Lock()
	a.clock = a.clock.Add(d)
	a.clockM.Unlock()
}

func (a *testApp) do(method, path string, body io.Reader, headers ...string) *http.Response {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.ts.URL+path, body)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	return res
}

func (a *testApp) postJSON(path string, v any) (*http.Response, map[string]any) {
	a.t.Helper()
	b, _ := json.Marshal(v)
	res := a.do("POST", path, bytes.NewReader(b), "Content-Type", "application/json")
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res, out
}

type upFile struct {
	path    string
	content string
}

func startReq(files []upFile, extra map[string]any) map[string]any {
	list := []map[string]any{}
	for _, f := range files {
		list = append(list, map[string]any{"path": f.path, "size": len(f.content)})
	}
	req := map[string]any{"expiry": "7d", "downloadLimit": 10, "files": list}
	for k, v := range extra {
		req[k] = v
	}
	return req
}

// upload runs a whole upload and returns the share ID.
func (a *testApp) upload(files []upFile, extra map[string]any) string {
	a.t.Helper()
	res, body := a.postJSON("/api/uploads", startReq(files, extra))
	if res.StatusCode != 201 {
		a.t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	id := body["uploadId"].(string)
	accepted := body["files"].([]any)
	for n, f := range accepted {
		idx := int(f.(map[string]any)["index"].(float64))
		content := files[idx].content
		if content == "" {
			continue
		}
		r := a.do("PATCH", "/api/uploads/"+id+"/"+strconv.Itoa(n), strings.NewReader(content), "Upload-Offset", "0")
		r.Body.Close()
		if r.StatusCode != 204 {
			a.t.Fatalf("patch %d: %d", n, r.StatusCode)
		}
	}
	res, body = a.postJSON("/api/uploads/"+id+"/complete", nil)
	if res.StatusCode != 200 {
		a.t.Fatalf("complete: %d %v", res.StatusCode, body)
	}
	return body["id"].(string)
}

func readAll(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestUploadAndDownload(t *testing.T) {
	a := newTestApp(t, nil)
	files := []upFile{
		{"contract.pdf", "PDF-CONTENT"},
		{"drone/DJI_0001.MP4", strings.Repeat("v", 5000)},
		{"drone/notes.txt", "notes"},
		{"drone/.DS_Store", "junk"},
		{"empty.txt", ""},
	}
	id := a.upload(files, nil)
	if len(id) != 12 {
		t.Fatalf("share id %q", id)
	}

	// Folder on disk: date_id, with original names and a .meta.json.
	entries, _ := os.ReadDir(a.srv.store.dir)
	var folder string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_"+id) {
			folder = e.Name()
		}
	}
	if !strings.HasPrefix(folder, a.srv.now().In(a.srv.cfg.Location).Format("2006-01-02")) {
		t.Fatalf("folder %q", folder)
	}
	dir := filepath.Join(a.srv.store.dir, folder)
	if b, _ := os.ReadFile(filepath.Join(dir, "drone", "notes.txt")); string(b) != "notes" {
		t.Errorf("notes.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "drone", ".DS_Store")); err == nil {
		t.Error(".DS_Store should be skipped")
	}
	if _, err := os.Stat(filepath.Join(dir, "empty.txt")); err != nil {
		t.Error("empty files should be kept")
	}

	// Download page lists the files and the downloads left.
	page := readAll(t, a.do("GET", "/d/"+id, nil))
	for _, want := range []string{"Files shared with you", "contract.pdf", "DJI_0001.MP4", "10 of 10 downloads left", "4 files"} {
		if !strings.Contains(page, want) {
			t.Errorf("download page missing %q", want)
		}
	}

	// Single file download, then a resume that doesn't count.
	res := a.do("GET", "/d/"+id+"/f/contract.pdf", nil)
	if got := readAll(t, res); got != "PDF-CONTENT" {
		t.Errorf("file body %q", got)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type %q", ct)
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Errorf("Content-Disposition %q", cd)
	}
	res = a.do("GET", "/d/"+id+"/f/contract.pdf", nil, "Range", "bytes=4-")
	if res.StatusCode != 206 || readAll(t, res) != "CONTENT" {
		t.Errorf("range: %d", res.StatusCode)
	}
	a.do("HEAD", "/d/"+id+"/f/contract.pdf", nil).Body.Close()

	m := shareMeta(t, a, id)
	if m.Downloads != 1 {
		t.Errorf("downloads = %d; want 1 (resume and HEAD don't count)", m.Downloads)
	}

	// Zip of a folder.
	res = a.do("GET", "/d/"+id+"/zip/drone.zip", nil)
	zb := []byte(readAll(t, res))
	zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "DJI_0001.MP4,notes.txt" {
		t.Errorf("zip entries %v", names)
	}
	if shareMeta(t, a, id).Downloads != 2 {
		t.Error("folder zip should count")
	}

	// Email sent with the link and details.
	waitFor(t, func() bool { return len(a.mail.all()) == 1 })
	mail := a.mail.all()[0]
	if mail.subject != "New upload: 4 files (4.9 KB)" {
		t.Errorf("subject %q", mail.subject)
	}
	for _, want := range []string{"https://files.example.com/d/" + id, "drone/", "(2 files)", "Server folder", folder} {
		if !strings.Contains(mail.html, want) || !strings.Contains(mail.text, want) {
			t.Errorf("email missing %q", want)
		}
	}

	// Path tricks are refused.
	for _, p := range []string{"/d/" + id + "/f/.meta.json", "/d/" + id + "/f/..%2f..%2fx", "/d/" + id + "/f/..%5c..%5cx", "/d/" + id + "/zip/..%2f.zip"} {
		res := a.do("GET", p, nil)
		res.Body.Close()
		if res.StatusCode == 200 {
			t.Errorf("%s served", p)
		}
	}
}

func shareMeta(t *testing.T, a *testApp, id string) *Meta {
	t.Helper()
	_, m, ok := a.srv.store.Share(id)
	if !ok {
		t.Fatalf("share %s not found", id)
	}
	return m
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 100 {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func TestDownloadLimitAndExpiry(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{"a.txt", "hello"}}, map[string]any{"downloadLimit": 1, "expiry": "1h"})

	if res := a.do("GET", "/d/"+id+"/f/a.txt", nil); res.StatusCode != 200 {
		t.Fatalf("first download: %d", res.StatusCode)
	} else {
		readAll(t, res)
	}
	// Limit reached: page and new downloads are gone (410), resume still works.
	for _, p := range []string{"/d/" + id, "/d/" + id + "/f/a.txt", "/d/" + id + "/all.zip"} {
		res := a.do("GET", p, nil)
		body := readAll(t, res)
		if res.StatusCode != 410 || !strings.Contains(body, "This link is no longer available") {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
	res := a.do("GET", "/d/"+id+"/f/a.txt", nil, "Range", "bytes=2-")
	if res.StatusCode != 206 || readAll(t, res) != "llo" {
		t.Errorf("resume after limit: %d", res.StatusCode)
	}
	a.advance(61 * time.Minute)
	res = a.do("GET", "/d/"+id+"/f/a.txt", nil, "Range", "bytes=2-")
	readAll(t, res)
	if res.StatusCode != 410 {
		t.Errorf("resume after grace: %d", res.StatusCode)
	}

	// Unknown share: same page, 404.
	res = a.do("GET", "/d/ZZZZZZZZZZZZ", nil)
	if body := readAll(t, res); res.StatusCode != 404 || !strings.Contains(body, "This link is no longer available") {
		t.Errorf("unknown share: %d", res.StatusCode)
	}

	// Expiry by time.
	id2 := a.upload([]upFile{{"b.txt", "b"}}, map[string]any{"downloadLimit": 0, "expiry": "1h"})
	a.advance(time.Hour)
	res = a.do("GET", "/d/"+id2, nil)
	readAll(t, res)
	if res.StatusCode != 410 {
		t.Errorf("expired page: %d", res.StatusCode)
	}
}

func TestResumeUpload(t *testing.T) {
	a := newTestApp(t, nil)
	content := strings.Repeat("0123456789", 100)
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"big.bin", content}}, nil))
	if res.StatusCode != 201 {
		t.Fatalf("start %d", res.StatusCode)
	}
	id := body["uploadId"].(string)
	url := "/api/uploads/" + id + "/0"

	r := a.do("PATCH", url, strings.NewReader(content[:300]), "Upload-Offset", "0")
	r.Body.Close()
	if r.StatusCode != 204 || r.Header.Get("Upload-Offset") != "300" {
		t.Fatalf("first chunk: %d %s", r.StatusCode, r.Header.Get("Upload-Offset"))
	}
	// A stale offset is refused with the real one.
	r = a.do("PATCH", url, strings.NewReader(content[:300]), "Upload-Offset", "0")
	r.Body.Close()
	if r.StatusCode != 409 || r.Header.Get("Upload-Offset") != "300" {
		t.Fatalf("stale chunk: %d %s", r.StatusCode, r.Header.Get("Upload-Offset"))
	}
	// Completing early is refused.
	if res, _ := a.postJSON("/api/uploads/"+id+"/complete", nil); res.StatusCode != 409 {
		t.Fatalf("early complete: %d", res.StatusCode)
	}
	// After a "restart": a new server on the same folder picks it up.
	cfg := a.srv.cfg
	store, _ := NewStore(cfg.DataDir, cfg.Location)
	srv2, _ := NewServer(cfg, store)
	srv2.mailer = a.mail
	a.ts.Close()
	a.ts = httptest.NewServer(srv2.Handler())
	a.srv = srv2

	r = a.do("HEAD", url, nil)
	r.Body.Close()
	if r.Header.Get("Upload-Offset") != "300" {
		t.Fatalf("HEAD offset %q", r.Header.Get("Upload-Offset"))
	}
	r = a.do("PATCH", url, strings.NewReader(content[300:]), "Upload-Offset", "300")
	r.Body.Close()
	if r.StatusCode != 204 {
		t.Fatalf("second chunk: %d", r.StatusCode)
	}
	// Sending more than declared is refused.
	r = a.do("PATCH", url, strings.NewReader("extra"), "Upload-Offset", "1000")
	r.Body.Close()
	if r.StatusCode != 413 {
		t.Errorf("overflow: %d", r.StatusCode)
	}
	res, body = a.postJSON("/api/uploads/"+id+"/complete", nil)
	if res.StatusCode != 200 {
		t.Fatalf("complete: %d %v", res.StatusCode, body)
	}
	got := readAll(t, a.do("GET", "/d/"+body["id"].(string)+"/f/big.bin", nil))
	if got != content {
		t.Error("content mismatch after resume")
	}
}

func TestUploadChecks(t *testing.T) {
	a := newTestApp(t, map[string]string{
		"UPLOAD_PASSWORD":      "s3cret",
		"MAX_UPLOAD_SIZE":      "1KB",
		"MAX_FILES_PER_UPLOAD": "2",
	})
	files := []upFile{{"a.txt", "a"}}

	res, body := a.postJSON("/api/uploads", startReq(files, map[string]any{"password": "nope"}))
	if res.StatusCode != 401 || body["error"] != msgWrongPassword {
		t.Errorf("wrong password: %d %v", res.StatusCode, body)
	}
	res, body = a.postJSON("/api/uploads", startReq(files, map[string]any{"password": "s3cret", "expiry": "3d"}))
	if res.StatusCode != 400 {
		t.Errorf("unlisted expiry: %d %v", res.StatusCode, body)
	}
	res, body = a.postJSON("/api/uploads", startReq([]upFile{{"a", "1"}, {"b", "2"}, {"c", "3"}}, map[string]any{"password": "s3cret"}))
	if res.StatusCode != 413 || !strings.Contains(body["error"].(string), "This upload has 3 files. The limit is 2 per upload.") {
		t.Errorf("too many files: %d %v", res.StatusCode, body)
	}
	res, body = a.postJSON("/api/uploads", startReq([]upFile{{"a", strings.Repeat("x", 2000)}}, map[string]any{"password": "s3cret"}))
	if res.StatusCode != 413 || body["error"] != "This upload is 2 KB. The limit is 1 KB per upload." {
		t.Errorf("too large: %d %v", res.StatusCode, body)
	}
	if id := a.upload(files, map[string]any{"password": "s3cret"}); id == "" {
		t.Error("upload with password failed")
	}

	// Password check endpoint and rate limit (10 wrong per 15 minutes).
	if res, _ := a.postJSON("/api/password", map[string]any{"password": "s3cret"}); res.StatusCode != 204 {
		t.Errorf("password check: %d", res.StatusCode)
	}
	for range 9 { // one wrong attempt already made above
		a.postJSON("/api/password", map[string]any{"password": "bad"})
	}
	res, body = a.postJSON("/api/password", map[string]any{"password": "s3cret"})
	if res.StatusCode != 429 || body["error"] != msgTooManyAttempts {
		t.Errorf("rate limit: %d %v", res.StatusCode, body)
	}
	a.advance(16 * time.Minute)
	if res, _ := a.postJSON("/api/password", map[string]any{"password": "s3cret"}); res.StatusCode != 204 {
		t.Errorf("after window: %d", res.StatusCode)
	}
}

func TestStorageCap(t *testing.T) {
	a := newTestApp(t, map[string]string{"MAX_TOTAL_SIZE": "100B"})
	a.upload([]upFile{{"a.bin", strings.Repeat("a", 60)}}, nil)

	// An upload in progress reserves its space.
	res, _ := a.postJSON("/api/uploads", startReq([]upFile{{"b.bin", strings.Repeat("b", 30)}}, nil))
	if res.StatusCode != 201 {
		t.Fatalf("second upload: %d", res.StatusCode)
	}
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"c.bin", strings.Repeat("c", 20)}}, nil))
	if res.StatusCode != 507 || body["error"] != msgStorageFull {
		t.Fatalf("over cap: %d %v", res.StatusCode, body)
	}
	waitFor(t, func() bool {
		for _, m := range a.mail.all() {
			if m.subject == "Action needed: storage is full" {
				return true
			}
		}
		return false
	})
	// Only one storage-full email per 6 hours.
	a.postJSON("/api/uploads", startReq([]upFile{{"d.bin", strings.Repeat("d", 50)}}, nil))
	time.Sleep(100 * time.Millisecond)
	count := 0
	for _, m := range a.mail.all() {
		if m.subject == "Action needed: storage is full" {
			count++
			if !strings.Contains(m.html, "90 bytes of 100 bytes used") || !strings.Contains(m.text, "Limit set by MAX_TOTAL_SIZE") {
				t.Errorf("storage email content:\n%s", m.text)
			}
		}
	}
	if count != 1 {
		t.Errorf("storage-full emails = %d; want 1", count)
	}
}

func TestPagesAndHeaders(t *testing.T) {
	a := newTestApp(t, map[string]string{"BRAND_NAME": "Acme Files", "UPLOAD_PASSWORD": "x", "TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_KEY": "secret"})
	res := a.do("GET", "/", nil)
	page := readAll(t, res)
	for _, want := range []string{"Share files", "Acme Files", "Up to 10 GB and 1,000 files per upload", "Enter the upload password",
		"Contact Acme Files.", "Acme Files has been notified", `href="https://github.com/austinclamon/dropoff" target="_blank" rel="noopener noreferrer">Powered by Dropoff</a>`, `data-theme="dark"`, `<option value="7d" selected>7 days</option>`, `<meta name="robots" content="noindex, nofollow">`} {
		if !strings.Contains(page, want) {
			t.Errorf("upload page missing %q", want)
		}
	}
	h := res.Header
	if h.Get("X-Robots-Tag") != "noindex, nofollow" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", h)
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "https://challenges.cloudflare.com") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP %q", csp)
	}
	if body := readAll(t, a.do("GET", "/robots.txt", nil)); body != "User-agent: *\nDisallow: /\n" {
		t.Errorf("robots %q", body)
	}
	if res := a.do("GET", "/static/theme.css", nil); !strings.Contains(readAll(t, res), "--brand:#2563EB") {
		t.Error("theme.css")
	}
	if res := a.do("GET", "/healthz", nil); readAll(t, res) != "ok\n" {
		t.Error("healthz")
	}
	res = a.do("GET", "/nope", nil)
	if readAll(t, res); res.StatusCode != 404 {
		t.Errorf("404 page: %d", res.StatusCode)
	}
}

func TestTurnstileRequired(t *testing.T) {
	verify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		json.NewEncoder(w).Encode(map[string]bool{"success": r.PostForm.Get("response") == "good-token"})
	}))
	defer verify.Close()
	a := newTestApp(t, map[string]string{"TURNSTILE_SITE_KEY": "site", "TURNSTILE_SECRET_KEY": "secret"})
	a.srv.turnstileURL = verify.URL

	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"a", "a"}}, map[string]any{"turnstile": "bad"}))
	if res.StatusCode != 403 || body["error"] != msgTurnstile {
		t.Errorf("bad token: %d %v", res.StatusCode, body)
	}
	if id := a.upload([]upFile{{"a", "a"}}, map[string]any{"turnstile": "good-token"}); id == "" {
		t.Error("good token refused")
	}
}

func TestCancelUpload(t *testing.T) {
	a := newTestApp(t, nil)
	_, body := a.postJSON("/api/uploads", startReq([]upFile{{"a", "abc"}}, nil))
	id := body["uploadId"].(string)
	a.do("DELETE", "/api/uploads/"+id, nil).Body.Close()
	if _, err := os.Stat(filepath.Join(a.srv.store.dir, incomingDir, id)); !os.IsNotExist(err) {
		t.Error("incoming folder should be removed")
	}
}

func TestHealthcheckCommand(t *testing.T) {
	a := newTestApp(t, nil)
	ts := httptest.NewServer(a.srv.Handler())
	defer ts.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(ts.URL, "http://"))
	if err := healthcheck(port); err != nil {
		t.Errorf("healthy server: %v", err)
	}
	for _, bad := range []string{"0", "70000", "abc", "-1"} {
		if healthcheck(bad) == nil {
			t.Errorf("PORT %q should fail", bad)
		}
	}
	ts.Close()
	if healthcheck(port) == nil {
		t.Error("stopped server should fail")
	}
}
