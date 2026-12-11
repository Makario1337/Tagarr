package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/lidarr"
	"tagarr/internal/service"
	"tagarr/internal/store"
)

// Version is set at build time.
var Version = "dev"

// metadataRouter serves the Lidarr-facing API (docs/lidarr-api-contract.md). Mounted at /api/v0.4 and
// /k/{key}/api/v0.4.
func (s *Server) metadataRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/", s.handleInfo)
	r.Get("/artist/{id}", s.handleEntity(store.Artist))
	r.Get("/album/{id}", s.handleEntity(store.Album))
	r.Get("/search", s.handleSearch(""))
	r.Get("/search/artist", s.handleSearch("artist"))
	r.Get("/search/album", s.handleSearch("album"))
	r.Get("/search/all", s.handleSearch("all"))
	r.Post("/search/fingerprint", s.handleFingerprint)
	r.Get("/recent/artist", s.handleRecent(store.Artist))
	r.Get("/recent/album", s.handleRecent(store.Album))
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, lidarr.ErrorResource{Error: "Resource not found"})
	})
	return r
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeBody(w, status, b)
}

func writeBody(w http.ResponseWriter, status int, b []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	// Edits must be visible on Lidarr's next refresh: never let anything cache these answers.
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          Version,
		"branch":           "tagarr",
		"commit":           Version,
		"replication_date": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleEntity(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		var body []byte
		var err error
		if t == store.Artist {
			body, err = s.Svc.ArtistJSON(r.Context(), id)
		} else {
			body, err = s.Svc.AlbumJSON(r.Context(), id)
		}
		if err == nil {
			writeBody(w, http.StatusOK, body)
			return
		}
		setDetail(r, err.Error())
		var re *service.RedirectError
		switch {
		case errors.As(err, &re):
			// Same as the official server: relative redirect, so the base URL (and API key) is preserved.
			w.Header().Set("Location", "./"+re.NewID)
			w.WriteHeader(http.StatusPermanentRedirect)
		case errors.Is(err, service.ErrBadRequest):
			writeJSON(w, http.StatusBadRequest, lidarr.ErrorResource{Error: "Invalid UUID: " + id})
		case errors.Is(err, service.ErrNotFound):
			if t == store.Artist {
				writeJSON(w, http.StatusNotFound, lidarr.ErrorResource{Error: "Resource not found"})
			} else {
				writeJSON(w, http.StatusNotFound, lidarr.ErrorResource{Error: "Couldn't find album " + id})
			}
		case errors.Is(err, service.ErrUnavailable), errors.Is(err, r.Context().Err()):
			writeJSON(w, http.StatusServiceUnavailable, lidarr.ErrorResource{Error: err.Error()})
		default:
			s.Log.Error("metadata request failed", "path", r.URL.Path, "err", err)
			writeJSON(w, http.StatusInternalServerError, lidarr.ErrorResource{Error: "Internal server error"})
		}
	}
}

func (s *Server) handleSearch(fixed string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		typ := fixed
		if typ == "" {
			if !q.Has("type") {
				// Same plain-text answer as the live server.
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, "Failed to deserialize query string: missing field `type`")
				return
			}
			typ = q.Get("type")
		}
		query := strings.TrimSpace(strings.Trim(q.Get("query"), "\x00"))
		if query == "" {
			writeJSON(w, http.StatusBadRequest, lidarr.ErrorResource{Error: "No query provided"})
			return
		}
		setDetail(r, typ+": "+query)
		var res any
		var err error
		switch typ {
		case "artist":
			res, err = s.Svc.SearchArtists(r.Context(), query)
		case "album":
			res, err = s.Svc.SearchAlbums(r.Context(), query, q.Get("artist"), s.Svc.Config().SearchAlbumFetches)
		case "all":
			res, err = s.Svc.SearchAll(r.Context(), query)
		default:
			writeJSON(w, http.StatusBadRequest, lidarr.ErrorResource{Error: fmt.Sprintf("Unsupported search type %s", typ)})
			return
		}
		if err != nil {
			s.Log.Warn("search failed", "type", typ, "query", query, "err", err)
			writeJSON(w, http.StatusServiceUnavailable, lidarr.ErrorResource{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *Server) handleFingerprint(w http.ResponseWriter, r *http.Request) {
	var recs []string
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&recs); err != nil {
		writeJSON(w, http.StatusBadRequest, lidarr.ErrorResource{Error: "Bad Request - expected JSON list of recording IDs as post body"})
		return
	}
	setDetail(r, fmt.Sprintf("%d recordings", len(recs)))
	res, err := s.Svc.Fingerprint(r.Context(), recs)
	if err != nil {
		s.Log.Warn("fingerprint search failed", "err", err)
		writeJSON(w, http.StatusOK, []lidarr.AlbumResource{})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRecent(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		since := time.Now().Add(-48 * time.Hour).Unix()
		if v := r.URL.Query().Get("since"); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				since = n
			}
		}
		res, err := s.Svc.Recent(r.Context(), t, since)
		if err != nil {
			s.Log.Error("recent failed", "err", err)
			// Never fail here: Lidarr would abort its scheduled refresh. "limited" makes it fall back to its own rules.
			res = lidarr.RecentUpdatesResource{Since: time.Unix(since, 0).UTC().Format(time.RFC3339), Limited: true, Items: []string{}}
		}
		setDetail(r, fmt.Sprintf("%d changed", res.Count))
		writeJSON(w, http.StatusOK, res)
	}
}
