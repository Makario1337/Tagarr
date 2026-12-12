package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/auth"
	"tagarr/internal/match"
	"tagarr/internal/service"
	"tagarr/internal/store"
	"tagarr/internal/worker"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// assetVersion changes whenever a static file does (cache busting for ?v=).
var assetVersion = func() string {
	h := sha256.New()
	_ = fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := staticFS.ReadFile(path)
			h.Write([]byte(path))
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}()

func staticHandler() http.Handler {
	sub, _ := fs.Sub(staticFS, "static")
	fsrv := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path == "/static/icon.svg" {
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, iconSVG)
			return
		}
		fsrv.ServeHTTP(w, r)
	})
}

// iconSVG is the app icon, drawn in code: Tagarr ships no image files.
const iconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="7" fill="#2f6f5e"/>` +
	`<path d="M9 8h14v4h-5v13h-4V12H9z" fill="#fff"/><circle cx="23.5" cy="22.5" r="3.5" fill="#f2b84b"/></svg>`

var funcs = template.FuncMap{
	"providerLabel": service.ProviderLabel,
	"matchMethod": func(method string, score float64) string {
		switch method {
		case match.MethodMusicBrainz:
			return "linked in MusicBrainz"
		case match.MethodManual:
			return "set by you"
		case match.MethodName:
			return "same name"
		case match.MethodAuto:
			return fmt.Sprintf("matched %d%%", int(score*100+0.5))
		}
		return method
	},
	"ago": func(ts int64) string {
		if ts == 0 {
			return "never"
		}
		d := time.Since(time.Unix(ts, 0))
		switch {
		case d < time.Minute:
			return fmt.Sprintf("%ds ago", int(d.Seconds()))
		case d < time.Hour:
			return fmt.Sprintf("%dm ago", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("%dh ago", int(d.Hours()))
		}
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	},
	"clock": func(ts int64) string { return time.Unix(ts, 0).Format("2006-01-02 15:04:05") },
	"hours": func(sec int) string {
		h := float64(sec) / 3600
		if h == float64(int(h)) {
			return fmt.Sprintf("%d", int(h))
		}
		return fmt.Sprintf("%.2f", h)
	},
	"ms": func(d time.Duration) int64 { return d.Milliseconds() },
	"statusClass": func(code int) string {
		switch {
		case code >= 500:
			return "bad"
		case code >= 400:
			return "warn"
		case code >= 300:
			return "muted"
		}
		return "ok"
	},
	"get":     func(m map[string]string, k string) string { return m[k] },
	"linksOf": func(m map[string][]store.LinkInfo, k string) []store.LinkInfo { return m[k] },
	"inc":     func(i int) int { return i + 1 },
	"sub":     func(a, b int64) int64 { return a - b },
	"add":     func(a, b int) int { return a + b },
	"until": func(ts int64) string {
		d := time.Until(time.Unix(ts, 0))
		switch {
		case d <= 0:
			return "now"
		case d < time.Minute:
			return fmt.Sprintf("in %ds", int(d.Seconds()))
		case d < time.Hour:
			return fmt.Sprintf("in %dm", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("in %dh", int(d.Hours()))
		}
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	},
	"dec":    func(i int) int { return i - 1 },
	"mbURL":  mbURL,
	"assetV": func() string { return assetVersion },
	"initial": func(name string) string {
		for _, r := range strings.TrimSpace(name) {
			return strings.ToUpper(string(r))
		}
		return "?"
	},
	"has": func(m map[string]bool, k string) bool { return m[k] },
}

// parseTemplates builds one template set per page: layout + partials + the page.
func parseTemplates() (map[string]*template.Template, error) {
	entries, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	out := map[string]*template.Template{}
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimPrefix(e, "templates/"), ".html")
		if name == "layout" || name == "partials" || name == "icons" {
			continue
		}
		t, err := template.New(name).Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html", "templates/icons.html", e)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", name, err)
		}
		out[name] = t
	}
	// Fragments for HTMX swaps.
	t, err := template.New("partials").Funcs(funcs).ParseFS(templateFS, "templates/partials.html", "templates/icons.html")
	if err != nil {
		return nil, err
	}
	out["partials"] = t
	return out, nil
}

// page is the data every full page gets.
type page struct {
	Title   string
	Active  string
	User    *store.User
	CSRF    string
	Version string
	Flash   string
	Error   string
	Data    any
	Nav     navState
}

// navState is the worker summary in the sidebar.
type navState struct {
	Worker  bool
	Paused  bool
	Busy    int // jobs running or ready to run
	Failed  int
	Offline string // "MusicBrainz unreachable: …" when a provider has been unreachable for a while
}

// offline describes the providers unreachable for longer than worker.OutageNotice ("" if none).
func (s *Server) offline() string {
	if s.Opts.Worker == nil {
		return ""
	}
	var parts []string
	now := s.Store.Now()
	for _, o := range s.Opts.Worker.Outages() {
		if now.Sub(o.Since) >= worker.OutageNotice {
			parts = append(parts, service.ProviderLabel(o.Provider)+" unreachable")
		}
	}
	return strings.Join(parts, ", ")
}

func (s *Server) newPage(w http.ResponseWriter, r *http.Request, title, active string, data any) *page {
	p := &page{Title: title, Active: active, CSRF: s.csrfToken(w, r), Version: Version, Data: data}
	if cur := currentUser(r); cur != nil {
		p.User = cur.User
		p.Nav = s.navState(r.Context())
	}
	return p
}

func (s *Server) navState(ctx context.Context) navState {
	var n navState
	if s.Opts.Worker != nil {
		n.Worker, n.Paused, n.Offline = true, s.Opts.Worker.Settings().Paused, s.offline()
		if c, err := s.Store.JobCounts(ctx); err == nil {
			n.Busy = c[store.JobRunning] + c[store.JobQueued] - c["waiting"]
			n.Failed = c[store.JobFailed]
		}
	}
	return n
}

// jobsTile fills the dashboard's jobs tile.
func (s *Server) jobsTile(ctx context.Context, d *dashData) {
	if s.Opts.Worker == nil {
		return
	}
	set := s.Opts.Worker.Settings()
	d.Worker, d.Paused, d.Interval, d.Offline = true, set.Paused, int(set.Interval/time.Hour), s.offline()
	d.Jobs, _ = s.Store.JobCounts(ctx)
}

func (s *Server) handleNavJobsPartial(w http.ResponseWriter, r *http.Request) {
	s.fragment(w, "nav-jobs", s.navState(r.Context()))
}

func (s *Server) handleJobsTilePartial(w http.ResponseWriter, r *http.Request) {
	d := &dashData{}
	s.jobsTile(r.Context(), d)
	if !d.Worker {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.fragment(w, "jobs-tile", d)
}

func (s *Server) render(w http.ResponseWriter, status int, name string, p *page) {
	t := s.pages[name]
	if t == nil {
		http.Error(w, "unknown page "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", p); err != nil {
		s.Log.Error("template", "page", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// fragment renders a named template from partials.html (HTMX swaps).
func (s *Server) fragment(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.pages["partials"].ExecuteTemplate(&buf, name, data); err != nil {
		s.Log.Error("template", "fragment", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}

// serverError logs the details and shows a generic message (errors can name files, SQL or internal URLs).
func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("ui request failed", "path", r.URL.Path, "err", err)
	http.Error(w, "internal error: see Tagarr's log for details", http.StatusInternalServerError)
}

func (s *Server) uiRoutes(r chi.Router) {
	r.Use(s.securityHeaders)
	r.Group(func(r chi.Router) {
		r.Use(s.checkCSRF)
		r.Get("/setup", s.handleSetup)
		r.Post("/setup", s.handleSetup)
		r.Get("/login", s.handleLogin)
		r.Post("/login", s.handleLogin)
	})
	r.Group(func(r chi.Router) {
		r.Use(s.requireUser, s.checkCSRF)
		r.Get("/", s.handleDashboard)
		s.jobRoutes(r)
		r.Get("/partials/requests", s.handleRequestsPartial)
		r.Get("/partials/nav-jobs", s.handleNavJobsPartial)
		r.Get("/partials/jobs-tile", s.handleJobsTilePartial)
		r.Post("/logout", s.handleLogout)

		r.Get("/sources", s.handleSources)
		r.Post("/sources/order", s.handleSourcesOrder)
		r.Post("/sources/{name}", s.handleSourceSave)
		r.Post("/sources/{name}/test", s.handleSourceTest)
		r.Post("/sources/{name}/move", s.handleSourceMove)

		s.artistRoutes(r)

		r.Get("/settings", s.handleSettings)
		r.Post("/settings/account", s.handleSettingsAccount)
		r.Post("/settings/metadata", s.handleSettingsMetadata)
		r.Post("/settings/apikey", s.handleSettingsAPIKey)
		r.Post("/settings/loglevel", s.handleSettingsLogLevel)
		r.Post("/settings/cache", s.handleSettingsCache)
		r.Post("/settings/lidarr", s.handleSettingsLidarr)
	})
}

// ---------------------------------------------------------------- setup & login

type credsForm struct {
	Username string
	Next     string
}

func validUsername(u string) bool {
	if u == "" || len(u) > 64 {
		return false
	}
	for _, c := range u {
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	n, err := s.Store.UserCount(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if n > 0 {
		redirect(w, r, "/login")
		return
	}
	p := s.newPage(w, r, "Create admin account", "", &credsForm{})
	if r.Method == http.MethodGet {
		s.render(w, http.StatusOK, "setup", p)
		return
	}
	user := strings.TrimSpace(r.PostFormValue("username"))
	pw, confirm := r.PostFormValue("password"), r.PostFormValue("confirm")
	p.Data = &credsForm{Username: user}
	switch {
	case !validUsername(user):
		p.Error = "Choose a username (up to 64 characters, no spaces)."
	case len(pw) < auth.MinPasswordLength:
		p.Error = fmt.Sprintf("The password needs at least %d characters.", auth.MinPasswordLength)
	case pw != confirm:
		p.Error = "The passwords don't match."
	}
	if p.Error != "" {
		s.render(w, http.StatusUnprocessableEntity, "setup", p)
		return
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	id, err := s.Store.CreateFirstUser(r.Context(), user, hash)
	if errors.Is(err, store.ErrExists) {
		redirect(w, r, "/login")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Log.Info("admin account created", "user", user, "client", s.Opts.Proxies.ClientIP(r))
	if err := s.startSession(r.Context(), w, r, id); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.trustDevice(w, r, &store.User{ID: id, PasswordHash: hash})
	redirect(w, r, "/")
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if n, err := s.Store.UserCount(r.Context()); err == nil && n == 0 {
		redirect(w, r, "/setup")
		return
	}
	next := safeNext(r.FormValue("next"))
	if r.Method == http.MethodGet {
		if s.loadSession(r) != nil {
			redirect(w, r, next)
			return
		}
		s.render(w, http.StatusOK, "login", s.newPage(w, r, "Log in", "", &credsForm{Next: next}))
		return
	}
	user := strings.TrimSpace(r.PostFormValue("username"))
	pw := r.PostFormValue("password")
	ip := s.Opts.Proxies.ClientIP(r)
	p := s.newPage(w, r, "Log in", "", &credsForm{Username: user, Next: next})

	u, err := s.Store.UserByName(r.Context(), user)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	limIP, limUser := s.limitKeys(r, u, user)
	// Checked before the expensive hash: floods can't burn CPU.
	if ok, wait := s.limiter.Allowed(limIP, limUser); !ok {
		s.Log.Warn("login rate limited", "user", user, "client", ip)
		w.Header().Set("Retry-After", fmt.Sprint(int(wait.Seconds())+1))
		p.Error = fmt.Sprintf("Too many failed attempts. Try again in %d minutes.", int(wait.Minutes())+1)
		s.render(w, http.StatusTooManyRequests, "login", p)
		return
	}
	ok := false
	if u == nil {
		auth.BurnVerify(pw)
	} else if ok, err = auth.VerifyPassword(u.PasswordHash, pw); err != nil {
		s.serverError(w, r, err)
		return
	}
	if !ok {
		s.limiter.Fail(limIP, limUser)
		s.Log.Warn("failed login", "user", user, "client", ip)
		p.Error = "Wrong username or password."
		s.render(w, http.StatusUnauthorized, "login", p)
		return
	}
	s.limiter.Success(limIP, limUser)
	s.limiter.Success(ip, user)
	if err := s.startSession(r.Context(), w, r, u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.trustDevice(w, r, u)
	s.Log.Info("login", "user", u.Username, "client", ip)
	redirect(w, r, next)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cur := currentUser(r); cur != nil {
		_ = s.Store.DeleteSession(r.Context(), cur.TokenHash)
	}
	s.setCookie(w, r, sessionCookie, "", -1, http.SameSiteLaxMode)
	redirect(w, r, "/login")
}

// ---------------------------------------------------------------- dashboard

type providerRow struct {
	Name, Label string
	Enabled     bool
	Implemented bool
	Priority    int
	Requests    int64
	Failures    int64
	LastError   string
	Interval    time.Duration
}

type dashData struct {
	Stats     store.Stats
	Providers []providerRow
	Requests  []store.RequestLogEntry
	URLs      metadataURLs
	Jobs      map[string]int
	Worker    bool
	Paused    bool
	Interval  int    // hours
	Offline   string // providers unreachable for a while
}

type metadataURLs struct {
	Mode    string
	Plain   string // .../api/v0.4
	WithKey string // .../k/<key>/api/v0.4
	Key     string
}

func (s *Server) metadataURLs(r *http.Request) metadataURLs {
	scheme := "http"
	if s.Opts.Proxies.IsHTTPS(r) {
		scheme = "https"
	}
	base := scheme + "://" + s.Opts.Proxies.Host(r)
	mode, key := s.rt.metadataAuth()
	return metadataURLs{Mode: mode, Plain: base + "/api/v0.4", WithKey: base + "/k/" + key + "/api/v0.4", Key: key}
}

func (s *Server) providerRows() []providerRow {
	var rows []providerRow
	if s.Opts.Sources == nil {
		return nil
	}
	for _, c := range s.Opts.Sources.Configs() {
		def, _ := lookupDef(c.Name)
		st := s.Opts.Sources.Status(c.Name)
		rows = append(rows, providerRow{Name: c.Name, Label: def.Label, Enabled: c.Enabled, Implemented: def.Implemented,
			Priority: c.Priority, Requests: st.Requests, Failures: st.Failures, LastError: st.LastError, Interval: st.Interval})
	}
	return rows
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	st, err := s.Store.Stats(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	reqs, err := s.Store.RecentRequests(r.Context(), 25)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data := &dashData{Stats: st, Providers: s.providerRows(), Requests: reqs, URLs: s.metadataURLs(r)}
	s.jobsTile(r.Context(), data)
	s.render(w, http.StatusOK, "dashboard", s.newPage(w, r, "Dashboard", "dashboard", data))
}

func (s *Server) handleRequestsPartial(w http.ResponseWriter, r *http.Request) {
	reqs, err := s.Store.RecentRequests(r.Context(), 25)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, "requests", reqs)
}

// ---------------------------------------------------------------- settings

type settingsData struct {
	URLs        metadataURLs
	ModeLocked  bool
	KeyLocked   bool
	LogLevel    string
	SearchCache int
	Username    string
	LidarrURL   string
	LidarrKey   bool // an API key is stored
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) *page {
	st, _ := s.Store.Stats(r.Context())
	lvl := "info"
	if s.Opts.LevelVar != nil {
		lvl = strings.ToLower(s.Opts.LevelVar.Level().String())
	}
	data := &settingsData{URLs: s.metadataURLs(r), ModeLocked: s.Opts.EnvAuthMode != "", KeyLocked: s.Opts.EnvAPIKey != "",
		LogLevel: lvl, SearchCache: st.SearchCacheEntries}
	data.LidarrURL = s.Store.SettingOr(r.Context(), keyLidarrURL, "")
	data.LidarrKey = s.Store.SettingOr(r.Context(), keyLidarrKey, "") != ""
	p := s.newPage(w, r, "Settings", "settings", data)
	data.Username = p.User.Username
	switch r.URL.Query().Get("ok") {
	case "account":
		p.Flash = "Account updated. Other sessions were logged out."
	case "metadata":
		p.Flash = "Metadata API access mode saved."
	case "apikey":
		p.Flash = "New API key generated. Update the metadata source URL in Lidarr."
	case "loglevel":
		p.Flash = "Log level changed."
	case "cache":
		p.Flash = "Search cache and remembered not-found answers cleared."
	case "lidarr":
		p.Flash = "Lidarr connection saved and tested."
	case "lidarr-off":
		p.Flash = "Lidarr disconnected."
	}
	return p
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	s.render(w, http.StatusOK, "settings", s.settingsPage(w, r))
}

func (s *Server) settingsError(w http.ResponseWriter, r *http.Request, msg string) {
	p := s.settingsPage(w, r)
	p.Flash = ""
	p.Error = msg
	s.render(w, http.StatusUnprocessableEntity, "settings", p)
}

func (s *Server) handleSettingsAccount(w http.ResponseWriter, r *http.Request) {
	cur := currentUser(r)
	user := strings.TrimSpace(r.PostFormValue("username"))
	curPW, newPW, confirm := r.PostFormValue("current_password"), r.PostFormValue("new_password"), r.PostFormValue("confirm")
	limIP, limUser := s.limitKeys(r, cur.User, cur.User.Username)
	if ok, _ := s.limiter.Allowed(limIP, limUser); !ok {
		s.settingsError(w, r, "Too many failed attempts, try again later.")
		return
	}
	if ok, err := auth.VerifyPassword(cur.User.PasswordHash, curPW); err != nil || !ok {
		s.limiter.Fail(limIP, limUser)
		s.settingsError(w, r, "The current password is wrong.")
		return
	}
	if !validUsername(user) {
		s.settingsError(w, r, "Invalid username (up to 64 characters, no spaces).")
		return
	}
	hash := cur.User.PasswordHash
	if newPW != "" {
		if len(newPW) < auth.MinPasswordLength {
			s.settingsError(w, r, fmt.Sprintf("The new password needs at least %d characters.", auth.MinPasswordLength))
			return
		}
		if newPW != confirm {
			s.settingsError(w, r, "The new passwords don't match.")
			return
		}
		var err error
		if hash, err = auth.HashPassword(newPW); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if err := s.Store.UpdateUser(r.Context(), cur.User.ID, user, hash); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			s.settingsError(w, r, "That username is taken.")
			return
		}
		s.serverError(w, r, err)
		return
	}
	if err := s.Store.DeleteOtherSessions(r.Context(), cur.User.ID, cur.TokenHash); err != nil {
		s.serverError(w, r, err)
		return
	}
	// The password is part of the trusted-browser signature: re-trust this browser, the others lose it.
	s.trustDevice(w, r, &store.User{ID: cur.User.ID, PasswordHash: hash})
	s.Log.Info("account updated", "user", user, "password_changed", newPW != "")
	redirect(w, r, "/settings?ok=account")
}

func (s *Server) handleSettingsMetadata(w http.ResponseWriter, r *http.Request) {
	if s.Opts.EnvAuthMode != "" {
		s.settingsError(w, r, "The access mode is set by TAGARR_METADATA_AUTH and can't be changed here.")
		return
	}
	mode := r.PostFormValue("mode")
	if !validMode(mode) {
		s.settingsError(w, r, "Unknown access mode.")
		return
	}
	if err := s.setAuthMode(r.Context(), mode); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/settings?ok=metadata")
}

func (s *Server) handleSettingsAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.Opts.EnvAPIKey != "" {
		s.settingsError(w, r, "The API key is set by TAGARR_METADATA_API_KEY and can't be changed here.")
		return
	}
	if err := s.regenerateAPIKey(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/settings?ok=apikey")
}

func (s *Server) handleSettingsLogLevel(w http.ResponseWriter, r *http.Request) {
	var l slog.Level
	v := r.PostFormValue("level")
	if err := l.UnmarshalText([]byte(v)); err != nil || s.Opts.LevelVar == nil {
		s.settingsError(w, r, "Unknown log level.")
		return
	}
	if err := s.Store.SetSetting(r.Context(), keyLogLevel, strings.ToLower(l.String())); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Opts.LevelVar.Set(l)
	s.Log.Info("log level changed", "level", l.String())
	redirect(w, r, "/settings?ok=loglevel")
}

// handleSettingsCache clears the search cache and remembered upstream 404s. Fetched metadata and rendered
// answers are deliberately kept: dropping them would turn every Lidarr refresh into upstream fetches.
func (s *Server) handleSettingsCache(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.ClearSearchCache(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.Store.ClearAllNotFound(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.Log.Info("caches cleared")
	redirect(w, r, "/settings?ok=cache")
}
