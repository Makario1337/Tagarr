// Command tagarr is a self-hosted metadata server for Lidarr.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in minimal images

	"tagarr/internal/auth"
	"tagarr/internal/config"
	"tagarr/internal/db"
	"tagarr/internal/providers"
	"tagarr/internal/secret"
	"tagarr/internal/server"
	"tagarr/internal/service"
	"tagarr/internal/sources"
	"tagarr/internal/store"
	"tagarr/internal/worker"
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
	if len(os.Args) > 1 && os.Args[1] == "genkey" {
		fmt.Println(secret.GenerateKey())
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "reset-auth" {
		if err := resetAuth(); err != nil {
			fmt.Fprintln(os.Stderr, "reset-auth:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, "usage: tagarr [healthcheck|version|genkey|reset-auth]")
		os.Exit(2)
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

// resetAuth deletes the web UI accounts and sessions; the next visit shows first-run setup again.
// Run inside the container: docker exec tagarr tagarr reset-auth
func resetAuth() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log, _ := newLogger("warn", "text")
	// Same user as the server, or SQLite's -wal/-shm files could end up owned by root.
	if err := dropPrivileges(cfg, log); err != nil {
		return err
	}
	ctx := context.Background()
	database, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer database.Close()
	if err := store.New(database).DeleteAllUsers(ctx); err != nil {
		return err
	}
	fmt.Println("All web UI accounts and sessions were removed. Open Tagarr in a browser to create a new admin account.")
	return nil
}

func run() error {
	server.Version = version
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log, levelVar := newLogger(cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)

	box, err := secret.New(cfg.SecretKey)
	if err != nil {
		return err
	}
	if err := dropPrivileges(cfg, log); err != nil {
		return err
	}
	syscall.Umask(0o077) // the database holds credentials: new files are readable by Tagarr's user only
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
	for _, f := range []string{cfg.DBPath, cfg.DBPath + "-wal", cfg.DBPath + "-shm"} {
		if err := os.Chmod(f, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("can't restrict database file permissions", "file", f, "err", err)
		}
	}
	st := store.New(database)
	st.Secrets = box
	if err := st.InitSecrets(ctx, cfg.ResetSecrets); err != nil {
		return err
	}
	if cfg.ResetSecrets {
		log.Warn("TAGARR_RESET_SECRETS is set: credentials encrypted with another key were deleted; remove the variable")
	}

	if cfg.MBContact == "" {
		log.Info("tip: set a contact (URL or e-mail) for MusicBrainz on the Sources page; MusicBrainz asks for it in the User-Agent")
	}
	proxies, err := auth.ParseProxies(cfg.TrustedProxies)
	if err != nil {
		return err
	}
	reg := providers.NewRegistry()
	src := sources.NewManager(st, reg, log, version)
	if err := src.Init(ctx, sources.Seed{MBURL: cfg.MBURL, MBContact: cfg.MBContact, MBRateMs: cfg.MBRateMs}); err != nil {
		return fmt.Errorf("providers: %w", err)
	}

	scfg := service.DefaultConfig()
	scfg.OnDemandBudget = cfg.OnDemandBudget
	svc, err := service.New(st, reg, log, scfg)
	if err != nil {
		return err
	}
	svc.ProviderTTL = src.CacheTTL
	if err := svc.CheckIDs(ctx); err != nil {
		return err
	}
	wk := worker.New(svc, log, src.CacheTTL)
	if err := wk.Load(ctx); err != nil {
		return fmt.Errorf("worker settings: %w", err)
	}
	svc.Queue = wk

	deviceKey, err := box.Derive("tagarr trusted browser v1")
	if err != nil {
		return err
	}
	srv, err := server.New(ctx, svc, st, log, server.Options{
		DeviceKey: deviceKey,
		Sources:   src, LevelVar: levelVar, Proxies: proxies, InsecureCookies: cfg.DisableSecure,
		EnvAuthMode: cfg.MetadataAuth, EnvAPIKey: cfg.MetadataAPIKey, Worker: wk,
	})
	if err != nil {
		return err
	}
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
	workerDone := make(chan struct{})
	go func() { wk.Run(bgCtx); close(workerDone) }()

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
	// Stop the worker first: its running jobs go back to the queue (without counting an attempt) well within
	// Docker's stop timeout, even while a slow Lidarr request keeps the HTTP server busy.
	bgCancel()
	select {
	case <-workerDone:
	case <-time.After(5 * time.Second):
		log.Warn("worker did not stop in time")
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		log.Warn("http shutdown", "err", err)
	}
	log.Info("stopped")
	return nil
}
