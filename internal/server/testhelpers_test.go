package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tagarr/internal/db"
	"tagarr/internal/httpx"
	"tagarr/internal/providers"
	"tagarr/internal/service"
	"tagarr/internal/sources"
	"tagarr/internal/store"
	"tagarr/internal/worker"
)

const (
	portisheadID = "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11"
	dummyID      = "48140466-cff6-3222-bd55-63c27e43190d"
)

func testdata(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeMB serves the recorded MusicBrainz ws/2 responses in testdata/musicbrainz.
type fakeMB struct {
	t        testing.TB
	requests atomic.Int64
	fail     atomic.Bool // answer 503 to everything
}

func (f *fakeMB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	if f.fail.Load() {
		http.Error(w, `{"error":"busy"}`, http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	p := strings.TrimPrefix(r.URL.Path, "/ws/2")
	file := ""
	switch {
	case p == "/artist/"+portisheadID:
		file = "mb_artist_portishead.json"
	case p == "/release-group" && q.Get("artist") == portisheadID:
		file = "mb_rg_browse_portishead.json"
	case p == "/release" && q.Get("artist") == portisheadID && q.Get("offset") == "0":
		file = "mb_rel_browse_portishead.json"
	case p == "/release" && q.Get("artist") == portisheadID && q.Get("offset") == "100":
		file = "mb_rel_browse_portishead_p2.json"
	case p == "/release-group/"+dummyID:
		file = "mb_rg_dummy.json"
	case p == "/release" && q.Get("release-group") == dummyID && q.Get("offset") == "0":
		file = "mb_rel_browse_dummy.json"
	case p == "/artist" && q.Get("query") != "":
		file = "mb_search_artist_portishead.json"
	case p == "/release-group" && q.Get("query") != "":
		file = "mb_search_rg_dummy.json"
	}
	if file == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"Not Found"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(testdata(f.t, "musicbrainz/"+file))
}

type stack struct {
	srv     *httptest.Server
	mb      *fakeMB
	mbSrv   *httptest.Server
	svc     *service.Service
	store   *store.Store
	server  *Server
	sources *sources.Manager
	worker  *worker.Worker // not running and not the service's queue: tests drive it directly
}

func newStack(t testing.TB) *stack { return newStackWith(t, nil) }

func newStackWith(t testing.TB, optFn func(*Options)) *stack {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := store.New(d)
	// Change tracking must predate the test's "since" values.
	_ = st.SetSetting(ctx, "recent_tracking_since", "1000")
	fmb := &fakeMB{t: t}
	mbSrv := httptest.NewServer(fmb)
	t.Cleanup(mbSrv.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := providers.NewRegistry()
	src := sources.NewManager(st, reg, log, "test")
	src.ClientHook = func(c *httpx.Client) {
		c.MaxAttempts = 1
		c.BaseBackoff = time.Millisecond
	}
	if err := src.Init(ctx, sources.Seed{MBURL: mbSrv.URL + "/ws/2", MBRateMs: 0}); err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(st, reg, log, service.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	svc.ProviderTTL = src.CacheTTL
	wk := worker.New(svc, log, src.CacheTTL)
	if err := wk.Load(ctx); err != nil {
		t.Fatal(err)
	}
	// Tests call the metadata API from 127.0.0.1 without a key, as an install from before key mode became the
	// default (TestNewInstallRequiresKey covers the new default).
	if err := st.SetSetting(ctx, keyMetadataAuth, AuthLAN); err != nil {
		t.Fatal(err)
	}
	opts := Options{Sources: src, LevelVar: new(slog.LevelVar), Worker: wk}
	if optFn != nil {
		optFn(&opts)
	}
	s, err := New(ctx, svc, st, log, opts)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &stack{srv: ts, mb: fmb, mbSrv: mbSrv, svc: svc, store: st, server: s, sources: src, worker: wk}
}

func (s *stack) get(t testing.TB, path string) (int, http.Header, []byte) {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(s.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func decode(t testing.TB, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, b)
	}
	return v
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func arr(v any) []any          { a, _ := v.([]any); return a }

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// unionKeys returns the union of key sets of a list of objects.
func unionKeys(list []any) []string {
	set := map[string]bool{}
	for _, x := range list {
		for k := range obj(x) {
			set[k] = true
		}
	}
	var out []string
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// ---------------------------------------------------------------- invariants (contract §4.5)

type checker struct {
	t    testing.TB
	name string
}

func (c checker) errorf(format string, a ...any) {
	c.t.Helper()
	c.t.Errorf(c.name+": "+format, a...)
}

func (c checker) array(m map[string]any, key, where string) []any {
	c.t.Helper()
	v, ok := m[key]
	if !ok {
		c.errorf("%s: missing array %q", where, key)
		return nil
	}
	a, ok := v.([]any)
	if !ok {
		c.errorf("%s: %q must be an array, got %s", where, key, jsonType(v))
	}
	for i, x := range a {
		if x == nil {
			c.errorf("%s: %q[%d] is null", where, key, i)
		}
	}
	return a
}

func (c checker) date(m map[string]any, key, where string) {
	c.t.Helper()
	v, ok := m[key]
	if !ok {
		c.errorf("%s: missing %q", where, key)
		return
	}
	if v == nil {
		return
	}
	s, ok := v.(string)
	if !ok || !dateRe.MatchString(s) {
		c.errorf("%s: %q must be YYYY-MM-DD or null, got %v", where, key, v)
	}
}

func (c checker) number(m map[string]any, key, where string) {
	c.t.Helper()
	if _, ok := m[key].(float64); !ok {
		c.errorf("%s: %q must be a number, got %s", where, key, jsonType(m[key]))
	}
}

func (c checker) str(m map[string]any, key, where string) {
	c.t.Helper()
	if _, ok := m[key].(string); !ok {
		c.errorf("%s: %q must be a string, got %s", where, key, jsonType(m[key]))
	}
}

func (c checker) images(m map[string]any, key, where string) {
	for i, im := range c.array(m, key, where) {
		o := obj(im)
		if s, _ := o["CoverType"].(string); s == "" {
			c.errorf("%s: images[%d].CoverType empty", where, i)
		}
		c.str(o, "Url", where+".images")
	}
}

var primaryTypes = map[string]bool{"Album": true, "EP": true, "Single": true, "Broadcast": true, "Other": true}

// Artist checks an artist object. withAlbums: the Albums key must be present.
func (c checker) Artist(m map[string]any, withAlbums bool) {
	c.t.Helper()
	where := "artist " + fmt.Sprint(m["id"])
	c.str(m, "id", where)
	c.str(m, "artistname", where)
	c.str(m, "status", where)
	for _, k := range []string{"oldids", "artistaliases", "genres", "links"} {
		c.array(m, k, where)
	}
	c.images(m, "images", where)
	if !withAlbums {
		return
	}
	for i, al := range c.array(m, "Albums", where) {
		o := obj(al)
		w := fmt.Sprintf("%s.Albums[%d]", where, i)
		c.str(o, "Id", w)
		c.array(o, "OldIds", w)
		c.array(o, "SecondaryTypes", w)
		if len(c.array(o, "ReleaseStatuses", w)) == 0 {
			c.errorf("%s: empty ReleaseStatuses (Lidarr silently drops the album)", w)
		}
		if t, _ := o["Type"].(string); !primaryTypes[t] {
			c.errorf("%s: unknown primary type %q", w, t)
		}
		c.date(o, "ReleaseDate", w)
	}
}

// Album checks an album object, including the artist references Lidarr resolves with a dictionary.
func (c checker) Album(m map[string]any) {
	c.t.Helper()
	where := "album " + fmt.Sprint(m["id"])
	for _, k := range []string{"oldids", "aliases", "secondarytypes", "links", "genres", "releasestatuses"} {
		c.array(m, k, where)
	}
	c.images(m, "images", where)
	c.date(m, "releasedate", where)
	artists := map[string]bool{}
	for _, a := range c.array(m, "artists", where) {
		o := obj(a)
		id, _ := o["id"].(string)
		if artists[id] {
			c.errorf("%s: duplicate artist %s in artists (Lidarr ToDictionary throws)", where, id)
		}
		artists[id] = true
		c.Artist(o, false)
		if _, has := o["Albums"]; has {
			c.errorf("%s: album.artists[] must not carry Albums", where)
		}
	}
	if id, _ := m["artistid"].(string); !artists[id] {
		c.errorf("%s: artistid %s not in artists", where, id)
	}
	for i, r := range c.array(m, "Releases", where) {
		ro := obj(r)
		w := fmt.Sprintf("%s.Releases[%d]", where, i)
		for _, k := range []string{"OldIds", "Country", "Label", "Media"} {
			c.array(ro, k, w)
		}
		c.number(ro, "TrackCount", w)
		c.date(ro, "ReleaseDate", w)
		for _, med := range arr(ro["Media"]) {
			c.number(obj(med), "Position", w+".Media")
		}
		for j, tr := range c.array(ro, "Tracks", w) {
			to := obj(tr)
			tw := fmt.Sprintf("%s.Tracks[%d]", w, j)
			c.array(to, "OldIds", tw)
			c.array(to, "OldRecordingIds", tw)
			for _, k := range []string{"DurationMs", "TrackPosition", "MediumNumber"} {
				c.number(to, k, tw)
			}
			if id, _ := to["ArtistId"].(string); !artists[id] {
				c.errorf("%s: track ArtistId %s not in artists (KeyNotFoundException in Lidarr)", tw, id)
			}
		}
	}
}

func itoa(n int64) string { return fmt.Sprint(n) }

func jsonDecode(r io.Reader, v any) error { return json.NewDecoder(r).Decode(v) }
