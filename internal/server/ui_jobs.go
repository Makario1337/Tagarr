package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/service"
	"tagarr/internal/store"
	"tagarr/internal/worker"
)

func (s *Server) jobRoutes(r chi.Router) {
	r.Get("/jobs", s.handleJobs)
	r.Get("/partials/jobs", s.handleJobsPartial)
	r.Post("/jobs/settings", s.handleJobSettings)
	r.Post("/jobs/pause", s.handleJobPause)
	r.Post("/jobs/refresh-all", s.handleJobAction("all", func(ctx context.Context, w *worker.Worker) (int, error) {
		return w.RefreshAll(ctx)
	}))
	r.Post("/jobs/retry-failed", s.handleJobAction("retry", func(ctx context.Context, w *worker.Worker) (int, error) {
		n, err := w.St.RetryFailedJobs(ctx)
		w.Wake()
		return n, err
	}))
	r.Post("/jobs/clear-failed", s.handleJobAction("clearfailed", func(ctx context.Context, w *worker.Worker) (int, error) {
		return w.St.DeleteJobs(ctx, store.JobFailed)
	}))
	r.Post("/jobs/clear-done", s.handleJobAction("cleardone", func(ctx context.Context, w *worker.Worker) (int, error) {
		return w.St.DeleteJobs(ctx, store.JobDone)
	}))
	r.Post("/jobs/cancel-queued", s.handleJobAction("cancel", func(ctx context.Context, w *worker.Worker) (int, error) {
		return w.St.CancelQueuedJobs(ctx)
	}))
}

// jobFlash turns ?ok=<code>&n=<count> into a message (fixed texts: a link can't make the page say anything else).
func jobFlash(code string, n int) string {
	switch code {
	case "settings":
		return "Refresh settings saved."
	case "paused":
		return "Worker paused: running jobs finish, nothing new starts. Lidarr is still answered from the database."
	case "resumed":
		return "Worker resumed."
	case "all":
		return fmt.Sprintf("Queued %d refresh jobs (one per artist or album and provider).", n)
	case "retry":
		return fmt.Sprintf("Queued %d failed jobs again.", n)
	case "clearfailed":
		return fmt.Sprintf("Removed %d failed jobs.", n)
	case "cleardone":
		return fmt.Sprintf("Removed %d finished jobs.", n)
	case "cancel":
		return fmt.Sprintf("Cancelled %d queued jobs. Scheduled refreshes come back when they are due.", n)
	}
	return ""
}

// jobsData is the live part of the jobs page (polled).
type jobsData struct {
	Enabled bool
	Status  worker.Status
	Counts  map[string]int
	Running []store.Job
	Queued  []store.Job
	Failed  []store.Job
	Done    []store.Job
	Now     int64
	CSRF    string
}

type jobsPage struct {
	Live     *jobsData
	Settings worker.Settings
	Hours    int
	Max      int
}

func (s *Server) jobsData(w http.ResponseWriter, r *http.Request) (*jobsData, error) {
	wk := s.Opts.Worker
	d := &jobsData{Enabled: wk != nil, Now: time.Now().Unix(), CSRF: s.csrfToken(w, r)}
	if wk == nil {
		return d, nil
	}
	ctx := r.Context()
	var err error
	d.Status = wk.Status()
	if d.Counts, err = s.Store.JobCounts(ctx); err != nil {
		return nil, err
	}
	for _, l := range []struct {
		state string
		dst   *[]store.Job
		n     int
	}{
		{store.JobRunning, &d.Running, 20}, {store.JobQueued, &d.Queued, 25}, {store.JobFailed, &d.Failed, 50},
		{store.JobDone, &d.Done, 25},
	} {
		if *l.dst, err = s.Store.ListJobs(ctx, l.state, l.n); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	live, err := s.jobsData(w, r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data := &jobsPage{Live: live, Max: worker.MaxConcurrency}
	if s.Opts.Worker != nil {
		data.Settings = s.Opts.Worker.Settings()
		data.Hours = int(data.Settings.Interval / time.Hour)
	}
	p := s.newPage(w, r, "Jobs", "jobs", data)
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	p.Flash = jobFlash(r.URL.Query().Get("ok"), n)
	s.render(w, http.StatusOK, "jobs", p)
}

func (s *Server) handleJobsPartial(w http.ResponseWriter, r *http.Request) {
	live, err := s.jobsData(w, r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, "jobs-live", live)
}

func (s *Server) noWorker(w http.ResponseWriter, r *http.Request) bool {
	if s.Opts.Worker != nil {
		return false
	}
	http.Error(w, "the background worker is not running", http.StatusServiceUnavailable)
	return true
}

func (s *Server) handleJobSettings(w http.ResponseWriter, r *http.Request) {
	if s.noWorker(w, r) {
		return
	}
	set := s.Opts.Worker.Settings()
	hours, err1 := strconv.Atoi(strings.TrimSpace(r.PostFormValue("interval_hours")))
	conc, err2 := strconv.Atoi(strings.TrimSpace(r.PostFormValue("concurrency")))
	days, err3 := set.AlbumDays, error(nil)
	if v := strings.TrimSpace(r.PostFormValue("album_days")); v != "" { // absent: keep (older forms)
		days, err3 = strconv.Atoi(v)
	}
	if err1 != nil || err2 != nil || err3 != nil {
		s.jobsError(w, r, "Enter whole numbers for the intervals and the concurrency.")
		return
	}
	set.Interval, set.Concurrency, set.AlbumDays = time.Duration(hours)*time.Hour, conc, days
	set.Paused = r.PostFormValue("paused") == "1"
	if err := s.Opts.Worker.SaveSettings(r.Context(), set); err != nil {
		if errors.Is(err, service.ErrInvalid) {
			s.jobsError(w, r, strings.TrimPrefix(err.Error(), service.ErrInvalid.Error()+": "))
			return
		}
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/jobs?ok=settings")
}

// handleJobPause toggles pause from the header button.
func (s *Server) handleJobPause(w http.ResponseWriter, r *http.Request) {
	if s.noWorker(w, r) {
		return
	}
	set := s.Opts.Worker.Settings()
	set.Paused = r.PostFormValue("paused") == "1"
	if err := s.Opts.Worker.SaveSettings(r.Context(), set); err != nil {
		s.serverError(w, r, err)
		return
	}
	code := "resumed"
	if set.Paused {
		code = "paused"
	}
	redirect(w, r, "/jobs?ok="+code)
}

func (s *Server) jobsError(w http.ResponseWriter, r *http.Request, msg string) {
	live, err := s.jobsData(w, r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data := &jobsPage{Live: live, Max: worker.MaxConcurrency, Settings: s.Opts.Worker.Settings()}
	data.Hours = int(data.Settings.Interval / time.Hour)
	p := s.newPage(w, r, "Jobs", "jobs", data)
	p.Error = msg
	s.render(w, http.StatusUnprocessableEntity, "jobs", p)
}

func (s *Server) handleJobAction(code string, fn func(context.Context, *worker.Worker) (int, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.noWorker(w, r) {
			return
		}
		n, err := fn(r.Context(), s.Opts.Worker)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		redirect(w, r, fmt.Sprintf("/jobs?ok=%s&n=%d", code, n))
	}
}
