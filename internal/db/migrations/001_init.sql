-- Phase 1: metadata cache, ID mapping, rendered output with change tracking.

CREATE TABLE settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- One row per artist Tagarr knows. id is the served ID (MBID, or UUIDv5 for other sources and manual artists).
CREATE TABLE artists (
    id                TEXT PRIMARY KEY,
    origin            TEXT NOT NULL,              -- provider that created it, or 'manual'
    manual_seed       TEXT,                       -- seed of the UUIDv5 for manual artists
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    last_refreshed_at INTEGER,                    -- last successful upstream refresh
    next_refresh_at   INTEGER,
    last_requested_at INTEGER,                    -- last time Lidarr fetched artist/{id}
    in_library        INTEGER NOT NULL DEFAULT 0  -- Lidarr has fetched it (added), not just seen in search
);

CREATE TABLE albums (
    id                TEXT PRIMARY KEY,
    artist_id         TEXT,                       -- primary artist (served ID)
    origin            TEXT NOT NULL,
    manual_seed       TEXT,
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    last_refreshed_at INTEGER,
    next_refresh_at   INTEGER,
    last_requested_at INTEGER,
    in_library        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX albums_artist ON albums(artist_id);

-- Which provider IDs belong to which entity (one entity can have an MBID + Discogs + Spotify ID ...).
CREATE TABLE source_links (
    entity_type TEXT NOT NULL,   -- artist | album
    entity_id   TEXT NOT NULL,
    provider    TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (entity_type, provider, provider_id)
);
CREATE INDEX source_links_entity ON source_links(entity_type, entity_id);

-- Cached upstream data: one normalized record per entity per provider. Never contains user edits.
CREATE TABLE source_records (
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    provider    TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    payload     TEXT NOT NULL,   -- JSON (model.Artist / model.Album)
    fetched_at  INTEGER NOT NULL,
    PRIMARY KEY (entity_type, entity_id, provider)
);

-- Old IDs: MusicBrainz merges and manual→MBID links. Requests for old_id are redirected to new_id.
CREATE TABLE id_aliases (
    entity_type TEXT NOT NULL,
    old_id      TEXT NOT NULL,
    new_id      TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (entity_type, old_id)
);
CREATE INDEX id_aliases_new ON id_aliases(entity_type, new_id);

-- Upstream confirmed these IDs do not exist (so Tagarr can answer 404 without asking again).
CREATE TABLE not_found (
    entity_type TEXT NOT NULL,
    id          TEXT NOT NULL,
    checked_at  INTEGER NOT NULL,
    PRIMARY KEY (entity_type, id)
);

-- Exactly what Lidarr is served. changed_at moves only when the hash changes; /recent/* reads it.
CREATE TABLE rendered (
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    body        BLOB NOT NULL,
    hash        TEXT NOT NULL,
    changed_at  INTEGER NOT NULL,
    rendered_at INTEGER NOT NULL,
    PRIMARY KEY (entity_type, entity_id)
);
CREATE INDEX rendered_changed ON rendered(entity_type, changed_at);

-- recording ID → album ID, for search/fingerprint.
CREATE TABLE album_recordings (
    recording_id TEXT NOT NULL,
    album_id     TEXT NOT NULL,
    PRIMARY KEY (recording_id, album_id)
);
CREATE INDEX album_recordings_album ON album_recordings(album_id);

-- Short-TTL cache of provider search responses.
CREATE TABLE search_cache (
    provider   TEXT NOT NULL,
    kind       TEXT NOT NULL,
    query      TEXT NOT NULL,
    payload    TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (provider, kind, query)
);

-- Recent metadata API requests (dashboard). Pruned to a bounded size.
CREATE TABLE request_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    ts          INTEGER NOT NULL,
    method      TEXT NOT NULL,
    path        TEXT NOT NULL,
    status      INTEGER NOT NULL,
    duration_ms INTEGER NOT NULL,
    client      TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT ''
);

-- The user's per-field edits, a separate layer on top of source_records (provider refreshes never touch it).
-- value is JSON. field names: see internal/merge.
CREATE TABLE overrides (
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    field       TEXT NOT NULL,
    value       TEXT NOT NULL,
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (entity_type, entity_id, field)
);
