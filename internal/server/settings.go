package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"tagarr/internal/auth"
)

// Settings keys in the settings table.
const (
	keyMetadataAuth   = "metadata_auth"    // open | lan | key
	keyMetadataAPIKey = "metadata_api_key" // hex
	keyLogLevel       = "log_level"
	keyLidarrURL      = "lidarr_url"     // Lidarr's own address, for deleting there
	keyLidarrKey      = "lidarr_api_key" // Lidarr's API key
)

// Metadata API access modes.
const (
	AuthOpen = "open" // anyone who can reach the port
	AuthLAN  = "lan"  // loopback/private/link-local clients without a key, everyone else needs the key
	AuthKey  = "key"  // the key is always required
)

// runtime holds settings the UI can change while running.
type runtime struct {
	mu       sync.RWMutex
	authMode string
	apiKey   string
}

func (rt *runtime) metadataAuth() (mode, key string) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.authMode, rt.apiKey
}

// loadSettings applies stored settings. Environment values (TAGARR_METADATA_AUTH / TAGARR_METADATA_API_KEY)
// always win and make the corresponding UI fields read-only, so docker-compose files and the UI can't drift.
func (s *Server) loadSettings(ctx context.Context) error {
	mode := s.Opts.EnvAuthMode
	if mode == "" {
		mode = s.Store.SettingOr(ctx, keyMetadataAuth, AuthLAN)
	}
	key := s.Opts.EnvAPIKey
	if key == "" {
		key = s.Store.SettingOr(ctx, keyMetadataAPIKey, "")
		if key == "" {
			key = auth.RandomToken(16)
			if err := s.Store.SetSetting(ctx, keyMetadataAPIKey, key); err != nil {
				return err
			}
		}
	}
	s.rt.mu.Lock()
	s.rt.authMode, s.rt.apiKey = mode, key
	s.rt.mu.Unlock()
	if lvl, ok, _ := s.Store.GetSetting(ctx, keyLogLevel); ok && s.Opts.LevelVar != nil {
		var l slog.Level
		if l.UnmarshalText([]byte(lvl)) == nil {
			s.Opts.LevelVar.Set(l)
		}
	}
	return nil
}

func validMode(m string) bool { return m == AuthOpen || m == AuthLAN || m == AuthKey }

func (s *Server) setAuthMode(ctx context.Context, mode string) error {
	if err := s.Store.SetSetting(ctx, keyMetadataAuth, mode); err != nil {
		return err
	}
	s.rt.mu.Lock()
	s.rt.authMode = mode
	s.rt.mu.Unlock()
	s.Log.Info("metadata API access mode changed", "mode", mode)
	return nil
}

func (s *Server) regenerateAPIKey(ctx context.Context) error {
	key := auth.RandomToken(16)
	if err := s.Store.SetSetting(ctx, keyMetadataAPIKey, key); err != nil {
		return err
	}
	s.rt.mu.Lock()
	s.rt.apiKey = key
	s.rt.mu.Unlock()
	s.Log.Info("metadata API key regenerated")
	return nil
}

// metadataAuth guards the Lidarr-facing API. Failures are 401, never 404 (a 404 makes Lidarr delete entities).
// Lidarr can't send custom headers, so it uses the path form /k/<key>/api/v0.4; X-Api-Key is for other clients.
func (s *Server) metadataAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode, key := s.rt.metadataAuth()
		provided, has := "", false
		if rest, ok := strings.CutPrefix(r.URL.Path, "/k/"); ok {
			provided, _, _ = strings.Cut(rest, "/")
			has = true
		} else if h := r.Header.Get("X-Api-Key"); h != "" {
			provided, has = h, true
		}
		switch {
		case has:
			if !auth.Equal(provided, key) {
				s.unauthorized(w, r, "invalid API key")
				return
			}
		case mode == AuthOpen:
		case mode == AuthLAN:
			if a, ok := s.Opts.Proxies.ClientAddr(r); !ok || !auth.IsLAN(a) {
				s.unauthorized(w, r, "API key required outside the local network")
				return
			}
		default:
			s.unauthorized(w, r, "API key required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) unauthorized(w http.ResponseWriter, r *http.Request, why string) {
	setDetail(r, why)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthorized"})
}
