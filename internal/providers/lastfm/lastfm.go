// Package lastfm reads artist biographies and tags from the Last.fm API. Last.fm only enriches artists that come
// from another provider: it has no usable discography, so it offers no search and no albums.
//
// Provider IDs are MusicBrainz artist IDs when Last.fm knows them (looked up with mbid=), otherwise artist names.
package lastfm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/url"
	"regexp"
	"strings"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
)

const DefaultBaseURL = "https://ws.audioscrobbler.com/2.0/"

// ErrNoKey: no API key configured.
var ErrNoKey = errors.New("last.fm: an API key is required")

type Provider struct {
	BaseURL string
	APIKey  string
	Client  *httpx.Client
	Log     *slog.Logger
}

func New(apiKey string, client *httpx.Client, log *slog.Logger) (*Provider, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, ErrNoKey
	}
	if log == nil {
		log = slog.Default()
	}
	return &Provider{BaseURL: DefaultBaseURL, APIKey: apiKey, Client: client, Log: log}, nil
}

func (p *Provider) Name() string { return ids.SourceLastFM }

type apiError struct {
	Error   int    `json:"error"`
	Message string `json:"message"`
}

func toError(e apiError) error {
	switch {
	case e.Error == 6 && strings.Contains(strings.ToLower(e.Message), "not be found"):
		return httpx.ErrNotFound
	case e.Error == 10 || e.Error == 26:
		return fmt.Errorf("last.fm: API key rejected: %s", e.Message)
	}
	return fmt.Errorf("last.fm error %d: %s", e.Error, e.Message)
}

func (p *Provider) call(ctx context.Context, method string, q url.Values, out any) error {
	q.Set("method", method)
	q.Set("api_key", p.APIKey)
	q.Set("format", "json")
	var raw json.RawMessage
	err := p.Client.GetJSON(ctx, p.BaseURL+"?"+q.Encode(), nil, &raw)
	var se *httpx.StatusError
	if errors.As(err, &se) {
		var e apiError
		if json.Unmarshal([]byte(se.Body), &e) == nil && e.Error != 0 {
			return toError(e)
		}
	}
	if err != nil {
		return err
	}
	var e apiError
	if json.Unmarshal(raw, &e) == nil && e.Error != 0 {
		return toError(e)
	}
	return json.Unmarshal(raw, out)
}

func (p *Provider) Test(ctx context.Context) error {
	_, err := p.GetArtist(ctx, "Portishead", providers.FetchOptions{})
	return err
}

type lfArtist struct {
	Name string `json:"name"`
	MBID string `json:"mbid"`
	URL  string `json:"url"`
	Bio  struct {
		Content string `json:"content"`
		Summary string `json:"summary"`
	} `json:"bio"`
	Tags struct {
		Tag []struct {
			Name string `json:"name"`
		} `json:"tag"`
	} `json:"tags"`
}

var (
	reTags     = regexp.MustCompile(`<[^>]+>`)
	reReadMore = regexp.MustCompile(`(?s)\s*Read more on Last\.fm.*$`)
	reLicense  = regexp.MustCompile(`(?s)\s*User-contributed text is available under.*$`)
)

// CleanBio strips HTML, the "Read more on Last.fm" link and the license footer.
func CleanBio(s string) string {
	s = reTags.ReplaceAllString(s, "")
	s = reReadMore.ReplaceAllString(s, "")
	s = reLicense.ReplaceAllString(s, "")
	return strings.TrimSpace(html.UnescapeString(s))
}

// GetArtist returns name, biography, tags and link. pid is an MBID or an artist name.
func (p *Provider) GetArtist(ctx context.Context, pid string, _ providers.FetchOptions) (*model.Artist, error) {
	q := url.Values{"autocorrect": {"0"}}
	if _, err := ids.Normalize(pid); err == nil {
		q.Set("mbid", pid)
	} else {
		q.Set("artist", pid)
	}
	var res struct {
		Artist lfArtist `json:"artist"`
	}
	if err := p.call(ctx, "artist.getinfo", q, &res); err != nil {
		return nil, err
	}
	a := res.Artist
	if a.Name == "" {
		return nil, httpx.ErrNotFound
	}
	out := &model.Artist{ID: ids.Generate(ids.SourceLastFM, ids.Artist, pid), Name: a.Name, SortName: a.Name,
		ProviderIDs: map[string]string{ids.SourceLastFM: pid}}
	bio := CleanBio(a.Bio.Content)
	if bio == "" {
		bio = CleanBio(a.Bio.Summary)
	}
	out.Overview = bio
	for _, t := range a.Tags.Tag {
		out.Genres = providers.AppendUnique(out.Genres, t.Name)
	}
	if a.URL != "" {
		out.Links = []model.Link{{Type: "last", URL: a.URL}}
	}
	return out, nil
}

func (p *Provider) GetAlbum(context.Context, string, providers.FetchOptions) (*model.Album, error) {
	return nil, providers.ErrUnsupported
}

// SearchArtists is unsupported: a Last.fm-only artist would have no albums for Lidarr. Matching looks artists up
// directly with GetArtist.
func (p *Provider) SearchArtists(context.Context, string, int) ([]model.ArtistSearchResult, error) {
	return nil, providers.ErrUnsupported
}

func (p *Provider) SearchAlbums(context.Context, string, string, int) ([]model.AlbumSearchResult, error) {
	return nil, providers.ErrUnsupported
}
