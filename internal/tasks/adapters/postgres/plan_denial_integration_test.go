//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	denialPrefix = "The task owner denied the plan"
	deniedBare   = "The task owner denied the plan without a note. Submit a changed plan."
)

func deniedWith(note string) string {
	return "The task owner denied the plan and said:\n" + note + "\nSubmit a changed plan."
}

func TestPlanDenyNoteStaysPrivate(t *testing.T) {
	owner := up(t)
	appPool := pgtest.App(t, owner)
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	const marker = "MARKER-UPM-447"

	task := reach(t, store, "Plan the books", domain.Planning)
	approval, err := app.RequestApproval(ctx, store, ownerAccess, task.ID, "plan", domain.ReasonPlan, "Accept the plan")
	if err != nil {
		t.Fatal(err)
	}
	shared := "{" + task.ID + "}"
	viewer := app.Access{UserID: otherUser, Allow: "task:view", SharedView: shared}
	editor := app.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared}
	people := map[string]app.Access{"owner": ownerAccess, "viewer": viewer, "editor": editor}
	hub := app.NewStreamHub(store, nil, nil, app.StreamConfig{Replay: time.Hour, Refresh: time.Hour, Heartbeat: time.Hour})
	hub.Start(ctx)
	t.Cleanup(hub.Close)
	mux := http.NewServeMux()
	tasks.Handler{
		StepUp: func(*http.Request) bool { return true },
		Book:   store, List: store, View: store, Approvals: store, Stream: hub,
		Access: func(r *http.Request) (app.Access, bool) {
			access, ok := people[r.Header.Get("X-As")]
			return access, ok
		},
	}.Mount(mux, nil)
	view, err := app.ViewTask(ctx, store, ownerAccess, task.ID)
	if err != nil || len(view.Events) == 0 {
		t.Fatalf("view = %+v %v", view, err)
	}
	firstEvent := view.Events[0].ID
	chats := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, task.ID)

	code, body := sendBody(mux, "owner", "/api/approvals/"+approval.ID+"/deny", `{"note":"  Split step 1 `+marker+`  "}`)
	if code != http.StatusOK || strings.Contains(body, marker) {
		t.Fatalf("deny = %d %s", code, body)
	}
	if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, approval.ID); got != "Split step 1 "+marker {
		t.Fatalf("answer = %q", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, task.ID); got != chats {
		t.Fatalf("chat events = %d, want %d", got, chats)
	}

	for _, who := range []string{"owner", "editor", "viewer"} {
		for _, path := range []string{"/api/tasks/" + task.ID, "/api/approvals"} {
			code, raw := send(mux, who, http.MethodGet, path)
			if code != http.StatusOK || strings.Contains(string(raw), marker) {
				t.Fatalf("%s GET %s = %d %s", who, path, code, raw)
			}
		}
		// The stream replays every event after the first, then stays open until the deadline.
		streamCtx, cancel := context.WithTimeout(ctx, time.Second)
		req := httptest.NewRequestWithContext(streamCtx, http.MethodGet, "/api/tasks/"+task.ID+"/stream", nil)
		req.Header.Set("X-As", who)
		req.Header.Set("Last-Event-ID", firstEvent)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		cancel()
		if got := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(got, "event: line") || strings.Contains(got, marker) {
			t.Fatalf("%s stream = %d %s", who, rec.Code, got)
		}
	}

	const team = "018f3b2c-7a10-7c4a-8e11-cccccccccccc"
	for _, tc := range []struct {
		name, visibility, teamID string
		access                   app.Access
	}{
		{"share", "private", "", viewer},
		{"team", "team", team, app.Access{UserID: otherUser, Allow: "task:view", Teams: "{" + team + "}"}},
		{"everyone", "everyone", "", app.Access{UserID: otherUser, Allow: "task:view"}},
	} {
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET visibility = $2, visibility_team_id = NULLIF($3, '')::uuid WHERE id = $1::uuid`, task.ID, tc.visibility, tc.teamID); err != nil {
			t.Fatal(err)
		}
		tx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := setSessionAccessTx(ctx, tx, tc.access); err != nil {
			t.Fatal(err)
		}
		var tasksSeen, answers int
		err = tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM tasks.tasks WHERE id = $1::uuid),
			       (SELECT count(*) FROM tasks.approvals WHERE task_id = $1::uuid)`, task.ID).Scan(&tasksSeen, &answers)
		_ = tx.Rollback(ctx)
		if err != nil || tasksSeen != 1 || answers != 0 {
			t.Fatalf("%s viewer sees %d tasks and %d approvals, want 1 and 0: %v", tc.name, tasksSeen, answers, err)
		}
	}
}

// planReply is a model reply that submits a one-unit plan.
func planReply(id string) string {
	return subReply(id, "submit_plan", `{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}`)
}

// planToApproval runs turn seq of run, which submits a plan, and returns the pending plan approval.
func planToApproval(t *testing.T, owner *pgxpool.Pool, store postgres.Store, task app.Task, run app.Run, seq int, id string) string {
	t.Helper()
	subTurn(t, store, task, run, seq, planReply(id))
	return taskText(t, owner, `SELECT id::text FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending' AND reason = 'plan'`, task.ID)
}

// decidePlan decides the plan approval as the owner with note and returns the new admitted run.
func decidePlan(t *testing.T, owner *pgxpool.Pool, store *postgres.Store, task app.Task, approvalID string, kind domain.Kind, note string) app.Run {
	t.Helper()
	ctx := context.Background()
	if store.Enqueuer == nil {
		workers := river.NewWorkers()
		app.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
	}
	chats := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, task.ID)
	if _, err := store.DecideWithInput(ctx, ownerAccess, approvalID, kind, note); err != nil {
		t.Fatal(err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, task.ID); got != chats {
		t.Fatalf("chat events = %d, want %d", got, chats)
	}
	runID := taskText(t, owner, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID)
	return app.Run{ID: runID, TaskID: task.ID, State: domain.RunAdmitted}
}

// denialMessages are the user messages of history that tell of a denied plan.
func denialMessages(t *testing.T, history []agentloop.Message) []string {
	t.Helper()
	var out []string
	for _, msg := range history {
		if strings.Contains(msg.Text, denialPrefix) {
			if msg.Role != agentloop.RoleUser {
				t.Fatalf("denial message role = %s", msg.Role)
			}
			out = append(out, msg.Text)
		}
	}
	return out
}

func decisionSeen(t *testing.T, owner *pgxpool.Pool, taskID string) string {
	t.Helper()
	return taskText(t, owner, `SELECT COALESCE(decision_seen::text, '') FROM tasks.tasks WHERE id = $1::uuid`, taskID)
}

// deniedPlanTask is a runner task in Planning that asks for every plan.
func deniedPlanTask(t *testing.T) (*pgxpool.Pool, postgres.Store, app.Task, app.Run) {
	t.Helper()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET plan_approval = 'always' WHERE id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	return owner, store, task, run
}

func TestPlanDenialReachesTheAgent(t *testing.T) {
	ctx := context.Background()
	t.Run("a note reaches the next turn once, also in a later run", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		first := planToApproval(t, owner, store, task, run, 1, "plan-1")
		denied := decidePlan(t, owner, &store, task, first, domain.Deny, "  Split step 1  ")
		if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, first); got != "Split step 1" {
			t.Fatalf("answer = %q", got)
		}
		before := subHistory(t, owner, run.ID)
		second := planToApproval(t, owner, store, task, denied, 1, "plan-2")
		history := subHistory(t, owner, denied.ID)
		want := deniedWith("Split step 1")
		if got := denialMessages(t, history); len(got) != 1 || got[0] != want {
			t.Fatalf("denial messages = %q, want one %q", got, want)
		}
		if len(history) <= len(before) || history[len(before)].Text != want {
			t.Fatalf("history = %+v, want the denial right after the %d stored messages", history, len(before))
		}
		if got := decisionSeen(t, owner, task.ID); got != first {
			t.Fatalf("decision_seen = %q, want %s", got, first)
		}

		later := decidePlan(t, owner, &store, task, second, domain.Approve, "")
		subTurn(t, store, task, later, 1, subReply("done-1", "task_done", `{"summary":"done","detail":"finished"}`))
		if got := denialMessages(t, subHistory(t, owner, later.ID)); len(got) != 1 || got[0] != want {
			t.Fatalf("later run denial messages = %q, want one %q", got, want)
		}
		if got := decisionSeen(t, owner, task.ID); got != first {
			t.Fatalf("decision_seen after the later run = %q, want %s", got, first)
		}
	})

	t.Run("no note", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		first := planToApproval(t, owner, store, task, run, 1, "plan-1")
		denied := decidePlan(t, owner, &store, task, first, domain.Deny, "   ")
		if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, first); got != "" {
			t.Fatalf("answer = %q, want empty", got)
		}
		planToApproval(t, owner, store, task, denied, 1, "plan-2")
		if got := denialMessages(t, subHistory(t, owner, denied.ID)); len(got) != 1 || got[0] != deniedBare {
			t.Fatalf("denial messages = %q, want one %q", got, deniedBare)
		}
	})

	t.Run("two denials, in order", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		first := planToApproval(t, owner, store, task, run, 1, "plan-1")
		denied := decidePlan(t, owner, &store, task, first, domain.Deny, "First note")
		second := planToApproval(t, owner, store, task, denied, 1, "plan-2")
		again := decidePlan(t, owner, &store, task, second, domain.Deny, "Second note")
		planToApproval(t, owner, store, task, again, 1, "plan-3")
		if got := denialMessages(t, subHistory(t, owner, again.ID)); len(got) != 2 || got[0] != deniedWith("First note") || got[1] != deniedWith("Second note") {
			t.Fatalf("denial messages = %q", got)
		}
		if got := decisionSeen(t, owner, task.ID); got != second {
			t.Fatalf("decision_seen = %q, want %s", got, second)
		}
	})

	t.Run("failed turn delivers again", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		first := planToApproval(t, owner, store, task, run, 1, "plan-1")
		denied := decidePlan(t, owner, &store, task, first, domain.Deny, "Split step 1")
		if _, err := owner.Exec(ctx, `CREATE FUNCTION public.fail_denied_turn() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$ BEGIN RAISE EXCEPTION 'probe: denied turn'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, fmt.Sprintf(`CREATE TRIGGER fail_denied_turn BEFORE INSERT ON tasks.turns FOR EACH ROW WHEN (NEW.run_id = '%s'::uuid) EXECUTE FUNCTION public.fail_denied_turn()`, denied.ID)); err != nil {
			t.Fatal(err)
		}
		worker, closeServer := taskRunnerForReply(t, store, planReply("plan-2"))
		err := worker.RunTaskTurn(ctx, taskJob(task, denied, 1, time.Now()))
		closeServer()
		if err == nil {
			t.Fatal("turn committed through the probe")
		}
		if got := decisionSeen(t, owner, task.ID); got != "" {
			t.Fatalf("decision_seen after the failed turn = %q, want NULL", got)
		}
		if _, err := owner.Exec(ctx, `DROP TRIGGER fail_denied_turn ON tasks.turns`); err != nil {
			t.Fatal(err)
		}
		planToApproval(t, owner, store, task, denied, 1, "plan-2")
		if got := denialMessages(t, subHistory(t, owner, denied.ID)); len(got) != 1 || got[0] != deniedWith("Split step 1") {
			t.Fatalf("denial messages after the retry = %q", got)
		}
		if got := decisionSeen(t, owner, task.ID); got != first {
			t.Fatalf("decision_seen = %q, want %s", got, first)
		}
	})

	t.Run("only the runner moves the cursor", func(t *testing.T) {
		owner, store, task, _ := deniedPlanTask(t)
		cursor := `UPDATE tasks.tasks SET decision_seen = uuidv7() WHERE id = $1::uuid`
		exec := func(pool *pgxpool.Pool) error {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if err := setSessionAccessTx(ctx, tx, ownerAccess); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, cursor, task.ID); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		if err := exec(store.Pool); sqlState(err) != "42501" {
			t.Fatalf("upmo_app cursor update = %v (code %s), want 42501", err, sqlState(err))
		}
		if err := exec(store.Runner); err != nil {
			t.Fatalf("upmo_runner cursor update = %v", err)
		}
		if decisionSeen(t, owner, task.ID) == "" {
			t.Fatal("upmo_runner cursor update stored nothing")
		}
	})

	t.Run("a denial that does not fit is not saved", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		first := planToApproval(t, owner, store, task, run, 1, "plan-1")
		note := strings.Repeat("n", 4000)
		denied := decidePlan(t, owner, &store, task, first, domain.Deny, note)
		// The stored history leaves room for the turn's own messages but not for the denial.
		const maxHistoryBytes = 1048576
		stored := []agentloop.Message{{Role: agentloop.RoleUser, Text: ""}}
		raw, err := json.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		stored[0].Text = strings.Repeat("h", maxHistoryBytes-2000-len(raw))
		if raw, err = json.Marshal(stored); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.run_history SET history = $2::jsonb WHERE run_id = $1::uuid`, run.ID, raw); err != nil {
			t.Fatal(err)
		}
		worker, closeServer := taskRunnerForReply(t, store, planReply("plan-2"))
		defer closeServer()
		// No context window, so nothing trims the history before the save.
		worker.ResolveModel = func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription"}, nil
		}
		_ = worker.RunTaskTurn(ctx, taskJob(task, denied, 1, time.Now()))
		if got := decisionSeen(t, owner, task.ID); got != "" {
			t.Fatalf("decision_seen = %q, want NULL", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.run_history WHERE run_id = $1::uuid`, denied.ID); got != 0 {
			t.Fatalf("saved histories = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.turns WHERE run_id = $1::uuid`, denied.ID); got != 0 {
			t.Fatalf("turns = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending'`, task.ID); got != 0 {
			t.Fatalf("pending approvals = %d, want 0", got)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
			t.Fatalf("status = %s, want Planning", got)
		}
	})

	t.Run("a Verifying turn neither reads nor moves the cursor", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		first := planToApproval(t, owner, store, task, run, 1, "plan-1")
		denied := decidePlan(t, owner, &store, task, first, domain.Deny, "Split step 1")
		if _, err := owner.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			SELECT $1::uuid, MAX(seq) + 1, 'Planning', 'Working', 'advance', 'planner'
			FROM tasks.task_events WHERE task_id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET status = 'Working' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		prepareVerifierFixture(t, owner, store, task, true, true)
		request := scriptVerifierTurns(t, store, task, denied)("submit_verdict", verifierTestPass, 0)
		for _, msg := range request.Messages {
			if strings.Contains(msg.Text, denialPrefix) || strings.Contains(msg.Text, "Split step 1") {
				t.Fatalf("verifier got the denial: %+v", msg)
			}
		}
		if got := decisionSeen(t, owner, task.ID); got != "" {
			t.Fatalf("decision_seen after the verifier turn = %q, want NULL", got)
		}
	})
}
