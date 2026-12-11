// Package model holds Tagarr's provider-agnostic metadata model. Providers produce it, the store caches it per
// provider, the merge layer combines it with manual overrides, and the lidarr package renders it.
//
// IDs inside these structs are *served IDs* (MBIDs for MusicBrainz data, UUIDv5 otherwise). Providers compute
// them with ids.ForSource, so data from different providers can be merged without lookups.
package model

// Image is a URL only: Tagarr never downloads or stores image files.
type Image struct {
	Type   string `json:"type"`             // poster, banner, fanart, logo, cover, disc
	URL    string `json:"url"`              // served as-is
	Source string `json:"source,omitempty"` // provider name or "manual"
}

// Image types Lidarr understands (lowercase; rendered with a capital first letter).
var ImageTypes = []string{"poster", "banner", "fanart", "logo", "cover", "disc"}

type Link struct {
	Type string `json:"type"` // short label, e.g. "discogs"
	URL  string `json:"url"`
}

type Rating struct {
	Count int      `json:"count"`
	Value *float64 `json:"value"` // 0..10, nil if no votes
}

// Artist is one provider's view of an artist (or the merged result).
type Artist struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	SortName       string   `json:"sortName,omitempty"`
	Disambiguation string   `json:"disambiguation,omitempty"`
	Overview       string   `json:"overview,omitempty"`
	Type           string   `json:"type,omitempty"`   // Person, Group, ...
	Status         string   `json:"status,omitempty"` // "active" or "ended"
	Aliases        []string `json:"aliases,omitempty"`
	Genres         []string `json:"genres,omitempty"`
	Images         []Image  `json:"images,omitempty"`
	Links          []Link   `json:"links,omitempty"`
	Rating         *Rating  `json:"rating,omitempty"`
	// Albums is the provider's discography for this artist; nil if this provider doesn't supply one.
	Albums []AlbumSummary `json:"albums,omitempty"`
	// AlbumsComplete is false if the discography (or its release statuses) could not be fetched completely.
	AlbumsComplete bool `json:"albumsComplete,omitempty"`
	// ProviderIDs are links to the same artist on other providers found in this record (e.g. MusicBrainz
	// url-rels pointing at Discogs/Deezer/Spotify/Last.fm). Key: provider name.
	ProviderIDs map[string]string `json:"providerIds,omitempty"`
}

// AlbumSummary is an entry of an artist's discography.
type AlbumSummary struct {
	ID              string   `json:"id"`
	ProviderID      string   `json:"providerId,omitempty"` // the provider's own ID (= ID for MusicBrainz)
	Title           string   `json:"title"`
	Type            string   `json:"type"`
	SecondaryTypes  []string `json:"secondaryTypes,omitempty"`
	ReleaseStatuses []string `json:"releaseStatuses,omitempty"`
	ReleaseDate     string   `json:"releaseDate,omitempty"` // YYYY-MM-DD or ""
	Rating          *Rating  `json:"rating,omitempty"`
	// Disambiguation tells same-titled albums apart (MusicBrainz); albums without one may be duplicates.
	Disambiguation string `json:"disambiguation,omitempty"`
	// TrackCount of the provider's album (0 = unknown); used for matching across providers.
	TrackCount int `json:"trackCount,omitempty"`
	// Refs are IDs of this album on other providers that the provider itself links (MusicBrainz url-rels), by
	// key: "discogs-master", "discogs-release", "deezer", "spotify". Several per key are common (one per edition).
	Refs map[string][]string `json:"refs,omitempty"`
}

// ArtistRef is an artist referenced by an album or track (album artist, track artists).
type ArtistRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerId,omitempty"` // the provider's own ID (= ID for MusicBrainz)
	Name       string `json:"name"`
	SortName   string `json:"sortName,omitempty"`
}

// Album is one provider's view of an album (MusicBrainz: release group).
type Album struct {
	ID             string      `json:"id"`
	Title          string      `json:"title"`
	Disambiguation string      `json:"disambiguation,omitempty"`
	Overview       string      `json:"overview,omitempty"`
	Type           string      `json:"type"`
	SecondaryTypes []string    `json:"secondaryTypes,omitempty"`
	Aliases        []string    `json:"aliases,omitempty"`
	ReleaseDate    string      `json:"releaseDate,omitempty"`
	Genres         []string    `json:"genres,omitempty"`
	Images         []Image     `json:"images,omitempty"`
	Links          []Link      `json:"links,omitempty"`
	Rating         *Rating     `json:"rating,omitempty"`
	ArtistID       string      `json:"artistId"`          // primary (position 0) artist
	Artists        []ArtistRef `json:"artists,omitempty"` // every artist referenced (primary + track artists)
	Releases       []Release   `json:"releases,omitempty"`
	// ProviderIDs: links to the same album on other providers.
	ProviderIDs map[string]string `json:"providerIds,omitempty"`
	// Refs: as AlbumSummary.Refs.
	Refs map[string][]string `json:"refs,omitempty"`
}

type Release struct {
	ID             string   `json:"id"`
	OldIDs         []string `json:"oldIds,omitempty"`
	Title          string   `json:"title"`
	Status         string   `json:"status,omitempty"`
	Disambiguation string   `json:"disambiguation,omitempty"`
	Country        []string `json:"country,omitempty"`
	Label          []string `json:"label,omitempty"`
	ReleaseDate    string   `json:"releaseDate,omitempty"`
	Media          []Medium `json:"media,omitempty"`
	Tracks         []Track  `json:"tracks,omitempty"`
}

type Medium struct {
	Position int    `json:"position"`
	Name     string `json:"name,omitempty"`
	Format   string `json:"format,omitempty"`
}

type Track struct {
	ID             string   `json:"id"`
	OldIDs         []string `json:"oldIds,omitempty"`
	RecordingID    string   `json:"recordingId"`
	OldRecordingID []string `json:"oldRecordingIds,omitempty"`
	ArtistID       string   `json:"artistId"`
	Title          string   `json:"title"`
	Number         string   `json:"number,omitempty"`
	Position       int      `json:"position"`
	MediumNumber   int      `json:"mediumNumber"`
	DurationMs     int      `json:"durationMs,omitempty"`
}

// ArtistSearchResult is a lightweight search hit.
type ArtistSearchResult struct {
	Artist Artist `json:"artist"`
	Score  int    `json:"score"`
}

// AlbumSearchResult is a lightweight album search hit; the album must be fetched in full before being served.
type AlbumSearchResult struct {
	AlbumID    string `json:"albumId"`
	ProviderID string `json:"providerId,omitempty"`
	Title      string `json:"title"`
	ArtistID   string `json:"artistId"`
	ArtistName string `json:"artistName,omitempty"`
	Score      int    `json:"score"`
}
