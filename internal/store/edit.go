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
		a.last_refreshed_at, r.changed_at `+where+`
		ORDER BY a.in_library DESC, lower(json_extract(r.body, '$.artistname')) LIMIT ? OFFSET ?`, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []ArtistRow
	for rows.Next() {
		var a ArtistRow
		var lr sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Name, &a.Disambiguation, &a.Origin, &a.InLibrary, &a.Albums, &a.Overrides, &lr, &a.ChangedAt); err != nil {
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
