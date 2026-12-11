// Package deezer reads artists and albums from the public Deezer API (no credentials). Deezer contributes
// artist pictures, album covers and genres; for artists that exist only on Deezer it is also the origin of the
// discography and track lists.
package deezer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
)

const DefaultBaseURL = "https://api.deezer.com"

type Provider struct {
	BaseURL string
	Client  *httpx.Client
	Log     *slog.Logger
	// MaxAlbums bounds the discography pages fetched for one artist.
	MaxAlbums int
}

func New(baseURL string, client *httpx.Client, log *slog.Logger) *Provider {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if log == nil {
		log = slog.Default()
	}
	return &Provider{BaseURL: strings.TrimRight(baseURL, "/"), Client: client, Log: log, MaxAlbums: 1000}
}

func (p *Provider) Name() string { return ids.SourceDeezer }

// apiError is Deezer's error envelope. Deezer answers errors with HTTP 200.
type apiError struct {
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// ErrQuota: Deezer's request quota is exhausted (retry later).
var ErrQuota = errors.New("deezer: quota exceeded")

func (p *Provider) get(ctx context.Context, path string, q url.Values, out any) error {
	u := p.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var raw json.RawMessage
	if err := p.Client.GetJSON(ctx, u, nil, &raw); err != nil {
		return err
	}
	var e apiError
	if json.Unmarshal(raw, &e) == nil && e.Error != nil {
		switch e.Error.Code {
		case 800: // "no data"
			return httpx.ErrNotFound
		case 4: // quota
			if p.Client.Limiter != nil {
				p.Client.Limiter.Penalize(5 * time.Second)
			}
			return ErrQuota
		}
		return fmt.Errorf("deezer: %s (%d): %s", e.Error.Type, e.Error.Code, e.Error.Message)
	}
	return json.Unmarshal(raw, out)
}

func (p *Provider) Test(ctx context.Context) error {
	var a dzArtist
	return p.get(ctx, "/artist/27", nil, &a)
}

type dzArtist struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Link       string `json:"link"`
	PictureXL  string `json:"picture_xl"`
	PictureBig string `json:"picture_big"`
	NbFan      int    `json:"nb_fan"`
	Picture    string `json:"picture"`
}

type dzAlbum struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Link        string `json:"link"`
	CoverXL     string `json:"cover_xl"`
	CoverBig    string `json:"cover_big"`
	ReleaseDate string `json:"release_date"`
	RecordType  string `json:"record_type"`
	NbTracks    int    `json:"nb_tracks"`
	Label       string `json:"label"`
	UPC         string `json:"upc"`
	Genres      struct {
		Data []struct {
			Name string `json:"name"`
		} `json:"data"`
	} `json:"genres"`
	Artist       *dzArtist  `json:"artist"`
	Contributors []dzArtist `json:"contributors"`
}

type dzTrack struct {
	ID            int64     `json:"id"`
	Title         string    `json:"title"`
	Duration      int       `json:"duration"`
	TrackPosition int       `json:"track_position"`
	DiskNumber    int       `json:"disk_number"`
	Artist        *dzArtist `json:"artist"`
}

type page[T any] struct {
	Data  []T    `json:"data"`
	Total int    `json:"total"`
	Next  string `json:"next"`
}

func sid(i int64) string { return strconv.FormatInt(i, 10) }

func artistImages(a dzArtist) []model.Image {
	u := a.PictureXL
	if u == "" {
		u = a.PictureBig
	}
	if u == "" || strings.Contains(u, "/artist//") { // Deezer's placeholder for artists without a picture
		return nil
	}
	return []model.Image{{Type: "poster", URL: u, Source: ids.SourceDeezer}}
}

// albumType maps Deezer's record_type to Lidarr's primary and secondary types.
func albumType(rt string) (string, []string) {
	switch strings.ToLower(rt) {
	case "single":
		return "Single", nil
	case "ep":
		return "EP", nil
	case "compile":
		return "Album", []string{"Compilation"}
	}
	return "Album", nil
}

func mapArtist(a dzArtist) (*model.Artist, error) {
	if a.ID == 0 || a.Name == "" {
		return nil, fmt.Errorf("deezer returned an artist without id or name")
	}
	id, err := ids.ForSource(ids.SourceDeezer, ids.Artist, sid(a.ID))
	if err != nil {
		return nil, err
	}
	out := &model.Artist{ID: id, Name: a.Name, SortName: a.Name, Images: artistImages(a),
		ProviderIDs: map[string]string{ids.SourceDeezer: sid(a.ID)}}
	if a.Link != "" {
		out.Links = []model.Link{{Type: "deezer", URL: a.Link}}
	}
	return out, nil
}

// GetArtist returns the artist with its discography (albums, EPs, singles and compilations).
func (p *Provider) GetArtist(ctx context.Context, pid string, opt providers.FetchOptions) (*model.Artist, error) {
	var a dzArtist
	if err := p.get(ctx, "/artist/"+url.PathEscape(pid), nil, &a); err != nil {
		return nil, err
	}
	out, err := mapArtist(a)
	if err != nil {
		return nil, err
	}
	out.Albums = []model.AlbumSummary{}
	out.AlbumsComplete = true
	seen := map[int64]bool{}
	for index := 0; index < p.MaxAlbums; {
		if opt.Expired() {
			out.AlbumsComplete = false
			break
		}
		var pg page[dzAlbum]
		if err := p.get(ctx, "/artist/"+url.PathEscape(pid)+"/albums", url.Values{"limit": {"100"}, "index": {strconv.Itoa(index)}}, &pg); err != nil {
			return nil, err
		}
		for _, al := range pg.Data {
			if seen[al.ID] {
				continue
			}
			seen[al.ID] = true
			out.Albums = append(out.Albums, summary(al))
		}
		index += len(pg.Data)
		if len(pg.Data) == 0 || pg.Next == "" || index >= pg.Total {
			break
		}
	}
	return out, nil
}

func summary(al dzAlbum) model.AlbumSummary {
	t, sec := albumType(al.RecordType)
	return model.AlbumSummary{
		ID: ids.Generate(ids.SourceDeezer, ids.Album, sid(al.ID)), ProviderID: sid(al.ID), Title: al.Title,
		Type: t, SecondaryTypes: sec, ReleaseStatuses: []string{"Official"}, ReleaseDate: providers.FullDate(al.ReleaseDate),
		TrackCount: al.NbTracks,
	}
}

// GetAlbum returns the album as one release with its tracks.
func (p *Provider) GetAlbum(ctx context.Context, pid string, opt providers.FetchOptions) (*model.Album, error) {
	var al dzAlbum
	if err := p.get(ctx, "/album/"+url.PathEscape(pid), nil, &al); err != nil {
		return nil, err
	}
	if al.Artist == nil || al.Artist.ID == 0 {
		return nil, fmt.Errorf("deezer album %s has no artist", pid)
	}
	var tracks []dzTrack
	for index := 0; index < 2000; {
		var pg page[dzTrack]
		if err := p.get(ctx, "/album/"+url.PathEscape(pid)+"/tracks", url.Values{"limit": {"100"}, "index": {strconv.Itoa(index)}}, &pg); err != nil {
			return nil, err
		}
		tracks = append(tracks, pg.Data...)
		index += len(pg.Data)
		if len(pg.Data) == 0 || pg.Next == "" || index >= pg.Total {
			break
		}
	}
	return mapAlbum(al, tracks)
}

func mapAlbum(al dzAlbum, tracks []dzTrack) (*model.Album, error) {
	albumPID := sid(al.ID)
	artistID := ids.Generate(ids.SourceDeezer, ids.Artist, sid(al.Artist.ID))
	t, sec := albumType(al.RecordType)
	out := &model.Album{
		ID: ids.Generate(ids.SourceDeezer, ids.Album, albumPID), Title: al.Title, Type: t, SecondaryTypes: sec,
		ReleaseDate: providers.PadDate(al.ReleaseDate), ArtistID: artistID,
		Artists:     []model.ArtistRef{{ID: artistID, ProviderID: sid(al.Artist.ID), Name: al.Artist.Name, SortName: al.Artist.Name}},
		ProviderIDs: map[string]string{ids.SourceDeezer: albumPID},
	}
	for _, g := range al.Genres.Data {
		out.Genres = providers.AppendUnique(out.Genres, g.Name)
	}
	cover := al.CoverXL
	if cover == "" {
		cover = al.CoverBig
	}
	if cover != "" {
		out.Images = []model.Image{{Type: "cover", URL: cover, Source: ids.SourceDeezer}}
	}
	if al.Link != "" {
		out.Links = []model.Link{{Type: "deezer", URL: al.Link}}
	}
	rel := model.Release{ID: ids.Generate(ids.SourceDeezer, ids.Release, albumPID), Title: al.Title, Status: "Official",
		ReleaseDate: out.ReleaseDate}
	if al.Label != "" {
		rel.Label = []string{al.Label}
	}
	media := map[int]bool{}
	for i, tr := range tracks {
		disc := tr.DiskNumber
		if disc <= 0 {
			disc = 1
		}
		pos := tr.TrackPosition
		if pos <= 0 {
			pos = i + 1
		}
		media[disc] = true
		trackArtist := artistID
		if tr.Artist != nil && tr.Artist.ID != 0 && tr.Artist.ID != al.Artist.ID {
			trackArtist = ids.Generate(ids.SourceDeezer, ids.Artist, sid(tr.Artist.ID))
		}
		rel.Tracks = append(rel.Tracks, model.Track{
			ID:          ids.Generate(ids.SourceDeezer, ids.Track, sid(tr.ID)),
			RecordingID: ids.Generate(ids.SourceDeezer, ids.Recording, sid(tr.ID)),
			ArtistID:    trackArtist, Title: tr.Title, Number: strconv.Itoa(pos), Position: pos, MediumNumber: disc,
			DurationMs: tr.Duration * 1000,
		})
	}
	for d := 1; d <= len(media); d++ {
		rel.Media = append(rel.Media, model.Medium{Position: d, Format: "Digital Media"})
	}
	out.Releases = []model.Release{rel}
	return out, nil
}

func (p *Provider) SearchArtists(ctx context.Context, query string, limit int) ([]model.ArtistSearchResult, error) {
	var pg page[dzArtist]
	if err := p.get(ctx, "/search/artist", url.Values{"q": {query}, "limit": {strconv.Itoa(limit)}}, &pg); err != nil {
		return nil, err
	}
	var out []model.ArtistSearchResult
	for i, a := range pg.Data {
		m, err := mapArtist(a)
		if err != nil {
			continue
		}
		out = append(out, model.ArtistSearchResult{Artist: *m, Score: 100 - i})
	}
	return out, nil
}

func (p *Provider) SearchAlbums(ctx context.Context, query, artist string, limit int) ([]model.AlbumSearchResult, error) {
	q := query
	if artist != "" {
		q = artist + " " + query // the documented artist:"" album:"" syntax returns nothing for albums
	}
	var pg page[dzAlbum]
	if err := p.get(ctx, "/search/album", url.Values{"q": {q}, "limit": {strconv.Itoa(limit)}}, &pg); err != nil {
		return nil, err
	}
	var out []model.AlbumSearchResult
	for i, al := range pg.Data {
		if al.Artist == nil || al.Artist.ID == 0 {
			continue
		}
		out = append(out, model.AlbumSearchResult{
			AlbumID: ids.Generate(ids.SourceDeezer, ids.Album, sid(al.ID)), ProviderID: sid(al.ID), Title: al.Title,
			ArtistID: ids.Generate(ids.SourceDeezer, ids.Artist, sid(al.Artist.ID)), ArtistName: al.Artist.Name, Score: 100 - i,
		})
	}
	return out, nil
}
