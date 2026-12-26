package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Wake resumes a paused runner-owned task for its owner, recording the update
// audit, admitting or enqueueing a runnable turn, and returning the view built
// in the transaction.
func (s Store) Wake(ctx context.Context, access app.Access, taskID string) (app.TaskView, error) {
	return s.wake(ctx, access, taskID, false)
}

// wake is Wake; limitOnly lifts only a pause whose reason is still limit.
func (s Store) wake(ctx context.Context, access app.Access, taskID string, limitOnly bool) (app.TaskView, error) {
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

	var ownerID string
	var runnerOwned, editable bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned,
		       identity.may('edit', object_type, owner_user_id, visibility, visibility_team_id, id)
		FROM tasks.tasks
		WHERE id = $1::uuid`, id).Scan(&ownerID, &runnerOwned, &editable)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskView{}, app.ErrGone
	}
	if err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: authorize wake: %w", err)
	}
	if ownerID != callerID || !editable {
		return app.TaskView{}, app.ErrAccess
	}
	if !runnerOwned {
		return app.TaskView{}, app.ErrNotRunnable
	}

	if err := lockOwnerAdmission(ctx, tx, ownerID); err != nil {
		return app.TaskView{}, err
	}
	if err := requireLiveAccessTx(ctx, tx, ownerID, "task:edit"); err != nil {
		return app.TaskView{}, err
	}

	var lockedOwner, lockedStatus, pauseReason string
	var lockedRunnerOwned, paused bool
	var reserved, budget, held, spent int64
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, status, runner_owned, paused, COALESCE(pause_reason, ''),
		       reserved, budget, held, spent
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, id).Scan(
		&lockedOwner, &lockedStatus, &lockedRunnerOwned, &paused, &pauseReason,
		&reserved, &budget, &held, &spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskView{}, app.ErrGone
	}
	if err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: lock wake: %w", err)
	}
	if lockedOwner != callerID {
		return app.TaskView{}, app.ErrAccess
	}
	if limitOnly && pauseReason != string(domain.PauseLimit) {
		return app.TaskView{}, app.ErrNotRunnable
	}

	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending')`, id).Scan(&pending); err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: check wake approvals: %w", err)
	}
	if pending {
		return app.TaskView{}, domain.ErrPending
	}
	if !lockedRunnerOwned || !isRunnerActiveStatus(domain.Status(lockedStatus)) || !paused || reserved != 0 {
		return app.TaskView{}, app.ErrNotRunnable
	}
	if spent >= budget-held {
		return app.TaskView{}, domain.ErrExhausted
	}
	if s.Enqueuer == nil || s.RunnerReady == nil || !s.RunnerReady() {
		return app.TaskView{}, app.ErrRunnerUnavailable
	}

	type liveRun struct {
		id      string
		state   string
		turnSeq int
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, state, turn_seq
		FROM tasks.runs
		WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')
		ORDER BY created_at DESC, id DESC
		FOR UPDATE`, id)
	if err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: lock wake runs: %w", err)
	}
	var liveRuns []liveRun
	for rows.Next() {
		var r liveRun
		if err := rows.Scan(&r.id, &r.state, &r.turnSeq); err != nil {
			rows.Close()
			return app.TaskView{}, fmt.Errorf("tasks: scan wake run: %w", err)
		}
		liveRuns = append(liveRuns, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return app.TaskView{}, fmt.Errorf("tasks: iterate wake runs: %w", err)
	}
	rows.Close()
	if len(liveRuns) > 1 {
		return app.TaskView{}, app.ErrNotRunnable
	}

	tag, err := tx.Exec(ctx, `UPDATE tasks.tasks SET paused = false, updated_at = now() WHERE id = $1::uuid`, id)
	if err != nil {
		return app.TaskView{}, err
	}
	if tag.RowsAffected() != 1 {
		return app.TaskView{}, app.ErrAccess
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
				"paused":       {From: true, To: false},
				"pause_reason": {From: fromReason, To: nil},
			},
		},
	}); err != nil {
		return app.TaskView{}, err
	}

	switch len(liveRuns) {
	case 0:
		if err := readmitConfirmedTx(ctx, tx, s, lockedOwner, id); err != nil {
			return app.TaskView{}, err
		}
	case 1:
		if domain.RunState(liveRuns[0].state) == domain.RunAdmitted {
			args := app.RunJobArgs{TaskID: id, RunID: liveRuns[0].id, Seq: liveRuns[0].turnSeq + 1, UserID: lockedOwner}
			opts := args.InsertOpts()
			res, err := s.Enqueuer.InsertTx(ctx, tx, args, &opts)
			if err != nil {
				return app.TaskView{}, fmt.Errorf("tasks: enqueue wake: %w", err)
			}
			if res == nil || res.Job == nil || res.UniqueSkippedAsDuplicate {
				return app.TaskView{}, app.ErrBusy
			}
		}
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

// ResumeLimitPaused resumes ownerID's tasks paused on a spend limit, oldest
// first, once the owner's spend is open again. Each resume is Wake as the
// owner on the app pool, audited as the runner service. A task with a
// pending approval, a spent budget or no longer paused on the limit is
// skipped; other errors are returned joined.
func (s Store) ResumeLimitPaused(ctx context.Context, ownerID string) error {
	if s.Enqueuer == nil || s.RunnerReady == nil || !s.RunnerReady() {
		return nil
	}
	allow, teams, err := s.liveRunnerAccess(ctx, ownerID)
	if errors.Is(err, app.ErrAccess) {
		return nil
	}
	if err != nil {
		return err
	}
	joined := stringsJoin(allow)
	if !hasPermission(joined, "task:edit") {
		return nil
	}
	taskIDs, open, err := s.limitPausedTasks(ctx, ownerID)
	if err != nil || !open {
		return err
	}
	access := app.Access{UserID: ownerID, Allow: joined, Teams: "{" + strings.Join(teams, ",") + "}"}
	ctx = audit.WithRunner(ctx, audit.CredentialService)
	var errs []error
	for _, taskID := range taskIDs {
		_, err := s.wake(ctx, access, taskID, true)
		if err != nil && !errors.Is(err, domain.ErrPending) && !errors.Is(err, domain.ErrExhausted) && !errors.Is(err, app.ErrNotRunnable) {
			errs = append(errs, fmt.Errorf("task %s: %w", taskID, err))
		}
	}
	return errors.Join(errs...)
}

// limitPausedTasks lists ownerID's runner tasks paused on a spend limit,
// oldest first, and asks the gateway whether the owner's spend is open.
func (s Store) limitPausedTasks(ctx context.Context, ownerID string) ([]string, bool, error) {
	tx, err := s.beginRunner(ctx, app.Access{UserID: ownerID, Allow: "task:edit"})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT id::text
		FROM tasks.tasks
		WHERE owner_user_id = $1::uuid
		  AND runner_owned
		  AND paused
		  AND pause_reason = 'limit'
		  AND status IN ('Planning', 'Working', 'Verifying')
		ORDER BY id -- uuidv7, so oldest first
		`, ownerID)
	if err != nil {
		return nil, false, fmt.Errorf("tasks: list limit paused tasks: %w", err)
	}
	taskIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(taskIDs) == 0 {
		return nil, false, err
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT gateway.spend_open($1::uuid)`, ownerID).Scan(&open); err != nil {
		return nil, false, fmt.Errorf("tasks: spend open: %w", err)
	}
	return taskIDs, open, nil
}

type taskRunEnqueueMode int

const (
	enqueueBestEffort taskRunEnqueueMode = iota
	enqueueMustConfirm
	enqueueConfirmBusy
)

func enqueueTaskRunIfRunnableTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string) error {
	return enqueueTaskRunTx(ctx, tx, enqueuer, taskID, enqueueBestEffort)
}

func enqueueTaskRunConfirmedTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string) error {
	return enqueueTaskRunTx(ctx, tx, enqueuer, taskID, enqueueMustConfirm)
}

func enqueueTaskRunConfirmedBusyTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string) error {
	return enqueueTaskRunTx(ctx, tx, enqueuer, taskID, enqueueConfirmBusy)
}

func taskRunnableStateTx(ctx context.Context, tx pgx.Tx, taskID string) (owner string, runnable bool, found bool, err error) {
	var runnerOwned, paused, pending bool
	var status string
	var reserved, budget, held, spent int64
	err = tx.QueryRow(ctx, `
		SELECT task.owner_user_id::text,task.runner_owned,task.status,task.paused,task.reserved,task.budget,task.held,task.spent,
		       EXISTS(SELECT 1 FROM tasks.approvals WHERE task_id=task.id AND state='pending')
		FROM tasks.tasks AS task
		WHERE task.id=$1::uuid`, taskID).Scan(&owner, &runnerOwned, &status, &paused, &reserved, &budget, &held, &spent, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("tasks: read runnable wake: %w", err)
	}
	ok := runnerOwned && isRunnerActiveStatus(domain.Status(status)) &&
		!paused && reserved == 0 && !pending && spent < budget-held
	return owner, ok, true, nil
}

func enqueueSpecificRunIfRunnableTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID, runID string, seq int) error {
	return enqueueSpecificRunTx(ctx, tx, enqueuer, taskID, runID, seq, false)
}

func enqueueSpecificRunTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID, runID string, seq int, confirmBusy bool) error {
	if enqueuer == nil {
		return nil
	}
	owner, runnable, found, err := taskRunnableStateTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if !found || !runnable {
		return nil
	}
	args := app.RunJobArgs{TaskID: taskID, RunID: runID, Seq: seq, UserID: owner}
	opts := args.InsertOpts()
	res, err := enqueuer.InsertTx(ctx, tx, args, &opts)
	if err != nil {
		return fmt.Errorf("tasks: enqueue runnable task: %w", err)
	}
	if confirmBusy && (res == nil || res.Job == nil || res.UniqueSkippedAsDuplicate) {
		return app.ErrBusy
	}
	return nil
}

func enqueueTaskRunTx(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, taskID string, mode taskRunEnqueueMode) error {
	if enqueuer == nil {
		if mode == enqueueMustConfirm {
			return app.ErrRunnerUnavailable
		}
		return nil
	}
	owner, runnable, found, err := taskRunnableStateTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if !found || !runnable {
		if mode == enqueueMustConfirm {
			return app.ErrRunnerUnavailable
		}
		return nil
	}
	var runID string
	var seq int
	err = tx.QueryRow(ctx, `
		SELECT id::text, turn_seq+1
		FROM tasks.runs
		WHERE task_id=$1::uuid AND state='admitted'
		ORDER BY created_at DESC, id DESC
		LIMIT 1`, taskID).Scan(&runID, &seq)
	if errors.Is(err, pgx.ErrNoRows) {
		if mode == enqueueMustConfirm {
			return app.ErrRunnerUnavailable
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("tasks: read runnable run: %w", err)
	}
	args := app.RunJobArgs{TaskID: taskID, RunID: runID, Seq: seq, UserID: owner}
	opts := args.InsertOpts()
	res, err := enqueuer.InsertTx(ctx, tx, args, &opts)
	if err != nil {
		if mode == enqueueMustConfirm {
			return fmt.Errorf("%w: %w", app.ErrRunnerUnavailable, err)
		}
		return fmt.Errorf("tasks: enqueue runnable task: %w", err)
	}
	if mode == enqueueMustConfirm && (res == nil || res.Job == nil || res.UniqueSkippedAsDuplicate) {
		return fmt.Errorf("%w: unconfirmed task run job", app.ErrRunnerUnavailable)
	}
	if mode == enqueueConfirmBusy && (res == nil || res.Job == nil || res.UniqueSkippedAsDuplicate) {
		return app.ErrBusy
	}
	return nil
}
