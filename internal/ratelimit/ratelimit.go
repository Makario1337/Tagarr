// Package ratelimit spaces requests to an upstream provider. Foreground requests (a Lidarr request waiting for an
// answer) always go before background work (the refresh worker).
package ratelimit

import (
	"context"
	"sync"
	"time"
)

type ctxKey struct{}

// Foreground marks ctx as serving a waiting client.
func Foreground(ctx context.Context) context.Context { return context.WithValue(ctx, ctxKey{}, true) }

// IsForeground reports whether ctx was marked with Foreground.
func IsForeground(ctx context.Context) bool { v, _ := ctx.Value(ctxKey{}).(bool); return v }

// Limiter allows one request per interval. Zero interval means unlimited.
type Limiter struct {
	mu        sync.Mutex
	interval  time.Duration
	next      time.Time
	fgWaiting int
	changed   chan struct{}
	now       func() time.Time
}

func New(interval time.Duration) *Limiter {
	return &Limiter{interval: interval, changed: make(chan struct{}), now: time.Now}
}

// SetInterval changes the spacing (e.g. after a settings change).
func (l *Limiter) SetInterval(d time.Duration) {
	l.mu.Lock()
	l.interval = d
	l.broadcastLocked()
	l.mu.Unlock()
}

func (l *Limiter) Interval() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.interval
}

// Penalize pushes the next allowed request out by at least d (used for 503 / Retry-After).
func (l *Limiter) Penalize(d time.Duration) {
	l.mu.Lock()
	if t := l.now().Add(d); t.After(l.next) {
		l.next = t
	}
	l.mu.Unlock()
}

func (l *Limiter) broadcastLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// Wait blocks until a request may be made. Foreground callers (ctx marked with Foreground) are served first.
func (l *Limiter) Wait(ctx context.Context) error {
	fg := IsForeground(ctx)
	l.mu.Lock()
	if fg {
		l.fgWaiting++
		defer func() {
			l.mu.Lock()
			l.fgWaiting--
			l.broadcastLocked()
			l.mu.Unlock()
		}()
	}
	for {
		if err := ctx.Err(); err != nil {
			l.mu.Unlock()
			return err
		}
		now := l.now()
		ch := l.changed
		var wait time.Duration
		switch {
		case !fg && l.fgWaiting > 0:
			wait = time.Second // yield; woken early when foreground work finishes
		case !now.Before(l.next):
			if l.interval > 0 {
				l.next = now.Add(l.interval)
			}
			l.mu.Unlock()
			return nil
		default:
			wait = l.next.Sub(now)
		}
		l.mu.Unlock()
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-ch:
			t.Stop()
		case <-t.C:
		}
		l.mu.Lock()
	}
}
