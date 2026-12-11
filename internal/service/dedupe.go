package service

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"

	"tagarr/internal/match"
	"tagarr/internal/model"
	"tagarr/internal/store"
)

// Duplicate albums: MusicBrainz sometimes lists the same album twice (entries added from different stores and never
// merged). Albums of one artist with the same title (case, accents and punctuation aside), the same full release
// date, type and secondary types, and no disambiguation on either, are served as one: the other ID becomes an alias
// of the survivor, so Lidarr is redirected and merges the two (the survivor lists it in oldids).

// dupKey is the identity of a possible duplicate ("" = never treated as one).
func dupKey(al model.AlbumSummary) string {
	if al.Disambiguation != "" || len(al.ReleaseDate) != 10 || strings.TrimSpace(al.Title) == "" {
		return ""
	}
	sec := append([]string(nil), al.SecondaryTypes...)
	sort.Strings(sec)
	return match.FoldTitle(al.Title) + "\x00" + al.ReleaseDate + "\x00" + al.Type + "\x00" + strings.Join(sec, ",")
}

// mergeDuplicateAlbums folds the duplicates in an origin discography into one album each.
func (s *Service) mergeDuplicateAlbums(ctx context.Context, origin string, albums []model.AlbumSummary) error {
	groups := map[string][]model.AlbumSummary{}
	var order []string
	for _, al := range albums {
		k := dupKey(al)
		if k == "" {
			continue
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], al)
	}
	for _, k := range order {
		g := groups[k]
		if len(g) < 2 {
			continue
		}
		idList := make([]string, len(g))
		for i, al := range g {
			idList[i] = al.ID
		}
		aliased, err := s.Store.Aliased(ctx, store.Album, idList)
		if err != nil {
			return err
		}
		// Survivor: one Lidarr has, then one MusicBrainz links to stores, then the lowest ID (stable).
		type cand struct {
			al    model.AlbumSummary
			score int
		}
		var cs []cand
		for _, al := range g {
			if aliased[al.ID] != "" {
				continue // merged before
			}
			c := cand{al: al}
			if e, _ := s.Store.GetEntity(ctx, store.Album, al.ID); e != nil && e.InLibrary {
				c.score += 2
			}
			if len(al.Refs) > 0 {
				c.score++
			}
			cs = append(cs, c)
		}
		if len(cs) < 2 {
			continue
		}
		sort.Slice(cs, func(i, j int) bool {
			if cs[i].score != cs[j].score {
				return cs[i].score > cs[j].score
			}
			return cs[i].al.ID < cs[j].al.ID
		})
		keep := cs[0].al.ID
		for _, c := range cs[1:] {
			if err := s.foldAlbum(ctx, origin, c.al.ID, keep); err != nil {
				return err
			}
			s.Log.Info("duplicate album merged", "album", c.al.ID, "into", keep, "title", c.al.Title, "provider", origin)
		}
	}
	return nil
}

// foldAlbum moves a duplicate album into keep. The duplicate's own origin link and data are dropped (keep has its
// own; following the duplicate's ID upstream would bring it back), as are links to providers keep is linked to.
func (s *Service) foldAlbum(ctx context.Context, origin, dup, keep string) error {
	keepLinks, err := s.Store.Links(ctx, store.Album, keep)
	if err != nil {
		return err
	}
	if err := s.Store.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM source_links WHERE entity_type = 'album' AND entity_id = ? AND provider = ?`, dup, origin); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM source_records WHERE entity_type = 'album' AND entity_id = ? AND provider = ?`, dup, origin); err != nil {
			return err
		}
		for p := range keepLinks {
			if _, err := tx.ExecContext(ctx, `DELETE FROM source_links WHERE entity_type = 'album' AND entity_id = ? AND provider = ?`, dup, p); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	err = s.moveEntity(ctx, store.Album, dup, keep, "duplicate in "+providerLabel(origin), false)
	if errors.Is(err, ErrUnavailable) {
		return nil // keep isn't fetched yet: it's rendered when Lidarr asks for it
	}
	return err
}
