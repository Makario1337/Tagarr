// Package lidarr renders Tagarr's model into the exact JSON the Lidarr client expects from its metadata server
// (see docs/lidarr-api-contract.md). Key casing mirrors the live api.lidarr.audio server: lowercase at the top
// level of artists/albums, PascalCase in nested albums, releases, tracks, media, ratings and images.
package lidarr

// RatingResource: Value is null when nobody voted (as the live server does).
type RatingResource struct {
	Count int      `json:"Count"`
	Value *float64 `json:"Value"`
}

type ImageResource struct {
	CoverType string `json:"CoverType"`
	URL       string `json:"Url"`
	RemoteURL string `json:"remoteUrl"`
}

type LinkResource struct {
	Target string `json:"target"`
	Type   string `json:"type"`
}

// ArtistResource. Albums is a pointer so it can be omitted (album.artists[] entries carry no Albums key).
type ArtistResource struct {
	ID             string                  `json:"id"`
	ArtistName     string                  `json:"artistname"`
	SortName       string                  `json:"sortname"`
	ArtistAliases  []string                `json:"artistaliases"`
	Disambiguation string                  `json:"disambiguation"`
	Overview       *string                 `json:"overview"`
	Links          []LinkResource          `json:"links"`
	Images         []ImageResource         `json:"images"`
	Rating         *RatingResource         `json:"rating"`
	Status         string                  `json:"status"`
	Genres         []string                `json:"genres"`
	Type           *string                 `json:"type"`
	Albums         *[]AlbumSummaryResource `json:"Albums,omitempty"`
	OldIDs         []string                `json:"oldids"`
}

type AlbumSummaryResource struct {
	ID              string          `json:"Id"`
	OldIDs          []string        `json:"OldIds"`
	Title           string          `json:"Title"`
	Type            string          `json:"Type"`
	SecondaryTypes  []string        `json:"SecondaryTypes"`
	ReleaseStatuses []string        `json:"ReleaseStatuses"`
	ReleaseDate     *string         `json:"ReleaseDate"`
	Rating          *RatingResource `json:"Rating"`
}

type AlbumResource struct {
	ID              string            `json:"id"`
	OldIDs          []string          `json:"oldids"`
	Disambiguation  string            `json:"disambiguation"`
	Title           string            `json:"title"`
	Aliases         []string          `json:"aliases"`
	Type            string            `json:"type"`
	SecondaryTypes  []string          `json:"secondarytypes"`
	ReleaseDate     *string           `json:"releasedate"`
	ArtistID        string            `json:"artistid"`
	Rating          *RatingResource   `json:"rating"`
	Links           []LinkResource    `json:"links"`
	Genres          []string          `json:"genres"`
	Images          []ImageResource   `json:"images"`
	Releases        []ReleaseResource `json:"Releases"`
	Overview        *string           `json:"overview"`
	Artists         []ArtistResource  `json:"artists"`
	ReleaseStatuses []string          `json:"releasestatuses"`
}

type ReleaseResource struct {
	ID             string           `json:"Id"`
	OldIDs         []string         `json:"OldIds"`
	Title          string           `json:"Title"`
	Status         string           `json:"Status"`
	Disambiguation string           `json:"Disambiguation"`
	Country        []string         `json:"Country"`
	Label          []string         `json:"Label"`
	Media          []MediumResource `json:"Media"`
	ReleaseDate    *string          `json:"ReleaseDate"`
	TrackCount     int              `json:"TrackCount"`
	Tracks         []TrackResource  `json:"Tracks"`
}

type MediumResource struct {
	Position int    `json:"Position"`
	Name     string `json:"Name"`
	Format   string `json:"Format"`
}

type TrackResource struct {
	ID              string   `json:"Id"`
	OldIDs          []string `json:"OldIds"`
	ArtistID        string   `json:"ArtistId"`
	RecordingID     string   `json:"RecordingId"`
	OldRecordingIDs []string `json:"OldRecordingIds"`
	TrackName       string   `json:"TrackName"`
	TrackNumber     string   `json:"TrackNumber"`
	TrackPosition   int      `json:"TrackPosition"`
	DurationMs      int      `json:"DurationMs"`
	MediumNumber    int      `json:"MediumNumber"`
}

// EntityResource is an item of search?type=all.
type EntityResource struct {
	Score  int             `json:"score"`
	Artist *ArtistResource `json:"artist"`
	Album  *AlbumResource  `json:"album"`
}

// RecentUpdatesResource answers recent/artist and recent/album.
type RecentUpdatesResource struct {
	Since   string   `json:"since"`
	Count   int      `json:"count"`
	Limited bool     `json:"limited"`
	Items   []string `json:"items"`
}

type ErrorResource struct {
	Error string `json:"error"`
}
