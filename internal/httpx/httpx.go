// Package httpx is the shared HTTP client for upstream providers: rate limiting, retries with backoff,
// Retry-After handling and typed errors.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"tagarr/internal/ratelimit"
)

// ErrNotFound means the upstream answered 404: the entity does not exist there.
var ErrNotFound = errors.New("not found upstream")

// ErrUnreachable matches errors.Is for an UnreachableError: the request never got an answer (DNS, connection,
// timeout), so the provider as a whole is likely down or the network is.
var ErrUnreachable = errors.New("unreachable")

// UnreachableError is a request that got no HTTP answer at all.
type UnreachableError struct {
	Host   string // e.g. musicbrainz.org
	Reason string // short: "DNS lookup failed", "connection refused", "timed out", "network error"
	Err    error
}

func (e *UnreachableError) Error() string   { return e.Host + " unreachable: " + e.Reason }
func (e *UnreachableError) Unwrap() error   { return e.Err }
func (e *UnreachableError) Is(t error) bool { return t == ErrUnreachable }

// unreachable classifies a transport error from http.Client.Do. Only failures before a connection exists count
// (DNS, refused, no route, connect timeout): the provider or the network is down. A timeout or reset after
// connecting is specific to that request (e.g. a slow lookup) and stays an ordinary failure (nil).
func unreachable(req *http.Request, err error) *UnreachableError {
	var reason string
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.As(err, &dns):
		reason = "DNS lookup failed"
	case errors.As(err, &op) && op.Op == "dial":
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			reason = "connection refused"
		case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
			reason = "no route to host"
		case op.Timeout():
			reason = "connection timed out"
		default:
			reason = "can't connect"
		}
	default:
		return nil
	}
	host := ""
	if req != nil && req.URL != nil {
		host = req.URL.Hostname()
	}
	return &UnreachableError{Host: host, Reason: reason, Err: err}
}

// DialTimeout bounds connecting, well below the request timeout: a connection that can't be made (e.g. a VPN
// dropping packets) is recognised as such instead of as a slow answer.
const DialTimeout = 10 * time.Second

func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: DialTimeout, KeepAlive: 30 * time.Second}).DialContext
	return t
}

// StatusError is a non-2xx answer that was not retried away.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	b := e.Body
	if len(b) > 200 {
		b = b[:200] + "…"
	}
	return fmt.Sprintf("upstream HTTP %d: %s", e.Status, strings.TrimSpace(b))
}

// Client wraps http.Client with a limiter and retry policy.
type Client struct {
	HTTP      *http.Client
	Limiter   *ratelimit.Limiter
	UserAgent string
	// MaxAttempts per request (default 5 in background, 3 in foreground).
	MaxAttempts int
	// BaseBackoff is the first retry delay (default 1s), doubled each retry.
	BaseBackoff time.Duration

	Requests atomic.Int64
	Failures atomic.Int64
	lastErr  atomic.Value // string
}

func New(limiter *ratelimit.Limiter, userAgent string, timeout time.Duration) *Client {
	return &Client{
		HTTP:        &http.Client{Timeout: timeout, Transport: newTransport()},
		Limiter:     limiter,
		UserAgent:   userAgent,
		BaseBackoff: time.Second,
	}
}

// LastError returns the last failure message (for the UI).
func (c *Client) LastError() string { v, _ := c.lastErr.Load().(string); return v }

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable ||
		status == http.StatusBadGateway || status == http.StatusGatewayTimeout || status == http.StatusInternalServerError
}

// Do performs req (method GET unless set) with rate limiting and retries, returning the body of a 2xx answer.
func (c *Client) Do(ctx context.Context, build func(ctx context.Context) (*http.Request, error)) ([]byte, error) {
	attempts := c.MaxAttempts
	if attempts <= 0 {
		attempts = 5
		if ratelimit.IsForeground(ctx) {
			attempts = 3
		}
	}
	backoff := c.BaseBackoff
	if backoff <= 0 {
		backoff = time.Second
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if c.Limiter != nil {
			if err := c.Limiter.Wait(ctx); err != nil {
				return nil, err
			}
		}
		req, err := build(ctx)
		if err != nil {
			return nil, err
		}
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		if req.Header.Get("Accept") == "" {
			req.Header.Set("Accept", "application/json")
		}
		c.Requests.Add(1)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if ue := unreachable(req, err); ue != nil {
				lastErr = ue
			} else {
				lastErr = err
			}
		} else {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
			resp.Body.Close()
			switch {
			case resp.StatusCode >= 200 && resp.StatusCode < 300 && rerr == nil:
				return body, nil
			case resp.StatusCode == http.StatusNotFound:
				return nil, ErrNotFound
			case rerr != nil:
				lastErr = rerr
			case retryable(resp.StatusCode):
				lastErr = &StatusError{resp.StatusCode, string(body)}
				if ra := retryAfter(resp.Header.Get("Retry-After")); ra > 0 {
					if c.Limiter != nil {
						c.Limiter.Penalize(ra)
					}
					if ra > backoff {
						backoff = ra
					}
				}
			default:
				c.fail(&StatusError{resp.StatusCode, string(body)})
				return nil, &StatusError{resp.StatusCode, string(body)}
			}
		}
		if i == attempts-1 {
			break
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
	c.fail(lastErr)
	return nil, fmt.Errorf("after %d attempts: %w", attempts, lastErr)
}

func (c *Client) fail(err error) {
	c.Failures.Add(1)
	if err != nil {
		c.lastErr.Store(time.Now().UTC().Format(time.RFC3339) + " " + err.Error())
	}
}

// GetJSON GETs url (with optional headers) and decodes the JSON answer into out.
func (c *Client) GetJSON(ctx context.Context, url string, headers map[string]string, out any) error {
	body, err := c.Do(ctx, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return req, nil
	})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode %s: %w", redact(url), err)
	}
	return nil
}

func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// redact strips query strings (which may carry API keys) from URLs used in errors and logs.
func redact(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i] + "?…"
	}
	return u
}
