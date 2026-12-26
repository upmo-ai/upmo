package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const (
	checkViolation  = "23514"
	maxHistoryBytes = 1048576
	outputCapBytes  = 262144
)

var (
	errHistoryTooLarge = errors.New("tasks: history too large")
	errNoOutput        = errors.New("no such output")
)

// LoadHistory returns the stored runner message history for (taskID, runID).
// It requires the caller to be the task owner on the runner pool, and returns
// nil, nil when no history row exists yet for that run.
func (s Store) LoadHistory(ctx context.Context, access app.Access, taskID, runID string) ([]agentloop.Message, error) {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return nil, app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return nil, app.ErrTask
	}
	if _, err := uuid.Parse(runID); err != nil {
		return nil, app.ErrRun
	}

	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID string
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, app.ErrGone
	}
	if err != nil {
		return nil, fmt.Errorf("tasks: load history owner: %w", err)
	}
	if ownerID != access.UserID {
		return nil, app.ErrAccess
	}

	var raw []byte
	var runCreatedAt time.Time
	err = tx.QueryRow(ctx, `
		SELECT rh.history, r.created_at
		FROM tasks.runs AS r
		LEFT JOIN tasks.run_history AS rh ON rh.run_id = r.id
		WHERE r.id = $1::uuid AND r.task_id = $2::uuid`, runID, taskID).Scan(&raw, &runCreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, app.ErrGone
	}
	if err != nil {
		return nil, fmt.Errorf("tasks: load history: %w", err)
	}
	if len(raw) == 0 {
		err = tx.QueryRow(ctx, `
			SELECT rh.history
			FROM tasks.runs AS r
			JOIN tasks.run_history AS rh ON rh.run_id = r.id
			WHERE r.task_id = $1::uuid
			  AND (r.created_at, r.id) < ($2, $3::uuid)
			ORDER BY r.created_at DESC, r.id DESC
			LIMIT 1`, taskID, runCreatedAt, runID).Scan(&raw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("tasks: load prior history: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var msgs []agentloop.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil, fmt.Errorf("tasks: decode history: %w", err)
	}
	return msgs, nil
}

// AskDecision reads the newest decided ask_person question of the task as
// the owner on the runner pool: the asking call id, the state (approved or
// denied) and the answer. No decided question returns empty strings.
func (s Store) AskDecision(ctx context.Context, access app.Access, taskID string) (callID, state, answer string, err error) {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return "", "", "", app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return "", "", "", app.ErrTask
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return "", "", "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(approval.calls[1]->>'call_id', ''), approval.state, approval.answer
		FROM tasks.approvals AS approval
		WHERE approval.task_id = $1::uuid
		  AND approval.tool = 'ask_person' AND approval.reason = 'question'
		  AND approval.state IN ('approved', 'denied')
		ORDER BY approval.decided_at DESC, approval.id DESC
		LIMIT 1`, taskID).Scan(&callID, &state, &answer)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", fmt.Errorf("tasks: ask decision: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", "", err
	}
	return callID, state, answer, nil
}

// answerAsk swaps the placeholder result of the ask_person call callID for
// text. A result that is no longer the placeholder stays, so it swaps once.
func answerAsk(history []agentloop.Message, callID, text string) []agentloop.Message {
	if callID == "" {
		return history
	}
	for i := range history {
		message := &history[i]
		if message.Role == agentloop.RoleTool && message.ToolName == "ask_person" && message.ToolID == callID && message.Text == app.AskPersonPlaceholder {
			message.Text = text
		}
	}
	return history
}

// subtaskOutcome is one child of a parent as await_subtasks reports it.
type subtaskOutcome struct {
	ID, Goal, Status, Summary, Cause string
}

// readSubtasksTx reads the children of parentID in id order and counts the
// open ones (not Done or Failed). Row security limits it to the owner's.
func readSubtasksTx(ctx context.Context, tx pgx.Tx, parentID string) ([]subtaskOutcome, int, error) {
	rows, err := tx.Query(ctx, `
		SELECT child.id::text, child.goal, child.status, COALESCE(child.result->>'summary', ''), child.cause
		FROM tasks.tasks AS child
		WHERE child.parent_id = $1::uuid
		ORDER BY child.id`, parentID)
	if err != nil {
		return nil, 0, fmt.Errorf("tasks: read subtasks: %w", err)
	}
	defer rows.Close()
	var out []subtaskOutcome
	open := 0
	for rows.Next() {
		var row subtaskOutcome
		if err := rows.Scan(&row.ID, &row.Goal, &row.Status, &row.Summary, &row.Cause); err != nil {
			return nil, 0, fmt.Errorf("tasks: scan subtask: %w", err)
		}
		if row.Status != string(domain.Done) && row.Status != string(domain.Failed) {
			open++
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("tasks: read subtasks: %w", err)
	}
	return out, open, nil
}

// subtaskOutcomes is the await_subtasks result: one line per child. A Done
// summary is untrusted model text, so it is fenced. Fanout and the goal and
// summary checks bound the size.
func subtaskOutcomes(rows []subtaskOutcome) string {
	if len(rows) == 0 {
		return "no subtasks"
	}
	var b strings.Builder
	b.WriteString("subtasks:")
	for _, row := range rows {
		_, _ = fmt.Fprintf(&b, "\n- %s %q: ", row.ID, row.Goal)
		switch domain.Status(row.Status) {
		case domain.Done:
			b.WriteString("Done: " + trustfence.Wrap(trustfence.TagUntrust, "subtask-result", row.Summary))
		case domain.Failed:
			b.WriteString("Failed")
			if row.Cause != "" {
				b.WriteString(" (" + row.Cause + ")")
			}
		default:
			b.WriteString(row.Status)
		}
	}
	return b.String()
}

// answerAwait swaps the await_subtasks placeholder for text when it is the
// last message of history, the call the run stopped on. Anything else stays.
func answerAwait(history []agentloop.Message, text string) []agentloop.Message {
	if awaitPending(history) {
		history[len(history)-1].Text = text
	}
	return history
}

// awaitPending reports that history stops on the await_subtasks placeholder.
func awaitPending(history []agentloop.Message) bool {
	if len(history) == 0 {
		return false
	}
	last := history[len(history)-1]
	return last.Role == agentloop.RoleTool && last.ToolName == "await_subtasks" && last.Text == app.AwaitSubtasksPlaceholder
}

// ParentLines reads the unread parent lines of taskID as the owner on the
// runner pool, oldest first and at most domain.ParentLinesPerTurn: the
// bodies and the seq of the last one, 0 for none. It moves no cursor; the
// commit that saves the turn's history does.
func (s Store) ParentLines(ctx context.Context, access app.Access, taskID string) (lines []string, last int, err error) {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return nil, 0, app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return nil, 0, app.ErrTask
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT chat.seq, chat.body
		FROM tasks.chat_events AS chat
		JOIN tasks.tasks AS task ON task.id = chat.task_id
		WHERE chat.task_id = $1::uuid AND chat.from_parent AND chat.seq > task.parent_seen
		ORDER BY chat.seq
		LIMIT $2`, taskID, domain.ParentLinesPerTurn)
	if err != nil {
		return nil, 0, fmt.Errorf("tasks: parent lines: %w", err)
	}
	for rows.Next() {
		var body string
		if err := rows.Scan(&last, &body); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("tasks: parent line: %w", err)
		}
		lines = append(lines, body)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("tasks: parent lines: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	return lines, last, nil
}

// DecisionNotes reads the plan denials and the check hold retries with a note
// of taskID after its decision cursor as the owner on the runner pool, in
// decision order: one message each and the id of the last, "" for none. It
// moves no cursor; the commit that saves the turn's history does.
func (s Store) DecisionNotes(ctx context.Context, access app.Access, taskID string) (messages []string, last string, err error) {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return nil, "", app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return nil, "", app.ErrTask
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT approval.id::text, approval.reason, approval.answer
		FROM tasks.approvals AS approval
		JOIN tasks.tasks AS task ON task.id = approval.task_id
		WHERE approval.task_id = $1::uuid
		  AND ((approval.reason = 'plan' AND approval.state = 'denied')
		    OR (approval.reason IN ('stalled', 'failing', 'review_limit', 'unknown') AND approval.state = 'approved' AND approval.answer <> ''))
		  AND (task.decision_seen IS NULL OR approval.id > task.decision_seen)
		ORDER BY approval.id`, taskID)
	if err != nil {
		return nil, "", fmt.Errorf("tasks: decision notes: %w", err)
	}
	for rows.Next() {
		var reason, note string
		if err := rows.Scan(&last, &reason, &note); err != nil {
			rows.Close()
			return nil, "", fmt.Errorf("tasks: decision note: %w", err)
		}
		if reason == domain.ReasonPlan {
			messages = append(messages, planDenialMessage(note))
		} else {
			messages = append(messages, "The task owner asked you to try again and said:\n"+note)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("tasks: decision notes: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", err
	}
	return messages, last, nil
}

func planDenialMessage(note string) string {
	if note == "" {
		return "The task owner denied the plan without a note. Submit a changed plan."
	}
	return "The task owner denied the plan and said:\n" + note + "\nSubmit a changed plan."
}

// parentMessage is the user message that gives a child its parent lines,
// each fenced as untrusted text.
func parentMessage(lines []string) string {
	var b strings.Builder
	b.WriteString("Messages from your parent task, oldest first:")
	for _, line := range lines {
		b.WriteString("\n" + trustfence.Wrap(trustfence.TagUntrust, "parent-message", line))
	}
	return b.String()
}

// SubtaskOutcomes reads the await_subtasks result of taskID as the owner on
// the runner pool.
func (s Store) SubtaskOutcomes(ctx context.Context, access app.Access, taskID string) (string, error) {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return "", app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return "", app.ErrTask
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, _, err := readSubtasksTx(ctx, tx, taskID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return subtaskOutcomes(rows), nil
}

// WakeParents runs tasks.wake_parents as the owner on the runner pool and
// returns the woken parents. Each gets one queued run unless it is paused.
func (s Store) WakeParents(ctx context.Context, access app.Access) ([]string, error) {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return nil, app.ErrAccess
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT id::text FROM tasks.wake_parents() AS id`)
	if err != nil {
		return nil, fmt.Errorf("tasks: wake parents: %w", err)
	}
	var woken []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("tasks: scan woken parent: %w", err)
		}
		woken = append(woken, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: wake parents: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("tasks: wake parents: %w", err)
	}
	return woken, nil
}

// SaveHistoryTx replaces the stored runner message history for (taskID, runID)
// inside the caller's runner transaction, fenced by a live claim token.
func (s Store) SaveHistoryTx(ctx context.Context, tx pgx.Tx, taskID, runID, token string, history []agentloop.Message) error {
	if _, err := uuid.Parse(taskID); err != nil {
		return app.ErrTask
	}
	if _, err := uuid.Parse(runID); err != nil {
		return app.ErrRun
	}
	if _, err := uuid.Parse(token); err != nil {
		return app.ErrFenced
	}
	if history == nil {
		history = []agentloop.Message{}
	}
	raw, err := json.Marshal(history)
	if err != nil || len(raw) > maxHistoryBytes {
		return errHistoryTooLarge
	}

	var ownerID, callerID, claimToken string
	var leaseLive bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text,
		       COALESCE(current_setting('upmo.user_id', true), ''),
		       COALESCE(claim_token::text, ''),
		       COALESCE(lease_until >= now(), false)
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&ownerID, &callerID, &claimToken, &leaseLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock history save: %w", err)
	}
	if ownerID != callerID {
		return app.ErrAccess
	}
	if claimToken == "" || claimToken != token || !leaseLive {
		return app.ErrFenced
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO tasks.run_history (run_id, history)
		SELECT r.id, $3::jsonb
		FROM tasks.runs AS r
		WHERE r.id = $1::uuid AND r.task_id = $2::uuid
		ON CONFLICT (run_id) DO UPDATE
		SET history = EXCLUDED.history,
		    updated_at = now()`, runID, taskID, raw)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == checkViolation && pgErr.ConstraintName == "run_history_size_check" {
			return errHistoryTooLarge
		}
		return fmt.Errorf("tasks: save history: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return nil
}

type taskOutputs struct {
	store         Store
	taskID, runID string
	access        func() (app.Access, error)
}

// Outputs returns the agentloop.OutputStore of a run: SaveOutput and
// RetrieveOutput on tasks.findings, under the access resolved at call time.
func (s Store) Outputs(taskID, runID string, access func() (app.Access, error)) agentloop.OutputStore {
	return taskOutputs{store: s, taskID: taskID, runID: runID, access: access}
}

func requireTaskOwner(ctx context.Context, tx pgx.Tx, taskID, userID string) error {
	var ownerID string
	err := tx.QueryRow(ctx, `
		SELECT owner_user_id::text
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: output owner: %w", err)
	}
	if ownerID != userID {
		return app.ErrAccess
	}
	return nil
}

// SaveOutput stores one tool output of the run on tasks.findings, capping the
// body at outputCapBytes on a rune boundary.
func (o taskOutputs) SaveOutput(ctx context.Context, run *agentloop.RunState, title, body string, untrusted bool) (string, error) {
	if o.access == nil {
		return "", app.ErrAccess
	}
	a, err := o.access()
	if err != nil {
		return "", err
	}
	if _, err := uuid.Parse(a.UserID); err != nil {
		return "", app.ErrAccess
	}
	if _, err := uuid.Parse(o.taskID); err != nil {
		return "", app.ErrTask
	}
	if _, err := uuid.Parse(o.runID); err != nil {
		return "", app.ErrRun
	}

	tx, err := o.store.beginRunner(ctx, a)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := requireTaskOwner(ctx, tx, o.taskID, a.UserID); err != nil {
		return "", err
	}

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO tasks.findings (task_id, run_id, kind, title, body, untrusted, private_read)
		SELECT r.task_id, r.id, 'tool_output', $3, $4, $5, $6
		FROM tasks.runs AS r
		WHERE r.id = $2::uuid AND r.task_id = $1::uuid
		RETURNING id::text`,
		o.taskID, o.runID, title, capOutput(body), untrusted, run != nil && run.Exposure.PrivateRead).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", app.ErrGone
	}
	if err != nil {
		return "", fmt.Errorf("tasks: save output: %w", err)
	}
	return id, tx.Commit(ctx)
}

// RetrieveOutput reads one output or tool_output row scoped to (taskID, runID).
func (o taskOutputs) RetrieveOutput(ctx context.Context, _ *agentloop.RunState, id string) (string, bool, error) {
	if _, err := uuid.Parse(id); err != nil {
		return "", false, errNoOutput
	}
	if o.access == nil {
		return "", false, app.ErrAccess
	}
	a, err := o.access()
	if err != nil {
		return "", false, err
	}
	if _, err := uuid.Parse(a.UserID); err != nil {
		return "", false, app.ErrAccess
	}
	if _, err := uuid.Parse(o.taskID); err != nil {
		return "", false, errNoOutput
	}
	if _, err := uuid.Parse(o.runID); err != nil {
		return "", false, errNoOutput
	}

	tx, err := o.store.beginRunner(ctx, a)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := requireTaskOwner(ctx, tx, o.taskID, a.UserID); err != nil {
		return "", false, err
	}

	var body string
	var untrusted bool
	err = tx.QueryRow(ctx, `
		SELECT f.body, f.untrusted
		FROM tasks.findings AS f
		JOIN tasks.runs AS r ON r.id = f.run_id AND r.task_id = f.task_id
		WHERE f.id = $1::uuid
		  AND f.task_id = $2::uuid
		  AND f.run_id = $3::uuid
		  AND f.kind IN ('output', 'tool_output')`,
		id, o.taskID, o.runID).Scan(&body, &untrusted)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, errNoOutput
	}
	if err != nil {
		return "", false, fmt.Errorf("tasks: retrieve output: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return body, untrusted, nil
}

// capOutput cuts an output down to outputCapBytes with a marker, on a rune
// boundary.
func capOutput(body string) string {
	if len(body) <= outputCapBytes {
		return body
	}
	marker := fmt.Sprintf("\n[output truncated: %d bytes in all]", len(body))
	keep := outputCapBytes - len(marker)
	for keep > 0 && !utf8.RuneStart(body[keep]) {
		keep--
	}
	return body[:keep] + marker
}
