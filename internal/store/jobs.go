package store

import (
	"context"
	"database/sql"
	"errors"
)

// Job states.
const (
	JobQueued  = "queued"
	JobRunning = "running"
	JobDone    = "done"
	JobFailed  = "failed"
)

// JobRefresh re-fetches one entity from one provider.
const JobRefresh = "refresh"

// JobMatch looks for an entity on a provider it isn't linked to yet (see service.MatchJob).
const JobMatch = "match"

// Job is one row of the persistent background queue.
type Job struct {
	ID          int64
	Kind        string
	EntityType  string
	EntityID    string
	Provider    string
	Priority    int
	State       string
	Attempts    int
	MaxAttempts int
	RunAfter    int64
	Reason      string
	LastError   string
	CreatedAt   int64
	UpdatedAt   int64
	StartedAt   int64
	FinishedAt  int64
	// Name is the entity's display name from the rendered document ("" if it was never rendered). Only set by ListJobs.
	Name string
}

// JobSpec describes work to enqueue.
type JobSpec struct {
	Kind       string
	EntityType string
	EntityID   string
	Provider   string
	Priority   int
	Reason     string
	RunAfter   int64 // 0 = now
	// Fresh resets the attempt counter of an already queued job (a user asked for it: give it the full retries).
	Fresh bool
}

const jobCols = `id, kind, entity_type, entity_id, provider, priority, state, attempts, max_attempts, run_after, reason,
	last_error, created_at, updated_at, COALESCE(started_at, 0), COALESCE(finished_at, 0)`

func scanJob(sc interface{ Scan(...any) error }, extra ...any) (*Job, error) {
	j := &Job{}
	dst := []any{&j.ID, &j.Kind, &j.EntityType, &j.EntityID, &j.Provider, &j.Priority, &j.State, &j.Attempts,
		&j.MaxAttempts, &j.RunAfter, &j.Reason, &j.LastError, &j.CreatedAt, &j.UpdatedAt, &j.StartedAt, &j.FinishedAt}
	if err := sc.Scan(append(dst, extra...)...); err != nil {
		return nil, err
	}
	return j, nil
}

// EnqueueJob adds a job, or — if the same work is already queued or running — merges into it: the higher
// priority and the earlier start win, so asking again never duplicates work but can pull a backed-off retry forward.
func (s *Store) EnqueueJob(ctx context.Context, j JobSpec) error {
	if j.Kind == "" {
		j.Kind = JobRefresh
	}
	now := s.now()
	if j.RunAfter == 0 || j.RunAfter < now {
		j.RunAfter = now
	}
	fresh := 0
	if j.Fresh {
		fresh = 1
	}
	_, err := s.q.ExecContext(ctx, `INSERT INTO jobs(kind, entity_type, entity_id, provider, priority, state, run_after,
			reason, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?)
		ON CONFLICT(kind, entity_type, entity_id, provider) WHERE state IN ('queued', 'running') DO UPDATE SET
			priority   = max(priority, excluded.priority),
			reason     = CASE WHEN excluded.priority > priority THEN excluded.reason ELSE reason END,
			run_after  = CASE WHEN state = 'queued' THEN min(run_after, excluded.run_after) ELSE run_after END,
			attempts   = CASE WHEN state = 'queued' AND ? = 1 THEN 0 ELSE attempts END,
			updated_at = excluded.updated_at`,
		j.Kind, j.EntityType, j.EntityID, j.Provider, j.Priority, j.RunAfter, j.Reason, now, now, fresh)
	return err
}

// ClaimJob marks the most urgent runnable job as running and returns it (nil if there is none). A provider with a
// running job is skipped: each provider works through its jobs one at a time (its rate limit is the bottleneck
// anyway), and a slow or failing provider never holds up the others.
func (s *Store) ClaimJob(ctx context.Context) (*Job, error) {
	var out *Job
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs
			WHERE state = 'queued' AND run_after <= ?
			  AND provider NOT IN (SELECT provider FROM jobs WHERE state = 'running')
			ORDER BY priority DESC, run_after, id LIMIT 1`, now))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'running', attempts = attempts + 1, started_at = ?,
			updated_at = ? WHERE id = ?`, now, now, j.ID); err != nil {
			return err
		}
		j.State, j.Attempts, j.StartedAt, j.UpdatedAt = JobRunning, j.Attempts+1, now, now
		out = j
		return nil
	})
	return out, err
}

// FinishJob marks a job done. Older failures of the same work are dropped: they are resolved now.
func (s *Store) FinishJob(ctx context.Context, id int64, note string) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'done', last_error = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`, note, now, now, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE state = 'failed' AND id != ? AND (kind, entity_type,
			entity_id, provider) IN (SELECT kind, entity_type, entity_id, provider FROM jobs WHERE id = ?)`, id, id)
		return err
	})
}

// RetryJobLater puts a failed attempt back in the queue to run at runAfter.
func (s *Store) RetryJobLater(ctx context.Context, id int64, runAfter int64, msg string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE jobs SET state = 'queued', run_after = ?, last_error = ?, updated_at = ?
		WHERE id = ?`, runAfter, msg, s.now(), id)
	return err
}

// PostponeJob queues a running job again without counting its attempt (its provider was unreachable: the job
// itself didn't fail).
func (s *Store) PostponeJob(ctx context.Context, id int64, runAfter int64, msg string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE jobs SET state = 'queued', attempts = max(attempts - 1, 0), run_after = ?,
		last_error = ?, updated_at = ? WHERE id = ?`, runAfter, msg, s.now(), id)
	return err
}

// DelayProviderJobs makes a provider's queued jobs wait until at least runAfter (the provider is unreachable).
func (s *Store) DelayProviderJobs(ctx context.Context, provider string, runAfter int64) (int, error) {
	res, err := s.q.ExecContext(ctx, `UPDATE jobs SET run_after = ? WHERE state = 'queued' AND provider = ? AND run_after < ?`,
		runAfter, provider, runAfter)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// FailJob gives up on a job.
func (s *Store) FailJob(ctx context.Context, id int64, msg string) error {
	now := s.now()
	_, err := s.q.ExecContext(ctx, `UPDATE jobs SET state = 'failed', last_error = ?, finished_at = ?, updated_at = ?
		WHERE id = ?`, msg, now, now, id)
	return err
}

// RequeueJob returns an interrupted job (Tagarr is shutting down) to the queue without counting the attempt.
func (s *Store) RequeueJob(ctx context.Context, id int64) error {
	_, err := s.q.ExecContext(ctx, `UPDATE jobs SET state = 'queued', attempts = max(attempts - 1, 0), started_at = NULL,
		updated_at = ? WHERE id = ? AND state = 'running'`, s.now(), id)
	return err
}

// RecoverJobs requeues jobs left running by a crash. The attempt still counts, so a job that crashes Tagarr
// cannot loop forever.
func (s *Store) RecoverJobs(ctx context.Context) (int, error) {
	res, err := s.q.ExecContext(ctx, `UPDATE jobs SET started_at = NULL, updated_at = ?,
		state = CASE WHEN attempts >= max_attempts THEN 'failed' ELSE 'queued' END,
		last_error = CASE WHEN attempts >= max_attempts THEN 'interrupted (Tagarr stopped while it ran)' ELSE last_error END,
		finished_at = CASE WHEN attempts >= max_attempts THEN ? ELSE NULL END
		WHERE state = 'running'`, s.now(), s.now())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// RetryFailedJobs queues every failed job again with a fresh attempt counter. Failed jobs whose work is already
// queued again are just removed.
func (s *Store) RetryFailedJobs(ctx context.Context) (int, error) {
	var n int64
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE state = 'failed' AND EXISTS (SELECT 1 FROM jobs o
			WHERE o.state IN ('queued', 'running') AND o.kind = jobs.kind AND o.entity_type = jobs.entity_type
			  AND o.entity_id = jobs.entity_id AND o.provider = jobs.provider)`); err != nil {
			return err
		}
		// Of several failures for the same work keep the newest.
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE state = 'failed' AND id NOT IN (SELECT max(id)
			FROM jobs WHERE state = 'failed' GROUP BY kind, entity_type, entity_id, provider)`); err != nil {
			return err
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE jobs SET state = 'queued', attempts = 0, run_after = ?, finished_at = NULL,
			updated_at = ? WHERE state = 'failed'`, now, now)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return int(n), err
}

// DeleteJobs removes jobs in a finished state (done or failed).
func (s *Store) DeleteJobs(ctx context.Context, state string) (int, error) {
	if state != JobDone && state != JobFailed {
		return 0, errors.New("only finished jobs can be cleared")
	}
	res, err := s.q.ExecContext(ctx, `DELETE FROM jobs WHERE state = ?`, state)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CancelQueuedJobs removes queued jobs that have not started.
func (s *Store) CancelQueuedJobs(ctx context.Context) (int, error) {
	res, err := s.q.ExecContext(ctx, `DELETE FROM jobs WHERE state = 'queued'`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// PruneJobs deletes done jobs finished before doneBefore (keeping at most keepDone of them) and failed jobs
// finished before failedBefore.
func (s *Store) PruneJobs(ctx context.Context, doneBefore, failedBefore int64, keepDone int) error {
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM jobs WHERE state = 'done' AND finished_at < ?`, []any{doneBefore}},
		{`DELETE FROM jobs WHERE state = 'failed' AND finished_at < ?`, []any{failedBefore}},
		{`DELETE FROM jobs WHERE state = 'done' AND id NOT IN (SELECT id FROM jobs WHERE state = 'done'
			ORDER BY finished_at DESC, id DESC LIMIT ?)`, []any{keepDone}},
	} {
		if _, err := s.q.ExecContext(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}

// GetJob returns one job, or nil.
func (s *Store) GetJob(ctx context.Context, id int64) (*Job, error) {
	j, err := scanJob(s.q.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

// ListJobs lists jobs in a state: running and queued in the order they will run, finished ones newest first.
func (s *Store) ListJobs(ctx context.Context, state string, limit int) ([]Job, error) {
	order := `j.priority DESC, j.run_after, j.id`
	switch state {
	case JobRunning:
		order = `j.started_at, j.id`
	case JobDone, JobFailed:
		order = `j.finished_at DESC, j.id DESC`
	}
	cols := `j.id, j.kind, j.entity_type, j.entity_id, j.provider, j.priority, j.state, j.attempts, j.max_attempts,
		j.run_after, j.reason, j.last_error, j.created_at, j.updated_at, COALESCE(j.started_at, 0), COALESCE(j.finished_at, 0)`
	rows, err := s.q.QueryContext(ctx, `SELECT `+cols+`,
		COALESCE(json_extract(r.body, '$.artistname'), json_extract(r.body, '$.title'), '')
		FROM jobs j LEFT JOIN rendered r ON r.entity_type = j.entity_type AND r.entity_id = j.entity_id
		WHERE j.state = ? ORDER BY `+order+` LIMIT ?`, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var name string
		j, err := scanJob(rows, &name)
		if err != nil {
			return nil, err
		}
		j.Name = name
		out = append(out, *j)
	}
	return out, rows.Err()
}

// JobCounts counts jobs per state. "waiting" counts queued jobs that are backing off (run_after in the future).
func (s *Store) JobCounts(ctx context.Context) (map[string]int, error) {
	out := map[string]int{JobQueued: 0, JobRunning: 0, JobDone: 0, JobFailed: 0, "waiting": 0}
	rows, err := s.q.QueryContext(ctx, `SELECT state, COUNT(*), SUM(run_after > ?) FROM jobs GROUP BY state`, s.now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n, later int
		if err := rows.Scan(&st, &n, &later); err != nil {
			return nil, err
		}
		out[st] = n
		if st == JobQueued {
			out["waiting"] = later
		}
	}
	return out, rows.Err()
}

// NextJobAt returns the earliest run_after of a queued job (0 if the queue is empty).
func (s *Store) NextJobAt(ctx context.Context) (int64, error) {
	var t sql.NullInt64
	err := s.q.QueryRowContext(ctx, `SELECT min(run_after) FROM jobs WHERE state = 'queued'`).Scan(&t)
	return t.Int64, err
}

// OpenJobs lists the queued or running jobs for one entity.
func (s *Store) OpenJobs(ctx context.Context, entityType, id string) ([]Job, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE entity_type = ? AND entity_id = ?
		AND state IN ('queued', 'running') ORDER BY id`, entityType, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// RecordTimes returns when each provider's record of an entity was fetched (unix seconds).
func (s *Store) RecordTimes(ctx context.Context, entityType, id string) (map[string]int64, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT provider, fetched_at FROM source_records WHERE entity_type = ? AND entity_id = ?`,
		entityType, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var p string
		var t int64
		if err := rows.Scan(&p, &t); err != nil {
			return nil, err
		}
		out[p] = t
	}
	return out, rows.Err()
}

// LibraryEntities lists the IDs of entities Lidarr has added that come from a provider (manual ones have nothing
// to refresh).
func (s *Store) LibraryEntities(ctx context.Context, entityType string) ([]string, error) {
	return s.strings(ctx, `SELECT id FROM `+table(entityType)+` WHERE in_library = 1 AND origin != 'manual' ORDER BY id`)
}

// Reschedule recomputes every pending next refresh from the last one after the refresh interval changed.
func (s *Store) Reschedule(ctx context.Context, interval int64) error {
	for _, t := range []string{"artists", "albums"} {
		if _, err := s.q.ExecContext(ctx, `UPDATE `+t+` SET next_refresh_at = last_refreshed_at + ?
			WHERE last_refreshed_at IS NOT NULL AND next_refresh_at > last_refreshed_at`, interval); err != nil {
			return err
		}
	}
	return nil
}

// AlbumsDueForDetails lists albums that Lidarr doesn't have (it refreshes its own albums) of artists Tagarr has
// fetched (in Lidarr, or opened in Tagarr), whose data is older than olderThan (unix seconds) or missing, and that
// aren't held back until later (next_refresh_at).
func (s *Store) AlbumsDueForDetails(ctx context.Context, olderThan int64, limit int) ([]string, error) {
	return s.strings(ctx, `SELECT a.id FROM albums a JOIN artists r ON r.id = a.artist_id
		WHERE a.in_library = 0 AND a.origin != 'manual' AND r.origin != 'manual'
		  AND (r.in_library = 1 OR r.last_refreshed_at IS NOT NULL)
		  AND (a.last_refreshed_at IS NULL OR a.last_refreshed_at <= ?)
		  AND (a.next_refresh_at IS NULL OR a.next_refresh_at <= ?)
		ORDER BY COALESCE(a.last_refreshed_at, 0), a.id LIMIT ?`, olderThan, s.now(), limit)
}

// QueuedJobsWithReason counts queued or running jobs queued for a reason.
func (s *Store) QueuedJobsWithReason(ctx context.Context, reason string) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE state IN ('queued', 'running') AND reason = ?`, reason).Scan(&n)
	return n, err
}

// DropQueuedJobsFor removes the queued jobs of an entity (e.g. one being deleted, which a refresh would fetch again).
func (s *Store) DropQueuedJobsFor(ctx context.Context, entityType, id string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM jobs WHERE state = 'queued' AND entity_type = ? AND entity_id = ?`, entityType, id)
	return err
}
