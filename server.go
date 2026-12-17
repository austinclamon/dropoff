package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	htmltemplate "html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	texttemplate "text/template"
	"time"
)

//go:embed web
var webFS embed.FS

type Server struct {
	cfg                *Config
	store              *Store
	pages              map[string]*htmltemplate.Template
	emailHTML          *htmltemplate.Template
	emailText          *texttemplate.Template
	mailer             Mailer
	pwLimiter          *rateLimiter
	reportLimiter      *rateLimiter // reports per address
	shareReportLimiter *rateLimiter // report emails per link
	lookupHash         func(ctx context.Context, sha256 string) (hashResult, error)
	dohURL             string
	retryWait          time.Duration // between tries of a failed malware lookup
	checkMu            sync.Mutex    // one malware check at a time
	httpClient         *http.Client
	turnstileURL       string
	now                func() time.Time
	locks              sync.Map
	started            sync.Map // "share/file/ip" -> when its counted download began
	staticVer          string
	csp                string
	themeCSS           []byte
	markPNG            []byte // the mark for emails, which can't show SVG

	storageFullMu sync.Mutex
}

func NewServer(cfg *Config, store *Store) (*Server, error) {
	s := &Server{
		cfg:          cfg,
		store:        store,
		mailer:       &smtpMailer{cfg: cfg},
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		turnstileURL: "https://challenges.cloudflare.com/turnstile/v0/siteverify",
		dohURL:       cymruDoH,
		retryWait:    time.Second,
		now:          time.Now,
	}
	s.pwLimiter = newRateLimiter(10, 15*time.Minute, func() time.Time { return s.now() })
	s.reportLimiter = newRateLimiter(reportsPerIP, time.Hour, func() time.Time { return s.now() })
	s.shareReportLimiter = newRateLimiter(reportEmailsPerDay, 24*time.Hour, func() time.Time { return s.now() })
	s.lookupHash = s.cymruLookup

	pages, err := loadPages()
	if err != nil {
		return nil, err
	}
	s.pages = pages
	if s.emailHTML, s.emailText, err = loadEmailTemplates(); err != nil {
		return nil, err
	}

	s.themeCSS = []byte(themeCSS(cfg.BrandColor))
	s.markPNG = renderMark(cfg.BrandColor)
	h := sha256.New()
	fs.WalkDir(webFS, "web/static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := webFS.ReadFile(p)
			h.Write(b)
		}
		return nil
	})
	h.Write(s.themeCSS)
	s.staticVer = hex.EncodeToString(h.Sum(nil))[:10]
	s.csp = buildCSP(cfg)
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleUploadPage)
	mux.HandleFunc("GET /d/{id}", s.handleDownloadPage)
	mux.HandleFunc("GET /d/{id}/f/{path...}", s.handleFile)
	mux.HandleFunc("GET /d/{id}/zip/{folder...}", s.handleZipFolder)
	mux.HandleFunc("GET /d/{id}/all.zip", s.handleZipAll)
	mux.HandleFunc("GET /d/{id}/qr.svg", s.handleQR)
	mux.HandleFunc("GET /d/{id}/files", s.handleFileList)
	mux.HandleFunc("GET /d/{id}/delete", s.handleDeletePage)
	mux.Handle("POST /d/{id}/delete", withReadDeadline(time.Minute, s.handleDelete))
	mux.HandleFunc("GET /d/{id}/keep", s.handleKeepPage)
	mux.Handle("POST /d/{id}/keep", withReadDeadline(time.Minute, s.handleKeep))
	mux.HandleFunc("GET /d/{id}/report", s.handleReportPage)
	mux.Handle("POST /d/{id}/report", withReadDeadline(time.Minute, s.handleReport))

	// Read deadlines stop very slow request bodies from holding connections.
	mux.Handle("POST /api/password", withReadDeadline(time.Minute, s.handlePasswordCheck))
	mux.Handle("POST /api/uploads", withReadDeadline(2*time.Minute, s.handleStartUpload))
	mux.HandleFunc("HEAD /api/uploads/{upload}/{n}", s.handleUploadOffset)
	mux.Handle("PATCH /api/uploads/{upload}/{n}", withReadDeadline(15*time.Minute, s.handleUploadChunk))
	mux.Handle("POST /api/uploads/{upload}/pack", withReadDeadline(15*time.Minute, s.handlePack))
	mux.Handle("POST /api/uploads/{upload}/sizes", withReadDeadline(time.Minute, s.handleSizes))
	mux.Handle("POST /api/uploads/{upload}/complete", withReadDeadline(time.Minute, s.handleCompleteUpload))
	mux.HandleFunc("DELETE /api/uploads/{upload}", s.handleCancelUpload)

	mux.HandleFunc("GET /robots.txt", s.handleRobots)
	mux.HandleFunc("GET /favicon.svg", s.handleFavicon)
	mux.HandleFunc("GET /mark.png", s.handleMark)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/favicon.svg", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /static/theme.css", s.handleTheme)
	static, _ := fs.Sub(webFS, "web/static")
	mux.Handle("GET /static/", cacheStatic(http.StripPrefix("/static/", http.FileServerFS(static))))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.renderMessage(w, r, http.StatusNotFound, "Page not found",
			"Page not found", "Check the address and try again.")
	})
	return s.headers(mux)
}

// withReadDeadline sets a per-route limit; the server has no overall one.
func withReadDeadline(d time.Duration, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
		h(w, r)
	})
}

func cacheStatic(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") { // no folder listings
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=604800")
		h.ServeHTTP(w, r)
	})
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func buildCSP(cfg *Config) string {
	script := []string{"'self'"}
	connect := []string{"'self'"}
	frame := []string{"'none'"}
	if cfg.TurnstileEnabled() {
		script = append(script, "https://challenges.cloudflare.com")
		frame = []string{"https://challenges.cloudflare.com"}
	}
	if cfg.MatomoEnabled() {
		o := originOf(cfg.MatomoURL)
		script = append(script, o)
		connect = append(connect, o)
	}
	return strings.Join([]string{
		"default-src 'self'",
		"script-src " + strings.Join(script, " "),
		"style-src 'self'",
		"img-src 'self' data: https:",
		"font-src 'self'",
		"connect-src " + strings.Join(connect, " "),
		"frame-src " + strings.Join(frame, " "),
		"frame-ancestors 'none'",
		"base-uri 'none'",
		"form-action 'self'",
		"object-src 'none'",
	}, "; ")
}

func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", s.csp)
		h.Set("X-Frame-Options", "DENY")
		if !s.cfg.AllowIndexing || strings.HasPrefix(r.URL.Path, "/d/") {
			h.Set("X-Robots-Tag", "noindex, nofollow")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if s.cfg.AllowIndexing {
		w.Write([]byte("User-agent: *\nDisallow: /d/\nDisallow: /api/\n"))
		return
	}
	w.Write([]byte("User-agent: *\nDisallow: /\n"))
}

func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="9" fill="%s"/><g transform="translate(6 6) scale(.8333)" fill="none" stroke="#fff" stroke-width="2.6" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3v11M7.5 9.5L12 14l4.5-4.5M4 14v4a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-4"/></g></svg>`, s.cfg.BrandColor)
}

func (s *Server) handleTheme(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Write(s.themeCSS)
}

// liftColor mixes a hex color toward white: 0.45 gives readable link text on dark.
func liftColor(hexColor string, amount float64) string {
	n, err := strconv.ParseUint(strings.TrimPrefix(hexColor, "#"), 16, 32)
	if err != nil {
		return hexColor
	}
	lift := func(c uint64) uint64 { return uint64(float64(c) + (255-float64(c))*amount + 0.5) }
	return fmt.Sprintf("#%02X%02X%02X", lift(n>>16), lift((n>>8)&255), lift(n&255))
}

func themeCSS(brand string) string {
	text := liftColor(brand, 0.45)
	hover := liftColor(brand, 0.7)
	return fmt.Sprintf(`:root{--brand:%[1]s;--brand-text:%[2]s;--brand-hover:%[3]s;--brand-soft:%[1]s33;--brand-wash:%[1]s0D;--brand-border:%[1]s73;--brand-folder:%[1]s26;--brand-drag:%[1]s1F}
`, brand, text, hover)
}

// ---- Page rendering ----

type pageData struct {
	Title      string
	Page       string
	Brand      string
	Owner      string // the brand when it was customized, else ""
	LogoURL    string
	FaviconURL string
	FooterText string
	FooterURL  string
	FooterLink string
	NoIndex    bool
	V          string
	MatomoURL  string
	MatomoSite string
	MatomoPath string
	Turnstile  string
	D          map[string]any
}

func loadPages() (map[string]*htmltemplate.Template, error) {
	base, err := htmltemplate.ParseFS(webFS, "web/templates/layout.html", "web/templates/icons.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*htmltemplate.Template{}
	for _, name := range []string{"upload", "download", "message", "confirm", "report"} {
		t, err := base.Clone()
		if err != nil {
			return nil, err
		}
		if _, err := t.ParseFS(webFS, "web/templates/"+name+".html"); err != nil {
			return nil, err
		}
		pages[name] = t
	}
	return pages, nil
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page, title string, d map[string]any) {
	p := pageData{
		Title:      title,
		Page:       page,
		Brand:      s.cfg.BrandName,
		Owner:      s.owner(),
		LogoURL:    s.cfg.LogoURL,
		FaviconURL: s.cfg.FaviconURL,
		FooterText: s.cfg.FooterText,
		FooterURL:  s.cfg.FooterURL,
		NoIndex:    !s.cfg.AllowIndexing || page != "upload",
		V:          s.staticVer,
		D:          d,
	}
	if p.FooterURL != "" {
		if u, err := url.Parse(p.FooterURL); err == nil {
			p.FooterLink = strings.TrimSuffix(u.Host+u.Path, "/")
		}
	}
	if s.cfg.MatomoEnabled() {
		p.MatomoURL = s.cfg.MatomoURL + "/"
		p.MatomoSite = s.cfg.MatomoSiteID
		p.MatomoPath = r.URL.Path
		if strings.HasPrefix(r.URL.Path, "/d/") {
			p.MatomoPath = "/d/[share]"
			for _, page := range []string{"delete", "keep", "report"} {
				if strings.HasSuffix(r.URL.Path, "/"+page) {
					p.MatomoPath = "/d/[share]/" + page // never the share ID or a key
				}
			}
		}
	}
	if (page == "upload" || page == "report") && s.cfg.TurnstileEnabled() {
		p.Turnstile = s.cfg.TurnstileSiteKey
	}
	var buf bytes.Buffer
	if err := s.pages[page].ExecuteTemplate(&buf, "layout", p); err != nil {
		slog.Error("rendering page", "page", page, "err", err)
		http.Error(w, "Something went wrong. Please try again.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		w.Write(buf.Bytes())
	}
}

func (s *Server) renderMessage(w http.ResponseWriter, r *http.Request, status int, title, heading, text string) {
	s.render(w, r, status, "message", title, map[string]any{"Heading": heading, "Text": text})
}

func (s *Server) renderGone(w http.ResponseWriter, r *http.Request, status int) {
	s.renderMessage(w, r, status, "Link no longer available", "This link is no longer available",
		"Shared files are removed after a set time or number of downloads. Please ask the sender for a new link.")
}

type option struct {
	Value    string
	Label    string
	Selected bool
}

func (s *Server) handleUploadPage(w http.ResponseWriter, r *http.Request) {
	var expiry, limits []option
	for _, d := range s.cfg.ExpiryOptions {
		expiry = append(expiry, option{durationCode(d), durationLabel(d), d == s.cfg.DefaultExpiry})
	}
	for _, n := range s.cfg.DownloadLimitOptions {
		limits = append(limits, option{strconv.Itoa(n), limitLabel(n), n == s.cfg.DefaultDownloadLimit})
	}
	limitText := "Up to " + formatSize(s.cfg.MaxUploadSize)
	if s.cfg.MaxFilesPerUpload > 0 {
		limitText += " and " + formatCount(s.cfg.MaxFilesPerUpload) + " files"
	}
	s.render(w, r, http.StatusOK, "upload", "Share files", map[string]any{
		"Expiry":       expiry,
		"Limits":       limits,
		"LimitText":    limitText + " per upload",
		"MaxSize":      s.cfg.MaxUploadSize,
		"MaxLabel":     formatSize(s.cfg.MaxUploadSize),
		"MaxFiles":     s.cfg.MaxFilesPerUpload,
		"Parallel":     s.cfg.ParallelUploads,
		"Password":     s.cfg.UploadPassword != "",
		"Notify":       s.cfg.EmailEnabled(),
		"Public":       s.cfg.PublicLinks,
		"DefaultLimit": s.cfg.DefaultDownloadLimit,
	})
}

func (s *Server) owner() string {
	if s.cfg.CustomBrand() {
		return s.cfg.BrandName
	}
	return ""
}
