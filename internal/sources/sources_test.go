package sources

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"tagarr/internal/db"
	"tagarr/internal/providers"
	"tagarr/internal/store"
)

func TestEffectiveRateClampsOfficialMusicBrainz(t *testing.T) {
	for _, c := range []struct {
		base string
		ms   int
		want time.Duration
	}{
		{"", 0, time.Second},
		{"https://musicbrainz.org/ws/2", 200, time.Second},
		{"https://beta.musicbrainz.org/ws/2", 1500, 1500 * time.Millisecond},
		{"http://mirror.lan:5000/ws/2", 0, 0},
	} {
		got := EffectiveRate(store.ProviderConfig{Name: "musicbrainz", RateLimitMs: c.ms, Settings: map[string]string{"base_url": c.base}})
		if got != c.want {
			t.Errorf("%q %d ms: got %v want %v", c.base, c.ms, got, c.want)
		}
	}
	if got := EffectiveRate(store.ProviderConfig{Name: "deezer", RateLimitMs: 0}); got != 0 {
		t.Errorf("deezer: %v", got)
	}
}

func TestInitSeedsAndKeepsSettings(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st := store.New(d)
	reg := providers.NewRegistry()
	m := NewManager(st, reg, nil, "test")
	if err := m.Init(ctx, Seed{MBURL: "http://mirror:5000/ws/2", MBContact: "me@example.com", MBRateMs: -1}); err != nil {
		t.Fatal(err)
	}
	mb, _ := m.Config("musicbrainz")
	if mb.RateLimitMs != 0 || mb.Settings["contact"] != "me@example.com" || !mb.Enabled || mb.Priority != 0 {
		t.Fatalf("seeded musicbrainz: %+v", mb)
	}
	if len(m.Configs()) != len(Definitions) || len(reg.Enabled()) != 1 {
		t.Fatalf("%d configs, %d enabled", len(m.Configs()), len(reg.Enabled()))
	}
	// Later starts don't overwrite UI changes with env seeds.
	mb.Settings["contact"] = "ui@example.com"
	if err := m.Save(ctx, mb); err != nil {
		t.Fatal(err)
	}
	m2 := NewManager(st, providers.NewRegistry(), nil, "test")
	if err := m2.Init(ctx, Seed{MBContact: "env@example.com", MBRateMs: 5}); err != nil {
		t.Fatal(err)
	}
	if c, _ := m2.Config("musicbrainz"); c.Settings["contact"] != "ui@example.com" {
		t.Fatalf("env seed overwrote UI value: %+v", c)
	}
	// Limiters are long-lived: saving changes the interval of the same limiter.
	lim := m.limiters["musicbrainz"]
	mb.RateLimitMs = 250
	if err := m.Save(ctx, mb); err != nil {
		t.Fatal(err)
	}
	if m.limiters["musicbrainz"] != lim || lim.Interval() != 250*time.Millisecond {
		t.Fatal("limiter replaced or not updated")
	}
	if err := m.Reorder(ctx, []string{"lastfm", "lastfm"}); err == nil {
		t.Fatal("duplicate accepted")
	}
}
