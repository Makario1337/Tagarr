package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"tagarr/internal/db"
	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/match"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/store"
)

// fakeProv is a secondary provider (Deezer in these tests) backed by fakeMB's maps.
type fakeProv struct {
	*fakeMB
	name   string
	search []model.ArtistSearchResult
}

func (f *fakeProv) Name() string { return f.name }
func (f *fakeProv) SearchArtists(context.Context, string, int) ([]model.ArtistSearchResult, error) {
	return f.search, nil
}

// recQueue records what the service queues.
type recQueue struct {
	mu   sync.Mutex
	jobs []string
}

func (q *recQueue) EnqueueRefresh(_ context.Context, t, id, p string, _ int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobs = append(q.jobs, "refresh "+t+" "+id+" "+p)
	return nil
}
func (q *recQueue) EnqueueMatch(_ context.Context, t, id, p string, _ int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.jobs = append(q.jobs, "match "+t+" "+id+" "+p)
	return nil
}

var (
	dzArtist = ids.Generate(ids.SourceDeezer, ids.Artist, "1069")
	dzDummy  = ids.Generate(ids.SourceDeezer, ids.Album, "302127")
	dzLive   = ids.Generate(ids.SourceDeezer, ids.Album, "999")
	dzSingle = ids.Generate(ids.SourceDeezer, ids.Album, "555")
)

func deezerFake() *fakeProv {
	dzTrack := ids.Generate(ids.SourceDeezer, ids.Track, "3135553")
	dzRec := ids.Generate(ids.SourceDeezer, ids.Recording, "3135553")
	a := model.Artist{ID: dzArtist, Name: "Portishead", Overview: "Deezer biography.", AlbumsComplete: true,
		Images:      []model.Image{{Type: "poster", URL: "https://cdn.example/portishead.jpg"}},
		ProviderIDs: map[string]string{ids.SourceDeezer: "1069"},
		Albums: []model.AlbumSummary{
			{ID: dzDummy, ProviderID: "302127", Title: "Dummy", Type: "Album", ReleaseDate: "1994-08-22"},
			{ID: dzLive, ProviderID: "999", Title: "Roseland NYC Live", Type: "Album", SecondaryTypes: []string{"Live"}},
			{ID: dzSingle, ProviderID: "555", Title: "A Deezer-only Single", Type: "Single"},
		}}
	al := model.Album{ID: dzDummy, Title: "Dummy (Remastered)", Type: "Album", ReleaseDate: "2014-01-01", ArtistID: dzArtist,
		Images:  []model.Image{{Type: "cover", URL: "https://cdn.example/dummy.jpg"}},
		Genres:  []string{"Trip Hop"},
		Artists: []model.ArtistRef{{ID: dzArtist, ProviderID: "1069", Name: "Portishead"}},
		Releases: []model.Release{{ID: ids.Generate(ids.SourceDeezer, ids.Release, "302127"), Title: "Dummy (Remastered)",
			Media: []model.Medium{{Position: 1, Format: "Digital Media"}},
			Tracks: []model.Track{{ID: dzTrack, RecordingID: dzRec, ArtistID: dzArtist, Title: "Mysterons", Number: "1",
				Position: 1, MediumNumber: 1, DurationMs: 302000}}}}}
	return &fakeProv{name: ids.SourceDeezer, fakeMB: &fakeMB{
		artists: map[string]model.Artist{"1069": a},
		albums:  map[string]model.Album{"302127": al},
	}, search: []model.ArtistSearchResult{{Artist: a}}}
}

func newMatchSvc(t *testing.T) (*Service, *fakeProv, *fakeProv, *recQueue) {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := store.New(d)
	_ = st.SetSetting(ctx, "recent_tracking_since", "1000")
	mb := newFake()
	// MusicBrainz links the artist and Dummy to Deezer.
	a := mb.artists[artistMBID]
	a.ProviderIDs = map[string]string{ids.SourceDeezer: "1069"}
	a.Albums[0].Refs = map[string][]string{ids.SourceDeezer: {"302127"}}
	mb.artists[artistMBID] = a
	dz := deezerFake()
	mbp := &fakeProv{name: ids.SourceMusicBrainz, fakeMB: mb}
	reg := providers.NewRegistry(providers.Entry{Provider: mbp, Enabled: true, Priority: 0},
		providers.Entry{Provider: dz, Enabled: true, Priority: 1})
	svc, err := New(st, reg, slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	q := &recQueue{}
	svc.Queue = q
	return svc, mbp, dz, q
}

type servedIDs struct {
	Artist, Albums string
	AlbumArtists   []string
	Album          lidarr.AlbumResource
}

func snapshot(t *testing.T, svc *Service) servedIDs {
	t.Helper()
	ar := artistRes(t, svc, artistMBID)
	al := albumRes(t, svc, albumMBID)
	// Only structure: descriptive fields may change.
	al.Overview, al.Images, al.Genres, al.Links, al.Rating = nil, nil, nil, nil, nil
	var refs []string
	for _, a := range al.Artists {
		refs = append(refs, a.ID+"|"+a.ArtistName)
	}
	al.Artists = nil
	return servedIDs{Artist: ar.ArtistName + "|" + ar.ID, Albums: albumTitles(ar), AlbumArtists: refs, Album: al}
}

func TestMatchingKeepsServedStructure(t *testing.T) {
	ctx := context.Background()
	svc, _, _, q := newMatchSvc(t)
	before := snapshot(t, svc)
	albumsBefore, _ := svc.Store.AlbumsOfArtist(ctx, artistMBID)
	recBefore, _ := svc.Store.AlbumsForRecordings(ctx, []string{recMBID})

	// Fetching a new artist queued matching on Deezer.
	if !contains(q.jobs, "match artist "+artistMBID+" deezer") {
		t.Fatalf("no match job queued: %v", q.jobs)
	}
	note, err := svc.MatchJob(ctx, store.Artist, artistMBID, ids.SourceDeezer)
	if err != nil {
		t.Fatalf("match: %v (%s)", err, note)
	}
	links, _ := svc.Store.LinkDetails(ctx, store.Artist, artistMBID)
	if l := linkOf(links, ids.SourceDeezer); l == nil || l.ProviderID != "1069" || l.Method != match.MethodMusicBrainz {
		t.Fatalf("artist link %+v (note %q)", links, note)
	}
	// Albums: Dummy by the MusicBrainz link, the live album by its title; the Deezer-only single stays out.
	al1, _ := svc.Store.LinkDetails(ctx, store.Album, albumMBID)
	al2, _ := svc.Store.LinkDetails(ctx, store.Album, album2MBID)
	if l := linkOf(al1, ids.SourceDeezer); l == nil || l.ProviderID != "302127" || l.Method != match.MethodMusicBrainz {
		t.Errorf("Dummy link %+v", al1)
	}
	if l := linkOf(al2, ids.SourceDeezer); l == nil || l.ProviderID != "999" || l.Method != match.MethodAuto {
		t.Errorf("live album link %+v", al2)
	}
	for _, id := range []string{dzArtist, dzDummy, dzLive, dzSingle} {
		if e, _ := svc.Store.GetEntity(ctx, store.Album, id); e != nil {
			t.Errorf("Deezer album %s became an entity", id)
		}
		if e, _ := svc.Store.GetEntity(ctx, store.Artist, id); e != nil {
			t.Errorf("Deezer artist %s became an entity", id)
		}
	}
	// The album's Deezer data.
	if err := svc.Refresh(ctx, store.Album, albumMBID, ids.SourceDeezer); err != nil {
		t.Fatal(err)
	}
	if linked, _ := svc.Store.LinkedEntity(ctx, store.Artist, ids.SourceDeezer, "1069"); linked != artistMBID {
		t.Errorf("album refresh moved the artist link to %q", linked)
	}
	after := snapshot(t, svc)
	if !reflect.DeepEqual(before, after) {
		b, _ := json.Marshal(before)
		a, _ := json.Marshal(after)
		t.Errorf("served structure changed:\nbefore %s\nafter  %s", b, a)
	}
	albumsAfter, _ := svc.Store.AlbumsOfArtist(ctx, artistMBID)
	recAfter, _ := svc.Store.AlbumsForRecordings(ctx, []string{recMBID})
	if len(albumsAfter) != len(albumsBefore) || !reflect.DeepEqual(recBefore, recAfter) {
		t.Errorf("albums %v → %v, recording index %v → %v", albumsBefore, albumsAfter, recBefore, recAfter)
	}
	// Descriptive data did come in.
	full := albumRes(t, svc, albumMBID)
	if len(full.Images) == 0 || full.Images[0].URL != "https://cdn.example/dummy.jpg" {
		t.Errorf("Deezer cover missing: %+v", full.Images)
	}
	// Deezer above MusicBrainz: still the same structure.
	reg := svc.Registry
	all := reg.All()
	all[0].Priority, all[1].Priority = 1, 0
	reg.Set(all)
	for _, tid := range [][2]string{{store.Artist, artistMBID}, {store.Album, albumMBID}} {
		if err := svc.RenderAll(ctx, tid[0], tid[1]); err != nil {
			t.Fatal(err)
		}
	}
	if again := snapshot(t, svc); !reflect.DeepEqual(before, again) {
		t.Errorf("structure changed with Deezer first: %+v", again.Album.Title)
	}
	if ar := artistRes(t, svc, artistMBID); ar.Overview == nil || *ar.Overview != "Deezer biography." {
		t.Errorf("Deezer first should provide the overview, got %v", ar.Overview)
	}
}

func TestMatchAbsorbsSearchStubAndUnmatchRemembers(t *testing.T) {
	ctx := context.Background()
	svc, mb, _, _ := newMatchSvc(t)
	// A Lidarr search showed the Deezer artist before it was matched (no MusicBrainz hit with that name).
	if _, err := svc.SearchArtists(ctx, "portishead"); err != nil {
		t.Fatal(err)
	}
	if e, _ := svc.Store.GetEntity(ctx, store.Artist, dzArtist); e == nil {
		t.Fatal("expected a Deezer stub from the search")
	}
	artistRes(t, svc, artistMBID)
	if _, err := svc.MatchJob(ctx, store.Artist, artistMBID, ids.SourceDeezer); err != nil {
		t.Fatal(err)
	}
	if linked, _ := svc.Store.LinkedEntity(ctx, store.Artist, ids.SourceDeezer, "1069"); linked != artistMBID {
		t.Fatalf("link is on %q", linked)
	}
	if to, _ := svc.Store.ResolveAlias(ctx, store.Artist, dzArtist); to != artistMBID {
		t.Errorf("stub should redirect to the match, got %q", to)
	}
	// Now the search shows the MusicBrainz artist once.
	res, _ := svc.SearchArtists(ctx, "portishead")
	if len(res) != 1 || res[0].ID != artistMBID {
		t.Errorf("search %+v", res)
	}

	// The user unlinks: the Deezer data goes (the albums' too), and matching doesn't pick it again.
	if err := svc.Refresh(ctx, store.Album, albumMBID, ids.SourceDeezer); err != nil {
		t.Fatal(err)
	}
	// Dummy was never fetched from MusicBrainz: Deezer's data alone must not decide what Lidarr sees.
	if al := albumRes(t, svc, albumMBID); al.Title != "Dummy" || len(al.Images) == 0 {
		t.Fatalf("album served as %q with %d images", al.Title, len(al.Images))
	}
	if err := svc.Unmatch(ctx, store.Artist, artistMBID, ids.SourceDeezer); err != nil {
		t.Fatal(err)
	}
	if l, _ := svc.Store.Links(ctx, store.Album, albumMBID); l[ids.SourceDeezer] != "" {
		t.Error("album still linked to Deezer after unlinking the artist")
	}
	if al := albumRes(t, svc, albumMBID); len(al.Images) != 0 {
		t.Errorf("Deezer cover left after unlinking: %+v", al.Images)
	}
	if ar := artistRes(t, svc, artistMBID); ar.Overview == nil || *ar.Overview != "Upstream overview." {
		t.Errorf("overview after unlink %v", ar.Overview)
	}
	note, err := svc.MatchJob(ctx, store.Artist, artistMBID, ids.SourceDeezer)
	if err != nil || note == "" {
		t.Fatalf("rematch: %v %q", err, note)
	}
	if links, _ := svc.Store.Links(ctx, store.Artist, artistMBID); links[ids.SourceDeezer] != "" {
		t.Errorf("rejected match came back: %s", note)
	}
	// A manual link wins.
	if err := svc.SetMatch(ctx, store.Artist, artistMBID, ids.SourceDeezer, "1069"); err != nil {
		t.Fatal(err)
	}
	links, _ := svc.Store.LinkDetails(ctx, store.Artist, artistMBID)
	if l := linkOf(links, ids.SourceDeezer); l == nil || l.Method != match.MethodManual {
		t.Errorf("manual link %+v", links)
	}
	// Matching can't link MusicBrainz itself to another artist.
	if err := svc.SetMatch(ctx, store.Artist, artistMBID, ids.SourceMusicBrainz, otherMBID); err == nil {
		t.Error("re-pointing the origin was accepted")
	}
	_ = mb
}

func TestOnDemandNeverFallsBackToAMatchedProvider(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newMatchSvc(t)
	artistRes(t, svc, artistMBID)
	if _, err := svc.MatchJob(ctx, store.Artist, artistMBID, ids.SourceDeezer); err != nil {
		t.Fatal(err)
	}
	// Dummy was listed but never fetched; MusicBrainz is now disabled.
	all := svc.Registry.All()
	for i := range all {
		if all[i].Provider.Name() == ids.SourceMusicBrainz {
			all[i].Enabled = false
		}
	}
	svc.Registry.Set(all)
	_, err := svc.AlbumJSON(ctx, albumMBID)
	if err == nil || !isUnavailable(err) {
		t.Fatalf("want unavailable, got %v", err)
	}
	if to, _ := svc.Store.ResolveAlias(ctx, store.Album, albumMBID); to != "" {
		t.Errorf("album was redirected to %s", to)
	}
}

func isUnavailable(err error) bool {
	var re *RedirectError
	return err != nil && !errors.As(err, &re) && errors.Is(err, ErrUnavailable)
}

func linkOf(l []store.LinkInfo, provider string) *store.LinkInfo {
	for i := range l {
		if l[i].Provider == provider {
			return &l[i]
		}
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestSearchShowsOneArtistWhateverTheOrder(t *testing.T) {
	ctx := context.Background()
	svc, mbp, _, _ := newMatchSvc(t)
	mbp.search = []model.ArtistSearchResult{{Artist: mbp.artists[artistMBID]}}
	all := svc.Registry.All()
	all[0].Priority, all[1].Priority = 1, 0 // Deezer first (for covers)
	svc.Registry.Set(all)
	res, err := svc.SearchArtists(ctx, "portishead")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != artistMBID {
		t.Errorf("search %+v", res)
	}
	if e, _ := svc.Store.GetEntity(ctx, store.Artist, dzArtist); e != nil {
		t.Error("a Deezer stub was created for a MusicBrainz hit")
	}
}

func TestProviderOriginArtistIsNeverMatchedToMusicBrainz(t *testing.T) {
	ctx := context.Background()
	svc, _, _, q := newMatchSvc(t)
	if _, err := svc.SearchArtists(ctx, "portishead"); err != nil { // MusicBrainz finds nothing: the Deezer hit stays
		t.Fatal(err)
	}
	artistRes(t, svc, dzArtist) // Lidarr adds the Deezer artist
	due, err := svc.DueMatches(ctx, dzArtist, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range due {
		if p == ids.SourceMusicBrainz {
			t.Errorf("MusicBrainz is due for a Deezer artist: %v", due)
		}
	}
	for _, j := range q.jobs {
		if strings.Contains(j, ids.SourceMusicBrainz) {
			t.Errorf("queued %s", j)
		}
	}
	if err := svc.absorbStub(ctx, store.Artist, artistMBID, dzArtist, ids.SourceMusicBrainz); err == nil {
		t.Error("an MBID entity was absorbed")
	}
}

func TestAlbumFetchedAfterMatchingQueuesItsProviders(t *testing.T) {
	ctx := context.Background()
	svc, _, _, q := newMatchSvc(t)
	artistRes(t, svc, artistMBID)
	if _, err := svc.MatchJob(ctx, store.Artist, artistMBID, ids.SourceDeezer); err != nil {
		t.Fatal(err)
	}
	q.jobs = nil
	albumRes(t, svc, albumMBID) // Lidarr asks for Dummy after the artist was matched
	if !contains(q.jobs, "refresh album "+albumMBID+" deezer") {
		t.Errorf("queued %v", q.jobs)
	}
}

func TestArtistRefreshNowQueuesItsAlbums(t *testing.T) {
	ctx := context.Background()
	svc, _, _, q := newMatchSvc(t)
	artistRes(t, svc, artistMBID)
	q.jobs = nil
	if err := svc.RefreshNow(ctx, store.Artist, artistMBID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"refresh artist " + artistMBID + " ", "refresh album " + albumMBID + " ", "refresh album " + album2MBID + " "} {
		found := false
		for _, j := range q.jobs {
			found = found || strings.HasPrefix(j+" ", want)
		}
		if !found {
			t.Errorf("not queued: %q in %v", want, q.jobs)
		}
	}
}

// An artist added to Lidarr from Deezer that turns out to be a MusicBrainz artist is merged into it: Lidarr is
// redirected, and sees the Deezer IDs among the MusicBrainz artist's and album's oldids.
func TestMatchMergesProviderArtistInLibrary(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newMatchSvc(t)
	if _, err := svc.ImportProviderArtist(ctx, ids.SourceDeezer, "1069"); err != nil {
		t.Fatal(err)
	}
	artistRes(t, svc, dzArtist)
	albumRes(t, svc, dzDummy)
	for _, e := range [][2]string{{store.Artist, dzArtist}, {store.Album, dzDummy}, {store.Album, dzSingle}} {
		if err := svc.Store.TouchRequested(ctx, e[0], e[1]); err != nil {
			t.Fatal(err)
		}
	}
	before := albumTitles(artistRes(t, svc, artistMBID))
	note, err := svc.MatchJob(ctx, store.Artist, artistMBID, ids.SourceDeezer)
	if err != nil {
		t.Fatal(err)
	}
	if to, _ := svc.Store.ResolveAlias(ctx, store.Artist, dzArtist); to != artistMBID {
		t.Fatalf("Deezer artist redirects to %q (%s)", to, note)
	}
	ar := artistRes(t, svc, artistMBID)
	if !contains(ar.OldIDs, dzArtist) {
		t.Errorf("artist oldids %v", ar.OldIDs)
	}
	if got := albumTitles(ar); got != before {
		t.Errorf("discography changed:\n%s\nwas\n%s", got, before)
	}
	if e, _ := svc.Store.GetEntity(ctx, store.Artist, artistMBID); e == nil || !e.InLibrary {
		t.Error("the merged artist is not in the library")
	}
	if to, _ := svc.Store.ResolveAlias(ctx, store.Album, dzDummy); to != albumMBID {
		t.Fatalf("Deezer Dummy redirects to %q", to)
	}
	if al := albumRes(t, svc, albumMBID); !contains(al.OldIDs, dzDummy) || al.Title != "Dummy" {
		t.Errorf("album %q oldids %v", al.Title, al.OldIDs)
	}
	rec, err := svc.Recent(ctx, store.Artist, 1000)
	if err != nil || !contains(rec.Items, dzArtist) {
		t.Errorf("recent artists %v %v", rec.Items, err)
	}
}
