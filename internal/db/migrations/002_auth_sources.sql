-- Phase 2: web UI accounts, sessions and provider configuration.

CREATE TABLE users (
    id            INTEGER PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
    password_hash TEXT NOT NULL,                 -- argon2id, PHC string format
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);

-- The cookie carries a random token; only its SHA-256 is stored.
CREATE TABLE sessions (
    token_hash   TEXT PRIMARY KEY,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    csrf_token   TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    client       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX sessions_expires ON sessions(expires_at);

-- One row per provider (musicbrainz, discogs, deezer, spotify, lastfm).
CREATE TABLE providers (
    name              TEXT PRIMARY KEY,
    enabled           INTEGER NOT NULL,
    priority          INTEGER NOT NULL,           -- lower wins
    rate_limit_ms     INTEGER NOT NULL,           -- minimum spacing between requests
    cache_ttl_seconds INTEGER NOT NULL,           -- how long fetched data is reused
    settings          TEXT NOT NULL DEFAULT '{}', -- JSON: credentials, base URL ...
    updated_at        INTEGER NOT NULL
);
