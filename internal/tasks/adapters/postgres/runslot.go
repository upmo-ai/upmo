package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func isSlotFreeStatus(status domain.Status) bool {
	switch status {
	case domain.NeedsApproval, domain.Done, domain.Failed:
		return true
	default:
		return false
	}
}

func isRunnerActiveStatus(status domain.Status) bool {
	return status == domain.Planning || status == domain.Working || status == domain.Verifying
}

func isReAdmittingEdge(runnerOwned bool, from, to domain.Status) bool {
	return runnerOwned && isSlotFreeStatus(from) && (to == domain.Planning || to == domain.Working)
}

type releasedRun struct {
	id        string
	fromState string
}

// releaseRunsTx ends any live runs of taskID via tasks.release_runs, records one
// task.run audit row per ended run, and enqueues one task_sweep job when at least
// one admitted run was released.
func releaseRunsTx(ctx context.Context, tx pgx.Tx, taskID string, fence bool) error {
	released, err := scanReleasedRuns(ctx, tx, `SELECT run_id::text, from_state FROM tasks.release_runs($1::uuid, $2)`, taskID, fence)
	if err != nil {
		return fmt.Errorf("tasks: release runs: %w", err)
	}
	return finishReleasedRunsTx(ctx, tx, taskID, released)
}

func scanReleasedRuns(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]releasedRun, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	var released []releasedRun
	for rows.Next() {
		var r releasedRun
		if err := rows.Scan(&r.id, &r.fromState); err != nil {
			rows.Close()
			return nil, fmt.Errorf("tasks: scan released run: %w", err)
		}
		released = append(released, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("tasks: iterate released runs: %w", err)
	}
	rows.Close()
	return released, nil
}

func finishReleasedRunsTx(ctx context.Context, tx pgx.Tx, taskID string, released []releasedRun) error {
	hadAdmitted := false
	for _, r := range released {
		if r.fromState == string(domain.RunAdmitted) {
			hadAdmitted = true
		}
		if err := recordTaskRunAudit(ctx, tx, r.id, domain.RunState(r.fromState), domain.RunEnded); err != nil {
			return err
		}
	}
	if !hadAdmitted {
		return nil
	}
	var ownerID string
	if err := tx.QueryRow(ctx, `SELECT owner_user_id::text FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&ownerID); err != nil {
		return fmt.Errorf("tasks: read owner for sweep: %w", err)
	}
	return EnqueueSweepTx(ctx, tx, ownerID)
}

// ReleasePaused ends the live runs of ownerID's runner tasks paused on their
// budget or limit, one runner transaction per task, so the slots go to queued
// runs. An expired claim is charged and fenced first; a live lease is skipped.
func (s Store) ReleasePaused(ctx context.Context, ownerID string) error {
	if !uuidOK(ownerID) {
		return app.ErrAccess
	}
	access := app.Access{UserID: ownerID, Allow: "task:edit"}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT task.id::text
		FROM tasks.tasks AS task
		WHERE task.owner_user_id = $1::uuid
		  AND task.runner_owned
		  AND task.paused
		  AND task.pause_reason IN ('budget', 'limit')
		  AND (task.claim_token IS NULL OR task.lease_until < now())
		  AND EXISTS (
			SELECT 1 FROM tasks.runs AS run
			WHERE run.task_id = task.id AND run.state IN ('queued', 'admitted')
		  )
		ORDER BY task.id`, ownerID)
	var taskIDs []string
	if err == nil {
		taskIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	_ = tx.Rollback(ctx)
	if err != nil {
		return fmt.Errorf("tasks: list paused tasks: %w", err)
	}

	// The runner may audit a run release only under the run credential.
	ctx = audit.WithRunner(ctx, audit.CredentialRun)
	var errs []error
	for _, taskID := range taskIDs {
		if err := s.releasePausedTask(ctx, access, taskID); err != nil {
			errs = append(errs, fmt.Errorf("task %s: %w", taskID, err))
		}
	}
	return errors.Join(errs...)
}

func (s Store) releasePausedTask(ctx context.Context, access app.Access, taskID string) error {
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockOwnerAdmission(ctx, tx, access.UserID); err != nil {
		return err
	}
	var task lockedTask
	var runnerOwned bool
	var reason string
	err = tx.QueryRow(ctx, `
		SELECT runner_owned, COALESCE(pause_reason, ''), budget, held, spent, paused,
		       COALESCE(claim_token::text, ''), COALESCE(lease_until >= now(), false)
		FROM tasks.tasks
		WHERE id = $1::uuid AND owner_user_id = $2::uuid
		FOR UPDATE`, taskID, access.UserID).Scan(
		&runnerOwned, &reason, &task.budget, &task.held, &task.spent, &task.paused, &task.claimToken, &task.leaseLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("tasks: lock paused task: %w", err)
	}
	pausedOnSpend := reason == string(domain.PauseBudget) || reason == string(domain.PauseLimit)
	if !runnerOwned || !task.paused || !pausedOnSpend || task.claimToken != "" && task.leaseLive {
		return nil
	}
	if task.claimToken != "" {
		if _, err := reconcileLocked(ctx, tx, taskID, task); err != nil {
			return err
		}
	}
	if err := releaseRunsTx(ctx, tx, taskID, false); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EnqueueSweepTx enqueues one task_sweep job for userID inside tx and wakes the
// task_run queue when tx commits.
func EnqueueSweepTx(ctx context.Context, tx pgx.Tx, userID string) error {
	encoded, err := json.Marshal(struct {
		UserID string `json:"user_id"`
	}{UserID: userID})
	if err != nil {
		return fmt.Errorf("tasks: encode sweep job: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO platform.river_job (args, kind, max_attempts, queue)
		VALUES ($1::jsonb, 'task_sweep', 25, $2)`, encoded, app.RunQueue); err != nil {
		return fmt.Errorf("tasks: enqueue sweep job: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('platform.river_insert', '{"queue":"task_run"}')`); err != nil {
		return fmt.Errorf("tasks: notify task sweep: %w", err)
	}
	return nil
}

// requireLiveAccessTx returns app.ErrAccess unless userID is joined, not
// disabled, and holds every permission in perms. Callers hold the owner
// admission lock, so a revocation sweep that listed runs before this read is
// seen here.
func requireLiveAccessTx(ctx context.Context, tx pgx.Tx, userID string, perms ...string) error {
	var ok bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM identity.users AS u
			JOIN identity.roles AS r ON r.id = u.role_id
			WHERE u.id = $1::uuid
			  AND u.joined_at IS NOT NULL
			  AND u.disabled_at IS NULL
			  AND identity.role_permissions(r.key, r.permissions) @> $2::text[]
		)`, userID, perms).Scan(&ok); err != nil {
		return fmt.Errorf("tasks: recheck access: %w", err)
	}
	if !ok {
		return app.ErrAccess
	}
	return nil
}

// readmitTx ensures taskID has a live run after returning to work, admitting or
// queueing a new run and enqueueing its first turn when admitted and runnable.
func readmitTx(ctx context.Context, tx pgx.Tx, s Store, ownerID, taskID string) error {
	return readmitRunTx(ctx, tx, s, ownerID, taskID, false)
}

func readmitConfirmedTx(ctx context.Context, tx pgx.Tx, s Store, ownerID, taskID string) error {
	return readmitRunTx(ctx, tx, s, ownerID, taskID, true)
}

func readmitRunTx(ctx context.Context, tx pgx.Tx, s Store, ownerID, taskID string, confirmBusy bool) error {
	if err := requireLiveAccessTx(ctx, tx, ownerID, "task:edit"); err != nil {
		return err
	}
	// An awaiting task gets its next run from wake_parents, not here.
	var awaiting, hasLive bool
	if err := tx.QueryRow(ctx, `
		SELECT task.awaiting, EXISTS (
			SELECT 1 FROM tasks.runs
			WHERE task_id = task.id AND state IN ('queued', 'admitted')
		)
		FROM tasks.tasks AS task WHERE task.id = $1::uuid`, taskID).Scan(&awaiting, &hasLive); err != nil {
		return fmt.Errorf("tasks: check live run: %w", err)
	}
	if awaiting || hasLive {
		return nil
	}
	run, err := admitNewRunTx(ctx, tx, ownerID, taskID)
	if err != nil {
		return err
	}
	if run.State == domain.RunAdmitted {
		if err := enqueueSpecificRunTx(ctx, tx, s.Enqueuer, taskID, run.ID, 1, confirmBusy); err != nil {
			return err
		}
	}
	return nil
}
