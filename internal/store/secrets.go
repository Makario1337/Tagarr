package store

import (
	"context"
	"errors"
	"fmt"

	"tagarr/internal/secret"
)

// SecretSettings are the settings keys stored encrypted.
var SecretSettings = map[string]bool{
	"metadata_api_key": true,
	"lidarr_api_key":   true,
}

// SecretProviderFields are the provider settings fields stored encrypted.
var SecretProviderFields = map[string]bool{
	"api_key":       true,
	"client_secret": true,
	"token":         true,
}

// keyCheck holds a sealed known value: it tells a wrong TAGARR_SECRET_KEY apart from a first start.
const keyCheck = "secret_key_check"

const keyCheckPlain = "tagarr"

// ErrWrongSecretKey: the database was encrypted with another key.
var ErrWrongSecretKey = errors.New("TAGARR_SECRET_KEY is not the key this database was encrypted with: set the old key again, " +
	"or start once with TAGARR_RESET_SECRETS=true to delete the stored credentials (Lidarr connection, provider " +
	"credentials, metadata API key) and enter them again")

// InitSecrets checks s.Secrets against the database and encrypts credentials still stored in plain text (from
// versions before encryption). With reset, credentials encrypted with another key are deleted instead of refused.
func (s *Store) InitSecrets(ctx context.Context, reset bool) error {
	if s.Secrets == nil {
		return errors.New("no secret key")
	}
	return s.WithTx(ctx, func(t *Store) error {
		var check string
		err := t.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, keyCheck).Scan(&check)
		known := err == nil
		if known {
			if v, err := t.Secrets.Open(check); err != nil || v != keyCheckPlain {
				if !reset {
					return ErrWrongSecretKey
				}
				if err := t.forgetSecrets(ctx); err != nil {
					return err
				}
			}
		}
		if _, err := t.q.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES(?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, keyCheck, t.Secrets.Seal(keyCheckPlain)); err != nil {
			return err
		}
		// Encrypt plain-text values. Reading through the store returns them unchanged; writing seals them.
		for k := range SecretSettings {
			var raw string
			err := t.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, k).Scan(&raw)
			if err != nil || secret.IsSealed(raw) {
				continue
			}
			if err := t.SetSetting(ctx, k, raw); err != nil {
				return err
			}
		}
		cfgs, err := t.ProviderConfigs(ctx)
		if err != nil {
			return err
		}
		for _, c := range cfgs {
			if err := t.SaveProviderConfig(ctx, c); err != nil {
				return err
			}
		}
		return nil
	})
}

// forgetSecrets deletes every encrypted value (they can't be read with the current key).
func (s *Store) forgetSecrets(ctx context.Context) error {
	for k := range SecretSettings {
		if _, err := s.q.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k); err != nil {
			return err
		}
	}
	rows, err := s.q.QueryContext(ctx, `SELECT name, settings FROM providers`)
	if err != nil {
		return err
	}
	type row struct{ name, raw string }
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.name, &r.raw); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	for _, r := range all {
		m := map[string]string{}
		if err := jsonUnmarshal([]byte(r.raw), &m); err != nil {
			return fmt.Errorf("provider %s: %w", r.name, err)
		}
		for k, v := range m {
			if SecretProviderFields[k] && secret.IsSealed(v) {
				delete(m, k)
			}
		}
		b, err := jsonMarshal(m)
		if err != nil {
			return err
		}
		if _, err := s.q.ExecContext(ctx, `UPDATE providers SET settings = ? WHERE name = ?`, string(b), r.name); err != nil {
			return err
		}
	}
	return nil
}
