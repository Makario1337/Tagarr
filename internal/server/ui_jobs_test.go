package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"tagarr/internal/store"
)

func TestJobsUI(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	u := setupAdmin(t, s)

	resp, body := u.get("/jobs")
	expect(t, resp, http.StatusOK, "")
	for _, want := range []string{"Refresh settings", `name="interval_hours"`, "Nothing to do right now", `href="/jobs" aria-current="page"`} {
		if !strings.Contains(body, want) {
			t.Errorf("jobs page lacks %q", want)
		}
	}

	// Invalid settings are refused with a message; nothing changes.
	resp, body = u.post("/jobs/settings", url.Values{"interval_hours": {"0"}, "concurrency": {"2"}})
	expect(t, resp, http.StatusUnprocessableEntity, "")
	if !strings.Contains(body, "refresh interval must be between") {
		t.Errorf("no validation message")
	}
	resp, _ = u.post("/jobs/settings", url.Values{"interval_hours": {"12"}, "concurrency": {"3"}, "paused": {"1"}})
	expect(t, resp, http.StatusSeeOther, "/jobs?ok=settings")
	if set := s.worker.Settings(); set.Interval != 12*time.Hour || set.Concurrency != 3 || !set.Paused {
		t.Fatalf("settings = %+v", set)
	}
	if s.svc.Config().RefreshInterval != 12*time.Hour {
		t.Fatal("service interval not updated")
	}
	_, body = u.get("/jobs?ok=settings")
	if !strings.Contains(body, "Refresh settings saved.") || !strings.Contains(body, ">paused<") {
		t.Error("flash or paused pill missing")
	}
	resp, _ = u.post("/jobs/pause", url.Values{"paused": {"0"}})
	expect(t, resp, http.StatusSeeOther, "/jobs?ok=resumed")
	if s.worker.Settings().Paused {
		t.Fatal("still paused")
	}

	// A library artist: refresh all queues it; the jobs list and the artist page show the job.
	if _, err := s.svc.ArtistJSON(ctx, portisheadID); err != nil {
		t.Fatal(err)
	}
	resp, _ = u.post("/jobs/refresh-all", nil)
	expect(t, resp, http.StatusSeeOther, "")
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/jobs?ok=all&n=") || loc == "/jobs?ok=all&n=0" {
		t.Fatalf("refresh all → %s", loc)
	}
	_, body = u.get("/partials/jobs")
	if !strings.Contains(body, "Portishead") || !strings.Contains(body, "refresh all") {
		t.Errorf("queued job not listed:\n%s", body)
	}
	_, body = u.get("/artists/" + portisheadID)
	if !strings.Contains(body, "musicbrainz: queued") {
		t.Error("artist page doesn't show the queued job")
	}
	// The flash text comes from fixed messages only.
	_, body = u.get("/jobs?ok=<script>&n=1")
	if strings.Contains(body, "<script>") {
		t.Error("reflected query text")
	}

	// Run it; then the done list shows it.
	for s.worker.Dispatch(ctx) > 0 {
		s.worker.Wait()
	}
	if d, _ := s.store.ListJobs(ctx, store.JobDone, 10); len(d) == 0 {
		t.Fatal("job did not finish")
	}
	_, body = u.get("/partials/jobs")
	if !strings.Contains(body, "Recently finished") || !strings.Contains(body, "Portishead") {
		t.Error("finished job not listed")
	}
	resp, _ = u.post("/jobs/clear-done", nil)
	expect(t, resp, http.StatusSeeOther, "/jobs?ok=cleardone&n=1")

	// Without a session the jobs pages are closed.
	anon := newUIClient(t, s)
	resp, _ = anon.get("/jobs")
	expect(t, resp, http.StatusSeeOther, "")
	resp, _ = anon.do("POST", "/jobs/refresh-all", url.Values{}, nil)
	if resp.StatusCode == http.StatusSeeOther && strings.HasPrefix(resp.Header.Get("Location"), "/jobs") {
		t.Fatal("anonymous refresh all accepted")
	}
}

func TestLiveJobCounters(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	u := setupAdmin(t, s)

	_, body := u.get("/")
	for _, want := range []string{`hx-get="/partials/nav-jobs"`, `hx-get="/partials/jobs-tile"`} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard lacks %s", want)
		}
	}
	_, body = u.get("/partials/nav-jobs")
	if strings.Contains(body, "pill") {
		t.Errorf("empty queue shows a count: %q", body)
	}
	for _, id := range []string{"a1", "a2"} {
		if err := s.store.EnqueueJob(ctx, store.JobSpec{EntityType: store.Artist, EntityID: id, Provider: "deezer"}); err != nil {
			t.Fatal(err)
		}
	}
	_, body = u.get("/partials/nav-jobs")
	if !strings.Contains(body, `title="Jobs running or ready">2<`) {
		t.Errorf("nav count after queueing two jobs: %q", body)
	}
	resp, body := u.get("/partials/jobs-tile")
	expect(t, resp, http.StatusOK, "")
	if !strings.Contains(body, `<span class="num">2</span>`) {
		t.Errorf("jobs tile: %q", body)
	}
	j, err := s.store.ClaimJob(ctx)
	if err != nil || j == nil {
		t.Fatal(j, err)
	}
	if err := s.store.FailJob(ctx, j.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	_, body = u.get("/partials/nav-jobs")
	if !strings.Contains(body, `class="pill bad" title="Failed jobs">1<`) {
		t.Errorf("nav after a failure: %q", body)
	}

	// Logged out: no counts, the login redirect instead.
	anon := newUIClient(t, s)
	resp, body = anon.do("GET", "/partials/nav-jobs", nil, map[string]string{"HX-Request": "true",
		"HX-Current-URL": s.srv.URL + "/artists?q=tream"})
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("HX-Redirect") != "/login?next=%2Fartists%3Fq%3Dtream" || strings.Contains(body, "pill") {
		t.Errorf("logged-out poll: %d %q", resp.StatusCode, resp.Header.Get("HX-Redirect"))
	}
	resp, _ = anon.do("GET", "/partials/nav-jobs", nil, map[string]string{"HX-Request": "true"})
	if loc := resp.Header.Get("HX-Redirect"); loc != "/login" {
		t.Errorf("logged-out poll without a current page: %q", loc)
	}
}

func TestProviderOutageIsShown(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	u := setupAdmin(t, s)
	s.get(t, "/api/v0.4/artist/"+portisheadID)

	// MusicBrainz goes away: the refresh job waits instead of failing.
	s.mbSrv.Close()
	if _, err := s.worker.Enqueue(ctx, store.Artist, portisheadID, "musicbrainz", 0, "scheduled"); err != nil {
		t.Fatal(err)
	}
	s.worker.Dispatch(ctx)
	s.worker.Wait()
	if f, _ := s.store.ListJobs(ctx, store.JobFailed, 10); len(f) != 0 {
		t.Fatalf("job failed during an outage: %+v", f)
	}
	q, _ := s.store.ListJobs(ctx, store.JobQueued, 10)
	if len(q) != 1 || q[0].Attempts != 0 || !strings.Contains(q[0].LastError, "unreachable: connection refused") {
		t.Fatalf("queued = %+v", q)
	}
	_, body := u.get("/partials/jobs")
	if !strings.Contains(body, "MusicBrainz is unreachable") || !strings.Contains(body, "connection refused") {
		t.Errorf("jobs page doesn't explain the outage: %s", body)
	}
	// The sidebar only warns once it lasts.
	_, body = u.get("/partials/nav-jobs")
	if strings.Contains(body, "offline") {
		t.Error("offline shown for a fresh outage")
	}
	later := time.Now().Add(3 * time.Minute)
	s.store.Now = func() time.Time { return later }
	_, body = u.get("/partials/nav-jobs")
	if !strings.Contains(body, `title="MusicBrainz unreachable">offline<`) {
		t.Errorf("nav during a lasting outage: %q", body)
	}
	_, body = u.get("/partials/jobs-tile")
	if !strings.Contains(body, "MusicBrainz unreachable") || !strings.Contains(body, "tone-warn") {
		t.Errorf("jobs tile during a lasting outage: %q", body)
	}
}
