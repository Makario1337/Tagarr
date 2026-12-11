package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tagarr/internal/db"
	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/merge"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/store"
)

const (
	artistMBID = "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11"
	albumMBID  = "48140466-cff6-3222-bd55-63c27e43190d"
	album2MBID = "76df3287-6cda-33eb-8e9a-044b5e15ffdd"
	trackMBID  = "a3a5cfa4-fc76-3ba8-9a3b-d2a3b55d0e0a"
	recMBID    = "e81d9c0a-2a1c-4b9e-a6f3-b1c5a0d1e2f3"
	otherMBID  = "0383dadf-2a4e-4d10-a46a-e9e041da8eb3"
)

// fakeMB is an in-memory MusicBrainz provider whose data the tests can change between "refreshes".
type fakeMB struct {
	mu      sync.Mutex
	artists map[string]model.Artist
	albums  map[string]model.Album
}

func (f *fakeMB) Name() string { return ids.SourceMusicBrainz }
func (f *fakeMB) SearchArtists(context.Context, string, int) ([]model.ArtistSearchResult, error) {
	return nil, nil
}
func (f *fakeMB) SearchAlbums(context.Context, string, string, int) ([]model.AlbumSearchResult, error) {
	return nil, nil
}
func (f *fakeMB) Test(context.Context) error { return nil }
func (f *fakeMB) GetArtist(_ context.Context, id string, _ providers.FetchOptions) (*model.Artist, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.artists[id]
	if !ok {
		return nil, httpx.ErrNotFound
	}
	return &a, nil
}
func (f *fakeMB) GetAlbum(_ context.Context, id string, _ providers.FetchOptions) (*model.Album, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.albums[id]
	if !ok {
		return nil, httpx.ErrNotFound
	}
	return &a, nil
}

func newFake() *fakeMB {
	tr := []model.Track{{ID: trackMBID, RecordingID: recMBID, ArtistID: artistMBID, Title: "Mysterons", Number: "1", Position: 1, MediumNumber: 1, DurationMs: 302000}}
	return &fakeMB{
		artists: map[string]model.Artist{
			artistMBID: {ID: artistMBID, Name: "Portishead", SortName: "Portishead", Type: "Group", Status: "active",
				Overview: "Upstream overview.", AlbumsComplete: true,
				Albums: []model.AlbumSummary{
					{ID: albumMBID, Title: "Dummy", Type: "Album", ReleaseStatuses: []string{"Official"}, ReleaseDate: "1994-08-22"},
					{ID: album2MBID, Title: "Roseland NYC Live", Type: "Album", SecondaryTypes: []string{"Live"}, ReleaseStatuses: []string{"Official"}},
				}},
			otherMBID: {ID: otherMBID, Name: "Beth Gibbons", SortName: "Gibbons, Beth", Type: "Person", AlbumsComplete: true,
				Albums: []model.AlbumSummary{}},
		},
		albums: map[string]model.Album{
			albumMBID: {ID: albumMBID, Title: "Dummy", Type: "Album", ReleaseDate: "1994-08-22", ArtistID: artistMBID,
				Artists: []model.ArtistRef{{ID: artistMBID, Name: "Portishead", SortName: "Portishead"}},
				Releases: []model.Release{{ID: "5a6fdb34-5f8c-4b62-b9f1-0f5f2c3f1c11", Title: "Dummy", Status: "Official", ReleaseDate: "1994-08-22",
					Media: []model.Medium{{Position: 1, Format: "CD"}}, Tracks: tr}}},
		},
	}
}

func newSvc(t *testing.T) (*Service, *fakeMB) {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := store.New(d)
	_ = st.SetSetting(ctx, "recent_tracking_since", "1000")
	fake := newFake()
	reg := providers.NewRegistry(providers.Entry{Provider: fake, Enabled: true})
	svc, err := New(st, reg, slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return svc, fake
}

func artistRes(t *testing.T, svc *Service, id string) lidarr.ArtistResource {
	t.Helper()
	b, err := svc.ArtistJSON(context.Background(), id)
	if err != nil {
		t.Fatalf("artist %s: %v", id, err)
	}
	var r lidarr.ArtistResource
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func albumRes(t *testing.T, svc *Service, id string) lidarr.AlbumResource {
	t.Helper()
	b, err := svc.AlbumJSON(context.Background(), id)
	if err != nil {
		t.Fatalf("album %s: %v", id, err)
	}
	var r lidarr.AlbumResource
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func albumTitles(r lidarr.ArtistResource) string {
	var s []string
	for _, a := range *r.Albums {
		s = append(s, a.Title)
	}
	return strings.Join(s, "|")
}

func TestOverrideSurvivesRefreshAndResets(t *testing.T) {
	ctx := context.Background()
	svc, fake := newSvc(t)
	artistRes(t, svc, artistMBID)

	if err := svc.SetOverrideValue(ctx, store.Artist, artistMBID, merge.FOverview, "My overview."); err != nil {
		t.Fatal(err)
	}
	if r := artistRes(t, svc, artistMBID); r.Overview == nil || *r.Overview != "My overview." {
		t.Fatalf("override not served: %v", r.Overview)
	}
	// Upstream changes; a refresh stores them but the override keeps winning.
	fake.mu.Lock()
	a := fake.artists[artistMBID]
	a.Overview, a.Name = "Changed upstream.", "Portishead (upstream rename)"
	fake.artists[artistMBID] = a
	fake.mu.Unlock()
	if err := svc.Refresh(ctx, store.Artist, artistMBID, ""); err != nil {
		t.Fatal(err)
	}
	r := artistRes(t, svc, artistMBID)
	if *r.Overview != "My overview." || r.ArtistName != "Portishead (upstream rename)" {
		t.Fatalf("after refresh: %q %q", *r.Overview, r.ArtistName)
	}
	// Reset brings the upstream value back.
	if err := svc.ResetOverride(ctx, store.Artist, artistMBID, merge.FOverview); err != nil {
		t.Fatal(err)
	}
	if r := artistRes(t, svc, artistMBID); *r.Overview != "Changed upstream." {
		t.Fatalf("after reset: %q", *r.Overview)
	}
	ed, err := svc.ArtistEditor(ctx, artistMBID)
	if err != nil {
		t.Fatal(err)
	}
	if ed.Overridden[merge.FOverview] || ed.Provenance[merge.FOverview] != ids.SourceMusicBrainz {
		t.Fatalf("editor after reset: %v %v", ed.Overridden, ed.Provenance)
	}
}

func TestValidationRejectsBadValues(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	artistRes(t, svc, artistMBID)
	bad := []struct {
		t, field string
		v        any
	}{
		{store.Artist, merge.FName, "  "},
		{store.Artist, merge.FStatus, "sleeping"},
		{store.Artist, "bogus", "x"},
		{store.Artist, merge.FLinks, []model.Link{{URL: "javascript:alert(1)"}}},
		{store.Artist, merge.FImages, []model.Image{{Type: "poster", URL: "data:image/png;base64,AAA"}}},
		{store.Artist, merge.FImages, []model.Image{{Type: "selfie", URL: "https://x/y.jpg"}}},
		{store.Album, merge.FType, "Mixtape"},
		{store.Album, merge.FReleaseDate, "1994-02-30"},
		{store.Album, merge.FSecondaryTypes, []string{"Polka"}},
		{store.Artist, merge.FHiddenAlbums, []string{"not-a-uuid"}},
	}
	for _, b := range bad {
		id := artistMBID
		if b.t == store.Album {
			id = albumMBID
		}
		if err := svc.SetOverrideValue(ctx, b.t, id, b.field, b.v); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s %s=%v: %v", b.t, b.field, b.v, err)
		}
	}
	// Normalization.
	for in, want := range map[string]string{"1994": "1994-01-01", "1994-8": "1994-08-01", "1994-08-22": "1994-08-22", "": ""} {
		if got, err := NormalizeDate(in); err != nil || got != want {
			t.Errorf("date %q: %q %v", in, got, err)
		}
	}
	raw, err := NormalizeOverride(store.Artist, merge.FLinks, json.RawMessage(`[{"url":" https://www.discogs.com/artist/1 "}]`))
	if err != nil || !strings.Contains(string(raw), `"type":"discogs"`) {
		t.Errorf("link label: %s %v", raw, err)
	}
	raw, _ = NormalizeOverride(store.Album, merge.FType, json.RawMessage(`"ep"`))
	if string(raw) != `"EP"` {
		t.Errorf("type canonicalization: %s", raw)
	}
	raw, _ = NormalizeOverride(store.Artist, merge.FGenres, json.RawMessage(`[" Rock","rock","",  "Trip Hop"]`))
	if string(raw) != `["Rock","Trip Hop"]` {
		t.Errorf("genres: %s", raw)
	}
}

func TestAlbumEditReachesArtistAndRecent(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	artistRes(t, svc, artistMBID)
	albumRes(t, svc, albumMBID)
	_ = svc.Store.TouchRequested(ctx, store.Artist, artistMBID)
	before, _ := svc.Store.GetRendered(ctx, store.Artist, artistMBID)

	if err := svc.SetOverrideValue(ctx, store.Album, albumMBID, merge.FTitle, "Dummy (Remastered)"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetOverrideValue(ctx, store.Album, albumMBID, merge.FReleaseDate, "1994"); err != nil {
		t.Fatal(err)
	}
	al := albumRes(t, svc, albumMBID)
	if al.Title != "Dummy (Remastered)" || al.ReleaseDate == nil || *al.ReleaseDate != "1994-01-01" {
		t.Fatalf("album: %q %v", al.Title, al.ReleaseDate)
	}
	ar := artistRes(t, svc, artistMBID)
	if !strings.Contains(albumTitles(ar), "Dummy (Remastered)") {
		t.Fatalf("artist album list not updated: %s", albumTitles(ar))
	}

	// A track-only edit changes just the album body, but the artist must show up in recent/artist too.
	_, _ = svc.Store.DB.ExecContext(ctx, `UPDATE rendered SET changed_at = 5 WHERE entity_type = 'artist'`)
	ed, err := svc.AlbumEditor(ctx, albumMBID)
	if err != nil {
		t.Fatal(err)
	}
	rel := ed.Merged.Releases[0]
	rows := []TrackInput{{Title: "Intro (new)", DurationMs: 60000}, {ID: rel.Tracks[0].ID, Title: "Mysterons (edit)", DurationMs: 302000}}
	if err := svc.SetReleaseTracks(ctx, albumMBID, rel.ID, rows, true); err != nil {
		t.Fatal(err)
	}
	recent, _ := svc.Store.ChangedSince(ctx, store.Artist, 1000)
	if len(recent) != 1 || recent[0] != artistMBID || before == nil {
		t.Fatalf("artist not reported as changed after track edit: %v", recent)
	}
	al = albumRes(t, svc, albumMBID)
	tracks := al.Releases[0].Tracks
	if len(tracks) != 2 || tracks[0].TrackName != "Intro (new)" || tracks[1].TrackName != "Mysterons (edit)" {
		t.Fatalf("tracks: %+v", tracks)
	}
	// The existing track keeps its IDs when moved; the new one gets UUIDv5s and is renumbered.
	if tracks[1].ID != trackMBID || tracks[1].RecordingID != recMBID || tracks[1].TrackPosition != 2 {
		t.Fatalf("moved track lost its IDs: %+v", tracks[1])
	}
	if !ids.IsGenerated(tracks[0].ID) || !ids.IsGenerated(tracks[0].RecordingID) || tracks[0].ArtistID != artistMBID || tracks[0].TrackNumber != "1" {
		t.Fatalf("new track: %+v", tracks[0])
	}
}

func TestHideAndTypeFilters(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	artistRes(t, svc, artistMBID)
	if err := svc.SetAlbumHidden(ctx, artistMBID, strings.ToUpper(albumMBID), true); err != nil {
		t.Fatal(err)
	}
	if got := albumTitles(artistRes(t, svc, artistMBID)); got != "Roseland NYC Live" {
		t.Fatalf("hidden: %s", got)
	}
	if err := svc.SetTypeFilters(ctx, artistMBID, nil, []string{"live"}); err != nil {
		t.Fatal(err)
	}
	if got := albumTitles(artistRes(t, svc, artistMBID)); got != "" {
		t.Fatalf("live excluded: %q", got)
	}
	ed, _ := svc.ArtistEditor(ctx, artistMBID)
	if len(ed.Discography) != 2 || ed.Discography[0].Excluded != "hidden" || ed.Discography[1].Excluded != "secondary type Live" {
		t.Fatalf("editor discography: %+v", ed.Discography)
	}
	if err := svc.SetAlbumHidden(ctx, artistMBID, albumMBID, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetTypeFilters(ctx, artistMBID, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := albumTitles(artistRes(t, svc, artistMBID)); got != "Dummy|Roseland NYC Live" {
		t.Fatalf("unhidden: %s", got)
	}
	if ov, _ := svc.Store.OverrideFields(ctx, store.Artist, artistMBID); len(ov) != 0 {
		t.Fatalf("empty filters left overrides behind: %v", ov)
	}
}

func TestManualArtistAlbumAndLink(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)

	// Manual artist with a manual album.
	if _, err := svc.CreateManualArtist(ctx, ManualArtist{Name: " "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty name: %v", err)
	}
	mid, err := svc.CreateManualArtist(ctx, ManualArtist{Name: "Bedroom Band", Type: "group", Overview: "Local legends."})
	if err != nil {
		t.Fatal(err)
	}
	if !ids.IsGenerated(mid) {
		t.Fatalf("manual artist ID %s is not a UUIDv5", mid)
	}
	if _, err := svc.CreateManualAlbum(ctx, mid, ManualAlbum{Title: "Empty"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("album without tracks: %v", err)
	}
	tracks, err := ParseTrackLines("First Song | 3:05\n\nSecond Song\nThird | 1:02:03\n")
	if err != nil || len(tracks) != 3 || tracks[0].DurationMs != 185000 || tracks[2].DurationMs != 3723000 {
		t.Fatalf("parse tracks: %+v %v", tracks, err)
	}
	if _, err := ParseTrackLines("x | 3:75"); err == nil {
		t.Fatal("bad duration accepted")
	}
	alID, err := svc.CreateManualAlbum(ctx, mid, ManualAlbum{Title: "Demo Tape", ReleaseDate: "2020-05", Tracks: tracks})
	if err != nil {
		t.Fatal(err)
	}
	ar := artistRes(t, svc, mid)
	if ar.ArtistName != "Bedroom Band" || ar.Type == nil || *ar.Type != "Group" || albumTitles(ar) != "Demo Tape" {
		t.Fatalf("manual artist: %+v %s", ar, albumTitles(ar))
	}
	al := albumRes(t, svc, alID)
	if al.ArtistID != mid || len(al.Releases) != 1 || len(al.Releases[0].Tracks) != 3 || *al.ReleaseDate != "2020-05-01" ||
		strings.Join(al.ReleaseStatuses, ",") != "Official" || len(al.Artists) != 1 || al.Artists[0].ID != mid {
		t.Fatalf("manual album: %+v", al)
	}
	// Reset of a manual artist's name has no upstream to fall back to.
	if err := svc.ResetOverride(ctx, store.Artist, mid, merge.FName); !errors.Is(err, ErrConflict) {
		t.Fatalf("reset manual name: %v", err)
	}

	// Lidarr has it now (in_library): deleting is refused.
	if _, err := svc.Delete(ctx, store.Artist, mid, nil, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete in-library artist: %v", err)
	}

	// Link to MusicBrainz: overrides and manual albums move, the manual ID becomes an alias.
	if _, err := svc.LinkArtist(ctx, mid, "not-a-uuid"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad MBID: %v", err)
	}
	if _, err := svc.LinkArtist(ctx, mid, mid); !errors.Is(err, ErrInvalid) {
		t.Fatalf("v5 as MBID: %v", err)
	}
	newID, err := svc.LinkArtist(ctx, mid, otherMBID)
	if err != nil {
		t.Fatal(err)
	}
	if newID != otherMBID {
		t.Fatalf("linked to %s", newID)
	}
	if _, err := svc.ArtistJSON(ctx, mid); err == nil {
		t.Fatal("old ID still served")
	} else {
		var re *RedirectError
		if !errors.As(err, &re) || re.NewID != otherMBID {
			t.Fatalf("old ID: %v", err)
		}
	}
	linked := artistRes(t, svc, otherMBID)
	if len(linked.OldIDs) != 1 || linked.OldIDs[0] != mid {
		t.Fatalf("oldids %v", linked.OldIDs)
	}
	// The user's overrides were kept (name, overview, type), the manual album moved along.
	if linked.ArtistName != "Bedroom Band" || *linked.Overview != "Local legends." || albumTitles(linked) != "Demo Tape" {
		t.Fatalf("linked artist: %q %v %s", linked.ArtistName, linked.Overview, albumTitles(linked))
	}
	if al := albumRes(t, svc, alID); al.ArtistID != otherMBID || al.Artists[0].ID != otherMBID {
		t.Fatalf("manual album artist after link: %s %+v", al.ArtistID, al.Artists)
	}
	// Reset now falls back to MusicBrainz.
	if err := svc.ResetOverride(ctx, store.Artist, otherMBID, merge.FName); err != nil {
		t.Fatal(err)
	}
	if r := artistRes(t, svc, otherMBID); r.ArtistName != "Beth Gibbons" {
		t.Fatalf("after reset: %q", r.ArtistName)
	}
	// The startup ID check still passes (no manual-origin row keyed by an MBID).
	if err := svc.CheckIDs(ctx); err != nil {
		t.Fatal(err)
	}
	e, _ := svc.Store.GetEntity(ctx, store.Artist, otherMBID)
	if e.Origin != ids.SourceMusicBrainz || !e.InLibrary {
		t.Fatalf("linked entity: %+v", e)
	}
	// Recent reports the alias so Lidarr refreshes it.
	rec, err := svc.Recent(ctx, store.Artist, 1000)
	if err != nil || !strings.Contains(strings.Join(rec.Items, ","), mid) {
		t.Fatalf("recent: %+v %v", rec, err)
	}
	// Linking again or linking a non-manual artist is refused.
	if _, err := svc.LinkArtist(ctx, otherMBID, artistMBID); !errors.Is(err, ErrConflict) {
		t.Fatalf("link non-manual: %v", err)
	}
}

func TestDeleteManual(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	mid, _ := svc.CreateManualArtist(ctx, ManualArtist{Name: "Throwaway"})
	alID, err := svc.CreateManualAlbum(ctx, mid, ManualAlbum{Title: "X", Tracks: []TrackInput{{Title: "a"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := svc.Delete(ctx, store.Album, alID, nil, false); err != nil || res.Hidden || res.InLidarr {
		t.Fatal(res, err)
	}
	if _, err := svc.Delete(ctx, store.Artist, mid, nil, false); err != nil {
		t.Fatal(err)
	}
	if e, _ := svc.Store.GetEntity(ctx, store.Artist, mid); e != nil {
		t.Fatal("not deleted")
	}
}

// fakeLidarr records deletions; failing makes every call fail.
type fakeLidarr struct {
	artists, albums map[string]int // foreign ID → Lidarr ID
	deleted         []string
	failing         bool
}

func (f *fakeLidarr) find(m map[string]int, ids []string) (int, error) {
	if f.failing {
		return 0, errors.New("connection refused")
	}
	for _, id := range ids {
		if n := m[id]; n > 0 {
			return n, nil
		}
	}
	return 0, nil
}
func (f *fakeLidarr) FindArtist(_ context.Context, ids ...string) (int, error) {
	return f.find(f.artists, ids)
}
func (f *fakeLidarr) FindAlbum(_ context.Context, ids ...string) (int, error) {
	return f.find(f.albums, ids)
}
func (f *fakeLidarr) DeleteArtist(_ context.Context, id int, files bool) error {
	f.deleted = append(f.deleted, fmt.Sprintf("artist %d files=%v", id, files))
	return nil
}
func (f *fakeLidarr) DeleteAlbum(_ context.Context, id int, files bool) error {
	f.deleted = append(f.deleted, fmt.Sprintf("album %d files=%v", id, files))
	return nil
}

func TestDeleteGoesThroughLidarr(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	artistRes(t, svc, artistMBID)
	albumRes(t, svc, albumMBID)
	for _, e := range [][2]string{{store.Artist, artistMBID}, {store.Album, albumMBID}} {
		_ = svc.Store.TouchRequested(ctx, e[0], e[1])
	}
	// Without a connection, what Lidarr has can't be deleted.
	if _, err := svc.Delete(ctx, store.Artist, artistMBID, nil, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("in-library artist without Lidarr: %v", err)
	}
	// Lidarr unreachable: nothing happens here either.
	lid := &fakeLidarr{artists: map[string]int{artistMBID: 7}, albums: map[string]int{albumMBID: 42}, failing: true}
	if _, err := svc.Delete(ctx, store.Album, albumMBID, lid, false); err == nil {
		t.Fatal("deleted although Lidarr failed")
	}
	if !strings.Contains(albumTitles(artistRes(t, svc, artistMBID)), "Dummy") {
		t.Fatal("album hidden although Lidarr failed")
	}
	lid.failing = false

	// An upstream album: deleted in Lidarr, hidden here (MusicBrainz still lists it).
	res, err := svc.Delete(ctx, store.Album, albumMBID, lid, true)
	if err != nil || !res.Hidden || !res.InLidarr {
		t.Fatal(res, err)
	}
	if got := albumTitles(artistRes(t, svc, artistMBID)); strings.Contains(got, "Dummy") {
		t.Errorf("deleted album still served: %s", got)
	}
	// The artist: deleted in Lidarr, then here with its albums.
	res, err = svc.Delete(ctx, store.Artist, artistMBID, lid, false)
	if err != nil || !res.InLidarr {
		t.Fatal(res, err)
	}
	if got := strings.Join(lid.deleted, "; "); got != "album 42 files=true; artist 7 files=false" {
		t.Errorf("Lidarr calls: %s", got)
	}
	for _, e := range [][2]string{{store.Artist, artistMBID}, {store.Album, albumMBID}} {
		if ent, _ := svc.Store.GetEntity(ctx, e[0], e[1]); ent != nil {
			t.Errorf("%s %s left", e[0], e[1])
		}
	}
}

func TestTrackEditAppliesToSameRecordingOnOtherReleases(t *testing.T) {
	ctx := context.Background()
	svc, fake := newSvc(t)
	fake.mu.Lock()
	al := fake.albums[albumMBID]
	second := al.Releases[0]
	second.ID = "6b7c1f2e-3d4a-4b5c-8d9e-0f1a2b3c4d5e"
	second.Tracks = []model.Track{{ID: "7c8d9e0f-1a2b-4c3d-9e4f-5a6b7c8d9e0f", RecordingID: recMBID, ArtistID: artistMBID, Title: "Mysterons", Position: 1, MediumNumber: 1}}
	al.Releases = append(al.Releases, second)
	fake.albums[albumMBID] = al
	fake.mu.Unlock()
	albumRes(t, svc, albumMBID)

	first := al.Releases[0]
	rows := []TrackInput{{ID: first.Tracks[0].ID, Title: "Mysterons (fixed)", DurationMs: 300000}}
	if err := svc.SetReleaseTracks(ctx, albumMBID, first.ID, rows, false); err != nil {
		t.Fatal(err)
	}
	if got := albumRes(t, svc, albumMBID).Releases[1].Tracks[0].TrackName; got != "Mysterons" {
		t.Fatalf("other release changed without allReleases: %q", got)
	}
	if err := svc.SetReleaseTracks(ctx, albumMBID, first.ID, []TrackInput{{ID: first.Tracks[0].ID, Title: "Mysterons (final)", DurationMs: 300000}}, true); err != nil {
		t.Fatal(err)
	}
	r := albumRes(t, svc, albumMBID)
	if r.Releases[0].Tracks[0].TrackName != "Mysterons (final)" || r.Releases[1].Tracks[0].TrackName != "Mysterons (final)" ||
		r.Releases[1].Tracks[0].ID != "7c8d9e0f-1a2b-4c3d-9e4f-5a6b7c8d9e0f" {
		t.Fatalf("propagation: %+v / %+v", r.Releases[0].Tracks[0], r.Releases[1].Tracks[0])
	}
}
