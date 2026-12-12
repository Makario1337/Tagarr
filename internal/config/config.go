// Package config reads Tagarr's process configuration from the environment. Everything a user changes at runtime
// (providers, refresh settings, API key...) lives in the database and is edited in the web UI; environment
// variables only provide first-run defaults for those.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr      string // listen address, default ":8689"
	ConfigDir string // all state lives here (default /config)
	DBPath    string
	LogLevel  string
	LogFormat string // json | text
	PUID      int    // -1 = unset
	PGID      int

	// First-run defaults (stored in the DB on first start, then edited in the UI).
	MBURL          string
	MBRateMs       int
	MBContact      string
	OnDemandBudget time.Duration

	MetadataAPIKey string // optional preset key for the metadata API
	MetadataAuth   string // open | lan | key
	DisableSecure  bool   // don't set the Secure flag on cookies even behind TLS
	TrustedProxies []string

	SecretKey    string // TAGARR_SECRET_KEY: encrypts credentials in the database (required)
	ResetSecrets bool   // TAGARR_RESET_SECRETS: delete credentials encrypted with another key instead of refusing to start
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envInt(k string, def int) (int, error) {
	v := env(k, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return n, nil
}

// Load reads the environment.
func Load() (*Config, error) {
	c := &Config{
		Addr:           env("TAGARR_ADDR", ":"+env("TAGARR_PORT", "8689")),
		ConfigDir:      env("TAGARR_CONFIG_DIR", "/config"),
		LogLevel:       strings.ToLower(env("TAGARR_LOG_LEVEL", "info")),
		LogFormat:      strings.ToLower(env("TAGARR_LOG_FORMAT", "json")),
		MBURL:          env("TAGARR_MB_URL", ""),
		MBContact:      env("TAGARR_MB_CONTACT", ""),
		MetadataAPIKey: env("TAGARR_METADATA_API_KEY", ""),
		MetadataAuth:   strings.ToLower(env("TAGARR_METADATA_AUTH", "")),
		DisableSecure:  env("TAGARR_INSECURE_COOKIES", "") == "true",
		SecretKey:      env("TAGARR_SECRET_KEY", ""),
		ResetSecrets:   env("TAGARR_RESET_SECRETS", "") == "true",
	}
	var err error
	if c.PUID, err = envInt("PUID", -1); err != nil {
		return nil, err
	}
	if c.PGID, err = envInt("PGID", -1); err != nil {
		return nil, err
	}
	if c.MBRateMs, err = envInt("TAGARR_MB_RATE_MS", -1); err != nil {
		return nil, err
	}
	budget, err := envInt("TAGARR_ONDEMAND_BUDGET_SECONDS", 60)
	if err != nil {
		return nil, err
	}
	if budget < 5 || budget > 90 {
		return nil, fmt.Errorf("TAGARR_ONDEMAND_BUDGET_SECONDS must be 5..90 (Lidarr times out after 100 s)")
	}
	c.OnDemandBudget = time.Duration(budget) * time.Second
	c.DBPath = env("TAGARR_DB", filepath.Join(c.ConfigDir, "tagarr.db"))
	if p := env("TAGARR_TRUSTED_PROXIES", ""); p != "" {
		for _, x := range strings.Split(p, ",") {
			if x = strings.TrimSpace(x); x != "" {
				c.TrustedProxies = append(c.TrustedProxies, x)
			}
		}
	}
	switch c.MetadataAuth {
	case "", "open", "lan", "key":
	default:
		return nil, fmt.Errorf("TAGARR_METADATA_AUTH must be open, lan or key")
	}
	return c, nil
}
