package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"tagarr/internal/db"
	"tagarr/internal/secret"
	"tagarr/internal/store"
)

func TestSecretsAtRest(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "t.db")
	d, err := db.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// A database from before encryption: plain-text credentials.
	plain := store.New(d)
	if err := plain.SetSetting(ctx, "lidarr_api_key", "lidarr-secret"); err != nil {
		t.Fatal(err)
	}
	if err := plain.SetSetting(ctx, "lidarr_url", "http://lidarr:8686"); err != nil {
		t.Fatal(err)
	}
	if err := plain.SaveProviderConfig(ctx, store.ProviderConfig{Name: "discogs", Settings: map[string]string{
		"token": "discogs-token", "base_url": "https://api.discogs.com"}}); err != nil {
		t.Fatal(err)
	}

	open := func(key string, reset bool) (*store.Store, error) {
		box, err := secret.New(key)
		if err != nil {
			t.Fatal(err)
		}
		st := store.New(d)
		st.Secrets = box
		return st, st.InitSecrets(ctx, reset)
	}
	raw := func(q string) string {
		var v string
		if err := d.QueryRowContext(ctx, q).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	keyA, keyB := secret.GenerateKey(), secret.GenerateKey()
	st, err := open(keyA, false)
	if err != nil {
		t.Fatal(err)
	}
	// Encrypted on disk, readable through the store; other settings untouched.
	if v := raw(`SELECT value FROM settings WHERE key = 'lidarr_api_key'`); !secret.IsSealed(v) {
		t.Fatalf("lidarr key stored as %q", v)
	}
	if v := raw(`SELECT value FROM settings WHERE key = 'lidarr_url'`); v != "http://lidarr:8686" {
		t.Fatalf("lidarr url stored as %q", v)
	}
	if p := raw(`SELECT settings FROM providers WHERE name = 'discogs'`); strings.Contains(p, "discogs-token") || !strings.Contains(p, "api.discogs.com") {
		t.Fatalf("provider settings stored as %s", p)
	}
	if v := st.SettingOr(ctx, "lidarr_api_key", ""); v != "lidarr-secret" {
		t.Fatalf("read back %q", v)
	}
	cfgs, err := st.ProviderConfigs(ctx)
	if err != nil || len(cfgs) != 1 || cfgs[0].Settings["token"] != "discogs-token" {
		t.Fatalf("provider configs: %+v %v", cfgs, err)
	}
	// Restart with the same key: fine.
	if _, err := open(keyA, false); err != nil {
		t.Fatal(err)
	}
	// Another key is refused, and nothing changes ...
	if _, err := open(keyB, false); !errors.Is(err, store.ErrWrongSecretKey) {
		t.Fatalf("wrong key: %v", err)
	}
	if st.SettingOr(ctx, "lidarr_api_key", "") != "lidarr-secret" {
		t.Fatal("a refused key changed the data")
	}
	// ... unless reset: the credentials are gone, the rest stays.
	st, err = open(keyB, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.GetSetting(ctx, "lidarr_api_key"); ok {
		t.Fatal("old credential kept after reset")
	}
	if st.SettingOr(ctx, "lidarr_url", "") != "http://lidarr:8686" {
		t.Fatal("reset deleted a non-secret setting")
	}
	cfgs, _ = st.ProviderConfigs(ctx)
	if _, ok := cfgs[0].Settings["token"]; ok || cfgs[0].Settings["base_url"] == "" {
		t.Fatalf("provider settings after reset: %+v", cfgs[0].Settings)
	}
	if _, err := open(keyB, false); err != nil {
		t.Fatalf("new key after reset: %v", err)
	}
}

func TestSecretKeyRules(t *testing.T) {
	if _, err := secret.New("short"); err == nil {
		t.Fatal("short key accepted")
	}
	b, _ := secret.New(secret.GenerateKey())
	s1, s2 := b.Seal("x"), b.Seal("x")
	if s1 == s2 || !secret.IsSealed(s1) {
		t.Fatal("seal must be randomized")
	}
	if v, err := b.Open(s1); err != nil || v != "x" {
		t.Fatal("round trip")
	}
	if b.Seal("") != "" {
		t.Fatal("empty must stay empty")
	}
	if _, err := b.Open(s1[:len(s1)-2] + "AA"); err == nil {
		t.Fatal("tampered value accepted")
	}
}
