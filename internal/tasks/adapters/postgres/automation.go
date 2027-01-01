package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

var webhookNames = []string{"task:create", "task:view", "task:edit", "automation:view", "automation:edit"}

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

	ownerID, err := uuid.Parse(access.UserID)
	if err != nil {
		return "", false, app.ErrAccess
	}
	if err := lockOwnerAdmission(ctx, tx, ownerID.String()); err != nil {
		return "", false, err
	}
	if in.Webhook {
		var live bool
		err := tx.QueryRow(ctx, `SELECT identity.lock_live_access($1::text[])`, webhookNames).Scan(&live)
		if isAccessRefusal(err) || (err == nil && !live) {
			return "", false, app.ErrAccess
		}
		if err != nil {
			return "", false, fmt.Errorf("tasks: lock live access: %w", err)
		}
	}
	var mode, kind string
	err = tx.QueryRow(ctx, `
		SELECT mode, kind
		FROM tasks.automations
		WHERE id = $1::uuid AND owner_user_id = $2::uuid
		FOR UPDATE`, in.AutomationID, access.UserID).Scan(&mode, &kind)
	// A runner fire completes a scheduler claim. An edit, a switch-off, a
	// reassign or a delete that ended the claim since the scheduler read it
	// leaves the runner nothing to open, whatever else changed.
	claimEnded := domain.NotOpened{Outcome: domain.OutcomeSkipped, Reason: domain.ReasonDisabled}
	if errors.Is(err, pgx.ErrNoRows) {
		if in.Runner {
			return "", false, claimEnded
		}
		return "", false, app.ErrGone
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: lock automation: %w", err)
	}
	var existing *string
	var outcome, reason string
	err = tx.QueryRow(ctx, `
		SELECT task_id::text, outcome, reason
		FROM tasks.automation_fires
		WHERE automation_id = $1::uuid AND dedup_key = $2`, in.AutomationID, in.Dedup).Scan(&existing, &outcome, &reason)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, fmt.Errorf("tasks: dedup: %w", err)
	}
	fired := err == nil
	pending := in.Runner && fired && outcome == domain.OutcomePending && reason == "scheduled"
	if in.Runner && !pending {
		return "", false, claimEnded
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
	if fired && !pending {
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
	var accountAt time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&accountAt); err != nil {
		return "", false, fmt.Errorf("tasks: fire count: %w", err)
	}
	opened, err := countAutomationOpens(ctx, tx, in.AutomationID, accountAt)
	if isAccessRefusal(err) {
		return "", false, app.ErrAccess
	}
	if err != nil {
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
	if err != nil && in.NoTripOnSlot {
		return "", false, err
	}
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
	// A person's run now is the person's act, recorded beside the system's task.create.
	if in.Manual {
		if err := audit.Record(ctx, tx, audit.Event{
			Action:   audit.AutomationRun,
			Outcome:  audit.Success,
			TargetID: in.AutomationID,
			Changes:  audit.Changes{Fields: []string{"task_id"}, Values: map[string]audit.Change{"task_id": {To: taskID}}},
		}); err != nil {
			return "", false, err
		}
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

func countAutomationOpens(ctx context.Context, tx pgx.Tx, automationID string, accountAt time.Time) (int, error) {
	var opened int
	err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM tasks.automation_opens
		WHERE automation_id = $1::uuid
		  AND opened_at > $2::timestamptz - interval '24 hours'`, automationID, accountAt).Scan(&opened)
	return opened, err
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

// Reassign gives the automation to another active person through
// tasks.reassign_automation: it switches off, loses its webhook key, its
// counters and owner_left, and a new owner gets a copy of the template and no
// fire history.
func (s Store) Reassign(ctx context.Context, access app.Access, automationID, userID string) error {
	_, err := s.ReassignAutomation(ctx, access, automationID, userID)
	return err
}

// ReassignAutomation is Reassign that returns the automation as it now is. A
// caller who is not the new owner gets metadata only.
func (s Store) ReassignAutomation(ctx context.Context, access app.Access, automationID, userID string) (app.AutomationView, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.AutomationView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var previous string
	err = tx.QueryRow(ctx, `SELECT tasks.reassign_automation($1::uuid, $2::uuid)::text`, automationID, userID).Scan(&previous)
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "tasks: inactive owner"):
			return app.AutomationView{}, app.ErrInactiveOwner
		case strings.Contains(msg, "tasks: busy"):
			return app.AutomationView{}, app.ErrBusy
		default:
			return app.AutomationView{}, automationWriteErr(err)
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.AutomationReassign,
		Outcome:  audit.Success,
		TargetID: automationID,
		Changes: audit.Changes{Fields: []string{"owner_user_id", "template_id", "mode"}, Values: map[string]audit.Change{
			"owner_user_id": {From: previous, To: userID}, "mode": {To: domain.ModeOff},
		}},
	}); err != nil {
		return app.AutomationView{}, err
	}
	view, err := ownedAutomationTx(ctx, tx, userID, automationID)
	if err != nil {
		return app.AutomationView{}, err
	}
	if view.OwnerUserID != access.UserID {
		view.Template = nil
	}
	return view, tx.Commit(ctx)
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

const automationViewSQL = `
	SELECT a.id::text, a.owner_user_id::text, a.template_id::text, a.name, a.kind, a.spec, a.time_zone,
	       a.notify, a.mode, a.reason, a.failures, t.goal, t.agent_id::text, t.budget
	FROM tasks.automations AS a
	LEFT JOIN tasks.templates AS t ON t.id = a.template_id`

func scanAutomationView(row pgx.Row) (app.AutomationView, error) {
	var view app.AutomationView
	var goal, agentID *string
	var budget *int64
	if err := row.Scan(&view.ID, &view.OwnerUserID, &view.TemplateID, &view.Name, &view.Kind, &view.Spec, &view.TimeZone,
		&view.Notify, &view.Mode, &view.Reason, &view.Failures, &goal, &agentID, &budget); err != nil {
		return app.AutomationView{}, err
	}
	// Row security hides another person's template, so a manager reads metadata only.
	if goal != nil && agentID != nil && budget != nil {
		view.Template = &domain.Template{Goal: *goal, AgentID: *agentID, Budget: *budget, Outline: []string{}, Deliveries: []string{}}
	}
	return view, nil
}

// fillTemplateLists reads the outline and deliveries of every visible template.
func fillTemplateLists(ctx context.Context, tx pgx.Tx, views []app.AutomationView) error {
	ids := []string{}
	for _, view := range views {
		if view.Template != nil {
			ids = append(ids, view.TemplateID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	lists := map[string]*[2][]string{}
	for i, query := range []string{
		`SELECT template_id::text, title FROM tasks.template_steps WHERE template_id = ANY($1::uuid[]) ORDER BY template_id, seq`,
		`SELECT template_id::text, target FROM tasks.template_deliveries WHERE template_id = ANY($1::uuid[]) ORDER BY template_id, seq`,
	} {
		rows, err := tx.Query(ctx, query, ids)
		if err != nil {
			return fmt.Errorf("tasks: template lists: %w", err)
		}
		for rows.Next() {
			var id, item string
			if err := rows.Scan(&id, &item); err != nil {
				rows.Close()
				return fmt.Errorf("tasks: template lists: %w", err)
			}
			if lists[id] == nil {
				lists[id] = &[2][]string{{}, {}}
			}
			lists[id][i] = append(lists[id][i], item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("tasks: template lists: %w", err)
		}
	}
	for i := range views {
		if views[i].Template == nil {
			continue
		}
		if list := lists[views[i].TemplateID]; list != nil {
			views[i].Template.Outline = append([]string{}, list[0]...)
			views[i].Template.Deliveries = append([]string{}, list[1]...)
		}
	}
	return nil
}

func ownAutomationTx(ctx context.Context, tx pgx.Tx, access app.Access, id string) (app.AutomationView, error) {
	return ownedAutomationTx(ctx, tx, access.UserID, id)
}

func ownedAutomationTx(ctx context.Context, tx pgx.Tx, ownerID, id string) (app.AutomationView, error) {
	view, err := scanAutomationView(tx.QueryRow(ctx, automationViewSQL+`
		WHERE a.id = $1::uuid AND a.owner_user_id = $2::uuid`, id, ownerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AutomationView{}, app.ErrGone
	}
	if err != nil {
		return app.AutomationView{}, fmt.Errorf("tasks: read automation: %w", err)
	}
	views := []app.AutomationView{view}
	if err := fillTemplateLists(ctx, tx, views); err != nil {
		return app.AutomationView{}, err
	}
	return views[0], nil
}

// ListAutomations returns what row security shows: the caller's own
// automations, or every automation to a members:manage holder, whose view of
// another person's row carries no template.
func (s Store) ListAutomations(ctx context.Context, access app.Access) ([]app.AutomationView, error) {
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, automationViewSQL+` ORDER BY a.id`)
	if err != nil {
		return nil, fmt.Errorf("tasks: list automations: %w", err)
	}
	views := []app.AutomationView{}
	for rows.Next() {
		view, err := scanAutomationView(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("tasks: list automations: %w", err)
		}
		if view.OwnerUserID != access.UserID {
			view.Template = nil
		}
		views = append(views, view)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: list automations: %w", err)
	}
	if err := fillTemplateLists(ctx, tx, views); err != nil {
		return nil, err
	}
	return views, tx.Commit(ctx)
}

// GetAutomation returns one of the caller's own automations.
func (s Store) GetAutomation(ctx context.Context, access app.Access, id string) (app.AutomationView, error) {
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return app.AutomationView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	view, err := ownAutomationTx(ctx, tx, access, id)
	if err != nil {
		return app.AutomationView{}, err
	}
	return view, tx.Commit(ctx)
}

// CreateAutomation stores an automation that starts off. Without a template
// id it writes the template, its steps and its deliveries in the same
// transaction, so a refused automation leaves no template behind. A template
// id must name the caller's own template.
func (s Store) CreateAutomation(ctx context.Context, access app.Access, in app.CreateAutomationInput) (app.AutomationView, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.AutomationView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	templateID := in.TemplateID
	if templateID == "" {
		if templateID, err = insertTemplateTx(ctx, tx, access.UserID, in.Template); err != nil {
			return app.AutomationView{}, err
		}
	} else {
		var one int
		err = tx.QueryRow(ctx, `SELECT 1 FROM tasks.templates WHERE id = $1::uuid AND owner_user_id = $2::uuid`, templateID, access.UserID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return app.AutomationView{}, app.ErrGone
		}
		if err != nil {
			return app.AutomationView{}, fmt.Errorf("tasks: template: %w", err)
		}
	}
	id, err := insertAutomationTx(ctx, tx, access.UserID, templateID, in.Name, in.Kind, in.Spec, in.TimeZone, in.Notify)
	if err != nil {
		return app.AutomationView{}, err
	}
	return s.finishCreate(ctx, tx, access, id, in.Kind, in.Notify, templateID)
}

// DuplicateAutomation copies one of the caller's own automations, with a copy
// of its template, steps and deliveries, into a new automation that starts
// off with no key, no failures and no reason. Repeatable Read gives every read
// one snapshot, so an edit that commits in between cannot split the copy.
func (s Store) DuplicateAutomation(ctx context.Context, access app.Access, id string) (app.AutomationView, error) {
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return app.AutomationView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	source, err := ownAutomationTx(ctx, tx, access, id)
	if err != nil {
		return app.AutomationView{}, err
	}
	if source.Template == nil {
		return app.AutomationView{}, app.ErrGone
	}
	templateID, err := insertTemplateTx(ctx, tx, access.UserID, *source.Template)
	if err != nil {
		return app.AutomationView{}, err
	}
	newID, err := insertAutomationTx(ctx, tx, access.UserID, templateID, source.Name, source.Kind, source.Spec, source.TimeZone, source.Notify)
	if err != nil {
		return app.AutomationView{}, err
	}
	return s.finishCreate(ctx, tx, access, newID, source.Kind, source.Notify, templateID)
}

func (s Store) finishCreate(ctx context.Context, tx pgx.Tx, access app.Access, id, kind, notify, templateID string) (app.AutomationView, error) {
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.AutomationCreate,
		Outcome:  audit.Success,
		TargetID: id,
		Changes: audit.Changes{Fields: []string{"name", "kind", "spec", "time_zone", "notify", "template_id", "mode"}, Values: map[string]audit.Change{
			"kind": {To: kind}, "notify": {To: notify}, "mode": {To: domain.ModeOff}, "template_id": {To: templateID},
		}},
	}); err != nil {
		return app.AutomationView{}, err
	}
	view, err := ownAutomationTx(ctx, tx, access, id)
	if err != nil {
		return app.AutomationView{}, err
	}
	return view, tx.Commit(ctx)
}

func insertTemplateTx(ctx context.Context, tx pgx.Tx, owner string, template domain.Template) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO tasks.templates (owner_user_id, goal, agent_id, budget)
		VALUES ($1::uuid, $2, $3::uuid, $4)
		RETURNING id::text`, owner, template.Goal, template.AgentID, template.Budget).Scan(&id)
	if isAccessRefusal(err) {
		return "", app.ErrAccess
	}
	if err != nil {
		return "", fmt.Errorf("tasks: insert template: %w", err)
	}
	if err := insertTemplateListsTx(ctx, tx, id, template); err != nil {
		return "", err
	}
	return id, nil
}

func insertTemplateListsTx(ctx context.Context, tx pgx.Tx, id string, template domain.Template) error {
	for i, title := range template.Outline {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.template_steps (template_id, seq, title) VALUES ($1::uuid, $2, $3)`, id, i+1, title); isAccessRefusal(err) {
			return app.ErrAccess
		} else if err != nil {
			return fmt.Errorf("tasks: insert template step: %w", err)
		}
	}
	for i, target := range template.Deliveries {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.template_deliveries (template_id, seq, target) VALUES ($1::uuid, $2, $3)`, id, i+1, target); isAccessRefusal(err) {
			return app.ErrAccess
		} else if err != nil {
			return fmt.Errorf("tasks: insert template delivery: %w", err)
		}
	}
	return nil
}

func insertAutomationTx(ctx context.Context, tx pgx.Tx, owner, templateID, name, kind, spec, zone, notify string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, notify)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7)
		RETURNING id::text`, owner, templateID, name, kind, spec, zone, notify).Scan(&id)
	if err != nil {
		return "", automationWriteErr(err)
	}
	return id, nil
}

// UpdateAutomation edits one of the caller's own automations and its
// template. It locks the template first and then every automation on it, the
// order tasks.reassign_automation takes, and refuses a budget raise while any
// of them is on unless stepUp, asked under those locks. Changing the schedule ends the pending
// claims of the scheduler.
func (s Store) UpdateAutomation(ctx context.Context, access app.Access, id string, in app.UpdateAutomationInput, stepUp app.StepUp) (app.AutomationView, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.AutomationView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var templateID string
	err = tx.QueryRow(ctx, `SELECT template_id::text FROM tasks.automations WHERE id = $1::uuid AND owner_user_id = $2::uuid`, id, access.UserID).Scan(&templateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AutomationView{}, app.ErrGone
	}
	if err != nil {
		return app.AutomationView{}, fmt.Errorf("tasks: read automation: %w", err)
	}
	var saved domain.Template
	err = tx.QueryRow(ctx, `SELECT goal, agent_id::text, budget FROM tasks.templates WHERE id = $1::uuid FOR UPDATE`, templateID).Scan(&saved.Goal, &saved.AgentID, &saved.Budget)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AutomationView{}, app.ErrGone
	}
	if err != nil {
		return app.AutomationView{}, fmt.Errorf("tasks: lock template: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, mode
		FROM tasks.automations
		WHERE template_id = $1::uuid AND owner_user_id = $2::uuid
		ORDER BY id
		FOR UPDATE`, templateID, access.UserID)
	if err != nil {
		return app.AutomationView{}, fmt.Errorf("tasks: lock automations: %w", err)
	}
	found, anyOn := false, false
	for rows.Next() {
		var rowID, mode string
		if err := rows.Scan(&rowID, &mode); err != nil {
			rows.Close()
			return app.AutomationView{}, fmt.Errorf("tasks: lock automations: %w", err)
		}
		found = found || rowID == id
		anyOn = anyOn || mode == domain.ModeOn
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return app.AutomationView{}, fmt.Errorf("tasks: lock automations: %w", err)
	}
	// A reassign that won the template lock moved the automation to another owner.
	if !found {
		return app.AutomationView{}, app.ErrGone
	}
	current, err := ownAutomationTx(ctx, tx, access, id)
	if err != nil {
		return app.AutomationView{}, err
	}
	if current.Template == nil {
		return app.AutomationView{}, app.ErrGone
	}
	saved.Outline, saved.Deliveries = current.Template.Outline, current.Template.Deliveries

	next := current
	changed := []string{}
	set := func(field string, to *string, at *string) {
		if to != nil && *to != *at {
			*at = *to
			changed = append(changed, field)
		}
	}
	set("name", in.Name, &next.Name)
	set("kind", in.Kind, &next.Kind)
	set("spec", in.Spec, &next.Spec)
	set("time_zone", in.TimeZone, &next.TimeZone)
	set("notify", in.Notify, &next.Notify)
	rescheduled := next.Kind != current.Kind || next.Spec != current.Spec || next.TimeZone != current.TimeZone
	if rescheduled {
		if next.Spec, err = domain.TriggerHTTP(next.Kind, next.Spec, next.TimeZone); err != nil {
			return app.AutomationView{}, err
		}
	}

	template := saved
	templateChanged := false
	if in.Goal != nil {
		template.Goal = *in.Goal
	}
	if in.AgentID != nil {
		template.AgentID = *in.AgentID
	}
	if in.Budget != nil {
		template.Budget = *in.Budget
	}
	if in.Outline != nil {
		template.Outline = *in.Outline
	}
	if in.Deliveries != nil {
		template.Deliveries = *in.Deliveries
	}
	if in.Goal != nil || in.AgentID != nil || in.Budget != nil || in.Outline != nil || in.Deliveries != nil {
		if template, _, err = domain.Normalize(template); err != nil {
			return app.AutomationView{}, err
		}
		for field, differs := range map[string]bool{
			"goal": template.Goal != saved.Goal, "agent_id": template.AgentID != saved.AgentID, "budget": template.Budget != saved.Budget,
			"outline": !slices.Equal(template.Outline, saved.Outline), "deliveries": !slices.Equal(template.Deliveries, saved.Deliveries),
		} {
			if differs {
				changed = append(changed, field)
				templateChanged = true
			}
		}
	}
	if template.Budget > saved.Budget && anyOn && (stepUp == nil || !stepUp()) {
		return app.AutomationView{}, app.ErrStepUp
	}
	if templateChanged {
		if _, err := tx.Exec(ctx, `UPDATE tasks.templates SET goal = $2, agent_id = $3::uuid, budget = $4, updated_at = now() WHERE id = $1::uuid`,
			templateID, template.Goal, template.AgentID, template.Budget); isAccessRefusal(err) {
			return app.AutomationView{}, app.ErrAccess
		} else if err != nil {
			return app.AutomationView{}, fmt.Errorf("tasks: update template: %w", err)
		}
		if !slices.Equal(template.Outline, saved.Outline) || !slices.Equal(template.Deliveries, saved.Deliveries) {
			for _, stmt := range []string{`DELETE FROM tasks.template_steps WHERE template_id = $1::uuid`, `DELETE FROM tasks.template_deliveries WHERE template_id = $1::uuid`} {
				if _, err := tx.Exec(ctx, stmt, templateID); isAccessRefusal(err) {
					return app.AutomationView{}, app.ErrAccess
				} else if err != nil {
					return app.AutomationView{}, fmt.Errorf("tasks: replace template lists: %w", err)
				}
			}
			if err := insertTemplateListsTx(ctx, tx, templateID, template); err != nil {
				return app.AutomationView{}, err
			}
		}
	}
	if next != current {
		if _, err := tx.Exec(ctx, `
			UPDATE tasks.automations
			SET name = $2, kind = $3, spec = $4, time_zone = $5, notify = $6
			WHERE id = $1::uuid`, id, next.Name, next.Kind, next.Spec, next.TimeZone, next.Notify); err != nil {
			return app.AutomationView{}, automationWriteErr(err)
		}
	}
	if rescheduled {
		if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, $2)`, id, domain.ReasonRescheduled); err != nil {
			return app.AutomationView{}, automationWriteErr(err)
		}
	}
	if len(changed) == 0 {
		audit.NoChange(ctx)
	} else {
		slices.Sort(changed)
		values := map[string]audit.Change{}
		if slices.Contains(changed, "kind") {
			values["kind"] = audit.Change{From: current.Kind, To: next.Kind}
		}
		if slices.Contains(changed, "notify") {
			values["notify"] = audit.Change{From: current.Notify, To: next.Notify}
		}
		if slices.Contains(changed, "budget") {
			values["budget"] = audit.Change{From: saved.Budget, To: template.Budget}
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action:   audit.AutomationUpdate,
			Outcome:  audit.Success,
			TargetID: id,
			Changes:  audit.Changes{Fields: changed, Values: values},
		}); err != nil {
			return app.AutomationView{}, err
		}
	}
	view, err := ownAutomationTx(ctx, tx, access, id)
	if err != nil {
		return app.AutomationView{}, err
	}
	return view, tx.Commit(ctx)
}

// SetAutomationMode switches one of the caller's own automations on or off.
// The owner check comes first, so another person gets ErrGone before the
// step-up and the no-op. Off ends the scheduler's pending claims.
func (s Store) SetAutomationMode(ctx context.Context, access app.Access, id, mode string, stepUp app.StepUp) (app.AutomationView, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.AutomationView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var current, reason string
	err = tx.QueryRow(ctx, `
		SELECT mode, reason
		FROM tasks.automations
		WHERE id = $1::uuid AND owner_user_id = $2::uuid
		FOR UPDATE`, id, access.UserID).Scan(&current, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AutomationView{}, app.ErrGone
	}
	if err != nil {
		return app.AutomationView{}, fmt.Errorf("tasks: lock mode: %w", err)
	}
	if mode == domain.ModeOn && (stepUp == nil || !stepUp()) {
		return app.AutomationView{}, app.ErrStepUp
	}
	if current == mode {
		audit.NoChange(ctx)
		view, err := ownAutomationTx(ctx, tx, access, id)
		if err != nil {
			return app.AutomationView{}, err
		}
		return view, tx.Commit(ctx)
	}
	if mode == domain.ModeOn && reason == domain.ReasonOwnerLeft {
		return app.AutomationView{}, domain.ErrMode
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode = $2 WHERE id = $1::uuid`, id, mode); err != nil {
		return app.AutomationView{}, automationWriteErr(err)
	}
	if mode == domain.ModeOff {
		if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, $2)`, id, domain.ReasonDisabled); err != nil {
			return app.AutomationView{}, automationWriteErr(err)
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.AutomationMode,
		Outcome:  audit.Success,
		TargetID: id,
		Changes:  audit.Changes{Fields: []string{"mode"}, Values: map[string]audit.Change{"mode": {From: current, To: mode}}},
	}); err != nil {
		return app.AutomationView{}, err
	}
	view, err := ownAutomationTx(ctx, tx, access, id)
	if err != nil {
		return app.AutomationView{}, err
	}
	return view, tx.Commit(ctx)
}

// DeleteAutomation removes one of the caller's own automations; its fires
// cascade. Its tasks and its template stay. It is one DELETE with no lock
// read first, so a role that may delete but not edit still can: the select
// policy applies to the WHERE and the delete policy to the row.
func (s Store) DeleteAutomation(ctx context.Context, access app.Access, id string) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `DELETE FROM tasks.automations WHERE id = $1::uuid AND owner_user_id = $2::uuid`, id, access.UserID)
	if err != nil {
		return automationWriteErr(err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.AutomationDelete, Outcome: audit.Success, TargetID: id}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListAutomationRuns returns the newest fires of one of the caller's own
// automations, each with its task where row security shows it.
func (s Store) ListAutomationRuns(ctx context.Context, access app.Access, id string, limit int) ([]app.AutomationRun, error) {
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM tasks.automations WHERE id = $1::uuid AND owner_user_id = $2::uuid`, id, access.UserID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, app.ErrGone
	}
	if err != nil {
		return nil, fmt.Errorf("tasks: read automation: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT f.dedup_key, f.fired_at, f.outcome, f.reason, t.id::text, t.status, t.spent, t.updated_at
		FROM tasks.automation_fires AS f
		LEFT JOIN tasks.tasks AS t ON t.id = f.task_id
		WHERE f.automation_id = $1::uuid
		ORDER BY f.fired_at DESC, f.dedup_key ASC
		LIMIT $2`, id, limit)
	if err != nil {
		return nil, fmt.Errorf("tasks: automation runs: %w", err)
	}
	defer rows.Close()
	runs := []app.AutomationRun{}
	for rows.Next() {
		var run app.AutomationRun
		if err := rows.Scan(&run.DedupKey, &run.FiredAt, &run.Outcome, &run.Reason, &run.TaskID, &run.TaskStatus, &run.SpentMicroUSD, &run.TaskUpdatedAt); err != nil {
			return nil, fmt.Errorf("tasks: automation runs: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: automation runs: %w", err)
	}
	return runs, tx.Commit(ctx)
}
