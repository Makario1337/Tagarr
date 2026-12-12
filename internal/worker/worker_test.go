package worker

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
	"sync/atomic"
	"testing"
	"time"

	"tagarr/internal/db"
	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/service"
	"tagarr/internal/store"
)

const (
	artistA = "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11"
	artistB = "0383dadf-2a4e-4d10-a46a-e9e041da8eb3"
	discogs = "discogs"
)

// fakeProv is a provider whose GetArtist behaviour the tests control.
type fakeProv struct {
	name  string
	calls atomic.Int32
	mu    sync.Mutex
	fn    func(ctx context.Context, id string) (*model.Artist, error)
}

func (f *fakeProv) Name() string { return f.name }
func (f *fakeProv) SearchArtists(context.Context, string, int) ([]model.ArtistSearchResult, error) {
	return nil, nil
}
func (f *fakeProv) SearchAlbums(context.Context, string, string, int) ([]model.AlbumSearchResult, error) {
	return nil, nil
}
func (f *fakeProv) Test(context.Context) error { return nil }
func (f *fakeProv) GetAlbum(context.Context, string, providers.FetchOptions) (*model.Album, error) {
	return nil, httpx.ErrNotFound
}
func (f *fakeProv) GetArtist(ctx context.Context, id string, _ providers.FetchOptions) (*model.Artist, error) {
	f.calls.Add(1)
	f.mu.Lock()
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, id)
	}
	return okArtist(id), nil
}
func (f *fakeProv) set(fn func(ctx context.Context, id string) (*model.Artist, error)) {
	f.mu.Lock()
	f.fn = fn
	f.mu.Unlock()
}

func okArtist(id string) *model.Artist {
	names := map[string]string{artistA: "Portishead", artistB: "Beth Gibbons"}
	n := names[id]
	if n == "" {
		n = "Artist " + id
	}
	return &model.Artist{ID: id, Name: n, SortName: n, Type: "Group", AlbumsComplete: true, Albums: []model.AlbumSummary{}}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	w   *Worker
	svc *service.Service
	st  *store.Store
	clk *clock
	mb  *fakeProv
	dc  *fakeProv
	ttl map[string]time.Duration
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := &clock{t: time.Now().Truncate(time.Second)}
	st := store.New(d)
	st.Now = clk.Now
	mb := &fakeProv{name: ids.SourceMusicBrainz}
	dc := &fakeProv{name: discogs}
	reg := providers.NewRegistry(providers.Entry{Provider: mb, Enabled: true, Priority: 1},
		providers.Entry{Provider: dc, Enabled: true, Priority: 2})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := service.New(st, reg, log, service.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{svc: svc, st: st, clk: clk, mb: mb, dc: dc, ttl: map[string]time.Duration{}}
	e.w = New(svc, log, func(p string) time.Duration { return e.ttl[p] })
	if err := e.w.Load(ctx); err != nil {
		t.Fatal(err)
	}
	svc.Queue = e.w
	return e
}

// addArtist makes id a library artist linked to MusicBrainz and (if withDiscogs) Discogs.
func (e *env) addArtist(t *testing.T, id string, withDiscogs bool) {
	t.Helper()
	ctx := context.Background()
	// These tests are about refreshes: keep matching (which a new artist queues) out of the way.
	if err := e.st.SetMatchAttempt(ctx, store.Artist, id, discogs, "not under test"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ArtistJSON(ctx, id); err != nil { // as Lidarr would: fetches it and marks it in the library
		t.Fatal(err)
	}
	if withDiscogs {
		if err := e.st.Link(ctx, store.Artist, id, discogs, "d-"+id[:4]); err != nil {
			t.Fatal(err)
		}
		if err := e.st.SaveSourceRecord(ctx, store.Artist, id, discogs, "d-"+id[:4], okArtist(id)); err != nil {
			t.Fatal(err)
		}
	}
	e.mb.calls.Store(0)
}

func (e *env) jobs(t *testing.T, state string) []store.Job {
	t.Helper()
	j, err := e.st.ListJobs(context.Background(), state, 100)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// runAll dispatches until nothing is runnable now.
func (e *env) runAll(t *testing.T) {
	t.Helper()
	for i := 0; i < 500; i++ {
		n := e.w.Dispatch(context.Background())
		e.w.Wait()
		if n == 0 {
			return
		}
	}
	t.Fatal("queue did not drain")
}

func TestEnqueueDedupes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, true)

	for i := 0; i < 3; i++ {
		if _, err := e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, PriorityScheduled, "scheduled"); err != nil {
			t.Fatal(err)
		}
	}
	if q := e.jobs(t, store.JobQueued); len(q) != 1 {
		t.Fatalf("queued = %d, want 1 (deduplicated)", len(q))
	}
	// Asking again with a higher priority raises the existing job instead of adding one.
	if err := e.w.EnqueueRefresh(ctx, store.Artist, artistA, ids.SourceMusicBrainz, PriorityManual); err != nil {
		t.Fatal(err)
	}
	q := e.jobs(t, store.JobQueued)
	if len(q) != 1 || q[0].Priority != PriorityManual || q[0].Reason != "manual" {
		t.Fatalf("after raise: %+v", q)
	}
	// Provider "" expands to one job per linked provider; the MB one is merged.
	if n, err := e.w.Enqueue(ctx, store.Artist, artistA, "", PriorityManual, "manual"); err != nil || n != 2 {
		t.Fatalf("expand: n=%d err=%v", n, err)
	}
	if q := e.jobs(t, store.JobQueued); len(q) != 2 {
		t.Fatalf("queued = %d, want 2", len(q))
	}
	e.runAll(t)
	if d := e.jobs(t, store.JobDone); len(d) != 2 {
		t.Fatalf("done = %d, want 2", len(d))
	}
	// Once done, the same work can be queued again.
	if _, err := e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, 0, "scheduled"); err != nil {
		t.Fatal(err)
	}
	if q := e.jobs(t, store.JobQueued); len(q) != 1 {
		t.Fatalf("re-queue after done: %d", len(q))
	}
}

func TestClaimOrderAndProviderLanes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistA, Provider: ids.SourceMusicBrainz, Priority: 0}))
	must(e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistB, Provider: ids.SourceMusicBrainz, Priority: 5}))
	must(e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistA, Provider: discogs, Priority: 0}))

	j1, err := e.st.ClaimJob(ctx)
	must(err)
	if j1 == nil || j1.EntityID != artistB || j1.Attempts != 1 {
		t.Fatalf("first claim = %+v, want the priority-5 job", j1)
	}
	j2, err := e.st.ClaimJob(ctx)
	must(err)
	if j2 == nil || j2.Provider != discogs {
		t.Fatalf("second claim = %+v, want the discogs job (musicbrainz lane busy)", j2)
	}
	if j3, err := e.st.ClaimJob(ctx); err != nil || j3 != nil {
		t.Fatalf("third claim = %+v, %v; want nothing (both lanes busy)", j3, err)
	}
	must(e.st.FinishJob(ctx, j1.ID, ""))
	j4, err := e.st.ClaimJob(ctx)
	must(err)
	if j4 == nil || j4.EntityID != artistA || j4.Provider != ids.SourceMusicBrainz {
		t.Fatalf("after finishing: %+v", j4)
	}
}

func TestCrashRecovery(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_ = e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistA, Provider: ids.SourceMusicBrainz})
	_ = e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistB, Provider: discogs})
	j1, _ := e.st.ClaimJob(ctx)
	j2, _ := e.st.ClaimJob(ctx)
	if j1 == nil || j2 == nil {
		t.Fatal("claims failed")
	}
	// j2 has used up its attempts: a job that keeps crashing Tagarr must not loop forever.
	if _, err := e.st.DB.Exec(`UPDATE jobs SET attempts = max_attempts WHERE id = ?`, j2.ID); err != nil {
		t.Fatal(err)
	}
	// "Crash": nothing finished the jobs. A new process recovers them.
	n, err := e.st.RecoverJobs(ctx)
	if err != nil || n != 2 {
		t.Fatalf("recovered %d, %v", n, err)
	}
	g1, _ := e.st.GetJob(ctx, j1.ID)
	if g1.State != store.JobQueued || g1.Attempts != 1 {
		t.Fatalf("j1 after recovery: %+v", g1)
	}
	g2, _ := e.st.GetJob(ctx, j2.ID)
	if g2.State != store.JobFailed {
		t.Fatalf("j2 after recovery: %+v", g2)
	}
	// Recovered work is not duplicated when the scheduler asks for it again.
	_ = e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistA, Provider: ids.SourceMusicBrainz})
	if q := e.jobs(t, store.JobQueued); len(q) != 1 {
		t.Fatalf("queued = %d", len(q))
	}
}

func TestRetryWithBackoffThenFail(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, false)
	e.mb.set(func(context.Context, string) (*model.Artist, error) { return nil, errors.New("503 from upstream") })

	if _, err := e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, 0, "scheduled"); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 5; attempt++ {
		e.runAll(t)
		if got := e.mb.calls.Load(); got != int32(attempt) {
			t.Fatalf("attempt %d: provider called %d times", attempt, got)
		}
		if attempt == 5 {
			break
		}
		q := e.jobs(t, store.JobQueued)
		if len(q) != 1 || q[0].Attempts != attempt || q[0].LastError == "" {
			t.Fatalf("after attempt %d: %+v", attempt, q)
		}
		want := e.clk.Now().Add(DefaultBackoff(attempt)).Unix()
		if q[0].RunAfter != want {
			t.Fatalf("attempt %d: run_after %d, want %d", attempt, q[0].RunAfter, want)
		}
		// Not before the backoff has passed.
		e.runAll(t)
		if got := e.mb.calls.Load(); got != int32(attempt) {
			t.Fatalf("retried before the backoff passed")
		}
		e.clk.Add(DefaultBackoff(attempt))
	}
	f := e.jobs(t, store.JobFailed)
	if len(f) != 1 || f[0].Attempts != 5 {
		t.Fatalf("failed = %+v", f)
	}
	// The stored data is untouched; Lidarr is still served.
	if _, err := e.svc.ArtistJSON(ctx, artistA); err != nil {
		t.Fatal(err)
	}
	// Retry failed: fresh attempts, and success clears the failure.
	e.mb.set(nil)
	if n, err := e.st.RetryFailedJobs(ctx); err != nil || n != 1 {
		t.Fatalf("retry failed: %d %v", n, err)
	}
	e.runAll(t)
	if f := e.jobs(t, store.JobFailed); len(f) != 0 {
		t.Fatalf("failed after retry: %+v", f)
	}
	if d := e.jobs(t, store.JobDone); len(d) != 1 {
		t.Fatalf("done = %d", len(d))
	}
}

func TestBackoffSchedule(t *testing.T) {
	want := []time.Duration{time.Minute, 4 * time.Minute, 16 * time.Minute, 64 * time.Minute, 256 * time.Minute, 6 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if got := DefaultBackoff(i + 1); got != w {
			t.Errorf("attempt %d: %v, want %v", i+1, got, w)
		}
	}
}

func TestGoneUpstreamIsNotRetried(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, false)
	e.mb.set(func(context.Context, string) (*model.Artist, error) { return nil, httpx.ErrNotFound })
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, 0, "scheduled")
	e.runAll(t)
	f := e.jobs(t, store.JobFailed)
	if len(f) != 1 || f[0].Attempts != 1 {
		t.Fatalf("failed = %+v", f)
	}
	// Never answer Lidarr 404 for it: the stored artist is still served.
	if _, err := e.svc.ArtistJSON(ctx, artistA); err != nil {
		t.Fatal(err)
	}
}

func TestFailingProviderDoesNotBlockOthers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, true)
	e.addArtist(t, artistB, false)

	// Discogs hangs until released; MusicBrainz must still get through its jobs.
	release := make(chan struct{})
	e.dc.set(func(ctx context.Context, id string) (*model.Artist, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, errors.New("discogs is down")
	})
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, discogs, PriorityManual, "manual")
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, 0, "scheduled")
	_, _ = e.w.Enqueue(ctx, store.Artist, artistB, ids.SourceMusicBrainz, 0, "scheduled")

	deadline := time.Now().Add(5 * time.Second)
	for len(e.jobs(t, store.JobDone)) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("musicbrainz jobs blocked; done=%d running=%d", len(e.jobs(t, store.JobDone)), len(e.jobs(t, store.JobRunning)))
		}
		e.w.Dispatch(ctx)
		time.Sleep(5 * time.Millisecond)
	}
	// While a worker job for artistA hangs, Lidarr's request for it is answered from the database at once.
	start := time.Now()
	if _, err := e.svc.ArtistJSON(ctx, artistA); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("metadata request waited %v for the worker", d)
	}
	close(release)
	e.w.Wait()
	q := e.jobs(t, store.JobQueued)
	if len(q) != 1 || q[0].Provider != discogs || q[0].Attempts != 1 {
		t.Fatalf("discogs job should be waiting to retry: %+v", q)
	}
}

func TestOverridesSurviveWorkerRefresh(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, false)
	if err := e.svc.SetOverride(ctx, store.Artist, artistA, "overview", json.RawMessage(`"My own text"`)); err != nil {
		t.Fatal(err)
	}
	e.mb.set(func(_ context.Context, id string) (*model.Artist, error) {
		a := okArtist(id)
		a.Overview = "Changed upstream"
		return a, nil
	})
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, "", PriorityManual, "manual")
	e.runAll(t)
	b, err := e.svc.ArtistJSON(ctx, artistA)
	if err != nil {
		t.Fatal(err)
	}
	var r struct{ Overview string }
	_ = json.Unmarshal(b, &r)
	if r.Overview != "My own text" {
		t.Fatalf("overview = %q", r.Overview)
	}
	ov, _ := e.st.Overrides(ctx, store.Artist, artistA)
	if string(ov["overview"]) != `"My own text"` {
		t.Fatalf("override changed: %s", ov["overview"])
	}
}

func TestSchedulerRespectsTTLAndInterval(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.ttl[ids.SourceMusicBrainz] = 48 * time.Hour
	e.ttl[discogs] = 0 // no TTL: refetched whenever the entity is due
	e.addArtist(t, artistA, true)

	// Make the artist due now.
	if err := e.st.SetNextRefresh(ctx, store.Artist, artistA, e.clk.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	n, err := e.w.Schedule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := e.jobs(t, store.JobQueued)
	if n != 1 || len(q) != 1 || q[0].Provider != discogs {
		t.Fatalf("scheduled %d: %+v; want only discogs (musicbrainz data is fresh)", n, q)
	}
	ent, _ := e.st.GetEntity(ctx, store.Artist, artistA)
	if want := e.clk.Now().Add(24 * time.Hour).Unix(); ent.NextRefreshAt != want {
		t.Fatalf("next refresh %d, want %d (interval)", ent.NextRefreshAt, want)
	}
	// Not due again: nothing new.
	if n, _ := e.w.Schedule(ctx); n != 0 {
		t.Fatalf("scheduled again: %d", n)
	}
	e.runAll(t)

	// After the MusicBrainz TTL has passed, MusicBrainz is due too.
	e.clk.Add(49 * time.Hour)
	_ = e.st.SetNextRefresh(ctx, store.Artist, artistA, e.clk.Now().Add(-time.Second))
	if n, _ := e.w.Schedule(ctx); n != 2 {
		t.Fatalf("after TTL: scheduled %d, want 2", n)
	}
}

func TestSchedulerNextFollowsEarliestExpiry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.ttl[ids.SourceMusicBrainz] = 30 * time.Hour
	e.addArtist(t, artistA, false)
	e.clk.Add(10 * time.Hour)
	_ = e.st.SetNextRefresh(ctx, store.Artist, artistA, e.clk.Now().Add(-time.Second))
	if n, _ := e.w.Schedule(ctx); n != 0 {
		t.Fatalf("scheduled %d, want 0 (fresh)", n)
	}
	ent, _ := e.st.GetEntity(ctx, store.Artist, artistA)
	// Fetched 10 h ago with a 30 h TTL: look again in 20 h, not after the 24 h interval.
	if want := e.clk.Now().Add(20 * time.Hour).Unix(); ent.NextRefreshAt != want {
		t.Fatalf("next = %d, want %d", ent.NextRefreshAt, want)
	}
}

func TestPause(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, false)
	s := e.w.Settings()
	s.Paused = true
	if err := e.w.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetNextRefresh(ctx, store.Artist, artistA, e.clk.Now().Add(-time.Second))
	if n, _ := e.w.Schedule(ctx); n != 0 {
		t.Fatalf("paused scheduler queued %d", n)
	}
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, PriorityManual, "manual")
	if n := e.w.Dispatch(ctx); n != 0 {
		t.Fatalf("paused worker started %d jobs", n)
	}
	// The setting persists across restarts.
	w2 := New(e.svc, nil, nil)
	if err := w2.Load(ctx); err != nil || !w2.Settings().Paused {
		t.Fatalf("reloaded paused = %v (%v)", w2.Settings().Paused, err)
	}
	s.Paused = false
	_ = e.w.SaveSettings(ctx, s)
	e.runAll(t)
	if d := e.jobs(t, store.JobDone); len(d) != 1 {
		t.Fatalf("done after resume = %d", len(d))
	}
}

func TestSettingsValidateAndApply(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, bad := range []Settings{{Interval: 30 * time.Minute, Concurrency: 2}, {Interval: 24 * time.Hour, Concurrency: 0},
		{Interval: 24 * time.Hour, Concurrency: 99}} {
		if err := e.w.SaveSettings(ctx, bad); !errors.Is(err, service.ErrInvalid) {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
	e.addArtist(t, artistA, false)
	if err := e.w.SaveSettings(ctx, Settings{Interval: 6 * time.Hour, Concurrency: 3}); err != nil {
		t.Fatal(err)
	}
	if got := e.svc.Config().RefreshInterval; got != 6*time.Hour {
		t.Fatalf("service interval = %v", got)
	}
	// Pending refreshes move to the new interval.
	ent, _ := e.st.GetEntity(ctx, store.Artist, artistA)
	if ent.NextRefreshAt != ent.LastRefreshedAt+6*3600 {
		t.Fatalf("next %d, last %d", ent.NextRefreshAt, ent.LastRefreshedAt)
	}
}

func TestShutdownRequeuesWithoutCountingAttempt(t *testing.T) {
	e := newEnv(t)
	e.addArtist(t, artistA, false)
	started := make(chan struct{})
	e.mb.set(func(ctx context.Context, _ string) (*model.Artist, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	e.w.Poll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	_, _ = e.w.Enqueue(context.Background(), store.Artist, artistA, ids.SourceMusicBrainz, PriorityManual, "manual")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("job never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	q := e.jobs(t, store.JobQueued)
	if len(q) != 1 || q[0].Attempts != 0 {
		t.Fatalf("after shutdown: %+v", q)
	}
}

func TestRefreshAllAndStaleIDs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, true)
	e.addArtist(t, artistB, false)
	n, err := e.w.RefreshAll(ctx)
	if err != nil || n != 3 {
		t.Fatalf("refresh all: %d %v", n, err)
	}
	// artistB is deleted before its job runs: the job fails for good instead of retrying.
	if err := e.st.DeleteEntity(ctx, store.Artist, artistB); err != nil {
		t.Fatal(err)
	}
	e.runAll(t)
	if d := e.jobs(t, store.JobDone); len(d) != 2 {
		t.Fatalf("done = %+v", d)
	}
	f := e.jobs(t, store.JobFailed)
	if len(f) != 1 || f[0].EntityID != artistB || f[0].Attempts != 1 {
		t.Fatalf("failed = %+v", f)
	}
}

func TestPrune(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_ = e.st.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: artistA, Provider: ids.SourceMusicBrainz})
	j, _ := e.st.ClaimJob(ctx)
	_ = e.st.FinishJob(ctx, j.ID, "")
	e.clk.Add(8 * 24 * time.Hour)
	e.w.prune(ctx)
	if d := e.jobs(t, store.JobDone); len(d) != 0 {
		t.Fatalf("old done job kept: %+v", d)
	}
}

func TestMatchJobRunsAndMissesAreRetriedMonthly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.svc.ArtistJSON(ctx, artistA); err != nil {
		t.Fatal(err)
	}
	q := e.jobs(t, "queued")
	if len(q) != 1 || q[0].Kind != store.JobMatch || q[0].Provider != discogs {
		t.Fatalf("queued %+v, want one discogs match", q)
	}
	e.runAll(t)
	done := e.jobs(t, "done")
	if len(done) != 1 || !strings.Contains(done[0].LastError, "no confident match") {
		t.Fatalf("done %+v", done)
	}
	// The scheduler doesn't search again for a month.
	e.clk.Add(25 * time.Hour)
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	for _, j := range e.jobs(t, "queued") {
		if j.Kind == store.JobMatch {
			t.Fatalf("match queued again after a day: %+v", j)
		}
	}
	e.runAll(t)
	e.clk.Add(31 * 24 * time.Hour)
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, j := range e.jobs(t, "queued") {
		found = found || j.Kind == store.JobMatch
	}
	if !found {
		t.Error("match not retried after a month")
	}
}

// albumID makes a valid (v4) album MBID from a number.
func albumID(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", i) }

func TestAlbumDetailsAreFetchedInTheBackground(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, false)
	for i := 1; i <= 60; i++ { // albums of a library artist that Lidarr doesn't have
		id := albumID(i)
		if err := e.st.EnsureEntity(ctx, store.Album, id, ids.SourceMusicBrainz, artistA); err != nil {
			t.Fatal(err)
		}
		if err := e.st.Link(ctx, store.Album, id, ids.SourceMusicBrainz, id); err != nil {
			t.Fatal(err)
		}
	}
	countDetails := func() int {
		n, err := e.st.QueuedJobsWithReason(ctx, ReasonAlbumDetails)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countDetails(); n != albumDetailsQueue {
		t.Fatalf("queued %d album-details jobs, want the cap %d", n, albumDetailsQueue)
	}
	for _, j := range e.jobs(t, "queued") {
		if j.Reason == ReasonAlbumDetails && j.Priority != PriorityBackground {
			t.Fatalf("priority %d", j.Priority)
		}
	}
	e.runAll(t) // the fake has no albums: they fail as gone upstream
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countDetails(); n != 10 {
		t.Fatalf("next pass queued %d, want the remaining 10", n)
	}
	e.runAll(t)
	// Nothing again before the period is over, even after failures.
	e.clk.Add(13 * 24 * time.Hour)
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countDetails(); n != 0 {
		t.Fatalf("queued %d after 13 days", n)
	}
	e.clk.Add(2 * 24 * time.Hour)
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countDetails(); n == 0 {
		t.Fatal("not queued again after 15 days")
	}
	// Off: nothing new is queued.
	e.runAll(t)
	set := e.w.Settings()
	set.AlbumDays = 0
	if err := e.w.SaveSettings(ctx, set); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(30 * 24 * time.Hour)
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countDetails(); n != 0 {
		t.Fatalf("queued %d while off", n)
	}
	set.AlbumDays = 400
	if err := e.w.SaveSettings(ctx, set); err == nil {
		t.Error("400 days accepted")
	}
}

func TestAlbumDetailsForArtistsOnlyInTagarr(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.st.SetMatchAttempt(ctx, store.Artist, artistB, discogs, "not under test"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ImportArtist(ctx, artistB); err != nil { // opened in Tagarr, not added in Lidarr
		t.Fatal(err)
	}
	id := albumID(1)
	if err := e.st.EnsureEntity(ctx, store.Album, id, ids.SourceMusicBrainz, artistB); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Link(ctx, store.Album, id, ids.SourceMusicBrainz, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.Schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.QueuedJobsWithReason(ctx, ReasonAlbumDetails); n != 1 {
		t.Errorf("queued %d album-details jobs, want 1", n)
	}
}

func TestUnreachableProviderWaitsWithoutUsingAttempts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.addArtist(t, artistA, true)
	e.addArtist(t, artistB, false)
	down := &httpx.UnreachableError{Host: "musicbrainz.org", Reason: "DNS lookup failed", Err: errors.New("lookup musicbrainz.org: server misbehaving")}
	e.mb.set(func(context.Context, string) (*model.Artist, error) {
		return nil, fmt.Errorf("musicbrainz: after 5 attempts: %w", down)
	})
	for _, id := range []string{artistA, artistB} {
		if _, err := e.w.Enqueue(ctx, store.Artist, id, ids.SourceMusicBrainz, 0, "scheduled"); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, discogs, 0, "scheduled")

	// One try: the MusicBrainz job fails; both its jobs wait a minute, no attempt used. Discogs isn't affected.
	e.runAll(t)
	if got := e.mb.calls.Load(); got != 1 {
		t.Fatalf("musicbrainz called %d times during the outage, want 1", got)
	}
	if d := e.jobs(t, store.JobDone); len(d) != 1 || d[0].Provider != discogs {
		t.Fatalf("discogs job should be done: %+v", d)
	}
	q := e.jobs(t, store.JobQueued)
	if len(q) != 2 {
		t.Fatalf("queued = %+v", q)
	}
	until := e.clk.Now().Add(time.Minute).Unix()
	for _, j := range q {
		if j.Attempts != 0 || j.RunAfter != until {
			t.Fatalf("job should wait a minute without an attempt: attempts=%d run_after=%d want %d", j.Attempts, j.RunAfter, until)
		}
	}
	if q[0].LastError != "musicbrainz.org unreachable: DNS lookup failed" && q[1].LastError != "musicbrainz.org unreachable: DNS lookup failed" {
		t.Fatalf("short error expected: %q / %q", q[0].LastError, q[1].LastError)
	}
	o := e.w.Status().Outages
	if len(o) != 1 || o[0].Provider != ids.SourceMusicBrainz || o[0].Tries != 1 {
		t.Fatalf("outages = %+v", o)
	}
	// A job queued during the pause (e.g. by Lidarr) waits too.
	_, _ = e.st.DeleteJobs(ctx, store.JobDone)
	_, _ = e.w.Enqueue(ctx, store.Artist, artistA, ids.SourceMusicBrainz, PriorityManual, "manual")
	e.runAll(t)
	if got := e.mb.calls.Load(); got != 1 {
		t.Fatalf("a new job tried an unreachable provider before the pause ended")
	}

	// The pause grows while the outage lasts, and many tries never fail a job.
	for try := 2; try <= 8; try++ {
		e.clk.Add(OutagePause(try - 1))
		e.runAll(t)
		if got := e.mb.calls.Load(); got != int32(try) {
			t.Fatalf("try %d: provider called %d times", try, got)
		}
	}
	if f := e.jobs(t, store.JobFailed); len(f) != 0 {
		t.Fatalf("jobs failed during an outage: %+v", f)
	}
	if o := e.w.Outages(); o[0].Until.Sub(e.clk.Now()) != 15*time.Minute {
		t.Fatalf("pause should top out at 15 minutes: %v", o[0].Until.Sub(e.clk.Now()))
	}

	// Back: the next try succeeds, the outage ends and the waiting jobs run.
	e.mb.set(nil)
	e.clk.Add(15 * time.Minute)
	e.runAll(t)
	if o := e.w.Outages(); len(o) != 0 {
		t.Fatalf("outage not cleared: %+v", o)
	}
	if q := e.jobs(t, store.JobQueued); len(q) != 0 {
		t.Fatalf("jobs still waiting: %+v", q)
	}
}

func TestOutagePause(t *testing.T) {
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		if got := OutagePause(i + 1); got != want {
			t.Errorf("OutagePause(%d) = %v, want %v", i+1, got, want)
		}
	}
}
