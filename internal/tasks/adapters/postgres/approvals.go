package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// uniqueViolation is the Postgres code for a duplicate key, raiseException
// the one for RAISE, and decidedRefusal the line the decide_once trigger
// raises.
const (
	uniqueViolation     = "23505"
	raiseException      = "P0001"
	decidedRefusal      = "tasks: approval"
	ownerDecidesRefusal = "tasks: owner decides"
)

// Request pauses the task through the same step the other transitions use and
// stores one pending approval for its owner, in one transaction.
func (s Store) Request(ctx context.Context, access app.Access, taskID string, ask domain.Ask) (app.Approval, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.Approval{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var owner, status string
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, status
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&owner, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Approval{}, app.ErrGone
	}
	if err != nil {
		return app.Approval{}, fmt.Errorf("tasks: lock: %w", err)
	}
	// The owner decides, so only the owner's own run asks.
	if owner != access.UserID {
		return app.Approval{}, app.ErrAccess
	}

	var pending bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tasks.approvals
			WHERE task_id = $1::uuid AND user_id = $2::uuid AND state = 'pending'
		)`, taskID, access.UserID).Scan(&pending); err != nil {
		return app.Approval{}, fmt.Errorf("tasks: pending approval: %w", err)
	}
	if pending {
		return app.Approval{}, domain.ErrPending
	}

	kind := approvalEdge(domain.Status(status), ask.Reason)
	task, _, err := stepLocked(ctx, tx, access.UserID, "person", taskID, domain.Input{Kind: kind, Reason: ask.Reason, From: domain.Status(status)}, true)
	if err != nil {
		return app.Approval{}, err
	}
	approval := app.Approval{
		TaskID: taskID,
		Title:  task.Goal,
		Action: ask.Action,
		Reason: ask.Reason,
		State:  domain.ApprovalPending,
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO tasks.approvals (task_id, user_id, tool, reason, action, from_status)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)
		RETURNING id::text`,
		taskID, owner, ask.Tool, ask.Reason, ask.Action, status).Scan(&approval.ID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return app.Approval{}, domain.ErrPending
	}
	if err != nil {
		return app.Approval{}, fmt.Errorf("tasks: approval: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return app.Approval{}, err
	}
	return approval, nil
}

// Decide settles a pending approval and resumes its task, in one transaction.
func (s Store) Decide(ctx context.Context, access app.Access, approvalID string, kind domain.Kind) (app.Approval, error) {
	return s.DecideWithInput(ctx, access, approvalID, kind, "")
}

// DecideWithInput settles a pending approval. body is the question answer, the plan note or the check hold note.
func (s Store) DecideWithInput(ctx context.Context, access app.Access, approvalID string, kind domain.Kind, body string) (app.Approval, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.Approval{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var taskID, ownerID string
	var runnerOwned, editable bool
	err = tx.QueryRow(ctx, `
		SELECT approval.task_id::text, task.owner_user_id::text, task.runner_owned,
		       identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
		FROM tasks.approvals AS approval
		JOIN tasks.tasks AS task ON task.id = approval.task_id
		WHERE approval.id = $1::uuid`, approvalID).Scan(&taskID, &ownerID, &runnerOwned, &editable)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Approval{}, app.ErrNoApproval
	}
	if err != nil {
		return app.Approval{}, fmt.Errorf("tasks: approval: %w", err)
	}
	if runnerOwned && !editable {
		return app.Approval{}, app.ErrAccess
	}
	if runnerOwned && ownerID != access.UserID {
		return app.Approval{}, app.ErrApprovalOwner
	}
	if runnerOwned {
		if err := lockOwnerAdmission(ctx, tx, ownerID); err != nil {
			return app.Approval{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, taskID); err != nil {
		return app.Approval{}, fmt.Errorf("tasks: lock: %w", err)
	}

	approval := app.Approval{ID: approvalID, TaskID: taskID}
	var state, fromStatus string
	var calls [][]byte
	err = tx.QueryRow(ctx, `
		SELECT approval.state, approval.action, approval.reason, approval.from_status, approval.preview, approval.untrusted_origin, task.goal, approval.calls
		FROM tasks.approvals AS approval
		JOIN tasks.tasks AS task ON task.id = approval.task_id
		WHERE approval.id = $1::uuid
		FOR UPDATE OF approval`, approvalID).Scan(&state, &approval.Action, &approval.Reason, &fromStatus, &approval.Preview, &approval.UntrustedOrigin, &approval.Title, &calls)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Approval{}, app.ErrNoApproval
	}
	if err != nil {
		return app.Approval{}, fmt.Errorf("tasks: lock approval: %w", err)
	}
	if approval.Calls, err = approvalCalls(approval.Reason, calls); err != nil {
		return app.Approval{}, err
	}
	var lockedOwner, taskStatus string
	var lockedRunnerOwned bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned, status
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&lockedOwner, &lockedRunnerOwned, &taskStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Approval{}, app.ErrGone
	}
	if err != nil {
		return app.Approval{}, fmt.Errorf("tasks: read task: %w", err)
	}
	next, err := domain.Decide(domain.ApprovalState(state), kind)
	if err != nil {
		return app.Approval{}, err
	}
	stepInput := domain.Input{
		Kind: kind, Reason: approval.Reason, From: domain.Status(fromStatus), Body: body,
	}
	decision := kind == domain.Approve || kind == domain.Deny
	planDecision := decision && approval.Reason == domain.ReasonPlan
	questionDecision := decision && approval.Reason == domain.ReasonQuestion
	reviewDecision := decision && isCheckHold(approval.Reason)
	if lockedRunnerOwned && isManualRunnerRefused(kind) && !planDecision && !questionDecision && !reviewDecision {
		return app.Approval{}, app.ErrRunnerOwned
	}
	// Only a question takes an answer, and a check hold a note.
	if kind == domain.Approve && approval.Reason != domain.ReasonQuestion && !isCheckHold(approval.Reason) && strings.TrimSpace(body) != "" {
		return app.Approval{}, domain.ErrChat
	}
	var reAdmitting bool
	stepNext, _, stepErr := domain.Step(domain.Status(taskStatus), stepInput)
	if stepErr == nil {
		reAdmitting = isReAdmittingEdge(lockedRunnerOwned, domain.Status(taskStatus), stepNext)
	}
	// A refused answer or note must not reach the answer UPDATE, whose CHECK would make it a 500.
	if errors.Is(stepErr, domain.ErrChat) {
		return app.Approval{}, stepErr
	}
	if reAdmitting {
		if lockedOwner != access.UserID {
			return app.Approval{}, app.ErrAccess
		}
		if s.Enqueuer == nil || s.RunnerReady == nil || !s.RunnerReady() {
			return app.Approval{}, app.ErrRunnerUnavailable
		}
	}
	answerSQL := `
		UPDATE tasks.approvals
		SET state = $2, decided_at = now()
		WHERE id = $1::uuid`
	answerArgs := []any{approvalID, string(next)}
	if (kind == domain.Approve && (approval.Reason == domain.ReasonQuestion || isCheckHold(approval.Reason))) || (kind == domain.Deny && approval.Reason == domain.ReasonPlan) {
		answerSQL = `
		UPDATE tasks.approvals
		SET state = $2, decided_at = now(), answer = $3
		WHERE id = $1::uuid`
		answerArgs = append(answerArgs, strings.TrimSpace(body))
	}
	tag, err := tx.Exec(ctx, answerSQL, answerArgs...)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == raiseException {
		switch pgErr.Message {
		case decidedRefusal:
			return app.Approval{}, domain.ErrDecided
		case ownerDecidesRefusal:
			return app.Approval{}, app.ErrApprovalOwner
		}
	}
	if err != nil {
		return app.Approval{}, fmt.Errorf("tasks: decide: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.Approval{}, app.ErrNoApproval
	}
	if _, _, err := stepLockedAs(ctx, tx, access.UserID, "person", taskID, stepInput, true, true); err != nil {
		return app.Approval{}, err
	}
	if reAdmitting {
		if err := readmitTx(ctx, tx, s, lockedOwner, taskID); err != nil {
			return app.Approval{}, err
		}
	} else if err := enqueueTaskRunIfRunnableTx(ctx, tx, s.Enqueuer, taskID); err != nil {
		return app.Approval{}, err
	}
	if kind == domain.Deny {
		switch approval.Reason {
		case domain.ReasonAsk, domain.ReasonExpired, domain.ReasonTrifecta, domain.ReasonWriteguard:
			if _, err := insertChatEvent(ctx, tx, taskID, domain.DeniedLine); err != nil {
				return app.Approval{}, err
			}
		}
	}
	// One event per decision: the resume edge it applies and the denial line
	// it leaves are part of that same decision.
	action := audit.ApprovalApprove
	if kind == domain.Deny {
		action = audit.ApprovalDeny
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   action,
		Outcome:  audit.Success,
		TargetID: approvalID,
		Changes: audit.Changes{
			Fields: []string{"state"},
			Values: map[string]audit.Change{"state": {From: state, To: string(next)}},
		},
	}); err != nil {
		return app.Approval{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.Approval{}, err
	}
	approval.State = next
	// The content of an approval stays with the task owner.
	if ownerID != access.UserID {
		approval.Action, approval.Preview, approval.Calls = "", "", []app.ApprovalCall{}
	}
	return approval, nil
}

// approvalCalls decodes the stored held calls as the chat holds do, keeping
// only what the decider sees. A question's call is the question itself.
func approvalCalls(reason string, stored [][]byte) ([]app.ApprovalCall, error) {
	out := []app.ApprovalCall{}
	if reason == domain.ReasonQuestion {
		return out, nil
	}
	for _, raw := range stored {
		var call agentloop.HeldCall
		if err := json.Unmarshal(raw, &call); err != nil {
			return nil, fmt.Errorf("tasks: approval calls: %w", err)
		}
		out = append(out, app.ApprovalCall{
			CallID: call.CallID, ToolName: call.ToolName, Op: string(call.Op),
			Action: call.Action, Preview: call.Preview, UntrustedOrigin: call.UntrustedOrigin,
		})
	}
	return out, nil
}

// isCheckHold reports a hold the owner decides after the checks.
func isCheckHold(reason string) bool {
	switch reason {
	case domain.ReasonStalled, domain.ReasonFailing, domain.ReasonReviewLimit, domain.ReasonUnknown:
		return true
	}
	return false
}

func approvalEdge(status domain.Status, reason string) domain.Kind {
	if reason == domain.ReasonPlan && status == domain.Planning {
		return domain.AskPlan
	}
	if status == domain.Verifying || (reason != domain.ReasonAsk && reason != domain.ReasonExpired) {
		return domain.Hold
	}
	return domain.Pause
}

// Approvals lists this person's approvals under row security: pending first,
// then the most recent decided ones. Closed rows are left out, so a task that
// ended while it waited asks nothing. The rows are also narrowed to this
// person by hand, past what row security admits: the close policy lets a
// shared editor read a closed row, but an editor never gets the owner's list.
func (s Store) Approvals(ctx context.Context, access app.Access) ([]app.Approval, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT approval.id::text, approval.task_id::text, task.goal, approval.action, approval.reason, approval.state,
		       approval.preview, approval.untrusted_origin, approval.calls
		FROM tasks.approvals AS approval
		JOIN tasks.tasks AS task ON task.id = approval.task_id
		WHERE approval.user_id = $2::uuid
		  AND approval.state <> 'closed'
		ORDER BY (approval.state = 'pending') DESC,
		         COALESCE(approval.decided_at, approval.created_at) DESC,
		         approval.id DESC
		LIMIT $1`, app.ApprovalsShown, access.UserID)
	if err != nil {
		return nil, fmt.Errorf("tasks: approvals: %w", err)
	}
	defer rows.Close()

	out := []app.Approval{}
	for rows.Next() {
		var approval app.Approval
		var state string
		var calls [][]byte
		if err := rows.Scan(&approval.ID, &approval.TaskID, &approval.Title, &approval.Action, &approval.Reason, &state, &approval.Preview, &approval.UntrustedOrigin, &calls); err != nil {
			return nil, fmt.Errorf("tasks: approvals: %w", err)
		}
		approval.State = domain.ApprovalState(state)
		if approval.Calls, err = approvalCalls(approval.Reason, calls); err != nil {
			return nil, err
		}
		out = append(out, approval)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: approvals: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
