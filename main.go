// Dropoff is a simple, self-hosted file drop: upload files, get a link,
// and the files are removed after a set time or number of downloads.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))

	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Dropoff can't start because of these settings:")
		for _, e := range unwrapAll(err) {
			fmt.Fprintln(os.Stderr, "  -", e)
		}
		os.Exit(1)
	}
	store, err := NewStore(cfg.DataDir, cfg.Location)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Dropoff can't start:", err)
		os.Exit(1)
	}
	srv, err := NewServer(cfg, store)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Dropoff can't start:", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store.Cleanup(time.Now())
	srv.ResumeChecks()
	go func() {
		t := time.NewTicker(cleanupEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				store.Cleanup(now)
				srv.Tidy()
			}
		}
	}()

	httpServer := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.Port),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		httpServer.Shutdown(shutdown)
	}()

	slog.Info("Dropoff started", "port", cfg.Port, "base_url", cfg.BaseURL, "data_dir", cfg.DataDir,
		"email", cfg.EmailEnabled(), "password", cfg.UploadPassword != "", "turnstile", cfg.TurnstileEnabled(),
		"matomo", cfg.MatomoEnabled(), "trusted_proxy", cfg.TrustedProxy,
		"public_links", cfg.PublicLinks, "malware_check", cfg.MalwareCheck)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "Dropoff stopped:", err)
		os.Exit(1)
	}
	slog.Info("Dropoff stopped")
}

func unwrapAll(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}
