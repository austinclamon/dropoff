package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// startUpload begins an upload and returns its ID and the files' numbers by path.
func (a *testApp) startUpload(files []upFile) (string, map[string]int) {
	a.t.Helper()
	res, body := a.postJSON("/api/uploads", startReq(files, nil))
	if res.StatusCode != 201 {
		a.t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	nums := map[string]int{}
	for n, f := range body["files"].([]any) {
		nums[f.(map[string]any)["path"].(string)] = n
	}
	return body["uploadId"].(string), nums
}

type packPart struct {
	name    string // the part's name: normally a file number
	content string
}

// packBody builds a multipart pack, gzipped when asked.
func packBody(t *testing.T, parts []packPart, gz bool) (io.Reader, string) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, p := range parts {
		w, err := mw.CreateFormFile(p.name, "file")
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, p.content)
	}
	mw.Close()
	if !gz {
		return &b, mw.FormDataContentType()
	}
	return bytes.NewReader(gzipped(b.Bytes())), mw.FormDataContentType()
}

func gzipped(data []byte) []byte {
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	zw.Write(data)
	zw.Close()
	return out.Bytes()
}

func (a *testApp) sendPack(id string, parts []packPart, gz bool) int {
	a.t.Helper()
	body, ctype := packBody(a.t, parts, gz)
	headers := []string{"Content-Type", ctype}
	if gz {
		headers = append(headers, "Content-Encoding", "gzip")
	}
	res := a.do("POST", "/api/uploads/"+id+"/pack", body, headers...)
	res.Body.Close()
	return res.StatusCode
}

func (a *testApp) complete(id string) (int, map[string]any) {
	a.t.Helper()
	res, body := a.postJSON("/api/uploads/"+id+"/complete", nil)
	return res.StatusCode, body
}

func TestPackUpload(t *testing.T) {
	a := newTestApp(t, nil)
	files := []upFile{{"docs/a.txt", "alpha"}, {"docs/b.txt", "bravo"}, {".env", "SECRET=1"}, {"big.txt", strings.Repeat("x", 3000)}}
	id, n := a.startUpload(files)
	if code := a.sendPack(id, []packPart{{strconv.Itoa(n["docs/a.txt"]), "alpha"}, {strconv.Itoa(n[".env"]), "SECRET=1"}}, false); code != 204 {
		t.Fatalf("pack: %d", code)
	}
	if code := a.sendPack(id, []packPart{{strconv.Itoa(n["docs/b.txt"]), "bravo"}, {strconv.Itoa(n["big.txt"]), strings.Repeat("x", 3000)}}, true); code != 204 {
		t.Fatalf("gzipped pack: %d", code)
	}
	// The same pack again is harmless.
	if code := a.sendPack(id, []packPart{{strconv.Itoa(n["docs/a.txt"]), "alpha"}}, false); code != 204 {
		t.Fatalf("pack again: %d", code)
	}
	code, body := a.complete(id)
	if code != 200 {
		t.Fatalf("complete: %d %v", code, body)
	}
	share := body["id"].(string)
	for _, f := range files {
		if got := readAll(t, a.do("GET", "/d/"+share+"/f/"+f.path, nil)); got != f.content {
			t.Errorf("%s: got %q", f.path, got)
		}
	}
	// Hidden files are in the zip; Dropoff's own files aren't.
	res := a.do("GET", "/d/"+share+"/all.zip", nil)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, ","); got != ".env,big.txt,docs/a.txt,docs/b.txt" {
		t.Errorf("zip has %s", got)
	}
}

func TestPackRejectsBadParts(t *testing.T) {
	a := newTestApp(t, nil)
	id, n := a.startUpload([]upFile{{"a.txt", "aaaa"}, {"b.txt", "bbbb"}})
	dir := a.srv.sessionDir(id)
	na, nb := strconv.Itoa(n["a.txt"]), strconv.Itoa(n["b.txt"])
	for _, tc := range []struct {
		parts []packPart
		want  int
	}{
		{[]packPart{{"../a.txt", "aaaa"}}, 400},
		{[]packPart{{"a.txt", "aaaa"}}, 400},
		{[]packPart{{"-1", "aaaa"}}, 400},
		{[]packPart{{"0" + na, "aaaa"}}, 400},
		{[]packPart{{"+" + na, "aaaa"}}, 400},
		{[]packPart{{"2", "aaaa"}}, 400},
		{[]packPart{{"99999999999999999999", "aaaa"}}, 400},
		{[]packPart{{na, "aaaa"}, {na, "aaaa"}}, 400},
		{[]packPart{{nb, "too long!"}}, 413},
		{[]packPart{{nb, "bb"}}, 400},
	} {
		if code := a.sendPack(id, tc.parts, false); code != tc.want {
			t.Errorf("%v: %d; want %d", tc.parts, code, tc.want)
		}
	}
	// A too-long or too-short file is emptied again, never left half written.
	if info, _ := os.Stat(filepath.Join(dir, "b.txt")); info.Size() != 0 {
		t.Errorf("b.txt has %d bytes after bad packs", info.Size())
	}
	// Not multipart, or an unknown compression: refused.
	res := a.do("POST", "/api/uploads/"+id+"/pack", strings.NewReader("aaaa"), "Content-Type", "text/plain")
	if res.StatusCode != 400 {
		t.Errorf("plain body: %d", res.StatusCode)
	}
	body, ctype := packBody(t, []packPart{{na, "aaaa"}}, false)
	res = a.do("POST", "/api/uploads/"+id+"/pack", body, "Content-Type", ctype, "Content-Encoding", "br")
	if res.StatusCode != 415 {
		t.Errorf("brotli: %d", res.StatusCode)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".txt") && !reservedTop(e.Name()) {
			t.Errorf("unexpected file in the upload: %s", e.Name())
		}
	}
}

func TestSizesAfterAFailedPack(t *testing.T) {
	a := newTestApp(t, nil)
	id, n := a.startUpload([]upFile{{"a.txt", "aaaa"}, {"b.txt", "bbbb"}})
	a.sendPack(id, []packPart{{strconv.Itoa(n["a.txt"]), "aaaa"}}, false)
	res, body := a.postJSON("/api/uploads/"+id+"/sizes", map[string]any{"files": []int{n["a.txt"], n["b.txt"]}})
	if res.StatusCode != 200 || fmt.Sprint(body["sizes"]) != "[4 0]" {
		t.Errorf("sizes: %d %v", res.StatusCode, body)
	}
	for _, bad := range []any{[]int{5}, []int{-1}, "x"} {
		if res, _ := a.postJSON("/api/uploads/"+id+"/sizes", map[string]any{"files": bad}); res.StatusCode != 400 {
			t.Errorf("sizes %v: %d", bad, res.StatusCode)
		}
	}
}

// A small gzip body that unpacks into far more data than allowed must stop
// early and leave nothing behind.
func TestCompressionBombs(t *testing.T) {
	a := newTestApp(t, nil)
	id, n := a.startUpload([]upFile{{"a.txt", "0123456789"}, {"b.txt", "0123456789"}})
	bomb := gzipped(make([]byte, 64<<20))
	if len(bomb) > 1<<20 {
		t.Fatalf("bomb is %d bytes", len(bomb))
	}

	res := a.do("PATCH", "/api/uploads/"+id+"/"+strconv.Itoa(n["a.txt"]), bytes.NewReader(bomb),
		"Upload-Offset", "0", "Content-Encoding", "gzip")
	res.Body.Close()
	if res.StatusCode != 413 {
		t.Errorf("chunk bomb: %d", res.StatusCode)
	}
	if info, _ := os.Stat(filepath.Join(a.srv.sessionDir(id), "a.txt")); info.Size() != 0 {
		t.Errorf("chunk bomb left %d bytes", info.Size())
	}

	// In a pack: one part that never ends.
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	w, _ := mw.CreateFormFile(strconv.Itoa(n["b.txt"]), "file")
	w.Write(make([]byte, 64<<20))
	mw.Close()
	res = a.do("POST", "/api/uploads/"+id+"/pack", bytes.NewReader(gzipped(b.Bytes())),
		"Content-Type", mw.FormDataContentType(), "Content-Encoding", "gzip")
	res.Body.Close()
	if res.StatusCode != 413 {
		t.Errorf("pack bomb: %d", res.StatusCode)
	}
	if info, _ := os.Stat(filepath.Join(a.srv.sessionDir(id), "b.txt")); info.Size() != 0 {
		t.Errorf("pack bomb left %d bytes", info.Size())
	}

	// A gzip chunk with a broken checksum is undone.
	good := gzipped([]byte("0123456789"))
	broken := append([]byte{}, good...)
	broken[len(broken)-8] ^= 0xff // the CRC-32
	res = a.do("PATCH", "/api/uploads/"+id+"/"+strconv.Itoa(n["a.txt"]), bytes.NewReader(broken),
		"Upload-Offset", "0", "Content-Encoding", "gzip")
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Errorf("broken checksum: %d", res.StatusCode)
	}
	if info, _ := os.Stat(filepath.Join(a.srv.sessionDir(id), "a.txt")); info.Size() != 0 {
		t.Errorf("broken checksum left %d bytes", info.Size())
	}
	res = a.do("PATCH", "/api/uploads/"+id+"/"+strconv.Itoa(n["a.txt"]), bytes.NewReader(good),
		"Upload-Offset", "0", "Content-Encoding", "gzip")
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Errorf("good gzip chunk: %d", res.StatusCode)
	}
}

func TestHiddenFilesAndOwnNames(t *testing.T) {
	a := newTestApp(t, nil)
	id := a.upload([]upFile{{".env", "KEY=1"}, {".git/config", "[core]"}, {".meta.json", `{"id":"FAKE"}`}, {".upload.idx", "x"}, {"sub/.meta.json", "kept"}}, map[string]any{"downloadLimit": 0})
	m := shareMeta(t, a, id)
	if m.ID != id {
		t.Fatalf("the share's own details were replaced: %+v", m)
	}
	for path, want := range map[string]string{".env": "KEY=1", ".git/config": "[core]", "_.meta.json": `{"id":"FAKE"}`, "_.upload.idx": "x"} {
		if got := readAll(t, a.do("GET", "/d/"+id+"/f/"+path, nil)); got != want {
			t.Errorf("%s: %q", path, got)
		}
	}
	for _, path := range []string{".meta.json", ".META.JSON", ".meta.json.tmp"} {
		if res := a.do("GET", "/d/"+id+"/f/"+path, nil); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	res := a.do("GET", "/d/"+id+"/zip/sub.zip", nil)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != ".meta.json" {
		t.Errorf("folder zip: %v %v", err, zr.File[0].Name)
	}
}

func TestIndexFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), indexFile)
	want := []sessionEntry{{"a.txt", 1}, {".env", 0}, {"docs/Résumé.pdf", 5 << 30}}
	if err := writeIndex(file, want); err != nil {
		t.Fatal(err)
	}
	got, err := readIndex(file)
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("readIndex = %v, %v", got, err)
	}
	x, _ := openIndex(file)
	for _, n := range []int{-1, 3, 1 << 40} {
		if _, err := x.Entry(n); err == nil {
			t.Errorf("Entry(%d) worked", n)
		}
	}
	x.Close()

	good, _ := os.ReadFile(file)
	damage := func(name string, change func(b []byte) []byte) {
		t.Helper()
		b := change(append([]byte{}, good...))
		os.WriteFile(file, b, 0o644)
		if _, err := readIndex(file); err == nil {
			t.Errorf("%s: damaged index read without error", name)
		}
	}
	damage("cut short", func(b []byte) []byte { return b[:len(b)-3] })
	damage("no header", func(b []byte) []byte { return b[:10] })
	damage("bad magic", func(b []byte) []byte { b[0] = 'X'; return b })
	damage("huge count", func(b []byte) []byte { binary.LittleEndian.PutUint64(b[8:], 1<<62); return b })
	damage("offset past the end", func(b []byte) []byte { binary.LittleEndian.PutUint64(b[16:], 1<<40); return b })
	damage("offset into the table", func(b []byte) []byte { binary.LittleEndian.PutUint64(b[16:], 8); return b })
	off := binary.LittleEndian.Uint64(good[16:])
	damage("name too long", func(b []byte) []byte { binary.LittleEndian.PutUint16(b[off+8:], 60000); return b })
	damage("negative size", func(b []byte) []byte { binary.LittleEndian.PutUint64(b[off:], 1<<63); return b })
	damage("escaping name", func(b []byte) []byte { copy(b[off+10:], "../x."); return b[:off+10+5] })

	for _, bad := range [][]sessionEntry{{{"../x", 1}}, {{".meta.json", 1}}, {{"a//b", 1}}, {{"/abs", 1}}} {
		writeIndex(file, bad)
		if _, err := readIndex(file); err == nil {
			t.Errorf("%v: read without error", bad)
		}
	}

	// Random damage never crashes, and whatever is read is still a safe path.
	r := rand.New(rand.NewPCG(7, 7))
	for range 5000 {
		b := append([]byte{}, good...)
		for range 1 + r.IntN(4) {
			b[r.IntN(len(b))] = byte(r.IntN(256))
		}
		os.WriteFile(file, b, 0o644)
		if got, err := readIndex(file); err == nil {
			for _, e := range got {
				if !storedPathOK(e.Path) || e.Size < 0 {
					t.Fatalf("unsafe entry read back: %+v", e)
				}
			}
		}
	}
}

func TestDownloadPaging(t *testing.T) {
	a := newTestApp(t, nil)
	var files []upFile
	for i := range 250 {
		files = append(files, upFile{fmt.Sprintf("logs/app-%03d.log", i), "l"})
	}
	for i := range 30 {
		files = append(files, upFile{fmt.Sprintf("loose-%02d.txt", i), "t"})
	}
	id := a.upload(files, map[string]any{"downloadLimit": 0})
	page := readAll(t, a.do("GET", "/d/"+id, nil))
	if c := strings.Count(page, `class="sub-name"`); c != 130 {
		t.Errorf("page shows %d file rows; want 100 of the folder and all 30 loose files", c)
	}
	for _, want := range []string{"Show 100 more · 150 left", `data-folder="logs" data-from="100"`, ">Files ", "30 files · 30 bytes"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, `data-folder="" data-from`) {
		t.Error("loose group with 30 files shouldn't need Show more")
	}

	list := func(q string) (int, map[string]any) {
		res := a.do("GET", "/d/"+id+"/files?"+q, nil)
		defer res.Body.Close()
		var out map[string]any
		jsonDecode(res.Body, &out)
		return res.StatusCode, out
	}
	code, out := list("folder=logs&from=100")
	rows, _ := out["rows"].([]any)
	if code != 200 || len(rows) != 100 || out["left"].(float64) != 50 || out["more"] != "Show 50 more files" {
		t.Fatalf("page 2: %d %d %v %v", code, len(rows), out["left"], out["more"])
	}
	first := rows[0].(map[string]any)
	if first["name"] != "app-100.log" || first["url"] != "/d/"+id+"/f/logs/app-100.log" {
		t.Errorf("first row: %v", first)
	}
	code, out = list("folder=&from=20")
	if rows, _ := out["rows"].([]any); code != 200 || len(rows) != 10 || out["left"].(float64) != 0 {
		t.Errorf("loose files: %d %v", code, out)
	}
	for _, q := range []string{"folder=..&from=0", "folder=logs/..&from=0", "folder=.meta.json&from=0", "folder=logs&from=-1", "folder=logs&from=x", "folder=nope&from=0"} {
		if code, _ := list(q); code < 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	// Listing never counts as a download, and a paused link doesn't list.
	if m := shareMeta(t, a, id); m.Downloads != 0 {
		t.Errorf("downloads counted: %d", m.Downloads)
	}
	dir, _, _ := a.srv.store.Share(id)
	a.srv.store.UpdateMeta(dir, func(m *Meta) bool { t := a.clock; m.Paused = &t; return true })
	if code, _ := list("folder=logs&from=0"); code != 403 {
		t.Errorf("paused: %d", code)
	}
}

func TestEmailListsAtMostTenRows(t *testing.T) {
	a := newTestApp(t, nil)
	var files []upFile
	for i := range 30 {
		files = append(files, upFile{fmt.Sprintf("f%02d.txt", i), "12"})
	}
	a.upload(files, nil)
	waitFor(t, func() bool { return len(a.mail.all()) == 1 })
	text := a.mail.all()[0].text
	if !strings.Contains(text, "f09.txt") || strings.Contains(text, "f10.txt") || !strings.Contains(text, "…and 20 more files, 40 bytes") {
		t.Errorf("email:\n%s", text)
	}
}

func jsonDecode(r io.Reader, v any) error {
	return json.NewDecoder(r).Decode(v)
}
