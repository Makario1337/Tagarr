package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/store"
)

func (u *uiClient) hx(path string, form url.Values) (*http.Response, string) {
	u.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	return u.do("POST", path, form, map[string]string{"HX-Request": "true", csrfHeader: u.csrf})
}

func lidarrArtist(t *testing.T, s *stack, id string) lidarr.ArtistResource {
	t.Helper()
	code, _, body := s.get(t, "/api/v0.4/artist/"+id)
	if code != http.StatusOK {
		t.Fatalf("artist %s: %d %s", id, code, body)
	}
	var r lidarr.ArtistResource
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

var locRe = regexp.MustCompile(`^/(artists|albums)/([0-9a-f-]{36})`)

func TestEditorFlows(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	u := setupAdmin(t, s)

	// Import Portishead via the UI (MBID URL form).
	u.get("/artists")
	resp, _ := u.post("/artists/import", url.Values{"id": {"https://musicbrainz.org/artist/" + portisheadID}})
	expect(t, resp, http.StatusSeeOther, "/artists/"+portisheadID)
	// A UI import isn't Lidarr asking: the artist must not count as in Lidarr's library (no scheduled refreshes).
	if e, _ := s.store.GetEntity(ctx, store.Artist, portisheadID); e == nil || e.InLibrary {
		t.Fatalf("imported artist marked in library: %+v", e)
	}
	resp, body := u.get("/artists/" + portisheadID)
	expect(t, resp, http.StatusOK, "")
	if strings.Contains(body, ">in Lidarr<") {
		t.Fatal("in-Lidarr badge on an imported artist")
	}
	// Opening an album that was never fetched fetches it, still without marking it.
	if _, err := s.svc.AlbumEditor(ctx, dummyID); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.store.GetEntity(ctx, store.Album, dummyID); e == nil || e.InLibrary {
		t.Fatalf("album opened in the editor marked in library: %+v", e)
	}
	for _, want := range []string{"Portishead", "Dummy", `id="field-overview"`, "musicbrainz.org/artist/" + portisheadID} {
		if !strings.Contains(body, want) {
			t.Errorf("editor lacks %q", want)
		}
	}
	_, list := u.get("/artists?q=portis")
	if !strings.Contains(list, "/artists/"+portisheadID) {
		t.Fatal("artist list filter")
	}

	// Field override via HTMX: fragment with "edited" + reset button; Lidarr gets it.
	resp, frag := u.hx("/artists/"+portisheadID+"/field/overview", url.Values{"value": {"Bristol trip hop."}})
	expect(t, resp, http.StatusOK, "")
	if !strings.Contains(frag, `id="field-overview"`) || !strings.Contains(frag, "edited") || !strings.Contains(frag, "Reset to upstream") {
		t.Fatalf("field fragment: %s", frag)
	}
	if r := lidarrArtist(t, s, portisheadID); r.Overview == nil || *r.Overview != "Bristol trip hop." {
		t.Fatalf("override not served: %v", r.Overview)
	}
	// Invalid value: error shown in the row, nothing stored.
	_, frag = u.hx("/artists/"+portisheadID+"/field/status", url.Values{"value": {"sleeping"}})
	if !strings.Contains(frag, "status must be active or ended") {
		t.Fatalf("validation error not shown: %s", frag)
	}
	_, frag = u.hx("/artists/"+portisheadID+"/field/links", url.Values{"value": {"javascript:alert(1)"}})
	if !strings.Contains(frag, "not an http(s) URL") {
		t.Fatalf("javascript link accepted: %s", frag)
	}
	// Images: rows of type + URL.
	_, frag = u.hx("/artists/"+portisheadID+"/field/images", url.Values{"image_type": {"poster", "fanart"}, "image_url": {"https://img.example/p.jpg", ""}})
	if !strings.Contains(frag, `src="https://img.example/p.jpg"`) {
		t.Fatalf("image preview: %s", frag)
	}
	if r := lidarrArtist(t, s, portisheadID); len(r.Images) != 1 || r.Images[0].URL != "https://img.example/p.jpg" || r.Images[0].CoverType != "Poster" {
		t.Fatalf("images served: %+v", r.Images)
	}
	// Reset.
	_, frag = u.hx("/artists/"+portisheadID+"/field/overview/reset", nil)
	if strings.Contains(frag, "Bristol trip hop.") || strings.Contains(frag, "Reset to upstream") {
		t.Fatalf("reset fragment: %s", frag)
	}

	// Hide an album and exclude a type.
	_, disco := u.hx("/artists/"+portisheadID+"/hide/"+dummyID+"?hidden=1", nil)
	if !strings.Contains(disco, `id="discography"`) || !strings.Contains(disco, ">hidden<") {
		t.Fatalf("hide fragment: %s", disco)
	}
	for _, a := range *lidarrArtist(t, s, portisheadID).Albums {
		if a.ID == dummyID {
			t.Fatal("hidden album still served")
		}
	}
	u.hx("/artists/"+portisheadID+"/hide/"+dummyID+"?hidden=0", nil)
	_, disco = u.hx("/artists/"+portisheadID+"/filters", url.Values{"secondary": {"Live", "Compilation"}})
	if !strings.Contains(disco, "secondary type Live") {
		t.Fatal("type filter not applied")
	}
	u.hx("/artists/"+portisheadID+"/filters", nil)

	// Manual album on an upstream artist.
	resp, _ = u.post("/artists/"+portisheadID+"/albums", url.Values{"title": {"Unreleased Demos"}, "type": {"Album"},
		"releaseDate": {"1993"}, "tracks": {"Demo One | 4:01\nDemo Two"}})
	if resp.StatusCode != http.StatusSeeOther || !locRe.MatchString(resp.Header.Get("Location")) {
		t.Fatalf("new album: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	albumID := locRe.FindStringSubmatch(resp.Header.Get("Location"))[2]
	if !ids.IsGenerated(albumID) {
		t.Fatalf("manual album ID %s", albumID)
	}
	resp, body = u.get("/albums/" + albumID)
	expect(t, resp, http.StatusOK, "")
	if !strings.Contains(body, "Demo One") || !strings.Contains(body, "4:01") {
		t.Fatal("album editor lacks tracks")
	}
	// Empty rows for new tracks stay hidden until "Add track" reveals them.
	if !strings.Contains(body, `<tr class="new-row" hidden>`) || !strings.Contains(body, `class="link add-track"`) {
		t.Error("album editor shows empty track rows")
	}
	found := false
	for _, a := range *lidarrArtist(t, s, portisheadID).Albums {
		found = found || a.ID == albumID
	}
	if !found {
		t.Fatal("manual album not in Lidarr's album list")
	}

	// Track editor: rename, reorder, add, remove.
	ed, err := s.svc.AlbumEditor(ctx, albumID)
	if err != nil {
		t.Fatal(err)
	}
	rel := ed.Merged.Releases[0]
	t1, t2 := rel.Tracks[0], rel.Tracks[1]
	form := url.Values{
		"index":    {"0", "1", "2"},
		"id":       {t1.ID, t2.ID, ""},
		"order":    {"2", "1", "3"},
		"medium":   {"1", "1", "1"},
		"number":   {"", "", ""},
		"title":    {"Demo One (final)", "Demo Two", "Bonus"},
		"duration": {"4:02", "", "1:00"},
		"remove":   {"1"},
	}
	resp, frag = u.hx("/albums/"+albumID+"/tracks/"+rel.ID, form)
	expect(t, resp, http.StatusOK, "")
	if !strings.Contains(frag, `id="release-`+rel.ID+`"`) || !strings.Contains(frag, "saved") {
		t.Fatalf("tracks fragment: %s", frag)
	}
	code, _, b := s.get(t, "/api/v0.4/album/"+albumID)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	var al lidarr.AlbumResource
	_ = json.Unmarshal(b, &al)
	tr := al.Releases[0].Tracks
	if len(tr) != 2 || tr[0].TrackName != "Demo One (final)" || tr[0].ID != t1.ID || tr[1].TrackName != "Bonus" || tr[0].DurationMs != 242000 {
		t.Fatalf("tracks served: %+v", tr)
	}

	// Album field edit shows up in the artist's list.
	u.hx("/albums/"+albumID+"/field/title", url.Values{"value": {"Demos 1993"}})
	found = false
	for _, a := range *lidarrArtist(t, s, portisheadID).Albums {
		found = found || a.Title == "Demos 1993"
	}
	if !found {
		t.Fatal("album title edit not in artist list")
	}

	// Manual artist, then link it to MusicBrainz.
	u.get("/artists/new")
	resp, _ = u.post("/artists/new", url.Values{"name": {""}})
	expect(t, resp, http.StatusUnprocessableEntity, "")
	resp, _ = u.post("/artists/new", url.Values{"name": {"Unsigned Band"}, "type": {"group"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatal(resp.StatusCode)
	}
	mid := locRe.FindStringSubmatch(resp.Header.Get("Location"))[2]
	if r := lidarrArtist(t, s, mid); r.ArtistName != "Unsigned Band" || r.Type == nil || *r.Type != "Group" {
		t.Fatalf("manual artist served: %+v", r)
	}
	// Lidarr finds it by search.
	_, _, sb := s.get(t, "/api/v0.4/search?type=all&query=unsigned")
	if !strings.Contains(string(sb), mid) {
		t.Fatalf("manual artist not found by search: %s", sb)
	}
	// Deleting is refused now that Lidarr fetched it.
	resp, body = u.post("/artists/"+mid+"/delete", nil)
	expect(t, resp, http.StatusUnprocessableEntity, "")
	if !strings.Contains(body, "delete it in Lidarr first") {
		t.Fatal("no explanation for refused delete")
	}
	// Linking an MBID that is already a separate known artist works too: the manual one is merged into it.
	resp, _ = u.post("/artists/"+mid+"/link", url.Values{"mbid": {"https://musicbrainz.org/artist/" + portisheadID}})
	expect(t, resp, http.StatusSeeOther, "/artists/"+portisheadID+"?ok=linked")
	code, h, _ := s.get(t, "/api/v0.4/artist/"+mid)
	if code != http.StatusPermanentRedirect || h.Get("Location") != "./"+portisheadID {
		t.Fatalf("old manual ID: %d %s", code, h.Get("Location"))
	}
	if r := lidarrArtist(t, s, portisheadID); len(r.OldIDs) != 1 || r.OldIDs[0] != mid || r.ArtistName != "Unsigned Band" {
		t.Fatalf("after link: oldids %v name %q", r.OldIDs, r.ArtistName)
	}
	// The editor of the old ID redirects.
	resp, _ = u.get("/artists/" + mid)
	expect(t, resp, http.StatusSeeOther, "/artists/"+portisheadID)
	if err := s.svc.CheckIDs(ctx); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.store.GetEntity(ctx, store.Artist, portisheadID); e.Origin != ids.SourceMusicBrainz {
		t.Fatalf("origin after link: %s", e.Origin)
	}

	// Error toast for HTMX requests (HX-Retarget).
	resp, _ = u.hx("/artists/"+portisheadID+"/albums", url.Values{"title": {"No tracks"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || resp.Header.Get("HX-Retarget") != "#toast" {
		t.Fatalf("htmx error: %d %v", resp.StatusCode, resp.Header)
	}
	// Unknown entity.
	resp, _ = u.get("/artists/0383dadf-2a4e-4d10-a46a-e9e041da8eb3")
	expect(t, resp, http.StatusNotFound, "")
}
