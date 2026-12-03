// Package queue implements the migration_job claim/progress/finish protocol
// against the platform Postgres DB using raw SQL (ent is unsuitable for the
// FOR UPDATE SKIP LOCKED claim statement).
package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/rs/zerolog"

	"Orpbal/internal/observability"
	"Orpbal/internal/tracing"

	"go.opentelemetry.io/otel/attribute"
)

// Table is the migration job table name (ent default pluralization).
const table = "migration_jobs"

// maxAttempts is how many runs (claims) a job gets before failing terminally.
const maxAttempts = 3

// retryBaseBackoff is the first transient-retry delay; it doubles per attempt
// (2s, 4s, ...) up to retryMaxBackoff. Claims filter on next_attempt_at so a
// retry is not picked up immediately.
const (
	retryBaseBackoff = 2 * time.Second
	retryMaxBackoff  = 30 * time.Second
)

func retryBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := retryBaseBackoff
	for i := 1; i < attempts; i++ {
		delay *= 2
		if delay >= retryMaxBackoff {
			return retryMaxBackoff
		}
	}
	return delay
}

// ClaimedJob is one lease of a migration job by a worker.
type ClaimedJob struct {
	ID           int
	ExecutionID  int
	ConnectionID int
	Attempts     int
	Traceparent  string
	BatchCursor  *int64
	BatchesDone  int
	RowsDone     int64

	// conn holds the dedicated platform connection carrying the per-target
	// advisory lock; Release unlocks and returns it to the pool.
	conn *sql.Conn
}

// Release frees the advisory lock taken on claim. Safe to call more than
// once; always call it (typically via defer) for every claimed job.
func (j *ClaimedJob) Release() {
	if j == nil || j.conn == nil {
		return
	}
	_, _ = j.conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock(hashtext('orpbal:conn:' || $1))", j.ConnectionID)
	_ = j.conn.Close()
	j.conn = nil
}

// Queue drives the migration_jobs protocol over the platform DB pool.
type Queue struct {
	db     *sql.DB
	logger zerolog.Logger
}

// New builds a Queue on top of the platform DB pool.
func New(db *sql.DB, logger zerolog.Logger) *Queue {
	return &Queue{db: db, logger: logger}
}

// ErrNotClaimed is returned when no work is available.
var ErrNotClaimed = errors.New("queue: no claimable job")

// ErrNotOwner is returned by Checkpoint when the job is not locked by this worker.
var ErrNotOwner = errors.New("queue: job not locked by this worker")

// ErrTerminal is returned by RequestCancel when the job already finished.
var ErrTerminal = errors.New("queue: job already terminal")

const claimSQL = `UPDATE ` + table + ` SET
	status='running', locked_by=$1, claimed_at=now(), heartbeat_at=now(),
	attempts=attempts+1, started_at=COALESCE(started_at, now()), next_attempt_at=NULL
WHERE id = (
	SELECT j.id FROM ` + table + ` j
	WHERE (
		j.status='queued'
		OR (j.status='running' AND j.heartbeat_at < now() - $2::interval)
	)
	AND (j.next_attempt_at IS NULL OR j.next_attempt_at <= now())
	-- Hold every queued job on a connection while another lease is live or
	-- its result is still uncertain. A stale running job stays claimable so
	-- the uncertainty is resolved before followers move.
	AND (
		j.status='running'
		OR NOT EXISTS (
			SELECT 1 FROM ` + table + ` o
			WHERE o.connection_id = j.connection_id
			  AND o.id <> j.id
			  AND o.status IN ('running','cancelling')
		)
	)
	-- Hold later migrations while any migration on the same connection is
	-- partial; retry/batch-revert jobs for that same migration may proceed.
	AND NOT EXISTS (
		SELECT 1 FROM ` + table + ` o
		JOIN migration_executions oe ON oe.id = o.execution_id
		JOIN migration_executions je ON je.id = j.execution_id
		WHERE o.connection_id = j.connection_id
		  AND o.id <> j.id
		  AND o.status = 'partial'
		  AND oe.migration_id <> je.migration_id
	)
	ORDER BY j.created_at
	FOR UPDATE SKIP LOCKED
	LIMIT 1
)
RETURNING id, execution_id, connection_id, attempts,
	COALESCE(traceparent, ''), batch_cursor, batches_done, rows_done,
	EXTRACT(EPOCH FROM now() - created_at)::double precision`

// Claim atomically leases the next queued job (or one whose worker died,
// heartbeat older than lockTTL) and takes the per-connection advisory lock on
// a dedicated checked-out platform connection. The caller MUST Release.
func (q *Queue) Claim(ctx context.Context, workerID string, lockTTL time.Duration) (*ClaimedJob, error) {
	connStart := time.Now()
	conn, err := q.db.Conn(ctx)
	connWait := time.Since(connStart)
	if err != nil {
		observability.JobClaimed("error", 0, connWait, 0)
		return nil, fmt.Errorf("queue: checkout conn: %w", err)
	}

	var (
		job         ClaimedJob
		tracep      sql.NullString
		batchCur    sql.NullInt64
		waitSeconds float64
	)
	err = conn.QueryRowContext(ctx, claimSQL, workerID, int64(lockTTL/time.Second)).
		Scan(&job.ID, &job.ExecutionID, &job.ConnectionID, &job.Attempts, &tracep, &batchCur, &job.BatchesDone, &job.RowsDone, &waitSeconds)
	queuedFor := time.Duration(waitSeconds * float64(time.Second))
	if errors.Is(err, sql.ErrNoRows) {
		_ = conn.Close()
		observability.JobClaimed("empty", 0, connWait, 0)
		return nil, ErrNotClaimed
	}
	if err != nil {
		_ = conn.Close()
		observability.JobClaimed("error", 0, connWait, 0)
		return nil, fmt.Errorf("queue: claim: %w", err)
	}

	// Span only for real work: an empty poll should not emit a span every second.
	ctx, span := tracing.StartSpan(ctx, tracep.String, "queue.lock")
	defer span.End()
	span.SetAttributes(
		attribute.String("db.system", "postgresql"),
		attribute.Float64("queue.conn_wait_seconds", connWait.Seconds()),
		attribute.Float64("queue.wait_seconds", waitSeconds),
	)

	// Advisory lock second: if another worker already runs this connection,
	// put the job back so it isn't held hostage by a losing claimer.
	lockStart := time.Now()
	var locked bool
	if err := conn.QueryRowContext(ctx,
		"SELECT pg_try_advisory_lock(hashtext('orpbal:conn:' || $1))", job.ConnectionID,
	).Scan(&locked); err != nil {
		_ = conn.Close()
		observability.JobClaimed("error", queuedFor, connWait, time.Since(lockStart))
		return nil, fmt.Errorf("queue: advisory lock: %w", err)
	}
	advisoryWait := time.Since(lockStart)
	span.SetAttributes(
		attribute.Float64("queue.lock_wait_seconds", advisoryWait.Seconds()),
		attribute.Bool("queue.lock_acquired", locked),
	)
	if !locked {
		if _, err := conn.ExecContext(ctx,
			"UPDATE "+table+" SET status='queued', locked_by=NULL, heartbeat_at=NULL WHERE id=$1 AND locked_by=$2",
			job.ID, workerID); err != nil {
			q.logger.Error().Err(err).Int("job_id", job.ID).Msg("queue: unlock-contended revert failed")
		}
		_ = conn.Close()
		observability.JobClaimed("contended", queuedFor, connWait, advisoryWait)
		return nil, ErrNotClaimed
	}
	observability.JobClaimed("claimed", queuedFor, connWait, advisoryWait)

	job.Traceparent = tracep.String
	if batchCur.Valid {
		v := batchCur.Int64
		job.BatchCursor = &v
	}
	job.conn = conn
	return &job, nil
}

// Heartbeat refreshes the job's lease timestamp; the worker calls it every ~5s.
func (q *Queue) Heartbeat(ctx context.Context, jobID int, workerID string) error {
	res, err := q.db.ExecContext(ctx,
		"UPDATE "+table+" SET heartbeat_at=now() WHERE id=$1 AND locked_by=$2 AND status IN ('running','cancelling')",
		jobID, workerID)
	if err != nil {
		return fmt.Errorf("queue: heartbeat: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotOwner
	}
	return nil
}

// Checkpoint stores batch progress; guarded so only the owning worker (and
// only while the job is running or being cancelled) can advance it.
func (q *Queue) Checkpoint(ctx context.Context, jobID int, workerID string, batchCursor int64, batchesDone int, rowsDone int64) error {
	res, err := q.db.ExecContext(ctx,
		"UPDATE "+table+" SET batch_cursor=$3, batches_done=$4, rows_done=$5 WHERE id=$1 AND locked_by=$2 AND status IN ('running','cancelling')",
		jobID, workerID, batchCursor, batchesDone, rowsDone)
	if err != nil {
		return fmt.Errorf("queue: checkpoint: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotOwner
	}
	return nil
}

// FinishSuccess marks the job success. The execution status itself is owned
// by the worker; the job row only mirrors completion.
func (q *Queue) FinishSuccess(ctx context.Context, jobID int, workerID string) error {
	res, err := q.db.ExecContext(ctx,
		"UPDATE "+table+" SET status='success', finished_at=now(), locked_by=NULL WHERE id=$1 AND locked_by=$2 AND status IN ('running','cancelling')",
		jobID, workerID)
	if err != nil {
		return fmt.Errorf("queue: finish success: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotOwner
	}
	observability.JobFinished("success")
	return nil
}

// isTransient reports whether the failure message carries a pq error class
// meaning the run failed environmentally (deadlock/serialization 40XXX,
// connection exception 08XXX, operator intervention 57000) and is worth
// retrying. The worker hands us its captured target-DB error, so we match on
// the pq error text rather than a live *pq.Error value.
var transientClass = regexp.MustCompile(`\b(40|08|57)[0-9A-Z]{3}\b`)

func isTransient(errMsg string) bool {
	return transientClass.MatchString(errMsg)
}

// FinishFailed records the failed attempt and mirrors the failure onto its
// execution. If the cause is transient and attempts remain, the job returns
// to queued after a bounded backoff (willRetry=true). A retry gets a NEW
// execution row so every attempt — including failures — stays in migration
// history instead of overwriting the failed attempt.
func (q *Queue) FinishFailed(ctx context.Context, jobID int, workerID string, errMsg string) (willRetry bool, err error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("queue: finish failed: %w", err)
	}
	defer func() {
		if pErr := tx.Rollback(); pErr != nil && !errors.Is(pErr, sql.ErrTxDone) {
			q.logger.Error().Err(pErr).Int("job_id", jobID).Msg("queue: finish-failed rollback")
		}
	}()

	var (
		attempts    int
		executionID int
	)
	err = tx.QueryRowContext(ctx,
		"SELECT attempts, execution_id FROM "+table+" WHERE id=$1 AND locked_by=$2 FOR UPDATE", jobID, workerID).
		Scan(&attempts, &executionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotOwner
	}
	if err != nil {
		return false, fmt.Errorf("queue: finish failed select: %w", err)
	}

	// The attempt's execution is always terminal: the SQL up/down either
	// committed (success handled elsewhere) or this attempt rolled back.
	if _, err := tx.ExecContext(ctx,
		"UPDATE migration_executions SET status='failed', error=$2, finished_at=now() WHERE id=$1",
		executionID, errMsg); err != nil {
		return false, fmt.Errorf("queue: finish failed execution update: %w", err)
	}

	retry := attempts < maxAttempts && isTransient(errMsg)
	if !retry {
		if _, err := tx.ExecContext(ctx,
			"UPDATE "+table+" SET status='failed', error=$3, finished_at=now(), locked_by=NULL, next_attempt_at=NULL WHERE id=$1 AND locked_by=$2",
			jobID, workerID, errMsg); err != nil {
			return false, fmt.Errorf("queue: finish failed terminal update: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("queue: finish failed commit: %w", err)
		}
		observability.JobFinished("failed")
		return false, nil
	}

	// Copy the attempt's immutable inputs onto a fresh queued execution. The
	// job keeps its batch checkpoint so a batch retry resumes, not restarts.
	var nextExecutionID int
	err = tx.QueryRowContext(ctx,
		`INSERT INTO migration_executions
			(migration_id, connection_id, kind, status, actor_id, reverted_execution_id,
			 sql_down_executed, batch_cursor, batches_done, rows_done, created_at)
		 SELECT migration_id, connection_id, kind, 'queued', actor_id, reverted_execution_id,
		        sql_down_executed, batch_cursor, batches_done, rows_done, now()
		 FROM migration_executions WHERE id=$1
		 RETURNING id`, executionID).Scan(&nextExecutionID)
	if err != nil {
		return false, fmt.Errorf("queue: create retry execution: %w", err)
	}
	// Carry the already-committed batch scope onto the retry attempt so the
	// eventual partial execution owns the full range walk (and reverse
	// compensation can see every committed batch). History on the failed
	// attempt is left untouched.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO migration_batches
			(execution_id, batch_index, lower_bound, upper_bound, rows_affected, created_at)
		 SELECT $2, batch_index, lower_bound, upper_bound, rows_affected, created_at
		 FROM migration_batches WHERE execution_id=$1
		 ON CONFLICT (execution_id, batch_index) DO NOTHING`, executionID, nextExecutionID); err != nil {
		return false, fmt.Errorf("queue: copy retry batch scope: %w", err)
	}
	next := time.Now().Add(retryBackoff(attempts))
	if _, err := tx.ExecContext(ctx,
		"UPDATE "+table+" SET status='queued', error=NULL, execution_id=$3, locked_by=NULL, next_attempt_at=$4 WHERE id=$1 AND locked_by=$2",
		jobID, workerID, nextExecutionID, next); err != nil {
		return false, fmt.Errorf("queue: finish failed retry update: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("queue: finish failed commit: %w", err)
	}
	observability.JobRetried()
	q.logger.Warn().
		Int("job_id", jobID).
		Int("failed_execution_id", executionID).
		Int("retry_execution_id", nextExecutionID).
		Int("attempt", attempts).
		Time("next_attempt_at", next).
		Str("event", "retry_scheduled").
		Msg("transient failure; queued a fresh retry attempt")
	return true, nil
}

// RequestCancel transitions a queued job straight to cancelled, or a running
// one to cancelling so the worker stops between batches. Terminal states are
// rejected.
func (q *Queue) RequestCancel(ctx context.Context, jobID int) error {
	res, err := q.db.ExecContext(ctx,
		"UPDATE "+table+" SET status=CASE WHEN status='queued' THEN 'cancelled' ELSE 'cancelling' END WHERE id=$1 AND status IN ('queued','running')",
		jobID)
	if err != nil {
		return fmt.Errorf("queue: request cancel: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTerminal
	}
	return nil
}

// IsCancelled reports whether the job is in cancelling (worker should stop).
func (q *Queue) IsCancelled(ctx context.Context, jobID int) (bool, error) {
	var status string
	if err := q.db.QueryRowContext(ctx,
		"SELECT status FROM "+table+" WHERE id=$1", jobID).Scan(&status); err != nil {
		return false, fmt.Errorf("queue: is cancelled: %w", err)
	}
	return status == "cancelling", nil
}
