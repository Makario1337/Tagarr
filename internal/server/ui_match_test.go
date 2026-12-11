package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/store"
)

// fakeDeezer answers the Deezer API for Portishead (artist 1069, which MusicBrainz links to).
func fakeDeezer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/artist/1069":
			w.Write([]byte(`{"id":1069,"name":"Portishead","link":"https://www.deezer.com/artist/1069","picture_xl":"https://cdn.example/p.jpg"}`))
		case "/artist/1069/albums":
			w.Write([]byte(`{"data":[
				{"id":302127,"title":"Dummy","record_type":"album","release_date":"1994-08-22","nb_tracks":11},
				{"id":104188,"title":"Third","record_type":"album","release_date":"2008-04-28"},
				{"id":77777,"title":"Portishead","record_type":"album","release_date":"1997-09-29"},
				{"id":55555,"title":"A Deezer Exclusive","record_type":"single","release_date":"2020-01-01"}],"total":4}`))
		case "/search/artist":
			w.Write([]byte(`{"data":[{"id":1069,"name":"Portishead"},{"id":4242,"name":"Deezer Only Band"}],"total":2}`))
		case "/artist/4242":
			w.Write([]byte(`{"id":4242,"name":"Deezer Only Band","link":"https://www.deezer.com/artist/4242"}`))
		case "/artist/4242/albums":
			w.Write([]byte(`{"data":[{"id":5001,"title":"First Record","record_type":"album","release_date":"2021-03-05"}],"total":1}`))
		default:
			w.Write([]byte(`{"error":{"type":"DataException","message":"no data","code":800}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDeezerMatchingKeepsMusicBrainzStructure(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	s.sources.BaseURLs = map[string]string{ids.SourceDeezer: fakeDeezer(t).URL}
	c, _ := s.sources.Config(ids.SourceDeezer)
	c.Enabled = true
	if err := s.sources.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	served := func() lidarr.ArtistResource {
		b, err := s.svc.ArtistJSON(ctx, portisheadID)
		if err != nil {
			t.Fatal(err)
		}
		var a lidarr.ArtistResource
		if err := json.Unmarshal(b, &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	albumIDs := func(a lidarr.ArtistResource) string {
		var l []string
		for _, al := range *a.Albums {
			l = append(l, al.ID+" "+al.Title+" "+al.Type)
		}
		return strings.Join(l, "\n")
	}
	before := served()

	note, err := s.svc.MatchJob(ctx, store.Artist, portisheadID, ids.SourceDeezer)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	links, _ := s.store.LinkDetails(ctx, store.Artist, portisheadID)
	var dz *store.LinkInfo
	for i := range links {
		if links[i].Provider == ids.SourceDeezer {
			dz = &links[i]
		}
	}
	if dz == nil || dz.ProviderID != "1069" || dz.Method != "musicbrainz" {
		t.Fatalf("artist link %+v (%s)", links, note)
	}
	after := served()
	if albumIDs(before) != albumIDs(after) || before.ArtistName != after.ArtistName {
		t.Errorf("served discography changed")
	}
	// Dummy, Third and the self-titled album (not the 1997 single) are matched; the exclusive single is reported.
	for pid, title := range map[string]string{"302127": "Dummy", "104188": "Third", "77777": "Portishead"} {
		id, _ := s.store.LinkedEntity(ctx, store.Album, ids.SourceDeezer, pid)
		found := false
		for _, al := range *after.Albums {
			found = found || (al.ID == id && al.Title == title && al.Type == "Album")
		}
		if !found {
			t.Errorf("Deezer %s (%s) linked to %q", pid, title, id)
		}
	}
	if id, _ := s.store.LinkedEntity(ctx, store.Album, ids.SourceDeezer, "55555"); id != "" {
		t.Errorf("exclusive single linked to %s", id)
	}

	// The artist page shows it all.
	u := setupAdmin(t, s)
	_, body := u.get("/artists/" + portisheadID)
	for _, want := range []string{`id="providers"`, "linked in MusicBrainz", "A Deezer Exclusive", `title="matched`} {
		if !strings.Contains(body, want) {
			t.Errorf("artist page lacks %q", want)
		}
	}
	// A bad ID is refused; unlinking sticks.
	resp, _ := u.post("/artists/"+portisheadID+"/match/deezer", url.Values{"pid": {"https://open.spotify.com/artist/6liAMWkVf5LH7YR9yfFy1Y"}})
	if resp.StatusCode < 400 || resp.StatusCode >= 500 {
		t.Errorf("Spotify link as a Deezer ID: %d", resp.StatusCode)
	}
	resp, _ = u.post("/artists/"+portisheadID+"/match/deezer/unlink", nil)
	expect(t, resp, http.StatusSeeOther, "/artists/"+portisheadID+"?ok=unmatched")
	if l, _ := s.store.Links(ctx, store.Artist, portisheadID); l[ids.SourceDeezer] != "" {
		t.Error("still linked")
	}
	// Pasting the Deezer link links it again (by hand).
	resp, _ = u.post("/artists/"+portisheadID+"/match/deezer", url.Values{"pid": {"https://www.deezer.com/en/artist/1069"}})
	expect(t, resp, http.StatusSeeOther, "/artists/"+portisheadID+"?ok=matched")
	links, _ = s.store.LinkDetails(ctx, store.Artist, portisheadID)
	for _, l := range links {
		if l.Provider == ids.SourceDeezer && (l.ProviderID != "1069" || l.Method != "manual") {
			t.Errorf("manual link %+v", l)
		}
	}
	// MusicBrainz itself can't be unlinked from a MusicBrainz artist.
	resp, _ = u.post("/artists/"+portisheadID+"/match/musicbrainz/unlink", nil)
	if resp.StatusCode < 400 || resp.StatusCode >= 500 {
		t.Errorf("unlinking the origin: %d", resp.StatusCode)
	}
}

func TestIconServedWithoutImageFiles(t *testing.T) {
	s := newStack(t)
	code, hdr, body := s.get(t, "/static/icon.svg")
	if code != http.StatusOK || hdr.Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(string(body), "<svg") {
		t.Errorf("icon: %d %s", code, hdr.Get("Content-Type"))
	}
	entries, err := staticFS.ReadDir("static")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch strings.ToLower(e.Name()[strings.LastIndex(e.Name(), ".")+1:]) {
		case "png", "jpg", "jpeg", "gif", "webp", "ico", "svg", "avif", "bmp":
			t.Errorf("image file shipped: %s", e.Name())
		}
	}
}

// An artist only Deezer has: importing it from Tagarr's search, or adding it from Lidarr's, creates it.
func TestDeezerOnlyArtistCanBeImportedAndAdded(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	s.sources.BaseURLs = map[string]string{ids.SourceDeezer: fakeDeezer(t).URL}
	c, _ := s.sources.Config(ids.SourceDeezer)
	c.Enabled = true
	if err := s.sources.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	want := ids.Generate(ids.SourceDeezer, ids.Artist, "4242")

	// Tagarr UI: Artists → Add → search → Import.
	u := setupAdmin(t, s)
	u.get("/artists") // the page the search runs in (and its CSRF token)
	_, body := u.get("/artists/search?q=deezer+only+band")
	if !strings.Contains(body, `name="pid" value="4242"`) {
		t.Fatalf("search hit lacks the Deezer ID:\n%s", body)
	}
	resp, _ := u.post("/artists/import", url.Values{"id": {want}, "provider": {"deezer"}, "pid": {"4242"}})
	expect(t, resp, http.StatusSeeOther, "/artists/"+want)
	b, err := s.svc.ArtistJSON(ctx, want)
	if err != nil {
		t.Fatalf("served: %v", err)
	}
	var a lidarr.ArtistResource
	_ = json.Unmarshal(b, &a)
	if a.ArtistName != "Deezer Only Band" || len(*a.Albums) != 1 {
		t.Errorf("artist %s with %d albums", a.ArtistName, len(*a.Albums))
	}
	// Importing again opens the same artist.
	resp, _ = u.post("/artists/import", url.Values{"id": {want}, "provider": {"deezer"}, "pid": {"4242"}})
	expect(t, resp, http.StatusSeeOther, "/artists/"+want)
}

func TestDeezerOnlyArtistFromLidarrSearch(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	s.sources.BaseURLs = map[string]string{ids.SourceDeezer: fakeDeezer(t).URL}
	c, _ := s.sources.Config(ids.SourceDeezer)
	c.Enabled = true
	if err := s.sources.Save(ctx, c); err != nil {
		t.Fatal(err)
	}
	res, err := s.svc.SearchArtists(ctx, "deezer only band")
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, r := range res {
		if r.ArtistName == "Deezer Only Band" {
			id = r.ID
		}
	}
	if id == "" {
		t.Fatalf("not in search: %+v", res)
	}
	if _, err := s.svc.ArtistJSON(ctx, id); err != nil {
		t.Errorf("adding it: %v", err)
	}
}
