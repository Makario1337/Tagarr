package spotify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/providers"
)

func newTest(t *testing.T, h http.HandlerFunc) *Provider {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := httpx.New(nil, "test", 5*time.Second)
	c.MaxAttempts, c.BaseBackoff = 1, time.Millisecond
	p, err := New("id", "secret", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.BaseURL, p.TokenURL = srv.URL+"/v1", srv.URL+"/token"
	return p
}

func TestNoCredentials(t *testing.T) {
	if _, err := New("", "x", nil, nil); err != ErrNoCredentials {
		t.Fatalf("err = %v", err)
	}
}

func TestTokenRenewalAndForbiddenDiscography(t *testing.T) {
	var tokens atomic.Int32
	p := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.Header.Get("Authorization") != "Basic aWQ6c2VjcmV0" {
				w.WriteHeader(401)
				return
			}
			n := tokens.Add(1)
			w.Write([]byte(`{"access_token":"tok` + string(rune('0'+n)) + `","expires_in":3600}`))
		case r.Header.Get("Authorization") == "Bearer tok1":
			w.WriteHeader(401) // the first token "expired"
		case r.URL.Path == "/v1/artists/abc":
			w.Write([]byte(`{"id":"abc","name":"Portishead","genres":["trip hop"],"images":[{"url":"https://i/small","width":64,"height":64},{"url":"https://i/big","width":640,"height":640}],"external_urls":{"spotify":"https://open.spotify.com/artist/abc"}}`))
		case r.URL.Path == "/v1/artists/abc/albums":
			w.WriteHeader(403)
			w.Write([]byte(`{"error":{"status":403,"message":"Forbidden"}}`))
		default:
			w.WriteHeader(404)
		}
	})
	a, err := p.GetArtist(context.Background(), "abc", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if tokens.Load() != 2 {
		t.Errorf("tokens fetched = %d, want 2 (renewed after 401)", tokens.Load())
	}
	if a.Name != "Portishead" || a.Images[0].URL != "https://i/big" || a.Genres[0] != "trip hop" {
		t.Errorf("artist %+v", a)
	}
	if a.Albums != nil {
		t.Errorf("forbidden discography should be nil, got %+v", a.Albums)
	}
}

func TestAlbumMapping(t *testing.T) {
	p := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			w.Write([]byte(`{"access_token":"t","expires_in":3600}`))
		case r.URL.Path == "/v1/albums/al1":
			w.Write([]byte(`{"id":"al1","name":"Dummy","album_type":"album","release_date":"1994","total_tracks":3,
				"artists":[{"id":"abc","name":"Portishead"}],"images":[{"url":"https://i/c","width":640,"height":640}],
				"label":"Go! Beat","tracks":{"items":[{"id":"t1","name":"Mysterons","duration_ms":302000,"track_number":1,"disc_number":1,"artists":[{"id":"abc"}]}],
				"next":"` + "http://" + r.Host + `/v1/albums/al1/tracks?offset=1","total":3}}`))
		case r.URL.Path == "/v1/albums/al1/tracks":
			w.Write([]byte(`{"items":[{"id":"t2","name":"Sour Times","duration_ms":251000,"track_number":1,"disc_number":2,"artists":[{"id":"zzz"}]}],"next":null}`))
		}
	})
	al, err := p.GetAlbum(context.Background(), "al1", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := al.Releases[0]
	if al.Title != "Dummy" || al.ReleaseDate != "1994-01-01" || len(r.Tracks) != 2 || len(r.Media) != 2 || al.Images[0].Type != "cover" {
		t.Fatalf("album %+v", al)
	}
	if r.Tracks[1].MediumNumber != 2 || r.Tracks[1].ArtistID == al.ArtistID || !strings.Contains(r.Label[0], "Go!") {
		t.Errorf("tracks %+v", r.Tracks)
	}
	// IDs are stable across fetches.
	al2, _ := p.GetAlbum(context.Background(), "al1", providers.FetchOptions{})
	if al2.Releases[0].Tracks[0].ID != r.Tracks[0].ID || al2.ID != al.ID {
		t.Error("IDs changed between fetches")
	}
}
