package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"

	"tagarr/internal/lidarr"
	"tagarr/internal/merge"
	"tagarr/internal/model"
	"tagarr/internal/store"
)

func sortStable[T any](s []T, less func(a, b T) bool) {
	sort.SliceStable(s, func(i, j int) bool { return less(s[i], s[j]) })
}

func toMergeRecords[T any](in []providerRecord[T]) []merge.Record[T] {
	out := make([]merge.Record[T], len(in))
	for i, r := range in {
		out[i] = merge.Record[T]{Provider: r.provider, Data: r.data}
	}
	return out
}

// origin returns the provider that owns an entity's identity ("" if unknown).
func (s *Service) origin(ctx context.Context, t, id string) string {
	if e, _ := s.Store.GetEntity(ctx, t, id); e != nil {
		return e.Origin
	}
	return ""
}

// MergedArtist returns the effective artist (before discography filters) and per-field provenance.
func (s *Service) MergedArtist(ctx context.Context, id string) (model.Artist, merge.Provenance, error) {
	recs, err := s.Store.SourceRecords(ctx, store.Artist, id)
	if err != nil {
		return model.Artist{}, nil, err
	}
	dec, err := decodeRecords[model.Artist](recs, s.Registry.Order())
	if err != nil {
		return model.Artist{}, nil, err
	}
	ov, err := s.Overrides(ctx, store.Artist, id)
	if err != nil {
		return model.Artist{}, nil, err
	}
	a, prov := merge.Artist(id, toMergeRecords(dec), ov, s.origin(ctx, store.Artist, id))
	return a, prov, nil
}

// MergedAlbum returns the effective album and per-field provenance.
func (s *Service) MergedAlbum(ctx context.Context, id string) (model.Album, merge.Provenance, error) {
	recs, err := s.Store.SourceRecords(ctx, store.Album, id)
	if err != nil {
		return model.Album{}, nil, err
	}
	dec, err := decodeRecords[model.Album](recs, s.Registry.Order())
	if err != nil {
		return model.Album{}, nil, err
	}
	ov, err := s.Overrides(ctx, store.Album, id)
	if err != nil {
		return model.Album{}, nil, err
	}
	al, prov := merge.Album(id, toMergeRecords(dec), ov, s.origin(ctx, store.Album, id))
	if al.ArtistID == "" || len(dec) == 0 {
		if ent, _ := s.Store.GetEntity(ctx, store.Album, id); ent != nil && ent.ArtistID != "" {
			al.ArtistID = ent.ArtistID
		}
	}
	return al, prov, nil
}

// Discography returns the artist's effective album list (manual albums added, hidden/excluded removed,
// album overrides applied).
func (s *Service) Discography(ctx context.Context, artistID string, merged *model.Artist) ([]model.AlbumSummary, error) {
	ov, err := s.Overrides(ctx, store.Artist, artistID)
	if err != nil {
		return nil, err
	}
	manualIDs, err := s.Store.ManualAlbumsOfArtist(ctx, artistID)
	if err != nil {
		return nil, err
	}
	var extra []model.AlbumSummary
	for _, mid := range manualIDs {
		al, _, err := s.MergedAlbum(ctx, mid)
		if err != nil {
			return nil, err
		}
		if al.Title == "" {
			continue
		}
		extra = append(extra, merge.Summary(&al))
	}
	base, err := s.withoutMerged(ctx, merged.Albums)
	if err != nil {
		return nil, err
	}
	albumIDs := make([]string, 0, len(base)+len(extra))
	for _, al := range base {
		albumIDs = append(albumIDs, al.ID)
	}
	for _, al := range extra {
		albumIDs = append(albumIDs, al.ID)
	}
	albumOv, err := s.OverridesMany(ctx, store.Album, albumIDs)
	if err != nil {
		return nil, err
	}
	return merge.ApplyDiscography(base, extra, ov, albumOv), nil
}

func (s *Service) renderArtist(ctx context.Context, id string) ([]byte, error) {
	merged, _, err := s.MergedArtist(ctx, id)
	if err != nil {
		return nil, err
	}
	if merged.Name == "" {
		return nil, fmt.Errorf("%w: no data for artist %s", ErrUnavailable, id)
	}
	albums, err := s.Discography(ctx, id, &merged)
	if err != nil {
		return nil, err
	}
	oldIDs, err := s.Store.OldIDs(ctx, store.Artist, id)
	if err != nil {
		return nil, err
	}
	res := lidarr.Artist(&merged, oldIDs, albums, true)
	for i := range *res.Albums {
		al := &(*res.Albums)[i]
		old, err := s.Store.OldIDs(ctx, store.Album, al.ID)
		if err != nil {
			return nil, err
		}
		if len(old) > 0 {
			al.OldIDs = old
		}
	}
	body, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	changed, err := s.Store.SaveRendered(ctx, store.Artist, id, body)
	if err != nil {
		return nil, err
	}
	if changed {
		// Albums embed their artists: refresh their rendered bodies too.
		albumIDs, err := s.Store.AlbumsOfArtist(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, aid := range albumIDs {
			if r, _ := s.Store.GetRendered(ctx, store.Album, aid); r != nil {
				if _, err := s.render(ctx, store.Album, aid); err != nil {
					s.Log.Warn("re-render album failed", "album", aid, "err", err)
				}
			}
		}
	}
	return body, nil
}

func (s *Service) renderAlbum(ctx context.Context, id string) ([]byte, error) {
	merged, _, err := s.MergedAlbum(ctx, id)
	if err != nil {
		return nil, err
	}
	if merged.Title == "" || merged.ArtistID == "" {
		return nil, fmt.Errorf("%w: no data for album %s", ErrUnavailable, id)
	}
	// Full artist resources for every referenced artist Tagarr has rendered; the rest become stubs.
	artists := map[string]lidarr.ArtistResource{}
	refIDs := []string{merged.ArtistID}
	for _, ref := range merged.Artists {
		refIDs = append(refIDs, ref.ID)
	}
	for _, aid := range refIDs {
		if _, done := artists[aid]; done {
			continue
		}
		r, err := s.Store.GetRendered(ctx, store.Artist, aid)
		if err != nil {
			return nil, err
		}
		if r == nil {
			continue
		}
		var ar lidarr.ArtistResource
		if err := json.Unmarshal(r.Body, &ar); err != nil {
			return nil, err
		}
		ar.Albums = nil
		artists[aid] = ar
	}
	// The album artist must be present even if Tagarr hasn't rendered it: use the stored artist name.
	if _, ok := artists[merged.ArtistID]; !ok {
		found := false
		for _, ref := range merged.Artists {
			if ref.ID == merged.ArtistID {
				found = true
			}
		}
		if !found {
			if a, _, err := s.MergedArtist(ctx, merged.ArtistID); err == nil && a.Name != "" {
				merged.Artists = append(merged.Artists, model.ArtistRef{ID: a.ID, Name: a.Name, SortName: a.SortName})
			}
		}
	}
	oldIDs, err := s.Store.OldIDs(ctx, store.Album, id)
	if err != nil {
		return nil, err
	}
	res := lidarr.Album(&merged, lidarr.AlbumOldIDs{Album: oldIDs}, artists)
	body, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	changed, err := s.Store.SaveRendered(ctx, store.Album, id, body)
	if err != nil {
		return nil, err
	}
	if changed && merged.ArtistID != "" {
		// Lidarr's scheduled refresh only looks at recent/artist: report the artist too, so album-only edits
		// (e.g. a track title) reach Lidarr.
		_ = s.Store.MarkChanged(ctx, store.Artist, merged.ArtistID)
	}
	return body, nil
}

// moveEntity moves an entity to a new ID (upstream merge, or the user linking a manual entity to an MBID):
// provider data, links and overrides follow; the old ID becomes an alias, so Lidarr is redirected and migrates.
//
// keepOldOverrides: on a field overridden on both sides, keep the old entity's value (the user linking a manual
// artist keeps their edits); otherwise the target's value wins (upstream merges).
func (s *Service) moveEntity(ctx context.Context, t, oldID, newID, reason string, keepOldOverrides bool) error {
	if oldID == newID {
		return nil
	}
	oldEnt, err := s.Store.GetEntity(ctx, t, oldID)
	if err != nil {
		return err
	}
	err = s.Store.WithTx(ctx, func(st *store.Store) error {
		return st.Tx(ctx, func(tx *sql.Tx) error {
			// Provider records: keep the new entity's record for a provider if it has one.
			if _, err := tx.ExecContext(ctx, `DELETE FROM source_records WHERE entity_type = ? AND entity_id = ?
				AND provider IN (SELECT provider FROM source_records WHERE entity_type = ? AND entity_id = ?)`, t, oldID, t, newID); err != nil {
				return err
			}
			if keepOldOverrides {
				if _, err := tx.ExecContext(ctx, `DELETE FROM overrides WHERE entity_type = ? AND entity_id = ?
					AND field IN (SELECT field FROM overrides WHERE entity_type = ? AND entity_id = ?)`, t, newID, t, oldID); err != nil {
					return err
				}
			}
			for _, q := range []string{
				`UPDATE source_records SET entity_id = ? WHERE entity_type = ? AND entity_id = ?`,
				`UPDATE source_links SET entity_id = ? WHERE entity_type = ? AND entity_id = ?`,
				`UPDATE OR IGNORE overrides SET entity_id = ? WHERE entity_type = ? AND entity_id = ?`,
				`UPDATE OR IGNORE match_decisions SET entity_id = ? WHERE entity_type = ? AND entity_id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, newID, t, oldID); err != nil {
					return err
				}
			}
			for _, q := range []string{
				`DELETE FROM overrides WHERE entity_type = ? AND entity_id = ?`,
				`DELETE FROM match_decisions WHERE entity_type = ? AND entity_id = ?`,
				`DELETE FROM match_attempts WHERE entity_type = ? AND entity_id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, t, oldID); err != nil {
					return err
				}
			}
			if t == store.Artist {
				if _, err := tx.ExecContext(ctx, `UPDATE albums SET artist_id = ? WHERE artist_id = ?`, newID, oldID); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE OR IGNORE album_recordings SET album_id = ? WHERE album_id = ?`, newID, oldID); err != nil {
					return err
				}
			}
			if oldEnt != nil {
				origin := oldEnt.Origin
				if _, err := tx.ExecContext(ctx, `INSERT INTO `+tableOf(t)+`(id, origin, created_at, updated_at) VALUES(?, ?, ?, ?)
					ON CONFLICT(id) DO NOTHING`, newID, origin, oldEnt.CreatedAt, oldEnt.UpdatedAt); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE `+tableOf(t)+` SET in_library = MAX(in_library, ?),
					last_requested_at = COALESCE(last_requested_at, ?) WHERE id = ?`, boolInt(oldEnt.InLibrary), oldEnt.LastRequestedAt, newID); err != nil {
					return err
				}
				if t == store.Album && oldEnt.ArtistID != "" {
					if _, err := tx.ExecContext(ctx, `UPDATE albums SET artist_id = COALESCE(artist_id, ?) WHERE id = ?`, oldEnt.ArtistID, newID); err != nil {
						return err
					}
				}
			}
			for _, q := range []string{
				`DELETE FROM ` + tableOf(t) + ` WHERE id = ?`,
				`DELETE FROM rendered WHERE entity_type = '` + t + `' AND entity_id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, oldID); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	if err := s.Store.AddAlias(ctx, t, oldID, newID, reason); err != nil {
		return err
	}
	_, err = s.render(ctx, t, newID)
	return err
}

func tableOf(t string) string {
	if t == store.Album {
		return "albums"
	}
	return "artists"
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Overrides returns the user's overrides for an entity (empty if none).
func (s *Service) Overrides(ctx context.Context, t, id string) (merge.Overrides, error) {
	m, err := s.Store.Overrides(ctx, t, id)
	return merge.Overrides(m), err
}

// OverridesMany returns overrides for several entities, keyed by ID.
func (s *Service) OverridesMany(ctx context.Context, t string, idList []string) (map[string]merge.Overrides, error) {
	m, err := s.Store.OverridesMany(ctx, t, idList)
	if err != nil {
		return nil, err
	}
	out := make(map[string]merge.Overrides, len(m))
	for k, v := range m {
		out[k] = merge.Overrides(v)
	}
	return out, nil
}

// withoutMerged drops albums merged into another one (duplicates, matched provider albums): they are served as that
// one, which the list has too.
func (s *Service) withoutMerged(ctx context.Context, albums []model.AlbumSummary) ([]model.AlbumSummary, error) {
	listed := make([]string, len(albums))
	for i, al := range albums {
		listed[i] = al.ID
	}
	aliased, err := s.Store.Aliased(ctx, store.Album, listed)
	if err != nil || len(aliased) == 0 {
		return albums, err
	}
	out := make([]model.AlbumSummary, 0, len(albums))
	for _, al := range albums {
		if aliased[al.ID] == "" {
			out = append(out, al)
		}
	}
	return out, nil
}
