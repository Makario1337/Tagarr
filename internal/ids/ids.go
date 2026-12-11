// Package ids generates and validates the UUIDs Tagarr serves to Lidarr.
//
// Data from MusicBrainz keeps its MBID. Everything else (Discogs, Deezer, Spotify, manual entities) gets a
// deterministic UUIDv5 derived from "<source>:<entity-type>:<source-id>" under a fixed Tagarr namespace.
// MusicBrainz IDs are UUIDv3 or UUIDv4, never v5 (verified against a MusicBrainz data dump, see
// docs/lidarr-api-contract.md §5), so the two can never collide. The checks here enforce that.
package ids

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Namespace is Tagarr's fixed UUIDv5 namespace. Never change it: every generated ID depends on it.
var Namespace = uuid.MustParse("38ca63b5-951b-45c8-ba11-28bb5ab18a06")

// Sources that can own generated IDs.
const (
	SourceMusicBrainz = "musicbrainz"
	SourceDiscogs     = "discogs"
	SourceDeezer      = "deezer"
	SourceSpotify     = "spotify"
	SourceLastFM      = "lastfm"
	SourceManual      = "manual"
)

// Entity types.
const (
	Artist    = "artist"
	Album     = "album"
	Release   = "release"
	Track     = "track"
	Recording = "recording"
)

// Generate returns the deterministic UUIDv5 for an entity from a non-MusicBrainz source.
// It panics if asked for a MusicBrainz ID (those are used as-is) or with empty parts.
func Generate(source, entityType, sourceID string) string {
	if source == SourceMusicBrainz {
		panic("ids.Generate: MusicBrainz entities keep their MBID")
	}
	if source == "" || entityType == "" || sourceID == "" {
		panic(fmt.Sprintf("ids.Generate: empty part (%q, %q, %q)", source, entityType, sourceID))
	}
	return uuid.NewSHA1(Namespace, []byte(source+":"+entityType+":"+sourceID)).String()
}

// NewSeed returns a random seed for a manual entity. Store it once; Generate(SourceManual, type, seed) is then
// the entity's stable ID.
func NewSeed() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Normalize parses any RFC 4122 UUID string and returns its canonical lowercase form.
func Normalize(s string) (string, error) {
	s = strings.TrimSpace(s)
	u, err := uuid.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid UUID %q: %w", s, err)
	}
	if len(s) != 36 {
		return "", fmt.Errorf("invalid UUID %q: not in canonical 8-4-4-4-12 form", s)
	}
	return u.String(), nil
}

// Version returns the UUID version nibble, or 0 if s is not a UUID.
func Version(s string) int {
	u, err := uuid.Parse(s)
	if err != nil {
		return 0
	}
	return int(u.Version())
}

// IsGenerated reports whether id is a UUIDv5 (i.e. an ID Tagarr generated, never an MBID).
func IsGenerated(id string) bool { return Version(id) == 5 }

// ValidateMBID checks an ID received from MusicBrainz. MBIDs are v3 or v4; a v5 would be indistinguishable
// from a Tagarr-generated ID, so it is rejected.
func ValidateMBID(id string) error {
	u, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("upstream MBID %q is not a UUID: %w", id, err)
	}
	if u.Version() == 5 {
		return fmt.Errorf("upstream MBID %s is a UUIDv5; it could collide with Tagarr-generated IDs and is rejected", id)
	}
	if u.Variant() != uuid.RFC4122 {
		return fmt.Errorf("upstream MBID %s is not an RFC 4122 UUID", id)
	}
	return nil
}

// ValidateGenerated checks an ID Tagarr generated: it must be a UUIDv5.
func ValidateGenerated(id string) error {
	if Version(id) != 5 {
		return fmt.Errorf("generated ID %q is not a UUIDv5", id)
	}
	return nil
}

// ForSource returns the served ID for an entity of the given source: the MBID itself for MusicBrainz (validated),
// otherwise the generated v5.
func ForSource(source, entityType, sourceID string) (string, error) {
	if source == SourceMusicBrainz {
		id, err := Normalize(sourceID)
		if err != nil {
			return "", err
		}
		return id, ValidateMBID(id)
	}
	id := Generate(source, entityType, sourceID)
	return id, ValidateGenerated(id)
}
