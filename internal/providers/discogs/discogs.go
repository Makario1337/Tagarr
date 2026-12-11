// Package discogs reads artists, masters and releases from the Discogs API with a personal access token.
//
// A Discogs "album" is a master (all editions) or, for releases without a master, the release itself. Provider IDs
// carry the kind: "m123" (master) or "r456" (release), so they map onto MusicBrainz's discogs.com/master and
// discogs.com/release links.
package discogs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
)

const DefaultBaseURL = "https://api.discogs.com"

// ErrNoToken: no personal access token configured.
var ErrNoToken = errors.New("discogs: a personal access token is required")

type Provider struct {
	BaseURL string
	Token   string
	Client  *httpx.Client
	Log     *slog.Logger
	// MaxPages bounds the artist release pages (100 each) read per artist.
	MaxPages int
}

func New(token string, client *httpx.Client, log *slog.Logger) (*Provider, error) {
	if strings.TrimSpace(token) == "" {
		return nil, ErrNoToken
	}
	if log == nil {
		log = slog.Default()
	}
	return &Provider{BaseURL: DefaultBaseURL, Token: token, Client: client, Log: log, MaxPages: 20}, nil
}

func (p *Provider) Name() string { return ids.SourceDiscogs }

func (p *Provider) get(ctx context.Context, path string, q url.Values, out any) error {
	u := p.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return p.Client.GetJSON(ctx, u, map[string]string{"Authorization": "Discogs token=" + p.Token}, out)
}

func (p *Provider) Test(ctx context.Context) error {
	var id struct {
		Username string `json:"username"`
	}
	return p.get(ctx, "/oauth/identity", nil, &id)
}

// SplitID parses "m123"/"r456" into kind ("master"/"release") and number.
func SplitID(pid string) (kind, num string, err error) {
	if len(pid) < 2 {
		return "", "", fmt.Errorf("invalid Discogs ID %q", pid)
	}
	if _, err := strconv.ParseInt(pid[1:], 10, 64); err != nil {
		return "", "", fmt.Errorf("invalid Discogs ID %q", pid)
	}
	switch pid[0] {
	case 'm':
		return "master", pid[1:], nil
	case 'r':
		return "release", pid[1:], nil
	}
	return "", "", fmt.Errorf("invalid Discogs ID %q", pid)
}

type dgImage struct {
	Type string `json:"type"` // primary, secondary
	URI  string `json:"uri"`
}

type dgArtist struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`
	RealName       string    `json:"realname"`
	Profile        string    `json:"profile"`
	Images         []dgImage `json:"images"`
	URLs           []string  `json:"urls"`
	NameVariations []string  `json:"namevariations"`
	URI            string    `json:"uri"`
	Members        []struct {
		Name string `json:"name"`
	} `json:"members"`
}

type dgListEntry struct {
	ID          int64  `json:"id"`
	Type        string `json:"type"` // master, release
	MainRelease int64  `json:"main_release"`
	Role        string `json:"role"` // Main, Appearance, TrackAppearance, UnofficialRelease
	Title       string `json:"title"`
	Year        int    `json:"year"`
	Format      string `json:"format"`
	Artist      string `json:"artist"`
}

type dgTrack struct {
	Position string `json:"position"`
	Type     string `json:"type_"` // track, heading, index
	Title    string `json:"title"`
	Duration string `json:"duration"`
	Artists  []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"artists"`
}

type dgAlbum struct {
	ID       int64     `json:"id"`
	Title    string    `json:"title"`
	Year     int       `json:"year"`
	Released string    `json:"released"`
	Genres   []string  `json:"genres"`
	Styles   []string  `json:"styles"`
	Images   []dgImage `json:"images"`
	URI      string    `json:"uri"`
	Notes    string    `json:"notes"`
	Artists  []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"artists"`
	Tracklist []dgTrack `json:"tracklist"`
	Formats   []struct {
		Name         string   `json:"name"`
		Descriptions []string `json:"descriptions"`
	} `json:"formats"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	MainRelease int64 `json:"main_release"`
}

var (
	reNumSuffix = regexp.MustCompile(`\s+\(\d+\)$`)
	reMarkupRef = regexp.MustCompile(`\[(?:a|l|m|r)=([^\]]+)\]`)
	reMarkupID  = regexp.MustCompile(`\[(?:a|l|m|r)\d+\]`)
	reURLTag    = regexp.MustCompile(`\[url=[^\]]*\]([^\[]*)\[/url\]`)
	reFmtTag    = regexp.MustCompile(`\[/?[biu]\]`)
)

// CleanName drops Discogs' disambiguation suffix ("Low (2)" → "Low").
func CleanName(s string) string { return reNumSuffix.ReplaceAllString(strings.TrimSpace(s), "") }

// CleanProfile turns Discogs markup into plain text.
func CleanProfile(s string) string {
	s = reURLTag.ReplaceAllString(s, "$1")
	s = reMarkupRef.ReplaceAllStringFunc(s, func(m string) string { return CleanName(reMarkupRef.FindStringSubmatch(m)[1]) })
	s = reMarkupID.ReplaceAllString(s, "")
	s = reFmtTag.ReplaceAllString(s, "")
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

func images(imgs []dgImage, primary, secondary string) []model.Image {
	var out []model.Image
	for _, im := range imgs {
		if im.URI == "" {
			continue
		}
		t := secondary
		if im.Type == "primary" {
			t = primary
		}
		if t == "" {
			continue
		}
		out = append(out, model.Image{Type: t, URL: im.URI, Source: ids.SourceDiscogs})
	}
	return out
}

func mapArtist(a dgArtist) (*model.Artist, error) {
	if a.ID == 0 || a.Name == "" {
		return nil, fmt.Errorf("discogs returned an artist without id or name")
	}
	pid := strconv.FormatInt(a.ID, 10)
	id, err := ids.ForSource(ids.SourceDiscogs, ids.Artist, pid)
	if err != nil {
		return nil, err
	}
	name := CleanName(a.Name)
	out := &model.Artist{ID: id, Name: name, SortName: name, Overview: CleanProfile(a.Profile),
		Images: images(a.Images, "poster", "fanart"), ProviderIDs: map[string]string{ids.SourceDiscogs: pid}}
	if len(a.Members) > 0 {
		out.Type = "Group"
	} else if a.RealName != "" {
		out.Type = "Person"
	}
	for _, v := range a.NameVariations {
		if v != name {
			out.Aliases = providers.AppendUnique(out.Aliases, v)
		}
	}
	if a.URI != "" {
		out.Links = append(out.Links, model.Link{Type: "discogs", URL: a.URI})
	}
	for _, u := range a.URLs {
		if u = strings.TrimSpace(u); strings.HasPrefix(u, "http") {
			out.Links = append(out.Links, model.Link{Type: providers.LinkLabel(u), URL: u})
		}
	}
	return out, nil
}

// GetArtist returns the artist with its main masters and master-less releases.
func (p *Provider) GetArtist(ctx context.Context, pid string, opt providers.FetchOptions) (*model.Artist, error) {
	var a dgArtist
	if err := p.get(ctx, "/artists/"+url.PathEscape(pid), nil, &a); err != nil {
		return nil, err
	}
	out, err := mapArtist(a)
	if err != nil {
		return nil, err
	}
	albums := []model.AlbumSummary{}
	complete := true
	seenMaster := map[int64]bool{}
	for page := 1; page <= p.MaxPages; page++ {
		if opt.Expired() {
			complete = false
			break
		}
		var res struct {
			Pagination struct {
				Pages int `json:"pages"`
			} `json:"pagination"`
			Releases []dgListEntry `json:"releases"`
		}
		if err := p.get(ctx, "/artists/"+url.PathEscape(pid)+"/releases", url.Values{
			"sort": {"year"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}, &res); err != nil {
			return nil, err
		}
		for _, e := range res.Releases {
			if e.Role != "" && e.Role != "Main" {
				continue
			}
			if e.Type == "master" && seenMaster[e.ID] {
				continue
			}
			seenMaster[e.ID] = e.Type == "master"
			albums = append(albums, summary(e))
		}
		if page >= res.Pagination.Pages {
			break
		}
		if page == p.MaxPages {
			complete = false
		}
	}
	out.Albums, out.AlbumsComplete = albums, complete
	return out, nil
}

func listPID(e dgListEntry) string {
	if e.Type == "master" {
		return "m" + strconv.FormatInt(e.ID, 10)
	}
	return "r" + strconv.FormatInt(e.ID, 10)
}

// typeFromFormat guesses Lidarr's primary type from Discogs format descriptions ("CD, Album", "12\", EP").
func typeFromFormat(f string) (string, []string) {
	l := strings.ToLower(f)
	var sec []string
	if strings.Contains(l, "comp") {
		sec = append(sec, "Compilation")
	}
	switch {
	case strings.Contains(l, "single"):
		return "Single", sec
	case strings.Contains(l, " ep") || strings.HasPrefix(l, "ep") || strings.Contains(l, ", ep"):
		return "EP", sec
	case strings.Contains(l, "album") || strings.Contains(l, "lp"):
		return "Album", sec
	}
	return "", sec
}

func summary(e dgListEntry) model.AlbumSummary {
	t, sec := typeFromFormat(e.Format)
	date := ""
	if e.Year > 0 {
		date = fmt.Sprintf("%04d-01-01", e.Year)
	}
	pid := listPID(e)
	st := "Official"
	if e.Role == "UnofficialRelease" {
		st = "Bootleg"
	}
	return model.AlbumSummary{ID: ids.Generate(ids.SourceDiscogs, ids.Album, pid), ProviderID: pid, Title: e.Title,
		Type: t, SecondaryTypes: sec, ReleaseStatuses: []string{st}, ReleaseDate: date}
}

// GetAlbum returns a master (with its main release's track list) or a release.
func (p *Provider) GetAlbum(ctx context.Context, pid string, opt providers.FetchOptions) (*model.Album, error) {
	kind, num, err := SplitID(pid)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", httpx.ErrNotFound, err)
	}
	var al dgAlbum
	if err := p.get(ctx, "/"+kind+"s/"+num, nil, &al); err != nil {
		return nil, err
	}
	rel := al
	if kind == "master" && al.MainRelease != 0 {
		// The master has the track list but no formats or labels: take those from the main release.
		var main dgAlbum
		if err := p.get(ctx, "/releases/"+strconv.FormatInt(al.MainRelease, 10), nil, &main); err == nil {
			rel = main
		} else if !errors.Is(err, httpx.ErrNotFound) {
			return nil, err
		}
	}
	return mapAlbum(pid, al, rel)
}

func parseDuration(s string) int {
	parts := strings.Split(strings.TrimSpace(s), ":")
	total := 0
	for _, x := range parts {
		n, err := strconv.Atoi(x)
		if err != nil {
			return 0
		}
		total = total*60 + n
	}
	return total * 1000
}

var reDiscPos = regexp.MustCompile(`^(?:(\d+)[-.])?([A-Za-z]*)(\d*)`)

func mapAlbum(pid string, al, rel dgAlbum) (*model.Album, error) {
	if len(al.Artists) == 0 {
		return nil, fmt.Errorf("discogs %s has no artist", pid)
	}
	mainPID := strconv.FormatInt(al.Artists[0].ID, 10)
	artistID := ids.Generate(ids.SourceDiscogs, ids.Artist, mainPID)
	date := providers.PadDate(rel.Released)
	if date == "" && al.Year > 0 {
		date = fmt.Sprintf("%04d-01-01", al.Year)
	}
	var formats []string
	for _, f := range rel.Formats {
		formats = append(formats, f.Name)
		formats = append(formats, f.Descriptions...)
	}
	t, sec := typeFromFormat(strings.Join(formats, ", "))
	if t == "" {
		t = "Album"
	}
	out := &model.Album{
		ID: ids.Generate(ids.SourceDiscogs, ids.Album, pid), Title: al.Title, Type: t, SecondaryTypes: sec, ReleaseDate: date,
		ArtistID: artistID, Overview: CleanProfile(al.Notes),
		Artists:     []model.ArtistRef{{ID: artistID, ProviderID: mainPID, Name: CleanName(al.Artists[0].Name), SortName: CleanName(al.Artists[0].Name)}},
		Images:      images(al.Images, "cover", ""),
		ProviderIDs: map[string]string{ids.SourceDiscogs: pid},
	}
	for _, g := range append(append([]string{}, al.Genres...), al.Styles...) {
		out.Genres = providers.AppendUnique(out.Genres, g)
	}
	if al.URI != "" {
		out.Links = []model.Link{{Type: "discogs", URL: al.URI}}
	}
	release := model.Release{ID: ids.Generate(ids.SourceDiscogs, ids.Release, pid), Title: al.Title, Status: "Official", ReleaseDate: date}
	for _, l := range rel.Labels {
		release.Label = append(release.Label, CleanName(l.Name))
	}
	tracks := rel.Tracklist
	if len(tracks) == 0 {
		tracks = al.Tracklist
	}
	format := "CD"
	if len(rel.Formats) > 0 && rel.Formats[0].Name != "" {
		format = rel.Formats[0].Name
	}
	disc, lastSide, pos, discs := 1, "", 0, 1
	for i, tr := range tracks {
		if tr.Type != "" && tr.Type != "track" {
			continue
		}
		if m := reDiscPos.FindStringSubmatch(tr.Position); m != nil {
			switch {
			case m[1] != "": // "2-05"
				if d, _ := strconv.Atoi(m[1]); d != disc {
					disc, pos = d, 0
				}
			case m[2] != "" && m[2] != lastSide && lastSide != "" && (len(m[2]) == 1 && (m[2][0]-'A')%2 == 0):
				// vinyl sides: A/B = record 1, C/D = record 2
				disc, pos = disc+1, 0
			}
			if m[2] != "" {
				lastSide = m[2]
			}
		}
		pos++
		discs = max(discs, disc)
		key := fmt.Sprintf("%s:%d", pid, i)
		ta := artistID
		if len(tr.Artists) > 0 && tr.Artists[0].ID != 0 && tr.Artists[0].ID != al.Artists[0].ID {
			ta = ids.Generate(ids.SourceDiscogs, ids.Artist, strconv.FormatInt(tr.Artists[0].ID, 10))
		}
		release.Tracks = append(release.Tracks, model.Track{
			ID: ids.Generate(ids.SourceDiscogs, ids.Track, key), RecordingID: ids.Generate(ids.SourceDiscogs, ids.Recording, key),
			ArtistID: ta, Title: tr.Title, Number: tr.Position, Position: pos, MediumNumber: disc, DurationMs: parseDuration(tr.Duration),
		})
	}
	for d := 1; d <= discs; d++ {
		release.Media = append(release.Media, model.Medium{Position: d, Format: format})
	}
	out.Releases = []model.Release{release}
	return out, nil
}

type searchResult struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
	Year  string `json:"year"`
}

func (p *Provider) search(ctx context.Context, q url.Values) ([]searchResult, error) {
	var res struct {
		Results []searchResult `json:"results"`
	}
	if err := p.get(ctx, "/database/search", q, &res); err != nil {
		return nil, err
	}
	return res.Results, nil
}

func (p *Provider) SearchArtists(ctx context.Context, query string, limit int) ([]model.ArtistSearchResult, error) {
	res, err := p.search(ctx, url.Values{"q": {query}, "type": {"artist"}, "per_page": {strconv.Itoa(limit)}})
	if err != nil {
		return nil, err
	}
	var out []model.ArtistSearchResult
	for i, r := range res {
		pid := strconv.FormatInt(r.ID, 10)
		name := CleanName(r.Title)
		out = append(out, model.ArtistSearchResult{Score: 100 - i, Artist: model.Artist{
			ID: ids.Generate(ids.SourceDiscogs, ids.Artist, pid), Name: name, SortName: name,
			ProviderIDs: map[string]string{ids.SourceDiscogs: pid}}})
	}
	return out, nil
}

// SearchAlbums returns masters. Discogs titles read "Artist - Title"; the artist ID is resolved when fetched.
func (p *Provider) SearchAlbums(ctx context.Context, query, artist string, limit int) ([]model.AlbumSearchResult, error) {
	q := url.Values{"type": {"master"}, "per_page": {strconv.Itoa(limit)}}
	if artist != "" {
		q.Set("release_title", query)
		q.Set("artist", artist)
	} else {
		q.Set("q", query)
	}
	res, err := p.search(ctx, q)
	if err != nil {
		return nil, err
	}
	var out []model.AlbumSearchResult
	for i, r := range res {
		pid := "m" + strconv.FormatInt(r.ID, 10)
		an, title, ok := strings.Cut(r.Title, " - ")
		if !ok {
			title, an = r.Title, ""
		}
		out = append(out, model.AlbumSearchResult{AlbumID: ids.Generate(ids.SourceDiscogs, ids.Album, pid), ProviderID: pid,
			Title: title, ArtistName: CleanName(an), Score: 100 - i})
	}
	return out, nil
}
