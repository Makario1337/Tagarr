package worker

import (
	"sort"
	"time"

	"tagarr/internal/httpx"
)

// Outage is a provider the worker can't reach (DNS, connection, timeout: no HTTP answer at all). Its jobs wait
// instead of using up their attempts, and are tried again after a pause that grows while the outage lasts.
type Outage struct {
	Provider string
	Reason   string    // e.g. "musicbrainz.org unreachable: DNS lookup failed"
	Since    time.Time // first failure
	Until    time.Time // the provider's jobs wait until then
	Tries    int       // failed tries in a row
}

// OutageNotice is how long an outage lasts before the UI warns about it (short blips aren't worth a warning).
const OutageNotice = 2 * time.Minute

// OutagePause is how long a provider's jobs wait after the n-th failed try in a row: 1, 2, 4, 8, then 15 minutes.
func OutagePause(n int) time.Duration {
	d := time.Minute
	for i := 1; i < n && d < 15*time.Minute; i++ {
		d *= 2
	}
	return min(d, 15*time.Minute)
}

// markUnreachable records a failed try and returns the outage.
func (w *Worker) markUnreachable(provider string, ue *httpx.UnreachableError) Outage {
	now := w.St.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	o := w.outages[provider]
	if o == nil {
		o = &Outage{Provider: provider, Since: now}
		w.outages[provider] = o
	}
	o.Tries++
	o.Reason = ue.Error()
	o.Until = now.Add(OutagePause(o.Tries))
	return *o
}

// markReachable ends an outage (the provider answered); it returns the outage that ended, if any.
func (w *Worker) markReachable(provider string) (Outage, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	o := w.outages[provider]
	if o == nil {
		return Outage{}, false
	}
	delete(w.outages, provider)
	return *o, true
}

// Outages lists the providers currently unreachable, oldest outage first.
func (w *Worker) Outages() []Outage {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.outagesLocked()
}

func (w *Worker) outagesLocked() []Outage {
	out := make([]Outage, 0, len(w.outages))
	for _, o := range w.outages {
		out = append(out, *o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}
