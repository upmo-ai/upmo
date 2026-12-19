package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Cancel fails the task. When it has open children, those fail with cause
// parent_canceled. A deadlock victim against a finishing child retries.
func (s Store) Cancel(ctx context.Context, access app.Access, taskID string) (app.Task, error) {
	return retryDeadlock(func() (app.Task, error) { return s.cancelOnce(ctx, access, taskID) })
}

func (s Store) cancelOnce(ctx context.Context, access app.Access, taskID string) (app.Task, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.Task{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	err = tx.QueryRow(ctx, `
		SELECT status
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Task{}, app.ErrGone
	}
	if err != nil {
		return app.Task{}, fmt.Errorf("tasks: lock cancel: %w", err)
	}
	if domain.Status(status) == domain.Done || domain.Status(status) == domain.Failed {
		return app.Task{}, domain.ErrTerminal
	}

	task, _, err := stepLocked(ctx, tx, access.UserID, "person", taskID, domain.Input{Kind: domain.Fail}, true)
	if err != nil {
		return app.Task{}, err
	}
	if err := failOpenChildrenTx(ctx, tx, access.UserID, taskID, domain.ParentCanceled); err != nil {
		return app.Task{}, err
	}
	if err := enqueueScout(ctx, tx, s, access.UserID, "task", taskID); err != nil {
		return app.Task{}, err
	}
	if err := enqueueExtract(ctx, tx, s, access.UserID, taskID, task.Goal); err != nil {
		return app.Task{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.Task{}, err
	}
	return task, nil
}

// failOpenChildrenTx fails every open child of parentID as the person
// callerID and stores cause on each, in the caller's transaction.
func failOpenChildrenTx(ctx context.Context, tx pgx.Tx, callerID, parentID, cause string) error {
	rows, err := tx.Query(ctx, `
		SELECT id::text
		FROM tasks.tasks
		WHERE parent_id = $1::uuid
		  AND status NOT IN ('Done', 'Failed')
		ORDER BY id
		FOR UPDATE`, parentID)
	if err != nil {
		return fmt.Errorf("tasks: lock children: %w", err)
	}
	var children []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("tasks: child id: %w", err)
		}
		children = append(children, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("tasks: children: %w", err)
	}
	rows.Close()

	for _, childID := range children {
		if _, _, err := stepLocked(ctx, tx, callerID, "person", childID, domain.Input{Kind: domain.Fail}, true); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE tasks.tasks
			SET cause = $2
			WHERE id = $1::uuid`, childID, cause)
		if err != nil {
			return fmt.Errorf("tasks: cause: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return app.ErrGone
		}
	}
	return nil
}

// SaveResult stores the result while the task is Working or Verifying.
func (s Store) SaveResult(ctx context.Context, access app.Access, taskID string, result domain.Result) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	err = tx.QueryRow(ctx, `
		SELECT status
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock result: %w", err)
	}
	switch domain.Status(status) {
	case domain.Preparing, domain.Planning, domain.NeedsApproval:
		return domain.ErrInput
	}
	body, err := json.Marshal(result)
	if err != nil {
		return domain.ErrResult
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tasks.tasks
		SET result = $2::jsonb
		WHERE id = $1::uuid`, taskID, body)
	if err != nil {
		return resultWriteErr(err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return tx.Commit(ctx)
}

// Claim records the worktree on one open task.
func (s Store) Claim(ctx context.Context, access app.Access, taskID, worktree string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status, current string
	err = tx.QueryRow(ctx, `
		SELECT status, worktree
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&status, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock worktree: %w", err)
	}
	if domain.Status(status) == domain.Done || domain.Status(status) == domain.Failed {
		return domain.ErrTerminal
	}
	if current == worktree {
		return tx.Commit(ctx)
	}
	if current != "" {
		return domain.ErrWorktree
	}
	var holder string
	err = tx.QueryRow(ctx, `
		SELECT id::text
		FROM tasks.tasks
		WHERE worktree = $1
		  AND id <> $2::uuid
		  AND status NOT IN ('Done', 'Failed')`, worktree, taskID).Scan(&holder)
	if err == nil {
		return domain.ErrWorktree
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("tasks: worktree holder: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tasks.tasks
		SET worktree = $2
		WHERE id = $1::uuid`, taskID, worktree)
	if err != nil {
		return resultWriteErr(err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return tx.Commit(ctx)
}

func resultWriteErr(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "tasks_worktree_writer"):
		return domain.ErrWorktree
	case strings.Contains(msg, "tasks: result"):
		return domain.ErrResult
	case strings.Contains(msg, "tasks: worktree"):
		return domain.ErrWorktree
	default:
		return fmt.Errorf("tasks: result: %w", err)
	}
}
