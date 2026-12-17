package main

import (
	"net"
	"net/http"
	"regexp"
	"strings"
)

// clientIP returns the visitor's IP. Proxy headers are only trusted when
// TRUSTED_PROXY is on, because anyone can send them.
func clientIP(r *http.Request, trusted bool) string {
	if trusted {
		if ip := validIP(r.Header.Get("CF-Connecting-IP")); ip != "" {
			return ip
		}
		// The proxy appends the address it saw; earlier entries can be faked.
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			last := xff[len(xff)-1]
			if i := strings.LastIndex(last, ","); i >= 0 {
				last = last[i+1:]
			}
			if ip := validIP(last); ip != "" {
				return ip
			}
		}
		if ip := validIP(r.Header.Get("X-Real-IP")); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func validIP(s string) string {
	s = strings.TrimSpace(s)
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	return ""
}

// uploaderInfo collects the details shown in emails.
func uploaderInfo(r *http.Request, trusted bool) Uploader {
	u := Uploader{
		IP:       clientIP(r, trusted),
		Device:   describeDevice(r.UserAgent()),
		Language: firstLanguage(r.Header.Get("Accept-Language")),
	}
	if trusted {
		city := cleanHeader(r.Header.Get("cf-ipcity"))
		country := cleanHeader(r.Header.Get("cf-ipcountry"))
		if country == "XX" || country == "T1" {
			country = ""
		}
		switch {
		case city != "" && country != "":
			u.Location = city + ", " + country
		default:
			u.Location = city + country
		}
	}
	return u
}

func cleanHeader(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 80 {
		s = s[:80]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

var langPattern = regexp.MustCompile(`^[A-Za-z]{1,8}(-[A-Za-z0-9]{1,8})*$`)

func firstLanguage(h string) string {
	first, _, _ := strings.Cut(h, ",")
	first, _, _ = strings.Cut(first, ";")
	first = strings.TrimSpace(first)
	if first == "*" || !langPattern.MatchString(first) {
		return ""
	}
	return first
}

// describeDevice turns a User-Agent into "Safari on iPhone" style text.
func describeDevice(ua string) string {
	if ua == "" {
		return "Unknown device"
	}
	browser := ""
	switch {
	case strings.Contains(ua, "Edg/") || strings.Contains(ua, "EdgA/") || strings.Contains(ua, "EdgiOS/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/") || strings.Contains(ua, "Opera"):
		browser = "Opera"
	case strings.Contains(ua, "SamsungBrowser/"):
		browser = "Samsung Internet"
	case strings.Contains(ua, "Firefox/") || strings.Contains(ua, "FxiOS/"):
		browser = "Firefox"
	case strings.Contains(ua, "CriOS/") || strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/") && strings.Contains(ua, "Version/"):
		browser = "Safari"
	}
	os := ""
	switch {
	case strings.Contains(ua, "iPhone"):
		os = "iPhone"
	case strings.Contains(ua, "iPad"):
		os = "iPad"
	case strings.Contains(ua, "Android"):
		os = "Android"
	case strings.Contains(ua, "Windows"):
		os = "Windows"
	case strings.Contains(ua, "CrOS"):
		os = "ChromeOS"
	case strings.Contains(ua, "Macintosh") || strings.Contains(ua, "Mac OS X"):
		os = "macOS"
	case strings.Contains(ua, "Linux"):
		os = "Linux"
	}
	switch {
	case browser != "" && os != "":
		return browser + " on " + os
	case browser != "":
		return browser
	case os != "":
		return os
	}
	// Tools like curl: show the first product name.
	name, _, _ := strings.Cut(ua, "/")
	name = cleanHeader(name)
	if len(name) > 40 {
		name = name[:40]
	}
	if name == "" {
		return "Unknown device"
	}
	return name
}
