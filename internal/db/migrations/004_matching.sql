-- Phase 5: matching entities across providers.

-- How a provider ID came to be linked: '' (the entity comes from that provider, or linked before phase 5),
-- musicbrainz (MusicBrainz links to it), auto (fuzzy match), name (artist matched by name), manual (the user).
ALTER TABLE source_links ADD COLUMN method TEXT NOT NULL DEFAULT '';
ALTER TABLE source_links ADD COLUMN score  REAL NOT NULL DEFAULT 0;

-- The user's matching choices. link: this provider ID is this entity. reject: never match this pair again.
CREATE TABLE match_decisions (
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    provider    TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    decision    TEXT NOT NULL,   -- link | reject
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (entity_type, entity_id, provider, provider_id)
);
CREATE INDEX match_decisions_provider ON match_decisions(entity_type, provider);

-- Last automatic match attempt per entity and provider, so an artist without a match isn't searched for every day.
CREATE TABLE match_attempts (
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    provider    TEXT NOT NULL,
    checked_at  INTEGER NOT NULL,
    result      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (entity_type, entity_id, provider)
);
