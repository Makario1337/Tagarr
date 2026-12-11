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

func TestFetchAllAlbumsButton(t *testing.T) {
	s := newStack(t)
	if _, err := s.svc.ArtistJSON(context.Background(), portisheadID); err != nil {
		t.Fatal(err)
	}
	u := setupAdmin(t, s)
	_, body := u.get("/artists/" + portisheadID)
	if !strings.Contains(body, "/albums/fetch") {
		t.Fatal("no Fetch all albums button")
	}
	resp, _ := u.post("/artists/"+portisheadID+"/albums/fetch", nil)
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/artists/"+portisheadID+"?ok=albums&n=") || strings.HasSuffix(loc, "n=0") {
		t.Fatalf("%d %s", resp.StatusCode, loc)
	}
	_, body = u.get(loc)
	if !strings.Contains(body, "Queued ") {
		t.Error("no flash")
	}
}
