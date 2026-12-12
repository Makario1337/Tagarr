package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/ratelimit"
	"tagarr/internal/store"
)

// notFoundRetry: after an upstream 404, don't ask again for this long.
const notFoundRetry = time.Hour

// ArtistJSON returns the JSON Lidarr is served for artist/{id}. Stored entities are answered from the database;
// only an unknown entity is fetched upstream (once).
func (s *Service) ArtistJSON(ctx context.Context, rawID string) ([]byte, error) {
	return s.entityJSON(ctx, store.Artist, rawID, true)
}

// AlbumJSON returns the JSON Lidarr is served for album/{id}.
func (s *Service) AlbumJSON(ctx context.Context, rawID string) ([]byte, error) {
	return s.entityJSON(ctx, store.Album, rawID, true)
}

// entityJSON answers from the database or fetches on demand. requestedByLidarr marks the entity as being in
// Lidarr's library (only the metadata API does that: entities fetched from the web UI aren't refreshed on
// schedule or reported by recent/* until Lidarr asks for them).
func (s *Service) entityJSON(ctx context.Context, t, rawID string, requestedByLidarr bool) ([]byte, error) {
	id, err := ids.Normalize(rawID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if newID, err := s.Store.ResolveAlias(ctx, t, id); err != nil {
		return nil, err
	} else if newID != "" {
		return nil, &RedirectError{NewID: newID}
	}
	if r, err := s.Store.GetRendered(ctx, t, id); err != nil {
		return nil, err
	} else if r != nil {
		if requestedByLidarr {
			s.touchRequested(ctx, t, id)
		}
		return r.Body, nil
	}
	body, err := s.flight.do(t+":"+id, func() ([]byte, error) { return s.fetchOnDemand(ctx, t, id) })
	if err != nil {
		return nil, err
	}
	if requestedByLidarr {
		s.touchRequested(ctx, t, id)
	}
	return body, nil
}

// resolveSource picks the provider (and its ID) that holds an entity: the highest-priority enabled provider linked
// to it, else (for unknown non-generated IDs) MusicBrainz.
func (s *Service) resolveSource(ctx context.Context, t, id string) (provider, pid string, err error) {
	links, err := s.Store.Links(ctx, t, id)
	if err != nil {
		return "", "", err
	}
	// The origin provider owns the entity's structure: fetch from it first, never from a provider matched later.
	if o := s.origin(ctx, t, id); o != "" {
		if p, ok := links[o]; ok && s.Registry.IsEnabled(o) {
			return o, p, nil
		}
	}
	for _, name := range s.Registry.Order() {
		if p, ok := links[name]; ok && s.Registry.IsEnabled(name) {
			return name, p, nil
		}
	}
	if len(links) > 0 {
		for name, p := range links {
			return name, p, nil // linked, but every linked provider is disabled
		}
	}
	if !ids.IsGenerated(id) {
		return ids.SourceMusicBrainz, id, nil
	}
	return "", "", nil
}

func (s *Service) fetchOnDemand(ctx context.Context, t, id string) ([]byte, error) {
	ent, err := s.Store.GetEntity(ctx, t, id)
	if err != nil {
		return nil, err
	}
	if ent != nil && ent.Origin == ids.SourceManual {
		return s.render(ctx, t, id)
	}
	if ent != nil {
		// Known (e.g. listed in a discography) and has its origin's data: render it. (A matched provider's data
		// alone isn't enough: the structure comes from the origin.)
		if recs, _ := s.Store.SourceRecords(ctx, t, id); len(recs) > 0 && (ent.Origin == "" || hasProvider(recs, ent.Origin)) {
			return s.render(ctx, t, id)
		}
	}
	provider, pid, err := s.resolveSource(ctx, t, id)
	if err != nil {
		return nil, err
	}
	if provider == "" {
		// A generated ID Tagarr has no record of (database reset?). Never 404 it: Lidarr would delete the artist.
		return nil, fmt.Errorf("%w: unknown Tagarr ID %s (no record in the database)", ErrUnavailable, id)
	}
	if ent != nil && !ownsStructure(ent, provider) {
		// Only the origin provider can say what this entity is; a matched provider's IDs differ (fetching from it
		// would redirect Lidarr to its generated ID, or 404 an entity that exists).
		return nil, fmt.Errorf("%w: %s (where %s %s comes from) is disabled", ErrUnavailable, ent.Origin, t, id)
	}
	p, enabled := s.Registry.Get(provider)
	if p == nil || !enabled {
		return nil, fmt.Errorf("%w: provider %s is disabled", ErrUnavailable, provider)
	}
	if nf, _ := s.Store.NotFoundSince(ctx, t, id); nf > 0 && time.Since(time.Unix(nf, 0)) < notFoundRetry {
		return nil, ErrNotFound
	}

	fctx := ratelimit.Foreground(ctx)
	opt := providers.FetchOptions{SoftDeadline: time.Now().Add(s.Config().OnDemandBudget)}
	start := time.Now()
	var newID string
	var complete = true
	switch t {
	case store.Artist:
		a, err := p.GetArtist(fctx, pid, opt)
		if err != nil {
			return nil, s.upstreamErr(ctx, t, id, provider, err)
		}
		if err := s.IngestArtist(ctx, provider, pid, a); err != nil {
			return nil, err
		}
		newID, complete = a.ID, a.AlbumsComplete || a.Albums == nil
	case store.Album:
		al, err := p.GetAlbum(fctx, pid, opt)
		if err != nil {
			return nil, s.upstreamErr(ctx, t, id, provider, err)
		}
		if err := s.IngestAlbum(ctx, provider, pid, al); err != nil {
			return nil, err
		}
		newID = al.ID
	}
	s.Log.Info("fetched on demand", "type", t, "id", id, "provider", provider, "ms", time.Since(start).Milliseconds(), "complete", complete)

	next := time.Now().Add(s.Config().RefreshInterval)
	if !complete {
		next = time.Now() // finish the partial fetch in the background soon
		if s.Queue != nil {
			_ = s.Queue.EnqueueRefresh(context.WithoutCancel(ctx), t, newID, provider, 10)
		}
	}
	_ = s.Store.MarkRefreshed(ctx, t, newID, next)
	if t == store.Artist {
		s.queueMatches(context.WithoutCancel(ctx), newID, PriorityMatch)
	}
	s.queueMatchedRefreshes(context.WithoutCancel(ctx), t, newID, provider)

	if newID != id {
		// The upstream merged this entity into another one: remember the old ID and redirect (Lidarr follows and
		// moves the artist/album, see contract §4.4).
		if err := s.Store.AddAlias(ctx, t, id, newID, "merged upstream"); err != nil {
			return nil, err
		}
		if _, err := s.render(ctx, t, newID); err != nil {
			return nil, err
		}
		return nil, &RedirectError{NewID: newID}
	}
	return s.render(ctx, t, id)
}

// queueMatchedRefreshes fetches the data of the providers matched to an entity that was just fetched from its origin
// (an album linked while its artist was matched, before Lidarr asked for it).
func (s *Service) queueMatchedRefreshes(ctx context.Context, t, id, origin string) {
	if s.Queue == nil {
		return
	}
	provs, err := s.RefreshProviders(ctx, t, id)
	if err != nil {
		return
	}
	recs, _ := s.Store.SourceRecords(ctx, t, id)
	for _, p := range provs {
		if p == origin || hasProvider(recs, p) {
			continue
		}
		_ = s.Queue.EnqueueRefresh(ctx, t, id, p, PriorityMatch)
	}
}

func (s *Service) upstreamErr(ctx context.Context, t, id, provider string, err error) error {
	if errors.Is(err, httpx.ErrNotFound) {
		_ = s.Store.MarkNotFound(ctx, t, id)
		return ErrNotFound
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s did not answer in time", ErrUnavailable, provider)
	}
	var ue *httpx.UnreachableError
	if errors.As(err, &ue) {
		s.Log.Warn("upstream fetch failed", "type", t, "id", id, "provider", provider, "err", err, "cause", ue.Err)
	} else {
		s.Log.Warn("upstream fetch failed", "type", t, "id", id, "provider", provider, "err", err)
	}
	return fmt.Errorf("%w: %s: %w", ErrUnavailable, provider, err)
}

// IngestArtist stores one provider's artist record, its links and its discography's album stubs.
func (s *Service) IngestArtist(ctx context.Context, provider, pid string, a *model.Artist) error {
	if a.Name == "" {
		return fmt.Errorf("provider %s returned an artist without a name", provider)
	}
	if provider != ids.SourceMusicBrainz {
		if err := ids.ValidateGenerated(a.ID); err != nil && !s.linkedToMBID(ctx, store.Artist, a.ID) {
			return err
		}
	}
	structural := true
	if err := s.Store.WithTx(ctx, func(st *store.Store) error {
		ent, err := st.GetEntity(ctx, store.Artist, a.ID)
		if err != nil {
			return err
		}
		structural = ownsStructure(ent, provider)
		if err := st.EnsureEntity(ctx, store.Artist, a.ID, provider, ""); err != nil {
			return err
		}
		if err := st.Link(ctx, store.Artist, a.ID, provider, pid); err != nil {
			return err
		}
		if a.ID != pid && provider == ids.SourceMusicBrainz {
			// Upstream merge: the stored record is keyed by the new ID.
			if err := st.Link(ctx, store.Artist, a.ID, provider, a.ID); err != nil {
				return err
			}
		}
		if err := st.SaveSourceRecord(ctx, store.Artist, a.ID, provider, pid, a); err != nil {
			return err
		}
		for _, al := range a.Albums {
			if !structural {
				break // a matched provider's albums are linked to the origin's albums by matchAlbums
			}
			if to, err := st.ResolveAlias(ctx, store.Album, al.ID); err != nil {
				return err
			} else if to != "" {
				continue // merged into another album (a duplicate): don't bring it back
			}
			if err := st.EnsureEntity(ctx, store.Album, al.ID, provider, a.ID); err != nil {
				return err
			}
			apid := al.ProviderID
			if apid == "" {
				apid = al.ID
			}
			if err := st.Link(ctx, store.Album, al.ID, provider, apid); err != nil {
				return err
			}
		}
		return st.ClearNotFound(ctx, store.Artist, a.ID)
	}); err != nil {
		return err
	}
	if !structural {
		return s.matchAlbums(ctx, a.ID, provider, a)
	}
	return s.mergeDuplicateAlbums(ctx, provider, a.Albums)
}

// ownsStructure reports whether provider's data defines the entity (it's new, or comes from that provider). Manual
// entities take everything linked to them.
func ownsStructure(ent *store.Entity, provider string) bool {
	return ent == nil || ent.Origin == "" || ent.Origin == provider || ent.Origin == ids.SourceManual
}

// IngestAlbum stores one provider's album record, links, its primary artist stub and the recording index.
func (s *Service) IngestAlbum(ctx context.Context, provider, pid string, al *model.Album) error {
	if al.Title == "" || al.ArtistID == "" {
		return fmt.Errorf("provider %s returned an album without title or artist", provider)
	}
	return s.Store.WithTx(ctx, func(st *store.Store) error {
		ent, err := st.GetEntity(ctx, store.Album, al.ID)
		if err != nil {
			return err
		}
		structural := ownsStructure(ent, provider) && (ent == nil || ent.Origin != ids.SourceManual)
		artistID := al.ArtistID
		if ent != nil && ent.ArtistID != "" {
			artistID = "" // keep the artist the album was registered under
		}
		if err := st.EnsureEntity(ctx, store.Album, al.ID, provider, artistID); err != nil {
			return err
		}
		if err := st.Link(ctx, store.Album, al.ID, provider, pid); err != nil {
			return err
		}
		if err := st.SaveSourceRecord(ctx, store.Album, al.ID, provider, pid, al); err != nil {
			return err
		}
		if !structural {
			// A matched provider: its artist and recording IDs aren't the ones Lidarr is served. Registering them
			// would move the artist's link to a stray entity, and replace the fingerprint index.
			return st.ClearNotFound(ctx, store.Album, al.ID)
		}
		// Register referenced artists so a later artist/{id} request knows where to fetch them.
		for _, ref := range al.Artists {
			if ref.ID != al.ArtistID {
				continue
			}
			if err := st.EnsureEntity(ctx, store.Artist, ref.ID, provider, ""); err != nil {
				return err
			}
			rpid := ref.ProviderID
			if rpid == "" {
				rpid = ref.ID
			}
			if err := st.Link(ctx, store.Artist, ref.ID, provider, rpid); err != nil {
				return err
			}
		}
		var recs []string
		for _, r := range al.Releases {
			for _, t := range r.Tracks {
				recs = append(recs, t.RecordingID)
			}
		}
		if err := st.IndexAlbumRecordings(ctx, al.ID, recs); err != nil {
			return err
		}
		return st.ClearNotFound(ctx, store.Album, al.ID)
	})
}

func (s *Service) linkedToMBID(ctx context.Context, t, id string) bool {
	links, err := s.Store.Links(ctx, t, id)
	return err == nil && links[ids.SourceMusicBrainz] == id
}

// Refresh re-fetches an entity from one provider (or all linked enabled providers if provider is "") in the
// background, then re-renders it. Manual overrides are never touched: they live in their own table.
func (s *Service) Refresh(ctx context.Context, t, id, provider string) error {
	links, err := s.Store.Links(ctx, t, id)
	if err != nil {
		return err
	}
	var errs []error
	refreshed := 0
	order := s.Registry.Order()
	if o := s.origin(ctx, t, id); o != "" {
		// The origin first: matching a provider's albums needs the origin's current discography.
		order = append([]string{o}, order...)
	}
	done := map[string]bool{}
	for _, name := range order {
		if done[name] {
			continue
		}
		done[name] = true
		if provider != "" && name != provider {
			continue
		}
		pid, ok := links[name]
		if !ok {
			continue
		}
		p, enabled := s.Registry.Get(name)
		if p == nil || !enabled {
			continue
		}
		if err := s.refreshFrom(ctx, p, t, id, pid); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		refreshed++
	}
	if refreshed > 0 {
		// Unavailable: only a matched provider's data is stored yet; it's served once the origin's arrives.
		if _, err := s.render(ctx, t, id); err != nil && !errors.Is(err, ErrUnavailable) {
			errs = append(errs, err)
		}
		_ = s.Store.MarkRefreshed(ctx, t, id, time.Now().Add(s.Config().RefreshInterval))
	}
	return errors.Join(errs...)
}

// RefreshProviders lists the enabled providers an entity is linked to, in priority order.
func (s *Service) RefreshProviders(ctx context.Context, t, id string) ([]string, error) {
	links, err := s.Store.Links(ctx, t, id)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range s.Registry.Order() {
		if _, ok := links[name]; !ok {
			continue
		}
		if p, enabled := s.Registry.Get(name); p != nil && enabled {
			out = append(out, name)
		}
	}
	return out, nil
}

// RefreshJob runs one background refresh job: entity t/id from one provider. It follows the ID if the entity has
// moved since the job was queued. The note says what happened when there was nothing to do.
func (s *Service) RefreshJob(ctx context.Context, t, id, provider string) (note string, err error) {
	if newID, err := s.Store.ResolveAlias(ctx, t, id); err != nil {
		return "", err
	} else if newID != "" {
		note = "moved to " + newID + "; "
		id = newID
	}
	e, err := s.Store.GetEntity(ctx, t, id)
	if err != nil {
		return "", err
	}
	if e == nil {
		return "", fmt.Errorf("%w: %s %s was deleted", ErrGoneUpstream, t, id)
	}
	links, err := s.Store.Links(ctx, t, id)
	if err != nil {
		return "", err
	}
	if _, ok := links[provider]; !ok {
		return note + "skipped: not linked to " + provider + " any more", nil
	}
	if p, enabled := s.Registry.Get(provider); p == nil || !enabled {
		return note + "skipped: " + provider + " is disabled", nil
	}
	return strings.TrimSuffix(note, "; "), s.Refresh(ctx, t, id, provider)
}

func (s *Service) refreshFrom(ctx context.Context, p providers.Provider, t, id, pid string) error {
	switch t {
	case store.Artist:
		a, err := p.GetArtist(ctx, pid, providers.FetchOptions{})
		if err != nil {
			if errors.Is(err, httpx.ErrNotFound) {
				return fmt.Errorf("%w: artist no longer exists upstream; keeping the stored data", ErrGoneUpstream)
			}
			return err
		}
		if a.ID != id && p.Name() == ids.SourceMusicBrainz {
			// Merged upstream since we stored it: move to the new ID, keep the old one as an alias.
			s.Log.Info("artist merged upstream", "old", id, "new", a.ID)
			if err := s.IngestArtist(ctx, p.Name(), a.ID, a); err != nil {
				return err
			}
			if err := s.moveEntity(ctx, t, id, a.ID, "merged upstream", false); err != nil {
				return err
			}
			return nil
		}
		a.ID = id
		return s.IngestArtist(ctx, p.Name(), pid, a)
	case store.Album:
		al, err := p.GetAlbum(ctx, pid, providers.FetchOptions{})
		if err != nil {
			if errors.Is(err, httpx.ErrNotFound) {
				return fmt.Errorf("%w: album no longer exists upstream; keeping the stored data", ErrGoneUpstream)
			}
			return err
		}
		if al.ID != id && p.Name() == ids.SourceMusicBrainz {
			if err := s.IngestAlbum(ctx, p.Name(), al.ID, al); err != nil {
				return err
			}
			return s.moveEntity(ctx, t, id, al.ID, "merged upstream", false)
		}
		al.ID = id
		return s.IngestAlbum(ctx, p.Name(), pid, al)
	}
	return fmt.Errorf("unknown entity type %s", t)
}

// render merges and renders an entity, saving the result. Artist changes re-render its stored albums (their
// "artists" embed the artist).
func (s *Service) render(ctx context.Context, t, id string) ([]byte, error) {
	// One render per entity at a time: an edit and a background refresh rendering concurrently could otherwise
	// save a body built from overrides read before the edit committed.
	unlock := s.renderLocks.lock(t + ":" + id)
	defer unlock()
	if ent, err := s.Store.GetEntity(ctx, t, id); err != nil {
		return nil, err
	} else if ent != nil && ent.Origin != "" && ent.Origin != ids.SourceManual {
		recs, err := s.Store.SourceRecords(ctx, t, id)
		if err != nil {
			return nil, err
		}
		if len(recs) > 0 && !hasProvider(recs, ent.Origin) {
			// Only a matched provider's data so far: rendering it would serve that provider's structure.
			return nil, fmt.Errorf("%w: no data from %s for %s %s yet", ErrUnavailable, ent.Origin, t, id)
		}
	}
	switch t {
	case store.Artist:
		return s.renderArtist(ctx, id)
	case store.Album:
		return s.renderAlbum(ctx, id)
	}
	return nil, fmt.Errorf("unknown entity type %s", t)
}

// RenderAll re-renders an entity (used after edits and settings changes).
func (s *Service) RenderAll(ctx context.Context, t, id string) error {
	_, err := s.render(ctx, t, id)
	return err
}

func decodeRecords[T any](recs []store.SourceRecord, order []string) ([]providerRecord[T], error) {
	rank := map[string]int{}
	for i, n := range order {
		rank[n] = i
	}
	out := make([]providerRecord[T], 0, len(recs))
	for _, r := range recs {
		var v T
		if err := json.Unmarshal(r.Payload, &v); err != nil {
			return nil, fmt.Errorf("decode %s record of %s: %w", r.Provider, r.EntityID, err)
		}
		out = append(out, providerRecord[T]{provider: r.Provider, data: v})
	}
	sortStable(out, func(a, b providerRecord[T]) bool {
		ra, oka := rank[a.provider]
		rb, okb := rank[b.provider]
		if !oka {
			ra = len(order) + 1
		}
		if !okb {
			rb = len(order) + 1
		}
		return ra < rb
	})
	return out, nil
}

type providerRecord[T any] struct {
	provider string
	data     T
}

// touchRequested marks an entity as requested by Lidarr (in its library). Lidarr asks for the same entities over and
// over; writing at most every 10 minutes per entity keeps the serving path free of database writes that would wait
// for a background job's transaction.
func (s *Service) touchRequested(ctx context.Context, t, id string) {
	key := t + ":" + id
	now := time.Now()
	if v, ok := s.touched.Load(key); ok && now.Sub(v.(time.Time)) < 10*time.Minute {
		return
	}
	if err := s.Store.TouchRequested(ctx, t, id); err == nil {
		s.touched.Store(key, now)
	}
}
