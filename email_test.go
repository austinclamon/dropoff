package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEmails checks both emails render. Set DROPOFF_EMAIL_PREVIEW to a folder
// to also save them as HTML files for a visual check.
func TestEmails(t *testing.T) {
	a := newTestApp(t, map[string]string{"TZ": "America/Denver", "MAX_TOTAL_SIZE": "500GB"})
	now := time.Date(2026, 12, 12, 22, 58, 0, 0, time.UTC)
	a.clock = now
	dir := makeShare(t, a.srv.store, "k7f2x9QmT4pL", Meta{
		Created: now, Expires: now.Add(7 * 24 * time.Hour), DownloadLimit: 10,
		Uploader: Uploader{IP: "203.0.113.24", Location: "Denver, US", Device: "Safari on iPhone", Language: "en-US"},
	}, map[string]string{
		"site-photos-dec.zip": "zip", "contract-final-signed.pdf": "pdf",
		"drone-footage/DJI_0001.MP4": "v1", "drone-footage/DJI_0002.MP4": "v2",
	})
	m, _ := readMeta(dir)
	a.srv.sendUploadNotification(dir, filepath.Base(dir), m, "SAMPLEDELETEKEY", "No known malware found")
	a.srv.sendStorageFull(&uploadSession{
		FileCount: 2, TotalSize: 12<<30 + 1<<20,
		Uploader: Uploader{IP: "203.0.113.24", Device: "Chrome on Windows"},
	}, spaceCheck{declined: true, used: 4978 * (1 << 30) / 10, limit: 500 << 30})

	sent := a.mail.all()
	if len(sent) != 2 {
		t.Fatalf("sent %d emails", len(sent))
	}
	up, full := sent[0], sent[1]
	if up.subject != "New upload: 4 files (10 bytes)" {
		t.Errorf("subject %q", up.subject)
	}
	if !strings.Contains(up.text, "4 files (10 bytes) were uploaded on Dec 12, 2026 at 3:58 PM MST.") {
		t.Errorf("upload text:\n%s", up.text)
	}
	if !strings.Contains(full.text, "498 GB of 500 GB used (99.6%)") {
		t.Errorf("storage text:\n%s", full.text)
	}

	t1 := time.Now()
	m.Paused = &t1
	a.srv.sendReportNotification(dir, m, Uploader{IP: "198.51.100.7", Location: "Austin, US", Device: "Chrome on Android"},
		"Phishing or a scam", "SAMPLEREVIEWKEY")
	a.srv.sendBlocked(dir, m, []malwareHit{{Path: "Invoice_2026-12.pdf.exe", Percent: 87}}, "SAMPLEBLOCKKEY")
	sent = a.mail.all()
	report, blocked := sent[2], sent[3]
	for _, want := range []string{"Reason: Phishing or a scam", "/keep?key=SAMPLEREVIEWKEY", "/delete?key=SAMPLEREVIEWKEY", "Reporter IP address: 198.51.100.7"} {
		if !strings.Contains(report.text, want) {
			t.Errorf("report email missing %q:\n%s", want, report.text)
		}
	}
	for _, want := range []string{"Invoice_2026-12.pdf.exe: detected by 87% of engines", "Unblock: ", "/keep?key=SAMPLEBLOCKKEY", "/delete?key=SAMPLEBLOCKKEY", "paused until you decide"} {
		if !strings.Contains(blocked.text, want) {
			t.Errorf("blocked email missing %q:\n%s", want, blocked.text)
		}
	}

	if out := os.Getenv("DROPOFF_EMAIL_PREVIEW"); out != "" {
		os.WriteFile(filepath.Join(out, "upload-email.html"), []byte(up.html), 0o644)
		os.WriteFile(filepath.Join(out, "storage-full-email.html"), []byte(full.html), 0o644)
		os.WriteFile(filepath.Join(out, "report-email.html"), []byte(report.html), 0o644)
		os.WriteFile(filepath.Join(out, "blocked-email.html"), []byte(blocked.html), 0o644)
	}
}

func TestBrandWording(t *testing.T) {
	for _, tc := range []struct {
		brand, page, notified, footer string
	}{
		{"", "Ask the person who sent you here.", "We've been notified", "notification list for files.example.com."},
		{"Acme", "Contact Acme.", "Acme has been notified", "notification list for Acme."},
	} {
		env := map[string]string{"UPLOAD_PASSWORD": "x"}
		if tc.brand != "" {
			env["BRAND_NAME"] = tc.brand
		}
		a := newTestApp(t, env)
		page := readAll(t, a.do("GET", "/", nil))
		for _, want := range []string{tc.page, tc.notified} {
			if !strings.Contains(page, want) {
				t.Errorf("brand %q: page missing %q", tc.brand, want)
			}
		}
		if tc.brand == "" && strings.Contains(page, "Contact Dropoff") {
			t.Error("default brand should not be named as the owner")
		}
		a.upload([]upFile{{"a.txt", "a"}}, map[string]any{"password": "x"})
		waitFor(t, func() bool { return len(a.mail.all()) == 1 })
		if m := a.mail.all()[0]; !strings.Contains(m.text, tc.footer) {
			t.Errorf("brand %q: footer %s", tc.brand, m.text)
		}
	}
}

func TestOutlookTextColors(t *testing.T) {
	in := `<html><head></head><body><p style="margin:0;color:#a1a8b3;">Muted</p>` +
		`<td class="card" style="background-color:#14171D;">No text color</td>` +
		`<a class="x" href="/" style="color:#F87171">Delete</a><span style="color:#A1A8B3">Again</span></body></html>`
	out := outlookTextColors(in)
	for _, want := range []string{
		`<p class="kA1A8B3" style="margin:0;color:#a1a8b3;">`,
		`<td class="card" style="background-color:#14171D;">`,
		`<a class="kF87171 x" href="/"`,
		`<span class="kA1A8B3" style=`,
		`<!--[if gte mso 9]><style>`,
		`.kA1A8B3{mso-style-textfill-type:solid;mso-style-textfill-fill-color:#A1A8B3;`,
		`.kF87171{mso-style-textfill-type:solid;`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if n := strings.Count(out, ".kA1A8B3{"); n != 1 {
		t.Errorf("style for #A1A8B3 written %d times, want 1", n)
	}
	light := outlookTextColors(`<head></head><p style="color:#F3F4F6">Main</p>`)
	if !strings.Contains(light, `.kF3F4F6{mso-style-textfill-type:gradient;mso-style-textfill-fill-gradientfill-stoplist:"0 \#F3F4F6 0 100000\,100000 \#F3F4F6 0 100000";`) {
		t.Errorf("near-white text didn't get a gradient fill:\n%s", light)
	}
	for hex, want := range map[string]bool{"F3F4F6": true, "FFFFFF": true, "D1D5DB": true, "73D2F6": false, "A1A8B3": false, "8A919C": false, "F87171": false} {
		if isLight(hex) != want {
			t.Errorf("isLight(%s) = %v, want %v", hex, !want, want)
		}
	}
	if got := outlookTextColors("<p>plain</p>"); got != "<p>plain</p>" {
		t.Errorf("changed an email with no colors: %q", got)
	}
}
