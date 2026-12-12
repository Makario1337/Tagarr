package httpx

import (
	"context"
	"errors"
	"net"
	"net/http"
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
}
