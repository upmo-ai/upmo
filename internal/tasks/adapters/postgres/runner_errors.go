package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// LostAccess is the outcome of a locked lost-access recheck.
type LostAccess int

const (
	LostFailed LostAccess = iota + 1
	LostIntact
	LostObsolete
	LostBusy
)

// FailLostAccess checks in one runner transaction whether userID lost access
// to taskID/runID and fails the task with CauseAccess when confirmed. An empty
// runID names a paused task or an awaiting parent, with or without a run.
func (s Store) FailLostAccess(ctx context.Context, userID, taskID, runID, token string) (LostAccess, error) {
	if _, err := uuid.Parse(userID); err != nil {
		return LostObsolete, app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return LostObsolete, nil
	}
	if _, err := uuid.Parse(runID); runID != "" && err != nil {
		return LostObsolete, nil
	}
	tx, err := s.beginRunner(ctx, app.Access{UserID: userID})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var owner, status, claimToken string
	var runnerOwned, paused, leaseLive, awaiting bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned, status, paused,
		       COALESCE(claim_token::text, ''), COALESCE(lease_until >= now(), false), awaiting
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&owner, &runnerOwned, &status, &paused, &claimToken, &leaseLive, &awaiting)
	if errors.Is(err, pgx.ErrNoRows) {
		return LostObsolete, nil
	}
	if err != nil {
		return 0, err
	}
	if owner != userID {
		return LostObsolete, app.ErrAccess
	}

	if runID == "" {
		if !awaiting && !paused {
			return LostObsolete, nil
		}
	} else {
		var runState string
		err = tx.QueryRow(ctx, `
			SELECT state
			FROM tasks.runs
			WHERE id = $1::uuid AND task_id = $2::uuid
			FOR UPDATE`, runID, taskID).Scan(&runState)
		if errors.Is(err, pgx.ErrNoRows) {
			return LostObsolete, nil
		}
		if err != nil {
			return 0, err
		}
		if domain.RunState(runState) != domain.RunAdmitted && domain.RunState(runState) != domain.RunQueued {
			return LostObsolete, nil
		}
	}
	if !runnerOwned || paused && runID != "" || !isRunnerActiveStatus(domain.Status(status)) {
		return LostObsolete, nil
	}
	if token == "" && claimToken != "" && leaseLive {
		return LostBusy, nil
	}
	if token != "" && claimToken != token {
		return LostObsolete, nil
	}

	var active bool
	var allow []string
	err = tx.QueryRow(ctx, `SELECT active, allow FROM identity.runner_access($1::uuid)`, userID).Scan(&active, &allow)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if !errors.Is(err, pgx.ErrNoRows) && active && hasPermission(strings.Join(allow, ","), "task:edit") {
		return LostIntact, nil
	}
	if err := failRunnerTx(ctx, tx, taskID, status, domain.CauseAccess); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return LostFailed, nil
}

func (s Store) RecordSnooze(ctx context.Context, access app.Access, taskID, runID, token string, bounded bool) (int, error) {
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
	if err := tx.QueryRow(ctx, `UPDATE tasks.runs SET snoozes=LEAST(snoozes, 5)+1 WHERE id=$1::uuid AND task_id=$2::uuid RETURNING snoozes`, runID, taskID).Scan(&count); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, app.ErrNotRunnable
		}
		return 0, err
	}
	if bounded && count > app.MaxSnoozes {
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
	const line = "Model spend limit reached. The task resumes when the limit is raised or the month turns."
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
