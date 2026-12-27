package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Find returns the stored id, goal and status of one task this person can see
// under row security. It runs one query.
func (s Store) Find(ctx context.Context, access app.Access, taskID string) (app.Task, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.Task{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var task app.Task
	var status string
	err = tx.QueryRow(ctx, `
		SELECT id::text, goal, status
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&task.ID, &task.Goal, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Task{}, app.ErrGone
	}
	if err != nil {
		return app.Task{}, fmt.Errorf("tasks: find: %w", err)
	}
	task.Status = domain.Status(status)
	if err := tx.Commit(ctx); err != nil {
		return app.Task{}, err
	}
	return task, nil
}

// View returns one task this person can see under row security, with its
// events, subtasks and result. One snapshot for every read, so the status
// always matches the events, as in Tail.
func (s Store) View(ctx context.Context, access app.Access, taskID string) (app.TaskView, error) {
	tx, err := s.beginWith(ctx, access, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return app.TaskView{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	view, err := viewTaskTx(ctx, tx, access.UserID, taskID)
	if err != nil {
		return app.TaskView{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.TaskView{}, err
	}
	return view, nil
}

func viewTaskTx(ctx context.Context, tx pgx.Tx, viewerUserID, taskID string) (app.TaskView, error) {
	var view app.TaskView
	var status, runState, pauseReason string
	var raw, planRaw []byte
	err := tx.QueryRow(ctx, `
		SELECT task.id::text, task.goal, task.status, task.budget, task.spent, task.updated_at, task.cause, task.result,
		       task.runner_owned, COALESCE(task.agent_id::text, ''),
		       CASE WHEN task.awaiting THEN 'awaiting' ELSE COALESCE((
		         SELECT run.state
		         FROM tasks.runs AS run
		         WHERE run.task_id = task.id
		         ORDER BY run.created_at DESC, run.id DESC
		         LIMIT 1
		       ), '') END,
		       task.owner_user_id = $2::uuid,
		       COALESCE(identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id) IS TRUE, false),
		       COALESCE(task.pause_reason, ''), task.plan, task.plan_digest,
		       COALESCE(tasks.waiting_reason(task.id), '')
		FROM tasks.tasks AS task
		WHERE task.id = $1::uuid`, taskID, viewerUserID).Scan(
		&view.ID, &view.Title, &status, &view.BudgetMicroUSD, &view.SpentMicroUSD, &view.UpdatedAt, &view.Detail, &raw,
		&view.RunnerOwned, &view.AgentID, &runState, &view.CanControl, &view.CanEdit, &pauseReason, &planRaw, &view.PlanDigest,
		&view.WaitingReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskView{}, app.ErrGone
	}
	if err != nil {
		return app.TaskView{}, fmt.Errorf("tasks: view: %w", err)
	}
	view.RunState = domain.RunState(runState)
	view.PauseReason = domain.PauseReason(pauseReason)
	view.Result = domain.ResultText(raw)
	if planRaw != nil {
		view.Plan = &domain.TaskPlan{}
		if err := json.Unmarshal(planRaw, view.Plan); err != nil {
			return app.TaskView{}, fmt.Errorf("tasks: view plan: %w", err)
		}
	}
	if view.Checks, err = loadLatestChecks(ctx, tx, taskID); err != nil {
		return app.TaskView{}, err
	}
	// A row counts only for the current criterion and result, as the runner reads them.
	var inputs map[int]string
	var result domain.Result
	if view.Plan != nil && view.Result != "" && json.Unmarshal(raw, &result) == nil {
		if inputs, err = resultInputs(*view.Plan, result); err != nil {
			return app.TaskView{}, fmt.Errorf("tasks: view inputs: %w", err)
		}
	}
	for i, check := range view.Checks {
		crit, ok := criterionAt(view.Plan, check.Unit, check.Criterion)
		view.Checks[i].Stale = !ok || inputs == nil || check.Digest != domain.CheckDigest(crit, inputs[check.Unit])
	}
	if view.Findings, err = loadFindings(ctx, tx, taskID, true); err != nil {
		return app.TaskView{}, err
	}

	events, last, err := readEvents(ctx, tx, taskID)
	if err != nil {
		return app.TaskView{}, err
	}
	view.Events = events
	view.Subtasks, err = readSubtasks(ctx, tx, taskID)
	if err != nil {
		return app.TaskView{}, err
	}
	if err := fill(&view.TaskSummary, status, last); err != nil {
		return app.TaskView{}, err
	}
	return view, nil
}

// List returns the tasks this person can see under row security.
func (s Store) List(ctx context.Context, access app.Access) ([]app.TaskSummary, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT task.id::text, task.goal, task.status, task.budget, task.spent, task.updated_at,
		       COALESCE((
		         SELECT event.to_status
		         FROM tasks.task_events AS event
		         WHERE event.task_id = task.id
		           AND event.to_status IN ('Preparing', 'Planning', 'Working', 'Verifying')
		         ORDER BY event.seq DESC
		         LIMIT 1
		       ), ''),
		       task.runner_owned, COALESCE(task.agent_id::text, ''),
		       CASE WHEN task.awaiting THEN 'awaiting' ELSE COALESCE((
		         SELECT run.state
		         FROM tasks.runs AS run
		         WHERE run.task_id = task.id
		         ORDER BY run.created_at DESC, run.id DESC
		         LIMIT 1
		       ), '') END,
		       task.owner_user_id = $1::uuid,
		       COALESCE(identity.may('edit', task.object_type, task.owner_user_id, task.visibility, task.visibility_team_id, task.id) IS TRUE, false),
		       COALESCE(task.pause_reason, '')
		FROM tasks.tasks AS task
		ORDER BY task.updated_at DESC, task.id DESC`, access.UserID)
	if err != nil {
		return nil, fmt.Errorf("tasks: list: %w", err)
	}
	defer rows.Close()

	out := []app.TaskSummary{}
	for rows.Next() {
		var task app.TaskSummary
		var status, last, runState, pauseReason string
		if err := rows.Scan(&task.ID, &task.Title, &status, &task.BudgetMicroUSD, &task.SpentMicroUSD, &task.UpdatedAt, &last,
			&task.RunnerOwned, &task.AgentID, &runState, &task.CanControl, &task.CanEdit, &pauseReason); err != nil {
			return nil, fmt.Errorf("tasks: list: %w", err)
		}
		task.RunState = domain.RunState(runState)
		task.PauseReason = domain.PauseReason(pauseReason)
		if err := fill(&task, status, domain.Status(last)); err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: list: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// fill sets the status a person sees and the phase from the stored status and
// the last phase the task's events reached.
func fill(task *app.TaskSummary, status string, last domain.Status) error {
	task.State = domain.Status(status)
	shown, err := domain.Show(task.State)
	if err != nil {
		return fmt.Errorf("tasks: status %q: %w", status, err)
	}
	task.Status = shown
	task.Phase = domain.PhaseOf(task.State, last)
	task.UpdatedAt = task.UpdatedAt.UTC()
	return nil
}

// entry is one row of an event table, before they are merged. typ is the
// Event type of a text row (a chat line, a saved turn, the live text) and ""
// for a transition.
type entry struct {
	id         string
	at         time.Time
	input      string
	to         string
	body       string
	typ        string
	fromParent bool
}

// turnTextSQL reads the text of a task's saved agent turns: assistant rows
// with text only, never a nudge, a tool result or tool arguments.
const turnTextSQL = `
	SELECT id::text, created_at, body
	FROM tasks.turns
	WHERE task_id = $1::uuid AND role = 'assistant' AND body <> ''`

// readText appends the rows of query, each id, at and body, as text entries
// of type typ.
func readText(ctx context.Context, tx pgx.Tx, entries []entry, typ, query string, args ...any) ([]entry, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("tasks: %s entries: %w", typ, err)
	}
	defer rows.Close()
	for rows.Next() {
		e := entry{typ: typ}
		if err := rows.Scan(&e.id, &e.at, &e.body); err != nil {
			return nil, fmt.Errorf("tasks: %s entries: %w", typ, err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: %s entries: %w", typ, err)
	}
	return entries, nil
}

// readEvents returns a task's transition events and chat lines in time order,
// and the last phase its transitions reached. Seq orders rows within a table;
// it cannot order rows across the two, so a tie in time falls to the id, which
// is time ordered and was made in the order the rows were written.
func readEvents(ctx context.Context, tx pgx.Tx, taskID string) ([]app.Event, domain.Status, error) {
	var entries []entry
	rows, err := tx.Query(ctx, `
		SELECT id::text, at, input, to_status
		FROM tasks.task_events
		WHERE task_id = $1::uuid
		ORDER BY seq`, taskID)
	if err != nil {
		return nil, "", fmt.Errorf("tasks: events: %w", err)
	}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.at, &e.input, &e.to); err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("tasks: events: %w", err)
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("tasks: events: %w", err)
	}

	rows, err = tx.Query(ctx, `
		SELECT id::text, at, body, from_parent
		FROM tasks.chat_events
		WHERE task_id = $1::uuid
		ORDER BY seq`, taskID)
	if err != nil {
		return nil, "", fmt.Errorf("tasks: chat events: %w", err)
	}
	for rows.Next() {
		e := entry{typ: app.MessageType}
		if err := rows.Scan(&e.id, &e.at, &e.body, &e.fromParent); err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("tasks: chat events: %w", err)
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("tasks: chat events: %w", err)
	}
	if entries, err = readText(ctx, tx, entries, app.TurnType, turnTextSQL, taskID); err != nil {
		return nil, "", err
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].at.Equal(entries[j].at) {
			return entries[i].at.Before(entries[j].at)
		}
		return entries[i].id < entries[j].id
	})
	return shape(entries, "")
}

// shape maps entries, already in order, to events. phase is the last phase
// the task's transitions reached before the first entry, and "" for none. It
// returns the events and the phase after the last entry.
func shape(entries []entry, phase domain.Status) ([]app.Event, domain.Status, error) {
	events := make([]app.Event, 0, len(entries))
	for _, e := range entries {
		event := app.Event{ID: e.id, Time: e.at.UTC()}
		if e.typ != "" {
			event.Type = e.typ
			event.Message = e.body
			event.FromParent = e.fromParent
			event.Phase = domain.PhaseOf("", phase)
		} else {
			message, ok := domain.EventMessage(domain.Kind(e.input), domain.Status(e.to))
			if !ok {
				return nil, "", fmt.Errorf("tasks: event %s: %w", e.id, domain.ErrInput)
			}
			phase = domain.PhaseOf(domain.Status(e.to), phase)
			event.Type = domain.EventType(domain.Kind(e.input))
			event.Message = message
			event.Phase = phase
		}
		events = append(events, event)
	}
	return events, phase, nil
}

// readSubtasks returns the direct children of a task that this person can see.
func readSubtasks(ctx context.Context, tx pgx.Tx, taskID string) ([]app.SubtaskView, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text, goal, status
		FROM tasks.tasks
		WHERE parent_id = $1::uuid
		ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("tasks: subtasks: %w", err)
	}
	defer rows.Close()

	out := []app.SubtaskView{}
	for rows.Next() {
		var sub app.SubtaskView
		var status string
		if err := rows.Scan(&sub.ID, &sub.Title, &status); err != nil {
			return nil, fmt.Errorf("tasks: subtasks: %w", err)
		}
		shown, err := domain.Show(domain.Status(status))
		if err != nil {
			return nil, fmt.Errorf("tasks: status %q: %w", status, err)
		}
		sub.Status = shown
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: subtasks: %w", err)
	}
	return out, nil
}
