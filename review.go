package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
)

// Team links: every upload email has a delete link, and every report email
// has its own key that can delete the files or keep them available. Only
// SHA-256 hashes of the keys are stored.

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func keyMatches(key, hash string) bool {
	return hash != "" && subtle.ConstantTimeCompare([]byte(hashKey(key)), []byte(hash)) == 1
}

// shareForKey finds the share when key is one of its team keys. Shares past
// their expiry or download limit can still be handled while on disk.
func (s *Server) shareForKey(r *http.Request, key string) (string, *Meta, bool) {
	dir, m, ok := s.store.Share(r.PathValue("id"))
	if !ok || key == "" {
		return "", nil, false
	}
	match := keyMatches(key, m.DeleteKeyHash)
	for _, h := range m.ReviewKeyHashes {
		match = keyMatches(key, h) || match
	}
	if !match {
		return "", nil, false
	}
	return dir, m, true
}

func (s *Server) shareSummary(dir string, m *Meta) (files, uploaded string) {
	list, _ := ListFiles(dir)
	var total int64
	for _, f := range list {
		total += f.Size
	}
	created := m.Created.In(s.cfg.Location)
	return plural(len(list), "file", "files") + " (" + formatSize(total) + ")",
		created.Format("Jan 2, 2006") + " at " + created.Format("3:04 PM MST")
}

// The GET pages only ask. Email scanners open every link in a message, so
// opening a link must never change anything by itself.

func (s *Server) handleDeletePage(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	dir, m, ok := s.shareForKey(r, key)
	if !ok {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	files, uploaded := s.shareSummary(dir, m)
	s.render(w, r, http.StatusOK, "confirm", "Delete files", map[string]any{
		"Icon":    "trash",
		"Heading": "Delete these files?",
		"Text":    files + ", uploaded " + uploaded + ". The download link stops working right away. This can't be undone.",
		"Action":  "/d/" + m.ID + "/delete",
		"Key":     key,
		"Button":  "Delete files",
		"Danger":  true,
	})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	dir, m, ok := s.shareForKey(r, r.PostFormValue("key"))
	if !ok {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	if err := s.store.RemoveShare(dir); err != nil {
		slog.Error("deleting share on request", "id", m.ID, "err", err)
		s.renderMessage(w, r, http.StatusInternalServerError, "Couldn't delete files", "Couldn't delete the files",
			"Something went wrong. Please try again, or delete the folder on the server.")
		return
	}
	slog.Info("share deleted on request", "id", m.ID, "ip", clientIP(r, s.cfg.TrustedProxy))
	s.render(w, r, http.StatusOK, "message", "Files deleted", map[string]any{
		"Icon":    "check",
		"Heading": "Files deleted",
		"Text":    "The files are gone from the server and the download link no longer works.",
	})
}

func (s *Server) handleKeepPage(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	dir, m, ok := s.shareForKey(r, key)
	if !ok {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	if m.Paused == nil {
		s.render(w, r, http.StatusOK, "message", "Link available", map[string]any{
			"Icon": "check", "Heading": "This link isn't paused", "Text": "Downloads are available as usual.",
		})
		return
	}
	files, uploaded := s.shareSummary(dir, m)
	if m.PausedForMalware {
		s.render(w, r, http.StatusOK, "confirm", "Unblock files", map[string]any{
			"Icon":    "check",
			"Heading": "Unblock these files?",
			"Text":    files + ", uploaded " + uploaded + ". The malware check matched some of them to a list of known malware. Unblock only if you're sure it's a mistake. Downloads start again.",
			"Action":  "/d/" + m.ID + "/keep",
			"Key":     key,
			"Button":  "Unblock",
		})
		return
	}
	s.render(w, r, http.StatusOK, "confirm", "Keep available", map[string]any{
		"Icon":    "check",
		"Heading": "Keep these files available?",
		"Text":    files + ", uploaded " + uploaded + ". Downloads start again. If someone reports it again, you'll get another email, but the link won't pause.",
		"Action":  "/d/" + m.ID + "/keep",
		"Key":     key,
		"Button":  "Keep available",
	})
}

func (s *Server) handleKeep(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	dir, m, ok := s.shareForKey(r, r.PostFormValue("key"))
	if !ok {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	malware := false
	_, err := s.store.UpdateMeta(dir, func(m *Meta) bool {
		if m.PausedForMalware {
			// A false positive: unblock, but later reports still pause the link.
			malware = true
			m.Paused, m.PausedForMalware = nil, false
			return true
		}
		m.Paused, m.Kept = nil, true
		return true
	})
	if err != nil {
		slog.Error("keeping share available", "id", m.ID, "err", err)
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	if malware {
		slog.Info("share unblocked after malware check", "id", m.ID, "ip", clientIP(r, s.cfg.TrustedProxy))
	} else {
		slog.Info("share kept available after report", "id", m.ID, "ip", clientIP(r, s.cfg.TrustedProxy))
	}
	s.render(w, r, http.StatusOK, "message", "Downloads are back on", map[string]any{
		"Icon":    "check",
		"Heading": "Downloads are back on",
		"Text":    "The link works again until it expires or runs out of downloads.",
	})
}

// ---- Reports ----

const (
	reportsPerIP       = 10 // per hour, across all links
	reportEmailsPerDay = 3  // per link, so a kept link can't flood the inbox
)

// reportReasons are the choices on the report form, in the order shown.
var reportReasons = []struct{ Value, Label string }{
	{"malware", "Malware or a virus"},
	{"phishing", "Phishing or a scam"},
	{"copyright", "Copyright infringement"},
	{"illegal", "Illegal content"},
	{"other", "Something else"},
}

// reasonLabel returns the label for a submitted reason, or "" if it isn't one.
func reasonLabel(value string) string {
	for _, r := range reportReasons {
		if r.Value == value {
			return r.Label
		}
	}
	return ""
}

// takingALook follows the copy rule: name the owner when the brand is custom,
// otherwise speak as "we" ("Acme takes a look" or "we take a look").
func (s *Server) takingALook() string {
	if o := s.owner(); o != "" {
		return o + " takes a look"
	}
	return "we take a look"
}

// reportable finds a share that can be reported: on disk, not expired and
// not out of downloads. Paused shares count, so the reporter gets an answer.
func (s *Server) reportable(w http.ResponseWriter, r *http.Request) (string, *Meta, bool) {
	dir, m, ok := s.store.Share(r.PathValue("id"))
	if !ok {
		s.renderGone(w, r, http.StatusNotFound)
		return "", nil, false
	}
	if !s.now().Before(m.Expires) || m.limitHit() {
		s.renderGone(w, r, http.StatusGone)
		return "", nil, false
	}
	return dir, m, true
}

func (s *Server) renderUnderReview(w http.ResponseWriter, r *http.Request, m *Meta, status int) {
	text := "Someone reported this link, so downloads are paused while " + s.takingALook() + ". Please try again later."
	if m.PausedForMalware {
		text = "Downloads are paused while " + s.takingALook() + ". Please try again later."
	}
	s.render(w, r, status, "message", "Link under review", map[string]any{
		"Icon":    "pause",
		"Heading": "This link is under review",
		"Text":    text,
	})
}

func (s *Server) renderReportForm(w http.ResponseWriter, r *http.Request, status int, m *Meta, reason, problem string) {
	s.render(w, r, status, "report", "Report this link", map[string]any{
		"Action":  "/d/" + m.ID + "/report",
		"Owner":   s.owner(),
		"Reasons": reportReasons,
		"Reason":  reason,
		"Error":   problem,
	})
}

func (s *Server) handleReportPage(w http.ResponseWriter, r *http.Request) {
	_, m, ok := s.reportable(w, r)
	if !ok {
		return
	}
	if m.Paused != nil {
		s.renderUnderReview(w, r, m, http.StatusOK)
		return
	}
	s.renderReportForm(w, r, http.StatusOK, m, "", "")
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	dir, m, ok := s.reportable(w, r)
	if !ok {
		return
	}
	if m.Paused != nil {
		s.renderUnderReview(w, r, m, http.StatusOK)
		return
	}
	reason := r.PostFormValue("reason")
	label := reasonLabel(reason)
	if label == "" {
		s.renderReportForm(w, r, http.StatusBadRequest, m, "", "Choose what's wrong with these files.")
		return
	}
	ip := clientIP(r, s.cfg.TrustedProxy)
	if s.cfg.TurnstileEnabled() && !s.verifyTurnstile(r.Context(), r.PostFormValue("cf-turnstile-response"), ip) {
		s.renderReportForm(w, r, http.StatusForbidden, m, reason, msgTurnstile)
		return
	}
	if !s.reportLimiter.Allow(ip) {
		slog.Warn("report declined, too many from this address", "id", m.ID, "ip", ip)
		s.renderReportForm(w, r, http.StatusTooManyRequests, m, reason,
			"You've sent a lot of reports. Please try again in an hour.")
		return
	}

	var key string
	already := false
	m, err := s.store.UpdateMeta(dir, func(m *Meta) bool {
		if m.Paused != nil {
			already = true
			return false
		}
		if !m.Kept {
			t := s.now()
			m.Paused = &t
		}
		// Without email the link still pauses; nobody gets Delete or Keep links,
		// so it stays paused until it expires or its folder is deleted.
		if s.cfg.EmailEnabled() && s.shareReportLimiter.Allow(m.ID) {
			s.shareReportLimiter.Fail(m.ID)
			key = randomID(32)
			m.ReviewKeyHashes = append(m.ReviewKeyHashes, hashKey(key))
		}
		return m.Paused != nil || key != ""
	})
	if err != nil {
		s.renderGone(w, r, http.StatusNotFound)
		return
	}
	if already {
		s.renderUnderReview(w, r, m, http.StatusOK)
		return
	}
	s.reportLimiter.Fail(ip)
	reporter := uploaderInfo(r, s.cfg.TrustedProxy)
	slog.Warn("link reported", "id", m.ID, "ip", ip, "reason", reason, "paused", m.Paused != nil, "emailed", key != "")
	if key != "" {
		go s.sendReportNotification(dir, m, reporter, label, key)
	}
	text := "Downloads are paused while " + s.takingALook() + "."
	if m.Paused == nil {
		text = "We've been notified."
		if o := s.owner(); o != "" {
			text = o + " has been notified."
		}
	}
	s.render(w, r, http.StatusOK, "message", "Report sent", map[string]any{
		"Icon":    "check",
		"Heading": "Thanks for the report",
		"Text":    text,
	})
}

// labeled copies uploader details with a prefix: "Reporter IP address".
func labeled(prefix string, u Uploader) []emailDetail {
	out := uploaderDetails(u)
	for i := range out {
		label := out[i].Label
		if !strings.HasPrefix(label, "IP") {
			label = strings.ToLower(label)
		}
		out[i].Label = prefix + " " + label
	}
	return out
}

func (s *Server) sendReportNotification(dir string, m *Meta, reporter Uploader, reason, key string) {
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
	created := m.Created.In(s.cfg.Location)

	data := s.emailBase()
	data["Heading"] = "Link reported"
	intro := fmt.Sprintf("Someone reported the link for %s (%s) uploaded on %s at %s.", count, formatSize(total),
		created.Format("Jan 2, 2006"), created.Format("3:04 PM MST"))
	if m.Paused != nil {
		intro += " Downloads are paused until you decide."
	} else {
		intro += " You kept this link available after an earlier report, so downloads weren't paused."
	}
	data["Intro"] = intro
	data["Reason"] = reason
	data["Rows"] = emailRows(files)
	base := s.shareURL(m.ID)
	data["DeleteURL"] = base + "/delete?key=" + key
	if m.Paused != nil {
		data["KeepURL"] = base + "/keep?key=" + key
	}
	details := []emailDetail{{Label: "Reported", Value: formatTime(s.now(), s.cfg.Location)}}
	details = append(details, labeled("Reporter", reporter)...)
	details = append(details, labeled("Uploader", m.Uploader)...)
	details = append(details, emailDetail{Label: "Server folder", Value: filepath.ToSlash(dir) + "/", Mono: true})
	data["Details"] = details
	data["Footer"] = "You're receiving this because your address is on the notification list."
	s.sendEmail("report", fmt.Sprintf("Link reported: %s (%s)", count, formatSize(total)), data)
}
