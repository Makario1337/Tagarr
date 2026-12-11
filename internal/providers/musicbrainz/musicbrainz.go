// Package musicbrainz is the MusicBrainz ws/2 adapter (public API or a self-hosted mirror).
package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
)

const DefaultBaseURL = "https://musicbrainz.org/ws/2"

const (
	incArtist       = "aliases+genres+tags+ratings+url-rels"
	incRGBrowse     = "artist-credits+ratings+url-rels"
	incRelStatus    = "release-groups+url-rels"
	incRG           = "artist-credits+genres+tags+ratings+url-rels+aliases"
	incReleaseBrows = "recordings+media+artist-credits+labels+url-rels"
)

// Provider talks to a MusicBrainz ws/2 endpoint.
type Provider struct {
	BaseURL string
	Client  *httpx.Client
	Log     *slog.Logger
	// MaxStatusLookups bounds the per-release-group fallback lookups for statuses in one artist fetch.
	MaxStatusLookups int
}

func New(baseURL string, client *httpx.Client, log *slog.Logger) *Provider {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if log == nil {
		log = slog.Default()
	}
	return &Provider{BaseURL: strings.TrimRight(baseURL, "/"), Client: client, Log: log, MaxStatusLookups: 10}
}

func (p *Provider) Name() string { return ids.SourceMusicBrainz }

func (p *Provider) get(ctx context.Context, path string, q url.Values, out any) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("fmt", "json")
	return p.Client.GetJSON(ctx, p.BaseURL+path+"?"+q.Encode(), nil, out)
}

func (p *Provider) Test(ctx context.Context) error {
	var a mbArtist
	// Portishead: a small, stable entity.
	return p.get(ctx, "/artist/8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11", nil, &a)
}

// ---------------------------------------------------------------- artist

func (p *Provider) GetArtist(ctx context.Context, mbid string, opt providers.FetchOptions) (*model.Artist, error) {
	var a mbArtist
	if err := p.get(ctx, "/artist/"+mbid, url.Values{"inc": {incArtist}}, &a); err != nil {
		return nil, err
	}
	artist, err := MapArtist(a)
	if err != nil {
		return nil, err
	}
	// The artist may have been merged: browse by the ID MusicBrainz returned.
	id := artist.ID

	var rgs []mbReleaseGroup
	complete := true
	if err := p.browse(ctx, "/release-group", url.Values{"artist": {id}, "inc": {incRGBrowse}}, opt, func(raw json.RawMessage) (int, int, error) {
		var page mbRGBrowse
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, 0, err
		}
		rgs = append(rgs, page.ReleaseGroups...)
		return len(page.ReleaseGroups), page.Count, nil
	}); err != nil {
		if !errors.Is(err, errBudget) {
			return nil, err
		}
		complete = false
	}

	var releases []mbRelease
	if err := p.browse(ctx, "/release", url.Values{"artist": {id}, "inc": {incRelStatus}}, opt, func(raw json.RawMessage) (int, int, error) {
		var page mbReleaseBrowse
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, 0, err
		}
		releases = append(releases, page.Releases...)
		return len(page.Releases), page.Count, nil
	}); err != nil {
		if !errors.Is(err, errBudget) {
			return nil, err
		}
		complete = false
	}
	statuses := CollectStatuses(releases)
	refs := CollectRefs(releases)

	// Release groups whose releases aren't credited to this artist: look their statuses up directly (bounded).
	lookups := 0
	for _, rg := range rgs {
		if !primaryArtistIs(rg.ArtistCredit, id) || len(statuses[rg.ID]) > 0 {
			continue
		}
		if lookups >= p.MaxStatusLookups || opt.Expired() {
			complete = false
			break
		}
		lookups++
		var full mbReleaseGroup
		if err := p.get(ctx, "/release-group/"+rg.ID, url.Values{"inc": {"releases"}}, &full); err != nil {
			if errors.Is(err, httpx.ErrNotFound) {
				continue
			}
			return nil, err
		}
		for _, r := range full.Releases {
			if r.Status != nil {
				statuses[rg.ID] = providers.AppendUnique(statuses[rg.ID], *r.Status)
			}
		}
	}

	artist.Albums = MapDiscography(id, rgs, statuses, p.Log)
	for i := range artist.Albums {
		artist.Albums[i].Refs = MergeRefs(artist.Albums[i].Refs, refs[artist.Albums[i].ID])
	}
	artist.AlbumsComplete = complete
	return artist, nil
}

var errBudget = errors.New("fetch budget exhausted")

// browse pages through a browse endpoint. handle returns (items in page, total count).
func (p *Provider) browse(ctx context.Context, path string, q url.Values, opt providers.FetchOptions, handle func(json.RawMessage) (int, int, error)) error {
	offset := 0
	for {
		if offset > 0 && opt.Expired() {
			return errBudget
		}
		q.Set("limit", "100")
		q.Set("offset", strconv.Itoa(offset))
		var raw json.RawMessage
		if err := p.get(ctx, path, q, &raw); err != nil {
			return err
		}
		n, total, err := handle(raw)
		if err != nil {
			return fmt.Errorf("browse %s: %w", path, err)
		}
		// Pages that carry tracklists are capped by track count, so advance by what came back.
		offset += n
		if n == 0 || offset >= total {
			return nil
		}
	}
}

// MapArtist converts a MusicBrainz artist lookup into the model (without discography).
func MapArtist(a mbArtist) (*model.Artist, error) {
	id, err := ids.ForSource(ids.SourceMusicBrainz, ids.Artist, a.ID)
	if err != nil {
		return nil, err
	}
	out := &model.Artist{
		ID:             id,
		Name:           a.Name,
		SortName:       a.SortName,
		Disambiguation: a.Disambiguation,
		Status:         "active",
		Rating:         mapRating(a.Rating),
		ProviderIDs:    map[string]string{},
	}
	if a.Type != nil {
		out.Type = *a.Type
	}
	if a.LifeSpan.Ended {
		out.Status = "ended"
	}
	for _, al := range a.Aliases {
		if al.Type == nil || *al.Type == "Artist name" {
			out.Aliases = providers.AppendUnique(out.Aliases, al.Name)
		}
	}
	out.Genres = mapGenres(a.Genres)
	out.Links, out.ProviderIDs = mapRelations(a.Relations, "artist")
	return out, nil
}

func mapRating(r *mbRating) *model.Rating {
	if r == nil {
		return nil
	}
	out := &model.Rating{Count: r.Votes}
	if r.Value != nil {
		v := math.Round(*r.Value*2*10) / 10
		out.Value = &v
	}
	return out
}

func mapGenres(g []mbNamed) []string {
	gs := append([]mbNamed(nil), g...)
	sort.SliceStable(gs, func(i, j int) bool {
		if gs[i].Count != gs[j].Count {
			return gs[i].Count > gs[j].Count
		}
		return gs[i].Name < gs[j].Name
	})
	var out []string
	for _, x := range gs {
		out = providers.AppendUnique(out, providers.InitCap(x.Name))
	}
	return out
}

var (
	reDiscogs = regexp.MustCompile(`discogs\.com/(?:[a-z]{2}/)?(artist|master|release)/(\d+)`)
	reDeezer  = regexp.MustCompile(`deezer\.com/(?:[a-z]{2}/)?(artist|album)/(\d+)`)
	reSpotify = regexp.MustCompile(`open\.spotify\.com/(?:intl-[a-z-]+/)?(artist|album)/([A-Za-z0-9]+)`)
	reLastFM  = regexp.MustCompile(`last\.fm/(?:[a-z]{2}/)?music/([^/?#]+)`)
)

// mapRelations turns url-rels into links and extracts IDs of the same entity on other providers.
// kind is "artist" or "album".
func mapRelations(rels []mbRelation, kind string) ([]model.Link, map[string]string) {
	var links []model.Link
	pids := map[string]string{}
	for _, r := range rels {
		if r.URL == nil || r.URL.Resource == "" {
			continue
		}
		u := r.URL.Resource
		links = append(links, model.Link{Type: providers.LinkLabel(u), URL: u})
		if m := reDiscogs.FindStringSubmatch(u); m != nil {
			if kind == "artist" && m[1] == "artist" {
				pids[ids.SourceDiscogs] = m[2]
			} else if kind == "album" && m[1] == "master" {
				pids[ids.SourceDiscogs] = "m" + m[2] // the Discogs adapter's album ID format
			}
		}
		if m := reDeezer.FindStringSubmatch(u); m != nil && m[1] == kind {
			pids[ids.SourceDeezer] = m[2]
		}
		if m := reSpotify.FindStringSubmatch(u); m != nil && m[1] == kind {
			pids[ids.SourceSpotify] = m[2]
		}
		if m := reLastFM.FindStringSubmatch(u); m != nil && kind == "artist" {
			if name, err := url.PathUnescape(strings.ReplaceAll(m[1], "+", " ")); err == nil {
				pids[ids.SourceLastFM] = name
			}
		}
	}
	return links, pids
}

func primaryArtistIs(ac []mbArtistCredit, artistID string) bool {
	return len(ac) > 0 && strings.EqualFold(ac[0].Artist.ID, artistID)
}

// CollectStatuses maps release-group ID → distinct release statuses of the given releases.
func CollectStatuses(releases []mbRelease) map[string][]string {
	out := map[string][]string{}
	for _, r := range releases {
		if r.ReleaseGroup == nil || r.Status == nil || *r.Status == "" {
			continue
		}
		out[r.ReleaseGroup.ID] = providers.AppendUnique(out[r.ReleaseGroup.ID], *r.Status)
	}
	return out
}

// AlbumRefs extracts IDs of the same album on other providers from url-rels (release group or release).
func AlbumRefs(rels []mbRelation) map[string][]string {
	var out map[string][]string
	add := func(k, v string) {
		if out == nil {
			out = map[string][]string{}
		}
		out[k] = providers.AppendUnique(out[k], v)
	}
	for _, r := range rels {
		if r.URL == nil {
			continue
		}
		u := r.URL.Resource
		if m := reDiscogs.FindStringSubmatch(u); m != nil && m[1] != "artist" {
			add("discogs-"+m[1], m[2])
		}
		if m := reDeezer.FindStringSubmatch(u); m != nil && m[1] == "album" {
			add(ids.SourceDeezer, m[2])
		}
		if m := reSpotify.FindStringSubmatch(u); m != nil && m[1] == "album" {
			add(ids.SourceSpotify, m[2])
		}
	}
	return out
}

// CollectRefs maps release-group (served) ID → provider IDs linked from its releases.
func CollectRefs(releases []mbRelease) map[string]map[string][]string {
	out := map[string]map[string][]string{}
	for _, r := range releases {
		if r.ReleaseGroup == nil {
			continue
		}
		if refs := AlbumRefs(r.Relations); refs != nil {
			id := strings.ToLower(r.ReleaseGroup.ID)
			out[id] = MergeRefs(out[id], refs)
		}
	}
	return out
}

// MergeRefs adds b's IDs to a.
func MergeRefs(a, b map[string][]string) map[string][]string {
	for k, l := range b {
		if a == nil {
			a = map[string][]string{}
		}
		for _, v := range l {
			a[k] = providers.AppendUnique(a[k], v)
		}
	}
	return a
}

// MapDiscography builds the artist's album list like the official server: release groups whose artist credit
// has this artist at position 0, with their release statuses.
func MapDiscography(artistID string, rgs []mbReleaseGroup, statuses map[string][]string, log *slog.Logger) []model.AlbumSummary {
	out := []model.AlbumSummary{}
	seen := map[string]bool{}
	for _, rg := range rgs {
		if !primaryArtistIs(rg.ArtistCredit, artistID) || seen[rg.ID] {
			continue
		}
		id, err := ids.ForSource(ids.SourceMusicBrainz, ids.Album, rg.ID)
		if err != nil {
			if log != nil {
				log.Error("skipping release group with invalid MBID", "id", rg.ID, "err", err)
			}
			continue
		}
		seen[rg.ID] = true
		st := append([]string(nil), statuses[rg.ID]...)
		sort.Strings(st)
		out = append(out, model.AlbumSummary{
			ID:              id,
			ProviderID:      id,
			Title:           rg.Title,
			Type:            primaryType(rg.PrimaryType),
			SecondaryTypes:  sortedCopy(rg.SecondaryTypes),
			ReleaseStatuses: st,
			ReleaseDate:     providers.FullDate(rg.FirstReleaseDate),
			Disambiguation:  rg.Disambiguation,
			Refs:            AlbumRefs(rg.Relations),
		})
	}
	return out
}

func primaryType(t *string) string {
	if t == nil || *t == "" {
		return "Other"
	}
	return *t
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------- album

func (p *Provider) GetAlbum(ctx context.Context, rgid string, opt providers.FetchOptions) (*model.Album, error) {
	var rg mbReleaseGroup
	if err := p.get(ctx, "/release-group/"+rgid, url.Values{"inc": {incRG}}, &rg); err != nil {
		return nil, err
	}
	var releases []mbRelease
	if err := p.browse(ctx, "/release", url.Values{"release-group": {rg.ID}, "inc": {incReleaseBrows}}, opt, func(raw json.RawMessage) (int, int, error) {
		var page mbReleaseBrowse
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, 0, err
		}
		releases = append(releases, page.Releases...)
		return len(page.Releases), page.Count, nil
	}); err != nil && !errors.Is(err, errBudget) {
		return nil, err
	}
	return MapAlbum(rg, releases, p.Log)
}

// MapAlbum converts a release-group lookup plus its releases (with tracklists) into the model.
func MapAlbum(rg mbReleaseGroup, releases []mbRelease, log *slog.Logger) (*model.Album, error) {
	id, err := ids.ForSource(ids.SourceMusicBrainz, ids.Album, rg.ID)
	if err != nil {
		return nil, err
	}
	if len(rg.ArtistCredit) == 0 {
		return nil, fmt.Errorf("release group %s has no artist credit", rg.ID)
	}
	artistID, err := ids.ForSource(ids.SourceMusicBrainz, ids.Artist, rg.ArtistCredit[0].Artist.ID)
	if err != nil {
		return nil, err
	}
	a := &model.Album{
		ID:             id,
		Title:          rg.Title,
		Disambiguation: rg.Disambiguation,
		Type:           primaryType(rg.PrimaryType),
		SecondaryTypes: sortedCopy(rg.SecondaryTypes),
		ReleaseDate:    providers.PadDate(rg.FirstReleaseDate),
		Genres:         mapGenres(rg.Genres),
		Rating:         mapRating(rg.Rating),
		ArtistID:       artistID,
	}
	a.Links, a.ProviderIDs = mapRelations(rg.Relations, "album")
	a.Refs = AlbumRefs(rg.Relations)
	for _, r := range releases {
		a.Refs = MergeRefs(a.Refs, AlbumRefs(r.Relations))
	}
	for _, al := range rg.Aliases {
		if al.Type == nil || *al.Type == "Release group name" {
			a.Aliases = providers.AppendUnique(a.Aliases, al.Name)
		}
	}

	artists := map[string]bool{}
	addArtist := func(ac mbArtistCredit) string {
		aid, err := ids.ForSource(ids.SourceMusicBrainz, ids.Artist, ac.Artist.ID)
		if err != nil {
			return ""
		}
		if !artists[aid] {
			artists[aid] = true
			a.Artists = append(a.Artists, model.ArtistRef{ID: aid, ProviderID: aid, Name: ac.Artist.Name, SortName: ac.Artist.SortName})
		}
		return aid
	}
	addArtist(rg.ArtistCredit[0])

	var coverRelease *mbRelease
	for i := range releases {
		r := &releases[i]
		rid, err := ids.ForSource(ids.SourceMusicBrainz, ids.Release, r.ID)
		if err != nil {
			if log != nil {
				log.Error("skipping release with invalid MBID", "id", r.ID, "err", err)
			}
			continue
		}
		rel := model.Release{
			ID:             rid,
			Title:          r.Title,
			Disambiguation: r.Disambiguation,
			ReleaseDate:    providers.PadDate(r.Date),
		}
		if r.Status != nil {
			rel.Status = *r.Status
		}
		for _, ev := range r.ReleaseEvents {
			if ev.Area != nil {
				rel.Country = providers.AppendUnique(rel.Country, ev.Area.Name)
			}
		}
		for _, li := range r.LabelInfo {
			if li.Label != nil && li.Label.Name != "" {
				rel.Label = append(rel.Label, li.Label.Name) // duplicates kept, like the live server
			}
		}
		sort.Strings(rel.Label)
		for _, m := range r.Media {
			med := model.Medium{Position: m.Position, Name: m.Title}
			if m.Format != nil {
				med.Format = *m.Format
			}
			rel.Media = append(rel.Media, med)
			for _, t := range m.Tracks {
				if t.Recording.Video {
					continue
				}
				tid, err1 := ids.ForSource(ids.SourceMusicBrainz, ids.Track, t.ID)
				recid, err2 := ids.ForSource(ids.SourceMusicBrainz, ids.Recording, t.Recording.ID)
				if err1 != nil || err2 != nil {
					if log != nil {
						log.Error("skipping track with invalid MBID", "track", t.ID, "recording", t.Recording.ID)
					}
					continue
				}
				credit := t.ArtistCredit
				if len(credit) == 0 {
					credit = t.Recording.ArtistCredit
				}
				if len(credit) == 0 {
					credit = r.ArtistCredit
				}
				trackArtist := artistID
				if len(credit) > 0 {
					if aid := addArtist(credit[0]); aid != "" {
						trackArtist = aid
					}
				}
				dur := 0
				if t.Length != nil {
					dur = *t.Length
				} else if t.Recording.Length != nil {
					dur = *t.Recording.Length
				}
				rel.Tracks = append(rel.Tracks, model.Track{
					ID:           tid,
					RecordingID:  recid,
					ArtistID:     trackArtist,
					Title:        t.Title,
					Number:       t.Number,
					Position:     t.Position,
					MediumNumber: m.Position,
					DurationMs:   dur,
				})
			}
		}
		a.Releases = append(a.Releases, rel)
		if r.CoverArtArchive.Front && betterCover(r, coverRelease) {
			coverRelease = r
		}
	}
	if coverRelease != nil {
		a.Images = append(a.Images, model.Image{
			Type:   "cover",
			URL:    "https://coverartarchive.org/release/" + coverRelease.ID + "/front-1200",
			Source: ids.SourceMusicBrainz,
		})
	}
	return a, nil
}

// betterCover prefers official releases, then the earliest date.
func betterCover(r, cur *mbRelease) bool {
	if cur == nil {
		return true
	}
	off := func(x *mbRelease) bool { return x.Status != nil && *x.Status == "Official" }
	if off(r) != off(cur) {
		return off(r)
	}
	rd, cd := providers.PadDate(r.Date), providers.PadDate(cur.Date)
	if rd == "" {
		return false
	}
	return cd == "" || rd < cd
}

// ---------------------------------------------------------------- search

// luceneEscape escapes Lucene query syntax so user input is matched literally.
func luceneEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\/`, r) {
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (p *Provider) SearchArtists(ctx context.Context, query string, limit int) ([]model.ArtistSearchResult, error) {
	var res mbArtistSearch
	if err := p.get(ctx, "/artist", url.Values{"query": {luceneEscape(query)}, "limit": {strconv.Itoa(limit)}}, &res); err != nil {
		return nil, err
	}
	return MapArtistSearch(res, p.Log), nil
}

func MapArtistSearch(res mbArtistSearch, log *slog.Logger) []model.ArtistSearchResult {
	var out []model.ArtistSearchResult
	for _, a := range res.Artists {
		m, err := MapArtist(a)
		if err != nil {
			if log != nil {
				log.Error("skipping search result", "id", a.ID, "err", err)
			}
			continue
		}
		if len(m.Genres) == 0 {
			// Search results carry tags, not genres; use the most-voted tags as a hint.
			m.Genres = mapGenres(a.Tags)
			if len(m.Genres) > 5 {
				m.Genres = m.Genres[:5]
			}
		}
		out = append(out, model.ArtistSearchResult{Artist: *m, Score: a.Score})
	}
	return out
}

func (p *Provider) SearchAlbums(ctx context.Context, query, artist string, limit int) ([]model.AlbumSearchResult, error) {
	q := "releasegroup:(" + luceneEscape(query) + ")"
	if strings.TrimSpace(artist) != "" {
		q += " AND artist:(" + luceneEscape(artist) + ")"
	}
	var res mbRGSearch
	if err := p.get(ctx, "/release-group", url.Values{"query": {q}, "limit": {strconv.Itoa(limit)}}, &res); err != nil {
		return nil, err
	}
	var out []model.AlbumSearchResult
	for _, rg := range res.ReleaseGroups {
		id, err := ids.ForSource(ids.SourceMusicBrainz, ids.Album, rg.ID)
		if err != nil || len(rg.ArtistCredit) == 0 {
			continue
		}
		aid, err := ids.ForSource(ids.SourceMusicBrainz, ids.Artist, rg.ArtistCredit[0].Artist.ID)
		if err != nil {
			continue
		}
		out = append(out, model.AlbumSearchResult{AlbumID: id, ProviderID: id, Title: rg.Title, ArtistID: aid, Score: rg.Score})
	}
	return out, nil
}

// AlbumsForRecording returns release-group IDs containing the recording.
func (p *Provider) AlbumsForRecording(ctx context.Context, recordingID string) ([]string, error) {
	var rec mbRecording
	if err := p.get(ctx, "/recording/"+recordingID, url.Values{"inc": {"releases+release-groups"}}, &rec); err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rec.Releases {
		if r.ReleaseGroup != nil {
			if id, err := ids.ForSource(ids.SourceMusicBrainz, ids.Album, r.ReleaseGroup.ID); err == nil {
				out = providers.AppendUnique(out, id)
			}
		}
	}
	return out, nil
}
