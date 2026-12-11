package discogs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/providers"
)

func TestCleanProfile(t *testing.T) {
	in := "English trip hop band from [a=Bristol Sound (2)], formed in 1991 by [a1234] and [url=https://x]Geoff Barrow[/url]. [b]Signed[/b] to [l=Go! Beat]."
	want := "English trip hop band from Bristol Sound, formed in 1991 by  and Geoff Barrow. Signed to Go! Beat."
	if got := CleanProfile(in); got != want {
		t.Errorf("CleanProfile = %q", got)
	}
	if CleanName("Low (2)") != "Low" {
		t.Error("CleanName")
	}
}

func TestDiscographyAndMaster(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Discogs token=tok" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/artists/2774":
			w.Write([]byte(`{"id":2774,"name":"Portishead","profile":"Band from [a=Bristol].","members":[{"name":"Beth Gibbons"}],
				"images":[{"type":"primary","uri":"https://i/p.jpg"},{"type":"secondary","uri":"https://i/s.jpg"}],"urls":["https://portishead.co.uk"],"uri":"https://www.discogs.com/artist/2774"}`))
		case "/artists/2774/releases":
			w.Write([]byte(`{"pagination":{"pages":1},"releases":[
				{"id":5542,"type":"master","role":"Main","title":"Dummy","year":1994},
				{"id":99,"type":"release","role":"Appearance","title":"Some Compilation","year":1999},
				{"id":777,"type":"release","role":"Main","title":"Glory Box","year":1995,"format":"12\", Single"}]}`))
		case "/masters/5542":
			w.Write([]byte(`{"id":5542,"title":"Dummy","year":1994,"genres":["Electronic"],"styles":["Trip Hop"],"main_release":15820,
				"artists":[{"id":2774,"name":"Portishead"}],"images":[{"type":"primary","uri":"https://i/c.jpg"}],
				"tracklist":[{"position":"A1","type_":"track","title":"Mysterons","duration":"5:02"}]}`))
		case "/releases/15820":
			w.Write([]byte(`{"id":15820,"title":"Dummy","released":"1994-08-22","formats":[{"name":"Vinyl","descriptions":["LP","Album"]}],
				"labels":[{"name":"Go! Beat (2)"}],"artists":[{"id":2774,"name":"Portishead"}],
				"tracklist":[{"position":"","type_":"heading","title":"Side One"},
					{"position":"A1","type_":"track","title":"Mysterons","duration":"5:02"},
					{"position":"B1","type_":"track","title":"Sour Times","duration":"4:11"},
					{"position":"C1","type_":"track","title":"Strangers","duration":"3:58"}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := httpx.New(nil, "test", 5*time.Second)
	c.MaxAttempts = 1
	p, err := New("tok", c, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.BaseURL = srv.URL
	a, err := p.GetArtist(context.Background(), "2774", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Type != "Group" || a.Overview != "Band from Bristol." || len(a.Images) != 2 || a.Images[1].Type != "fanart" {
		t.Errorf("artist %+v", a)
	}
	if len(a.Albums) != 2 || a.Albums[0].ProviderID != "m5542" || a.Albums[1].ProviderID != "r777" || a.Albums[1].Type != "Single" {
		t.Fatalf("albums %+v", a.Albums)
	}
	al, err := p.GetAlbum(context.Background(), "m5542", providers.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := al.Releases[0]
	if al.ReleaseDate != "1994-08-22" || al.Type != "Album" || r.Label[0] != "Go! Beat" || len(r.Tracks) != 3 {
		t.Fatalf("album %+v", al)
	}
	if r.Tracks[2].MediumNumber != 2 || r.Tracks[1].MediumNumber != 1 || r.Tracks[0].DurationMs != 302000 || len(r.Media) != 2 {
		t.Errorf("vinyl sides → media: %+v", r.Tracks)
	}
	if _, err := p.GetAlbum(context.Background(), "x1", providers.FetchOptions{}); err == nil {
		t.Error("invalid ID accepted")
	}
}
