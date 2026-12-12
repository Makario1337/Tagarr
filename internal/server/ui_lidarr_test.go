package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"tagarr/internal/store"
)

// fakeLidarrAPI answers Lidarr's own API for one artist (Lidarr ID 7) with one album (Lidarr ID 42).
type fakeLidarrAPI struct {
	mu        sync.Mutex
	artistID  string
	albumID   string
	deletions []string
}

func (f *fakeLidarrAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Api-Key") != "lidarr-key" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/system/status":
		w.Write([]byte(`{"appName":"Lidarr","version":"3.1.6.5079"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artist":
		w.Write([]byte(`[{"id":7,"foreignArtistId":"` + f.artistID + `"}]`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/album":
		if r.URL.Query().Get("foreignAlbumId") == f.albumID {
			w.Write([]byte(`[{"id":42,"foreignAlbumId":"` + f.albumID + `"}]`))
		} else {
			w.Write([]byte(`[]`))
		}
	case r.Method == http.MethodDelete:
		f.deletions = append(f.deletions, r.URL.Path+"?"+r.URL.RawQuery)
	default:
		http.NotFound(w, r)
	}
}

func TestDeleteThroughLidarr(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()
	fl := &fakeLidarrAPI{artistID: portisheadID, albumID: dummyID}
	ls := httptest.NewServer(fl)
	defer ls.Close()
	// Lidarr fetched the artist and the album.
	s.get(t, "/api/v0.4/artist/"+portisheadID)
	s.get(t, "/api/v0.4/album/"+dummyID)
	u := setupAdmin(t, s)

	// Without a connection the artist can't be deleted.
	_, body := u.get("/artists/" + portisheadID)
	if !strings.Contains(body, "connect Lidarr in Settings") {
		t.Error("artist page doesn't explain the disabled delete")
	}
	// A wrong key isn't saved.
	resp, body := u.post("/settings/lidarr", url.Values{"url": {ls.URL}, "api_key": {"wrong"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "refused the API key") {
		t.Fatalf("wrong key: %d", resp.StatusCode)
	}
	resp, _ = u.post("/settings/lidarr", url.Values{"url": {ls.URL + "/"}, "api_key": {"lidarr-key"}})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=lidarr")
	// An empty key keeps the stored one.
	resp, _ = u.post("/settings/lidarr", url.Values{"url": {ls.URL}})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=lidarr")
	// ... but not for another address: the stored key never goes anywhere else.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the stored key was sent to a new address: %s %s", r.Method, r.URL)
	}))
	defer other.Close()
	resp, body = u.post("/settings/lidarr", url.Values{"url": {other.URL}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "needed again whenever the address changes") {
		t.Fatalf("new address without a key: %d", resp.StatusCode)
	}
	_, body = u.get("/artists/" + portisheadID)
	if !strings.Contains(body, `name="delete_files"`) {
		t.Error("no 'also delete files' choice")
	}

	// The album: deleted in Lidarr (with files), hidden here.
	resp, _ = u.post("/albums/"+dummyID+"/delete", url.Values{"delete_files": {"on"}})
	expect(t, resp, http.StatusSeeOther, "/artists/"+portisheadID+"?ok=hidden-album-lidarr")
	for _, a := range *lidarrArtist(t, s, portisheadID).Albums {
		if a.ID == dummyID {
			t.Error("deleted album still served")
		}
	}
	// The artist: deleted in Lidarr (files kept), then here.
	resp, _ = u.post("/artists/"+portisheadID+"/delete", nil)
	expect(t, resp, http.StatusSeeOther, "/artists?ok=deleted-artist-lidarr")
	if got := strings.Join(fl.deletions, " "); got != "/api/v1/album/42?addImportListExclusion=false&deleteFiles=true /api/v1/artist/7?addImportListExclusion=false&deleteFiles=false" {
		t.Errorf("Lidarr calls: %s", got)
	}
	if e, _ := s.store.GetEntity(ctx, store.Artist, portisheadID); e != nil {
		t.Error("artist still in Tagarr")
	}
	_, body = u.get("/artists?ok=deleted-artist-lidarr")
	if !strings.Contains(body, "deleted in Lidarr and in Tagarr") {
		t.Error("no confirmation")
	}
	resp, _ = u.post("/settings/lidarr", url.Values{"disconnect": {"1"}})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=lidarr-off")
}
