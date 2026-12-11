// Package spotify reads artists and albums from the Spotify Web API with the client-credentials flow.
//
// It degrades gracefully: without credentials it refuses to start (the Sources page says why); an expired token is
// renewed; an endpoint Spotify refuses for the app (403, common for new apps) yields partial data instead of an
// error, e.g. an artist without a discography.
package spotify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
)

const (
	DefaultBaseURL  = "https://api.spotify.com/v1"
	DefaultTokenURL = "https://accounts.spotify.com/api/token"
)

// ErrNoCredentials: client ID or secret missing.
var ErrNoCredentials = errors.New("spotify: client ID and client secret are required")

type Provider struct {
	BaseURL, TokenURL      string
	ClientID, ClientSecret string
	Client                 *httpx.Client
	Log                    *slog.Logger
	MaxAlbums              int

	mu      sync.Mutex
	token   string
	expires time.Time
	warned  sync.Map // endpoint → logged once
}

func New(clientID, clientSecret string, client *httpx.Client, log *slog.Logger) (*Provider, error) {
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" {
		return nil, ErrNoCredentials
	}
	if log == nil {
		log = slog.Default()
	}
	return &Provider{BaseURL: DefaultBaseURL, TokenURL: DefaultTokenURL, ClientID: clientID, ClientSecret: clientSecret,
		Client: client, Log: log, MaxAlbums: 1000}, nil
}

func (p *Provider) Name() string { return ids.SourceSpotify }

func (p *Provider) accessToken(ctx context.Context, renew bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !renew && p.token != "" && time.Now().Before(p.expires) {
		return p.token, nil
	}
	body, err := p.Client.Do(ctx, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenURL, strings.NewReader("grant_type=client_credentials"))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(p.ClientID+":"+p.ClientSecret)))
		return req, nil
	})
	if err != nil {
		var se *httpx.StatusError
		if errors.As(err, &se) && (se.Status == 400 || se.Status == 401) {
			return "", fmt.Errorf("spotify: client ID or secret rejected: %w", err)
		}
		return "", err
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("spotify: unexpected token answer")
	}
	p.token = tok.AccessToken
	p.expires = time.Now().Add(time.Duration(max(tok.ExpiresIn-60, 30)) * time.Second)
	return p.token, nil
}

// get calls the API, renewing the token once on 401.
func (p *Provider) get(ctx context.Context, path string, q url.Values, out any) error {
	u := path
	if !strings.HasPrefix(u, "http") {
		u = p.BaseURL + path
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := p.accessToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		err = p.Client.GetJSON(ctx, u, map[string]string{"Authorization": "Bearer " + tok}, out)
		var se *httpx.StatusError
		if errors.As(err, &se) && se.Status == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		return err
	}
	return nil
}

// forbidden reports (and logs once per endpoint) a 403: Spotify doesn't allow this app to use the endpoint.
func (p *Provider) forbidden(err error, endpoint string) bool {
	var se *httpx.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusForbidden {
		return false
	}
	if _, loaded := p.warned.LoadOrStore(endpoint, true); !loaded {
		p.Log.Warn("spotify refuses this endpoint for the app; continuing without it", "endpoint", endpoint)
	}
	return true
}

func (p *Provider) Test(ctx context.Context) error {
	if _, err := p.accessToken(ctx, true); err != nil {
		return err
	}
	var a spArtist
	return p.get(ctx, "/artists/4Z8W4fKeB5YxbusRsdQVPb", nil, &a)
}

type spImage struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type spArtist struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Genres       []string          `json:"genres"`
	Images       []spImage         `json:"images"`
	ExternalURLs map[string]string `json:"external_urls"`
}

type spAlbum struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	AlbumType    string            `json:"album_type"`
	AlbumGroup   string            `json:"album_group"`
	ReleaseDate  string            `json:"release_date"`
	TotalTracks  int               `json:"total_tracks"`
	Images       []spImage         `json:"images"`
	Artists      []spArtist        `json:"artists"`
	Genres       []string          `json:"genres"`
	Label        string            `json:"label"`
	ExternalURLs map[string]string `json:"external_urls"`
	Tracks       *spPage[spTrack]  `json:"tracks"`
}

type spTrack struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	DurationMs  int        `json:"duration_ms"`
	TrackNumber int        `json:"track_number"`
	DiscNumber  int        `json:"disc_number"`
	Artists     []spArtist `json:"artists"`
}

type spPage[T any] struct {
	Items  []T    `json:"items"`
	Next   string `json:"next"`
	Total  int    `json:"total"`
	Offset int    `json:"offset"`
}

func biggest(imgs []spImage) string {
	best, area := "", -1
	for _, im := range imgs {
		if a := im.Width * im.Height; a > area && im.URL != "" {
			best, area = im.URL, a
		}
	}
	return best
}

func albumType(t string) (string, []string) {
	switch strings.ToLower(t) {
	case "single":
		return "Single", nil
	case "compilation":
		return "Album", []string{"Compilation"}
	}
	return "Album", nil
}

func mapArtist(a spArtist) (*model.Artist, error) {
	if a.ID == "" || a.Name == "" {
		return nil, fmt.Errorf("spotify returned an artist without id or name")
	}
	id, err := ids.ForSource(ids.SourceSpotify, ids.Artist, a.ID)
	if err != nil {
		return nil, err
	}
	out := &model.Artist{ID: id, Name: a.Name, SortName: a.Name, Genres: a.Genres,
		ProviderIDs: map[string]string{ids.SourceSpotify: a.ID}}
	if u := biggest(a.Images); u != "" {
		out.Images = []model.Image{{Type: "poster", URL: u, Source: ids.SourceSpotify}}
	}
	if u := a.ExternalURLs["spotify"]; u != "" {
		out.Links = []model.Link{{Type: "spotify", URL: u}}
	}
	return out, nil
}

func (p *Provider) GetArtist(ctx context.Context, pid string, opt providers.FetchOptions) (*model.Artist, error) {
	var a spArtist
	if err := p.get(ctx, "/artists/"+url.PathEscape(pid), nil, &a); err != nil {
		return nil, err
	}
	out, err := mapArtist(a)
	if err != nil {
		return nil, err
	}
	albums := []model.AlbumSummary{}
	complete := true
	next := p.BaseURL + "/artists/" + url.PathEscape(pid) + "/albums?" + url.Values{
		"include_groups": {"album,single,compilation"}, "limit": {"50"}}.Encode()
	for next != "" && len(albums) < p.MaxAlbums {
		if opt.Expired() {
			complete = false
			break
		}
		var pg spPage[spAlbum]
		if err := p.get(ctx, next, nil, &pg); err != nil {
			if p.forbidden(err, "artist albums") {
				return out, nil // the artist without a discography (Albums nil)
			}
			return nil, err
		}
		for _, al := range pg.Items {
			albums = append(albums, summary(al))
		}
		next = pg.Next
	}
	out.Albums, out.AlbumsComplete = albums, complete
	return out, nil
}

func summary(al spAlbum) model.AlbumSummary {
	t, sec := albumType(al.AlbumType)
	return model.AlbumSummary{ID: ids.Generate(ids.SourceSpotify, ids.Album, al.ID), ProviderID: al.ID, Title: al.Name,
		Type: t, SecondaryTypes: sec, ReleaseStatuses: []string{"Official"}, ReleaseDate: providers.FullDate(al.ReleaseDate),
		TrackCount: al.TotalTracks}
}

func (p *Provider) GetAlbum(ctx context.Context, pid string, opt providers.FetchOptions) (*model.Album, error) {
	var al spAlbum
	if err := p.get(ctx, "/albums/"+url.PathEscape(pid), nil, &al); err != nil {
		return nil, err
	}
	if len(al.Artists) == 0 {
		return nil, fmt.Errorf("spotify album %s has no artist", pid)
	}
	var tracks []spTrack
	if al.Tracks != nil {
		tracks = al.Tracks.Items
		next := al.Tracks.Next
		for next != "" && len(tracks) < 2000 {
			var pg spPage[spTrack]
			if err := p.get(ctx, next, nil, &pg); err != nil {
				if p.forbidden(err, "album tracks") {
					break
				}
				return nil, err
			}
			tracks = append(tracks, pg.Items...)
			next = pg.Next
		}
	}
	return mapAlbum(al, tracks), nil
}

func mapAlbum(al spAlbum, tracks []spTrack) *model.Album {
	main := al.Artists[0]
	artistID := ids.Generate(ids.SourceSpotify, ids.Artist, main.ID)
	t, sec := albumType(al.AlbumType)
	out := &model.Album{
		ID: ids.Generate(ids.SourceSpotify, ids.Album, al.ID), Title: al.Name, Type: t, SecondaryTypes: sec,
		ReleaseDate: providers.PadDate(al.ReleaseDate), ArtistID: artistID, Genres: al.Genres,
		Artists:     []model.ArtistRef{{ID: artistID, ProviderID: main.ID, Name: main.Name, SortName: main.Name}},
		ProviderIDs: map[string]string{ids.SourceSpotify: al.ID},
	}
	if u := biggest(al.Images); u != "" {
		out.Images = []model.Image{{Type: "cover", URL: u, Source: ids.SourceSpotify}}
	}
	if u := al.ExternalURLs["spotify"]; u != "" {
		out.Links = []model.Link{{Type: "spotify", URL: u}}
	}
	rel := model.Release{ID: ids.Generate(ids.SourceSpotify, ids.Release, al.ID), Title: al.Name, Status: "Official",
		ReleaseDate: out.ReleaseDate}
	if al.Label != "" {
		rel.Label = []string{al.Label}
	}
	discs := 0
	for i, tr := range tracks {
		disc, pos := max(tr.DiscNumber, 1), tr.TrackNumber
		if pos <= 0 {
			pos = i + 1
		}
		discs = max(discs, disc)
		ta := artistID
		if len(tr.Artists) > 0 && tr.Artists[0].ID != "" && tr.Artists[0].ID != main.ID {
			ta = ids.Generate(ids.SourceSpotify, ids.Artist, tr.Artists[0].ID)
		}
		rel.Tracks = append(rel.Tracks, model.Track{
			ID: ids.Generate(ids.SourceSpotify, ids.Track, tr.ID), RecordingID: ids.Generate(ids.SourceSpotify, ids.Recording, tr.ID),
			ArtistID: ta, Title: tr.Name, Number: strconv.Itoa(pos), Position: pos, MediumNumber: disc, DurationMs: tr.DurationMs,
		})
	}
	for d := 1; d <= discs; d++ {
		rel.Media = append(rel.Media, model.Medium{Position: d, Format: "Digital Media"})
	}
	out.Releases = []model.Release{rel}
	return out
}

func (p *Provider) SearchArtists(ctx context.Context, query string, limit int) ([]model.ArtistSearchResult, error) {
	var res struct {
		Artists spPage[spArtist] `json:"artists"`
	}
	if err := p.get(ctx, "/search", url.Values{"q": {query}, "type": {"artist"}, "limit": {strconv.Itoa(min(limit, 50))}}, &res); err != nil {
		if p.forbidden(err, "search") {
			return nil, providers.ErrUnsupported
		}
		return nil, err
	}
	var out []model.ArtistSearchResult
	for i, a := range res.Artists.Items {
		if m, err := mapArtist(a); err == nil {
			out = append(out, model.ArtistSearchResult{Artist: *m, Score: 100 - i})
		}
	}
	return out, nil
}

func (p *Provider) SearchAlbums(ctx context.Context, query, artist string, limit int) ([]model.AlbumSearchResult, error) {
	q := query
	if artist != "" {
		q = fmt.Sprintf("album:%s artist:%s", query, artist)
	}
	var res struct {
		Albums spPage[spAlbum] `json:"albums"`
	}
	if err := p.get(ctx, "/search", url.Values{"q": {q}, "type": {"album"}, "limit": {strconv.Itoa(min(limit, 50))}}, &res); err != nil {
		if p.forbidden(err, "search") {
			return nil, providers.ErrUnsupported
		}
		return nil, err
	}
	var out []model.AlbumSearchResult
	for i, al := range res.Albums.Items {
		if len(al.Artists) == 0 {
			continue
		}
		out = append(out, model.AlbumSearchResult{AlbumID: ids.Generate(ids.SourceSpotify, ids.Album, al.ID), ProviderID: al.ID,
			Title: al.Name, ArtistID: ids.Generate(ids.SourceSpotify, ids.Artist, al.Artists[0].ID), ArtistName: al.Artists[0].Name,
			Score: 100 - i})
	}
	return out, nil
}
