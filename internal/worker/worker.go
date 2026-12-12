// Package worker runs Tagarr's background refreshes from a persistent SQLite job queue.
//
// Lidarr is always answered from the database; the worker keeps that data fresh. Work is split into one job per
// entity and provider, so a provider that is down only delays its own jobs. Jobs survive restarts: a job that was
// running when Tagarr stopped is queued again (a graceful shutdown doesn't count it as an attempt). Failed attempts
// are retried with exponential backoff. Provider requests made by the worker go through the same rate limiters as
// Lidarr's requests, but Lidarr's (foreground) requests always go first.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/service"
	"tagarr/internal/store"
)

// Setting keys in the settings table.
const (
	KeyInterval    = "refresh_interval_hours"
	KeyConcurrency = "worker_concurrency"
	KeyPaused      = "worker_paused"
	KeyAlbumDays   = "album_details_days"
)

// Limits for the settings.
const (
	DefaultInterval    = 24 * time.Hour
	MinInterval        = time.Hour
	MaxInterval        = 90 * 24 * time.Hour
	DefaultConcurrency = 2
	MaxConcurrency     = 8
	DefaultAlbumDays   = 14
	MaxAlbumDays       = 365
	// albumDetailsQueue caps the album-details jobs waiting at once, so they trickle in behind everything else.
	albumDetailsQueue = 50
	// ReasonAlbumDetails marks the background fetches of albums Lidarr doesn't have.
	ReasonAlbumDetails = "album details"
)

// Priorities: higher runs first.
const (
	PriorityBackground = -1 // album details: after everything Lidarr has
	PriorityScheduled  = 0
	PriorityRefreshAll = 1
	PriorityManual     = 5
	PriorityOnDemand   = 10
)

// Settings are the user-adjustable worker settings.
type Settings struct {
	Interval    time.Duration // how often a library entity is refreshed
	Concurrency int           // jobs running at once (at most one per provider)
	Paused      bool
	// AlbumDays: albums of library artists that Lidarr doesn't have are fetched, and fetched again after this many
	// days (0 = never in the background).
	AlbumDays int
}

// Validate checks the settings' bounds.
func (s Settings) Validate() error {
	if s.Interval < MinInterval || s.Interval > MaxInterval {
		return fmt.Errorf("%w: the refresh interval must be between %d hour and %d days", service.ErrInvalid,
			int(MinInterval.Hours()), int(MaxInterval.Hours()/24))
	}
	if s.Concurrency < 1 || s.Concurrency > MaxConcurrency {
		return fmt.Errorf("%w: concurrency must be between 1 and %d", service.ErrInvalid, MaxConcurrency)
	}
	if s.AlbumDays < 0 || s.AlbumDays > MaxAlbumDays {
		return fmt.Errorf("%w: the album details interval must be between 0 (off) and %d days", service.ErrInvalid, MaxAlbumDays)
	}
	return nil
}

// Worker owns the job queue. Create it with New, call Load, then Run.
type Worker struct {
	Svc *service.Service
	St  *store.Store
	Log *slog.Logger
	// TTL returns a provider's cache TTL: a provider's data is not fetched again before it is this old.
	TTL func(provider string) time.Duration

	// Tunables (tests shorten them).
	JobTimeout    time.Duration // one job; a timeout counts as a failed attempt
	Poll          time.Duration // longest the dispatcher sleeps without being woken
	ScheduleEvery time.Duration
	PruneEvery    time.Duration
	Backoff       func(attempt int) time.Duration

	mu       sync.Mutex
	settings Settings
	outages  map[string]*Outage // providers that can't be reached
	active   int
	lastScan time.Time
	scanned  int

	wake chan struct{}
	done chan struct{} // a job finished
	wg   sync.WaitGroup
}

// New creates a worker with default settings (call Load to read the saved ones).
func New(svc *service.Service, log *slog.Logger, ttl func(string) time.Duration) *Worker {
	if log == nil {
		log = slog.Default()
	}
	if ttl == nil {
		ttl = func(string) time.Duration { return 0 }
	}
	return &Worker{
		Svc: svc, St: svc.Store, Log: log, TTL: ttl,
		JobTimeout: 10 * time.Minute, Poll: 5 * time.Second, ScheduleEvery: time.Minute, PruneEvery: time.Hour,
		Backoff:  DefaultBackoff,
		settings: Settings{Interval: DefaultInterval, Concurrency: DefaultConcurrency},
		outages:  map[string]*Outage{},
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}, MaxConcurrency),
	}
}

// DefaultBackoff waits 1 min, 4 min, 16 min, 64 min … between attempts, at most 6 hours.
func DefaultBackoff(attempt int) time.Duration {
	d := time.Minute
	for i := 1; i < attempt && d < 6*time.Hour; i++ {
		d *= 4
	}
	return min(d, 6*time.Hour)
}

// Load reads the saved settings and applies the refresh interval to the service.
func (w *Worker) Load(ctx context.Context) error {
	s := Settings{Interval: DefaultInterval, Concurrency: DefaultConcurrency, AlbumDays: DefaultAlbumDays}
	if v, ok, err := w.St.GetSetting(ctx, KeyAlbumDays); err != nil {
		return err
	} else if ok {
		if n, err := strconv.Atoi(v); err == nil {
			s.AlbumDays = n
		}
	}
	if v, ok, err := w.St.GetSetting(ctx, KeyInterval); err != nil {
		return err
	} else if ok {
		if h, err := strconv.Atoi(v); err == nil {
			s.Interval = time.Duration(h) * time.Hour
		}
	}
	if v, ok, err := w.St.GetSetting(ctx, KeyConcurrency); err != nil {
		return err
	} else if ok {
		if n, err := strconv.Atoi(v); err == nil {
			s.Concurrency = n
		}
	}
	s.Paused = w.St.SettingOr(ctx, KeyPaused, "0") == "1"
	if s.Validate() != nil {
		s.Interval = min(max(s.Interval, MinInterval), MaxInterval)
		s.Concurrency = min(max(s.Concurrency, 1), MaxConcurrency)
		s.AlbumDays = min(max(s.AlbumDays, 0), MaxAlbumDays)
	}
	w.apply(s)
	return nil
}

func (w *Worker) apply(s Settings) {
	w.mu.Lock()
	w.settings = s
	w.mu.Unlock()
	cfg := w.Svc.Config()
	cfg.RefreshInterval = s.Interval
	w.Svc.SetConfig(cfg)
}

// Settings returns the current settings.
func (w *Worker) Settings() Settings {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.settings
}

// SaveSettings validates, stores and applies new settings. A changed interval reschedules pending refreshes.
func (w *Worker) SaveSettings(ctx context.Context, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	old := w.Settings()
	paused := "0"
	if s.Paused {
		paused = "1"
	}
	if err := w.St.WithTx(ctx, func(st *store.Store) error {
		for k, v := range map[string]string{
			KeyInterval: strconv.Itoa(int(s.Interval / time.Hour)), KeyConcurrency: strconv.Itoa(s.Concurrency), KeyPaused: paused,
			KeyAlbumDays: strconv.Itoa(s.AlbumDays),
		} {
			if err := st.SetSetting(ctx, k, v); err != nil {
				return err
			}
		}
		if s.Interval != old.Interval {
			return st.Reschedule(ctx, int64(s.Interval/time.Second))
		}
		return nil
	}); err != nil {
		return err
	}
	w.apply(s)
	if s.Paused != old.Paused {
		w.Log.Info("worker " + map[bool]string{true: "paused", false: "resumed"}[s.Paused])
	}
	w.Wake()
	return nil
}

// Wake makes the dispatcher look at the queue now.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func reasonFor(priority int) string {
	switch {
	case priority >= PriorityOnDemand:
		return "on demand"
	case priority >= PriorityManual:
		return "manual"
	case priority >= PriorityRefreshAll:
		return "refresh all"
	}
	return "scheduled"
}

// EnqueueRefresh implements service.Enqueuer. An empty provider means every enabled provider the entity is linked
// to (one job each).
func (w *Worker) EnqueueRefresh(ctx context.Context, t, id, provider string, priority int) error {
	_, err := w.Enqueue(ctx, t, id, provider, priority, reasonFor(priority))
	return err
}

// EnqueueMatch implements service.Enqueuer.
func (w *Worker) EnqueueMatch(ctx context.Context, t, id, provider string, priority int) error {
	reason := "new artist"
	if priority >= PriorityManual {
		reason = "manual"
	}
	if err := w.St.EnqueueJob(ctx, store.JobSpec{Kind: store.JobMatch, EntityType: t, EntityID: id, Provider: provider,
		Priority: priority, Reason: reason, Fresh: priority >= PriorityManual}); err != nil {
		return err
	}
	w.Wake()
	return nil
}

// Enqueue queues refresh jobs and returns how many providers were queued.
func (w *Worker) Enqueue(ctx context.Context, t, id, provider string, priority int, reason string) (int, error) {
	provs := []string{provider}
	if provider == "" {
		var err error
		if provs, err = w.Svc.RefreshProviders(ctx, t, id); err != nil {
			return 0, err
		}
	}
	for _, p := range provs {
		if err := w.St.EnqueueJob(ctx, store.JobSpec{
			EntityType: t, EntityID: id, Provider: p, Priority: priority, Reason: reason, Fresh: priority >= PriorityManual,
		}); err != nil {
			return 0, err
		}
	}
	if len(provs) > 0 {
		w.Wake()
	}
	return len(provs), nil
}

// RefreshAll queues every library artist and album from all its providers, regardless of cache age.
func (w *Worker) RefreshAll(ctx context.Context) (int, error) {
	type item struct{ t, id, p string }
	var items []item
	for _, t := range []string{store.Artist, store.Album} {
		list, err := w.St.LibraryEntities(ctx, t)
		if err != nil {
			return 0, err
		}
		for _, id := range list {
			provs, err := w.Svc.RefreshProviders(ctx, t, id)
			if err != nil {
				return 0, err
			}
			for _, p := range provs {
				items = append(items, item{t, id, p})
			}
		}
	}
	err := w.St.WithTx(ctx, func(st *store.Store) error {
		for _, it := range items {
			if err := st.EnqueueJob(ctx, store.JobSpec{EntityType: it.t, EntityID: it.id, Provider: it.p,
				Priority: PriorityRefreshAll, Reason: "refresh all"}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	w.Log.Info("refresh all queued", "jobs", len(items))
	w.Wake()
	return len(items), nil
}

// ---------------------------------------------------------------- scheduler

// Status describes the scheduler for the UI.
type Status struct {
	Settings
	Active      int       // jobs running in this process
	LastScan    time.Time // last scheduler pass
	LastScanned int       // entities it looked at
	Outages     []Outage  // providers that can't be reached
}

func (w *Worker) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	return Status{Settings: w.settings, Active: w.active, LastScan: w.lastScan, LastScanned: w.scanned, Outages: w.outagesLocked()}
}

// Schedule queues refresh jobs for library entities whose refresh is due. A provider whose stored data is younger
// than its cache TTL is skipped, and the entity is looked at again when that data expires. Returns the number of
// jobs queued.
func (w *Worker) Schedule(ctx context.Context) (int, error) {
	if w.Settings().Paused {
		return 0, nil
	}
	queued, scanned := 0, 0
	for _, t := range []string{store.Artist, store.Album} {
		for scanned < 5000 {
			due, err := w.St.DueForRefresh(ctx, t, 200)
			if err != nil {
				return queued, err
			}
			if len(due) == 0 {
				break
			}
			for _, id := range due {
				n, err := w.scheduleEntity(ctx, t, id)
				if err != nil {
					return queued, err
				}
				queued += n
				scanned++
			}
		}
	}
	n, err := w.scheduleAlbumDetails(ctx)
	if err != nil {
		return queued, err
	}
	queued += n
	w.mu.Lock()
	w.lastScan, w.scanned = w.St.Now(), scanned
	w.mu.Unlock()
	if queued > 0 {
		w.Log.Info("scheduled refreshes", "entities", scanned, "jobs", queued)
		w.Wake()
	}
	return queued, nil
}

// scheduleAlbumDetails queues fetches of albums Lidarr doesn't have (of artists it has) whose data is missing or
// older than AlbumDays, a few at a time.
func (w *Worker) scheduleAlbumDetails(ctx context.Context) (int, error) {
	days := w.Settings().AlbumDays
	if days <= 0 {
		return 0, nil
	}
	waiting, err := w.St.QueuedJobsWithReason(ctx, ReasonAlbumDetails)
	if err != nil || waiting >= albumDetailsQueue {
		return 0, err
	}
	now := w.St.Now()
	period := time.Duration(days) * 24 * time.Hour
	due, err := w.St.AlbumsDueForDetails(ctx, now.Add(-period).Unix(), albumDetailsQueue-waiting)
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, id := range due {
		provs, err := w.Svc.RefreshProviders(ctx, store.Album, id)
		if err != nil {
			return queued, err
		}
		for _, p := range provs {
			if err := w.St.EnqueueJob(ctx, store.JobSpec{EntityType: store.Album, EntityID: id, Provider: p,
				Priority: PriorityBackground, Reason: ReasonAlbumDetails}); err != nil {
				return queued, err
			}
			queued++
		}
		// Not again before the period is over, even if the fetch fails (an album gone upstream isn't retried daily).
		if err := w.St.SetNextRefresh(ctx, store.Album, id, now.Add(period)); err != nil {
			return queued, err
		}
	}
	return queued, nil
}

func (w *Worker) scheduleEntity(ctx context.Context, t, id string) (int, error) {
	now := w.St.Now()
	provs, err := w.Svc.RefreshProviders(ctx, t, id)
	if err != nil {
		return 0, err
	}
	fetched, err := w.St.RecordTimes(ctx, t, id)
	if err != nil {
		return 0, err
	}
	// If nothing is queued, the entity is looked at again after the interval or when the first provider's data
	// expires, whichever comes first. A successful refresh sets the next one itself.
	next := now.Add(w.Settings().Interval)
	queued := 0
	for _, p := range provs {
		ttl := w.TTL(p)
		at, ok := fetched[p]
		if ok && ttl > 0 {
			expires := time.Unix(at, 0).Add(ttl)
			if expires.Sub(now) > ttl/20 { // still fresh (with a little slack for scheduling jitter)
				if expires.Before(next) {
					next = expires
				}
				continue
			}
		}
		if err := w.St.EnqueueJob(ctx, store.JobSpec{EntityType: t, EntityID: id, Provider: p,
			Priority: PriorityScheduled, Reason: "scheduled"}); err != nil {
			return queued, err
		}
		queued++
	}
	if t == store.Artist {
		due, err := w.Svc.DueMatches(ctx, id, false)
		if err != nil {
			return queued, err
		}
		for _, p := range due {
			if err := w.St.EnqueueJob(ctx, store.JobSpec{Kind: store.JobMatch, EntityType: t, EntityID: id, Provider: p,
				Priority: PriorityScheduled, Reason: "scheduled"}); err != nil {
				return queued, err
			}
			queued++
		}
	}
	if next.Sub(now) < time.Minute {
		next = now.Add(time.Minute)
	}
	return queued, w.St.SetNextRefresh(ctx, t, id, next)
}

// ---------------------------------------------------------------- dispatcher

// Run recovers jobs interrupted by a crash, then schedules, dispatches and prunes until ctx is cancelled. It
// returns after the running jobs have been stopped and queued again.
func (w *Worker) Run(ctx context.Context) {
	if n, err := w.St.RecoverJobs(ctx); err != nil {
		w.Log.Error("job recovery failed", "err", err)
	} else if n > 0 {
		w.Log.Info("requeued jobs interrupted by a restart", "jobs", n)
	}
	w.prune(ctx)

	schedule := time.NewTicker(w.ScheduleEvery)
	defer schedule.Stop()
	prune := time.NewTicker(w.PruneEvery)
	defer prune.Stop()
	firstScan := time.NewTimer(min(10*time.Second, w.ScheduleEvery))
	defer firstScan.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		w.Dispatch(ctx)
		timer.Reset(w.sleepFor(ctx))
		select {
		case <-ctx.Done():
			w.wg.Wait()
			return
		case <-w.wake:
		case <-w.done:
		case <-timer.C:
		case <-firstScan.C:
			w.schedule(ctx)
		case <-schedule.C:
			w.schedule(ctx)
		case <-prune.C:
			w.prune(ctx)
		}
	}
}

func (w *Worker) schedule(ctx context.Context) {
	if _, err := w.Schedule(ctx); err != nil && ctx.Err() == nil {
		w.Log.Error("scheduler failed", "err", err)
	}
}

func (w *Worker) prune(ctx context.Context) {
	now := w.St.Now()
	if err := w.St.PruneJobs(ctx, now.Add(-7*24*time.Hour).Unix(), now.Add(-30*24*time.Hour).Unix(), 2000); err != nil && ctx.Err() == nil {
		w.Log.Warn("pruning jobs failed", "err", err)
	}
}

// sleepFor returns how long the dispatcher may sleep: until the next backed-off job is due, at most Poll.
func (w *Worker) sleepFor(ctx context.Context) time.Duration {
	d := w.Poll
	if at, err := w.St.NextJobAt(ctx); err == nil && at > 0 {
		if until := time.Until(time.Unix(at, 0)); until < d {
			d = max(until, 50*time.Millisecond)
		}
	}
	return d
}

// Dispatch starts queued jobs until the concurrency limit is reached or nothing is runnable. It returns the
// number of jobs started.
func (w *Worker) Dispatch(ctx context.Context) int {
	// Jobs queued for an unreachable provider since its last try (by Lidarr or the scheduler) wait with the rest.
	now := w.St.Now()
	for _, o := range w.Outages() {
		if o.Until.After(now) {
			if _, err := w.St.DelayProviderJobs(ctx, o.Provider, o.Until.Unix()); err != nil && ctx.Err() == nil {
				w.Log.Warn("delaying jobs of an unreachable provider failed", "provider", o.Provider, "err", err)
			}
		}
	}
	started := 0
	for ctx.Err() == nil {
		w.mu.Lock()
		s, active := w.settings, w.active
		w.mu.Unlock()
		if s.Paused || active >= s.Concurrency {
			break
		}
		j, err := w.St.ClaimJob(ctx)
		if err != nil {
			if ctx.Err() == nil {
				w.Log.Error("claiming a job failed", "err", err)
			}
			break
		}
		if j == nil {
			break
		}
		w.mu.Lock()
		w.active++
		w.mu.Unlock()
		w.wg.Add(1)
		started++
		go func() {
			defer w.wg.Done()
			w.runJob(ctx, j)
			w.mu.Lock()
			w.active--
			w.mu.Unlock()
			select {
			case w.done <- struct{}{}:
			default:
			}
		}()
	}
	return started
}

// Wait blocks until the jobs started by Dispatch have finished.
func (w *Worker) Wait() { w.wg.Wait() }

func (w *Worker) runJob(ctx context.Context, j *store.Job) {
	jctx, cancel := context.WithTimeout(ctx, w.JobTimeout)
	defer cancel()
	start := time.Now()
	var note string
	var err error
	switch j.Kind {
	case store.JobRefresh:
		note, err = w.Svc.RefreshJob(jctx, j.EntityType, j.EntityID, j.Provider)
	case store.JobMatch:
		note, err = w.Svc.MatchJob(jctx, j.EntityType, j.EntityID, j.Provider)
	default:
		err = fmt.Errorf("%w: unknown job kind %q", service.ErrGoneUpstream, j.Kind)
	}
	// Record the outcome even while shutting down.
	bg := context.WithoutCancel(ctx)
	log := w.Log.With("job", j.ID, "type", j.EntityType, "id", j.EntityID, "provider", j.Provider, "attempt", j.Attempts)
	var ue *httpx.UnreachableError
	unreachable := err != nil && ctx.Err() == nil && errors.As(err, &ue)
	// Only a job that reached the provider ends an outage (a skipped job made no request).
	if !unreachable && ctx.Err() == nil && !strings.Contains(note, "skipped") {
		if o, ended := w.markReachable(j.Provider); ended {
			w.Log.Info("provider reachable again", "provider", j.Provider, "after", w.St.Now().Sub(o.Since).Round(time.Second).String())
		}
	}
	switch {
	case err == nil:
		log.Debug("job done", "ms", time.Since(start).Milliseconds(), "note", note)
		err = w.St.FinishJob(bg, j.ID, note)
	case ctx.Err() != nil:
		log.Info("job interrupted by shutdown; it will run again after the restart")
		err = w.St.RequeueJob(bg, j.ID)
	case unreachable:
		// No answer at all: the provider (or the network) is down, not this job. Wait without using an attempt.
		o := w.markUnreachable(j.Provider, ue)
		wait := o.Until.Sub(w.St.Now())
		if o.Tries == 1 {
			w.Log.Warn("provider unreachable; its jobs wait", "provider", j.Provider, "reason", ue.Reason, "cause", ue.Err, "retry_in", wait.String())
		} else {
			log.Debug("provider still unreachable", "tries", o.Tries, "retry_in", wait.String())
		}
		if err = w.St.PostponeJob(bg, j.ID, o.Until.Unix(), ue.Error()); err == nil {
			_, err = w.St.DelayProviderJobs(bg, j.Provider, o.Until.Unix())
		}
	case errors.Is(err, service.ErrGoneUpstream) || j.Attempts >= j.MaxAttempts:
		log.Warn("job failed", "err", err)
		err = w.St.FailJob(bg, j.ID, errText(err))
	default:
		wait := w.Backoff(j.Attempts)
		log.Info("job failed; retrying later", "err", err, "in", wait.String())
		err = w.St.RetryJobLater(bg, j.ID, w.St.Now().Add(wait).Unix(), errText(err))
	}
	if err != nil {
		w.Log.Error("recording a job result failed", "job", j.ID, "err", err)
	}
}

func errText(err error) string {
	s := err.Error()
	if len(s) > 2000 {
		s = s[:2000] + "…"
	}
	return s
}
