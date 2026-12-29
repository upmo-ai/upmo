package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// SaveAutomation stores a trigger that starts off. The template must belong to the caller.
func (s Store) SaveAutomation(ctx context.Context, access app.Access, in domain.NewAutomation) (string, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM tasks.templates WHERE id = $1::uuid`, in.TemplateID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("tasks: template: %w", err)
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)
		RETURNING id::text`, access.UserID, in.TemplateID, in.Name, in.Kind, in.Spec, in.TimeZone).Scan(&id)
	if isAccessRefusal(err) {
		return "", app.ErrAccess
	}
	if err != nil {
		return "", automationWriteErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// FireAgent reads the template agent before the readiness gate runs.
func (s Store) FireAgent(ctx context.Context, access app.Access, automationID string, runner bool) (string, error) {
	var tx pgx.Tx
	var err error
	if runner {
		tx, err = s.beginRunnerWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	} else {
		tx, err = s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var agentID string
	err = tx.QueryRow(ctx, `SELECT agent_id::text FROM tasks.automation_template($1::uuid)`, automationID).Scan(&agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("tasks: template agent: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return agentID, nil
}

// Fire opens one runner-owned task from the template. The same dedup key returns
// the task already opened.
func (s Store) Fire(ctx context.Context, access app.Access, in app.FireInput) (string, bool, error) {
	var tx pgx.Tx
	var err error
	if in.Runner {
		tx, err = s.beginRunner(ctx, access)
	} else {
		tx, err = s.begin(ctx, access)
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockOwnerAdmission(ctx, tx, access.UserID); err != nil {
		return "", false, err
	}
	var mode, kind string
	err = tx.QueryRow(ctx, `
		SELECT mode, kind
		FROM tasks.automations
		WHERE id = $1::uuid AND owner_user_id = $2::uuid
		FOR UPDATE`, in.AutomationID, access.UserID).Scan(&mode, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, app.ErrGone
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: lock automation: %w", err)
	}
	if mode != domain.ModeOn {
		return "", false, domain.ErrMode
	}
	sourceTainted := false
	if in.SourceTask != "" {
		var same bool
		err = tx.QueryRow(ctx, `
			SELECT COALESCE(automation_id = $2::uuid, false), tainted
			FROM tasks.tasks
			WHERE id = $1::uuid`, in.SourceTask, in.AutomationID).Scan(&same, &sourceTainted)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, app.ErrGone
		}
		if err != nil {
			return "", false, fmt.Errorf("tasks: source: %w", err)
		}
		if same {
			return "", false, domain.ErrSelf
		}
	}
	var existing *string
	pending := false
	var outcome, reason string
	err = tx.QueryRow(ctx, `
		SELECT task_id::text, outcome, reason
		FROM tasks.automation_fires
		WHERE automation_id = $1::uuid AND dedup_key = $2`, in.AutomationID, in.Dedup).Scan(&existing, &outcome, &reason)
	if err == nil {
		if outcome == domain.OutcomePending && reason == "scheduled" && in.Runner {
			pending = true
		} else {
			if err := tx.Commit(ctx); err != nil {
				return "", false, err
			}
			if outcome == domain.OutcomePending {
				return "", false, app.ErrBusy
			}
			if existing == nil {
				return "", true, domain.NotOpened{Outcome: outcome, Reason: reason}
			}
			return *existing, true, nil
		}
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, fmt.Errorf("tasks: dedup: %w", err)
	}
	if pending {
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.tasks WHERE automation_id=$1::uuid AND status NOT IN ('Done','Failed') AND pause_reason IS DISTINCT FROM 'ended')`, in.AutomationID).Scan(&open); err != nil {
			return "", false, err
		}
		if open {
			return s.finishPending(ctx, tx, in.AutomationID, in.Dedup, kind, domain.OutcomeSkipped, domain.ReasonPreviousOpen)
		}
	}
	if in.Runner {
		var active bool
		var allow []string
		err = tx.QueryRow(ctx, `SELECT active, allow FROM identity.runner_access($1::uuid)`, access.UserID).Scan(&active, &allow)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, app.ErrAccess
		}
		if err != nil {
			return "", false, err
		}
		if !active || !hasPermission(strings.Join(allow, ","), "task:create") || !hasPermission(strings.Join(allow, ","), "task:edit") {
			return "", false, app.ErrAccess
		}
	} else if err := requireLiveAccessTx(ctx, tx, access.UserID, "task:create", "task:edit"); err != nil {
		return "", false, err
	}
	var opened int
	if err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM tasks.automation_fires
		WHERE automation_id = $1::uuid
		  AND outcome = 'opened'
		  AND fired_at > now() - interval '24 hours'`, in.AutomationID).Scan(&opened); err != nil {
		return "", false, fmt.Errorf("tasks: fire count: %w", err)
	}
	if opened >= domain.MaxFiresPerDay {
		var tag pgconn.CommandTag
		if pending {
			tag, err = tx.Exec(ctx, `UPDATE tasks.automation_fires SET outcome = 'refused', reason = $3 WHERE automation_id = $1::uuid AND dedup_key = $2 AND outcome = 'pending'`, in.AutomationID, in.Dedup, domain.ReasonDailyLimit)
		} else {
			tag, err = tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, $2, 'refused', $3)`, in.AutomationID, in.Dedup, domain.ReasonDailyLimit)
		}
		_ = tag
		if isAccessRefusal(err) {
			return "", false, app.ErrAccess
		}
		if err != nil {
			return "", false, fmt.Errorf("tasks: refuse fire: %w", err)
		}
		if in.Runner {
			if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode=CASE WHEN $2='once' THEN 'off' ELSE mode END, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, in.AutomationID, kind); err != nil {
				return "", false, automationWriteErr(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return "", false, domain.NotOpened{Outcome: domain.OutcomeRefused, Reason: domain.ReasonDailyLimit}
	}

	var goal, agentID string
	var budget int64
	err = tx.QueryRow(ctx, `SELECT goal, budget, agent_id::text FROM tasks.automation_template($1::uuid)`, in.AutomationID).Scan(&goal, &budget, &agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.trip(ctx, tx, in.AutomationID, pending, in.Dedup, kind, app.ErrGone)
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: template body: %w", err)
	}
	if agentID != in.AgentID {
		return "", false, app.ErrBusy
	}
	if s.Enqueuer == nil {
		return "", false, app.ErrRunnerUnavailable
	}
	if in.GateErr != nil {
		if errors.Is(in.GateErr, app.ErrAgentUnusable) {
			return s.trip(ctx, tx, in.AutomationID, pending, in.Dedup, kind, in.GateErr)
		}
		return "", false, in.GateErr
	}
	filled, err := domain.Fill(goal, in.Values)
	if err != nil {
		return s.trip(ctx, tx, in.AutomationID, pending, in.Dedup, kind, err)
	}
	next, effect, err := domain.Step("", domain.Input{Kind: domain.Open, Goal: filled, To: domain.Planning})
	if err != nil {
		return "", false, err
	}
	var taskID string
	pref := in.PlanApproval
	if pref == "" {
		pref = domain.PlanApprovalRisky
	}
	tainted := (kind != domain.KindCron && kind != domain.KindOnce) || sourceTainted
	err = tx.QueryRow(ctx, `
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, automation_id, budget, runner_owned, agent_id, plan_approval, tainted)
		VALUES ($1::uuid, 'private', $2, $3, $4, $5::uuid, $6, true, $7::uuid, $8, $9)
		RETURNING id::text`,
		access.UserID, filled, string(next), taskAllow(access.Allow), in.AutomationID, budgetOrDefault(budget), agentID, string(pref), tainted).Scan(&taskID)
	if isAccessRefusal(err) {
		return "", false, app.ErrAccess
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: open from automation: %w", err)
	}
	if err := insertTaskEvent(ctx, tx, taskID, effect, "person"); err != nil {
		return "", false, err
	}
	run, err := admitNewRunTx(ctx, tx, access.UserID, taskID)
	if err != nil {
		return "", false, err
	}
	// The automation fired, so the system opened the task on its owner's
	// behalf; the owner stays the task's owner, not the event's actor.
	if err := audit.Record(audit.WithRunner(ctx, audit.CredentialRun), tx, audit.Event{
		Action:   audit.TaskCreate,
		Outcome:  audit.Success,
		TargetID: taskID,
		Changes: audit.Changes{Fields: []string{"runner_owned", "agent_id"}, Values: map[string]audit.Change{
			"runner_owned": {To: true}, "agent_id": {To: agentID},
		}},
	}); err != nil {
		return "", false, err
	}
	if pending {
		_, err = tx.Exec(ctx, `UPDATE tasks.automation_fires SET task_id = $3::uuid, outcome = 'opened', reason = '' WHERE automation_id = $1::uuid AND dedup_key = $2 AND outcome = 'pending'`, in.AutomationID, in.Dedup, taskID)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome) VALUES ($1::uuid, $2, $3::uuid, 'opened')`, in.AutomationID, in.Dedup, taskID)
	}
	if isAccessRefusal(err) {
		return "", false, app.ErrAccess
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: fire: %w", err)
	}
	if in.Runner {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode=CASE WHEN $2='once' THEN 'off' ELSE mode END, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, in.AutomationID, kind); err != nil {
			return "", false, automationWriteErr(err)
		}
	}
	if _, err := tx.Exec(ctx, `SELECT tasks.count_automation_fire($1::uuid, false)`, in.AutomationID); err != nil {
		return "", false, automationWriteErr(err)
	}
	if run.State == domain.RunAdmitted {
		if in.Runner {
			args := app.RunJobArgs{TaskID: taskID, RunID: run.ID, Seq: 1, UserID: access.UserID}
			encoded, err := json.Marshal(args)
			if err != nil {
				return "", false, fmt.Errorf("tasks: encode scheduled runner turn: %w", err)
			}
			uniqueKey, uniqueStates, err := taskRunUnique(args)
			if err != nil {
				return "", false, fmt.Errorf("tasks: build scheduled runner uniqueness: %w", err)
			}
			tag, err := tx.Exec(ctx, `INSERT INTO platform.river_job (args, kind, max_attempts, queue, unique_key, unique_states) VALUES ($1::jsonb, $2, $3, $4, $5, $6::integer::bit(8)) ON CONFLICT (unique_key) WHERE unique_key IS NOT NULL AND unique_states IS NOT NULL AND platform.river_job_state_in_bitmask(unique_states, state) DO NOTHING`, encoded, args.Kind(), app.RunMaxAttempts, app.RunQueue, uniqueKey, uniqueStates)
			if err != nil {
				return "", false, fmt.Errorf("tasks: enqueue scheduled runner turn: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return "", false, app.ErrRunnerUnavailable
			}
			if _, err := tx.Exec(ctx, `SELECT pg_notify('platform.river_insert', '{"queue":"task_run"}')`); err != nil {
				return "", false, fmt.Errorf("tasks: notify task runner: %w", err)
			}
		} else if err := enqueueTaskRunConfirmedTx(ctx, tx, s.Enqueuer, taskID); err != nil {
			return "", false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return taskID, false, nil
}

// SetMode turns the automation on or off. On clears a breaker. On is refused after the owner leaves.
func (s Store) SetMode(ctx context.Context, access app.Access, automationID, mode string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var current, reason string
	err = tx.QueryRow(ctx, `
		SELECT mode, reason
		FROM tasks.automations
		WHERE id = $1::uuid
		FOR UPDATE`, automationID).Scan(&current, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock mode: %w", err)
	}
	if current == mode {
		return tx.Commit(ctx)
	}
	if mode == domain.ModeOn && reason == domain.ReasonOwnerLeft {
		return domain.ErrMode
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tasks.automations
		SET mode = $2
		WHERE id = $1::uuid`, automationID, mode)
	if err != nil {
		return automationWriteErr(err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrAccess
	}
	return tx.Commit(ctx)
}

// OwnerLeft disables every automation that person owns.
func (s Store) OwnerLeft(ctx context.Context, access app.Access, userID string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE tasks.automations
		SET mode = 'off', reason = 'owner_left'
		WHERE owner_user_id = $1::uuid`, userID); err != nil {
		return automationWriteErr(err)
	}
	return tx.Commit(ctx)
}

// Reassign moves the automation to another person and clears an owner-left reason. It stays off.
func (s Store) Reassign(ctx context.Context, access app.Access, automationID, userID string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var reason string
	err = tx.QueryRow(ctx, `
		SELECT reason
		FROM tasks.automations
		WHERE id = $1::uuid
		FOR UPDATE`, automationID).Scan(&reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock reassign: %w", err)
	}
	if reason == domain.ReasonOwnerLeft {
		reason = ""
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tasks.automations
		SET owner_user_id = $2::uuid, reason = $3
		WHERE id = $1::uuid`, automationID, userID, reason)
	if err != nil {
		return automationWriteErr(err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return tx.Commit(ctx)
}

func (s Store) trip(ctx context.Context, tx pgx.Tx, automationID string, pending bool, dedup, kind string, cause error) (string, bool, error) {
	if pending {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automation_fires SET outcome='skipped', reason='fire_failed' WHERE automation_id=$1::uuid AND dedup_key=$2 AND outcome='pending'`, automationID, dedup); err != nil {
			return "", false, automationWriteErr(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode=CASE WHEN $2='once' THEN 'off' ELSE mode END, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, automationID, kind); err != nil {
			return "", false, automationWriteErr(err)
		}
	}
	if _, err := tx.Exec(ctx, `SELECT tasks.count_automation_fire($1::uuid, true)`, automationID); err != nil {
		return "", false, automationWriteErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return "", false, cause
}

func (s Store) finishPending(ctx context.Context, tx pgx.Tx, automationID, dedup, kind, outcome, reason string) (string, bool, error) {
	if _, err := tx.Exec(ctx, `UPDATE tasks.automation_fires SET outcome=$3, reason=$4 WHERE automation_id=$1::uuid AND dedup_key=$2 AND outcome='pending'`, automationID, dedup, outcome, reason); err != nil {
		return "", false, automationWriteErr(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode=CASE WHEN $2='once' THEN 'off' ELSE mode END, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, automationID, kind); err != nil {
		return "", false, automationWriteErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return "", false, domain.NotOpened{Outcome: outcome, Reason: reason}
}

func automationWriteErr(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "tasks: template"):
		return app.ErrGone
	case strings.Contains(msg, "tasks: automation gone"):
		return app.ErrGone
	case strings.Contains(msg, "tasks: automation limit"):
		return domain.ErrOnLimit
	case isAccessRefusal(err):
		return app.ErrAccess
	case strings.Contains(msg, "automations_live_check"):
		return domain.ErrMode
	default:
		return fmt.Errorf("tasks: automation: %w", err)
	}
}

func taskAllow(allow string) string {
	parts := strings.Split(allow, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "task:") {
			out = append(out, part)
		}
	}
	return strings.Join(out, ",")
}

// AutomationExists reports whether id is an existing automation, via
// tasks.automation_exists on the app pool.
func AutomationExists(ctx context.Context, pool *pgxpool.Pool, id string) (bool, error) {
	if pool == nil {
		return false, fmt.Errorf("tasks: no database")
	}
	if _, err := uuid.Parse(id); err != nil {
		return false, nil
	}
	var exists bool
	err := pool.QueryRow(ctx, `SELECT tasks.automation_exists($1::uuid)`, id).Scan(&exists)
	return exists, err
}

// AutomationUses lists the goals of the automations access may see whose
// template runs one of the agents. tasks.automation_uses applies the
// automations visibility rule (managers see all, others their own) and returns
// only the goal, so an agent id says nothing to a person who cannot see an
// automation that uses it.
func (s Store) AutomationUses(ctx context.Context, access app.Access, agentIDs []string) ([]string, error) {
	if len(agentIDs) == 0 {
		return []string{}, nil
	}
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT goal
		FROM tasks.automation_uses($1::uuid[])
		ORDER BY lower(goal), id`, agentIDs)
	if err != nil {
		return nil, fmt.Errorf("tasks: automation uses: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var goal string
		if err := rows.Scan(&goal); err != nil {
			return nil, fmt.Errorf("tasks: automation uses: %w", err)
		}
		out = append(out, goal)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: automation uses: %w", err)
	}
	return out, tx.Commit(ctx)
}
