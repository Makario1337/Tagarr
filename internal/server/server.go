// Package server wires Tagarr's HTTP surfaces: the Lidarr-facing metadata API and the web UI.
package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/service"
	"tagarr/internal/store"
)

type Server struct {
	Svc   *service.Service
	Store *store.Store
	Log   *slog.Logger

	reqLog  chan store.RequestLogEntry
	started time.Time
	ready   atomic.Bool
}

func New(svc *service.Service, st *store.Store, log *slog.Logger) *Server {
	return &Server{Svc: svc, Store: st, Log: log, reqLog: make(chan store.RequestLogEntry, 512), started: time.Now()}
}

// Handler builds the router.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(s.recoverer)
	r.Get("/healthz", s.handleHealth)

	meta := s.metadataRouter()
	r.With(s.logMetadata).Mount("/api/v0.4", meta)
	r.With(s.logMetadata).Mount("/k/{apikey}/api/v0.4", meta)

	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("Tagarr " + Version + " is running. Point Lidarr's metadata source at <this URL>/api/v0.4\n"))
	})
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
		}
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.DB.PingContext(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy", "error": err.Error()})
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
		s.Log.Info("metadata request", "method", r.Method, "path", path, "status", rec.status, "ms", dur.Milliseconds(), "client", clientIP(r))
		select {
		case s.reqLog <- store.RequestLogEntry{TS: start.Unix(), Method: r.Method, Path: path, Status: rec.status,
			DurationMs: dur.Milliseconds(), Client: clientIP(r) + " " + shortUA(r.UserAgent()), Detail: box.s}:
		default: // never block a Lidarr request on logging
		}
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func shortUA(ua string) string {
	if i := strings.IndexByte(ua, ' '); i > 0 {
		return ua[:i]
	}
	return ua
}
