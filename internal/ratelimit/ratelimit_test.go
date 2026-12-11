package ratelimit

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestSpacing(t *testing.T) {
	l := New(50 * time.Millisecond)
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 4; i++ {
		if err := l.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if el := time.Since(start); el < 140*time.Millisecond {
		t.Fatalf("4 requests at 50ms spacing took only %v", el)
	}
}

func TestForegroundFirst(t *testing.T) {
	l := New(40 * time.Millisecond)
	ctx := context.Background()
	_ = l.Wait(ctx) // consume the first slot so everyone queues

	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = l.Wait(ctx)
		mu.Lock()
		order = append(order, "bg")
		mu.Unlock()
	}()
	time.Sleep(5 * time.Millisecond) // background is now waiting
	go func() {
		defer wg.Done()
		_ = l.Wait(Foreground(ctx))
		mu.Lock()
		order = append(order, "fg")
		mu.Unlock()
	}()
	wg.Wait()
	if len(order) != 2 || order[0] != "fg" {
		t.Fatalf("foreground should go first, got %v", order)
	}
}

func TestCancel(t *testing.T) {
	l := New(time.Hour)
	_ = l.Wait(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.Wait(ctx); err == nil {
		t.Fatal("expected context error")
	}
}

func TestUnlimited(t *testing.T) {
	l := New(0)
	start := time.Now()
	for i := 0; i < 100; i++ {
		_ = l.Wait(context.Background())
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("unlimited limiter should not wait")
	}
}
