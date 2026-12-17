package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const secretMark = "TOP-SECRET-MARK"

// rawRequest sends the path exactly as written, with no cleaning or
// re-encoding by an HTTP client, and returns the status and body.
func rawRequest(t *testing.T, a *testApp, method, target string) (int, string) {
	t.Helper()
	u, _ := url.Parse(a.ts.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nUpload-Offset: 0\r\nContent-Length: 1\r\nConnection: close\r\n\r\nx", method, target, u.Host)
	res, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		return 0, ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// Plant secrets everywhere a request must never reach, then throw every
// traversal trick at every route that touches the disk.
func TestNoWayOutOfAuthorizedAreas(t *testing.T) {
	a := newTestApp(t, nil)
	data := a.srv.cfg.DataDir
	mine := a.upload([]upFile{{"docs/a.txt", "mine"}}, map[string]any{"downloadLimit": 0})
	other := a.upload([]upFile{{"other.txt", secretMark}}, map[string]any{"downloadLimit": 0})
	otherDir, _, _ := a.srv.store.Share(other)

	// Someone else's upload still in progress.
	res, body := a.postJSON("/api/uploads", startReq([]upFile{{"pending.txt", secretMark}}, map[string]any{"downloadLimit": 0}))
	if res.StatusCode != 201 {
		t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	pendingID := body["uploadId"].(string)
	a.do("PATCH", "/api/uploads/"+pendingID+"/0", strings.NewReader(secretMark), "Upload-Offset", "0").Body.Close()

	planted := []string{
		filepath.Join(data, "secret.txt"),
		filepath.Join(data, ".incoming", "secret.txt"),
		filepath.Join(filepath.Dir(data), "outside-secret.txt"),
	}
	for _, p := range planted {
		if err := os.WriteFile(p, []byte(secretMark), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	otherFolder := filepath.Base(otherDir)

	tricks := []string{
		"..", "../", "../..", "../../..",
		"%2e%2e", "%2e%2e%2f", "..%2f", "..%2F..%2F", "%2e%2e%2f%2e%2e%2f",
		"..%5c", "..%5c..%5c", "..\\..\\",
		"%252e%252e%252f", "%25%32%65%25%32%65%25%32%66",
		"%c0%ae%c0%ae%c0%af", "%e0%80%ae%e0%80%ae/",
		"%ef%bc%8e%ef%bc%8e%ef%bc%8f", // fullwidth ../
		"....//", "...//...//", ".%2e/", "%2e./",
		"..%00/", "%00", "..;/",
		"/", "//", "%2f", "%2fetc%2fpasswd", "/etc/passwd", "C:%5cWindows%5cwin.ini",
		".incoming", ".incoming/", ".meta.json", ".upload.json",
		"secret.txt", "../secret.txt", "..%2fsecret.txt", "..%2f..%2foutside-secret.txt",
		"../.incoming/secret.txt", "..%2f.incoming%2fsecret.txt",
		"../" + otherFolder + "/other.txt", "..%2f" + otherFolder + "%2fother.txt",
		"../.incoming/" + pendingID + "/pending.txt",
		"..%2f.incoming%2f" + pendingID + "%2fpending.txt",
	}

	var targets []string
	for _, tr := range tricks {
		targets = append(targets,
			"/d/"+tr,
			"/d/"+tr+"/f/other.txt",
			"/d/"+mine+"/f/"+tr,
			"/d/"+mine+"/f/docs/"+tr,
			"/d/"+mine+"/f/"+tr+"/secret.txt",
			"/d/"+mine+"/zip/"+tr,
			"/d/"+mine+"/zip/"+tr+".zip",
			"/d/"+mine+"/zip/docs/"+tr+".zip",
			"/d/"+tr+"/all.zip",
			"/d/"+tr+"/qr.svg",
			"/d/"+tr+"/files?from=0",
			"/d/"+mine+"/files?from=0&folder="+tr,
			"/d/"+mine+"/files?from=0&folder=docs/"+tr,
			"/d/"+mine+"/f/"+tr+"/.meta.json",
			"/d/"+mine+"/f/.meta.json",
			"/d/"+tr+"/report",
			"/d/"+tr+"/keep?key=x",
			"/d/"+tr+"/delete?key=x",
			"/static/"+tr,
			"/static/"+tr+"/main.go",
			"/"+tr,
		)
	}
	for _, target := range targets {
		for _, method := range []string{"GET", "HEAD"} {
			code, body := rawRequest(t, a, method, target)
			if strings.Contains(body, secretMark) {
				t.Errorf("%s %s leaked a secret (%d)", method, target, code)
			}
			if strings.Contains(body, "package main") {
				t.Errorf("%s %s leaked source code (%d)", method, target, code)
			}
			if strings.Contains(target, "/zip/") && code == 200 && method == "GET" && !strings.Contains(target, "docs") {
				t.Errorf("%s %s served a zip", method, target)
			}
		}
	}

	// Upload routes: escapes in the upload ID or file number.
	for _, tr := range tricks {
		for _, target := range []string{
			"/api/uploads/" + tr,
			"/api/uploads/" + tr + "/0",
			"/api/uploads/" + pendingID + "/" + tr,
			"/api/uploads/" + tr + "/complete",
			"/api/uploads/" + tr + "/pack",
			"/api/uploads/" + tr + "/sizes",
		} {
			for _, method := range []string{"PATCH", "HEAD", "POST", "DELETE"} {
				if code, body := rawRequest(t, a, method, target); strings.Contains(body, secretMark) || (code >= 200 && code < 300 && method != "DELETE") {
					t.Errorf("%s %s: %d", method, target, code)
				}
			}
		}
	}

	// Nothing planted was changed or removed, and nothing new appeared outside DATA_DIR.
	for _, p := range planted {
		if b, err := os.ReadFile(p); err != nil || string(b) != secretMark {
			t.Errorf("%s was changed or removed", p)
		}
	}
	if b, err := os.ReadFile(filepath.Join(otherDir, "other.txt")); err != nil || string(b) != secretMark {
		t.Error("the other share was changed or removed")
	}
	if _, _, err := a.srv.loadSession(pendingID); err != nil {
		t.Error("the other upload in progress was canceled")
	}
	entries, _ := os.ReadDir(filepath.Dir(data))
	for _, e := range entries {
		if n := e.Name(); n != filepath.Base(data) && n != "outside-secret.txt" {
			t.Errorf("unexpected entry next to DATA_DIR: %s", n)
		}
	}

	// The legitimate requests still work.
	if code, body := rawRequest(t, a, "GET", "/d/"+mine+"/f/docs/a.txt"); code != 200 || body != "mine" {
		t.Errorf("own file: %d %q", code, body)
	}
}

// Links planted inside a share by someone with access to the disk must
// never be followed: not as a file, a folder, a zip root, or a share.
func TestPlantedLinksAreNeverFollowed(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{"docs/a.txt", "a"}}, map[string]any{"downloadLimit": 0})
	dir, _, _ := a.srv.store.Share(id)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "key.txt"), []byte(secretMark), 0o644)
	os.WriteFile(filepath.Join(outside, metaFile), []byte(`{"id":"LINKLINKLINK"}`), 0o644)

	if err := os.Symlink(outside, filepath.Join(dir, "docs", "linkdir")); err != nil {
		t.Skip("symlinks not available:", err)
	}
	os.Symlink(filepath.Join(outside, "key.txt"), filepath.Join(dir, "docs", "key.txt"))
	os.Symlink(outside, filepath.Join(dir, "rootlink"))
	// A whole share folder that is really a link to somewhere else.
	os.Symlink(outside, filepath.Join(a.srv.cfg.DataDir, "2026-01-01_LINKLINKLINK"))

	for _, p := range []string{
		"/d/" + id + "/f/docs/linkdir/key.txt",
		"/d/" + id + "/f/docs/key.txt",
		"/d/" + id + "/f/rootlink/key.txt",
		"/d/" + id + "/zip/rootlink.zip",
		"/d/" + id + "/zip/docs/linkdir.zip",
		"/d/" + id + "/zip/docs.zip",
		"/d/" + id + "/all.zip",
		"/d/" + id,
		"/d/LINKLINKLINK",
		"/d/LINKLINKLINK/f/key.txt",
		"/d/LINKLINKLINK/all.zip",
	} {
		code, body := rawRequest(t, a, "GET", p)
		if strings.Contains(body, secretMark) || strings.Contains(body, "key.txt") {
			t.Errorf("%s followed a link (%d)", p, code)
		}
	}
}
