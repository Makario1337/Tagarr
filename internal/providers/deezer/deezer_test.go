package deezer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/providers"
)

func newTest(t *testing.T, h http.HandlerFunc) *Provider {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := httpx.New(nil, "test", 5*time.Second)
	c.MaxAttempts = 1
	return New(srv.URL, c, nil)
}

func TestErrorsComeWithStatus200(t *testing.T) {
	p := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/album/0" {
			w.Write([]byte(`{"error":{"type":"DataException","message":"no data","code":800}}`))
			return
		}
		w.Write([]byte(`{"error":{"type":"Exception","message":"Quota limit exceeded","code":4}}`))
	})
	if _, err := p.GetAlbum(context.Background(), "0", providers.FetchOptions{}); !errors.Is(err, httpx.ErrNotFound) {
		t.Errorf("no data: %v", err)
	}
	if _, err := p.GetArtist(context.Background(), "1", providers.FetchOptions{}); !errors.Is(err, ErrQuota) {
		t.Errorf("quota: %v", err)
	}
}

func TestArtistPagingAndAlbum(t *testing.T) {
	p := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/artist/1069":
			w.Write([]byte(`{"id":1069,"name":"Portishead","link":"https://www.deezer.com/artist/1069","picture_xl":"https://cdn/a.jpg"}`))
		case "/artist/1069/albums":
			if r.URL.Query().Get("index") == "0" {
				w.Write([]byte(`{"data":[{"id":1,"title":"Dummy","record_type":"album","release_date":"1994-08-22"}],"total":2,"next":"x"}`))
			} else {
				w.Write([]byte(`{"data":[{"id":2,"title":"Glory Box","record_type":"single","release_date":"1995-01-09"},{"id":3,"title":"Best Of","record_type":"compile"}],"total":3}`))
			}
		case "/album/1":
			w.Write([]byte(`{"id":1,"title":"Dummy","record_type":"album","release_date":"1994-08-22","cover_xl":"https://cdn/c.jpg","genres":{"data":[{"name":"Trip Hop"}]},"artist":{"id":1069,"name":"Portishead"}}`))
		case "/album/1/tracks":
			w.Write([]byte(`{"data":[{"id":10,"title":"Mysterons","duration":302,"track_position":1,"disk_number":1},{"id":11,"title":"Sour Times","duration":251,"track_position":2,"disk_number":1}],"total":2}`))
		}
	})
	a, err := p.GetArtist(context.Background(), "1069", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Albums) != 3 || a.Albums[1].Type != "Single" || a.Albums[2].SecondaryTypes[0] != "Compilation" || a.Images[0].Type != "poster" {
		t.Fatalf("artist %+v", a)
	}
	al, err := p.GetAlbum(context.Background(), "1", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(al.Releases[0].Tracks) != 2 || al.Releases[0].Tracks[0].DurationMs != 302000 || al.Genres[0] != "Trip Hop" || al.Images[0].URL != "https://cdn/c.jpg" {
		t.Fatalf("album %+v", al)
	}
}
