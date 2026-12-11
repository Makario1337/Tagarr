package server

import (
	"context"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"tagarr/internal/store"
)

// The official fixtures themselves must satisfy the invariant checker (guards the checker).
func TestOfficialFixturesSatisfyInvariants(t *testing.T) {
	c := checker{t, "official"}
	c.Artist(obj(decode(t, testdata(t, "official/artist_portishead.json"))), true)
	c.Album(obj(decode(t, testdata(t, "official/album_dummy.json"))))
	for _, a := range arr(decode(t, testdata(t, "official/search_album_dummy.json"))) {
		c.Album(obj(a))
	}
	for _, a := range arr(decode(t, testdata(t, "official/search_artist_portishead.json"))) {
		c.Artist(obj(a), true)
	}
}

func TestContractArtist(t *testing.T) {
	s := newStack(t)
	code, h, body := s.get(t, "/api/v0.4/artist/"+portisheadID)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	if ct := h.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type %q", ct)
	}
	if cc := h.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("cache-control %q", cc)
	}
	ours := obj(decode(t, body))
	off := obj(decode(t, testdata(t, "official/artist_portishead.json")))
	checker{t, "tagarr"}.Artist(ours, true)

	if !reflect.DeepEqual(keys(ours), keys(off)) {
		t.Errorf("artist keys differ:\n ours %v\n off  %v", keys(ours), keys(off))
	}
	for _, k := range []string{"id", "artistname", "sortname", "disambiguation", "type", "status"} {
		if ours[k] != off[k] {
			t.Errorf("artist %s: ours %v, official %v", k, ours[k], off[k])
		}
	}
	if !reflect.DeepEqual(ours["rating"], off["rating"]) {
		t.Errorf("rating: ours %v, official %v", ours["rating"], off["rating"])
	}
	if !reflect.DeepEqual(ours["artistaliases"], off["artistaliases"]) {
		t.Errorf("aliases: ours %v, official %v", ours["artistaliases"], off["artistaliases"])
	}
	// Genres: same set (MusicBrainz orders ties differently between its DB and web service).
	if !sameSet(strList(ours["genres"]), strList(off["genres"])) {
		t.Errorf("genres: ours %v, official %v", ours["genres"], off["genres"])
	}
	// Links: same targets and labels.
	if !sameSet(linkStrs(ours["links"]), linkStrs(off["links"])) {
		t.Errorf("links differ:\n ours %v\n off  %v", linkStrs(ours["links"]), linkStrs(off["links"]))
	}

	oAlbums, fAlbums := arr(ours["Albums"]), arr(off["Albums"])
	if !reflect.DeepEqual(unionKeys(oAlbums), unionKeys(fAlbums)) {
		t.Errorf("Albums item keys differ: ours %v, official %v", unionKeys(oAlbums), unionKeys(fAlbums))
	}
	byID := map[string]map[string]any{}
	for _, a := range fAlbums {
		byID[obj(a)["Id"].(string)] = obj(a)
	}
	if len(oAlbums) != len(fAlbums) {
		t.Errorf("album count: ours %d, official %d", len(oAlbums), len(fAlbums))
	}
	for _, a := range oAlbums {
		o := obj(a)
		f, ok := byID[o["Id"].(string)]
		if !ok {
			t.Errorf("album %v (%v) not in official list", o["Id"], o["Title"])
			continue
		}
		for _, k := range []string{"Title", "Type", "ReleaseDate"} {
			if o[k] != f[k] {
				t.Errorf("album %v %s: ours %v, official %v", o["Title"], k, o[k], f[k])
			}
		}
		for _, k := range []string{"SecondaryTypes", "ReleaseStatuses"} {
			if !sameSet(strList(o[k]), strList(f[k])) {
				t.Errorf("album %v %s: ours %v, official %v", o["Title"], k, o[k], f[k])
			}
		}
	}
}

func TestContractAlbum(t *testing.T) {
	s := newStack(t)
	// Artist first, like Lidarr does when adding: album.artists then carries the full artist.
	if code, _, b := s.get(t, "/api/v0.4/artist/"+portisheadID); code != 200 {
		t.Fatalf("artist: %d %s", code, b)
	}
	code, _, body := s.get(t, "/api/v0.4/album/"+dummyID)
	if code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	ours := obj(decode(t, body))
	off := obj(decode(t, testdata(t, "official/album_dummy.json")))
	checker{t, "tagarr"}.Album(ours)

	if !reflect.DeepEqual(keys(ours), keys(off)) {
		t.Errorf("album keys differ:\n ours %v\n off  %v", keys(ours), keys(off))
	}
	for _, k := range []string{"id", "title", "type", "releasedate", "artistid", "disambiguation"} {
		if ours[k] != off[k] {
			t.Errorf("album %s: ours %v, official %v", k, ours[k], off[k])
		}
	}
	for _, k := range []string{"secondarytypes", "releasestatuses"} {
		if !sameSet(strList(ours[k]), strList(off[k])) {
			t.Errorf("album %s: ours %v, official %v", k, ours[k], off[k])
		}
	}
	if !reflect.DeepEqual(ours["rating"], off["rating"]) {
		t.Errorf("rating: ours %v, official %v", ours["rating"], off["rating"])
	}
	// artists: same IDs and the same key set as the official entries.
	if !reflect.DeepEqual(unionKeys(arr(ours["artists"])), unionKeys(arr(off["artists"]))) {
		t.Errorf("artists[] keys: ours %v, official %v", unionKeys(arr(ours["artists"])), unionKeys(arr(off["artists"])))
	}
	if !sameSet(idsOf(arr(ours["artists"]), "id"), idsOf(arr(off["artists"]), "id")) {
		t.Errorf("artists: ours %v, official %v", idsOf(arr(ours["artists"]), "id"), idsOf(arr(off["artists"]), "id"))
	}
	if !reflect.DeepEqual(unionKeys(arr(ours["images"])), unionKeys(arr(off["images"]))) {
		t.Errorf("image keys: ours %v, official %v", unionKeys(arr(ours["images"])), unionKeys(arr(off["images"])))
	}

	oRel, fRel := arr(ours["Releases"]), arr(off["Releases"])
	if !reflect.DeepEqual(unionKeys(oRel), unionKeys(fRel)) {
		t.Errorf("release keys: ours %v, official %v", unionKeys(oRel), unionKeys(fRel))
	}
	if !sameSet(idsOf(oRel, "Id"), idsOf(fRel, "Id")) {
		t.Fatalf("release IDs differ: ours %d, official %d", len(oRel), len(fRel))
	}
	fByID := map[string]map[string]any{}
	for _, r := range fRel {
		fByID[obj(r)["Id"].(string)] = obj(r)
	}
	var oTracks, fTracks, oMedia, fMedia []any
	for _, r := range oRel {
		o := obj(r)
		f := fByID[o["Id"].(string)]
		for _, k := range []string{"Title", "Status", "Disambiguation", "TrackCount"} {
			if o[k] != f[k] {
				t.Errorf("release %v %s: ours %v, official %v", o["Id"], k, o[k], f[k])
			}
		}
		// Unknown dates: the live server pads to 0001-01-01, Tagarr sends null (both mean "unknown" to Lidarr).
		if o["ReleaseDate"] != f["ReleaseDate"] && !(o["ReleaseDate"] == nil && f["ReleaseDate"] == "0001-01-01") {
			t.Errorf("release %v ReleaseDate: ours %v, official %v", o["Id"], o["ReleaseDate"], f["ReleaseDate"])
		}
		for _, k := range []string{"Country", "Label"} {
			if !sameSet(strList(o[k]), strList(f[k])) {
				t.Errorf("release %v %s: ours %v, official %v", o["Id"], k, o[k], f[k])
			}
		}
		if !reflect.DeepEqual(o["Media"], f["Media"]) {
			t.Errorf("release %v Media: ours %v, official %v", o["Id"], o["Media"], f["Media"])
		}
		oTracks, fTracks = append(oTracks, arr(o["Tracks"])...), append(fTracks, arr(f["Tracks"])...)
		oMedia, fMedia = append(oMedia, arr(o["Media"])...), append(fMedia, arr(f["Media"])...)
		ft := map[string]map[string]any{}
		for _, tr := range arr(f["Tracks"]) {
			ft[obj(tr)["Id"].(string)] = obj(tr)
		}
		for _, tr := range arr(o["Tracks"]) {
			ot := obj(tr)
			fo, ok := ft[ot["Id"].(string)]
			if !ok {
				t.Errorf("track %v not in official release %v", ot["Id"], o["Id"])
				continue
			}
			for _, k := range []string{"RecordingId", "ArtistId", "TrackName", "TrackNumber", "TrackPosition", "DurationMs", "MediumNumber"} {
				if ot[k] != fo[k] {
					t.Errorf("track %v %s: ours %v, official %v", ot["TrackName"], k, ot[k], fo[k])
				}
			}
		}
	}
	if !reflect.DeepEqual(unionKeys(oTracks), unionKeys(fTracks)) {
		t.Errorf("track keys: ours %v, official %v", unionKeys(oTracks), unionKeys(fTracks))
	}
	if !reflect.DeepEqual(unionKeys(oMedia), unionKeys(fMedia)) {
		t.Errorf("media keys: ours %v, official %v", unionKeys(oMedia), unionKeys(fMedia))
	}
	if len(oTracks) != len(fTracks) {
		t.Errorf("track count: ours %d, official %d", len(oTracks), len(fTracks))
	}
}

func TestContractSearch(t *testing.T) {
	s := newStack(t)
	// type=artist
	code, _, body := s.get(t, "/api/v0.4/search?type=artist&query=portishead")
	if code != 200 {
		t.Fatalf("artist search %d: %s", code, body)
	}
	ours := arr(decode(t, body))
	off := arr(decode(t, testdata(t, "official/search_artist_portishead.json")))
	if len(ours) == 0 {
		t.Fatal("no artist results")
	}
	for _, a := range ours {
		checker{t, "tagarr search"}.Artist(obj(a), true)
	}
	if !reflect.DeepEqual(unionKeys(ours), unionKeys(off)) {
		t.Errorf("search artist keys: ours %v, official %v", unionKeys(ours), unionKeys(off))
	}
	if obj(ours[0])["id"] != portisheadID {
		t.Errorf("first hit %v", obj(ours[0])["id"])
	}

	// type=album: full albums with releases
	code, _, body = s.get(t, "/api/v0.4/search?type=album&query=dummy&artist=portishead&includeTracks=1")
	if code != 200 {
		t.Fatalf("album search %d: %s", code, body)
	}
	albums := arr(decode(t, body))
	offAlbums := arr(decode(t, testdata(t, "official/search_album_dummy.json")))
	if len(albums) == 0 {
		t.Fatal("no album results")
	}
	for _, a := range albums {
		checker{t, "tagarr album search"}.Album(obj(a))
		if len(arr(obj(a)["Releases"])) == 0 {
			t.Errorf("album search result without releases (Lidarr discards it)")
		}
	}
	if !reflect.DeepEqual(unionKeys(albums), unionKeys(offAlbums)) {
		t.Errorf("search album keys: ours %v, official %v", unionKeys(albums), unionKeys(offAlbums))
	}

	// type=all
	code, _, body = s.get(t, "/api/v0.4/search?type=all&query=portishead")
	if code != 200 {
		t.Fatalf("all search %d: %s", code, body)
	}
	all := arr(decode(t, body))
	offAll := arr(decode(t, testdata(t, "official/search_all_portishead_trimmed.json")))
	if !reflect.DeepEqual(unionKeys(all), unionKeys(offAll)) {
		t.Errorf("search all item keys: ours %v, official %v", unionKeys(all), unionKeys(offAll))
	}
	for _, it := range all {
		o := obj(it)
		if (o["artist"] == nil) == (o["album"] == nil) {
			t.Errorf("each item needs exactly one of artist/album: %v", keys(o))
		}
		if a := obj(o["album"]); a != nil {
			checker{t, "tagarr search all"}.Album(a)
		}
		if _, ok := o["score"].(float64); !ok {
			t.Errorf("score must be a number")
		}
	}

	// missing type: same plain-text 400 as the live server
	code, h, body := s.get(t, "/api/v0.4/search?query=portishead")
	want := strings.TrimSpace(string(testdata(t, "official/search_notype.txt")))
	if code != 400 || strings.TrimSpace(string(body)) != want || !strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
		t.Errorf("no type: %d %q", code, body)
	}
	code, _, _ = s.get(t, "/api/v0.4/search?type=nope&query=x")
	if code != 400 {
		t.Errorf("bad type: %d", code)
	}
}

func TestContractErrors(t *testing.T) {
	s := newStack(t)
	// 400 invalid UUID
	code, _, body := s.get(t, "/api/v0.4/artist/not-a-uuid")
	if code != 400 || !strings.Contains(string(body), "Invalid UUID") {
		t.Errorf("invalid uuid: %d %s", code, body)
	}
	// 404 only when upstream says so
	code, _, body = s.get(t, "/api/v0.4/artist/00000000-0000-4000-8000-000000000000")
	offBody := strings.TrimSpace(string(testdata(t, "official/artist_404.json")))
	if code != 404 || string(body) != offBody {
		t.Errorf("artist 404: %d %s (want %s)", code, body, offBody)
	}
	code, _, body = s.get(t, "/api/v0.4/album/00000000-0000-4000-8000-000000000000")
	offBody = strings.TrimSpace(string(testdata(t, "official/album_404.json")))
	if code != 404 || string(body) != offBody {
		t.Errorf("album 404: %d %s (want %s)", code, body, offBody)
	}
	// Upstream down and nothing stored → 503, never 404 (Lidarr would delete the artist).
	s.mb.fail.Store(true)
	code, _, _ = s.get(t, "/api/v0.4/artist/11111111-1111-4111-8111-111111111111")
	if code != 503 {
		t.Errorf("upstream down: %d, want 503", code)
	}
	// Unknown generated (v5) ID: Tagarr can't know it doesn't exist → 503, not 404.
	code, _, _ = s.get(t, "/api/v0.4/artist/5c7cc1be-91b1-5b5f-8ac0-7a1f8a7e1c80")
	if code != 503 {
		t.Errorf("unknown v5: %d, want 503", code)
	}
	s.mb.fail.Store(false)
	// Stored data is served even when upstream is down.
	if code, _, _ := s.get(t, "/api/v0.4/artist/"+portisheadID); code != 200 {
		t.Fatal(code)
	}
	s.mb.fail.Store(true)
	n := s.mb.requests.Load()
	if code, _, _ := s.get(t, "/api/v0.4/artist/"+portisheadID); code != 200 {
		t.Errorf("stored artist with upstream down: %d", code)
	}
	if s.mb.requests.Load() != n {
		t.Errorf("a stored artist must be served without asking upstream")
	}
}

func TestRedirectForAlias(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	if code, _, _ := s.get(t, "/api/v0.4/artist/"+portisheadID); code != 200 {
		t.Fatal(code)
	}
	old := "22222222-2222-4222-8222-222222222222"
	if err := s.store.AddAlias(ctx, store.Artist, old, portisheadID, "test"); err != nil {
		t.Fatal(err)
	}
	_, key := s.server.rt.metadataAuth()
	for _, base := range []string{"/api/v0.4", "/k/" + key + "/api/v0.4"} {
		code, h, _ := s.get(t, base+"/artist/"+old)
		if code != http.StatusPermanentRedirect || h.Get("Location") != "./"+portisheadID {
			t.Errorf("%s: %d %q", base, code, h.Get("Location"))
		}
	}
	// The served artist lists the old ID, so Lidarr's FindById/Move logic matches it (contract §4.4).
	_ = s.svc.RenderAll(ctx, store.Artist, portisheadID)
	_, _, body := s.get(t, "/api/v0.4/artist/"+portisheadID)
	if ids := strList(obj(decode(t, body))["oldids"]); !contains(ids, old) {
		t.Errorf("oldids %v must contain %s", ids, old)
	}
}

func TestRecentAndFingerprint(t *testing.T) {
	s := newStack(t)
	since := time.Now().Add(-time.Minute).Unix()
	code, _, body := s.get(t, "/api/v0.4/recent/artist?since="+itoa(since))
	if code != 200 {
		t.Fatal(code)
	}
	r := obj(decode(t, body))
	offR := obj(decode(t, testdata(t, "official/recent_artist_trimmed.json")))
	if !reflect.DeepEqual(keys(r), keys(offR)) {
		t.Errorf("recent keys: ours %v, official %v", keys(r), keys(offR))
	}
	if items, ok := r["items"].([]any); !ok || len(items) != 0 {
		t.Errorf("items must be an empty array, got %v", r["items"])
	}
	// Before tracking started: limited (Lidarr falls back to its own rules).
	_, _, body = s.get(t, "/api/v0.4/recent/artist?since=10")
	if obj(decode(t, body))["limited"] != true {
		t.Errorf("expected limited for since before tracking: %s", body)
	}
	// After Lidarr fetched the artist, it is reported as changed.
	s.get(t, "/api/v0.4/artist/"+portisheadID)
	_, _, body = s.get(t, "/api/v0.4/recent/artist?since="+itoa(since))
	if !contains(strList(obj(decode(t, body))["items"]), portisheadID) {
		t.Errorf("artist not in recent: %s", body)
	}
	// Fingerprint: recordings of Dummy → Dummy.
	s.get(t, "/api/v0.4/album/"+dummyID)
	album := obj(decode(t, testdata(t, "official/album_dummy.json")))
	rec := obj(arr(obj(arr(album["Releases"])[0])["Tracks"])[0])["RecordingId"].(string)
	resp, err := http.Post(s.srv.URL+"/api/v0.4/search/fingerprint", "application/json", strings.NewReader(`["`+rec+`"]`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got []map[string]any
	if err := jsonDecode(resp.Body, &got); err != nil || len(got) == 0 || got[0]["id"] != dummyID {
		t.Errorf("fingerprint: %v %v", err, len(got))
	}
}

// ---------------------------------------------------------------- small helpers

func strList(v any) []string {
	var out []string
	for _, x := range arr(v) {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func linkStrs(v any) []string {
	var out []string
	for _, l := range arr(v) {
		o := obj(l)
		out = append(out, o["type"].(string)+"="+o["target"].(string))
	}
	return out
}

func idsOf(list []any, key string) []string {
	var out []string
	for _, x := range list {
		out = append(out, obj(x)[key].(string))
	}
	return out
}

func sameSet(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return reflect.DeepEqual(a, b) || (len(a) == 0 && len(b) == 0)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
