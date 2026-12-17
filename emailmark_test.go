package main

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmailMark(t *testing.T) {
	a := newTestApp(t, map[string]string{"BRAND_COLOR": "#2563EB"})
	res := a.do("GET", "/mark.png", nil)
	body := readAll(t, res)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("mark.png: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	img, err := png.Decode(bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != markPx || b.Dy() != markPx {
		t.Fatalf("size %v", b)
	}
	rgba := func(x, y int) [4]uint32 {
		r, g, b, a := img.At(x, y).RGBA()
		return [4]uint32{r >> 8, g >> 8, b >> 8, a >> 8}
	}
	if c := rgba(0, 0); c[3] != 0 {
		t.Errorf("corner should be transparent (rounded): %v", c)
	}
	if c := rgba(20, 20); c != [4]uint32{0x25, 0x63, 0xEB, 255} {
		t.Errorf("tile should be the brand color: %v", c)
	}
	if c := rgba(42, 33); c != [4]uint32{255, 255, 255, 255} {
		t.Errorf("arrow should be white: %v", c)
	}
	if out := os.Getenv("DROPOFF_EMAIL_PREVIEW"); out != "" {
		os.WriteFile(filepath.Join(out, "mark.png"), []byte(body), 0o644)
	}

	a.upload([]upFile{{"a.txt", "a"}}, nil)
	waitFor(t, func() bool { return len(a.mail.all()) == 1 })
	if html := a.mail.all()[0].html; !strings.Contains(html, `src="https://files.example.com/mark.png?v=`) || strings.Contains(html, "&#8595;") {
		t.Error("email header doesn't use the PNG mark")
	}
}
