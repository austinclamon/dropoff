package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(envFrom(map[string]string{"BASE_URL": "https://files.example.com/"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "https://files.example.com" {
		t.Errorf("BaseURL = %q", c.BaseURL)
	}
	if c.MaxUploadSize != 10<<30 || c.MaxFilesPerUpload != 1000 || c.MaxTotalSize != 100<<30 {
		t.Errorf("limits = %d %d %d", c.MaxUploadSize, c.MaxFilesPerUpload, c.MaxTotalSize)
	}
	if !slices.Equal(c.DownloadLimitOptions, []int{1, 5, 10}) {
		t.Errorf("download limit options = %v; Unlimited should not be a default", c.DownloadLimitOptions)
	}
	if c.DefaultExpiry != 7*24*time.Hour || c.DefaultDownloadLimit != 10 {
		t.Errorf("defaults = %v %d", c.DefaultExpiry, c.DefaultDownloadLimit)
	}
	if c.EmailEnabled() || c.TurnstileEnabled() || c.MatomoEnabled() || c.AllowIndexing || c.TrustedProxy {
		t.Error("optional features should be off by default")
	}
}

func TestLoadConfigReportsEveryProblem(t *testing.T) {
	_, err := LoadConfig(envFrom(map[string]string{
		"BRAND_COLOR":        "blue",
		"MAX_UPLOAD_SIZE":    "lots",
		"DEFAULT_EXPIRY":     "2d",
		"TURNSTILE_SITE_KEY": "x",
		"SMTP_HOST":          "smtp.example.com",
		"TZ":                 "Mars/Base",
	}))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"BASE_URL", "BRAND_COLOR", "MAX_UPLOAD_SIZE", "DEFAULT_EXPIRY", "TURNSTILE", "SMTP_HOST/SMTP_FROM/NOTIFY_EMAILS", "TZ"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %s:\n%v", want, err)
		}
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"10GB": 10 << 30, "500 MB": 500 << 20, "1.5G": 3 << 29, "2048": 2048, "1tb": 1 << 40, "0": 0,
	}
	for in, want := range cases {
		got, err := parseSize(in)
		if err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "GB", "-1GB", "ten"} {
		if _, err := parseSize(bad); err == nil {
			t.Errorf("parseSize(%q) should fail", bad)
		}
	}
}

func TestFormatting(t *testing.T) {
	cases := map[int64]string{
		0: "0 bytes", 1: "1 byte", 2048: "2 KB", 412 << 20: "412 MB",
		3436 << 20: "3.4 GB", 3277 << 20: "3.2 GB", 11586 << 20: "11.3 GB",
	}
	for in, want := range cases {
		if got := formatSize(in); got != want {
			t.Errorf("formatSize(%d) = %q; want %q", in, got, want)
		}
	}
	if got := formatCount(1234567); got != "1,234,567" {
		t.Errorf("formatCount = %q", got)
	}
	if got := durationLabel(7 * 24 * time.Hour); got != "7 days" {
		t.Errorf("durationLabel = %q", got)
	}
	if got := limitLabel(0); got != "Unlimited" {
		t.Errorf("limitLabel(0) = %q", got)
	}
	loc, _ := time.LoadLocation("America/Denver")
	ts := time.Date(2026, 12, 19, 22, 58, 0, 0, time.UTC)
	if got := formatTime(ts, loc); got != "Dec 19, 2026, 3:58 PM MST" {
		t.Errorf("formatTime = %q", got)
	}
}
