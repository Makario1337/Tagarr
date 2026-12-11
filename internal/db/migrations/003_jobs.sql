-- Phase 4: persistent background job queue for the refresh worker.

CREATE TABLE jobs (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    kind         TEXT    NOT NULL,              -- refresh
    entity_type  TEXT    NOT NULL,              -- artist | album
    entity_id    TEXT    NOT NULL,
    provider     TEXT    NOT NULL,              -- one job per provider, so a failing provider never blocks another
    priority     INTEGER NOT NULL DEFAULT 0,    -- higher runs first
    state        TEXT    NOT NULL,              -- queued | running | done | failed
    attempts     INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 5,
    run_after    INTEGER NOT NULL,              -- unix seconds; retries back off by moving this
    reason       TEXT    NOT NULL DEFAULT '',   -- scheduled | manual | refresh all | on demand ...
    last_error   TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    started_at   INTEGER,
    finished_at  INTEGER
);
-- At most one open job per entity and provider: enqueueing again only raises its priority (no duplicate work).
CREATE UNIQUE INDEX jobs_open ON jobs(kind, entity_type, entity_id, provider) WHERE state IN ('queued', 'running');
CREATE INDEX jobs_claim ON jobs(state, priority DESC, run_after);
CREATE INDEX jobs_finished ON jobs(state, finished_at);
