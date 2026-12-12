package httpx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUnreachableIsClassified(t *testing.T) {
	// A port nobody listens on: connection refused.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	c := New(nil, "test", 2*time.Second)
	c.MaxAttempts, c.BaseBackoff = 2, time.Millisecond
	_, err = c.Do(context.Background(), func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/x?token=secret", nil)
	})
	var ue *UnreachableError
	if !errors.Is(err, ErrUnreachable) || !errors.As(err, &ue) {
		t.Fatalf("want an UnreachableError, got %v", err)
	}
	if ue.Host != "127.0.0.1" || ue.Reason != "connection refused" || ue.Error() != "127.0.0.1 unreachable: connection refused" {
		t.Fatalf("got %+v (%q)", ue, ue.Error())
	}
	if c.Failures.Load() != 1 {
		t.Fatalf("failures = %d", c.Failures.Load())
	}

	// A DNS failure (the reserved .invalid domain never resolves).
	_, err = c.Do(context.Background(), func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, "http://tagarr-test.invalid/", nil)
	})
	if !errors.As(err, &ue) || ue.Reason != "DNS lookup failed" {
		t.Fatalf("DNS failure: %v", err)
	}

	// Connected but slow: an ordinary failure of that request, not an outage.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	c2 := New(nil, "test", 100*time.Millisecond)
	c2.MaxAttempts, c2.BaseBackoff = 1, time.Millisecond
	_, err = c2.Do(context.Background(), func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, slow.URL, nil)
	})
	if err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("a slow answer must not count as unreachable: %v", err)
	}
}
