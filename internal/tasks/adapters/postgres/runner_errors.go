package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func (s Store) RecordSnooze(ctx context.Context, access app.Access, taskID, runID, token string) (int, error) {
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner, claim, status string
	var runnerOwned bool
	if err := tx.QueryRow(ctx, `SELECT owner_user_id::text, COALESCE(claim_token::text, ''), status, runner_owned FROM tasks.tasks WHERE id=$1::uuid FOR UPDATE`, taskID).Scan(&owner, &claim, &status, &runnerOwned); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, app.ErrGone
		}
		return 0, err
	}
	if owner != access.UserID {
		return 0, app.ErrAccess
	}
	if !runnerOwned || claim != token {
		return 0, app.ErrFenced
	}
	var count int
	if err := tx.QueryRow(ctx, `UPDATE tasks.runs SET snoozes=snoozes+1 WHERE id=$1::uuid AND task_id=$2::uuid RETURNING snoozes`, runID, taskID).Scan(&count); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, app.ErrNotRunnable
		}
		return 0, err
	}
	if count > app.MaxSnoozes {
		if err := failRunnerTx(ctx, tx, taskID, status, domain.CauseUnknown); err != nil {
			return 0, err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET claim_token=NULL, lease_until=NULL, reserved=0, updated_at=now() WHERE id=$1::uuid AND claim_token=$2::uuid`, taskID, token); err != nil {
		return 0, fmt.Errorf("tasks: release snoozed claim: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return count, nil
}

func (s Store) FailRunner(ctx context.Context, access app.Access, taskID, token, cause string) error {
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner, status, claim string
	var runnerOwned bool
	if err := tx.QueryRow(ctx, `SELECT owner_user_id::text, status, COALESCE(claim_token::text, ''), runner_owned FROM tasks.tasks WHERE id=$1::uuid FOR UPDATE`, taskID).Scan(&owner, &status, &claim, &runnerOwned); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return app.ErrGone
		}
		return err
	}
	if owner != access.UserID {
		return app.ErrAccess
	}
	if !runnerOwned || claim != token {
		return app.ErrFenced
	}
	if err := failRunnerTx(ctx, tx, taskID, status, cause); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func failRunnerTx(ctx context.Context, tx pgx.Tx, taskID, status, cause string) error {
	next, effect, err := domain.Step(domain.Status(status), domain.Input{Kind: domain.Fail})
	if err != nil {
		if errors.Is(err, domain.ErrTerminal) {
			return nil
		}
		return err
	}
	if err := insertTaskEvent(ctx, tx, taskID, effect, "core"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status=$2, cause=$3, claim_token=NULL, lease_until=NULL, reserved=0, updated_at=now() WHERE id=$1::uuid`, taskID, string(next), cause); err != nil {
		return err
	}
	if isSlotFreeStatus(next) {
		if err := releaseRunsTx(ctx, tx, taskID, true); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE tasks.approvals SET state='closed', decided_at=now() WHERE task_id=$1::uuid AND state='pending'`, taskID)
	return err
}

func (s Store) PauseLimitRunner(ctx context.Context, access app.Access, taskID, token string) error {
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner, claim string
	if err := tx.QueryRow(ctx, `SELECT owner_user_id::text, COALESCE(claim_token::text, '') FROM tasks.tasks WHERE id=$1::uuid FOR UPDATE`, taskID).Scan(&owner, &claim); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return app.ErrGone
		}
		return err
	}
	if owner != access.UserID {
		return app.ErrAccess
	}
	if claim != token {
		return app.ErrFenced
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.pause_reason', 'limit_reached', true)`); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE tasks.tasks SET paused=true, claim_token=NULL, lease_until=NULL, reserved=0, updated_at=now() WHERE id=$1::uuid AND claim_token=$2::uuid AND runner_owned`, taskID, token)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return app.ErrFenced
	}
	const line = "Model spend limit reached. Raise the limit or wait for the next period, then resume."
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.chat_events WHERE task_id=$1::uuid AND body=$2)`, taskID, line).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := insertChatEvent(ctx, tx, taskID, line); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
