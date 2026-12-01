package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func (s Store) Wake(ctx context.Context, access app.Access, taskID string) error {
	if !hasPermission(access.Allow, "task:edit") {
		return app.ErrAccess
	}
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner, status string
	var runnerOwned, paused bool
	var reserved, budget, held, spent int64
	if err := tx.QueryRow(ctx, `SELECT owner_user_id::text,status,runner_owned,paused,reserved,budget,held,spent FROM tasks.tasks WHERE id=$1::uuid FOR UPDATE`, taskID).Scan(
		&owner, &status, &runnerOwned, &paused, &reserved, &budget, &held, &spent); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return app.ErrAccess
		}
		return err
	}
	if owner != access.UserID {
		return app.ErrAccess
	}
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.approvals WHERE task_id=$1::uuid AND state='pending')`, taskID).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return domain.ErrPending
	}
	if !runnerOwned || (domain.Status(status) != domain.Planning && domain.Status(status) != domain.Working) || !paused || reserved != 0 {
		return app.ErrNotRunnable
	}
	if spent >= budget-held {
		return domain.ErrExhausted
	}
	if s.Enqueuer == nil {
		return app.ErrEnqueueHook
	}
	var runID string
	var seq int
	if err := tx.QueryRow(ctx, `SELECT id::text,turn_seq+1 FROM tasks.runs WHERE task_id=$1::uuid AND state='admitted' ORDER BY created_at DESC,id DESC LIMIT 1 FOR UPDATE`, taskID).Scan(&runID, &seq); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return app.ErrNotRunnable
		}
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE tasks.tasks SET paused=false,updated_at=now() WHERE id=$1::uuid`, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return app.ErrAccess
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.TaskUpdate, Outcome: audit.Success, TargetID: taskID, Changes: audit.Changes{
		Fields: []string{"paused"}, Values: map[string]audit.Change{"paused": {From: true, To: false}},
	}}); err != nil {
		return err
	}
	args := app.RunJobArgs{TaskID: taskID, RunID: runID, Seq: seq, UserID: owner}
	opts := args.InsertOpts()
	if _, err := s.Enqueuer.InsertTx(ctx, tx, args, &opts); err != nil {
		return fmt.Errorf("tasks: enqueue wake: %w", err)
	}
	return tx.Commit(ctx)
}

func enqueueTaskRunIfRunnableTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string) error {
	return enqueueTaskRunTx(ctx, tx, enqueuer, taskID, false)
}

func enqueueTaskRunConfirmedTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string) error {
	return enqueueTaskRunTx(ctx, tx, enqueuer, taskID, true)
}

func enqueueTaskRunTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string, mustEnqueue bool) error {
	if enqueuer == nil {
		if mustEnqueue {
			return app.ErrRunnerUnavailable
		}
		return nil
	}
	var owner, runID string
	var runnerOwned, paused, pending bool
	var status string
	var reserved, budget, held, spent int64
	var seq int
	err := tx.QueryRow(ctx, `
		SELECT task.owner_user_id::text,task.runner_owned,task.status,task.paused,task.reserved,task.budget,task.held,task.spent,
		       EXISTS(SELECT 1 FROM tasks.approvals WHERE task_id=task.id AND state='pending'),
		       run.id::text,run.turn_seq+1
		FROM tasks.tasks AS task
		JOIN LATERAL (SELECT id,turn_seq FROM tasks.runs WHERE task_id=task.id AND state='admitted' ORDER BY created_at DESC,id DESC LIMIT 1) AS run ON true
		WHERE task.id=$1::uuid`, taskID).Scan(&owner, &runnerOwned, &status, &paused, &reserved, &budget, &held, &spent, &pending, &runID, &seq)
	if errors.Is(err, pgx.ErrNoRows) {
		if mustEnqueue {
			return app.ErrRunnerUnavailable
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("tasks: read runnable wake: %w", err)
	}
	if !runnerOwned || (domain.Status(status) != domain.Planning && domain.Status(status) != domain.Working) || paused || reserved != 0 || pending || spent >= budget-held {
		if mustEnqueue {
			return app.ErrRunnerUnavailable
		}
		return nil
	}
	args := app.RunJobArgs{TaskID: taskID, RunID: runID, Seq: seq, UserID: owner}
	opts := args.InsertOpts()
	res, err := enqueuer.InsertTx(ctx, tx, args, &opts)
	if err != nil {
		if mustEnqueue {
			return fmt.Errorf("%w: %w", app.ErrRunnerUnavailable, err)
		}
		return fmt.Errorf("tasks: enqueue runnable task: %w", err)
	}
	if mustEnqueue && (res == nil || res.Job == nil || res.UniqueSkippedAsDuplicate) {
		return fmt.Errorf("%w: unconfirmed task run job", app.ErrRunnerUnavailable)
	}
	return nil
}
