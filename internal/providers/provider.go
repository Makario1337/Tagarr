// Package providers defines the common interface of upstream metadata sources.
package providers

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"tagarr/internal/model"
)

// ErrUnsupported means the provider doesn't offer this operation.
var ErrUnsupported = errors.New("not supported by this provider")

// FetchOptions tunes a fetch. A zero SoftDeadline means "no budget": fetch everything.
type FetchOptions struct {
	// SoftDeadline: stop paging (returning partial data marked incomplete) once passed. Used for on-demand
	// fetches that a waiting Lidarr request depends on.
	SoftDeadline time.Time
}

func (o FetchOptions) Expired() bool {
	return !o.SoftDeadline.IsZero() && time.Now().After(o.SoftDeadline)
}

// Provider is one upstream metadata source. IDs passed in and returned are the provider's own IDs; the model's
// ID fields hold served IDs (computed with ids.ForSource).
type Provider interface {
	Name() string
	SearchArtists(ctx context.Context, query string, limit int) ([]model.ArtistSearchResult, error)
	SearchAlbums(ctx context.Context, query, artist string, limit int) ([]model.AlbumSearchResult, error)
	// GetArtist returns the artist and, if supported, its discography (Albums). The returned artist's ID may
	// differ from the requested one when the upstream merged entities.
	GetArtist(ctx context.Context, providerID string, opt FetchOptions) (*model.Artist, error)
	// GetAlbum returns the album with its releases and tracks.
	GetAlbum(ctx context.Context, providerID string, opt FetchOptions) (*model.Album, error)
	// Test checks connectivity and credentials.
	Test(ctx context.Context) error
}

// RecordingLookup is implemented by providers that can map recording IDs to albums (fingerprint search).
type RecordingLookup interface {
	AlbumsForRecording(ctx context.Context, recordingID string) ([]string, error)
}

// LinkLabel returns the short link type the official server uses: the second-level DNS label of the host
// ("www.bbc.co.uk" → "bbc", "open.spotify.com" → "spotify").
func LinkLabel(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "website"
	}
	host := strings.ToLower(u.Hostname())
	parts := strings.Split(host, ".")
	if len(parts) < 2 {
		return host
	}
	if parts[len(parts)-2] == "co" && len(parts) >= 3 {
		return parts[len(parts)-3]
	}
	return parts[len(parts)-2]
}

// PadDate turns "1994" / "1994-08" / "1994-08-22" into a full date, or "" if unparseable.
func PadDate(s string) string {
	s = strings.TrimSpace(s)
	switch len(s) {
	case 4:
		s += "-01-01"
	case 7:
		s += "-01"
	case 10:
	default:
		return ""
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		// "2001-00-00"-style partial dates
		if t, err := time.Parse("2006", s[:4]); err == nil {
			return t.Format("2006-01-02")
		}
		return ""
	}
	return s
}

// FullDate returns s only if it is a complete YYYY-MM-DD date. The live server sends null for partial dates in
// an artist's album list (but pads them in album details).
func FullDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) != 10 {
		return ""
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return ""
	}
	return s
}

// InitCap mimics PostgreSQL INITCAP: first letter of each alphanumeric run upper-case, the rest lower-case.
func InitCap(s string) string {
	var b strings.Builder
	prevAlnum := false
	for _, r := range s {
		isAlnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r > 127
		switch {
		case isAlnum && !prevAlnum:
			b.WriteString(strings.ToUpper(string(r)))
		case isAlnum:
			b.WriteString(strings.ToLower(string(r)))
		default:
			b.WriteRune(r)
		}
		prevAlnum = isAlnum
	}
	return b.String()
}

// AppendUnique appends v to list if not already present (case-sensitive) and non-empty.
func AppendUnique(list []string, v ...string) []string {
outer:
	for _, x := range v {
		if x == "" {
			continue
		}
		for _, y := range list {
			if y == x {
				continue outer
			}
		}
		list = append(list, x)
	}
	return list
}
