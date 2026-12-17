package main

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// finish runs a whole upload and returns the completion response.
func (a *testApp) finish(files []upFile, extra map[string]any) map[string]any {
	a.t.Helper()
	res, body := a.postJSON("/api/uploads", startReq(files, extra))
	if res.StatusCode != 201 {
		a.t.Fatalf("start: %d %v", res.StatusCode, body)
	}
	id := body["uploadId"].(string)
	for n, f := range body["files"].([]any) {
		content := files[int(f.(map[string]any)["index"].(float64))].content
		r := a.do("PATCH", "/api/uploads/"+id+"/"+strconv.Itoa(n), strings.NewReader(content), "Upload-Offset", "0")
		r.Body.Close()
	}
	res, body = a.postJSON("/api/uploads/"+id+"/complete", nil)
	if res.StatusCode != 200 {
		a.t.Fatalf("complete: %d %v", res.StatusCode, body)
	}
	return body
}

// onlyShare returns the ID of the single share on disk.
func (a *testApp) onlyShare() string {
	a.t.Helper()
	entries, _ := os.ReadDir(a.srv.store.dir)
	var ids []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			ids = append(ids, e.Name()[strings.LastIndex(e.Name(), "_")+1:])
		}
	}
	if len(ids) != 1 {
		a.t.Fatalf("want 1 share, have %v", ids)
	}
	return ids[0]
}

func (a *testApp) form(path string, v url.Values) (*http.Response, string) {
	a.t.Helper()
	res := a.do("POST", path, strings.NewReader(v.Encode()), "Content-Type", "application/x-www-form-urlencoded")
	return res, readAll(a.t, res)
}

// linkIn finds a link with the given prefix in an email's text.
func linkIn(t *testing.T, text, prefix string) string {
	t.Helper()
	i := strings.Index(text, prefix)
	if i < 0 {
		t.Fatalf("no %s link in:\n%s", prefix, text)
	}
	return strings.TrimPrefix(strings.Fields(text[i:])[0], "https://files.example.com")
}

func TestPublicLinksOff(t *testing.T) {
	// Without email, the files are still in the server folder.
	noEmail := newTestApp(t, map[string]string{"PUBLIC_LINKS": "false", "SMTP_HOST": "", "SMTP_FROM": "", "NOTIFY_EMAILS": ""})
	if page := readAll(t, noEmail.do("GET", "/", nil)); !strings.Contains(page, "Your files were uploaded.") || strings.Contains(page, "been notified") {
		t.Error("without email, the result shouldn't say anyone was notified")
	}
	noEmail.finish([]upFile{{"a.txt", "hello"}}, nil)
	if dir, _, ok := noEmail.srv.store.Share(noEmail.onlyShare()); !ok || dir == "" {
		t.Error("upload without email didn't create the folder")
	}

	a := newTestApp(t, map[string]string{"PUBLIC_LINKS": "false", "BRAND_NAME": "Acme"})
	page := readAll(t, a.do("GET", "/", nil))
	for _, want := range []string{"Share files", "to send them to Acme", "Files are removed after", "Files sent", "Acme has been notified and can download them now"} {
		if !strings.Contains(page, want) {
			t.Errorf("upload page missing %q", want)
		}
	}
	for _, not := range []string{`<select id="limit"`, "share-link", `id="qr"`, "Your link is ready", "Download limit"} {
		if strings.Contains(page, not) {
			t.Errorf("upload page shows %q", not)
		}
	}

	// The uploader asks for 1 download; the default (10) is used instead.
	done := a.finish([]upFile{{"a.txt", "hello"}}, map[string]any{"downloadLimit": 1})
	for _, k := range []string{"id", "url"} {
		if _, ok := done[k]; ok {
			t.Errorf("completion response has %q: %v", k, done)
		}
	}
	id := a.onlyShare()
	if m := shareMeta(t, a, id); m.DownloadLimit != 10 {
		t.Errorf("download limit %d, want the default 10", m.DownloadLimit)
	}
	waitFor(t, func() bool { return len(a.mail.all()) == 1 })
	if !strings.Contains(a.mail.all()[0].text, "https://files.example.com/d/"+id) {
		t.Error("team email has no link")
	}
	if res := a.do("GET", "/d/"+id, nil); readAll(t, res) == "" || res.StatusCode != 200 {
		t.Errorf("team can't open the link: %d", res.StatusCode)
	}
}

func TestReportPausesLink(t *testing.T) {
	a := newTestApp(t, map[string]string{"BRAND_NAME": "Acme"})
	id := a.upload([]upFile{{"invoice.pdf.exe", "MZ"}}, nil)
	other := a.upload([]upFile{{"fine.txt", "ok"}}, nil)
	waitFor(t, func() bool { return len(a.mail.all()) == 2 })

	if !strings.Contains(readAll(t, a.do("GET", "/d/"+id, nil)), `href="/d/`+id+`/report"`) {
		t.Fatal("download page has no report link")
	}
	if body := readAll(t, a.do("GET", "/d/"+id+"/report", nil)); !strings.Contains(body, "Report this link") || !strings.Contains(body, "Tell Acme") {
		t.Fatal("report page")
	}
	// Opening the report page changes nothing.
	if m := shareMeta(t, a, id); m.Paused != nil {
		t.Fatal("opening the report page paused the link")
	}

	res, body := a.form("/d/"+id+"/report", url.Values{"reason": {"phishing"}})
	if res.StatusCode != 200 || !strings.Contains(body, "Thanks for the report") || !strings.Contains(body, "paused while Acme takes a look") {
		t.Fatalf("report: %d %s", res.StatusCode, body)
	}
	for _, p := range []string{"/d/" + id, "/d/" + id + "/f/invoice.pdf.exe", "/d/" + id + "/all.zip", "/d/" + id + "/qr.svg"} {
		res := a.do("GET", p, nil)
		if body := readAll(t, res); res.StatusCode != 403 || !strings.Contains(body, "This link is under review") {
			t.Errorf("%s while paused: %d", p, res.StatusCode)
		}
	}
	if res := a.do("GET", "/d/"+other, nil); readAll(t, res) == "" || res.StatusCode != 200 {
		t.Error("another link was paused")
	}

	waitFor(t, func() bool { return len(a.mail.all()) == 3 })
	mail := a.mail.all()[2]
	if !strings.HasPrefix(mail.subject, "Link reported: 1 file") {
		t.Errorf("subject %q", mail.subject)
	}
	for _, want := range []string{"Reason: Phishing or a scam", "Reporter IP address", "Uploader IP address", "Downloads are paused until you decide"} {
		if !strings.Contains(mail.text, want) {
			t.Errorf("report email missing %q:\n%s", want, mail.text)
		}
	}
	keep := linkIn(t, mail.text, "https://files.example.com/d/"+id+"/keep?key=")
	del := linkIn(t, mail.text, "https://files.example.com/d/"+id+"/delete?key=")

	// A second report while paused: thanked, no new email.
	res, body = a.form("/d/"+id+"/report", url.Values{"reason": {"other"}})
	if res.StatusCode != 200 || !strings.Contains(body, "under review") {
		t.Errorf("second report: %d", res.StatusCode)
	}
	if body := readAll(t, a.do("GET", "/d/"+id+"/report", nil)); !strings.Contains(body, "under review") {
		t.Error("report page while paused")
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(a.mail.all()); n != 3 {
		t.Errorf("%d emails, want 3", n)
	}

	// Opening the keep link (what scanners do) changes nothing; the button does.
	for range 2 {
		if body := readAll(t, a.do("GET", keep, nil)); !strings.Contains(body, "Keep these files available?") {
			t.Fatal("keep page")
		}
	}
	if m := shareMeta(t, a, id); m.Paused == nil {
		t.Fatal("opening the keep link unpaused the link")
	}
	key := keep[strings.Index(keep, "key=")+4:]
	if res, _ := a.form("/d/"+other+"/keep", url.Values{"key": {key}}); res.StatusCode != 404 {
		t.Errorf("key worked on another link: %d", res.StatusCode)
	}
	if res, _ := a.form("/d/"+id+"/keep", url.Values{"key": {"wrong"}}); res.StatusCode != 404 {
		t.Errorf("wrong key: %d", res.StatusCode)
	}
	if res, body := a.form("/d/"+id+"/keep", url.Values{"key": {key}}); res.StatusCode != 200 || !strings.Contains(body, "Downloads are back on") {
		t.Fatalf("keep: %d", res.StatusCode)
	}
	if res := a.do("GET", "/d/"+id+"/f/invoice.pdf.exe", nil); readAll(t, res) != "MZ" {
		t.Errorf("download after keep: %d", res.StatusCode)
	}

	// Kept links aren't paused again, but the team still hears about it,
	// at most 3 emails a day per link.
	for i := range 4 {
		res, body := a.form("/d/"+id+"/report", url.Values{"reason": {reportReasons[i%len(reportReasons)].Value}})
		if res.StatusCode != 200 || !strings.Contains(body, "Acme has been notified.") {
			t.Fatalf("report on kept link: %d %s", res.StatusCode, body)
		}
	}
	if m := shareMeta(t, a, id); m.Paused != nil {
		t.Error("a kept link was paused again")
	}
	waitFor(t, func() bool { return len(a.mail.all()) == 5 })
	time.Sleep(50 * time.Millisecond)
	if n := len(a.mail.all()); n != 5 {
		t.Errorf("%d emails, want 5 (3 report emails per link per day)", n)
	}
	if !strings.Contains(a.mail.all()[3].text, "so downloads weren't paused") {
		t.Error("email for a kept link should say it wasn't paused")
	}
	if strings.Contains(a.mail.all()[3].text, "/keep?key=") {
		t.Error("email for an unpaused link offers Keep available")
	}

	// The report email's delete link works.
	delKey := del[strings.Index(del, "key=")+4:]
	if res, body := a.form("/d/"+id+"/delete", url.Values{"key": {delKey}}); res.StatusCode != 200 || !strings.Contains(body, "Files deleted") {
		t.Fatalf("delete from report email: %d", res.StatusCode)
	}
	if res := a.do("GET", "/d/"+id+"/report", nil); readAll(t, res) == "" || res.StatusCode != 404 {
		t.Errorf("report page after delete: %d", res.StatusCode)
	}
}

func TestReportLimits(t *testing.T) {
	a := newTestApp(t, nil)
	var ids []string
	for i := range reportsPerIP + 1 {
		ids = append(ids, a.upload([]upFile{{"f" + strconv.Itoa(i), "x"}}, nil))
	}
	// With the default brand, pages speak as "we" and never name Dropoff.
	page := readAll(t, a.do("GET", "/d/"+ids[0]+"/report", nil))
	if !strings.Contains(page, "Tell us if") || !strings.Contains(page, "while we take a look") || strings.Contains(page, "Tell Dropoff") {
		t.Error("report page wording with the default brand")
	}
	if !strings.Contains(page, `<option value="malware">Malware or a virus</option>`) || strings.Contains(page, "<textarea") {
		t.Error("report page should offer a list of reasons, not a text box")
	}
	// A report needs one of the listed reasons; anything else pauses nothing.
	for _, v := range []url.Values{{}, {"reason": {"spam"}}} {
		res, body := a.form("/d/"+ids[0]+"/report", v)
		if res.StatusCode != 400 || !strings.Contains(body, "Choose what&#39;s wrong") {
			t.Errorf("report without a valid reason: %d", res.StatusCode)
		}
	}
	if m := shareMeta(t, a, ids[0]); m.Paused != nil {
		t.Fatal("a report without a reason paused the link")
	}
	for i, id := range ids {
		res, body := a.form("/d/"+id+"/report", url.Values{"reason": {"malware"}})
		if i < reportsPerIP && res.StatusCode != 200 {
			t.Fatalf("report %d: %d", i, res.StatusCode)
		}
		if i == 0 && !strings.Contains(body, "Downloads are paused while we take a look.") {
			t.Errorf("thanks page: %s", body)
		}
		if i == reportsPerIP {
			if res.StatusCode != 429 || !strings.Contains(body, "try again in an hour") {
				t.Errorf("report over the limit: %d", res.StatusCode)
			}
			if m := shareMeta(t, a, id); m.Paused != nil {
				t.Error("a refused report paused the link")
			}
		}
	}
	// Without TRUSTED_PROXY a forwarded header can't dodge the limit.
	res := a.do("POST", "/d/"+ids[reportsPerIP]+"/report", strings.NewReader("reason=malware"), "Content-Type", "application/x-www-form-urlencoded",
		"X-Forwarded-For", "203.0.113.50")
	readAll(t, res)
	if res.StatusCode != 429 { // TRUSTED_PROXY is off, so the header is ignored
		t.Errorf("forwarded header changed the address: %d", res.StatusCode)
	}
	a.advance(time.Hour + time.Minute)
	if res, _ := a.form("/d/"+ids[reportsPerIP]+"/report", url.Values{"reason": {"other"}}); res.StatusCode != 200 {
		t.Errorf("after an hour: %d", res.StatusCode)
	}

	// Gone links can't be reported.
	a.advance(8 * 24 * time.Hour)
	if res := a.do("GET", "/d/"+ids[0]+"/report", nil); readAll(t, res) == "" || res.StatusCode != 410 {
		t.Errorf("report page for an expired link: %d", res.StatusCode)
	}
}

func TestReportWithoutEmail(t *testing.T) {
	a := newTestApp(t, map[string]string{"SMTP_HOST": "", "SMTP_FROM": "", "NOTIFY_EMAILS": ""})
	id := a.upload([]upFile{{"a.txt", "a"}}, nil)
	if !strings.Contains(readAll(t, a.do("GET", "/d/"+id, nil)), "Report this link") {
		t.Error("report link should always be shown")
	}
	res, body := a.form("/d/"+id+"/report", url.Values{"reason": {"phishing"}})
	if res.StatusCode != 200 || !strings.Contains(body, "Downloads are paused while we take a look.") {
		t.Fatalf("report without email: %d %s", res.StatusCode, body)
	}
	if res := a.do("GET", "/d/"+id, nil); res.StatusCode != 403 {
		t.Errorf("reported link should be paused: %d", res.StatusCode)
	}
	_, m, _ := a.srv.store.Share(id)
	if m.Paused == nil || len(m.ReviewKeyHashes) != 0 {
		t.Errorf("paused %v, review keys %d (no one to send them to)", m.Paused, len(m.ReviewKeyHashes))
	}
}
