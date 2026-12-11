// Command tagarr is a self-hosted metadata server for Lidarr.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in minimal images

	"tagarr/internal/config"
	"tagarr/internal/db"
	"tagarr/internal/httpx"
	"tagarr/internal/providers"
	"tagarr/internal/providers/musicbrainz"
	"tagarr/internal/ratelimit"
	"tagarr/internal/server"
	"tagarr/internal/service"
	"tagarr/internal/store"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version)
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// healthcheck is used by the Docker HEALTHCHECK (the image has no curl/wget).
func healthcheck() int {
	port := os.Getenv("TAGARR_PORT")
	if port == "" {
		port = "8689"
	}
	c := http.Client{Timeout: 4 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "status", resp.StatusCode)
		return 1
	}
	return 0
}

func newLogger(level, format string) (*slog.Logger, *slog.LevelVar) {
	lv := new(slog.LevelVar)
	_ = lv.UnmarshalText([]byte(level))
	opts := &slog.HandlerOptions{Level: lv}
	var h slog.Handler = slog.NewJSONHandler(os.Stdout, opts)
	if format == "text" {
		h = slog.NewTextHandler(os.Stdout, opts)
	}
	return slog.New(h), lv
}

func run() error {
	server.Version = version
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log, _ := newLogger(cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)

	if err := dropPrivileges(cfg, log); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.ConfigDir, 0o750); err != nil {
		return fmt.Errorf("config dir: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	database, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer database.Close()
	st := store.New(database)

	ua := "Tagarr/" + version + " ( self-hosted Lidarr metadata server )"
	if cfg.MBContact != "" {
		ua = "Tagarr/" + version + " ( " + cfg.MBContact + " )"
	} else {
		log.Warn("TAGARR_MB_CONTACT is not set: MusicBrainz asks for contact info (URL or e-mail) in the User-Agent")
	}
	mbRate := time.Duration(cfg.MBRateMs) * time.Millisecond
	if cfg.MBRateMs < 0 {
		mbRate = 1100 * time.Millisecond // official server: ~1 req/s
		if cfg.MBURL != "" && !strings.Contains(cfg.MBURL, "musicbrainz.org") {
			mbRate = 0 // own mirror
		}
	}
	mbClient := httpx.New(ratelimit.New(mbRate), ua, 30*time.Second)
	mb := musicbrainz.New(cfg.MBURL, mbClient, log.With("provider", "musicbrainz"))
	reg := providers.NewRegistry(providers.Entry{Provider: mb, Enabled: true, Priority: 0})

	scfg := service.DefaultConfig()
	scfg.OnDemandBudget = cfg.OnDemandBudget
	svc, err := service.New(st, reg, log, scfg)
	if err != nil {
		return err
	}
	if err := svc.CheckIDs(ctx); err != nil {
		return err
	}
	q := service.NewMemQueue(svc, log)
	svc.Queue = q

	srv := server.New(svc, st, log)
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second, // first-time fetches can take a while (Lidarr waits 100 s)
		IdleTimeout:       120 * time.Second,
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	go srv.Run(bgCtx)
	go q.Run(bgCtx)

	errCh := make(chan error, 1)
	go func() {
		log.Info("tagarr listening", "addr", cfg.Addr, "version", version, "db", cfg.DBPath)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errCh:
		if err != nil {
			return err
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		log.Warn("http shutdown", "err", err)
	}
	bgCancel()
	log.Info("stopped")
	return nil
}
