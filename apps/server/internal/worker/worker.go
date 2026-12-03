// Package worker executes claimed migration jobs against managed target
// databases: non-batch statements run whole, batch migrations advance a
// cursor in per-batch transactions with checkpoints on the platform DB
// (written right AFTER each target-batch commit — cross-DB 2PC is rejected;
// the accepted crash window re-runs one idempotent batch on reclaim).
package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"Orpbal/ent"
	"Orpbal/ent/migration"
	"Orpbal/ent/migrationbatch"
	"Orpbal/ent/migrationexecution"
	"Orpbal/ent/migrationjob"
	"Orpbal/ent/schemasnapshot"
	"Orpbal/internal/observability"
	"Orpbal/internal/queue"
	"Orpbal/internal/target"
	"Orpbal/internal/tracing"

	"github.com/rs/zerolog"
)

// HeartbeatInterval is how often the worker refreshes the job's heartbeat.
const HeartbeatInterval = 5 * time.Second

// claimGrace is the heartbeat age after which another worker may re-claim a
// stuck running job; the worker's own heartbeat cadence must stay well under it.
const claimGrace = 30 * time.Second

// identifier is the shape a batch cursor column must match before it is
// interpolated into the probe SQL (same rule as internal/target dialects).
var identifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// sqlState delegates to the typed driver-error extractor (pq.Error / mysql.
// MySQLError) so SQLSTATE never has to be guessed from free-form text.
func sqlState(err error) string {
	return target.SQLState(err)
}

// hasBatchScope reports whether a compensation template is range-scoped. An
// unscoped down statement cannot be applied per batch in reverse order, so
// the request is rejected and a repair migration must be authored instead.
func hasBatchScope(template string) bool {
	return strings.Contains(template, "{{last_id}}") || strings.Contains(template, "{{upper_id}}")
}

// Runner executes one claimed job at a time. Sequential by design: one job
// per worker process; parallelism comes from running more worker processes.
type Runner struct {
	client  *ent.Client
	queue   *queue.Queue
	targets *target.Manager
	logger  zerolog.Logger
}

// NewRunner builds a Runner over the platform ent client and job queue.
func NewRunner(client *ent.Client, q *queue.Queue, targets *target.Manager, logger zerolog.Logger) *Runner {
	return &Runner{client: client, queue: q, targets: targets, logger: logger}
}

// Run claims jobs until ctx is cancelled. nil claim ⇒ sleep poll interval.
func (r *Runner) Run(ctx context.Context, workerID string, pollInterval time.Duration) {
	for {
		if ctx.Err() != nil {
			return
		}
		claimed, err := r.queue.Claim(ctx, workerID, claimGrace)
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Error().Err(err).Str("event", "claim_error").Msg("claim failed")
			}
		} else if claimed != nil {
			r.run(ctx, workerID, claimed)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// run executes one job end to end. Advisory lock + heartbeat lease are owned
// by the queue claim; Release returns both no matter how we exit.
func (r *Runner) run(ctx context.Context, workerID string, job *queue.ClaimedJob) {
	defer job.Release()

	ctx, span := tracing.StartSpan(ctx, job.Traceparent, "worker.execute")
	defer span.End()
	log := tracing.TraceLogger(r.logger, ctx).With().
		Str("event", "job_run").
		Int("job_id", job.ID).
		Int("execution_id", job.ExecutionID).
		Int("connection_id", job.ConnectionID).
		Int("database_id", job.ConnectionID).
		Int("attempt", job.Attempts).
		Str("worker_id", workerID).
		Logger()
	if job.Traceparent != "" {
		log = log.With().Str("traceparent", job.Traceparent).Logger()
	}
	start := time.Now()

	exec, err := r.client.MigrationExecution.Query().
		WithMigration().
		Where(migrationexecution.ID(job.ExecutionID)).
		Only(ctx)
	if err != nil {
		log.Error().Err(err).Str("status", "failed").Msg("load execution")
		_, _ = r.queue.FinishFailed(context.Background(), job.ID, workerID, "load execution: "+err.Error())
		return
	}
	mig := exec.Edges.Migration
	if mig == nil {
		log.Error().Str("status", "failed").Msg("execution has no migration edge")
		_, _ = r.queue.FinishFailed(context.Background(), job.ID, workerID, "execution has no migration edge")
		return
	}
	log = log.With().
		Int("actor_id", exec.ActorID).
		Str("migration_id", fmt.Sprint(mig.ID)).
		Str("migration_version", fmt.Sprint(mig.Version)).
		Str("kind", string(exec.Kind)).
		Logger()

	// Evidence check before re-running SQL: a reclaimed lease may have
	// completed the execution but crashed before finishing the job row. If
	// the execution already carries a terminal committed evidence state, do
	// not execute again — just mirror it onto the job.
	switch exec.Status {
	case migrationexecution.StatusSuccess:
		log.Info().Str("status", "success").Str("event", "evidence_committed").
			Msg("execution already committed; finishing reclaimed job")
		if err := r.queue.FinishSuccess(ctx, job.ID, workerID); err != nil {
			log.Error().Err(err).Str("event", "finish_error").Msg("finish success from evidence failed")
		}
		return
	case migrationexecution.StatusPartial, migrationexecution.StatusCancelled:
		log.Info().Str("status", string(exec.Status)).Str("event", "evidence_stopped").
			Msg("execution already stopped; finishing reclaimed job")
		_ = r.finishJobStatus(ctx, job.ID, workerID, string(exec.Status))
		return
	}

	// SQL log context: the execution's actor plus correlation IDs ride on ctx
	// so every target SQL event below (sql_start/sql_commit/sql_error and the
	// batch probe) carries actor, database, and job/execution/attempt IDs.
	ctx = target.WithActor(ctx, fmt.Sprintf("user:%d", exec.ActorID))
	ctx = target.WithCorrelation(ctx, map[string]any{
		"job_id":        job.ID,
		"execution_id":  job.ExecutionID,
		"migration_id":  mig.ID,
		"connection_id": job.ConnectionID,
		"attempt":       job.Attempts,
		"worker_id":     workerID,
	})

	t, err := r.targets.Open(ctx, r.client, job.ConnectionID)
	if err != nil {
		log.Error().Err(err).Str("status", "failed").Msg("open target")
		r.failExecution(ctx, job, workerID, exec, "open target: "+err.Error())
		return
	}

	stopHeartbeat := make(chan struct{})
	go r.heartbeat(context.Background(), job.ID, workerID, stopHeartbeat)

	kind, status := r.execute(ctx, log, workerID, job, exec, mig, t)

	elapsed := time.Since(start)
	observability.MigrationFinished(string(kind), elapsed)
	if status == migrationexecution.StatusPartial || status == migrationexecution.StatusCancelled {
		observability.JobFinished(string(status))
	}
	close(stopHeartbeat)
	log = log.With().Int64("duration_ms", elapsed.Milliseconds()).Logger()

	switch status {
	case migrationexecution.StatusSuccess:
		log.Info().Str("status", "success").Msg("job finished")
	case migrationexecution.StatusPartial, migrationexecution.StatusCancelled:
		log.Info().Str("status", string(status)).Msg("job stopped")
	default:
		log.Error().Str("status", string(status)).Msg("job failed")
	}
}

// heartbeat refreshes the job lease every HeartbeatInterval until stopped.
func (r *Runner) heartbeat(ctx context.Context, jobID int, workerID string, stop <-chan struct{}) {
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := r.queue.Heartbeat(ctx, jobID, workerID); err != nil {
				// Lease lost (reclaimed/cancelled); nothing to do — the next
				// claim/checkpoint path detects ownership loss.
				_ = err
			}
		}
	}
}

// failExecution marks the execution failed, mirrors migration status, and
// finishes the job through the queue (which decides retryability).
func (r *Runner) failExecution(ctx context.Context, job *queue.ClaimedJob, workerID string, exec *ent.MigrationExecution, msg string) {
	_ = exec.Update().SetStatus(migrationexecution.StatusFailed).SetError(msg).SetNillableFinishedAt(now()).Exec(ctx)
	_ = r.client.Migration.Update().Where(migration.ID(exec.MigrationID)).SetStatus(migration.StatusFailed).Exec(ctx)
	_, _ = r.queue.FinishFailed(ctx, job.ID, workerID, msg)
}

func now() *time.Time {
	t := time.Now()
	return &t
}

// execute runs the claimed execution per its kind and drives every terminal
// state transition (execution, migration, job). Returns the kind and the
// final execution status for logging.
func (r *Runner) execute(ctx context.Context, log zerolog.Logger, workerID string, job *queue.ClaimedJob, exec *ent.MigrationExecution, mig *ent.Migration, t *target.Target) (migrationexecution.Kind, migrationexecution.Status) {
	switch exec.Kind {
	case migrationexecution.KindUp, migrationexecution.KindForward, migrationexecution.KindRetry:
		// Batch-mode data migrations walk a cursor template instead of one
		// whole statement (spec: mode per batch).
		if mig.BatchSize > 0 && strings.TrimSpace(mig.Template) != "" && strings.TrimSpace(mig.BatchTable) != "" {
			return r.runBatch(ctx, log, workerID, job, exec, mig, t, mig.Template)
		}
		return r.runNonBatch(ctx, log, workerID, job, exec, mig, t, mig.SQLUp)
	case migrationexecution.KindRollback:
		// Rollback always runs the migration's ORIGINAL sql_down (immutable
		// per spec); never request-supplied SQL.
		return r.runNonBatch(ctx, log, workerID, job, exec, mig, t, mig.SQLDown)
	case migrationexecution.KindBatchRevert:
		// Compensation runs the approved down template over the stored
		// committed ranges in reverse order; never the forward template.
		return r.runBatchRevert(ctx, log, workerID, job, exec, mig, t)
	default:
		r.failExecution(ctx, job, workerID, exec, "unsupported execution kind "+string(exec.Kind))
		return exec.Kind, migrationexecution.StatusFailed
	}
}

// runNonBatch executes one whole statement (no batching).
func (r *Runner) runNonBatch(ctx context.Context, log zerolog.Logger, workerID string, job *queue.ClaimedJob, exec *ent.MigrationExecution, mig *ent.Migration, t *target.Target, statement string) (migrationexecution.Kind, migrationexecution.Status) {
	if strings.TrimSpace(statement) == "" {
		r.failExecution(ctx, job, workerID, exec, "no SQL to execute")
		return exec.Kind, migrationexecution.StatusFailed
	}
	// Immutable from here on: record exactly what ran.
	if err := exec.Update().SetSQLExecuted(statement).SetStatus(migrationexecution.StatusRunning).Exec(ctx); err != nil {
		r.failExecution(ctx, job, workerID, exec, "mark running: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	log.Info().Str("event", "exec_start").Str("status", "running").
		Str("actor", fmt.Sprintf("user:%d", exec.ActorID)).
		Str("database", t.Database()).
		Str("sql", truncate(statement)).Msg("executing statement")

	if err := r.captureSnapshot(ctx, t, exec.ID, mig.ID, schemasnapshot.PhaseBefore); err != nil {
		r.failExecution(ctx, job, workerID, exec, "before snapshot: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}

	start := time.Now()
	affected, execErr := t.ExecuteArgs(ctx, statement, nil)
	if execErr != nil {
		log.Error().Err(execErr).Str("event", "exec_rollback").Str("status", "failed").
			Str("actor", fmt.Sprintf("user:%d", exec.ActorID)).
			Str("database", t.Database()).
			Str("sql", truncate(statement)).Str("sqlstate", sqlState(execErr)).
			Int64("duration_ms", time.Since(start).Milliseconds()).
			Msg("statement failed; transaction rolled back")
		r.failExecution(ctx, job, workerID, exec, execErr.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	commitEvent := "exec_commit"
	if exec.Kind == migrationexecution.KindRollback {
		commitEvent = "rollback_commit"
	}
	log.Info().Str("event", commitEvent).Str("status", "success").
		Str("database", t.Database()).
		Int64("rows", affected).
		Int64("duration_ms", time.Since(start).Milliseconds()).Msg("statement committed")

	// Rollback: the migration leaves the active state; verify the link first.
	if exec.Kind == migrationexecution.KindRollback && exec.RevertedExecutionID == nil {
		r.failExecution(ctx, job, workerID, exec, "rollback execution missing reverted_execution_id")
		return exec.Kind, migrationexecution.StatusFailed
	}

	if err := r.captureSnapshot(ctx, t, exec.ID, mig.ID, schemasnapshot.PhaseAfter); err != nil {
		log.Warn().Err(err).Str("event", "snapshot_error").Msg("after-snapshot failed; execution still succeeds")
	}

	finish := time.Now()
	if err := exec.Update().
		SetStatus(migrationexecution.StatusSuccess).
		SetNillableFinishedAt(&finish).
		Exec(ctx); err != nil {
		r.failExecution(ctx, job, workerID, exec, "mark success: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}

	// Migration rows mirror the latest execution status for the list view.
	migStatus := migration.StatusSuccess
	if exec.Kind == migrationexecution.KindRollback {
		migStatus = migration.StatusCancelled
	}
	_ = r.client.Migration.Update().Where(migration.ID(mig.ID)).SetStatus(migStatus).Exec(ctx)

	if err := r.queue.FinishSuccess(ctx, job.ID, workerID); err != nil {
		log.Error().Err(err).Str("event", "finish_error").Msg("job finish failed; execution stays success")
	}
	return exec.Kind, migrationexecution.StatusSuccess
}

// runBatch advances the cursor template in per-batch transactions. Each batch
// is one tx inside ExecuteArgs; the platform checkpoint is written right
// AFTER the batch commit (no cross-DB 2PC; a crash between the two re-runs
// one idempotent batch on reclaim — documented contract deviation).
func (r *Runner) runBatch(ctx context.Context, log zerolog.Logger, workerID string, job *queue.ClaimedJob, exec *ent.MigrationExecution, mig *ent.Migration, t *target.Target, template string) (migrationexecution.Kind, migrationexecution.Status) {
	if strings.TrimSpace(template) == "" || mig.BatchSize <= 0 || !identifier.MatchString(mig.CursorColumn) {
		r.failExecution(ctx, job, workerID, exec, "batch migration missing template, batch_size, or valid cursor_column")
		return exec.Kind, migrationexecution.StatusFailed
	}
	if err := exec.Update().SetSQLExecuted(template).SetStatus(migrationexecution.StatusRunning).Exec(ctx); err != nil {
		r.failExecution(ctx, job, workerID, exec, "mark running: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	log.Info().Str("event", "exec_start").Str("status", "running").
		Str("actor", fmt.Sprintf("user:%d", exec.ActorID)).
		Str("database", t.Database()).
		Str("sql", truncate(template)).Msg("starting batch migration")

	if err := r.captureSnapshot(ctx, t, exec.ID, mig.ID, schemasnapshot.PhaseBefore); err != nil {
		r.failExecution(ctx, job, workerID, exec, "before snapshot: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}

	// Resume from the job checkpoint (reclaim/retry) or start below min_id.
	// min_id/max_id default to 1 / last committed cursor + 1 when unset
	// (openapi allows omitting them; the template's {{max_id}} then bounds
	// the scope via the committed cursor).
	minID := int64(1)
	if mig.MinID != nil {
		minID = *mig.MinID
	}
	last := minID - 1
	if job.BatchCursor != nil && *job.BatchCursor > last {
		last = *job.BatchCursor
	}
	maxID := minID
	if mig.MaxID != nil {
		maxID = *mig.MaxID
	} else if job.BatchCursor != nil {
		maxID = *job.BatchCursor + 1
	}
	batchesDone := job.BatchesDone
	rowsDone := job.RowsDone
	batchSize := int64(mig.BatchSize)

	render := func(l, u int64) (string, error) {
		r := strings.NewReplacer(
			"{{last_id}}", strconv.FormatInt(l, 10),
			"{{upper_id}}", strconv.FormatInt(u, 10),
			"{{batch_size}}", strconv.FormatInt(batchSize, 10),
			"{{min_id}}", strconv.FormatInt(minID, 10),
			"{{max_id}}", strconv.FormatInt(maxID, 10),
		)
		return r.Replace(template), nil
	}

	dialect := target.NewPostgresDialect()
	if _, err := dialect.QuoteIdent(mig.CursorColumn); err != nil {
		r.failExecution(ctx, job, workerID, exec, "invalid cursor column: "+mig.CursorColumn)
		return exec.Kind, migrationexecution.StatusFailed
	}

	for {
		cancelled, err := r.queue.IsCancelled(ctx, job.ID)
		if err != nil {
			log.Warn().Err(err).Str("event", "cancel_check_error").Msg("cancel check failed; continuing")
		}
		if cancelled {
			status := migrationexecution.StatusCancelled
			if batchesDone > 0 {
				status = migrationexecution.StatusPartial
			}
			return r.stopBatch(ctx, log, workerID, job, exec, mig, status, batchesDone, rowsDone)
		}

		// Probe the next upper bound: the smallest cursor value above `last`
		// (so the rendered WHERE ... > last AND <= upper covers exactly up to
		// batch_size rows), or max+1 when the tail is smaller than a batch.
		upper, err := r.probeUpper(ctx, t, mig.BatchTable, mig.CursorColumn, last, maxID, batchSize)
		if err != nil {
			r.failExecution(ctx, job, workerID, exec, "cursor probe: "+err.Error())
			return exec.Kind, migrationexecution.StatusFailed
		}
		if upper > maxID {
			break // no rows left in (last, max_id]
		}

		statement, rErr := render(last, upper)
		if rErr != nil {
			r.failExecution(ctx, job, workerID, exec, "render template: "+rErr.Error())
			return exec.Kind, migrationexecution.StatusFailed
		}

		batchNo := batchesDone + 1
		log.Info().Str("event", "batch_start").Str("status", "running").
			Str("actor", fmt.Sprintf("user:%d", exec.ActorID)).
			Str("database", t.Database()).
			Int("batch", batchNo).Int64("lower", last).Int64("upper", upper).
			Str("sql", truncate(statement)).Msg("executing batch")
		batchStart := time.Now()
		affected, err := t.ExecuteArgs(ctx, statement, nil)
		if err != nil {
			log.Error().Err(err).Str("event", "batch_rollback").Str("status", "failed").
				Str("actor", fmt.Sprintf("user:%d", exec.ActorID)).
				Str("database", t.Database()).
				Int("batch", batchNo).Int64("lower", last).Int64("upper", upper).
				Str("sqlstate", sqlState(err)).Int64("duration_ms", time.Since(batchStart).Milliseconds()).
				Msg("batch failed; only this batch transaction rolled back")
			// Earlier batches stay committed: report partial so the run can
			// be resumed from the checkpoint or compensated in reverse.
			if batchesDone > 0 {
				return r.stopBatchWithError(ctx, log, workerID, job, exec, mig, err.Error(), batchesDone, rowsDone)
			}
			r.failExecution(ctx, job, workerID, exec, err.Error())
			return exec.Kind, migrationexecution.StatusFailed
		}
		batchesDone++
		rowsDone += affected
		batchElapsed := time.Since(batchStart)
		observability.BatchCommitted(string(exec.Kind), affected, batchElapsed)
		// Store the committed row scope for reverse-order compensation.
		if err := r.recordBatch(ctx, exec.ID, batchNo, last, upper, affected); err != nil {
			log.Error().Err(err).Str("event", "batch_scope_error").Msg("could not store committed batch scope")
			return exec.Kind, migrationexecution.StatusRunning
		}
		log.Info().
			Str("event", "batch_commit").
			Str("status", "success").
			Str("database", t.Database()).
			Int("batch", batchesDone).
			Int64("lower", last).
			Int64("upper", upper).
			Int64("rows", affected).
			Int64("duration_ms", batchElapsed.Milliseconds()).
			Msg("batch committed")

		// Checkpoint AFTER commit; on error abort without touching statuses —
		// the job goes stale and gets reclaimed, re-running this batch
		// (templates must be idempotent).
		if err := r.queue.Checkpoint(ctx, job.ID, workerID, upper, batchesDone, rowsDone); err != nil {
			log.Error().Err(err).Str("event", "checkpoint_error").Msg("checkpoint failed; aborting, job will be reclaimed")
			return exec.Kind, migrationexecution.StatusRunning
		}
		_ = exec.Update().SetBatchCursor(upper).SetBatchesDone(batchesDone).SetRowsDone(rowsDone).Exec(ctx)

		last = upper
	}

	if err := r.captureSnapshot(ctx, t, exec.ID, mig.ID, schemasnapshot.PhaseAfter); err != nil {
		log.Warn().Err(err).Str("event", "snapshot_error").Msg("after-snapshot failed; execution still succeeds")
	}

	finish := time.Now()
	if err := exec.Update().
		SetStatus(migrationexecution.StatusSuccess).
		SetNillableFinishedAt(&finish).
		SetBatchCursor(maxID).
		SetBatchesDone(batchesDone).
		SetRowsDone(rowsDone).
		Exec(ctx); err != nil {
		r.failExecution(ctx, job, workerID, exec, "mark success: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	_ = r.client.Migration.Update().Where(migration.ID(mig.ID)).SetStatus(migration.StatusSuccess).Exec(ctx)
	if err := r.queue.FinishSuccess(ctx, job.ID, workerID); err != nil {
		log.Error().Err(err).Str("event", "finish_error").Msg("job finish failed; execution stays success")
	}
	log.Info().Int("batches", batchesDone).Int64("rows", rowsDone).Msg("batch migration finished")
	return exec.Kind, migrationexecution.StatusSuccess
}

// runBatchRevert compensates the committed ranges of a partial batch run in
// reverse order using the approved down template. Each batch is its own
// target transaction; progress is recorded on the platform DB (job
// checkpoint + migration_batches) so a partial compensation can resume.
func (r *Runner) runBatchRevert(ctx context.Context, log zerolog.Logger, workerID string, job *queue.ClaimedJob, exec *ent.MigrationExecution, mig *ent.Migration, t *target.Target) (migrationexecution.Kind, migrationexecution.Status) {
	template := exec.SQLDownExecuted
	if strings.TrimSpace(template) == "" {
		template = mig.SQLDown
	}
	if strings.TrimSpace(template) == "" || !hasBatchScope(template) {
		r.failExecution(ctx, job, workerID, exec, "batch compensation requires an approved range-scoped down template; create a repair migration")
		return exec.Kind, migrationexecution.StatusFailed
	}
	if exec.RevertedExecutionID == nil {
		r.failExecution(ctx, job, workerID, exec, "batch_revert execution missing reverted_execution_id")
		return exec.Kind, migrationexecution.StatusFailed
	}
	originalID := *exec.RevertedExecutionID

	batches, err := r.client.MigrationBatch.Query().
		Where(migrationbatch.ExecutionID(originalID)).
		Order(ent.Desc(migrationbatch.FieldBatchIndex)).
		All(ctx)
	if err != nil {
		r.failExecution(ctx, job, workerID, exec, "load committed batch scope: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	if len(batches) == 0 {
		r.failExecution(ctx, job, workerID, exec, "original execution has no committed batch scope to compensate")
		return exec.Kind, migrationexecution.StatusFailed
	}

	// Every prior (and current) revert attempt for this original execution
	// contributes already-compensated batch indexes.
	revertExecs, err := r.client.MigrationExecution.Query().
		Where(
			migrationexecution.KindEQ(migrationexecution.KindBatchRevert),
			migrationexecution.RevertedExecutionID(originalID),
		).
		IDs(ctx)
	if err != nil {
		r.failExecution(ctx, job, workerID, exec, "load prior revert attempts: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	reverted := map[int]bool{}
	if len(revertExecs) > 0 {
		rows, err := r.client.MigrationBatch.Query().
			Where(migrationbatch.ExecutionIDIn(revertExecs...)).
			All(ctx)
		if err != nil {
			r.failExecution(ctx, job, workerID, exec, "load reverted batch scope: "+err.Error())
			return exec.Kind, migrationexecution.StatusFailed
		}
		for _, row := range rows {
			reverted[row.BatchIndex] = true
		}
	}

	if err := exec.Update().
		SetSQLExecuted(template).
		SetStatus(migrationexecution.StatusRunning).
		Exec(ctx); err != nil {
		r.failExecution(ctx, job, workerID, exec, "mark running: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	log.Info().Str("event", "batch_revert_start").Str("status", "running").
		Int("reverted_execution_id", originalID).
		Int("batches", len(batches)).
		Str("sql", truncate(template)).Msg("starting reverse-order batch compensation")

	minID := int64(1)
	if mig.MinID != nil {
		minID = *mig.MinID
	}
	maxID := minID
	if mig.MaxID != nil {
		maxID = *mig.MaxID
	}
	batchSize := int64(mig.BatchSize)
	render := func(l, u int64) string {
		r := strings.NewReplacer(
			"{{last_id}}", strconv.FormatInt(l, 10),
			"{{upper_id}}", strconv.FormatInt(u, 10),
			"{{batch_size}}", strconv.FormatInt(batchSize, 10),
			"{{min_id}}", strconv.FormatInt(minID, 10),
			"{{max_id}}", strconv.FormatInt(maxID, 10),
		)
		return r.Replace(template)
	}

	done := 0
	var rowsDone int64
	for _, batch := range batches {
		if reverted[batch.BatchIndex] {
			continue
		}
		statement := render(batch.LowerBound, batch.UpperBound)
		log.Info().Str("event", "batch_revert_start").Str("status", "running").
			Int("batch", batch.BatchIndex).
			Int64("lower", batch.LowerBound).Int64("upper", batch.UpperBound).
			Str("sql", truncate(statement)).Msg("compensating committed batch")
		start := time.Now()
		affected, err := t.ExecuteArgs(ctx, statement, nil)
		if err != nil {
			log.Error().Err(err).Str("event", "batch_revert_rollback").Str("status", "failed").
				Int("batch", batch.BatchIndex).Str("sqlstate", sqlState(err)).
				Int64("duration_ms", time.Since(start).Milliseconds()).
				Msg("compensation batch failed; only this transaction rolled back")
			if done > 0 {
				return r.stopBatchWithError(ctx, log, workerID, job, exec, mig, err.Error(), done, rowsDone)
			}
			r.failExecution(ctx, job, workerID, exec, err.Error())
			return exec.Kind, migrationexecution.StatusFailed
		}
		done++
		rowsDone += affected
		if err := r.recordBatch(ctx, exec.ID, batch.BatchIndex, batch.LowerBound, batch.UpperBound, affected); err != nil {
			log.Error().Err(err).Str("event", "batch_scope_error").Msg("could not store reverted batch scope")
			return exec.Kind, migrationexecution.StatusRunning
		}
		if err := r.queue.Checkpoint(ctx, job.ID, workerID, batch.UpperBound, done, rowsDone); err != nil {
			log.Error().Err(err).Str("event", "checkpoint_error").Msg("checkpoint failed; aborting, job will be reclaimed")
			return exec.Kind, migrationexecution.StatusRunning
		}
		_ = exec.Update().SetBatchCursor(batch.UpperBound).SetBatchesDone(done).SetRowsDone(rowsDone).Exec(ctx)
		log.Info().Str("event", "batch_revert_commit").Str("status", "success").
			Int("batch", batch.BatchIndex).Int64("rows", affected).
			Int64("duration_ms", time.Since(start).Milliseconds()).Msg("batch compensated")
	}

	finish := time.Now()
	if err := exec.Update().
		SetStatus(migrationexecution.StatusSuccess).
		SetNillableFinishedAt(&finish).
		SetBatchesDone(done).
		SetRowsDone(rowsDone).
		Exec(ctx); err != nil {
		r.failExecution(ctx, job, workerID, exec, "mark success: "+err.Error())
		return exec.Kind, migrationexecution.StatusFailed
	}
	_ = r.client.Migration.Update().Where(migration.ID(mig.ID)).SetStatus(migration.StatusCancelled).Exec(ctx)
	if err := r.queue.FinishSuccess(ctx, job.ID, workerID); err != nil {
		log.Error().Err(err).Str("event", "finish_error").Msg("job finish failed; execution stays success")
	}
	log.Info().Str("event", "batch_revert_finished").Str("status", "success").
		Int("batches", done).Int64("rows", rowsDone).Msg("batch compensation finished")
	return exec.Kind, migrationexecution.StatusSuccess
}

// stopBatchWithError records a partial batch run that stopped because a
// batch failed after earlier batches had committed.
func (r *Runner) stopBatchWithError(ctx context.Context, log zerolog.Logger, workerID string, job *queue.ClaimedJob, exec *ent.MigrationExecution, mig *ent.Migration, msg string, batchesDone int, rowsDone int64) (migrationexecution.Kind, migrationexecution.Status) {
	if err := exec.Update().
		SetStatus(migrationexecution.StatusPartial).
		SetError(msg).
		SetNillableFinishedAt(now()).
		SetBatchesDone(batchesDone).
		SetRowsDone(rowsDone).
		Exec(ctx); err != nil {
		log.Error().Err(err).Str("event", "stop_error").Msg("partial update failed")
	}
	_ = r.client.Migration.Update().Where(migration.ID(mig.ID)).SetStatus(migration.StatusPartial).Exec(ctx)
	_ = r.finishJobStatus(ctx, job.ID, workerID, "partial")
	return exec.Kind, migrationexecution.StatusPartial
}

// stopBatch lands the terminal "stopped" state (cancelled or partial) on
// execution, migration, and job.
func (r *Runner) stopBatch(ctx context.Context, log zerolog.Logger, workerID string, job *queue.ClaimedJob, exec *ent.MigrationExecution, mig *ent.Migration, status migrationexecution.Status, batchesDone int, rowsDone int64) (migrationexecution.Kind, migrationexecution.Status) {
	finish := time.Now()
	if err := exec.Update().
		SetStatus(status).
		SetNillableFinishedAt(&finish).
		SetBatchesDone(batchesDone).
		SetRowsDone(rowsDone).
		Exec(ctx); err != nil {
		log.Error().Err(err).Str("event", "stop_error").Msg("stop update failed")
	}
	migStatus := migration.StatusCancelled
	if status == migrationexecution.StatusPartial {
		migStatus = migration.StatusPartial
	}
	_ = r.client.Migration.Update().Where(migration.ID(mig.ID)).SetStatus(migStatus).Exec(ctx)

	// Job mirrors: partial keeps the checkpoint for a later retry/revert.
	jobStatus := "cancelled"
	if status == migrationexecution.StatusPartial {
		jobStatus = "partial"
	}
	_ = r.finishJobStatus(ctx, job.ID, workerID, jobStatus)
	return exec.Kind, status
}

// finishJobStatus writes a terminal job status directly (cancel/partial path;
// FinishSuccess/FinishFailed cover the rest).
func (r *Runner) finishJobStatus(ctx context.Context, jobID int, workerID string, status string) error {
	err := r.client.MigrationJob.Update().
		Where(migrationjob.ID(jobID), migrationjob.LockedBy(workerID)).
		SetStatus(migrationjob.Status(status)).
		SetNillableFinishedAt(now()).
		ClearLockedBy().
		Exec(ctx)
	if err == nil {
		observability.JobFinished(status)
	}
	return err
}

// probeUpper returns MIN(cursor) above last within (last, max_id], or
// max+1 when the remaining tail is empty. Table and cursor column are
// validated and dialect-quoted before interpolation; values are plain integers.
// limit bounds the batch: the probe returns the batch_size-th distinct cursor
// value above `last` so each batch touches at most `limit` rows.
func (r *Runner) probeUpper(ctx context.Context, t *target.Target, table, cursorColumn string, last, maxID, limit int64) (int64, error) {
	tbl, err := t.Dialect().QuoteIdent(table)
	if err != nil {
		return 0, fmt.Errorf("invalid batch table %q: %w", table, err)
	}
	col, err := t.Dialect().QuoteIdent(cursorColumn)
	if err != nil {
		return 0, fmt.Errorf("invalid cursor column %q: %w", cursorColumn, err)
	}
	// The batch_size-th row above `last`: subselect ordered ascending with
	// LIMIT, then take MAX — gives the inclusive upper bound of this batch.
	_, rows, err := t.Query(ctx,
		fmt.Sprintf("SELECT COALESCE(MAX(id), %d) FROM (SELECT %s AS id FROM %s WHERE %s > %d AND %s <= %d ORDER BY %s ASC LIMIT %d) b",
			maxID+1, col, tbl, col, last, col, maxID, col, limit), 1)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return 0, fmt.Errorf("cursor probe returned no rows")
	}
	return toInt64(rows[0][0]), nil
}

// toInt64 widens the numeric shapes database/sql may hand back for MIN().
func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int32:
		return int64(n)
	case float64:
		return int64(n)
	case []byte:
		parsed, _ := strconv.ParseInt(strings.TrimSpace(string(n)), 10, 64)
		return parsed
	default:
		return 0
	}
}

// recordBatch stores a committed (or compensated) row range. The worker holds
// the per-connection advisory lock, so a read-then-insert is race-free; a
// duplicate index is treated as already recorded (idempotent reclaim).
func (r *Runner) recordBatch(ctx context.Context, executionID, index int, lower, upper, rows int64) error {
	exists, err := r.client.MigrationBatch.Query().
		Where(
			migrationbatch.ExecutionID(executionID),
			migrationbatch.BatchIndex(index),
		).
		Exist(ctx)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = r.client.MigrationBatch.Create().
		SetExecutionID(executionID).
		SetBatchIndex(index).
		SetLowerBound(lower).
		SetUpperBound(upper).
		SetRowsAffected(rows).
		Save(ctx)
	if ent.IsConstraintError(err) {
		return nil
	}
	return err
}

// captureSnapshot introspects the target and stores the JSON blob as one
// phase of the execution's snapshot pair (worker-local copy of the handler
// pattern; the worker must not import internal/handler). (execution, phase)
// is unique, and a reclaimed lease re-runs the same execution, so a
// re-captured phase replaces the previous JSON instead of colliding with it —
// the snapshot pair is the execution's current state, not attempt history.
func (r *Runner) captureSnapshot(ctx context.Context, t *target.Target, executionID, migrationID int, phase schemasnapshot.Phase) error {
	schema, err := t.IntrospectSchema(ctx)
	if err != nil {
		return err
	}
	blob, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	existing, qErr := r.client.SchemaSnapshot.Query().
		Where(schemasnapshot.ExecutionID(executionID), schemasnapshot.PhaseEQ(phase)).
		First(ctx)
	if ent.IsNotFound(qErr) {
		return r.client.SchemaSnapshot.Create().
			SetExecutionID(executionID).
			SetMigrationID(migrationID).
			SetPhase(phase).
			SetJSON(string(blob)).
			Exec(ctx)
	}
	if qErr != nil {
		return qErr
	}
	return existing.Update().SetJSON(string(blob)).Exec(ctx)
}

// truncate caps logged SQL so huge templates never flood the logs.
func truncate(s string) string {
	const max = 2000
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
