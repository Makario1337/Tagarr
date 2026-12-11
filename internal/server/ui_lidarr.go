package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"tagarr/internal/lidarrapi"
	"tagarr/internal/service"
)

// lidarrClient returns the Lidarr connection from Settings, or nil (an untyped nil) when none is set.
func (s *Server) lidarrClient(ctx context.Context) service.LidarrDeleter {
	c := lidarrapi.New(s.Store.SettingOr(ctx, keyLidarrURL, ""), s.Store.SettingOr(ctx, keyLidarrKey, ""))
	if c == nil {
		return nil
	}
	return c
}

// handleSettingsLidarr saves (after testing) or removes the connection to Lidarr's own API. An empty key keeps the
// stored one.
func (s *Server) handleSettingsLidarr(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.PostFormValue("disconnect") != "" {
		for _, k := range []string{keyLidarrURL, keyLidarrKey} {
			if err := s.Store.SetSetting(ctx, k, ""); err != nil {
				s.serverError(w, r, err)
				return
			}
		}
		redirect(w, r, "/settings?ok=lidarr-off")
		return
	}
	u := strings.TrimRight(strings.TrimSpace(r.PostFormValue("url")), "/")
	key := strings.TrimSpace(r.PostFormValue("api_key"))
	if key == "" {
		key = s.Store.SettingOr(ctx, keyLidarrKey, "")
	}
	if err := lidarrapi.ValidURL(u); err != nil {
		s.settingsError(w, r, err.Error()+".")
		return
	}
	if key == "" {
		s.settingsError(w, r, "Enter Lidarr's API key (Lidarr: Settings → General → Security).")
		return
	}
	st, err := lidarrapi.New(u, key).Test(ctx)
	if err != nil {
		s.settingsError(w, r, "Not saved: "+err.Error()+".")
		return
	}
	for k, v := range map[string]string{keyLidarrURL: u, keyLidarrKey: key} {
		if err := s.Store.SetSetting(ctx, k, v); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.Log.Info("lidarr connected", "url", u, "version", st.Version)
	redirect(w, r, "/settings?ok=lidarr&v="+url.QueryEscape(st.AppName+" "+st.Version))
}
