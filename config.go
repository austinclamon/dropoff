package main

import (
	"errors"
	"fmt"
	"math"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config holds every setting. All of it comes from environment variables.
type Config struct {
	BaseURL  string // without trailing slash
	Port     int
	DataDir  string
	Location *time.Location

	BrandName  string
	BrandColor string
	LogoURL    string
	FaviconURL string
	FooterText string
	FooterURL  string

	MaxUploadSize        int64
	MaxFilesPerUpload    int
	ParallelUploads      int // how many files or packs a browser sends at once
	MaxTotalSize         int64
	ExpiryOptions        []time.Duration
	DefaultExpiry        time.Duration
	DownloadLimitOptions []int
	DefaultDownloadLimit int

	PublicLinks  bool // false: the uploader gets no link; the team email has it, and the files are in DATA_DIR
	MalwareCheck bool // look up each file in Team Cymru's Malware Hash Registry

	UploadPassword     string
	TurnstileSiteKey   string
	TurnstileSecretKey string
	TrustedProxy       bool

	SMTPHost     string
	SMTPPort     int
	SMTPTLS      string
	SMTPUsername string
	SMTPPassword string
	SMTPFrom     string
	NotifyEmails []string

	MatomoURL     string
	MatomoSiteID  string
	AllowIndexing bool
}

// CustomBrand reports whether BRAND_NAME was changed from the default. Copy only
// names the brand as the site owner ("Acme has been notified") when it was.
func (c *Config) CustomBrand() bool {
	return !strings.EqualFold(strings.TrimSpace(c.BrandName), "Dropoff")
}

func (c *Config) EmailEnabled() bool {
	return c.SMTPHost != "" && c.SMTPFrom != "" && len(c.NotifyEmails) > 0
}

func (c *Config) TurnstileEnabled() bool { return c.TurnstileSiteKey != "" }
func (c *Config) MatomoEnabled() bool    { return c.MatomoURL != "" }

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// LoadConfig reads settings through getenv and reports every problem at once.
func LoadConfig(getenv func(string) string) (*Config, error) {
	var errs []error
	bad := func(name, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: "+format, append([]any{name}, args...)...))
	}
	get := func(name, def string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return def
	}

	c := &Config{}

	// Basics
	c.BaseURL = strings.TrimRight(get("BASE_URL", ""), "/")
	if c.BaseURL == "" {
		bad("BASE_URL", "is required, for example https://files.example.com")
	} else if !isHTTPURL(c.BaseURL) {
		bad("BASE_URL", "must start with http:// or https:// and include a host")
	}
	c.Port = parseIntSetting(get("PORT", "8080"), "PORT", 1, 65535, bad)
	c.DataDir = get("DATA_DIR", "/data")
	tz := get("TZ", "UTC")
	if loc, err := time.LoadLocation(tz); err != nil {
		bad("TZ", "unknown time zone %q (use a name like America/Denver)", tz)
	} else {
		c.Location = loc
	}

	// Branding
	c.BrandName = get("BRAND_NAME", "Dropoff")
	c.BrandColor = strings.ToUpper(get("BRAND_COLOR", "#2563EB"))
	if !hexColor.MatchString(c.BrandColor) {
		bad("BRAND_COLOR", "must be a hex color like #2563EB")
	}
	c.LogoURL = get("LOGO_URL", "")
	if c.LogoURL != "" && !isHTTPURL(c.LogoURL) {
		bad("LOGO_URL", "must be a full http:// or https:// address")
	}
	c.FaviconURL = get("FAVICON_URL", "")
	if c.FaviconURL != "" && !isHTTPURL(c.FaviconURL) {
		bad("FAVICON_URL", "must be a full http:// or https:// address")
	}
	c.FooterText = get("FOOTER_TEXT", "")
	c.FooterURL = get("FOOTER_URL", "")
	if c.FooterURL != "" && !isHTTPURL(c.FooterURL) {
		bad("FOOTER_URL", "must be a full http:// or https:// address")
	}

	// Uploads
	c.MaxUploadSize = parseSizeSetting(get("MAX_UPLOAD_SIZE", "10GB"), "MAX_UPLOAD_SIZE", bad)
	if c.MaxUploadSize == 0 {
		bad("MAX_UPLOAD_SIZE", "must be larger than 0")
	}
	c.MaxFilesPerUpload = parseIntSetting(get("MAX_FILES_PER_UPLOAD", "1000"), "MAX_FILES_PER_UPLOAD", 0, math.MaxInt32, bad)
	c.ParallelUploads = parseIntSetting(get("PARALLEL_UPLOADS", "4"), "PARALLEL_UPLOADS", 1, 16, bad)
	c.MaxTotalSize = parseSizeSetting(get("MAX_TOTAL_SIZE", "100GB"), "MAX_TOTAL_SIZE", bad)

	for _, part := range splitList(get("EXPIRY_OPTIONS", "1h,1d,7d,30d")) {
		d, err := parseDuration(part)
		if err != nil {
			bad("EXPIRY_OPTIONS", "%v", err)
			continue
		}
		c.ExpiryOptions = append(c.ExpiryOptions, d)
	}
	if len(c.ExpiryOptions) == 0 {
		bad("EXPIRY_OPTIONS", "needs at least one option")
	}
	if d, err := parseDuration(get("DEFAULT_EXPIRY", "7d")); err != nil {
		bad("DEFAULT_EXPIRY", "%v", err)
	} else if len(c.ExpiryOptions) > 0 && !slices.Contains(c.ExpiryOptions, d) {
		bad("DEFAULT_EXPIRY", "must be one of EXPIRY_OPTIONS")
	} else {
		c.DefaultExpiry = d
	}

	for _, part := range splitList(get("DOWNLOAD_LIMIT_OPTIONS", "1,5,10")) {
		n := parseIntSetting(part, "DOWNLOAD_LIMIT_OPTIONS", 0, math.MaxInt32, bad)
		c.DownloadLimitOptions = append(c.DownloadLimitOptions, n)
	}
	if len(c.DownloadLimitOptions) == 0 {
		bad("DOWNLOAD_LIMIT_OPTIONS", "needs at least one option")
	}
	c.DefaultDownloadLimit = parseIntSetting(get("DEFAULT_DOWNLOAD_LIMIT", "10"), "DEFAULT_DOWNLOAD_LIMIT", 0, math.MaxInt32, bad)
	if len(c.DownloadLimitOptions) > 0 && !slices.Contains(c.DownloadLimitOptions, c.DefaultDownloadLimit) {
		bad("DEFAULT_DOWNLOAD_LIMIT", "must be one of DOWNLOAD_LIMIT_OPTIONS")
	}

	c.PublicLinks = parseBoolSetting(get("PUBLIC_LINKS", "true"), "PUBLIC_LINKS", bad)
	c.MalwareCheck = parseBoolSetting(get("MALWARE_CHECK", "false"), "MALWARE_CHECK", bad)

	// Access
	c.UploadPassword = getenv("UPLOAD_PASSWORD") // not trimmed: spaces may be intended
	c.TurnstileSiteKey = get("TURNSTILE_SITE_KEY", "")
	c.TurnstileSecretKey = get("TURNSTILE_SECRET_KEY", "")
	if (c.TurnstileSiteKey == "") != (c.TurnstileSecretKey == "") {
		bad("TURNSTILE_SITE_KEY/TURNSTILE_SECRET_KEY", "set both or neither")
	}
	c.TrustedProxy = parseBoolSetting(get("TRUSTED_PROXY", "false"), "TRUSTED_PROXY", bad)

	// Email
	c.SMTPHost = get("SMTP_HOST", "")
	c.SMTPPort = parseIntSetting(get("SMTP_PORT", "587"), "SMTP_PORT", 1, 65535, bad)
	c.SMTPTLS = strings.ToLower(get("SMTP_TLS", "starttls"))
	if !slices.Contains([]string{"starttls", "tls", "none"}, c.SMTPTLS) {
		bad("SMTP_TLS", "must be starttls, tls, or none")
	}
	c.SMTPUsername = get("SMTP_USERNAME", "")
	c.SMTPPassword = getenv("SMTP_PASSWORD")
	c.SMTPFrom = get("SMTP_FROM", "")
	if c.SMTPFrom != "" {
		if _, err := mail.ParseAddress(c.SMTPFrom); err != nil {
			bad("SMTP_FROM", "is not a valid address")
		}
	}
	for _, addr := range splitList(get("NOTIFY_EMAILS", "")) {
		if _, err := mail.ParseAddress(addr); err != nil {
			bad("NOTIFY_EMAILS", "%q is not a valid address", addr)
			continue
		}
		c.NotifyEmails = append(c.NotifyEmails, addr)
	}
	emailParts := 0
	for _, set := range []bool{c.SMTPHost != "", c.SMTPFrom != "", len(c.NotifyEmails) > 0} {
		if set {
			emailParts++
		}
	}
	if emailParts > 0 && emailParts < 3 {
		bad("SMTP_HOST/SMTP_FROM/NOTIFY_EMAILS", "set all three to turn on email")
	}

	// Analytics and indexing
	c.MatomoURL = strings.TrimRight(get("MATOMO_URL", ""), "/")
	c.MatomoSiteID = get("MATOMO_SITE_ID", "")
	if (c.MatomoURL == "") != (c.MatomoSiteID == "") {
		bad("MATOMO_URL/MATOMO_SITE_ID", "set both or neither")
	}
	if c.MatomoURL != "" && !isHTTPURL(c.MatomoURL) {
		bad("MATOMO_URL", "must be a full http:// or https:// address")
	}
	if c.MatomoSiteID != "" {
		if _, err := strconv.Atoi(c.MatomoSiteID); err != nil {
			bad("MATOMO_SITE_ID", "must be a number")
		}
	}
	c.AllowIndexing = parseBoolSetting(get("ALLOW_INDEXING", "false"), "ALLOW_INDEXING", bad)

	return c, errors.Join(errs...)
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func splitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseIntSetting(s, name string, lo, hi int, bad func(string, string, ...any)) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < lo || n > hi {
		bad(name, "must be a whole number from %d to %d", lo, hi)
		return lo
	}
	return n
}

func parseBoolSetting(s, name string, bad func(string, string, ...any)) bool {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	bad(name, "must be true or false")
	return false
}

func parseSizeSetting(s, name string, bad func(string, string, ...any)) int64 {
	n, err := parseSize(s)
	if err != nil {
		bad(name, "%v", err)
	}
	return n
}

// parseSize reads sizes like "10GB", "500 MB", or "1048576" (bytes). 1 GB = 1024 MB.
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	units := []struct {
		suffix string
		mult   int64
	}{
		{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1},
	}
	mult := int64(1)
	for _, u := range units {
		if strings.HasSuffix(t, u.suffix) {
			t, mult = strings.TrimSuffix(t, u.suffix), u.mult
			break
		}
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, fmt.Errorf("%q is not a size like 10GB or 500MB", s)
	}
	v := f * float64(mult)
	if v > math.MaxInt64/2 {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return int64(v), nil
}

// parseDuration reads durations like "30m", "1h", or "7d".
func parseDuration(s string) (time.Duration, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if len(t) < 2 {
		return 0, fmt.Errorf("%q is not a duration like 1h or 7d", s)
	}
	n, err := strconv.Atoi(t[:len(t)-1])
	if err != nil || n <= 0 || n > 3650*24*60 {
		return 0, fmt.Errorf("%q is not a duration like 1h or 7d", s)
	}
	switch t[len(t)-1] {
	case 'm':
		return time.Duration(n) * time.Minute, nil
	case 'h':
		return time.Duration(n) * time.Hour, nil
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("%q is not a duration like 1h or 7d", s)
}

// durationCode is the short form used in forms and the API ("7d").
func durationCode(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	default:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	}
}

// durationLabel is the friendly form shown to people ("7 days").
func durationLabel(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return plural(int(d/(24*time.Hour)), "day", "days")
	case d%time.Hour == 0:
		return plural(int(d/time.Hour), "hour", "hours")
	default:
		return plural(int(d/time.Minute), "minute", "minutes")
	}
}

func limitLabel(n int) string {
	if n == 0 {
		return "Unlimited"
	}
	return plural(n, "download", "downloads")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return formatCount(n) + " " + many
}

// formatCount adds thousands separators: 1000 -> "1,000".
func formatCount(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + formatCount(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// formatSize shows sizes the way people expect: "3.2 GB", "412 MB", "2 KB".
func formatSize(n int64) string {
	if n < 1024 {
		return plural(int(n), "byte", "bytes")
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	v := float64(n)
	unit := ""
	for _, u := range units {
		v /= 1024
		unit = u
		if v < 1024 {
			break
		}
	}
	if v < 100 {
		s := strconv.FormatFloat(math.Round(v*10)/10, 'f', 1, 64)
		return strings.TrimSuffix(s, ".0") + " " + unit
	}
	return strconv.FormatFloat(math.Round(v), 'f', 0, 64) + " " + unit
}

// formatTime is the US style used on pages and in emails: "Dec 19, 2026, 3:58 PM MST".
func formatTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("Jan 2, 2006, 3:04 PM MST")
}
