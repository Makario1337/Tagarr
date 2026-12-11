package auth

import (
	"strings"
	"sync"
	"time"
)

// LoginLimiter throttles failed logins per client address and per username. It is checked before the
// (deliberately expensive) password verification, so floods can't burn CPU and memory.
type LoginLimiter struct {
	// MaxFailures within Window before a key is blocked; the block lasts until the oldest failure leaves the
	// window.
	MaxPerIP   int
	MaxPerUser int
	Window     time.Duration
	Now        func() time.Time

	mu       sync.Mutex
	failures map[string][]time.Time
}

func NewLoginLimiter() *LoginLimiter {
	return &LoginLimiter{MaxPerIP: 10, MaxPerUser: 5, Window: 15 * time.Minute, Now: time.Now, failures: map[string][]time.Time{}}
}

func ipKey(ip string) string           { return "ip:" + ip }
func userKey(u string) string          { return "user:" + strings.ToLower(u) }
func (l *LoginLimiter) now() time.Time { return l.Now() }

// pruneLocked drops failures older than the window and returns what is left.
func (l *LoginLimiter) pruneLocked(k string) []time.Time {
	cut := l.now().Add(-l.Window)
	f := l.failures[k]
	i := 0
	for i < len(f) && !f[i].After(cut) {
		i++
	}
	f = f[i:]
	if len(f) == 0 {
		delete(l.failures, k)
	} else {
		l.failures[k] = f
	}
	return f
}

// Allowed reports whether a login attempt may proceed, and if not, how long to wait.
func (l *LoginLimiter) Allowed(ip, user string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var wait time.Duration
	check := func(k string, max int) {
		f := l.pruneLocked(k)
		if len(f) >= max {
			if w := f[len(f)-max].Add(l.Window).Sub(l.now()); w > wait {
				wait = w
			}
		}
	}
	check(ipKey(ip), l.MaxPerIP)
	if user != "" {
		check(userKey(user), l.MaxPerUser)
	}
	return wait <= 0, wait
}

// Fail records a failed attempt.
func (l *LoginLimiter) Fail(ip, user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.failures[ipKey(ip)] = append(l.pruneLocked(ipKey(ip)), now)
	if user != "" {
		l.failures[userKey(user)] = append(l.pruneLocked(userKey(user)), now)
	}
}

// Success clears the address's and user's failures.
func (l *LoginLimiter) Success(ip, user string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, ipKey(ip))
	delete(l.failures, userKey(user))
}

// Prune drops stale entries (call periodically).
func (l *LoginLimiter) Prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.failures {
		l.pruneLocked(k)
	}
}
