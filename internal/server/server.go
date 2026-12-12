// Package server wires Tagarr's HTTP surfaces: the Lidarr-facing metadata API and the web UI.
package server

import (
	"context"
	"html/template"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/auth"
	"tagarr/internal/service"
	"tagarr/internal/sources"
	"tagarr/internal/store"
	"tagarr/internal/worker"
)

type Server struct {
	Svc   *service.Service
	Store *store.Store
	Log   *slog.Logger
	Opts  Options

	rt      runtime
	limiter *auth.LoginLimiter
	pages   map[string]*template.Template
	reqLog  chan store.RequestLogEntry
	started time.Time
	ready   atomic.Bool
}

// Options configures the server.
type Options struct {
	Sources         *sources.Manager
	LevelVar        *slog.LevelVar // log level changed from the UI (may be nil)
	Proxies         auth.Proxies   // trusted reverse proxies
	InsecureCookies bool           // never set the Secure cookie flag
	EnvAuthMode     string         // TAGARR_METADATA_AUTH: wins over the UI setting
	EnvAPIKey       string         // TAGARR_METADATA_API_KEY: wins over the UI setting
	Worker          *worker.Worker // background refresh worker (may be nil in tests: the jobs page is then off)
	DeviceKey       []byte         // signs trusted-browser cookies (derived from TAGARR_SECRET_KEY; random if nil)
}

func New(ctx context.Context, svc *service.Service, st *store.Store, log *slog.Logger, opts Options) (*Server, error) {
	if len(opts.DeviceKey) == 0 {
		opts.DeviceKey = []byte(auth.RandomToken(32))
	}
	s := &Server{Svc: svc, Store: st, Log: log, Opts: opts, limiter: auth.NewLoginLimiter(),
		reqLog: make(chan store.RequestLogEntry, 512), started: time.Now()}
	if err := s.loadSettings(ctx); err != nil {
		return nil, err
	}
	pages, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	s.pages = pages
	return s, nil
}

// Handler builds the router.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(s.recoverer)
	r.Get("/healthz", s.handleHealth)

	meta := s.metadataRouter()
	r.With(s.logMetadata, s.metadataAuth).Mount("/api/v0.4", meta)
	r.With(s.logMetadata, s.metadataAuth).Mount("/k/{apikey}/api/v0.4", meta)

	r.Handle("/static/*", staticHandler())
	r.Group(s.uiRoutes)
	return r
}

// Run drains the request log channel into the database until ctx ends.
func (s *Server) Run(ctx context.Context) {
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-s.reqLog:
			if err := s.Store.LogRequest(context.WithoutCancel(ctx), e); err != nil {
				s.Log.Debug("request log write failed", "err", err)
			}
		case <-tick.C:
			_ = s.Store.PruneRequestLog(ctx, 2000)
			_ = s.Store.PruneSearchCache(ctx)
			_ = s.Store.PruneSessions(ctx)
			s.limiter.Prune()
		}
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.DB.PingContext(ctx); err != nil {
		s.Log.Error("health check: database unreachable", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy", "error": "database unreachable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": Version, "uptime_seconds": int(time.Since(s.started).Seconds())})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.Log.Error("panic serving request", "path", redactKey(r.URL.Path), "panic", v)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

type detailKey struct{}

type detailBox struct{ s string }

// setDetail attaches a short description to the request log entry.
func setDetail(r *http.Request, d string) {
	if b, ok := r.Context().Value(detailKey{}).(*detailBox); ok {
		if len(d) > 300 {
			d = d[:300] + "…"
		}
		b.s = d
	}
}

var keyInPath = regexp.MustCompile(`^/k/[^/]+/`)

func redactKey(p string) string { return keyInPath.ReplaceAllString(p, "/k/***/") }

// logMetadata logs metadata API requests to stdout and the dashboard's request log.
func (s *Server) logMetadata(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		box := &detailBox{}
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), detailKey{}, box)))
		dur := time.Since(start)
		path := redactKey(r.URL.Path)
		if r.URL.RawQuery != "" {
			path += "?" + r.URL.RawQuery
		}
		ip := s.Opts.Proxies.ClientIP(r)
		s.Log.Info("metadata request", "method", r.Method, "path", path, "status", rec.status, "ms", dur.Milliseconds(), "client", ip)
		select {
		case s.reqLog <- store.RequestLogEntry{TS: start.Unix(), Method: r.Method, Path: path, Status: rec.status,
			DurationMs: dur.Milliseconds(), Client: ip + " " + shortUA(r.UserAgent()), Detail: box.s}:
		default: // never block a Lidarr request on logging
		}
	})
}

func shortUA(ua string) string {
	if i := strings.IndexByte(ua, ' '); i > 0 {
		return ua[:i]
	}
	return ua
}
