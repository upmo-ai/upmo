package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Store is the task tables. One transition is one transaction.
type Store struct {
	Pool *pgxpool.Pool
	// Runner logs in as upmo_runner, the only role that may write the runner
	// columns (checks, passes, plan, brake, spend, taint).
	Runner   *pgxpool.Pool
	Enqueuer jobs.Enqueuer
	// RunnerReady reports whether the task_run worker is registered.
	RunnerReady func() bool
	// ReplaceTaskGrants runs identity's grant replacement inside a transaction
	// the store already opened. cmd wires it from taskGrants.
	ReplaceTaskGrants func(ctx context.Context, tx pgx.Tx, taskID string, grants []domain.ShareGrant, grantedBy string) error
	// DismissProposal runs notices' proposal dismissal inside the open's
	// transaction. false means the person has no such live proposal.
	DismissProposal func(ctx context.Context, tx pgx.Tx, userID, proposalID string) (bool, error)
}

// Transition locks the task, applies Step, and appends its events.
func (s Store) Transition(ctx context.Context, access app.Access, taskID string, input domain.Input) (app.Task, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.Task{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var task app.Task
	var effect domain.Effect
	var ownerID string
	var reAdmitting bool
	if taskID == "" {
		task, err = insertOpen(ctx, tx, access.UserID, access.Allow, input)
	} else {
		var runnerOwned, editable bool
		err = tx.QueryRow(ctx, `
			SELECT owner_user_id::text, runner_owned,
			       identity.may('edit', object_type, owner_user_id, visibility, visibility_team_id, id)
			FROM tasks.tasks
			WHERE id = $1::uuid`, taskID).Scan(&ownerID, &runnerOwned, &editable)
		if errors.Is(err, pgx.ErrNoRows) {
			return app.Task{}, app.ErrGone
		}
		if err != nil {
			return app.Task{}, fmt.Errorf("tasks: authorize transition: %w", err)
		}
		if !editable {
			return app.Task{}, app.ErrAccess
		}
		if runnerOwned {
			if err := lockOwnerAdmission(ctx, tx, ownerID); err != nil {
				return app.Task{}, err
			}
			var lockedOwner, lockedStatus string
			err = tx.QueryRow(ctx, `
				SELECT owner_user_id::text, status
				FROM tasks.tasks
				WHERE id = $1::uuid
				FOR UPDATE`, taskID).Scan(&lockedOwner, &lockedStatus)
			if errors.Is(err, pgx.ErrNoRows) {
				return app.Task{}, app.ErrGone
			}
			if err != nil {
				return app.Task{}, fmt.Errorf("tasks: lock transition: %w", err)
			}
			planDecision := (input.Kind == domain.Approve || input.Kind == domain.Deny) && input.Reason == domain.ReasonPlan
			if isManualRunnerRefused(input.Kind) && !planDecision {
				return app.Task{}, app.ErrRunnerOwned
			}
			if next, _, stepErr := domain.Step(domain.Status(lockedStatus), input); stepErr == nil {
				reAdmitting = isReAdmittingEdge(true, domain.Status(lockedStatus), next)
			}
			if reAdmitting {
				if lockedOwner != access.UserID {
					return app.Task{}, app.ErrAccess
				}
				if s.Enqueuer == nil || s.RunnerReady == nil || !s.RunnerReady() {
					return app.Task{}, app.ErrRunnerUnavailable
				}
			}
			ownerID = lockedOwner
		}
		// A person's own Fail task writes no notice; the trigger checks the caller.
		if input.Kind == domain.Fail && input.Reason != domain.ReasonSandbox {
			if _, err := tx.Exec(ctx, `SELECT set_config('upmo.task_failed_by_person', ($1::uuid)::text, true)`, taskID); err != nil {
				return app.Task{}, fmt.Errorf("tasks: mark person fail: %w", err)
			}
		}
		task, effect, err = stepLocked(ctx, tx, access.UserID, "person", taskID, input, true)
	}
	if err != nil {
		return app.Task{}, err
	}
	if err := recordTransition(ctx, tx, taskID, task, effect); err != nil {
		return app.Task{}, err
	}
	if task.Status == domain.Done || task.Status == domain.Failed {
		if err := enqueueScout(ctx, tx, s, access.UserID, "task", task.ID); err != nil {
			return app.Task{}, err
		}
		if err := enqueueExtract(ctx, tx, s, access.UserID, task.ID, task.Goal); err != nil {
			return app.Task{}, err
		}
	}
	if reAdmitting {
		if err := readmitTx(ctx, tx, s, ownerID, task.ID); err != nil {
			return app.Task{}, err
		}
	} else if input.Kind == domain.Resume {
		if err := enqueueTaskRunIfRunnableTx(ctx, tx, s.Enqueuer, task.ID); err != nil {
			return app.Task{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return app.Task{}, err
	}
	return task, nil
}

// Admit serializes admission for one owner and creates or admits one run.
func (s Store) Admit(ctx context.Context, access app.Access, taskID, runID string) (app.Run, error) {
	callerUUID, err := uuid.Parse(access.UserID)
	if err != nil || access.Allow == "" {
		return app.Run{}, app.ErrAccess
	}
	hasTask := taskID != ""
	var taskUUID uuid.UUID
	if hasTask || runID == "" {
		taskUUID, err = uuid.Parse(taskID)
		if err != nil {
			return app.Run{}, app.ErrTask
		}
	}
	var runUUID uuid.UUID
	if runID != "" {
		runUUID, err = uuid.Parse(runID)
		if err != nil {
			return app.Run{}, app.ErrRun
		}
	}

	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return app.Run{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var run app.Run
	if runID == "" {
		run, err = admitNewRun(ctx, tx, callerUUID, taskUUID)
	} else {
		run, err = admitExistingRun(ctx, tx, s.Enqueuer, callerUUID, hasTask, taskUUID, runUUID)
	}
	if err != nil {
		return app.Run{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.Run{}, err
	}
	return run, nil
}

type taskAdmitAuth struct {
	ownerID     uuid.UUID
	runnerOwned bool
	status      domain.Status
	editable    bool
}

func readTaskAdmitAuth(ctx context.Context, tx pgx.Tx, taskUUID uuid.UUID, forUpdate bool) (taskAdmitAuth, error) {
	query := `
		SELECT owner_user_id::text, runner_owned, status,
		       identity.may('edit', object_type, owner_user_id, visibility, visibility_team_id, id)
		FROM tasks.tasks
		WHERE id = $1::uuid`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	var ownerRaw, statusRaw string
	var runnerOwned, editable bool
	err := tx.QueryRow(ctx, query, taskUUID.String()).Scan(&ownerRaw, &runnerOwned, &statusRaw, &editable)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskAdmitAuth{}, app.ErrGone
	}
	if err != nil {
		return taskAdmitAuth{}, fmt.Errorf("tasks: authorize admit: %w", err)
	}
	ownerUUID, err := uuid.Parse(ownerRaw)
	if err != nil {
		return taskAdmitAuth{}, fmt.Errorf("tasks: parse owner: %w", err)
	}
	return taskAdmitAuth{
		ownerID:     ownerUUID,
		runnerOwned: runnerOwned,
		status:      domain.Status(statusRaw),
		editable:    editable,
	}, nil
}

func admitNewRun(ctx context.Context, tx pgx.Tx, callerUUID, taskUUID uuid.UUID) (app.Run, error) {
	auth, err := readTaskAdmitAuth(ctx, tx, taskUUID, false)
	if err != nil {
		return app.Run{}, err
	}
	if !auth.editable || (auth.runnerOwned && auth.ownerID != callerUUID) {
		return app.Run{}, app.ErrAccess
	}
	if err := lockOwnerAdmission(ctx, tx, auth.ownerID.String()); err != nil {
		return app.Run{}, err
	}
	locked, err := readTaskAdmitAuth(ctx, tx, taskUUID, true)
	if err != nil {
		return app.Run{}, err
	}
	if !locked.editable || locked.ownerID != auth.ownerID || locked.runnerOwned != auth.runnerOwned || (locked.runnerOwned && locked.ownerID != callerUUID) {
		return app.Run{}, app.ErrAccess
	}
	if locked.status == domain.Done || locked.status == domain.Failed {
		return app.Run{}, domain.ErrTerminal
	}
	if locked.status == domain.NeedsApproval || locked.status == domain.Verifying {
		return app.Run{}, app.ErrNotRunnable
	}
	return admitNewRunTx(ctx, tx, locked.ownerID.String(), taskUUID.String())
}

func readRunAdmitAuth(ctx context.Context, tx pgx.Tx, runUUID uuid.UUID) (uuid.UUID, taskAdmitAuth, error) {
	var taskRaw, ownerRaw, statusRaw string
	var runnerOwned, editable bool
	err := tx.QueryRow(ctx, `
		SELECT run.task_id::text, task.owner_user_id::text, task.runner_owned, task.status,
		       identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id)
		FROM tasks.runs AS run
		JOIN tasks.tasks AS task ON task.id = run.task_id
		WHERE run.id = $1::uuid`, runUUID.String()).Scan(&taskRaw, &ownerRaw, &runnerOwned, &statusRaw, &editable)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, taskAdmitAuth{}, app.ErrGone
	}
	if err != nil {
		return uuid.Nil, taskAdmitAuth{}, fmt.Errorf("tasks: authorize admit run: %w", err)
	}
	runTaskUUID, err := uuid.Parse(taskRaw)
	if err != nil {
		return uuid.Nil, taskAdmitAuth{}, fmt.Errorf("tasks: parse run task: %w", err)
	}
	ownerUUID, err := uuid.Parse(ownerRaw)
	if err != nil {
		return uuid.Nil, taskAdmitAuth{}, fmt.Errorf("tasks: parse owner: %w", err)
	}
	return runTaskUUID, taskAdmitAuth{
		ownerID:     ownerUUID,
		runnerOwned: runnerOwned,
		status:      domain.Status(statusRaw),
		editable:    editable,
	}, nil
}

func admitExistingRun(ctx context.Context, tx pgx.Tx, enqueuer jobs.Enqueuer, callerUUID uuid.UUID, hasTask bool, taskUUID, runUUID uuid.UUID) (app.Run, error) {
	runTaskUUID, auth, err := readRunAdmitAuth(ctx, tx, runUUID)
	if err != nil {
		return app.Run{}, err
	}
	if hasTask && runTaskUUID != taskUUID {
		return app.Run{}, app.ErrRun
	}
	if !auth.editable || (auth.runnerOwned && auth.ownerID != callerUUID) {
		return app.Run{}, app.ErrAccess
	}
	if err := lockOwnerAdmission(ctx, tx, auth.ownerID.String()); err != nil {
		return app.Run{}, err
	}
	locked, err := readTaskAdmitAuth(ctx, tx, runTaskUUID, true)
	if err != nil {
		return app.Run{}, err
	}
	if !locked.editable || locked.ownerID != auth.ownerID || locked.runnerOwned != auth.runnerOwned || (locked.runnerOwned && locked.ownerID != callerUUID) {
		return app.Run{}, app.ErrAccess
	}
	if locked.status == domain.Done || locked.status == domain.Failed {
		return app.Run{}, domain.ErrTerminal
	}
	if locked.status == domain.NeedsApproval || (locked.status == domain.Verifying && !locked.runnerOwned) {
		return app.Run{}, app.ErrNotRunnable
	}
	run, prior, err := admitRunLocked(ctx, tx, locked.ownerID.String(), runTaskUUID, runUUID)
	if err != nil {
		return app.Run{}, err
	}
	// Only a state transition records an audit row.
	if prior != run.State {
		if err := recordTaskRunAudit(ctx, tx, run.ID, prior, run.State); err != nil {
			return app.Run{}, err
		}
		if prior == domain.RunQueued && run.State == domain.RunAdmitted && locked.runnerOwned {
			var turnSeq int
			if err := tx.QueryRow(ctx, `SELECT turn_seq FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&turnSeq); err != nil {
				return app.Run{}, fmt.Errorf("tasks: read run turn seq: %w", err)
			}
			if err := enqueueSpecificRunIfRunnableTx(ctx, tx, enqueuer, run.TaskID, run.ID, turnSeq+1); err != nil {
				return app.Run{}, err
			}
		}
	}
	return run, nil
}

func lockOwnerAdmission(ctx context.Context, tx pgx.Tx, ownerID string) error {
	if _, err := tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`,
		ownerID,
	); err != nil {
		return fmt.Errorf("tasks: admission lock: %w", err)
	}
	return nil
}

func admitNewRunTx(ctx context.Context, tx pgx.Tx, ownerID, taskID string) (app.Run, error) {
	run, err := insertRun(ctx, tx, ownerID, taskID)
	if err != nil {
		return app.Run{}, err
	}
	if err := recordTaskRunAudit(ctx, tx, run.ID, "", run.State); err != nil {
		return app.Run{}, err
	}
	return run, nil
}

func recordTaskRunAudit(ctx context.Context, tx pgx.Tx, runID string, from, to domain.RunState) error {
	return audit.Record(audit.WithRunner(ctx, audit.CredentialRun), tx, audit.Event{
		Action:   audit.TaskRun,
		Outcome:  audit.Success,
		TargetID: runID,
		Changes: audit.Changes{
			Fields: []string{"state"},
			Values: map[string]audit.Change{"state": {From: string(from), To: string(to)}},
		},
	})
}

// LookupOpenKey checks whether the owner has already opened a task with openKey.
func (s Store) LookupOpenKey(ctx context.Context, access app.Access, openKey string) (bool, string, app.TaskView, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return false, "", app.TaskView{}, app.ErrAccess
	}
	if _, err := uuid.Parse(openKey); err != nil {
		return false, "", app.TaskView{}, app.ErrTask
	}
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, "", app.TaskView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var taskID, digest string
	err = tx.QueryRow(ctx, `
		SELECT id::text, open_digest
		FROM tasks.tasks
		WHERE owner_user_id = $1::uuid AND open_key = $2::uuid`,
		access.UserID, openKey).Scan(&taskID, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", app.TaskView{}, nil
	}
	if err != nil {
		return false, "", app.TaskView{}, fmt.Errorf("tasks: lookup open key: %w", err)
	}
	view, err := viewTaskTx(ctx, tx, access.UserID, taskID)
	if err != nil {
		return false, "", app.TaskView{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", app.TaskView{}, err
	}
	return true, digest, view, nil
}

// OpenAuto opens a runner-owned task in Planning, admits or queues its first
// run, records audit events, and confirms enqueue of the first job in one
// transaction. On concurrent same-key collision, it replays or reports conflict.
func (s Store) OpenAuto(ctx context.Context, access app.Access, in app.AutoOpenInput) (app.AutoOpenResult, error) {
	callerUUID, err := uuid.Parse(access.UserID)
	if err != nil || access.Allow == "" {
		return app.AutoOpenResult{}, app.ErrAccess
	}
	if _, err := uuid.Parse(in.AgentID); err != nil {
		return app.AutoOpenResult{}, domain.ErrInput
	}
	if _, err := uuid.Parse(in.OpenKey); err != nil {
		return app.AutoOpenResult{}, domain.ErrInput
	}
	if in.Budget < 1 || in.Budget > domain.TemplateBudgetMax {
		return app.AutoOpenResult{}, domain.ErrBudget
	}
	if s.Enqueuer == nil || (in.ProposalID != "" && s.DismissProposal == nil) {
		return app.AutoOpenResult{}, app.ErrRunnerUnavailable
	}
	next, effect, err := domain.Step("", domain.Input{Kind: domain.Open, Goal: in.Goal, To: domain.Planning})
	if err != nil {
		return app.AutoOpenResult{}, err
	}

	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return app.AutoOpenResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockOwnerAdmission(ctx, tx, callerUUID.String()); err != nil {
		return app.AutoOpenResult{}, err
	}
	if err := requireLiveAccessTx(ctx, tx, callerUUID.String(), "task:create", "task:edit"); err != nil {
		return app.AutoOpenResult{}, err
	}

	pref := in.PlanApproval
	if pref == "" {
		pref = domain.PlanApprovalRisky
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO tasks.tasks (
			owner_user_id, visibility, goal, status, allow, budget,
			runner_owned, agent_id, open_key, open_digest, plan_approval
		)
		VALUES ($1::uuid, 'private', $2, $3, $4, $5, true, $6::uuid, $7::uuid, $8, $9)
		RETURNING id::text`,
		access.UserID, effect.Goal, string(next), access.Allow, in.Budget,
		in.AgentID, in.OpenKey, in.OpenDigest, string(pref)).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == "tasks_open_key_idx" {
		_ = tx.Rollback(ctx)
		found, digest, view, lookupErr := s.LookupOpenKey(ctx, access, in.OpenKey)
		if lookupErr != nil {
			return app.AutoOpenResult{}, lookupErr
		}
		if !found {
			return app.AutoOpenResult{}, app.ErrRunnerUnavailable
		}
		if digest != in.OpenDigest {
			return app.AutoOpenResult{}, app.ErrIdempotencyConflict
		}
		return app.AutoOpenResult{Task: view, Replayed: true}, nil
	}
	if isAccessRefusal(err) {
		return app.AutoOpenResult{}, app.ErrAccess
	}
	if err != nil {
		return app.AutoOpenResult{}, fmt.Errorf("tasks: open auto: %w", err)
	}
	if err := insertTaskEvent(ctx, tx, id, effect, "person"); err != nil {
		return app.AutoOpenResult{}, err
	}
	if in.ProposalID != "" {
		dismissed, err := s.DismissProposal(ctx, tx, access.UserID, in.ProposalID)
		if err != nil {
			return app.AutoOpenResult{}, err
		}
		if !dismissed {
			return app.AutoOpenResult{}, app.ErrProposalGone
		}
	}
	run, err := admitNewRunTx(ctx, tx, callerUUID.String(), id)
	if err != nil {
		return app.AutoOpenResult{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.TaskCreate,
		Outcome:  audit.Success,
		TargetID: id,
		Changes: audit.Changes{
			Fields: []string{"runner_owned", "agent_id"},
			Values: map[string]audit.Change{
				"runner_owned": {To: true},
				"agent_id":     {To: in.AgentID},
			},
		},
	}); err != nil {
		return app.AutoOpenResult{}, err
	}
	if run.State == domain.RunAdmitted {
		if err := enqueueTaskRunConfirmedTx(ctx, tx, s.Enqueuer, id); err != nil {
			return app.AutoOpenResult{}, err
		}
	}
	view, err := viewTaskTx(ctx, tx, access.UserID, id)
	if err != nil {
		return app.AutoOpenResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.AutoOpenResult{}, fmt.Errorf("tasks: commit open auto: %w", err)
	}
	return app.AutoOpenResult{Task: view, Replayed: false}, nil
}

// End ends a queued or admitted run.
func (s Store) End(ctx context.Context, access app.Access, runID string) (app.Run, error) {
	callerUUID, err := uuid.Parse(access.UserID)
	if err != nil || access.Allow == "" {
		return app.Run{}, app.ErrAccess
	}
	runUUID, err := uuid.Parse(runID)
	if err != nil {
		return app.Run{}, app.ErrRun
	}

	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return app.Run{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var taskRaw, ownerRaw string
	var runnerOwned bool
	err = tx.QueryRow(ctx, `
		SELECT run.task_id::text, task.owner_user_id::text, task.runner_owned
		FROM tasks.runs AS run
		JOIN tasks.tasks AS task ON task.id = run.task_id
		WHERE run.id = $1::uuid`, runUUID.String()).Scan(&taskRaw, &ownerRaw, &runnerOwned)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Run{}, app.ErrGone
	}
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: authorize end: %w", err)
	}
	taskUUID, err := uuid.Parse(taskRaw)
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: parse end task: %w", err)
	}
	ownerUUID, err := uuid.Parse(ownerRaw)
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: parse end owner: %w", err)
	}
	// Check runner ownership before FOR UPDATE so runs_update does not hide the row as ErrGone.
	if runnerOwned {
		if ownerUUID != callerUUID {
			return app.Run{}, app.ErrAccess
		}
		return app.Run{}, app.ErrRunnerOwned
	}

	var lockedOwnerRaw string
	var lockedRunnerOwned bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned
		FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, taskUUID.String()).Scan(&lockedOwnerRaw, &lockedRunnerOwned)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Run{}, app.ErrGone
	}
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: lock end task: %w", err)
	}
	lockedOwnerUUID, err := uuid.Parse(lockedOwnerRaw)
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: parse locked end owner: %w", err)
	}
	if lockedOwnerUUID != ownerUUID || lockedRunnerOwned != runnerOwned || (lockedRunnerOwned && lockedOwnerUUID != callerUUID) {
		return app.Run{}, app.ErrAccess
	}

	run, err := lockRun(ctx, tx, runUUID.String())
	if err != nil {
		return app.Run{}, err
	}
	runTaskUUID, err := uuid.Parse(run.TaskID)
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: parse locked run task: %w", err)
	}
	if runTaskUUID != taskUUID {
		return app.Run{}, app.ErrGone
	}
	next, err := domain.RunStep(run.State, domain.RunInput{Kind: domain.RunEnd})
	if err != nil {
		return app.Run{}, err
	}
	if next != run.State {
		if err := insertRunEvent(ctx, tx, run.ID, run.State, next, domain.RunEnd); err != nil {
			return app.Run{}, err
		}
		if err := updateRunState(ctx, tx, run.ID, next); err != nil {
			return app.Run{}, err
		}
		run.State = next
	}
	if err := tx.Commit(ctx); err != nil {
		return app.Run{}, err
	}
	return run, nil
}

// Queued lists this person's queued runs oldest first.
func (s Store) Queued(ctx context.Context, access app.Access) ([]string, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return nil, app.ErrAccess
	}
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockOwnerAdmission(ctx, tx, access.UserID); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT run.id::text
		FROM tasks.runs AS run
		JOIN tasks.tasks AS task ON task.id = run.task_id
		WHERE task.owner_user_id = $1::uuid
		  AND run.state = 'queued'
		ORDER BY run.created_at, run.id`, access.UserID)
	if err != nil {
		return nil, fmt.Errorf("tasks: queued: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("tasks: queued: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: queued: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s Store) begin(ctx context.Context, access app.Access) (pgx.Tx, error) {
	// Status writes need Read Committed: tasks.run_slot_check and cap_run refuse any other level.
	return s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

func (s Store) beginRunner(ctx context.Context, access app.Access) (pgx.Tx, error) {
	return s.beginRunnerWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

func (s Store) beginRunnerWith(ctx context.Context, access app.Access, opts pgx.TxOptions) (pgx.Tx, error) {
	if s.Runner == nil {
		return nil, fmt.Errorf("tasks: no runner database")
	}
	tx, err := s.Runner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', $3, true),
		       set_config('upmo.shared_view', $4, true),
		       set_config('upmo.shared_edit', $5, true)`,
		accessArgs(access)...)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func (s Store) beginWith(ctx context.Context, access app.Access, opts pgx.TxOptions) (pgx.Tx, error) {
	if s.Pool == nil {
		return nil, fmt.Errorf("tasks: no database")
	}
	tx, err := s.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', $3, true),
		       set_config('upmo.shared_view', $4, true),
		       set_config('upmo.shared_edit', $5, true)`,
		accessArgs(access)...)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// accessArgs are the begin settings. An empty team or share list is "{}".
func accessArgs(access app.Access) []any {
	return []any{access.UserID, access.Allow, arrayOr(access.Teams), arrayOr(access.SharedView), arrayOr(access.SharedEdit)}
}

func arrayOr(literal string) string {
	if literal == "" {
		return "{}"
	}
	return literal
}

func isCapError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "P0001" && pgErr.Message == "tasks: cap"
}

// isAccessRefusal reports a write row security refused because the caller's
// allow list lacks what the row needs.
func isAccessRefusal(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

func insertRunWithEvent(ctx context.Context, tx pgx.Tx, taskID string, state domain.RunState) (app.Run, error) {
	run := app.Run{TaskID: taskID, State: state}
	err := tx.QueryRow(ctx, `
		INSERT INTO tasks.runs (task_id, state)
		VALUES ($1::uuid, $2)
		RETURNING id::text`, taskID, string(state)).Scan(&run.ID)
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: run: %w", err)
	}
	if err := insertRunEvent(ctx, tx, run.ID, "", state, domain.RunAdmit); err != nil {
		return app.Run{}, err
	}
	return run, nil
}

func insertRun(ctx context.Context, tx pgx.Tx, ownerID, taskID string) (app.Run, error) {
	active, err := countAdmittedRuns(ctx, tx, ownerID)
	if err != nil {
		return app.Run{}, err
	}
	next, err := domain.RunStep("", domain.RunInput{
		Kind: domain.RunAdmit,
		Room: domain.Room(active),
	})
	if err != nil {
		return app.Run{}, err
	}
	if next == domain.RunAdmitted {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return app.Run{}, fmt.Errorf("tasks: admit savepoint: %w", err)
		}
		run, err := insertRunWithEvent(ctx, sp, taskID, domain.RunAdmitted)
		if err == nil {
			if err := sp.Commit(ctx); err != nil {
				return app.Run{}, fmt.Errorf("tasks: admit savepoint release: %w", err)
			}
			return run, nil
		}
		if !isCapError(err) {
			_ = sp.Rollback(ctx)
			return app.Run{}, err
		}
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return app.Run{}, fmt.Errorf("tasks: admit savepoint rollback: %w", rbErr)
		}
		next = domain.RunQueued
	}
	return insertRunWithEvent(ctx, tx, taskID, next)
}

func admitRunLocked(ctx context.Context, tx pgx.Tx, ownerID string, taskUUID, runUUID uuid.UUID) (app.Run, domain.RunState, error) {
	run, err := lockRun(ctx, tx, runUUID.String())
	if err != nil {
		return app.Run{}, "", err
	}
	runTaskUUID, err := uuid.Parse(run.TaskID)
	if err != nil {
		return app.Run{}, "", fmt.Errorf("tasks: parse run task: %w", err)
	}
	if runTaskUUID != taskUUID {
		return app.Run{}, "", app.ErrGone
	}
	if run.State == domain.RunAdmitted {
		return run, run.State, nil
	}

	active, err := countAdmittedRuns(ctx, tx, ownerID)
	if err != nil {
		return app.Run{}, "", err
	}
	next, err := domain.RunStep(run.State, domain.RunInput{
		Kind: domain.RunAdmit,
		Room: domain.Room(active),
	})
	if err != nil {
		return app.Run{}, "", err
	}
	if next == run.State {
		return run, run.State, nil
	}

	sp, err := tx.Begin(ctx)
	if err != nil {
		return app.Run{}, "", fmt.Errorf("tasks: admit savepoint: %w", err)
	}
	if err := insertRunEvent(ctx, sp, run.ID, run.State, next, domain.RunAdmit); err != nil {
		_ = sp.Rollback(ctx)
		return app.Run{}, "", err
	}
	err = updateRunState(ctx, sp, run.ID, next)
	if err == nil {
		if err := sp.Commit(ctx); err != nil {
			return app.Run{}, "", fmt.Errorf("tasks: admit savepoint release: %w", err)
		}
		prior := run.State
		run.State = next
		return run, prior, nil
	}
	if !isCapError(err) {
		_ = sp.Rollback(ctx)
		return app.Run{}, "", err
	}
	if rbErr := sp.Rollback(ctx); rbErr != nil {
		return app.Run{}, "", fmt.Errorf("tasks: admit savepoint rollback: %w", rbErr)
	}
	return run, run.State, nil
}

func lockRun(ctx context.Context, tx pgx.Tx, runID string) (app.Run, error) {
	var run app.Run
	var state string
	err := tx.QueryRow(ctx, `
		SELECT id::text, task_id::text, state
		FROM tasks.runs
		WHERE id = $1::uuid
		FOR UPDATE`, runID).Scan(&run.ID, &run.TaskID, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Run{}, app.ErrGone
	}
	if err != nil {
		return app.Run{}, fmt.Errorf("tasks: lock run: %w", err)
	}
	run.State = domain.RunState(state)
	return run, nil
}

func countAdmittedRuns(ctx context.Context, tx pgx.Tx, userID string) (int, error) {
	var active int
	err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM tasks.runs AS run
		JOIN tasks.tasks AS task ON task.id = run.task_id
		WHERE task.owner_user_id = $1::uuid
		  AND run.state = 'admitted'`, userID).Scan(&active)
	if err != nil {
		return 0, fmt.Errorf("tasks: count admitted: %w", err)
	}
	return active, nil
}

func insertRunEvent(
	ctx context.Context,
	tx pgx.Tx,
	runID string,
	from, to domain.RunState,
	input domain.RunKind,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
		SELECT $1::uuid,
		       COALESCE((SELECT MAX(seq) FROM tasks.run_events WHERE run_id = $1::uuid), 0) + 1,
		       $2, $3, $4`,
		runID, string(from), string(to), string(input))
	if err != nil {
		return fmt.Errorf("tasks: run event: %w", err)
	}
	return nil
}

func updateRunState(ctx context.Context, tx pgx.Tx, runID string, state domain.RunState) error {
	tag, err := tx.Exec(ctx, `
		UPDATE tasks.runs
		SET state = $2
		WHERE id = $1::uuid`, runID, string(state))
	if err != nil {
		return fmt.Errorf("tasks: run state: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return nil
}

func insertOpen(ctx context.Context, tx pgx.Tx, userID, allow string, input domain.Input) (app.Task, error) {
	next, effect, err := domain.Step("", input)
	if err != nil {
		return app.Task{}, err
	}
	// The one write of tasks.repo: every open path stores only a clean, clonable repo.
	if _, cerr := runtime.CloneURL(input.Repo); input.Repo != strings.TrimSpace(input.Repo) || cerr != nil {
		return app.Task{}, fmt.Errorf("%w: repo is not a valid repository", domain.ErrInput)
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, budget, repo)
		VALUES ($1::uuid, 'private', $2, $3, $4, $5, $6)
		RETURNING id::text`, userID, effect.Goal, string(next), allow, budgetOrDefault(0), input.Repo).Scan(&id)
	if err != nil {
		if isAccessRefusal(err) {
			return app.Task{}, app.ErrAccess
		}
		return app.Task{}, fmt.Errorf("tasks: open: %w", err)
	}
	if err := insertTaskEvent(ctx, tx, id, effect, "person"); err != nil {
		return app.Task{}, err
	}
	return app.Task{ID: id, Status: next, Goal: effect.Goal}, nil
}

// budgetOrDefault is the amountless root budget. A positive amount is kept.
func budgetOrDefault(amount int64) int64 {
	if amount == 0 {
		return domain.DefaultBudget
	}
	return amount
}

func stepLocked(ctx context.Context, tx pgx.Tx, callerID, actor, taskID string, input domain.Input, fence bool) (app.Task, domain.Effect, error) {
	return stepLockedAs(ctx, tx, callerID, actor, taskID, input, fence, false)
}

// stepLockedAs is stepLocked; decided is true only inside a locked decision:
// the approval decision, the one place a question decision may pass the
// runner-owned refusal, and the finding accept that wakes a review_limit hold.
func stepLockedAs(ctx context.Context, tx pgx.Tx, callerID, actor, taskID string, input domain.Input, fence, decided bool) (app.Task, domain.Effect, error) {
	if !validTaskActor(actor) {
		return app.Task{}, domain.Effect{}, fmt.Errorf("tasks: invalid task event actor %q", actor)
	}
	var ownerID, status, goal string
	var passes, paused, runnerOwned bool
	err := tx.QueryRow(ctx, `
		SELECT owner_user_id::text, status, goal, passes, paused, runner_owned
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&ownerID, &status, &goal, &passes, &paused, &runnerOwned)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Task{}, domain.Effect{}, app.ErrGone
	}
	if err != nil {
		return app.Task{}, domain.Effect{}, fmt.Errorf("tasks: lock: %w", err)
	}
	if runnerOwned && input.Kind == domain.Resume && ownerID != callerID {
		return app.Task{}, domain.Effect{}, app.ErrAccess
	}
	decision := input.Kind == domain.Approve || input.Kind == domain.Deny
	planDecision := decision && input.Reason == domain.ReasonPlan
	// Only the locked approval decision passes a question or a review hold.
	exempt := planDecision || (decided && (input.Kind == domain.Accept || (decision && (input.Reason == domain.ReasonQuestion || isCheckHold(input.Reason)))))
	if runnerOwned && isManualRunnerRefused(input.Kind) && !exempt {
		return app.Task{}, domain.Effect{}, app.ErrRunnerOwned
	}
	if input.Kind == domain.Resume {
		var pending bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM tasks.approvals
				WHERE task_id = $1::uuid AND state = 'pending'
			)`, taskID).Scan(&pending); err != nil {
			return app.Task{}, domain.Effect{}, fmt.Errorf("tasks: pending approval: %w", err)
		}
		if pending {
			return app.Task{}, domain.Effect{}, domain.ErrPending
		}
	}
	if paused && (input.Kind == domain.Advance || input.Kind == domain.Plan) {
		return app.Task{}, domain.Effect{}, domain.ErrExhausted
	}
	if input.Kind == domain.Pass && !passes {
		return app.Task{}, domain.Effect{}, domain.ErrEvidence
	}
	var turnBody string
	if input.Kind == domain.Advance && domain.Status(status) == domain.Working {
		var ended bool
		turnBody, ended = domain.EndTurn(input.Turn)
		if !ended {
			return app.Task{}, domain.Effect{}, domain.ErrTurn
		}
		if turnBody != "" {
			_, effect, err := domain.Step(domain.Working, domain.Input{Kind: domain.Chat, Body: turnBody})
			if err != nil {
				return app.Task{}, domain.Effect{}, err
			}
			turnBody = effect.Body
		}
	}
	next, effect, err := domain.Step(domain.Status(status), input)
	if err != nil {
		return app.Task{}, domain.Effect{}, err
	}
	if effect.Kind == domain.Chat {
		chatID, err := insertChatEvent(ctx, tx, taskID, effect.Body)
		if err != nil {
			return app.Task{}, domain.Effect{}, err
		}
		return app.Task{ID: taskID, Status: next, Goal: goal, ChatID: chatID}, effect, nil
	}
	if turnBody != "" {
		if _, err := insertChatEvent(ctx, tx, taskID, turnBody); err != nil {
			return app.Task{}, domain.Effect{}, err
		}
	}
	if err := insertTaskEvent(ctx, tx, taskID, effect, actor); err != nil {
		return app.Task{}, domain.Effect{}, err
	}
	statusSQL := `
		UPDATE tasks.tasks
		SET status = $2, updated_at = now()
		WHERE id = $1::uuid`
	statusArgs := []any{taskID, string(next)}
	if effect.Cause != "" {
		statusSQL = `
		UPDATE tasks.tasks
		SET status = $2, cause = $3, updated_at = now()
		WHERE id = $1::uuid`
		statusArgs = append(statusArgs, effect.Cause)
	}
	tag, err := tx.Exec(ctx, statusSQL, statusArgs...)
	if err != nil {
		return app.Task{}, domain.Effect{}, fmt.Errorf("tasks: status: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.Task{}, domain.Effect{}, app.ErrGone
	}
	if isSlotFreeStatus(next) {
		if err := releaseRunsTx(ctx, tx, taskID, fence); err != nil {
			return app.Task{}, domain.Effect{}, err
		}
	}
	if next == domain.Done || next == domain.Failed {
		// The task ended, so an approval it waits for can never be decided.
		// Close it here, in the same transaction as the step that ended it.
		if _, err := tx.Exec(ctx, `
			UPDATE tasks.approvals
			SET state = 'closed', decided_at = now()
			WHERE task_id = $1::uuid AND state = 'pending'`, taskID); err != nil {
			return app.Task{}, domain.Effect{}, fmt.Errorf("tasks: close approval: %w", err)
		}
	}
	return app.Task{ID: taskID, Status: next, Goal: goal}, effect, nil
}

func validTaskActor(actor string) bool {
	switch actor {
	case "person", "planner", "worker", "verifier", "core":
		return true
	default:
		return false
	}
}

func isManualRunnerRefused(kind domain.Kind) bool {
	switch kind {
	case domain.Advance, domain.Plan, domain.Chat, domain.Pass, domain.Rework, domain.Approve, domain.Deny, domain.Accept:
		return true
	default:
		return false
	}
}

// recordTransition seals the event of one transition: one action per
// transition the step took, with the status edge as its safe value. The
// event shares the transition's transaction, so a rolled-back step leaves no
// event behind.
func recordTransition(ctx context.Context, tx pgx.Tx, taskID string, task app.Task, effect domain.Effect) error {
	event := audit.Event{Outcome: audit.Success}
	if taskID == "" {
		event.Action = audit.TaskCreate
		event.TargetID = task.ID
		return audit.Record(ctx, tx, event)
	}
	event.TargetID = taskID
	switch effect.Kind {
	case domain.Chat:
		event.Action = audit.TaskChat
		event.TargetType = "line"
		event.TargetID = task.ChatID
	default:
		event.Action = audit.TaskUpdate
		if effect.Kind == domain.Fail || effect.Kind == domain.Pass {
			event.Action = audit.TaskStatusChange
		}
		event.Changes = audit.Changes{
			Fields: []string{"status"},
			Values: map[string]audit.Change{"status": {From: string(effect.From), To: string(effect.To)}},
		}
	}
	return audit.Record(ctx, tx, event)
}

func insertTaskEvent(ctx context.Context, tx pgx.Tx, taskID string, effect domain.Effect, actor string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		SELECT $1::uuid,
		       COALESCE((SELECT MAX(seq) FROM tasks.task_events WHERE task_id = $1::uuid), 0) + 1,
		       $2, $3, $4, $5`,
		taskID, string(effect.From), string(effect.To), string(effect.Kind), actor)
	if err != nil {
		if isAccessRefusal(err) {
			// The event policy needs task:edit, which an open with task:create alone lacks.
			return app.ErrAccess
		}
		return fmt.Errorf("tasks: event: %w", err)
	}
	return nil
}

func insertChatEvent(ctx context.Context, tx pgx.Tx, taskID, body string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO tasks.chat_events (task_id, seq, body)
		SELECT $1::uuid,
		       COALESCE((SELECT MAX(seq) FROM tasks.chat_events WHERE task_id = $1::uuid), 0) + 1,
		       $2
		RETURNING id::text`,
		taskID, body).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("tasks: chat: %w", err)
	}
	return id, nil
}

// insertParentLine stores body on child taskID as a line from its parent.
// Only upmo_runner may set from_parent; tasks.parent_line refuses a task
// with no parent.
func insertParentLine(ctx context.Context, tx pgx.Tx, taskID, body string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks.chat_events (task_id, seq, body, from_parent)
		SELECT $1::uuid,
		       COALESCE((SELECT MAX(seq) FROM tasks.chat_events WHERE task_id = $1::uuid), 0) + 1,
		       $2, true`,
		taskID, body); err != nil {
		return fmt.Errorf("tasks: parent line: %w", err)
	}
	return nil
}

// SaveTemplate creates or updates a template under row security.
func (s Store) SaveTemplate(ctx context.Context, access app.Access, id string, template domain.Template) (string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if id == "" {
		var newID string
		err = tx.QueryRow(ctx, `
			INSERT INTO tasks.templates (owner_user_id, goal, agent_id, budget)
			VALUES ($1::uuid, $2, $3::uuid, $4)
			RETURNING id`,
			access.UserID, template.Goal, template.AgentID, template.Budget).Scan(&newID)
		if isAccessRefusal(err) {
			return "", app.ErrAccess
		}
		if err != nil {
			return "", fmt.Errorf("tasks: insert template: %w", err)
		}
		for i, title := range template.Outline {
			if _, err := tx.Exec(ctx, `
				INSERT INTO tasks.template_steps (template_id, seq, title)
				VALUES ($1::uuid, $2, $3)`,
				newID, i+1, title); err != nil {
				return "", fmt.Errorf("tasks: insert template step: %w", err)
			}
		}
		for i, target := range template.Deliveries {
			if _, err := tx.Exec(ctx, `
				INSERT INTO tasks.template_deliveries (template_id, seq, target)
				VALUES ($1::uuid, $2, $3)`,
				newID, i+1, target); err != nil {
				return "", fmt.Errorf("tasks: insert template delivery: %w", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return "", err
		}
		return newID, nil
	}

	var existingID string
	err = tx.QueryRow(ctx, `
		SELECT id
		FROM tasks.templates
		WHERE id = $1::uuid
		FOR UPDATE`, id).Scan(&existingID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("tasks: lock template: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE tasks.templates
		SET goal = $2, agent_id = $3::uuid, budget = $4, updated_at = now()
		WHERE id = $1::uuid`,
		id, template.Goal, template.AgentID, template.Budget)
	if err != nil {
		return "", fmt.Errorf("tasks: update template: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return "", app.ErrGone
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM tasks.template_steps
		WHERE template_id = $1::uuid`, id); err != nil {
		return "", fmt.Errorf("tasks: delete template steps: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM tasks.template_deliveries
		WHERE template_id = $1::uuid`, id); err != nil {
		return "", fmt.Errorf("tasks: delete template deliveries: %w", err)
	}

	for i, title := range template.Outline {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.template_steps (template_id, seq, title)
			VALUES ($1::uuid, $2, $3)`,
			id, i+1, title); err != nil {
			return "", fmt.Errorf("tasks: insert template step: %w", err)
		}
	}
	for i, target := range template.Deliveries {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.template_deliveries (template_id, seq, target)
			VALUES ($1::uuid, $2, $3)`,
			id, i+1, target); err != nil {
			return "", fmt.Errorf("tasks: insert template delivery: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// OpenTemplate fetches a template by id under row security.
func (s Store) OpenTemplate(ctx context.Context, access app.Access, id string) (domain.Template, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return domain.Template{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var goal, agentID string
	var budget int64
	err = tx.QueryRow(ctx, `
		SELECT goal, agent_id::text, budget
		FROM tasks.templates
		WHERE id = $1::uuid`, id).Scan(&goal, &agentID, &budget)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Template{}, app.ErrGone
	}
	if err != nil {
		return domain.Template{}, fmt.Errorf("tasks: open template: %w", err)
	}

	stepRows, err := tx.Query(ctx, `
		SELECT title
		FROM tasks.template_steps
		WHERE template_id = $1::uuid
		ORDER BY seq ASC`, id)
	if err != nil {
		return domain.Template{}, fmt.Errorf("tasks: open template steps: %w", err)
	}
	defer stepRows.Close()

	outline := make([]string, 0)
	for stepRows.Next() {
		var title string
		if err := stepRows.Scan(&title); err != nil {
			return domain.Template{}, fmt.Errorf("tasks: scan template step: %w", err)
		}
		outline = append(outline, title)
	}
	if err := stepRows.Err(); err != nil {
		return domain.Template{}, fmt.Errorf("tasks: step rows: %w", err)
	}

	deliveryRows, err := tx.Query(ctx, `
		SELECT target
		FROM tasks.template_deliveries
		WHERE template_id = $1::uuid
		ORDER BY seq ASC`, id)
	if err != nil {
		return domain.Template{}, fmt.Errorf("tasks: open template deliveries: %w", err)
	}
	defer deliveryRows.Close()

	deliveries := make([]string, 0)
	for deliveryRows.Next() {
		var target string
		if err := deliveryRows.Scan(&target); err != nil {
			return domain.Template{}, fmt.Errorf("tasks: scan template delivery: %w", err)
		}
		deliveries = append(deliveries, target)
	}
	if err := deliveryRows.Err(); err != nil {
		return domain.Template{}, fmt.Errorf("tasks: delivery rows: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.Template{}, err
	}

	return domain.Template{
		Goal:       goal,
		AgentID:    agentID,
		Outline:    outline,
		Deliveries: deliveries,
		Budget:     budget,
	}, nil
}

// RemoveTemplate deletes a template by id under row security.
func (s Store) RemoveTemplate(ctx context.Context, access app.Access, id string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		DELETE FROM tasks.templates
		WHERE id = $1::uuid`, id)
	if err != nil {
		return fmt.Errorf("tasks: remove template: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return tx.Commit(ctx)
}
