// Package service implements Tagarr's metadata logic: answering Lidarr from the local database, fetching unknown
// entities on demand, ingesting provider data, merging it with overrides and rendering what Lidarr is served.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"tagarr/internal/ids"
	"tagarr/internal/providers"
	"tagarr/internal/store"
)

var (
	// ErrBadRequest: the ID is not a UUID.
	ErrBadRequest = errors.New("invalid UUID")
	// ErrNotFound: the upstream confirmed the entity doesn't exist (Lidarr will delete it on refresh!).
	ErrNotFound = errors.New("not found")
	// ErrUnavailable: nothing stored and the upstream can't be asked right now.
	ErrUnavailable = errors.New("temporarily unavailable")
	// ErrGoneUpstream: a background refresh found the entity deleted (upstream or locally). Retrying won't help.
	ErrGoneUpstream = errors.New("gone")
)

// RedirectError tells the API to answer 308 to the new ID.
type RedirectError struct{ NewID string }

func (e *RedirectError) Error() string { return "moved to " + e.NewID }

// Config holds tunables.
type Config struct {
	// OnDemandBudget bounds how long a first-time fetch may page through upstream data before answering with
	// what it has (the rest is completed in the background). Must stay well under Lidarr's 100 s timeout.
	OnDemandBudget time.Duration
	// RefreshInterval schedules the next background refresh after a successful one.
	RefreshInterval time.Duration
	// SearchTTL is how long provider search results are cached.
	SearchTTL time.Duration
	// SearchAlbumFetches bounds how many albums a search fetches in full (each costs upstream requests).
	SearchAlbumFetches int
	// SearchLimit is the number of hits requested from each provider.
	SearchLimit int
}

func DefaultConfig() Config {
	return Config{
		OnDemandBudget:     60 * time.Second,
		RefreshInterval:    24 * time.Hour,
		SearchTTL:          30 * time.Minute,
		SearchAlbumFetches: 3,
		SearchLimit:        10,
	}
}

// Enqueuer receives work that should happen in the background (completing a partial fetch, refreshing).
type Enqueuer interface {
	EnqueueRefresh(ctx context.Context, entityType, id, provider string, priority int) error
	// EnqueueMatch queues looking for the entity on a provider it isn't linked to (see MatchJob).
	EnqueueMatch(ctx context.Context, entityType, id, provider string, priority int) error
}

// Service is safe for concurrent use.
type Service struct {
	Store    *store.Store
	Registry *providers.Registry
	Log      *slog.Logger
	Queue    Enqueuer // may be nil
	// ProviderTTL returns a provider's configured cache TTL (0 = unknown). May be nil.
	ProviderTTL func(provider string) time.Duration

	cfgMu sync.RWMutex
	cfg   Config

	flight      flightGroup
	renderLocks keyedMutex
	touched     sync.Map // "type:id" → time of the last TouchRequested write
	// trackingSince: change tracking for recent/* starts here (unix seconds).
	trackingSince int64
}

func New(st *store.Store, reg *providers.Registry, log *slog.Logger, cfg Config) (*Service, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Service{Store: st, Registry: reg, Log: log, cfg: cfg}
	ctx := context.Background()
	v, ok, err := st.GetSetting(ctx, "recent_tracking_since")
	if err != nil {
		return nil, err
	}
	if !ok {
		v = fmt.Sprint(time.Now().Unix())
		if err := st.SetSetting(ctx, "recent_tracking_since", v); err != nil {
			return nil, err
		}
	}
	fmt.Sscan(v, &s.trackingSince)
	return s, nil
}

func (s *Service) Config() Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

func (s *Service) SetConfig(c Config) {
	s.cfgMu.Lock()
	s.cfg = c
	s.cfgMu.Unlock()
}

// CheckIDs is the startup check: every MusicBrainz-origin ID must be a valid non-v5 MBID and every generated ID
// must be a v5. Returns an error describing all violations.
func (s *Service) CheckIDs(ctx context.Context) error {
	var bad []string
	for _, t := range []string{store.Artist, store.Album} {
		all, err := s.Store.AllEntityIDs(ctx, t)
		if err != nil {
			return err
		}
		for id, origin := range all {
			if origin == ids.SourceMusicBrainz {
				if err := ids.ValidateMBID(id); err != nil {
					bad = append(bad, fmt.Sprintf("%s %s: %v", t, id, err))
				}
			} else if err := ids.ValidateGenerated(id); err != nil {
				// Entities created from another provider but later linked to an MBID keep the MBID.
				links, lerr := s.Store.Links(ctx, t, id)
				if lerr == nil && links[ids.SourceMusicBrainz] == id && ids.ValidateMBID(id) == nil {
					continue
				}
				bad = append(bad, fmt.Sprintf("%s %s (origin %s): %v", t, id, origin, err))
			}
		}
	}
	if len(bad) > 0 {
		if len(bad) > 20 {
			bad = append(bad[:20], fmt.Sprintf("… and %d more", len(bad)-20))
		}
		return fmt.Errorf("ID check failed (%d problems):\n  %s", len(bad), joinLines(bad))
	}
	return nil
}

func joinLines(l []string) string {
	out := ""
	for i, x := range l {
		if i > 0 {
			out += "\n  "
		}
		out += x
	}
	return out
}

// ---------------------------------------------------------------- singleflight

type flightCall struct {
	wg  sync.WaitGroup
	val []byte
	err error
}

type flightGroup struct {
	mu sync.Mutex
	m  map[string]*flightCall
}

// do runs fn once per key at a time; concurrent callers share the result.
func (g *flightGroup) do(key string, fn func() ([]byte, error)) ([]byte, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[string]*flightCall{}
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &flightCall{}
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	return c.val, c.err
}

// keyedMutex serializes work per key; entries are removed when unused.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
