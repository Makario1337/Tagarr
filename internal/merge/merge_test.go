package merge

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"tagarr/internal/model"
)

func ov(kv ...any) Overrides {
	o := Overrides{}
	for i := 0; i < len(kv); i += 2 {
		b, err := json.Marshal(kv[i+1])
		if err != nil {
			panic(err)
		}
		o[kv[i].(string)] = b
	}
	return o
}

func f(v float64) *float64 { return &v }

var (
	mbArtist = model.Artist{
		ID: "a1", Name: "Portishead", SortName: "Portishead", Disambiguation: "UK trip-hop", Overview: "",
		Type: "Group", Status: "active", Genres: []string{"trip hop"}, Aliases: []string{"Portis"},
		Links:  []model.Link{{Type: "discogs", URL: "https://www.discogs.com/artist/1"}},
		Images: []model.Image{{Type: "poster", URL: "https://mb/poster.jpg"}},
		Rating: &model.Rating{Count: 3, Value: f(8)},
		Albums: []model.AlbumSummary{
			{ID: "al1", Title: "Dummy", Type: "Album", ReleaseStatuses: []string{"Official"}, ReleaseDate: "1994-08-22"},
			{ID: "al2", Title: "Glory Times", Type: "Album", SecondaryTypes: []string{"Live"}, ReleaseStatuses: []string{"Official"}},
			{ID: "al3", Title: "Numb", Type: "Single", ReleaseStatuses: []string{"Official"}},
			{ID: "AL4", Title: "Roseland", Type: "Album", SecondaryTypes: []string{"Live"}, ReleaseStatuses: []string{"Official"}},
		},
		AlbumsComplete: true,
		ProviderIDs:    map[string]string{"discogs": "1"},
	}
	deezerArtist = model.Artist{
		ID: "a1", Name: "PORTISHEAD (deezer)", Overview: "Bristol band.", Genres: []string{"Electronic"},
		Images:      []model.Image{{Type: "Poster", URL: "https://dz/poster.jpg"}, {Type: "fanart", URL: "https://dz/fanart.jpg"}, {Type: "logo", URL: ""}},
		Albums:      []model.AlbumSummary{{ID: "dz1", Title: "Dummy (Deezer)", Type: "Album"}},
		ProviderIDs: map[string]string{"deezer": "27", "discogs": "999"},
	}
)

func recs(as ...model.Artist) []Record[model.Artist] {
	names := []string{"musicbrainz", "deezer", "lastfm"}
	var out []Record[model.Artist]
	for i, a := range as {
		out = append(out, Record[model.Artist]{Provider: names[i], Data: a})
	}
	return out
}

func TestArtistProviderPriority(t *testing.T) {
	a, prov := Artist("a1", recs(mbArtist, deezerArtist), nil, "musicbrainz")
	if a.Name != "Portishead" || prov[FName] != "musicbrainz" {
		t.Errorf("name %q from %q", a.Name, prov[FName])
	}
	// Empty upstream values fall through to the next provider.
	if a.Overview != "Bristol band." || prov[FOverview] != "deezer" {
		t.Errorf("overview %q from %q", a.Overview, prov[FOverview])
	}
	// Lists come whole from one provider (no union).
	if !reflect.DeepEqual(a.Genres, []string{"trip hop"}) || prov[FGenres] != "musicbrainz" {
		t.Errorf("genres %v from %q", a.Genres, prov[FGenres])
	}
	// Discography from the first provider that has one.
	if len(a.Albums) != 4 || prov["albums"] != "musicbrainz" || !a.AlbumsComplete {
		t.Errorf("albums: %d from %q", len(a.Albums), prov["albums"])
	}
	if a.Rating == nil || *a.Rating.Value != 8 {
		t.Errorf("rating %+v", a.Rating)
	}
	// Provider IDs: higher priority wins on conflict, others are added.
	if a.ProviderIDs["discogs"] != "1" || a.ProviderIDs["deezer"] != "27" {
		t.Errorf("provider IDs %v", a.ProviderIDs)
	}
	// Reversed priority flips the descriptive winners, but name and discography stay with the origin provider.
	b, prov := Artist("a1", []Record[model.Artist]{{"deezer", deezerArtist}, {"musicbrainz", mbArtist}}, nil, "musicbrainz")
	if b.Name != mbArtist.Name || prov[FName] != "musicbrainz" || b.Albums[0].ID == "dz1" || prov["albums"] != "musicbrainz" {
		t.Errorf("reversed: %q %q %v", b.Name, prov[FName], b.Albums)
	}
	if b.Type != "Group" || prov[FType] != "musicbrainz" {
		t.Errorf("reversed type: %q %q", b.Type, prov[FType])
	}
	// Without an origin record (a manual entity), the highest priority record defines everything.
	c, prov := Artist("a1", []Record[model.Artist]{{"deezer", deezerArtist}, {"musicbrainz", mbArtist}}, nil, "manual")
	if c.Name != "PORTISHEAD (deezer)" || prov[FName] != "deezer" || c.Albums[0].ID != "dz1" {
		t.Errorf("no origin record: %q %q %v", c.Name, prov[FName], c.Albums)
	}
}

func TestWhitespaceIsEmpty(t *testing.T) {
	x := mbArtist
	x.Overview = "   "
	a, prov := Artist("a1", recs(x, deezerArtist), nil, "musicbrainz")
	if a.Overview != "Bristol band." || prov[FOverview] != "deezer" {
		t.Errorf("whitespace overview not skipped: %q %q", a.Overview, prov[FOverview])
	}
	none, prov := Artist("a1", nil, nil, "musicbrainz")
	if none.Name != "" || prov[FName] != SourceNone || none.Albums != nil {
		t.Errorf("no records: %+v %v", none, prov)
	}
}

func TestArtistOverridesWin(t *testing.T) {
	o := ov(FName, "Portishead!", FOverview, "Mine.", FGenres, []string{"a", "b"}, FStatus, "ended", FLinks, []model.Link{{Type: "home", URL: "https://x"}})
	a, prov := Artist("a1", recs(mbArtist, deezerArtist), o, "musicbrainz")
	if a.Name != "Portishead!" || prov[FName] != SourceOverride {
		t.Errorf("name %q %q", a.Name, prov[FName])
	}
	// A renamed artist must not keep the upstream sort name.
	if a.SortName != "Portishead!" {
		t.Errorf("sortName %q", a.SortName)
	}
	if a.Overview != "Mine." || a.Status != "ended" || !reflect.DeepEqual(a.Genres, []string{"a", "b"}) || len(a.Links) != 1 {
		t.Errorf("overrides not applied: %+v", a)
	}
	// An explicit sort name override is kept.
	a, prov = Artist("a1", recs(mbArtist), ov(FName, "The Portishead", FSortName, "Portishead, The"), "musicbrainz")
	if a.SortName != "Portishead, The" || prov[FSortName] != SourceOverride {
		t.Errorf("sortName override: %q", a.SortName)
	}
	// An override of an empty value is a real value (clears the upstream one).
	a, _ = Artist("a1", recs(mbArtist), ov(FDisambiguation, ""), "musicbrainz")
	if a.Disambiguation != "" {
		t.Errorf("empty override ignored: %q", a.Disambiguation)
	}
	// Manual artists: overrides only, no records.
	a, prov = Artist("m1", nil, ov(FName, "My Band", FType, "Group"), "musicbrainz")
	if a.Name != "My Band" || a.SortName != "My Band" || a.Type != "Group" || prov[FName] != SourceOverride {
		t.Errorf("manual: %+v %v", a, prov)
	}
}

func TestImages(t *testing.T) {
	a, prov := Artist("a1", recs(mbArtist, deezerArtist), nil, "musicbrainz")
	byType := map[string]model.Image{}
	for _, im := range a.Images {
		byType[strings.ToLower(im.Type)] = im
	}
	// Per type, the first provider that has it; URL-less images are ignored.
	if len(a.Images) != 2 || byType["poster"].URL != "https://mb/poster.jpg" || byType["poster"].Source != "musicbrainz" ||
		byType["fanart"].URL != "https://dz/fanart.jpg" || byType["fanart"].Source != "deezer" {
		t.Errorf("images %+v", a.Images)
	}
	if prov[FImages] != "musicbrainz,deezer" {
		t.Errorf("images provenance %q", prov[FImages])
	}
	// An override replaces the whole list and is marked manual.
	a, prov = Artist("a1", recs(mbArtist, deezerArtist), ov(FImages, []model.Image{{Type: "banner", URL: "https://me/b.png"}}), "musicbrainz")
	if len(a.Images) != 1 || a.Images[0].Source != "manual" || prov[FImages] != SourceOverride {
		t.Errorf("image override %+v", a.Images)
	}
	// An empty override list removes all images.
	a, _ = Artist("a1", recs(mbArtist), ov(FImages, []model.Image{}), "musicbrainz")
	if len(a.Images) != 0 {
		t.Errorf("empty image override: %+v", a.Images)
	}
}

func ids(list []model.AlbumSummary) string {
	var s []string
	for _, a := range list {
		s = append(s, a.ID)
	}
	return strings.Join(s, ",")
}

func TestApplyDiscography(t *testing.T) {
	base := mbArtist.Albums
	manual := []model.AlbumSummary{{ID: "m1", Title: "Demo tape", Type: "Album", ReleaseStatuses: []string{"Official"}}, {ID: "al1", Title: "dup"}}

	if got := ids(ApplyDiscography(base, manual, nil, nil)); got != "al1,al2,al3,AL4,m1" {
		t.Errorf("no filters: %s", got)
	}
	// Hidden albums (case-insensitive IDs).
	if got := ids(ApplyDiscography(base, manual, ov(FHiddenAlbums, []string{"al4", "M1"}), nil)); got != "al1,al2,al3" {
		t.Errorf("hidden: %s", got)
	}
	// Primary type exclusion.
	if got := ids(ApplyDiscography(base, nil, ov(FExcludePrimary, []string{"single"}), nil)); got != "al1,al2,AL4" {
		t.Errorf("exclude single: %s", got)
	}
	// Secondary type exclusion; "Studio" means no secondary types.
	if got := ids(ApplyDiscography(base, nil, ov(FExcludeSecondary, []string{"Live"}), nil)); got != "al1,al3" {
		t.Errorf("exclude live: %s", got)
	}
	if got := ids(ApplyDiscography(base, nil, ov(FExcludeSecondary, []string{"Studio"}), nil)); got != "al2,AL4" {
		t.Errorf("exclude studio: %s", got)
	}
	// Album overrides change the summary, and filters see the overridden values.
	albumOv := map[string]Overrides{
		"al3": ov(FTitle, "Numb (edit)", FType, "EP", FReleaseDate, "1994-06-01"),
		"al2": ov(FSecondaryTypes, []string{}),
		"al1": ov(FReleases, []model.Release{{ID: "r", Status: "Bootleg", Tracks: []model.Track{{ID: "t"}}}, {ID: "r2", Status: "Official"}}),
	}
	got := ApplyDiscography(base, nil, ov(FExcludePrimary, []string{"Single"}, FExcludeSecondary, []string{"live"}), albumOv)
	if ids(got) != "al1,al2,al3" {
		t.Fatalf("with album overrides: %s", ids(got))
	}
	if got[2].Title != "Numb (edit)" || got[2].Type != "EP" || got[2].ReleaseDate != "1994-06-01" {
		t.Errorf("summary override: %+v", got[2])
	}
	// Statuses are recomputed from an overridden track list (releases without tracks don't count).
	if !reflect.DeepEqual(got[0].ReleaseStatuses, []string{"Bootleg"}) {
		t.Errorf("statuses: %v", got[0].ReleaseStatuses)
	}
	// Never nil (Lidarr needs an array).
	if l := ApplyDiscography(nil, nil, nil, nil); l == nil {
		t.Error("nil discography")
	}
}

func TestReleaseStatuses(t *testing.T) {
	tr := []model.Track{{ID: "t"}}
	got := ReleaseStatuses([]model.Release{{Status: "Official", Tracks: tr}, {Status: "", Tracks: tr}, {Status: "Bootleg", Tracks: tr}, {Status: "Promotion"}})
	if !reflect.DeepEqual(got, []string{"Bootleg", "Official"}) {
		t.Errorf("statuses %v", got)
	}
}

func TestAlbum(t *testing.T) {
	tr := []model.Track{{ID: "t1", Title: "Mysterons"}}
	mb := model.Album{ID: "al1", Title: "Dummy", Type: "Album", SecondaryTypes: nil, ArtistID: "a1",
		Artists:  []model.ArtistRef{{ID: "a1", Name: "Portishead"}},
		Releases: []model.Release{{ID: "r1", Title: "Dummy", Status: "Official", Tracks: tr}}, ReleaseDate: "1994-08-22"}
	dz := model.Album{ID: "al1", Title: "Dummy (DZ)", Type: "Album", SecondaryTypes: []string{"Live"}, Overview: "Debut.", ArtistID: "a1",
		Artists:  []model.ArtistRef{{ID: "a1", Name: "Portishead"}, {ID: "a2", Name: "Guest"}},
		Releases: []model.Release{{ID: "r9", Title: "Dummy", Tracks: tr}},
		Images:   []model.Image{{Type: "cover", URL: "https://dz/c.jpg"}}}
	r := []Record[model.Album]{{"musicbrainz", mb}, {"deezer", dz}}

	a, prov := Album("al1", r, nil, "musicbrainz")
	if a.Title != "Dummy" || a.Overview != "Debut." || prov[FOverview] != "deezer" {
		t.Errorf("album fields: %+v", a)
	}
	// Studio (no secondary types) from the top provider must not fall through to deezer's ["Live"].
	if len(a.SecondaryTypes) != 0 || prov[FSecondaryTypes] != "musicbrainz" {
		t.Errorf("secondary types %v from %q", a.SecondaryTypes, prov[FSecondaryTypes])
	}
	// Track list and artists from the origin provider only (other providers' IDs would re-key Lidarr's tracks).
	if len(a.Releases) != 1 || a.Releases[0].ID != "r1" || prov[FReleases] != "musicbrainz" {
		t.Errorf("releases %+v", a.Releases)
	}
	if len(a.Artists) != 1 || a.ArtistID != "a1" {
		t.Errorf("artists %+v", a.Artists)
	}
	// A secondary provider ranked first still can't retitle the album or replace its tracks.
	b, prov := Album("al1", []Record[model.Album]{{"deezer", dz}, {"musicbrainz", mb}}, nil, "musicbrainz")
	if b.Title != "Dummy" || b.Releases[0].ID != "r1" || len(b.SecondaryTypes) != 0 || b.ReleaseDate != "1994-08-22" {
		t.Errorf("deezer first: %+v", b)
	}
	if b.Overview != "Debut." || prov[FTitle] != "musicbrainz" {
		t.Errorf("deezer first descriptive: %q %v", b.Overview, prov)
	}
	if len(a.Images) != 1 || a.Images[0].Source != "deezer" {
		t.Errorf("images %+v", a.Images)
	}

	edited := []model.Release{{ID: "r1", Title: "Dummy", Status: "Official", Tracks: []model.Track{{ID: "t1", Title: "Mysterons (edit)"}}}}
	a, prov = Album("al1", r, ov(FTitle, "Dummy!", FReleases, edited, FSecondaryTypes, []string{"Compilation"}, FReleaseDate, "1994-08-23"), "musicbrainz")
	if a.Title != "Dummy!" || a.Releases[0].Tracks[0].Title != "Mysterons (edit)" || prov[FReleases] != SourceOverride ||
		!reflect.DeepEqual(a.SecondaryTypes, []string{"Compilation"}) || a.ReleaseDate != "1994-08-23" {
		t.Errorf("album overrides: %+v %v", a, prov)
	}

	s := Summary(&a)
	if s.ID != "al1" || s.Title != "Dummy!" || !reflect.DeepEqual(s.ReleaseStatuses, []string{"Official"}) {
		t.Errorf("summary %+v", s)
	}
}

func TestOverridesGet(t *testing.T) {
	o := Overrides{"name": json.RawMessage(`123`)}
	var s string
	if ok, err := o.Get("name", &s); ok || err == nil {
		t.Error("type mismatch not reported")
	}
	if ok, err := o.Get("missing", &s); ok || err != nil {
		t.Error("missing field")
	}
}

func TestDiscographyReasons(t *testing.T) {
	manual := []model.AlbumSummary{{ID: "m1", Title: "Demo", Type: "Album"}}
	got := Discography(mbArtist.Albums, manual, ov(FHiddenAlbums, []string{"al1"}, FExcludePrimary, []string{"Single"}, FExcludeSecondary, []string{"Live"}), nil)
	want := map[string]string{"al1": "hidden", "al2": "secondary type Live", "al3": "type Single", "AL4": "secondary type Live", "m1": ""}
	if len(got) != 5 {
		t.Fatalf("%d entries", len(got))
	}
	for _, e := range got {
		if e.Excluded != want[e.ID] {
			t.Errorf("%s: %q, want %q", e.ID, e.Excluded, want[e.ID])
		}
		if e.Manual != (e.ID == "m1") {
			t.Errorf("%s: manual=%v", e.ID, e.Manual)
		}
	}
}
