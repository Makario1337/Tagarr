// Package sources manages provider configuration: what the Sources page edits (enable, priority, credentials,
// rate limit, cache TTL), persisted in SQLite and applied to the live provider registry without a restart.
package sources

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/providers"
	"tagarr/internal/providers/deezer"
	"tagarr/internal/providers/discogs"
	"tagarr/internal/providers/lastfm"
	"tagarr/internal/providers/musicbrainz"
	"tagarr/internal/providers/spotify"
	"tagarr/internal/ratelimit"
	"tagarr/internal/store"
)

// ErrNotImplemented: the provider can be configured but has no adapter yet.
var ErrNotImplemented = errors.New("this provider's adapter is not available yet (planned for a later phase); settings are saved")

// Field is one provider-specific setting.
type Field struct {
	Key         string
	Label       string
	Help        string
	Placeholder string
	Secret      bool // never sent back to the browser
	Required    bool // needed before the provider can be enabled
}

// Definition describes a provider.
type Definition struct {
	Name           string
	Label          string
	Description    string
	SignupURL      string
	Fields         []Field
	DefaultRateMs  int
	DefaultTTL     time.Duration
	DefaultEnabled bool
	Implemented    bool
}

// Definitions in default priority order.
var Definitions = []Definition{
	{
		Name: ids.SourceMusicBrainz, Label: "MusicBrainz", Implemented: true, DefaultEnabled: true,
		Description: "Primary source and the ID space Lidarr uses. The public server allows about one request per second; " +
			"a self-hosted mirror has no limit.",
		SignupURL: "https://musicbrainz.org/doc/MusicBrainz_API",
		Fields: []Field{
			{Key: "base_url", Label: "Base URL", Placeholder: musicbrainz.DefaultBaseURL,
				Help: "ws/2 endpoint. Leave empty for musicbrainz.org; for a mirror use e.g. http://mirror:5000/ws/2"},
			{Key: "contact", Label: "Contact (User-Agent)", Placeholder: "https://github.com/you or you@example.com",
				Help: "MusicBrainz asks for a contact URL or e-mail in the User-Agent of every client."},
		},
		DefaultRateMs: 1100, DefaultTTL: 24 * time.Hour,
	},
	{
		Name: ids.SourceDiscogs, Label: "Discogs", Implemented: true,
		Description: "Artist profiles, pictures, album covers, genres and styles. Needs a personal access token (60 requests/minute).",
		SignupURL:   "https://www.discogs.com/settings/developers",
		Fields: []Field{
			{Key: "token", Label: "Personal access token", Secret: true, Required: true},
		},
		DefaultRateMs: 1100, DefaultTTL: 7 * 24 * time.Hour,
	},
	{
		Name: ids.SourceDeezer, Label: "Deezer", Implemented: true,
		Description:   "Artist pictures, album covers and genres; full albums for artists that exist only on Deezer. No credentials needed (50 requests per 5 s).",
		SignupURL:     "https://developers.deezer.com/api",
		DefaultRateMs: 150, DefaultTTL: 7 * 24 * time.Hour,
	},
	{
		Name: ids.SourceSpotify, Label: "Spotify", Implemented: true,
		Description: "Artist images, genres and albums via the client-credentials flow. Spotify restricts some endpoints " +
			"for new apps; Tagarr degrades gracefully when they are unavailable.",
		SignupURL: "https://developer.spotify.com/dashboard",
		Fields: []Field{
			{Key: "client_id", Label: "Client ID", Required: true},
			{Key: "client_secret", Label: "Client secret", Secret: true, Required: true},
		},
		DefaultRateMs: 250, DefaultTTL: 7 * 24 * time.Hour,
	},
	{
		Name: ids.SourceLastFM, Label: "Last.fm", Implemented: true,
		Description: "Artist biographies and tags (no albums, no search: it only enriches artists from other providers). Needs an API key.",
		SignupURL:   "https://www.last.fm/api/account/create",
		Fields: []Field{
			{Key: "api_key", Label: "API key", Secret: true, Required: true},
		},
		DefaultRateMs: 250, DefaultTTL: 7 * 24 * time.Hour,
	},
}

// Lookup returns a provider definition.
func Lookup(name string) (Definition, bool) {
	for _, d := range Definitions {
		if d.Name == name {
			return d, true
		}
	}
	return Definition{}, false
}

// Seed holds first-run defaults from the environment.
type Seed struct {
	MBURL     string
	MBContact string
	MBRateMs  int // <0: default
}

// Status is a provider's runtime state for the dashboard.
type Status struct {
	Requests  int64
	Failures  int64
	LastError string
	Interval  time.Duration
}

// Manager owns provider configuration and the live registry.
type Manager struct {
	Store    *store.Store
	Registry *providers.Registry
	Log      *slog.Logger
	Version  string
	// Timeout for upstream requests.
	Timeout time.Duration
	// ClientHook adjusts every HTTP client built (tests: fewer retries).
	ClientHook func(*httpx.Client)
	// BaseURLs overrides provider API endpoints (tests).
	BaseURLs map[string]string

	mu       sync.RWMutex
	configs  map[string]store.ProviderConfig
	limiters map[string]*ratelimit.Limiter // one per provider for the process lifetime (no rate doubling on save)
	clients  map[string]*httpx.Client
}

func NewManager(st *store.Store, reg *providers.Registry, log *slog.Logger, version string) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{Store: st, Registry: reg, Log: log, Version: version, Timeout: 30 * time.Second,
		configs: map[string]store.ProviderConfig{}, limiters: map[string]*ratelimit.Limiter{}, clients: map[string]*httpx.Client{}}
}

// Init inserts missing providers with defaults (seeded from the environment on first run) and applies the
// stored configuration.
func (m *Manager) Init(ctx context.Context, seed Seed) error {
	existing, err := m.Store.ProviderConfigs(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	maxPrio := -1
	for _, c := range existing {
		have[c.Name] = true
		if c.Priority > maxPrio {
			maxPrio = c.Priority
		}
	}
	for _, d := range Definitions {
		if have[d.Name] {
			continue
		}
		maxPrio++
		c := store.ProviderConfig{Name: d.Name, Enabled: d.DefaultEnabled, Priority: maxPrio, RateLimitMs: d.DefaultRateMs,
			CacheTTLSec: int(d.DefaultTTL / time.Second), Settings: map[string]string{}}
		if d.Name == ids.SourceMusicBrainz {
			c.Settings["base_url"] = seed.MBURL
			c.Settings["contact"] = seed.MBContact
			if seed.MBRateMs >= 0 {
				c.RateLimitMs = seed.MBRateMs
			} else if seed.MBURL != "" && !isOfficialMB(seed.MBURL) {
				c.RateLimitMs = 0 // own mirror
			}
		}
		if err := m.Store.SaveProviderConfig(ctx, c); err != nil {
			return err
		}
	}
	return m.reload(ctx)
}

func isOfficialMB(base string) bool {
	if base == "" {
		return true
	}
	u, err := url.Parse(base)
	if err != nil {
		return true
	}
	h := strings.ToLower(u.Hostname())
	return h == "musicbrainz.org" || strings.HasSuffix(h, ".musicbrainz.org")
}

// EffectiveRate is the spacing actually applied: musicbrainz.org is never queried faster than 1 req/s.
func EffectiveRate(c store.ProviderConfig) time.Duration {
	d := time.Duration(c.RateLimitMs) * time.Millisecond
	if c.Name == ids.SourceMusicBrainz && isOfficialMB(c.Settings["base_url"]) && d < time.Second {
		d = time.Second
	}
	return d
}

func (m *Manager) reload(ctx context.Context) error {
	list, err := m.Store.ProviderConfigs(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.configs = map[string]store.ProviderConfig{}
	var entries []providers.Entry
	for _, c := range list {
		def, ok := Lookup(c.Name)
		if !ok {
			continue
		}
		m.configs[c.Name] = c
		lim := m.limiters[c.Name]
		if lim == nil {
			lim = ratelimit.New(EffectiveRate(c))
			m.limiters[c.Name] = lim
		} else {
			lim.SetInterval(EffectiveRate(c))
		}
		if !def.Implemented {
			continue
		}
		p, client, err := m.build(c, lim)
		if err != nil {
			m.Log.Warn("provider not usable", "provider", c.Name, "err", err)
			continue
		}
		m.clients[c.Name] = client
		entries = append(entries, providers.Entry{Provider: p, Enabled: c.Enabled, Priority: c.Priority})
	}
	m.Registry.Set(entries)
	return nil
}

func (m *Manager) userAgent(contact string) string {
	if strings.TrimSpace(contact) == "" {
		return "Tagarr/" + m.Version + " ( self-hosted Lidarr metadata server )"
	}
	return "Tagarr/" + m.Version + " ( " + strings.TrimSpace(contact) + " )"
}

// build creates a provider instance for a configuration, sharing the provider's limiter.
func (m *Manager) build(c store.ProviderConfig, lim *ratelimit.Limiter) (providers.Provider, *httpx.Client, error) {
	switch c.Name {
	case ids.SourceMusicBrainz:
		client := httpx.New(lim, m.userAgent(c.Settings["contact"]), m.Timeout)
		if m.ClientHook != nil {
			m.ClientHook(client)
		}
		return musicbrainz.New(c.Settings["base_url"], client, m.Log.With("provider", c.Name)), client, nil
	}
	client := httpx.New(lim, m.userAgent(""), m.Timeout)
	if m.ClientHook != nil {
		m.ClientHook(client)
	}
	log := m.Log.With("provider", c.Name)
	var p providers.Provider
	var err error
	switch c.Name {
	case ids.SourceDeezer:
		d := deezer.New(m.BaseURLs[c.Name], client, log)
		p = d
	case ids.SourceSpotify:
		var sp *spotify.Provider
		if sp, err = spotify.New(c.Settings["client_id"], c.Settings["client_secret"], client, log); err == nil {
			if u := m.BaseURLs[c.Name]; u != "" {
				sp.BaseURL, sp.TokenURL = u, u+"/token"
			}
			p = sp
		}
	case ids.SourceDiscogs:
		var dg *discogs.Provider
		if dg, err = discogs.New(c.Settings["token"], client, log); err == nil {
			if u := m.BaseURLs[c.Name]; u != "" {
				dg.BaseURL = u
			}
			p = dg
		}
	case ids.SourceLastFM:
		var lf *lastfm.Provider
		if lf, err = lastfm.New(c.Settings["api_key"], client, log); err == nil {
			if u := m.BaseURLs[c.Name]; u != "" {
				lf.BaseURL = u
			}
			p = lf
		}
	default:
		return nil, nil, ErrNotImplemented
	}
	if err != nil {
		return nil, nil, err
	}
	return p, client, nil
}

// Configs returns all provider configurations by priority.
func (m *Manager) Configs() []store.ProviderConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]store.ProviderConfig, 0, len(m.configs))
	for _, c := range m.configs {
		cp := c
		cp.Settings = copyMap(c.Settings)
		out = append(out, cp)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Config returns one provider's configuration.
func (m *Manager) Config(name string) (store.ProviderConfig, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.configs[name]
	c.Settings = copyMap(c.Settings)
	return c, ok
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// CacheTTL returns a provider's configured cache TTL (0 if unknown).
func (m *Manager) CacheTTL(name string) time.Duration {
	c, ok := m.Config(name)
	if !ok {
		return 0
	}
	return time.Duration(c.CacheTTLSec) * time.Second
}

// Status returns runtime counters for a provider.
func (m *Manager) Status(name string) Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var st Status
	if l := m.limiters[name]; l != nil {
		st.Interval = l.Interval()
	}
	if c := m.clients[name]; c != nil {
		st.Requests = c.Requests.Load()
		st.Failures = c.Failures.Load()
		st.LastError = c.LastError()
	}
	return st
}

// Validate checks a configuration from the UI.
func Validate(c store.ProviderConfig) error {
	def, ok := Lookup(c.Name)
	if !ok {
		return fmt.Errorf("unknown provider %q", c.Name)
	}
	if c.RateLimitMs < 0 || c.RateLimitMs > 60_000 {
		return errors.New("rate limit must be between 0 and 60000 ms")
	}
	if c.CacheTTLSec < 3600 || c.CacheTTLSec > 365*24*3600 {
		return errors.New("cache TTL must be between 1 hour and 365 days")
	}
	allowed := map[string]bool{}
	for _, f := range def.Fields {
		allowed[f.Key] = true
	}
	for k, v := range c.Settings {
		if !allowed[k] {
			return fmt.Errorf("unknown setting %q", k)
		}
		if len(v) > 500 {
			return fmt.Errorf("%s is too long", k)
		}
	}
	if u := strings.TrimSpace(c.Settings["base_url"]); u != "" {
		pu, err := url.Parse(u)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return errors.New("base URL must be an http(s) URL")
		}
	}
	if c.Enabled && !def.Implemented {
		return fmt.Errorf("%s can't be enabled yet: %w", def.Label, ErrNotImplemented)
	}
	if c.Enabled {
		for _, f := range def.Fields {
			if f.Required && strings.TrimSpace(c.Settings[f.Key]) == "" {
				return fmt.Errorf("%s needs a %s before it can be enabled", def.Label, strings.ToLower(f.Label))
			}
		}
	}
	return nil
}

// Save validates, persists and applies one provider's configuration (its priority is kept).
func (m *Manager) Save(ctx context.Context, c store.ProviderConfig) error {
	old, ok := m.Config(c.Name)
	if !ok {
		return fmt.Errorf("unknown provider %q", c.Name)
	}
	c.Priority = old.Priority
	if err := Validate(c); err != nil {
		return err
	}
	if err := m.Store.SaveProviderConfig(ctx, c); err != nil {
		return err
	}
	m.Log.Info("provider settings saved", "provider", c.Name, "enabled", c.Enabled, "rate_ms", c.RateLimitMs)
	return m.reload(ctx)
}

// Reorder sets priorities from an ordered list of names (unknown names are rejected, missing ones go last).
func (m *Manager) Reorder(ctx context.Context, names []string) error {
	cur := m.Configs()
	pos := map[string]int{}
	for i, n := range names {
		if _, ok := Lookup(n); !ok {
			return fmt.Errorf("unknown provider %q", n)
		}
		if _, dup := pos[n]; dup {
			return fmt.Errorf("duplicate provider %q", n)
		}
		pos[n] = i
	}
	sort.SliceStable(cur, func(i, j int) bool {
		pi, oki := pos[cur[i].Name]
		pj, okj := pos[cur[j].Name]
		switch {
		case oki && okj:
			return pi < pj
		case oki != okj:
			return oki
		}
		return false
	})
	err := m.Store.WithTx(ctx, func(st *store.Store) error {
		for i, c := range cur {
			c.Priority = i
			if err := st.SaveProviderConfig(ctx, c); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return m.reload(ctx)
}

// Test checks a (possibly unsaved) configuration against the upstream. It shares the provider's limiter, so
// testing never exceeds the configured rate.
func (m *Manager) Test(ctx context.Context, c store.ProviderConfig) error {
	def, ok := Lookup(c.Name)
	if !ok {
		return fmt.Errorf("unknown provider %q", c.Name)
	}
	if !def.Implemented {
		return ErrNotImplemented
	}
	m.mu.RLock()
	lim := m.limiters[c.Name]
	m.mu.RUnlock()
	if lim == nil {
		lim = ratelimit.New(EffectiveRate(c))
	}
	p, client, err := m.build(c, lim)
	if err != nil {
		return err
	}
	client.MaxAttempts = 3 // musicbrainz.org often answers 503 "busy" once
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return p.Test(ratelimit.Foreground(ctx))
}
