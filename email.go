package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	htmltemplate "html/template"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	texttemplate "text/template"
	"time"
)

const storageFullEvery = 6 * time.Hour

// Mailer sends one message to several recipients. Tests swap in a fake.
type Mailer interface {
	Send(to []string, subject, html, text string) error
}

type smtpMailer struct{ cfg *Config }

func (m *smtpMailer) Send(to []string, subject, htmlBody, textBody string) error {
	msg, err := buildMessage(m.cfg.SMTPFrom, to, subject, htmlBody, textBody)
	if err != nil {
		return err
	}
	from, _ := mail.ParseAddress(m.cfg.SMTPFrom)
	addr := net.JoinHostPort(m.cfg.SMTPHost, strconv.Itoa(m.cfg.SMTPPort))
	tlsCfg := &tls.Config{ServerName: m.cfg.SMTPHost, MinVersion: tls.VersionTLS12}

	var conn net.Conn
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if m.cfg.SMTPTLS == "tls" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return err
	}
	conn.SetDeadline(time.Now().Add(2 * time.Minute))
	c, err := smtp.NewClient(conn, m.cfg.SMTPHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if m.cfg.SMTPTLS == "starttls" {
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if m.cfg.SMTPUsername != "" {
		if err := c.Auth(smtp.PlainAuth("", m.cfg.SMTPUsername, m.cfg.SMTPPassword, m.cfg.SMTPHost)); err != nil {
			return fmt.Errorf("login: %w", err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	for _, rcpt := range to {
		a, err := mail.ParseAddress(rcpt)
		if err != nil {
			return err
		}
		if err := c.Rcpt(a.Address); err != nil {
			return err
		}
	}
	wc, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg); err != nil {
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// buildMessage makes a multipart/alternative message with text and HTML parts.
func buildMessage(from string, to []string, subject, htmlBody, textBody string) ([]byte, error) {
	fromAddr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, err
	}
	domain := "localhost"
	if _, d, ok := strings.Cut(fromAddr.Address, "@"); ok {
		domain = d
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	headers := []string{
		"From: " + fromAddr.String(),
		"To: " + strings.Join(to, ", "),
		"Subject: " + mime.QEncoding.Encode("utf-8", subject),
		"Date: " + time.Now().Format(time.RFC1123Z),
		"Message-ID: <" + randomID(24) + "@" + domain + ">",
		"MIME-Version: 1.0",
		"Auto-Submitted: auto-generated",
		"Content-Type: multipart/alternative; boundary=\"" + mw.Boundary() + "\"",
	}
	for _, part := range []struct{ ctype, body string }{
		{"text/plain; charset=utf-8", textBody},
		{"text/html; charset=utf-8", htmlBody},
	} {
		pw, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.ctype},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		qp := quotedprintable.NewWriter(pw)
		qp.Write([]byte(strings.ReplaceAll(part.body, "\n", "\r\n")))
		qp.Close()
	}
	mw.Close()
	var msg bytes.Buffer
	for _, h := range headers {
		msg.WriteString(h + "\r\n")
	}
	msg.WriteString("\r\n")
	msg.Write(body.Bytes())
	return msg.Bytes(), nil
}

// ---- Email content ----

type emailRow struct {
	Name  string
	Extra string // " (24 files)" for folders
	Size  string
}

type emailDetail struct {
	Label string
	Value string
	Mono  bool
}

// emailRows lists top-level files, and folders as "name/ (n files)". After
// maxEmailRows rows, the rest is one "…and n more files" row.
func emailRows(files []FileEntry) []emailRow {
	var rows []emailRow
	var counts []int
	var sizes []int64
	idx := map[string]int{}
	for _, f := range files {
		top, _, inFolder := strings.Cut(f.Path, "/")
		if !inFolder {
			rows = append(rows, emailRow{Name: f.Path})
			counts = append(counts, 1)
			sizes = append(sizes, f.Size)
			continue
		}
		i, ok := idx[top]
		if !ok {
			i = len(rows)
			idx[top] = i
			rows = append(rows, emailRow{Name: top + "/"})
			counts = append(counts, 0)
			sizes = append(sizes, 0)
		}
		counts[i]++
		sizes[i] += f.Size
	}
	for _, i := range idx {
		rows[i].Extra = "(" + plural(counts[i], "file", "files") + ")"
	}
	for i := range rows {
		rows[i].Size = formatSize(sizes[i])
	}
	if len(rows) <= maxEmailRows {
		return rows
	}
	var moreFiles int
	var moreSize int64
	for i := maxEmailRows; i < len(rows); i++ {
		moreFiles += counts[i]
		moreSize += sizes[i]
	}
	rows = append(rows[:maxEmailRows], emailRow{Name: "…and " + plural(moreFiles, "more file", "more files"), Size: formatSize(moreSize)})
	return rows
}

func uploaderDetails(u Uploader) []emailDetail {
	d := []emailDetail{{Label: "IP address", Value: u.IP, Mono: true}}
	if u.Location != "" {
		d = append(d, emailDetail{Label: "Location", Value: u.Location})
	}
	d = append(d, emailDetail{Label: "Device", Value: u.Device})
	return d
}

func (s *Server) emailBase() map[string]any {
	return map[string]any{
		"Brand":     s.cfg.BrandName,
		"Color":     s.cfg.BrandColor,
		"LinkColor": liftColor(s.cfg.BrandColor, 0.45),
		"LogoURL":   s.cfg.LogoURL,
		"MarkURL":   s.cfg.BaseURL + "/mark.png?v=" + s.staticVer,
	}
}

func (s *Server) sendUploadNotification(dir, folder string, m *Meta, deleteKey, check string) {
	files, err := ListFiles(dir)
	if err != nil {
		slog.Error("email: listing files", "id", m.ID, "err", err)
		return
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	count := plural(len(files), "file", "files")
	when := m.Created.In(s.cfg.Location)
	details := []emailDetail{
		{Label: "Expires", Value: formatTime(m.Expires, s.cfg.Location)},
		{Label: "Limit", Value: limitLabel(m.DownloadLimit)},
	}
	details = append(details, uploaderDetails(m.Uploader)...)
	if m.Uploader.Language != "" {
		details = append(details, emailDetail{Label: "Language", Value: m.Uploader.Language})
	}
	if check != "" {
		details = append(details, emailDetail{Label: "Malware check", Value: check})
	}
	details = append(details, emailDetail{Label: "Server folder", Value: path.Join(filepath.ToSlash(s.cfg.DataDir), folder) + "/", Mono: true})

	data := s.emailBase()
	data["Heading"] = "New files received"
	data["Intro"] = fmt.Sprintf("%s (%s) were uploaded on %s at %s.", count, formatSize(total),
		when.Format("Jan 2, 2006"), when.Format("3:04 PM MST"))
	if len(files) == 1 {
		data["Intro"] = fmt.Sprintf("1 file (%s) was uploaded on %s at %s.", formatSize(total),
			when.Format("Jan 2, 2006"), when.Format("3:04 PM MST"))
	}
	data["Rows"] = emailRows(files)
	data["URL"] = s.shareURL(m.ID)
	if deleteKey != "" {
		data["DeleteURL"] = s.shareURL(m.ID) + "/delete?key=" + deleteKey
	}
	data["Details"] = details
	site := s.owner()
	if site == "" {
		site = strings.TrimPrefix(strings.TrimPrefix(s.cfg.BaseURL, "https://"), "http://")
	}
	data["Footer"] = "You're receiving this because your address is on the notification list for " + site + "."

	subject := fmt.Sprintf("New upload: %s (%s)", count, formatSize(total))
	s.sendEmail("upload", subject, data)
}

// sendStorageFull emails NOTIFY_EMAILS at most every 6 hours. The last send
// is kept in DATA_DIR so restarts don't reset it.
func (s *Server) sendStorageFull(sess *uploadSession, space spaceCheck) {
	if !s.cfg.EmailEnabled() {
		return
	}
	s.storageFullMu.Lock()
	marker := filepath.Join(s.store.dir, ".storage-full-notified")
	if info, err := os.Stat(marker); err == nil && s.now().Sub(info.ModTime()) < storageFullEvery {
		s.storageFullMu.Unlock()
		return
	}
	os.WriteFile(marker, nil, 0o644)
	os.Chtimes(marker, s.now(), s.now())
	s.storageFullMu.Unlock()

	total := sess.totalSize()
	when := s.now().In(s.cfg.Location)
	sum := s.store.summarize()

	data := s.emailBase()
	data["Heading"] = "Storage is full"
	data["Intro"] = fmt.Sprintf("An upload of %s (%s) on %s at %s was declined because storage is full. The sender was asked to try again later.",
		plural(sess.FileCount, "file", "files"), formatSize(total), when.Format("Jan 2, 2006"), when.Format("3:04 PM MST"))
	if space.limit > 0 {
		pct := float64(space.used) / float64(space.limit) * 100
		data["Usage"] = fmt.Sprintf("%s of %s used", formatSize(space.used), formatSize(space.limit))
		data["Percent"] = strconv.FormatFloat(min(pct, 100), 'f', 1, 64) + "%"
		data["Bar"] = strconv.FormatFloat(min(pct, 100), 'f', 1, 64)
	}
	if space.diskFull {
		data["LimitNote"] = "The server's disk is almost full"
	} else {
		data["LimitNote"] = "Limit set by MAX_TOTAL_SIZE"
	}
	details := []emailDetail{{Label: "Active shares", Value: formatCount(sum.Active)}}
	if !sum.NextExpiry.IsZero() {
		details = append(details, emailDetail{Label: "Next to expire",
			Value: fmt.Sprintf("%s (frees %s)", formatTime(sum.NextExpiry, s.cfg.Location), formatSize(sum.NextExpirySize))})
	}
	details = append(details, uploaderDetails(sess.Uploader)...)
	data["Details"] = details
	data["DataDir"] = filepath.ToSlash(s.cfg.DataDir)
	data["Footer"] = "You'll get at most one of these every 6 hours while storage stays full."

	s.sendEmail("storagefull", "Action needed: storage is full", data)
}

func (s *Server) sendEmail(name, subject string, data map[string]any) {
	data["Subject"] = subject
	var html, text bytes.Buffer
	if err := s.emailHTML.ExecuteTemplate(&html, name+"-html", data); err != nil {
		slog.Error("email: rendering", "email", name, "err", err)
		return
	}
	if err := s.emailText.ExecuteTemplate(&text, name+"-text", data); err != nil {
		slog.Error("email: rendering", "email", name, "err", err)
		return
	}
	if err := s.mailer.Send(s.cfg.NotifyEmails, subject, outlookTextColors(html.String()), text.String()); err != nil {
		slog.Error("email: sending failed", "email", name, "err", err)
		return
	}
	slog.Info("email sent", "email", name, "to", len(s.cfg.NotifyEmails))
}

// outlookHead is <head> markup that only classic Outlook for Windows reads,
// inside a comment every other mail app skips. It goes in through a template
// func because html/template drops comments. Outlook lays out email with
// Word: this keeps it from scaling the layout to the display, which leaves
// thin lines between table rows, and from adding space around tables.
const outlookHead = "<!--[if mso]><noscript><xml><o:OfficeDocumentSettings><o:PixelsPerInch>96</o:PixelsPerInch></o:OfficeDocumentSettings></xml></noscript>" +
	"<style>table,td{border-collapse:collapse;mso-table-lspace:0pt;mso-table-rspace:0pt;}</style><![endif]-->"

// Classic Outlook for Windows recolors email in dark mode: dark backgrounds
// turn light and light text turns dark, which wrecks a dark design. It leaves
// two things alone: VML shapes (its own drawing format) and text with a Word
// text fill. So in Outlook only, the templates draw the page and card as VML
// ({{mso}} holds markup only Outlook reads, {{notMso}}…{{endNotMso}} markup
// it skips), and outlookTextColors gives each text color a matching fill.

func mso(s string) htmltemplate.HTML {
	return htmltemplate.HTML("<!--[if gte mso 9]>" + s + "<![endif]-->")
}

var (
	colorTag   = regexp.MustCompile(`<(?:p|td|h1|a|span|div)\b[^>]*>`)
	styleColor = regexp.MustCompile(`style="(?:[^"]*;)?\s*color:\s*#([0-9A-Fa-f]{6})`)
)

// outlookTextColors adds a class to every tag with an inline text color, and
// an Outlook-only style that sets a text fill in that color, so dark mode in
// classic Outlook can't recolor the text. Other mail apps ignore both. Tested
// in Outlook: a solid fill keeps mid-tone colors but not near-white ones,
// which Outlook still darkens; a gradient fill keeps near-white text white.
func outlookTextColors(html string) string {
	var colors []string
	html = colorTag.ReplaceAllStringFunc(html, func(tag string) string {
		m := styleColor.FindStringSubmatch(tag)
		if m == nil {
			return tag
		}
		hex := strings.ToUpper(m[1])
		if !slices.Contains(colors, hex) {
			colors = append(colors, hex)
		}
		if strings.Contains(tag, ` class="`) {
			return strings.Replace(tag, ` class="`, ` class="k`+hex+` `, 1)
		}
		i := strings.IndexAny(tag, " >")
		return tag[:i] + ` class="k` + hex + `"` + tag[i:]
	})
	if len(colors) == 0 {
		return html
	}
	var css strings.Builder
	for _, h := range colors {
		if isLight(h) {
			fmt.Fprintf(&css, ".k%s{mso-style-textfill-type:gradient;mso-style-textfill-fill-gradientfill-stoplist:\"0 \\#%s 0 100000\\,100000 \\#%s 0 100000\";color:#000000 !important;}\n", h, h, h)
			continue
		}
		fmt.Fprintf(&css, ".k%s{mso-style-textfill-type:solid;mso-style-textfill-fill-color:#%s;mso-style-textfill-fill-alpha:100.0%%;color:#%s !important;}\n", h, h, h)
	}
	return strings.Replace(html, "</head>", "<!--[if gte mso 9]><style>\n"+css.String()+"</style><![endif]-->\n</head>", 1)
}

// isLight reports whether a hex color like F3F4F6 is near white: relative
// luminance above 0.6, which puts the email's main text (F3F4F6), D1D5DB, and
// white on one side, and the grays, the link color, and red on the other.
func isLight(hex string) bool {
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return false
	}
	lin := func(c uint64) float64 {
		f := float64(c) / 255
		if f <= 0.04045 {
			return f / 12.92
		}
		return math.Pow((f+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(v>>16&255)+0.7152*lin(v>>8&255)+0.0722*lin(v&255) > 0.6
}

func loadEmailTemplates() (*htmltemplate.Template, *texttemplate.Template, error) {
	h, err := htmltemplate.New("email").Funcs(htmltemplate.FuncMap{
		"outlookHead": func() htmltemplate.HTML { return outlookHead },
		"mso":         mso,
		"notMso":      func() htmltemplate.HTML { return "<!--[if !mso]><!-->" },
		"endNotMso":   func() htmltemplate.HTML { return "<!--<![endif]-->" },
	}).ParseFS(webFS, "web/email/*.html")
	if err != nil {
		return nil, nil, err
	}
	t, err := texttemplate.ParseFS(webFS, "web/email/*.txt")
	if err != nil {
		return nil, nil, err
	}
	return h, t, nil
}
