package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrExists is returned when creating the first user although one exists already.
var ErrExists = errors.New("already exists")

type User struct {
	ID           int64
	Username     string
	PasswordHash string
}

func (s *Store) UserCount(ctx context.Context) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// CreateFirstUser creates the admin only if no user exists yet (race-safe: one immediate transaction).
func (s *Store) CreateFirstUser(ctx context.Context, username, hash string) (int64, error) {
	var id int64
	err := s.WithTx(ctx, func(st *Store) error {
		n, err := st.UserCount(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrExists
		}
		res, err := st.q.ExecContext(ctx, `INSERT INTO users(username, password_hash, created_at, updated_at) VALUES(?, ?, ?, ?)`,
			username, hash, st.now(), st.now())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

func (s *Store) userBy(ctx context.Context, where string, arg any) (*User, error) {
	var u User
	err := s.q.QueryRowContext(ctx, `SELECT id, username, password_hash FROM users WHERE `+where, arg).Scan(&u.ID, &u.Username, &u.PasswordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &u, err
}

// UserByName returns nil when there is no such user.
func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	return s.userBy(ctx, `username = ?`, name)
}

func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return s.userBy(ctx, `id = ?`, id)
}

func (s *Store) UpdateUser(ctx context.Context, id int64, username, hash string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE users SET username = ?, password_hash = ?, updated_at = ? WHERE id = ?`, username, hash, s.now(), id)
	return err
}

// DeleteAllUsers removes every account and session (CLI recovery: first-run setup appears again).
func (s *Store) DeleteAllUsers(ctx context.Context) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM users`) // sessions cascade
	return err
}

type Session struct {
	TokenHash  string
	UserID     int64
	CSRF       string
	ExpiresAt  int64
	LastSeenAt int64
}

func (s *Store) CreateSession(ctx context.Context, sess Session, client string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO sessions(token_hash, user_id, csrf_token, created_at, expires_at, last_seen_at, client)
		VALUES(?, ?, ?, ?, ?, ?, ?)`, sess.TokenHash, sess.UserID, sess.CSRF, s.now(), sess.ExpiresAt, s.now(), client)
	return err
}

// GetSession returns nil for unknown or expired sessions.
func (s *Store) GetSession(ctx context.Context, tokenHash string) (*Session, error) {
	var x Session
	err := s.q.QueryRowContext(ctx, `SELECT token_hash, user_id, csrf_token, expires_at, last_seen_at FROM sessions
		WHERE token_hash = ? AND expires_at > ?`, tokenHash, s.now()).Scan(&x.TokenHash, &x.UserID, &x.CSRF, &x.ExpiresAt, &x.LastSeenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &x, err
}

func (s *Store) TouchSession(ctx context.Context, tokenHash string, expiresAt int64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ?, expires_at = ? WHERE token_hash = ?`, s.now(), expiresAt, tokenHash)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteOtherSessions logs a user out everywhere except the given session (after a password change).
func (s *Store) DeleteOtherSessions(ctx context.Context, userID int64, keepTokenHash string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`, userID, keepTokenHash)
	return err
}

func (s *Store) PruneSessions(ctx context.Context) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, s.now())
	return err
}

// ---------------------------------------------------------------- providers

type ProviderConfig struct {
	Name        string
	Enabled     bool
	Priority    int
	RateLimitMs int
	CacheTTLSec int
	Settings    map[string]string
}

func (s *Store) ProviderConfigs(ctx context.Context) ([]ProviderConfig, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT name, enabled, priority, rate_limit_ms, cache_ttl_seconds, settings FROM providers ORDER BY priority, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProviderConfig
	for rows.Next() {
		var c ProviderConfig
		var raw string
		if err := rows.Scan(&c.Name, &c.Enabled, &c.Priority, &c.RateLimitMs, &c.CacheTTLSec, &raw); err != nil {
			return nil, err
		}
		c.Settings = map[string]string{}
		if err := jsonUnmarshal([]byte(raw), &c.Settings); err != nil {
			return nil, err
		}
		if s.Secrets != nil {
			for k, v := range c.Settings {
				if SecretProviderFields[k] {
					if c.Settings[k], err = s.Secrets.Open(v); err != nil {
						return nil, fmt.Errorf("provider %s, %s: %w", c.Name, k, err)
					}
				}
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) SaveProviderConfig(ctx context.Context, c ProviderConfig) error {
	stored := map[string]string{}
	for k, v := range c.Settings {
		if SecretProviderFields[k] && s.Secrets != nil {
			v = s.Secrets.Seal(v)
		}
		stored[k] = v
	}
	raw, err := jsonMarshal(stored)
	if err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `INSERT INTO providers(name, enabled, priority, rate_limit_ms, cache_ttl_seconds, settings, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET enabled = excluded.enabled, priority = excluded.priority, rate_limit_ms = excluded.rate_limit_ms,
			cache_ttl_seconds = excluded.cache_ttl_seconds, settings = excluded.settings, updated_at = excluded.updated_at`,
		c.Name, c.Enabled, c.Priority, c.RateLimitMs, c.CacheTTLSec, string(raw), s.now())
	return err
}

// ClearNotFound forgets every remembered upstream 404 (part of "clear caches").
func (s *Store) ClearAllNotFound(ctx context.Context) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM not_found`)
	return err
}

func jsonMarshal(v any) ([]byte, error)   { return json.Marshal(v) }
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
