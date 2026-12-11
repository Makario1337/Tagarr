package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/match"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/ratelimit"
	"tagarr/internal/store"
)

// localArtistHits finds stored artists (including manual ones) whose served name matches the query.
func (s *Service) localArtistHits(ctx context.Context, q string, limit int) ([]string, error) {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT r.entity_id FROM rendered r JOIN artists a ON a.id = r.entity_id
		WHERE r.entity_type = 'artist' AND lower(json_extract(r.body, '$.artistname')) LIKE ?
		ORDER BY a.origin = 'manual' DESC, a.in_library DESC LIMIT ?`, "%"+q+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) localAlbumHits(ctx context.Context, q, artist string, limit int) ([]string, error) {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT r.entity_id FROM rendered r JOIN albums a ON a.id = r.entity_id
		LEFT JOIN rendered ra ON ra.entity_type = 'artist' AND ra.entity_id = a.artist_id
		WHERE r.entity_type = 'album' AND lower(json_extract(r.body, '$.title')) LIKE ?
		AND (? = '' OR lower(COALESCE(json_extract(ra.body, '$.artistname'), '')) LIKE ?)
		ORDER BY a.origin = 'manual' DESC LIMIT ?`, "%"+q+"%", artist, "%"+artist+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) cachedArtistSearch(ctx context.Context, p providers.Provider, q string) ([]model.ArtistSearchResult, error) {
	var hits []model.ArtistSearchResult
	if ok, err := s.Store.GetSearchCache(ctx, p.Name(), "artist", q, &hits); err == nil && ok {
		return hits, nil
	}
	hits, err := p.SearchArtists(ratelimit.Foreground(ctx), q, s.Config().SearchLimit)
	if err != nil {
		return nil, err
	}
	_ = s.Store.PutSearchCache(ctx, p.Name(), "artist", q, hits, s.searchTTL(p.Name()))
	return hits, nil
}

func (s *Service) cachedAlbumSearch(ctx context.Context, p providers.Provider, q, artist string) ([]model.AlbumSearchResult, error) {
	key := q + "\x00" + artist
	var hits []model.AlbumSearchResult
	if ok, err := s.Store.GetSearchCache(ctx, p.Name(), "album", key, &hits); err == nil && ok {
		return hits, nil
	}
	hits, err := p.SearchAlbums(ratelimit.Foreground(ctx), q, artist, s.Config().SearchLimit)
	if err != nil {
		return nil, err
	}
	_ = s.Store.PutSearchCache(ctx, p.Name(), "album", key, hits, s.searchTTL(p.Name()))
	return hits, nil
}

// searchTTL is the global search TTL, shortened to the provider's cache TTL when that is lower.
func (s *Service) searchTTL(provider string) time.Duration {
	ttl := s.Config().SearchTTL
	if s.ProviderTTL != nil {
		if p := s.ProviderTTL(provider); p > 0 && p < ttl {
			ttl = p
		}
	}
	return ttl
}

// SearchArtists answers search?type=artist: local matches (manual artists first), then provider hits.
func (s *Service) SearchArtists(ctx context.Context, query string) ([]lidarr.ArtistResource, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	out := []lidarr.ArtistResource{}
	seen := map[string]bool{}
	names := map[string]bool{} // normalized names of the hits so far
	add := func(r lidarr.ArtistResource) {
		if seen[r.ID] {
			return
		}
		seen[r.ID] = true
		names[match.NormalizeName(r.ArtistName)] = true
		empty := []lidarr.AlbumSummaryResource{}
		r.Albums = &empty // search results don't need discographies; Lidarr ignores them here
		out = append(out, r)
	}
	local, err := s.localArtistHits(ctx, q, 5)
	if err != nil {
		return nil, err
	}
	for _, id := range local {
		if r, err := s.renderedArtist(ctx, id); err == nil && r != nil {
			add(*r)
		}
	}
	var errs []error
	for _, p := range s.searchOrder() {
		hits, err := s.cachedArtistSearch(ctx, p, q)
		if err != nil {
			if !errors.Is(err, providers.ErrUnsupported) {
				errs = append(errs, err)
			}
			continue
		}
		for _, h := range hits {
			id := h.Artist.ID
			// A provider ID linked to another entity (e.g. a Deezer artist linked to an MBID) shows as that entity.
			if p.Name() != ids.SourceMusicBrainz {
				pid := h.Artist.ProviderIDs[p.Name()]
				if pid != "" {
					if linked, _ := s.Store.LinkedEntity(ctx, store.Artist, p.Name(), pid); linked != "" {
						id = linked
					} else if names[match.NormalizeName(h.Artist.Name)] {
						// Most likely an artist a higher-priority provider already found: showing it twice would
						// make Lidarr users add the copy, which can't be matched to the original any more.
						continue
					} else {
						_ = s.Store.EnsureEntity(ctx, store.Artist, id, p.Name(), "")
						_ = s.Store.Link(ctx, store.Artist, id, p.Name(), pid)
					}
				}
			}
			if seen[id] {
				continue
			}
			if r, err := s.renderedArtist(ctx, id); err == nil && r != nil {
				add(*r)
				continue
			}
			a := h.Artist
			a.ID = id
			add(lidarr.Artist(&a, nil, nil, true))
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func (s *Service) renderedArtist(ctx context.Context, id string) (*lidarr.ArtistResource, error) {
	r, err := s.Store.GetRendered(ctx, store.Artist, id)
	if err != nil || r == nil {
		return nil, err
	}
	var ar lidarr.ArtistResource
	if err := json.Unmarshal(r.Body, &ar); err != nil {
		return nil, err
	}
	return &ar, nil
}

func (s *Service) albumResource(ctx context.Context, id string) (*lidarr.AlbumResource, error) {
	body, err := s.AlbumJSON(ctx, id)
	if err != nil {
		var re *RedirectError
		if errors.As(err, &re) {
			body, err = s.AlbumJSON(ctx, re.NewID)
		}
		if err != nil {
			return nil, err
		}
	}
	var al lidarr.AlbumResource
	if err := json.Unmarshal(body, &al); err != nil {
		return nil, err
	}
	return &al, nil
}

// SearchAlbums answers search?type=album. Every result is a full album with releases (Lidarr drops the rest).
// Provider hits are fetched in full (and stored), bounded by SearchAlbumFetches and the request context.
func (s *Service) SearchAlbums(ctx context.Context, query, artist string, maxFetch int) ([]lidarr.AlbumResource, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	a := strings.ToLower(strings.TrimSpace(artist))
	out := []lidarr.AlbumResource{}
	seen := map[string]bool{}
	titles := map[string]bool{} // normalized "artist / title" of the hits so far
	add := func(al *lidarr.AlbumResource) {
		if al == nil || seen[al.ID] || !lidarr.HasPlayableRelease(al) {
			return
		}
		seen[al.ID] = true
		titles[albumKey(albumArtistName(al), al.Title)] = true
		out = append(out, *al)
	}
	local, err := s.localAlbumHits(ctx, q, a, 5)
	if err != nil {
		return nil, err
	}
	for _, id := range local {
		if al, err := s.albumResource(ctx, id); err == nil {
			add(al)
		}
	}
	var errs []error
	fetched := 0
	deadline := time.Now().Add(s.Config().OnDemandBudget / 2)
	for _, p := range s.searchOrder() {
		hits, err := s.cachedAlbumSearch(ctx, p, q, a)
		if err != nil {
			if !errors.Is(err, providers.ErrUnsupported) {
				errs = append(errs, err)
			}
			continue
		}
		for _, h := range hits {
			if p.Name() != ids.SourceMusicBrainz && h.ProviderID != "" {
				if linked, _ := s.Store.LinkedEntity(ctx, store.Album, p.Name(), h.ProviderID); linked != "" {
					h.AlbumID = linked // matched to an album Tagarr knows: show that one
				} else if titles[albumKey(h.ArtistName, h.Title)] {
					continue // the same album from a higher-priority provider
				}
			}
			if seen[h.AlbumID] {
				continue
			}
			if rendered, _ := s.Store.GetRendered(ctx, store.Album, h.AlbumID); rendered == nil {
				if fetched >= maxFetch || time.Now().After(deadline) || ctx.Err() != nil {
					continue
				}
				fetched++
				if p.Name() != ids.SourceMusicBrainz && h.ProviderID != "" {
					if e, _ := s.Store.GetEntity(ctx, store.Album, h.AlbumID); e == nil {
						_ = s.Store.EnsureEntity(ctx, store.Album, h.AlbumID, p.Name(), h.ArtistID)
						_ = s.Store.Link(ctx, store.Album, h.AlbumID, p.Name(), h.ProviderID)
					}
				}
			}
			al, err := s.albumResource(ctx, h.AlbumID)
			if err != nil {
				s.Log.Debug("search: album fetch failed", "album", h.AlbumID, "err", err)
				continue
			}
			add(al)
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// searchOrder is the order providers are searched in: MusicBrainz first whatever the field priority (which only
// decides descriptive fields now), so a lower provider's copy of a MusicBrainz hit is recognized and dropped.
func (s *Service) searchOrder() []providers.Provider {
	var mb, rest []providers.Provider
	for _, p := range s.Registry.Enabled() {
		if p.Name() == ids.SourceMusicBrainz {
			mb = append(mb, p)
		} else {
			rest = append(rest, p)
		}
	}
	return append(mb, rest...)
}

func albumKey(artist, title string) string {
	return match.NormalizeName(artist) + "\x00" + match.NormalizeTitle(title)
}

func albumArtistName(al *lidarr.AlbumResource) string {
	for _, a := range al.Artists {
		if a.ID == al.ArtistID {
			return a.ArtistName
		}
	}
	if len(al.Artists) > 0 {
		return al.Artists[0].ArtistName
	}
	return ""
}

// SearchAll answers search?type=all (Lidarr's "Add New" search box): artists first, then albums.
func (s *Service) SearchAll(ctx context.Context, query string) ([]lidarr.EntityResource, error) {
	artists, aerr := s.SearchArtists(ctx, query)
	albums, berr := s.SearchAlbums(ctx, query, "", s.Config().SearchAlbumFetches)
	if aerr != nil && berr != nil {
		return nil, errors.Join(aerr, berr)
	}
	out := []lidarr.EntityResource{}
	for i := range artists {
		out = append(out, lidarr.EntityResource{Artist: &artists[i]})
	}
	for i := range albums {
		out = append(out, lidarr.EntityResource{Album: &albums[i]})
	}
	return out, nil
}

// Fingerprint answers search/fingerprint: albums containing the given recordings.
func (s *Service) Fingerprint(ctx context.Context, recordingIDs []string) ([]lidarr.AlbumResource, error) {
	var recs []string
	for _, r := range recordingIDs {
		if id, err := ids.Normalize(r); err == nil {
			recs = append(recs, id)
		}
		if len(recs) >= 200 {
			break
		}
	}
	albumIDs, err := s.Store.AlbumsForRecordings(ctx, recs)
	if err != nil {
		return nil, err
	}
	if len(albumIDs) == 0 {
		for _, p := range s.Registry.Enabled() {
			rl, ok := p.(providers.RecordingLookup)
			if !ok {
				continue
			}
			for i, r := range recs {
				if i >= 3 {
					break
				}
				got, err := rl.AlbumsForRecording(ratelimit.Foreground(ctx), r)
				if err != nil {
					continue
				}
				for _, g := range got {
					albumIDs = providers.AppendUnique(albumIDs, g)
				}
			}
			break
		}
	}
	out := []lidarr.AlbumResource{}
	for i, id := range albumIDs {
		if i >= 10 {
			break
		}
		al, err := s.albumResource(ctx, id)
		if err != nil || !lidarr.HasPlayableRelease(al) {
			continue
		}
		out = append(out, *al)
	}
	return out, nil
}

// Recent answers recent/artist and recent/album: library entities whose served JSON changed since `since`, plus
// old IDs that were redirected since then (so Lidarr refreshes and migrates them).
func (s *Service) Recent(ctx context.Context, t string, since int64) (lidarr.RecentUpdatesResource, error) {
	res := lidarr.RecentUpdatesResource{Since: time.Unix(since, 0).UTC().Format("2006-01-02T15:04:05+00:00"), Items: []string{}}
	if since < s.trackingSince {
		res.Limited = true
		return res, nil
	}
	items, err := s.Store.ChangedSince(ctx, t, since)
	if err != nil {
		return res, err
	}
	aliases, err := s.Store.AliasesSince(ctx, t, since)
	if err != nil {
		return res, err
	}
	for _, a := range aliases {
		items = providers.AppendUnique(items, a)
	}
	if items == nil {
		items = []string{}
	}
	res.Items, res.Count = items, len(items)
	return res, nil
}
