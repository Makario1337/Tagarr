package service

import (
	"context"
	"log/slog"
)

// MemQueue is a minimal in-memory background queue: it finishes partial on-demand fetches. It is replaced by
// the persistent SQLite job queue (internal/worker) once the refresh worker is configured.
type MemQueue struct {
	Svc *Service
	Log *slog.Logger
	ch  chan memJob
}

type memJob struct{ t, id, provider string }

func NewMemQueue(svc *Service, log *slog.Logger) *MemQueue {
	return &MemQueue{Svc: svc, Log: log, ch: make(chan memJob, 256)}
}

func (q *MemQueue) EnqueueRefresh(_ context.Context, t, id, provider string, _ int) error {
	select {
	case q.ch <- memJob{t, id, provider}:
	default:
		q.Log.Warn("background queue full; dropping refresh", "type", t, "id", id)
	}
	return nil
}

func (q *MemQueue) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-q.ch:
			if err := q.Svc.Refresh(ctx, j.t, j.id, j.provider); err != nil {
				q.Log.Warn("background refresh failed", "type", j.t, "id", j.id, "err", err)
			}
		}
	}
}
