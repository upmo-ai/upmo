package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// AcceptFinding accepts one open finding as the owner of its runner task, in
// one transaction. When it clears the last open blocking finding of a
// review_limit hold, the hold closes and the task goes back to Verifying with
// a new run. Locks run in the order DecideWithInput takes them.
func (s Store) AcceptFinding(ctx context.Context, access app.Access, taskID string, seq int) (domain.ReviewFinding, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return domain.ReviewFinding{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID string
	var runnerOwned, editable, exists bool
	err = tx.QueryRow(ctx, `
		SELECT task.owner_user_id::text, task.runner_owned,
		       identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id),
		       EXISTS (SELECT 1 FROM tasks.review_findings AS rf WHERE rf.task_id = task.id AND rf.seq = $2)
		FROM tasks.tasks AS task
		WHERE task.id = $1::uuid`, taskID, seq).Scan(&ownerID, &runnerOwned, &editable, &exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewFinding{}, app.ErrNoFinding
	}
	if err != nil {
		return domain.ReviewFinding{}, fmt.Errorf("tasks: finding: %w", err)
	}
	if !exists || !runnerOwned {
		return domain.ReviewFinding{}, app.ErrNoFinding
	}
	if !editable {
		return domain.ReviewFinding{}, app.ErrAccess
	}
	if ownerID != access.UserID {
		return domain.ReviewFinding{}, app.ErrApprovalOwner
	}
	if err := lockOwnerAdmission(ctx, tx, ownerID); err != nil {
		return domain.ReviewFinding{}, err
	}

	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, taskID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewFinding{}, app.ErrNoFinding
	}
	if err != nil {
		return domain.ReviewFinding{}, fmt.Errorf("tasks: lock: %w", err)
	}
	switch domain.Status(status) {
	case domain.Done, domain.Failed:
		return domain.ReviewFinding{}, domain.ErrTerminal
	case domain.Planning, domain.Working, domain.NeedsApproval:
	default:
		return domain.ReviewFinding{}, app.ErrBusy
	}

	var approvalID, reason string
	err = tx.QueryRow(ctx, `
		SELECT id::text, reason FROM tasks.approvals
		WHERE task_id = $1::uuid AND state = 'pending'
		FOR UPDATE`, taskID).Scan(&approvalID, &reason)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewFinding{}, fmt.Errorf("tasks: lock approval: %w", err)
	}

	// A plain read: FOR UPDATE would apply the accept policy, which hides a
	// settled row. The task lock already serializes every finding writer.
	var state string
	err = tx.QueryRow(ctx, `
		SELECT state FROM tasks.review_findings
		WHERE task_id = $1::uuid AND seq = $2`, taskID, seq).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewFinding{}, app.ErrNoFinding
	}
	if err != nil {
		return domain.ReviewFinding{}, fmt.Errorf("tasks: finding: %w", err)
	}
	if domain.FindingState(state) != domain.FindingOpen {
		return domain.ReviewFinding{}, app.ErrFindingSettled
	}
	var others bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tasks.review_findings
			WHERE task_id = $1::uuid AND seq <> $2 AND state = 'open' AND blocking
		)`, taskID, seq).Scan(&others); err != nil {
		return domain.ReviewFinding{}, fmt.Errorf("tasks: open findings: %w", err)
	}
	wake := domain.Status(status) == domain.NeedsApproval && reason == domain.ReasonReviewLimit && !others
	if wake && (s.Enqueuer == nil || s.RunnerReady == nil || !s.RunnerReady()) {
		return domain.ReviewFinding{}, app.ErrRunnerUnavailable
	}

	var finding domain.ReviewFinding
	var settled *string
	err = tx.QueryRow(ctx, `
		UPDATE tasks.review_findings
		SET state = 'accepted', settled_by = $3::uuid
		WHERE task_id = $1::uuid AND seq = $2 AND state = 'open'
		RETURNING seq, unit, criterion, title, detail, evidence, blocking, state, round, settled_by::text, plan_digest`,
		taskID, seq, access.UserID).Scan(&finding.Seq, &finding.Unit, &finding.Criterion, &finding.Title, &finding.Detail, &finding.Evidence, &finding.Blocking, &state, &finding.Round, &settled, &finding.PlanDigest)
	if isAccessRefusal(err) {
		return domain.ReviewFinding{}, app.ErrAccess
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewFinding{}, app.ErrFindingSettled
	}
	if err != nil {
		return domain.ReviewFinding{}, fmt.Errorf("tasks: accept finding: %w", err)
	}
	finding.State = domain.FindingState(state)
	if settled != nil {
		finding.SettledBy = *settled
	}

	values := map[string]audit.Change{
		"seq":   {From: nil, To: seq},
		"state": {From: string(domain.FindingOpen), To: string(domain.FindingAccepted)},
	}
	if wake {
		tag, err := tx.Exec(ctx, `
			UPDATE tasks.approvals
			SET state = 'closed', decided_at = now()
			WHERE id = $1::uuid AND state = 'pending'`, approvalID)
		if err != nil {
			return domain.ReviewFinding{}, fmt.Errorf("tasks: close approval: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return domain.ReviewFinding{}, fmt.Errorf("tasks: close approval: %d rows", tag.RowsAffected())
		}
		if _, _, err := stepLockedAs(ctx, tx, access.UserID, "person", taskID, domain.Input{Kind: domain.Accept, Reason: domain.ReasonReviewLimit}, true, true); err != nil {
			return domain.ReviewFinding{}, err
		}
		if err := readmitTx(ctx, tx, s, ownerID, taskID); err != nil {
			return domain.ReviewFinding{}, err
		}
		values["status"] = audit.Change{From: string(domain.NeedsApproval), To: string(domain.Verifying)}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.TaskFindingAccept,
		Outcome:  audit.Success,
		TargetID: taskID,
		Changes:  audit.Changes{Values: values},
	}); err != nil {
		return domain.ReviewFinding{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.ReviewFinding{}, err
	}
	return finding, nil
}
