package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// EndTask stops a runner-owned task for its owner in an active runner stage,
// ending its live runs, clearing any claim, pausing with reason 'ended', and
// returning the full task view built inside the transaction. A child that
// finishes at the same time locks its row and then the parent, so a deadlock
// victim retries.
func (s Store) EndTask(ctx context.Context, access app.Access, taskID string) (app.TaskView, error) {
	return retryDeadlock(func() (app.TaskView, error) { return s.endTaskOnce(ctx, access, taskID) })
}

func (s Store) endTaskOnce(ctx context.Context, access app.Access, taskID string) (app.TaskView, error) {
	callerUUID, err := uuid.Parse(access.UserID)
	if err != nil || access.Allow == "" {
		return app.TaskView{}, app.ErrAccess
	}
	taskUUID, err := uuid.Parse(taskID)
	if err != nil {
		return app.TaskView{}, app.ErrTask
	}
	callerID := callerUUID.String()
	id := taskUUID.String()

	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.TaskView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID, status string
	var runnerOwned, editable bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned, status,
		       identity.may('edit', object_type, owner_user_id, visibility, visibility_team_id, id)
		FROM tasks.tasks
		WHERE id = $1::uuid`, id).Scan(&ownerID, &runnerOwned, &status, &editable)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskView{}, app.ErrGone
	}
	if err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: authorize end task: %w", err)
	}
	if ownerID != callerID || !editable {
		return app.TaskView{}, app.ErrAccess
	}
	if !runnerOwned {
		return app.TaskView{}, app.ErrNotRunnable
	}

	var lockedOwner, lockedStatus, pauseReason string
	var lockedRunnerOwned, paused bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned, status, paused, COALESCE(pause_reason, '')
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, id).Scan(&lockedOwner, &lockedRunnerOwned, &lockedStatus, &paused, &pauseReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskView{}, app.ErrGone
	}
	if err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: lock end task: %w", err)
	}
	if lockedOwner != callerID {
		return app.TaskView{}, app.ErrAccess
	}
	if !lockedRunnerOwned || !isRunnerActiveStatus(domain.Status(lockedStatus)) {
		return app.TaskView{}, app.ErrNotRunnable
	}
	if domain.PauseReason(pauseReason) == domain.PauseEnded {
		audit.NoChange(ctx)
		view, err := viewTaskTx(ctx, tx, callerID, id)
		if err != nil {
			return app.TaskView{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return app.TaskView{}, err
		}
		return view, nil
	}

	released, err := scanReleasedRuns(ctx, tx, `SELECT run_id::text, from_state FROM tasks.end_task($1::uuid)`, id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "P0001" && pgErr.Message == "tasks: end" {
			return app.TaskView{}, app.ErrNotRunnable
		}
		return app.TaskView{}, fmt.Errorf("tasks: end task: %w", err)
	}
	if err := finishReleasedRunsTx(ctx, tx, id, released); err != nil {
		return app.TaskView{}, err
	}
	if err := failOpenChildrenTx(ctx, tx, callerID, id, domain.ParentEnded); err != nil {
		return app.TaskView{}, err
	}
	var fromReason any
	if pauseReason != "" {
		fromReason = pauseReason
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.TaskUpdate,
		Outcome:  audit.Success,
		TargetID: id,
		Changes: audit.Changes{
			Fields: []string{"paused", "pause_reason"},
			Values: map[string]audit.Change{
				"paused":       {From: paused, To: true},
				"pause_reason": {From: fromReason, To: string(domain.PauseEnded)},
			},
		},
	}); err != nil {
		return app.TaskView{}, err
	}
	view, err := viewTaskTx(ctx, tx, callerID, id)
	if err != nil {
		return app.TaskView{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.TaskView{}, err
	}
	return view, nil
}
