//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// subReply is one model reply that calls tool with args.
func subReply(id, tool, args string) string {
	return fmt.Sprintf(`{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":%q,"name":%q,"arguments":%s}]}}`, id, tool, args)
}

// subTurn runs turn seq of run with one scripted model reply.
func subTurn(t *testing.T, store postgres.Store, task taskapp.Task, run taskapp.Run, seq int, reply string) {
	t.Helper()
	worker, closeServer := taskRunnerForReply(t, store, reply)
	defer closeServer()
	if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, seq, time.Now())); err != nil {
		t.Fatalf("turn %d: %v", seq, err)
	}
}

func subInt(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func subText(t *testing.T, pool *pgxpool.Pool, query string, args ...any) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}

// subChildren are the child ids of parent with their one run, oldest first.
func subChildren(t *testing.T, owner *pgxpool.Pool, parentID string) ([]taskapp.Task, []taskapp.Run) {
	t.Helper()
	rows, err := owner.Query(context.Background(), `
		SELECT child.id::text, child.goal, run.id::text
		FROM tasks.tasks AS child
		JOIN tasks.runs AS run ON run.task_id = child.id
		WHERE child.parent_id = $1::uuid
		ORDER BY child.id, run.created_at`, parentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tasks []taskapp.Task
	var runs []taskapp.Run
	for rows.Next() {
		var task taskapp.Task
		var run taskapp.Run
		if err := rows.Scan(&task.ID, &task.Goal, &run.ID); err != nil {
			t.Fatal(err)
		}
		run.TaskID = task.ID
		tasks = append(tasks, task)
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return tasks, runs
}

// sweepJobs counts the owner's task_sweep jobs.
func sweepJobs(t *testing.T, owner *pgxpool.Pool) int64 {
	t.Helper()
	return subInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, ownerUser)
}

// runnerSpawn calls tasks.spawn_child on pool under access and, when it
// returns a child, writes the child's open event as the commit does. It
// commits only when commit is true.
func runnerSpawn(t *testing.T, pool *pgxpool.Pool, access taskapp.Access, parentID, claim, goal string, budget int64, commit bool, before ...string) (string, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setSessionAccessTx(ctx, tx, access); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range before {
		if _, err := tx.Exec(ctx, stmt, parentID); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var child string
	if err := tx.QueryRow(ctx, `SELECT tasks.spawn_child($1::uuid, $2::uuid, $3, $4)::text`, parentID, claim, goal, budget).Scan(&child); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		VALUES ($1::uuid, 1, '', 'Planning', 'open', 'core')`, child); err != nil {
		return "", err
	}
	if !commit {
		return child, nil
	}
	return child, tx.Commit(ctx)
}

func TestSpawnChildAccess(t *testing.T) {
	ctx := context.Background()
	owner, store, parent, run, agentID := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET tainted = true, agent_version = 3 WHERE id = $1::uuid`, parent.ID); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimRun(ctx, ownerAccess, parent.ID, run.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	held := subInt(t, owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, parent.ID)
	noChild := func(name string) {
		t.Helper()
		if got := subInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, parent.ID); got != 0 {
			t.Fatalf("%s: children = %d, want 0", name, got)
		}
		if got := subInt(t, owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, parent.ID); got != held {
			t.Fatalf("%s: parent held = %d, want %d", name, got, held)
		}
	}

	appTx, err := store.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionAccessTx(ctx, appTx, ownerAccess); err != nil {
		t.Fatal(err)
	}
	_, err = appTx.Exec(ctx, `SELECT tasks.spawn_child($1::uuid, $2::uuid, $3, $4)`, parent.ID, claim.Token, "Draft the summary", int64(5000))
	_ = appTx.Rollback(ctx)
	assertPgCodeMsg(t, err, "42501", "permission denied for function spawn_child")
	noChild("upmo_app")

	_, err = runnerSpawn(t, store.Runner, ownerAccess, parent.ID, uuid.NewString(), "Draft the summary", 5000, true)
	assertPgCodeMsg(t, err, "P0001", "tasks: spawn")
	noChild("stale claim")

	_, err = runnerSpawn(t, store.Runner, ownerAccess, parent.ID, claim.Token, "Draft the summary", 5000, true,
		`UPDATE tasks.tasks SET awaiting = true WHERE id = $1::uuid`)
	assertPgCodeMsg(t, err, "P0001", "tasks: spawn")
	noChild("awaiting parent")

	_, err = runnerSpawn(t, store.Runner, ownerAccess, parent.ID, claim.Token, "Draft the summary", 5000, true,
		`UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`)
	assertPgCodeMsg(t, err, "P0001", "tasks: spawn")
	noChild("paused parent")

	// A shared editor sees and may edit the parent row, so only the owner test refuses.
	sharedEditor := taskapp.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit", SharedView: "{" + parent.ID + "}", SharedEdit: "{" + parent.ID + "}"}
	_, err = runnerSpawn(t, store.Runner, sharedEditor, parent.ID, claim.Token, "Draft the summary", 5000, true)
	assertPgCodeMsg(t, err, "P0001", "tasks: spawn")
	noChild("other owner")

	for _, status := range []domain.Status{domain.Planning, domain.Verifying} {
		start := status
		if status == domain.Verifying {
			start = domain.Working
		}
		stageOwner, stageStore, stageTask, stageRun, _ := setupRunnerTask(t, domain.DefaultBudget, start)
		if status == domain.Verifying {
			prepareVerifierFixture(t, stageOwner, stageStore, stageTask, true, true)
		}
		stageClaim, err := stageStore.ClaimRun(ctx, ownerAccess, stageTask.ID, stageRun.ID, 1)
		if err != nil || stageClaim.Status != status {
			t.Fatalf("%s claim = %+v %v", status, stageClaim, err)
		}
		_, err = runnerSpawn(t, stageStore.Runner, ownerAccess, stageTask.ID, stageClaim.Token, "Draft the summary", 5000, true)
		assertPgCodeMsg(t, err, "P0001", "tasks: spawn")
		if got := subInt(t, stageOwner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, stageTask.ID); got != 0 {
			t.Fatalf("%s parent children = %d, want 0", status, got)
		}
	}

	child, err := runnerSpawn(t, store.Runner, ownerAccess, parent.ID, claim.Token, "Draft the summary", 5000, true)
	if err != nil {
		t.Fatalf("valid spawn_child = %v", err)
	}
	var gotOwner, gotAgent, gotStatus, gotApproval, gotFlow, gotAllow, parentAllow, gotGoal, gotParent string
	var gotRunner, gotTainted bool
	var gotVersion, gotBudget int64
	if err := owner.QueryRow(ctx, `
		SELECT child.owner_user_id::text, COALESCE(child.agent_id::text, ''), child.agent_version, child.runner_owned, child.status,
		       child.plan_approval, child.flow, child.allow, parent.allow, child.tainted, child.budget, child.goal, child.parent_id::text
		FROM tasks.tasks AS child JOIN tasks.tasks AS parent ON parent.id = child.parent_id
		WHERE child.id = $1::uuid`, child).Scan(
		&gotOwner, &gotAgent, &gotVersion, &gotRunner, &gotStatus, &gotApproval, &gotFlow, &gotAllow, &parentAllow, &gotTainted, &gotBudget, &gotGoal, &gotParent); err != nil {
		t.Fatal(err)
	}
	if gotOwner != ownerUser || gotAgent != agentID || gotVersion != 3 || !gotRunner || gotStatus != string(domain.Planning) ||
		gotApproval != "risky" || gotFlow != "standard" || parentAllow == "" || gotAllow != parentAllow || !gotTainted ||
		gotBudget != 5000 || gotGoal != "Draft the summary" || gotParent != parent.ID {
		t.Fatalf("child owner=%s agent=%s version=%d runner=%t status=%s approval=%s flow=%s allow=%q parent allow=%q tainted=%t budget=%d goal=%q parent=%s",
			gotOwner, gotAgent, gotVersion, gotRunner, gotStatus, gotApproval, gotFlow, gotAllow, parentAllow, gotTainted, gotBudget, gotGoal, gotParent)
	}
	if got := subText(t, owner, `
		SELECT string_agg(run.state || ':' || event.input || ':' || event.from_state || '>' || event.to_state, ',')
		FROM tasks.runs AS run JOIN tasks.run_events AS event ON event.run_id = run.id
		WHERE run.task_id = $1::uuid`, child); got != "queued:admit:>queued" {
		t.Fatalf("child runs = %q, want one queued run", got)
	}
	if got := subInt(t, owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, parent.ID); got != held+5000 {
		t.Fatalf("parent held = %d, want %d", got, held+5000)
	}
}

func TestTaskRunSpawnSubtask(t *testing.T) {
	ctx := context.Background()
	owner, store, parent, run, agentID := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`))

	children, childRuns := subChildren(t, owner, parent.ID)
	if len(children) != 1 || children[0].Goal != "Draft the summary" {
		t.Fatalf("children = %+v", children)
	}
	child := children[0].ID
	var gotOwner, gotAgent, gotStatus, gotApproval, gotFlow, gotAllow, parentAllow string
	var gotRunner, gotTainted bool
	var gotBudget int64
	if err := owner.QueryRow(ctx, `
		SELECT child.owner_user_id::text, COALESCE(child.agent_id::text, ''), child.runner_owned, child.status,
		       child.plan_approval, child.flow, child.allow, parent.allow, child.tainted, child.budget
		FROM tasks.tasks AS child JOIN tasks.tasks AS parent ON parent.id = child.parent_id
		WHERE child.id = $1::uuid`, child).Scan(&gotOwner, &gotAgent, &gotRunner, &gotStatus, &gotApproval, &gotFlow, &gotAllow, &parentAllow, &gotTainted, &gotBudget); err != nil {
		t.Fatal(err)
	}
	if gotOwner != ownerUser || gotAgent != agentID || !gotRunner || gotStatus != string(domain.Planning) || gotApproval != "risky" ||
		gotFlow != "standard" || gotAllow != parentAllow || gotTainted || gotBudget != 5000 {
		t.Fatalf("child owner=%s agent=%s runner=%t status=%s approval=%s flow=%s allow=%q/%q tainted=%t budget=%d",
			gotOwner, gotAgent, gotRunner, gotStatus, gotApproval, gotFlow, gotAllow, parentAllow, gotTainted, gotBudget)
	}
	if got := subText(t, owner, `SELECT string_agg(seq || ':' || input || ':' || to_status || ':' || actor, ',') FROM tasks.task_events WHERE task_id = $1::uuid`, child); got != "1:open:Planning:core" {
		t.Fatalf("child events = %q", got)
	}
	if got := subText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, childRuns[0].ID); got != string(domain.RunQueued) {
		t.Fatalf("child run state = %q, want queued", got)
	}

	want := "subtask " + child + " started: Draft the summary"
	var body string
	var isError bool
	if err := owner.QueryRow(ctx, `SELECT body, is_error FROM tasks.turns WHERE task_id = $1::uuid AND role = 'tool' AND tool_name = 'spawn_subtask'`, parent.ID).Scan(&body, &isError); err != nil || body != want || isError {
		t.Fatalf("turn tool result = %q error=%t %v, want %q", body, isError, err, want)
	}
	history := subHistory(t, owner, run.ID)
	last := history[len(history)-1]
	if last.Role != agentloop.RoleTool || last.ToolName != "spawn_subtask" || last.Text != want || last.IsError {
		t.Fatalf("history last = %+v, want %q", last, want)
	}
	if got := taskStatus(t, owner, parent.ID); got != string(domain.Working) {
		t.Fatalf("parent status = %s", got)
	}
	if got := subInt(t, owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, parent.ID); got != 5000 {
		t.Fatalf("parent held = %d, want 5000", got)
	}
	if got := subInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '2'`, parent.ID); got != 1 {
		t.Fatalf("parent seq 2 jobs = %d, want 1", got)
	}
	if got := sweepJobs(t, owner); got != 1 {
		t.Fatalf("task_sweep jobs = %d, want 1", got)
	}
}

func subHistory(t *testing.T, owner *pgxpool.Pool, runID string) []agentloop.Message {
	t.Helper()
	var raw []byte
	if err := owner.QueryRow(context.Background(), `SELECT history FROM tasks.run_history WHERE run_id = $1::uuid`, runID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var history []agentloop.Message
	if err := json.Unmarshal(raw, &history); err != nil {
		t.Fatal(err)
	}
	if len(history) == 0 {
		t.Fatal("empty history")
	}
	return history
}

// openRunnerTaskIn opens a second runner task in Working with an admitted
// run in the same database as setupRunnerTask.
func openRunnerTaskIn(t *testing.T, owner *pgxpool.Pool, store postgres.Store, goal string) (taskapp.Task, taskapp.Run) {
	t.Helper()
	ctx := context.Background()
	task, err := taskapp.ApplyTransition(ctx, store, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []domain.Kind{domain.Plan, domain.Advance} {
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET runner_owned=true,agent_id=$2::uuid,plan_approval='never',flow='light' WHERE id=$1::uuid`, task.ID, behaviorAgentID); err != nil {
		t.Fatal(err)
	}
	run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	return task, run
}

func TestAwaitFreesTheSlot(t *testing.T) {
	ctx := context.Background()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	other, otherRun := openRunnerTaskIn(t, owner, store, "Keep the other slot")
	if otherRun.State != domain.RunAdmitted {
		t.Fatalf("other run = %+v, want admitted", otherRun)
	}
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`))
	_, childRuns := subChildren(t, owner, parent.ID)
	if len(childRuns) != 1 {
		t.Fatalf("child runs = %+v", childRuns)
	}
	childRun := childRuns[0].ID
	if got := subText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, childRun); got != string(domain.RunQueued) {
		t.Fatalf("child run with full cap = %s, want queued", got)
	}

	subTurn(t, store, parent, run, 2, subReply("await-1", "await_subtasks", `{}`))
	if !taskBool(t, owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, parent.ID) {
		t.Fatal("parent is not awaiting")
	}
	if got := taskStatus(t, owner, parent.ID); got != string(domain.Working) {
		t.Fatalf("parent status = %s, want Working", got)
	}
	if got := subText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != string(domain.RunEnded) {
		t.Fatalf("parent run = %s, want ended", got)
	}
	if got := subInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '3'`, parent.ID); got != 0 {
		t.Fatalf("parent seq 3 jobs = %d, want 0", got)
	}
	if got := subText(t, owner, `SELECT body FROM tasks.turns WHERE task_id = $1::uuid AND role = 'tool' AND tool_name = 'await_subtasks'`, parent.ID); got != "waiting for subtasks" {
		t.Fatalf("await result = %q", got)
	}
	if taskBool(t, owner, `SELECT claim_token IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, parent.ID) {
		t.Fatal("awaiting parent kept its claim")
	}

	if _, err := taskapp.Sweep(ctx, store, ownerAccess); err != nil {
		t.Fatal(err)
	}
	if got := subText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, childRun); got != string(domain.RunAdmitted) {
		t.Fatalf("child run after sweep = %s, want admitted", got)
	}
	if got := subText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, otherRun.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("other task %s run = %s, want admitted", other.ID, got)
	}
	if _, err := store.ClaimRun(ctx, ownerAccess, parent.ID, run.ID, 3); !errors.Is(err, taskapp.ErrNotRunnable) {
		t.Fatalf("ClaimRun on the awaiting parent = %v, want ErrNotRunnable", err)
	}
}

// awaitingRig is a Working parent that spawned C1 and C2 and then awaited
// them through real runner turns.
type awaitingRig struct {
	owner    *pgxpool.Pool
	store    postgres.Store
	parent   taskapp.Task
	run      taskapp.Run
	children []taskapp.Task
	runs     []taskapp.Run
}

func newAwaitingRig(t *testing.T) awaitingRig {
	t.Helper()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`))
	subTurn(t, store, parent, run, 2, subReply("spawn-2", "spawn_subtask", `{"goal":"Check the totals","budget":5000}`))
	subTurn(t, store, parent, run, 3, subReply("await-1", "await_subtasks", `{}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 2 {
		t.Fatalf("children = %+v", children)
	}
	if !taskBool(t, owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, parent.ID) {
		t.Fatal("parent is not awaiting")
	}
	return awaitingRig{owner: owner, store: store, parent: parent, run: run, children: children, runs: runs}
}

// wake runs WakeParents as the owner and returns the woken ids.
func (r awaitingRig) wake(t *testing.T) []string {
	t.Helper()
	woken, err := r.store.WakeParents(context.Background(), ownerAccess)
	if err != nil {
		t.Fatal(err)
	}
	return woken
}

func (r awaitingRig) parentRuns(t *testing.T, state domain.RunState) int64 {
	t.Helper()
	return subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = $2`, r.parent.ID, string(state))
}

// failFirst fails C1 as the owner: a sibling is still open, so nothing wakes.
func (r awaitingRig) failFirst(t *testing.T) {
	t.Helper()
	before := sweepJobs(t, r.owner)
	if _, err := taskapp.ApplyTransition(context.Background(), r.store, ownerAccess, r.children[0].ID, domain.Input{Kind: domain.Fail}); err != nil {
		t.Fatal(err)
	}
	if got := sweepJobs(t, r.owner) - before; got != 0 {
		t.Fatalf("task_sweep jobs after the first child = %d, want 0", got)
	}
	if woken := r.wake(t); len(woken) != 0 {
		t.Fatalf("woken after the first child = %v, want none", woken)
	}
	if !taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
		t.Fatal("parent woke with a subtask open")
	}
}

func TestWakeOnLastChild(t *testing.T) {
	ctx := context.Background()
	for _, path := range []struct {
		name string
		// released is 1 when the finish also ends an admitted run, which enqueues its own sweep.
		released int64
		finish   func(t *testing.T, r awaitingRig)
	}{
		{name: "runner verdict pass", released: 1, finish: func(t *testing.T, r awaitingRig) {
			child, run := r.children[1], r.runs[1]
			if _, err := r.owner.Exec(ctx, `
				INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
				VALUES ($1::uuid, 2, 'Planning', 'Working', 'advance', 'planner')`, child.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET status = 'Working' WHERE id = $1::uuid`, child.ID); err != nil {
				t.Fatal(err)
			}
			prepareVerifierFixture(t, r.owner, r.store, child, true, true)
			if _, err := taskapp.Admit(ctx, r.store, ownerAccess, child.ID, run.ID); err != nil {
				t.Fatal(err)
			}
			scriptVerifierTurns(t, r.store, child, run)("submit_verdict", verifierTestPass, 0)
			if got := taskStatus(t, r.owner, child.ID); got != string(domain.Done) {
				t.Fatalf("child status = %s, want Done", got)
			}
		}},
		{name: "runner failure", released: 1, finish: func(t *testing.T, r awaitingRig) {
			child, run := r.children[1], r.runs[1]
			if _, err := taskapp.Admit(ctx, r.store, ownerAccess, child.ID, run.ID); err != nil {
				t.Fatal(err)
			}
			claim, err := r.store.ClaimRun(ctx, ownerAccess, child.ID, run.ID, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.store.FailRunner(ctx, ownerAccess, child.ID, claim.Token, domain.CauseStalled); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "owner fail", finish: func(t *testing.T, r awaitingRig) {
			if _, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, r.children[1].ID, domain.Input{Kind: domain.Fail}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "shared editor fail", finish: func(t *testing.T, r awaitingRig) {
			child := r.children[1].ID
			editor := taskapp.Access{UserID: otherUser, Allow: otherAccess.Allow, SharedView: "{" + child + "}", SharedEdit: "{" + child + "}"}
			if got, err := taskapp.ApplyTransition(ctx, r.store, editor, child, domain.Input{Kind: domain.Fail}); err != nil || got.Status != domain.Failed {
				t.Fatalf("editor Fail = %+v %v", got, err)
			}
		}},
		{name: "lost access", finish: func(t *testing.T, r awaitingRig) {
			if _, err := r.owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
				t.Fatal(err)
			}
			outcome, err := r.store.FailLostAccess(ctx, ownerUser, r.children[1].ID, r.runs[1].ID, "")
			if err != nil || outcome != postgres.LostFailed {
				t.Fatalf("FailLostAccess = %v %v, want LostFailed", outcome, err)
			}
			if _, err := r.owner.Exec(ctx, `UPDATE identity.users SET disabled_at = NULL WHERE id = $1::uuid`, ownerUser); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(path.name, func(t *testing.T) {
			r := newAwaitingRig(t)
			r.failFirst(t)
			before := sweepJobs(t, r.owner)
			path.finish(t, r)
			if got := taskStatus(t, r.owner, r.children[1].ID); got != string(domain.Done) && got != string(domain.Failed) {
				t.Fatalf("last child status = %s", got)
			}
			if got := sweepJobs(t, r.owner) - before; got != 1+path.released {
				t.Fatalf("task_sweep jobs after the last child = %d, want %d", got, 1+path.released)
			}
			if woken := r.wake(t); !slices.Equal(woken, []string{r.parent.ID}) {
				t.Fatalf("woken = %v, want [%s]", woken, r.parent.ID)
			}
			if taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
				t.Fatal("parent still awaiting after the wake")
			}
			if got := r.parentRuns(t, domain.RunQueued); got != 1 {
				t.Fatalf("parent queued runs = %d, want 1", got)
			}
			if woken := r.wake(t); len(woken) != 0 {
				t.Fatalf("second wake = %v, want none", woken)
			}
			if got := r.parentRuns(t, domain.RunQueued); got != 1 {
				t.Fatalf("parent queued runs after a second wake = %d, want 1", got)
			}
			if _, err := taskapp.Sweep(ctx, r.store, ownerAccess); err != nil {
				t.Fatal(err)
			}
			if got := r.parentRuns(t, domain.RunAdmitted); got != 1 {
				t.Fatalf("parent admitted runs after the sweep = %d, want 1", got)
			}
		})
	}

	t.Run("other owner is not woken", func(t *testing.T) {
		r := newAwaitingRig(t)
		second := taskapp.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit"}
		q, err := taskapp.ApplyTransition(ctx, r.store, second, "", domain.Input{Kind: domain.Open, Goal: "Another owner's parent"})
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []domain.Kind{domain.Plan, domain.Advance} {
			if _, err := taskapp.ApplyTransition(ctx, r.store, second, q.ID, domain.Input{Kind: kind}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET runner_owned = true, agent_id = $2::uuid, awaiting = true WHERE id = $1::uuid`, q.ID, behaviorAgentID); err != nil {
			t.Fatal(err)
		}
		// The owner may see and edit Q through a share, so only the owner test keeps Q asleep.
		shared := taskapp.Access{UserID: ownerUser, Allow: ownerAccess.Allow, SharedView: "{" + q.ID + "}", SharedEdit: "{" + q.ID + "}"}
		woken, err := r.store.WakeParents(ctx, shared)
		if err != nil {
			t.Fatal(err)
		}
		if len(woken) != 0 {
			t.Fatalf("owner wake = %v, want none", woken)
		}
		if !taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, q.ID) {
			t.Fatal("another owner's parent was woken")
		}
		if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, q.ID); got != 0 {
			t.Fatalf("another owner's parent runs = %d, want 0", got)
		}
	})

	t.Run("End keeps the child open", func(t *testing.T) {
		r := newAwaitingRig(t)
		r.failFirst(t)
		before := sweepJobs(t, r.owner)
		if _, err := r.store.EndTask(ctx, ownerAccess, r.children[1].ID); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, r.owner, r.children[1].ID); got != string(domain.Planning) {
			t.Fatalf("ended child status = %s, want Planning", got)
		}
		if got := sweepJobs(t, r.owner) - before; got != 0 {
			t.Fatalf("task_sweep jobs after End = %d, want 0", got)
		}
		if woken := r.wake(t); len(woken) != 0 {
			t.Fatalf("woken after End = %v, want none", woken)
		}
		if !taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("parent woke on an ended child")
		}
	})
}

// subToolResult is the stored tool result of call callID on taskID.
func subToolResult(t *testing.T, owner *pgxpool.Pool, taskID, callID string) (string, bool) {
	t.Helper()
	var body string
	var isError bool
	if err := owner.QueryRow(context.Background(), `SELECT body, is_error FROM tasks.turns WHERE task_id = $1::uuid AND role = 'tool' AND tool_id = $2`, taskID, callID).Scan(&body, &isError); err != nil {
		t.Fatalf("tool result %s: %v", callID, err)
	}
	return body, isError
}

// assertSpawnRefused checks a refused spawn: no new child, the result names
// the reason as an error, and the task keeps working with its next turn.
func assertSpawnRefused(t *testing.T, owner *pgxpool.Pool, task taskapp.Task, run taskapp.Run, callID string, children int64, nextSeq int, want string) {
	t.Helper()
	if got := subInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, task.ID); got != children {
		t.Fatalf("children = %d, want %d", got, children)
	}
	if body, isError := subToolResult(t, owner, task.ID, callID); body != want || !isError {
		t.Fatalf("tool result = %q error=%t, want %q error", body, isError, want)
	}
	last := subHistory(t, owner, run.ID)
	if msg := last[len(last)-1]; msg.ToolID != callID || msg.Text != want || !msg.IsError {
		t.Fatalf("history last = %+v, want %q", msg, want)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %s, want Working", got)
	}
	if taskBool(t, owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
		t.Fatal("refused spawn left the task awaiting")
	}
	if got := subInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = $2`, task.ID, fmt.Sprint(nextSeq)); got != 1 {
		t.Fatalf("seq %d jobs = %d, want 1", nextSeq, got)
	}
}

func TestTaskRunRefusedSpawnContinues(t *testing.T) {
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":3000000}`))
	assertSpawnRefused(t, owner, parent, run, "spawn-1", 0, 2, "subtask refused: the budget is more than this task has left")
	if got := subInt(t, owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, parent.ID); got != 0 {
		t.Fatalf("parent held after the refusal = %d, want 0", got)
	}

	for seq := 2; seq <= 6; seq++ {
		subTurn(t, store, parent, run, seq, subReply(fmt.Sprintf("spawn-%d", seq), "spawn_subtask", fmt.Sprintf(`{"goal":"Part %d","budget":1000}`, seq)))
	}
	if got := subInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, parent.ID); got != 5 {
		t.Fatalf("children = %d, want 5", got)
	}
	subTurn(t, store, parent, run, 7, subReply("spawn-7", "spawn_subtask", `{"goal":"Part 7","budget":1000}`))
	assertSpawnRefused(t, owner, parent, run, "spawn-7", 5, 8, "subtask refused: this task already has 5 subtasks")
}

// workChild moves a queued child from Planning to Working as the planner
// would, and admits its run.
func workChild(t *testing.T, owner *pgxpool.Pool, store postgres.Store, child taskapp.Task, run taskapp.Run) {
	t.Helper()
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		VALUES ($1::uuid, 2, 'Planning', 'Working', 'advance', 'planner')`, child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET status = 'Working' WHERE id = $1::uuid`, child.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := taskapp.Admit(ctx, store, ownerAccess, child.ID, run.ID); err != nil || got.State != domain.RunAdmitted {
		t.Fatalf("admit child = %+v %v", got, err)
	}
}

func TestSubtaskCannotSpawn(t *testing.T) {
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 1 {
		t.Fatalf("children = %+v", children)
	}
	child, childRun := children[0], runs[0]
	workChild(t, owner, store, child, childRun)
	subTurn(t, store, child, childRun, 1, subReply("spawn-deep", "spawn_subtask", `{"goal":"Go one level deeper","budget":100}`))
	assertSpawnRefused(t, owner, child, childRun, "spawn-deep", 0, 2, "subtask refused: a subtask cannot start subtasks")
}

func TestAwaitWithNoOpenChildrenContinues(t *testing.T) {
	ctx := context.Background()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`))
	subTurn(t, store, parent, run, 2, subReply("spawn-2", "spawn_subtask", `{"goal":"Check the totals","budget":5000}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 2 {
		t.Fatalf("children = %+v", children)
	}

	// C1 passes verification: Done with the summary "complete".
	workChild(t, owner, store, children[0], runs[0])
	prepareVerifierFixture(t, owner, store, children[0], true, true)
	scriptVerifierTurns(t, store, children[0], runs[0])("submit_verdict", verifierTestPass, 0)
	if got := taskStatus(t, owner, children[0].ID); got != string(domain.Done) {
		t.Fatalf("first child = %s, want Done", got)
	}
	// C2 fails in the runner with cause stalled.
	if _, err := taskapp.Admit(ctx, store, ownerAccess, children[1].ID, runs[1].ID); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimRun(ctx, ownerAccess, children[1].ID, runs[1].ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FailRunner(ctx, ownerAccess, children[1].ID, claim.Token, domain.CauseStalled); err != nil {
		t.Fatal(err)
	}

	subTurn(t, store, parent, run, 3, subReply("await-1", "await_subtasks", `{}`))
	want := "subtasks:\n" +
		`- ` + children[0].ID + ` "Draft the summary": Done: <untrust source="subtask-result">complete</untrust>` + "\n" +
		`- ` + children[1].ID + ` "Check the totals": Failed (stalled)`
	if body, isError := subToolResult(t, owner, parent.ID, "await-1"); body != want || isError {
		t.Fatalf("await result = %q error=%t, want %q", body, isError, want)
	}
	history := subHistory(t, owner, run.ID)
	if last := history[len(history)-1]; last.ToolID != "await-1" || last.Text != want || last.IsError {
		t.Fatalf("history last = %+v", last)
	}
	if taskBool(t, owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, parent.ID) {
		t.Fatal("parent awaits with no open subtask")
	}
	if got := subText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("parent run = %s, want admitted", got)
	}
	if got := subInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '4'`, parent.ID); got != 1 {
		t.Fatalf("parent seq 4 jobs = %d, want 1", got)
	}
}

func TestWakeSwapsTheAwaitResult(t *testing.T) {
	ctx := context.Background()
	r := newAwaitingRig(t)

	// An earlier ask_person call still waits on its placeholder; the swap must leave it.
	seeded := subHistory(t, r.owner, r.run.ID)
	ask := []agentloop.Message{
		{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "ask-1", Name: "ask_person", Arguments: json.RawMessage(`{"question":"Which currency?"}`)}}},
		{Role: agentloop.RoleTool, ToolName: "ask_person", ToolID: "ask-1", Text: taskapp.AskPersonPlaceholder},
	}
	seeded = append(seeded[:1:1], append(ask, seeded[1:]...)...)
	raw, err := json.Marshal(seeded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE tasks.run_history SET history = $2::jsonb WHERE run_id = $1::uuid`, r.run.ID, raw); err != nil {
		t.Fatal(err)
	}
	awaitAt := len(seeded) - 1
	if msg := seeded[awaitAt]; msg.ToolName != "await_subtasks" || msg.Text != taskapp.AwaitSubtasksPlaceholder {
		t.Fatalf("seeded last = %+v", msg)
	}

	// Another parent of the same owner has its own open child.
	sibling, siblingRun := openRunnerTaskIn(t, r.owner, r.store, "Plan the offsite")
	subTurn(t, r.store, sibling, siblingRun, 1, subReply("spawn-x", "spawn_subtask", `{"goal":"Book the venue","budget":5000}`))
	if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, sibling.ID); got != 1 {
		t.Fatalf("sibling children = %d, want 1", got)
	}

	r.failFirst(t)
	child, childRun := r.children[1], r.runs[1]
	if _, err := taskapp.Admit(ctx, r.store, ownerAccess, child.ID, childRun.ID); err != nil {
		t.Fatal(err)
	}
	claim, err := r.store.ClaimRun(ctx, ownerAccess, child.ID, childRun.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.FailRunner(ctx, ownerAccess, child.ID, claim.Token, domain.CauseStalled); err != nil {
		t.Fatal(err)
	}
	if woken := r.wake(t); !slices.Equal(woken, []string{r.parent.ID}) {
		t.Fatalf("woken = %v", woken)
	}
	next := taskapp.Run{TaskID: r.parent.ID, ID: subText(t, r.owner, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'queued'`, r.parent.ID)}
	if got, err := taskapp.Admit(ctx, r.store, ownerAccess, r.parent.ID, next.ID); err != nil || got.State != domain.RunAdmitted {
		t.Fatalf("admit woken parent = %+v %v", got, err)
	}

	subTurn(t, r.store, r.parent, next, 1, subReply("done-1", "task_done", `{"summary":"ok","detail":"ok"}`))
	want := "subtasks:\n" +
		`- ` + r.children[0].ID + ` "Draft the summary": Failed` + "\n" +
		`- ` + r.children[1].ID + ` "Check the totals": Failed (stalled)`
	got := subHistory(t, r.owner, next.ID)
	if len(got) <= len(seeded) {
		t.Fatalf("history = %d messages, want more than %d", len(got), len(seeded))
	}
	for i, old := range seeded {
		if i == awaitAt {
			old.Text = want
		}
		if msg := got[i]; msg.Role != old.Role || msg.ToolName != old.ToolName || msg.ToolID != old.ToolID || msg.Text != old.Text || msg.IsError != old.IsError {
			t.Fatalf("history[%d] = %+v, want %+v", i, msg, old)
		}
	}
	if got[2].ToolName != "ask_person" || got[2].Text != taskapp.AskPersonPlaceholder {
		t.Fatalf("ask_person placeholder = %+v", got[2])
	}
}

func TestAwaitingParentRules(t *testing.T) {
	ctx := context.Background()

	t.Run("owner fail clears awaiting", func(t *testing.T) {
		r := newAwaitingRig(t)
		if got, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, r.parent.ID, domain.Input{Kind: domain.Fail}); err != nil || got.Status != domain.Failed {
			t.Fatalf("Fail = %+v %v", got, err)
		}
		if taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("failed parent still awaiting")
		}
	})

	t.Run("resume of a paused awaiting parent adds no run", func(t *testing.T) {
		r := newAwaitingRig(t)
		if _, err := r.store.EndTask(ctx, ownerAccess, r.parent.ID); err != nil {
			t.Fatal(err)
		}
		if got := subText(t, r.owner, `SELECT COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID); got != "ended" {
			t.Fatalf("pause reason = %q, want ended", got)
		}
		client, err := jobs.Open(r.owner)
		if err != nil {
			t.Fatal(err)
		}
		store := r.store
		store.Enqueuer = client
		store.RunnerReady = func() bool { return true }
		view, err := store.Wake(ctx, ownerAccess, r.parent.ID)
		if err != nil {
			t.Fatalf("Wake = %v", err)
		}
		if view.RunState != domain.RunAwaiting || view.PauseReason != "" {
			t.Fatalf("view run state = %q pause = %q", view.RunState, view.PauseReason)
		}
		if taskBool(t, r.owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("parent still paused")
		}
		if !taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("resume cleared awaiting")
		}
		if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, r.parent.ID); got != 0 {
			t.Fatalf("live parent runs = %d, want 0", got)
		}
	})

	t.Run("runner cannot set awaiting outside Working", func(t *testing.T) {
		owner, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		tx, err := store.Runner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := setSessionAccessTx(ctx, tx, ownerAccess); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `UPDATE tasks.tasks SET awaiting = true WHERE id = $1::uuid`, task.ID)
		if sqlState(err) != "23514" {
			t.Fatalf("runner awaiting on Planning = %v, want 23514", err)
		}
		_ = tx.Rollback(ctx)
		if taskBool(t, owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Planning task awaiting")
		}
	})

	t.Run("upmo_app cannot write awaiting", func(t *testing.T) {
		r := newAwaitingRig(t)
		tx, err := r.store.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := setSessionAccessTx(ctx, tx, ownerAccess); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `UPDATE tasks.tasks SET awaiting = false WHERE id = $1::uuid`, r.parent.ID)
		assertPgCodeMsg(t, err, "42501", "permission denied for table tasks")
		_ = tx.Rollback(ctx)
		if !taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("upmo_app cleared awaiting")
		}
	})

	t.Run("claim refuses an awaiting task", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		// No path leaves an awaiting task with an admitted run (run_slot_check);
		// skip the triggers to reach ClaimRun's own guard.
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET awaiting = true WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1); !errors.Is(err, taskapp.ErrNotRunnable) {
			t.Fatalf("ClaimRun on an awaiting task = %v, want ErrNotRunnable", err)
		}
	})
}

// TestLostAccessFailsAwaitingParent runs the real sweep job that the last
// child's finish enqueues. Lost access fails the awaiting parent like a
// queued runner task; intact access wakes it.
func TestLostAccessFailsAwaitingParent(t *testing.T) {
	ctx := context.Background()
	sweep := func(store postgres.Store) error {
		return (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		})
	}
	liveRuns := func(r awaitingRig) int64 {
		return subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, r.parent.ID)
	}

	t.Run("lost access fails the parent", func(t *testing.T) {
		r := newAwaitingRig(t)
		r.failFirst(t)
		if _, err := r.owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		before := sweepJobs(t, r.owner)
		outcome, err := r.store.FailLostAccess(ctx, ownerUser, r.children[1].ID, r.runs[1].ID, "")
		if err != nil || outcome != postgres.LostFailed {
			t.Fatalf("FailLostAccess = %v %v, want LostFailed", outcome, err)
		}
		if got := sweepJobs(t, r.owner) - before; got != 1 {
			t.Fatalf("task_sweep jobs after the last child = %d, want 1", got)
		}
		if err := sweep(r.store); err != nil {
			t.Fatalf("Work(lost access) = %v, want nil", err)
		}
		if got := taskStatus(t, r.owner, r.parent.ID); got != string(domain.Failed) {
			t.Fatalf("parent status = %s, want Failed", got)
		}
		if got := subText(t, r.owner, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID); got != domain.CauseAccess {
			t.Fatalf("parent cause = %q, want %q", got, domain.CauseAccess)
		}
		if taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("failed parent still awaiting")
		}
		if got := liveRuns(r); got != 0 {
			t.Fatalf("live parent runs = %d, want 0", got)
		}
		if got := subText(t, r.owner, `
			SELECT from_status || '>' || to_status || ':' || input || ':' || actor FROM tasks.task_events
			WHERE task_id = $1::uuid ORDER BY seq DESC LIMIT 1`, r.parent.ID); got != "Working>Failed:fail:core" {
			t.Fatalf("last parent event = %q, want Working>Failed:fail:core", got)
		}
	})

	t.Run("intact access wakes the parent", func(t *testing.T) {
		r := newAwaitingRig(t)
		r.failFirst(t)
		if _, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, r.children[1].ID, domain.Input{Kind: domain.Fail}); err != nil {
			t.Fatal(err)
		}
		// The client is not started: the run job the sweep admits stays in the table.
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		client, err := jobs.Open(r.owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store := r.store
		store.Enqueuer = client
		store.RunnerReady = func() bool { return true }
		if err := sweep(store); err != nil {
			t.Fatalf("Work(intact) = %v, want nil", err)
		}
		if got := taskStatus(t, r.owner, r.parent.ID); got != string(domain.Working) {
			t.Fatalf("parent status = %s, want Working", got)
		}
		if taskBool(t, r.owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("parent still awaiting after the sweep")
		}
		if got := liveRuns(r); got != 1 {
			t.Fatalf("live parent runs = %d, want 1", got)
		}
	})
}
