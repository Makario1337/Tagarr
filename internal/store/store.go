// Package store is the repository over Tagarr's SQLite tables.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tagarr/internal/secret"
)

// Entity types used in generic tables.
const (
	Artist = "artist"
	Album  = "album"
)

// DBTX is satisfied by *sql.DB and *sql.Tx.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type Store struct {
	DB  *sql.DB
	Now func() time.Time
	// Secrets encrypts credentials at rest (secret settings and provider credential fields). Nil stores them in
	// plain text (tests).
	Secrets *secret.Box
	q       DBTX
	tx      *sql.Tx
}

func New(db *sql.DB) *Store { return &Store{DB: db, Now: time.Now, q: db} }

func (s *Store) now() int64 { return s.Now().Unix() }

// ---------------------------------------------------------------- settings

func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if SecretSettings[key] && s.Secrets != nil {
		if v, err = s.Secrets.Open(v); err != nil {
			return "", false, fmt.Errorf("setting %s: %w", key, err)
		}
	}
	return v, true, nil
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	if SecretSettings[key] && s.Secrets != nil {
		value = s.Secrets.Seal(value)
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// SettingOr returns the setting or def if unset.
func (s *Store) SettingOr(ctx context.Context, key, def string) string {
	v, ok, err := s.GetSetting(ctx, key)
	if err != nil || !ok {
		return def
	}
	return v
}

// ---------------------------------------------------------------- entities

// Entity is a row of the artists or albums table.
type Entity struct {
	Type            string
	ID              string
	ArtistID        string // albums only
	Origin          string
	ManualSeed      string
	CreatedAt       int64
	UpdatedAt       int64
	LastRefreshedAt int64
	NextRefreshAt   int64
	LastRequestedAt int64
	InLibrary       bool
}

func table(entityType string) string {
	switch entityType {
	case Artist:
		return "artists"
	case Album:
		return "albums"
	}
	panic("store: unknown entity type " + entityType)
}

// GetEntity returns the entity row, or nil if unknown.
func (s *Store) GetEntity(ctx context.Context, entityType, id string) (*Entity, error) {
	e := &Entity{Type: entityType}
	var artistID, seed sql.NullString
	var lr, nr, lq sql.NullInt64
	var inLib int
	q := `SELECT id, origin, manual_seed, created_at, updated_at, last_refreshed_at, next_refresh_at, last_requested_at, in_library, `
	if entityType == Album {
		q += `artist_id FROM albums WHERE id = ?`
	} else {
		q += `NULL FROM artists WHERE id = ?`
	}
	err := s.q.QueryRowContext(ctx, q, id).Scan(&e.ID, &e.Origin, &seed, &e.CreatedAt, &e.UpdatedAt, &lr, &nr, &lq, &inLib, &artistID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.ArtistID, e.ManualSeed = artistID.String, seed.String
	e.LastRefreshedAt, e.NextRefreshAt, e.LastRequestedAt = lr.Int64, nr.Int64, lq.Int64
	e.InLibrary = inLib != 0
	return e, nil
}

// EnsureEntity inserts the entity if missing. For albums, artistID is updated if given.
func (s *Store) EnsureEntity(ctx context.Context, entityType, id, origin, artistID string) error {
	now := s.now()
	if entityType == Album {
		_, err := s.q.ExecContext(ctx, `INSERT INTO albums(id, artist_id, origin, created_at, updated_at) VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET artist_id = COALESCE(NULLIF(excluded.artist_id, ''), albums.artist_id)`,
			id, artistID, origin, now, now)
		return err
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO artists(id, origin, created_at, updated_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`, id, origin, now, now)
	return err
}

// CreateManualEntity inserts a manual entity with its seed.
func (s *Store) CreateManualEntity(ctx context.Context, entityType, id, seed, artistID string) error {
	now := s.now()
	if entityType == Album {
		_, err := s.q.ExecContext(ctx, `INSERT INTO albums(id, artist_id, origin, manual_seed, created_at, updated_at, in_library)
			VALUES(?, ?, 'manual', ?, ?, ?, 0)`, id, artistID, seed, now, now)
		return err
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO artists(id, origin, manual_seed, created_at, updated_at) VALUES(?, 'manual', ?, ?, ?)`,
		id, seed, now, now)
	return err
}

func (s *Store) TouchRequested(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE `+table(entityType)+` SET last_requested_at = ?, in_library = 1 WHERE id = ?`, s.now(), id)
	return err
}

// MarkRefreshed records a successful refresh and schedules the next one.
func (s *Store) MarkRefreshed(ctx context.Context, entityType, id string, next time.Time) error {
	_, err := s.q.ExecContext(ctx, `UPDATE `+table(entityType)+` SET last_refreshed_at = ?, next_refresh_at = ?, updated_at = ? WHERE id = ?`,
		s.now(), next.Unix(), s.now(), id)
	return err
}

func (s *Store) SetNextRefresh(ctx context.Context, entityType, id string, next time.Time) error {
	_, err := s.q.ExecContext(ctx, `UPDATE `+table(entityType)+` SET next_refresh_at = ? WHERE id = ?`, next.Unix(), id)
	return err
}

// DueForRefresh returns IDs of library entities whose next refresh is due (or never scheduled).
func (s *Store) DueForRefresh(ctx context.Context, entityType string, limit int) ([]string, error) {
	return s.strings(ctx, `SELECT id FROM `+table(entityType)+` WHERE in_library = 1 AND origin != 'manual'
		AND (next_refresh_at IS NULL OR next_refresh_at <= ?) ORDER BY COALESCE(next_refresh_at, 0) LIMIT ?`, s.now(), limit)
}

// AlbumsOfArtist lists stored album IDs whose primary artist is artistID.
func (s *Store) AlbumsOfArtist(ctx context.Context, artistID string) ([]string, error) {
	return s.strings(ctx, `SELECT id FROM albums WHERE artist_id = ? ORDER BY id`, artistID)
}

// ManualAlbumsOfArtist lists manual album IDs attached to artistID.
func (s *Store) ManualAlbumsOfArtist(ctx context.Context, artistID string) ([]string, error) {
	return s.strings(ctx, `SELECT id FROM albums WHERE artist_id = ? AND origin = 'manual' ORDER BY created_at`, artistID)
}

// DeleteEntity removes an entity and everything attached to it.
func (s *Store) DeleteEntity(ctx context.Context, entityType, id string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM ` + table(entityType) + ` WHERE id = ?`,
			`DELETE FROM source_links WHERE entity_type = '` + entityType + `' AND entity_id = ?`,
			`DELETE FROM source_records WHERE entity_type = '` + entityType + `' AND entity_id = ?`,
			`DELETE FROM rendered WHERE entity_type = '` + entityType + `' AND entity_id = ?`,
			`DELETE FROM match_decisions WHERE entity_type = '` + entityType + `' AND entity_id = ?`,
			`DELETE FROM match_attempts WHERE entity_type = '` + entityType + `' AND entity_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
		if entityType == Album {
			if _, err := tx.ExecContext(ctx, `DELETE FROM album_recordings WHERE album_id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---------------------------------------------------------------- links & aliases

// Link associates a provider ID with an entity. Re-linking a provider ID moves it.
func (s *Store) Link(ctx context.Context, entityType, entityID, provider, providerID string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO source_links(entity_type, entity_id, provider, provider_id, created_at)
		VALUES(?, ?, ?, ?, ?) ON CONFLICT(entity_type, provider, provider_id) DO UPDATE SET entity_id = excluded.entity_id`,
		entityType, entityID, provider, providerID, s.now())
	return err
}

func (s *Store) Unlink(ctx context.Context, entityType, entityID, provider string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM source_links WHERE entity_type = ? AND entity_id = ? AND provider = ?`,
		entityType, entityID, provider)
	return err
}

// LinkedEntity returns the entity a provider ID is linked to, or "".
func (s *Store) LinkedEntity(ctx context.Context, entityType, provider, providerID string) (string, error) {
	var id string
	err := s.q.QueryRowContext(ctx, `SELECT entity_id FROM source_links WHERE entity_type = ? AND provider = ? AND provider_id = ?`,
		entityType, provider, providerID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Links returns provider → provider ID for an entity.
func (s *Store) Links(ctx context.Context, entityType, entityID string) (map[string]string, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT provider, provider_id FROM source_links WHERE entity_type = ? AND entity_id = ?`,
		entityType, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, pid string
		if err := rows.Scan(&p, &pid); err != nil {
			return nil, err
		}
		out[p] = pid
	}
	return out, rows.Err()
}

// AddAlias records that oldID now lives at newID. Existing aliases pointing at oldID are re-pointed.
func (s *Store) AddAlias(ctx context.Context, entityType, oldID, newID, reason string) error {
	if oldID == newID {
		return nil
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE id_aliases SET new_id = ? WHERE entity_type = ? AND new_id = ?`, newID, entityType, oldID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO id_aliases(entity_type, old_id, new_id, reason, created_at) VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(entity_type, old_id) DO UPDATE SET new_id = excluded.new_id, reason = excluded.reason`,
			entityType, oldID, newID, reason, s.now())
		return err
	})
}

// ResolveAlias returns the current ID for an old ID, or "".
func (s *Store) ResolveAlias(ctx context.Context, entityType, id string) (string, error) {
	var n string
	err := s.q.QueryRowContext(ctx, `SELECT new_id FROM id_aliases WHERE entity_type = ? AND old_id = ?`, entityType, id).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return n, err
}

// OldIDs returns all old IDs that redirect to id.
func (s *Store) OldIDs(ctx context.Context, entityType, id string) ([]string, error) {
	return s.strings(ctx, `SELECT old_id FROM id_aliases WHERE entity_type = ? AND new_id = ? ORDER BY created_at, old_id`, entityType, id)
}

// ---------------------------------------------------------------- source records

type SourceRecord struct {
	EntityType string
	EntityID   string
	Provider   string
	ProviderID string
	Payload    json.RawMessage
	FetchedAt  int64
}

// SaveSourceRecord stores a provider's normalized data for an entity (replacing the previous one).
func (s *Store) SaveSourceRecord(ctx context.Context, entityType, entityID, provider, providerID string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `INSERT INTO source_records(entity_type, entity_id, provider, provider_id, payload, fetched_at)
		VALUES(?, ?, ?, ?, ?, ?) ON CONFLICT(entity_type, entity_id, provider) DO UPDATE SET
		provider_id = excluded.provider_id, payload = excluded.payload, fetched_at = excluded.fetched_at`,
		entityType, entityID, provider, providerID, string(b), s.now())
	return err
}

func (s *Store) SourceRecords(ctx context.Context, entityType, entityID string) ([]SourceRecord, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT provider, provider_id, payload, fetched_at FROM source_records
		WHERE entity_type = ? AND entity_id = ?`, entityType, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SourceRecord
	for rows.Next() {
		r := SourceRecord{EntityType: entityType, EntityID: entityID}
		var p string
		if err := rows.Scan(&r.Provider, &r.ProviderID, &p, &r.FetchedAt); err != nil {
			return nil, err
		}
		r.Payload = json.RawMessage(p)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteSourceRecord(ctx context.Context, entityType, entityID, provider string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM source_records WHERE entity_type = ? AND entity_id = ? AND provider = ?`,
		entityType, entityID, provider)
	return err
}

// MoveEntityData re-keys source records and links from oldID to newID (used when linking to an MBID).
func (s *Store) MoveEntityData(ctx context.Context, tx *sql.Tx, entityType, oldID, newID string) error {
	for _, q := range []string{
		`UPDATE OR REPLACE source_records SET entity_id = ? WHERE entity_type = ? AND entity_id = ?`,
		`UPDATE OR REPLACE source_links SET entity_id = ? WHERE entity_type = ? AND entity_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, newID, entityType, oldID); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- not found

func (s *Store) MarkNotFound(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO not_found(entity_type, id, checked_at) VALUES(?, ?, ?)
		ON CONFLICT(entity_type, id) DO UPDATE SET checked_at = excluded.checked_at`, entityType, id, s.now())
	return err
}

// NotFoundSince returns when upstream last said id doesn't exist (0 if never).
func (s *Store) NotFoundSince(ctx context.Context, entityType, id string) (int64, error) {
	var t int64
	err := s.q.QueryRowContext(ctx, `SELECT checked_at FROM not_found WHERE entity_type = ? AND id = ?`, entityType, id).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return t, err
}

func (s *Store) ClearNotFound(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM not_found WHERE entity_type = ? AND id = ?`, entityType, id)
	return err
}

// ---------------------------------------------------------------- rendered output

type Rendered struct {
	Body      []byte
	Hash      string
	ChangedAt int64
}

// SaveRendered stores what Lidarr will be served. changed_at only moves if the content changed.
func (s *Store) SaveRendered(ctx context.Context, entityType, id string, body []byte) (changed bool, err error) {
	sum := sha256.Sum256(body)
	h := hex.EncodeToString(sum[:])
	now := s.now()
	var old string
	err = s.q.QueryRowContext(ctx, `SELECT hash FROM rendered WHERE entity_type = ? AND entity_id = ?`, entityType, id).Scan(&old)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if old == h {
		_, err = s.q.ExecContext(ctx, `UPDATE rendered SET rendered_at = ? WHERE entity_type = ? AND entity_id = ?`, now, entityType, id)
		return false, err
	}
	_, err = s.q.ExecContext(ctx, `INSERT INTO rendered(entity_type, entity_id, body, hash, changed_at, rendered_at)
		VALUES(?, ?, ?, ?, ?, ?) ON CONFLICT(entity_type, entity_id) DO UPDATE SET
		body = excluded.body, hash = excluded.hash, changed_at = excluded.changed_at, rendered_at = excluded.rendered_at`,
		entityType, id, body, h, now, now)
	return true, err
}

// GetRendered returns the served body, or nil.
func (s *Store) GetRendered(ctx context.Context, entityType, id string) (*Rendered, error) {
	r := &Rendered{}
	err := s.q.QueryRowContext(ctx, `SELECT body, hash, changed_at FROM rendered WHERE entity_type = ? AND entity_id = ?`,
		entityType, id).Scan(&r.Body, &r.Hash, &r.ChangedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *Store) DeleteRendered(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM rendered WHERE entity_type = ? AND entity_id = ?`, entityType, id)
	return err
}

// ChangedSince lists library entities whose served output changed at or after since.
func (s *Store) ChangedSince(ctx context.Context, entityType string, since int64) ([]string, error) {
	return s.strings(ctx, `SELECT r.entity_id FROM rendered r JOIN `+table(entityType)+` e ON e.id = r.entity_id
		WHERE r.entity_type = ? AND r.changed_at >= ? AND e.in_library = 1 ORDER BY r.changed_at`, entityType, since)
}

// ---------------------------------------------------------------- fingerprint index

func (s *Store) IndexAlbumRecordings(ctx context.Context, albumID string, recordingIDs []string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM album_recordings WHERE album_id = ?`, albumID); err != nil {
			return err
		}
		for _, r := range recordingIDs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO album_recordings(recording_id, album_id) VALUES(?, ?)`, r, albumID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) AlbumsForRecordings(ctx context.Context, recordingIDs []string) ([]string, error) {
	if len(recordingIDs) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(recordingIDs)), ",")
	args := make([]any, len(recordingIDs))
	for i, r := range recordingIDs {
		args[i] = r
	}
	return s.strings(ctx, `SELECT album_id FROM album_recordings WHERE recording_id IN (`+ph+`)
		GROUP BY album_id ORDER BY COUNT(*) DESC, album_id`, args...)
}

// ---------------------------------------------------------------- search cache

func (s *Store) GetSearchCache(ctx context.Context, provider, kind, query string, out any) (bool, error) {
	var p string
	err := s.q.QueryRowContext(ctx, `SELECT payload FROM search_cache WHERE provider = ? AND kind = ? AND query = ? AND expires_at > ?`,
		provider, kind, query, s.now()).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(p), out)
}

func (s *Store) PutSearchCache(ctx context.Context, provider, kind, query string, v any, ttl time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `INSERT INTO search_cache(provider, kind, query, payload, expires_at) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(provider, kind, query) DO UPDATE SET payload = excluded.payload, expires_at = excluded.expires_at`,
		provider, kind, query, string(b), s.Now().Add(ttl).Unix())
	return err
}

func (s *Store) PruneSearchCache(ctx context.Context) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM search_cache WHERE expires_at <= ?`, s.now())
	return err
}

func (s *Store) ClearSearchCache(ctx context.Context) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM search_cache`)
	return err
}

// ---------------------------------------------------------------- request log

type RequestLogEntry struct {
	TS         int64
	Method     string
	Path       string
	Status     int
	DurationMs int64
	Client     string
	Detail     string
}

func (s *Store) LogRequest(ctx context.Context, e RequestLogEntry) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO request_log(ts, method, path, status, duration_ms, client, detail) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		e.TS, e.Method, e.Path, e.Status, e.DurationMs, e.Client, e.Detail)
	return err
}

func (s *Store) PruneRequestLog(ctx context.Context, keep int) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM request_log WHERE id <= (SELECT COALESCE(MAX(id), 0) - ? FROM request_log)`, keep)
	return err
}

func (s *Store) RecentRequests(ctx context.Context, limit int) ([]RequestLogEntry, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT ts, method, path, status, duration_ms, client, detail FROM request_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RequestLogEntry
	for rows.Next() {
		var e RequestLogEntry
		if err := rows.Scan(&e.TS, &e.Method, &e.Path, &e.Status, &e.DurationMs, &e.Client, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- stats & helpers

type Stats struct {
	Artists, LibraryArtists, ManualArtists int
	Albums, LibraryAlbums, ManualAlbums    int
	SourceRecords, SearchCacheEntries      int
	Requests24h                            int
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	qs := []struct {
		q   string
		dst *int
	}{
		{`SELECT COUNT(*) FROM artists`, &st.Artists},
		{`SELECT COUNT(*) FROM artists WHERE in_library = 1`, &st.LibraryArtists},
		{`SELECT COUNT(*) FROM artists WHERE origin = 'manual'`, &st.ManualArtists},
		{`SELECT COUNT(*) FROM albums`, &st.Albums},
		{`SELECT COUNT(*) FROM albums WHERE in_library = 1`, &st.LibraryAlbums},
		{`SELECT COUNT(*) FROM albums WHERE origin = 'manual'`, &st.ManualAlbums},
		{`SELECT COUNT(*) FROM source_records`, &st.SourceRecords},
		{`SELECT COUNT(*) FROM search_cache`, &st.SearchCacheEntries},
	}
	for _, q := range qs {
		if err := s.q.QueryRowContext(ctx, q.q).Scan(q.dst); err != nil {
			return st, err
		}
	}
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM request_log WHERE ts >= ?`, s.now()-86400).Scan(&st.Requests24h)
	return st, err
}

// Tx runs fn in a transaction (or inside the current one if s is already transactional).
func (s *Store) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.tx != nil {
		return fn(s.tx)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// WithTx runs fn with a Store bound to one transaction.
func (s *Store) WithTx(ctx context.Context, fn func(st *Store) error) error {
	if s.tx != nil {
		return fn(s)
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		return fn(&Store{DB: s.DB, Now: s.Now, Secrets: s.Secrets, q: tx, tx: tx})
	})
}

func (s *Store) strings(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AllEntityIDs returns every artist/album ID with its origin, for the startup ID check.
func (s *Store) AllEntityIDs(ctx context.Context, entityType string) (map[string]string, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT id, origin FROM `+table(entityType))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, origin string
		if err := rows.Scan(&id, &origin); err != nil {
			return nil, err
		}
		out[id] = origin
	}
	return out, rows.Err()
}

// ErrNotFound is returned when an entity is unknown.
var ErrNotFound = fmt.Errorf("not found")

// ---------------------------------------------------------------- overrides

// Overrides returns field → JSON value for an entity.
func (s *Store) Overrides(ctx context.Context, entityType, id string) (map[string]json.RawMessage, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT field, value FROM overrides WHERE entity_type = ? AND entity_id = ?`, entityType, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var f, v string
		if err := rows.Scan(&f, &v); err != nil {
			return nil, err
		}
		out[f] = json.RawMessage(v)
	}
	return out, rows.Err()
}

// OverridesMany returns overrides for several entities, keyed by entity ID (entities without overrides omitted).
func (s *Store) OverridesMany(ctx context.Context, entityType string, idList []string) (map[string]map[string]json.RawMessage, error) {
	out := map[string]map[string]json.RawMessage{}
	for start := 0; start < len(idList); start += 500 {
		end := min(start+500, len(idList))
		chunk := idList[start:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := []any{entityType}
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := s.q.QueryContext(ctx, `SELECT entity_id, field, value FROM overrides WHERE entity_type = ? AND entity_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, f, v string
			if err := rows.Scan(&id, &f, &v); err != nil {
				rows.Close()
				return nil, err
			}
			if out[id] == nil {
				out[id] = map[string]json.RawMessage{}
			}
			out[id][f] = json.RawMessage(v)
		}
		rows.Close()
	}
	return out, nil
}

// SetOverride stores an override (value must be valid JSON).
func (s *Store) SetOverride(ctx context.Context, entityType, id, field string, value json.RawMessage) error {
	if !json.Valid(value) {
		return fmt.Errorf("override %s: invalid JSON", field)
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO overrides(entity_type, entity_id, field, value, updated_at) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(entity_type, entity_id, field) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		entityType, id, field, string(value), s.now())
	return err
}

// DeleteOverride removes an override ("reset to upstream").
func (s *Store) DeleteOverride(ctx context.Context, entityType, id, field string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM overrides WHERE entity_type = ? AND entity_id = ? AND field = ?`, entityType, id, field)
	return err
}

// AliasesSince returns old IDs redirected since `since` (Lidarr still knows them by the old ID).
func (s *Store) AliasesSince(ctx context.Context, entityType string, since int64) ([]string, error) {
	return s.strings(ctx, `SELECT old_id FROM id_aliases WHERE entity_type = ? AND created_at >= ? ORDER BY created_at`, entityType, since)
}
