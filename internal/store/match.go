package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// LinkInfo is one provider link of an entity, with how it was made.
type LinkInfo struct {
	Provider   string
	ProviderID string
	Method     string // see migration 004
	Score      float64
	CreatedAt  int64
}

// LinkDetails lists an entity's links.
func (s *Store) LinkDetails(ctx context.Context, entityType, entityID string) ([]LinkInfo, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT provider, provider_id, method, score, created_at FROM source_links
		WHERE entity_type = ? AND entity_id = ? ORDER BY provider, created_at`, entityType, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LinkInfo
	for rows.Next() {
		var l LinkInfo
		if err := rows.Scan(&l.Provider, &l.ProviderID, &l.Method, &l.Score, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LinkOf returns the link holding a provider ID (nil if none).
func (s *Store) LinkOf(ctx context.Context, entityType, provider, providerID string) (entityID string, l *LinkInfo, err error) {
	l = &LinkInfo{Provider: provider, ProviderID: providerID}
	err = s.q.QueryRowContext(ctx, `SELECT entity_id, method, score, created_at FROM source_links
		WHERE entity_type = ? AND provider = ? AND provider_id = ?`, entityType, provider, providerID).
		Scan(&entityID, &l.Method, &l.Score, &l.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	return entityID, l, err
}

// SetMatchLink makes providerID the entity's only link to provider (one link per entity and secondary provider),
// recording how it was matched. A link the provider ID had to another entity moves.
func (s *Store) SetMatchLink(ctx context.Context, entityType, entityID, provider, providerID, method string, score float64) error {
	if _, err := s.q.ExecContext(ctx, `DELETE FROM source_links WHERE entity_type = ? AND entity_id = ? AND provider = ?
		AND provider_id <> ?`, entityType, entityID, provider, providerID); err != nil {
		return err
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO source_links(entity_type, entity_id, provider, provider_id, created_at, method, score)
		VALUES(?, ?, ?, ?, ?, ?, ?) ON CONFLICT(entity_type, provider, provider_id) DO UPDATE SET
		entity_id = excluded.entity_id, method = excluded.method, score = excluded.score,
		created_at = CASE WHEN source_links.entity_id = excluded.entity_id THEN source_links.created_at ELSE excluded.created_at END`,
		entityType, entityID, provider, providerID, s.now(), method, score)
	return err
}

// Decision is a user's matching choice.
type Decision struct {
	EntityID   string
	ProviderID string
	Decision   string // link | reject
}

const (
	DecisionLink   = "link"
	DecisionReject = "reject"
)

// Decisions lists the matching choices for one entity type and provider ("" entityID = all entities).
func (s *Store) Decisions(ctx context.Context, entityType, entityID, provider string) ([]Decision, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT entity_id, provider_id, decision FROM match_decisions
		WHERE entity_type = ? AND provider = ? AND (? = '' OR entity_id = ?) ORDER BY created_at`,
		entityType, provider, entityID, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.EntityID, &d.ProviderID, &d.Decision); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetDecision records a choice. A link decision replaces the entity's other link decisions for the provider.
func (s *Store) SetDecision(ctx context.Context, entityType, entityID, provider, providerID, decision string) error {
	if decision == DecisionLink {
		if _, err := s.q.ExecContext(ctx, `DELETE FROM match_decisions WHERE entity_type = ? AND entity_id = ?
			AND provider = ? AND decision = 'link'`, entityType, entityID, provider); err != nil {
			return err
		}
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO match_decisions(entity_type, entity_id, provider, provider_id, decision, created_at)
		VALUES(?, ?, ?, ?, ?, ?) ON CONFLICT(entity_type, entity_id, provider, provider_id) DO UPDATE SET
		decision = excluded.decision, created_at = excluded.created_at`,
		entityType, entityID, provider, providerID, decision, s.now())
	return err
}

// ClearDecisions forgets the choices for an entity and provider.
func (s *Store) ClearDecisions(ctx context.Context, entityType, entityID, provider string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM match_decisions WHERE entity_type = ? AND entity_id = ? AND provider = ?`,
		entityType, entityID, provider)
	return err
}

// MatchAttempt returns when matching an entity on a provider was last tried (0 = never) and what came of it.
func (s *Store) MatchAttempt(ctx context.Context, entityType, entityID, provider string) (int64, string, error) {
	var at int64
	var res string
	err := s.q.QueryRowContext(ctx, `SELECT checked_at, result FROM match_attempts WHERE entity_type = ? AND entity_id = ?
		AND provider = ?`, entityType, entityID, provider).Scan(&at, &res)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return at, res, err
}

// SetMatchAttempt records a match attempt.
func (s *Store) SetMatchAttempt(ctx context.Context, entityType, entityID, provider, result string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO match_attempts(entity_type, entity_id, provider, checked_at, result)
		VALUES(?, ?, ?, ?, ?) ON CONFLICT(entity_type, entity_id, provider) DO UPDATE SET
		checked_at = excluded.checked_at, result = excluded.result`, entityType, entityID, provider, s.now(), result)
	return err
}

// ClearMatchAttempts forgets the attempts for an entity (all providers when provider is "").
func (s *Store) ClearMatchAttempts(ctx context.Context, entityType, entityID, provider string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM match_attempts WHERE entity_type = ? AND entity_id = ? AND (? = '' OR provider = ?)`,
		entityType, entityID, provider, provider)
	return err
}

// MatchedLinks returns the matched (not origin) links of the given entities.
func (s *Store) MatchedLinks(ctx context.Context, entityType string, idList []string) (map[string][]LinkInfo, error) {
	out := map[string][]LinkInfo{}
	for len(idList) > 0 {
		n := min(len(idList), 400)
		chunk := idList[:n]
		idList = idList[n:]
		args := []any{entityType}
		ph := make([]string, len(chunk))
		for i, id := range chunk {
			args = append(args, id)
			ph[i] = "?"
		}
		rows, err := s.q.QueryContext(ctx, `SELECT entity_id, provider, provider_id, method, score, created_at FROM source_links
			WHERE entity_type = ? AND method <> '' AND entity_id IN (`+strings.Join(ph, ",")+`) ORDER BY provider`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var l LinkInfo
			if err := rows.Scan(&id, &l.Provider, &l.ProviderID, &l.Method, &l.Score, &l.CreatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = append(out[id], l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Aliased returns which of the IDs are aliases (old ID → the ID it lives at now).
func (s *Store) Aliased(ctx context.Context, entityType string, idList []string) (map[string]string, error) {
	out := map[string]string{}
	for len(idList) > 0 {
		n := min(len(idList), 400)
		chunk := idList[:n]
		idList = idList[n:]
		args := []any{entityType}
		ph := make([]string, len(chunk))
		for i, id := range chunk {
			args = append(args, id)
			ph[i] = "?"
		}
		rows, err := s.q.QueryContext(ctx, `SELECT old_id, new_id FROM id_aliases WHERE entity_type = ? AND old_id IN (`+
			strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var o, n string
			if err := rows.Scan(&o, &n); err != nil {
				rows.Close()
				return nil, err
			}
			out[o] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
