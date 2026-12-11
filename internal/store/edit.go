package store

import (
	"context"
	"database/sql"
	"strings"
)

// MarkChanged moves an entity's changed_at to now, so the next /recent poll reports it (used when an album's
// served body changes, so scheduled Lidarr refreshes of its artist pick the change up).
func (s *Store) MarkChanged(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE rendered SET changed_at = ? WHERE entity_type = ? AND entity_id = ?`, s.now(), entityType, id)
	return err
}

// ArtistRow is an entry of the Artists page.
type ArtistRow struct {
	ID              string
	Name            string
	Disambiguation  string
	Origin          string
	InLibrary       bool
	Albums          int
	Overrides       int
	LastRefreshedAt int64
	ChangedAt       int64
	Thumb           string // an image URL from the rendered artist (loaded by the browser, never stored as a file)
}

// ListArtists returns rendered artists, library artists first, optionally filtered by a name substring.
func (s *Store) ListArtists(ctx context.Context, query string, limit, offset int) ([]ArtistRow, int, error) {
	q := "%" + strings.ToLower(strings.TrimSpace(query)) + "%"
	const where = `FROM artists a JOIN rendered r ON r.entity_type = 'artist' AND r.entity_id = a.id
		WHERE lower(COALESCE(json_extract(r.body, '$.artistname'), '')) LIKE ?`
	var total int
	if err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) `+where, q).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.q.QueryContext(ctx, `SELECT a.id, COALESCE(json_extract(r.body, '$.artistname'), ''),
		COALESCE(json_extract(r.body, '$.disambiguation'), ''), a.origin, a.in_library,
		COALESCE(json_array_length(r.body, '$.Albums'), 0),
		(SELECT COUNT(*) FROM overrides o WHERE o.entity_type = 'artist' AND o.entity_id = a.id),
		a.last_refreshed_at, r.changed_at,
		COALESCE((SELECT json_extract(i.value, '$.Url') FROM json_each(r.body, '$.images') i
			ORDER BY CASE json_extract(i.value, '$.CoverType') WHEN 'Poster' THEN 0 WHEN 'Fanart' THEN 2 WHEN 'Banner' THEN 3 ELSE 1 END
			LIMIT 1), '') `+where+`
		ORDER BY a.in_library DESC, lower(json_extract(r.body, '$.artistname')) LIMIT ? OFFSET ?`, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ArtistRow
	for rows.Next() {
		var a ArtistRow
		var lr sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Name, &a.Disambiguation, &a.Origin, &a.InLibrary, &a.Albums, &a.Overrides, &lr, &a.ChangedAt, &a.Thumb); err != nil {
			return nil, 0, err
		}
		a.LastRefreshedAt = lr.Int64
		out = append(out, a)
	}
	return out, total, rows.Err()
}

// OverrideFields returns the overridden field names of an entity.
func (s *Store) OverrideFields(ctx context.Context, entityType, id string) (map[string]bool, error) {
	list, err := s.strings(ctx, `SELECT field FROM overrides WHERE entity_type = ? AND entity_id = ?`, entityType, id)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, f := range list {
		out[f] = true
	}
	return out, nil
}

// DeleteOverrides removes every override of an entity.
func (s *Store) DeleteOverrides(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM overrides WHERE entity_type = ? AND entity_id = ?`, entityType, id)
	return err
}

// RenderedCovers returns the cover image URL of each rendered album among idList (albums Lidarr or the editor has
// fetched; others have no rendered document yet).
func (s *Store) RenderedCovers(ctx context.Context, idList []string) (map[string]string, error) {
	out := map[string]string{}
	for len(idList) > 0 {
		n := min(len(idList), 400)
		chunk := idList[:n]
		idList = idList[n:]
		args := make([]any, len(chunk))
		ph := make([]string, len(chunk))
		for i, id := range chunk {
			args[i], ph[i] = id, "?"
		}
		rows, err := s.q.QueryContext(ctx, `SELECT r.entity_id, json_extract(i.value, '$.Url')
			FROM rendered r, json_each(r.body, '$.images') i
			WHERE r.entity_type = 'album' AND r.entity_id IN (`+strings.Join(ph, ",")+`)
			  AND json_extract(i.value, '$.CoverType') = 'Cover'`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, u string
			if err := rows.Scan(&id, &u); err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := out[id]; !ok && u != "" {
				out[id] = u
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
