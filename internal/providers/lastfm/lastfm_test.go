package lastfm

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

func TestArtistAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("api_key") != "k" {
			w.WriteHeader(403)
			w.Write([]byte(`{"error":10,"message":"Invalid API key"}`))
			return
		}
		if q.Get("mbid") == "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11" {
			w.Write([]byte(`{"artist":{"name":"Portishead","url":"https://www.last.fm/music/Portishead","bio":{"content":"Portishead are a band from &quot;Bristol&quot;. <a href=\"https://www.last.fm/music/Portishead\">Read more on Last.fm</a>. User-contributed text is available under the Creative Commons."},"tags":{"tag":[{"name":"trip-hop"},{"name":"electronic"}]}}}`))
			return
		}
		w.WriteHeader(400)
		w.Write([]byte(`{"error":6,"message":"The artist you supplied could not be found"}`))
	}))
	defer srv.Close()
	c := httpx.New(nil, "test", 5*time.Second)
	c.MaxAttempts = 1
	p, _ := New("k", c, nil)
	p.BaseURL = srv.URL
	a, err := p.GetArtist(context.Background(), "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Overview != `Portishead are a band from "Bristol".` || len(a.Genres) != 2 || a.Albums != nil {
		t.Errorf("artist %+v", a)
	}
	if _, err := p.GetArtist(context.Background(), "Nobody Here", providers.FetchOptions{}); !errors.Is(err, httpx.ErrNotFound) {
		t.Errorf("not found: %v", err)
	}
	p.APIKey = "bad"
	if _, err := p.GetArtist(context.Background(), "x", providers.FetchOptions{}); err == nil || errors.Is(err, httpx.ErrNotFound) {
		t.Errorf("bad key: %v", err)
	}
	if _, err := New("", c, nil); err != ErrNoKey {
		t.Error("empty key accepted")
	}
}
