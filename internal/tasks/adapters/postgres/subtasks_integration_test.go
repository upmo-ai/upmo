//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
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
		gotApproval != "never" || gotFlow != "standard" || parentAllow == "" || gotAllow != parentAllow || !gotTainted ||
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
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'always' WHERE id = $1::uuid`, parent.ID); err != nil {
		t.Fatal(err)
	}
	strict, err := runnerSpawn(t, store.Runner, ownerAccess, parent.ID, claim.Token, "Check the summary", 5000, true)
	if err != nil {
		t.Fatalf("spawn under an always parent = %v", err)
	}
	if got := subText(t, owner, `SELECT plan_approval FROM tasks.tasks WHERE id = $1::uuid`, strict); got != "always" {
		t.Fatalf("child of an always parent plan_approval = %s, want always", got)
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
	if gotOwner != ownerUser || gotAgent != agentID || !gotRunner || gotStatus != string(domain.Planning) || gotApproval != "never" ||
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

// sendRig is a Working runner parent that spawned one child C in turn 1.
type sendRig struct {
	owner    *pgxpool.Pool
	store    postgres.Store
	parent   taskapp.Task
	run      taskapp.Run
	child    taskapp.Task
	childRun taskapp.Run
	seq      int
}

func newSendRig(t *testing.T) *sendRig {
	t.Helper()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 1 {
		t.Fatalf("children = %+v", children)
	}
	return &sendRig{owner: owner, store: store, parent: parent, run: run, child: children[0], childRun: runs[0], seq: 1}
}

// send runs the parent's next turn with one send_subtask call and returns its call id.
func (r *sendRig) send(t *testing.T, childID, message string) string {
	t.Helper()
	r.seq++
	callID := fmt.Sprintf("send-%d", r.seq)
	args, err := json.Marshal(map[string]string{"subtask_id": childID, "message": message})
	if err != nil {
		t.Fatal(err)
	}
	subTurn(t, r.store, r.parent, r.run, r.seq, subReply(callID, "send_subtask", string(args)))
	return callID
}

// parentMessages are the history messages of runID that carry parent lines.
func parentMessages(t *testing.T, owner *pgxpool.Pool, runID string) []string {
	t.Helper()
	var out []string
	for _, msg := range subHistory(t, owner, runID) {
		if strings.Contains(msg.Text, `source="parent-message"`) {
			if msg.Role != agentloop.RoleUser {
				t.Fatalf("parent message role = %s", msg.Role)
			}
			out = append(out, msg.Text)
		}
	}
	return out
}

// wantParentMessage is the fenced message a child gets for lines.
func wantParentMessage(lines ...string) string {
	out := "Messages from your parent task, oldest first:"
	for _, line := range lines {
		out += "\n<untrust source=\"parent-message\">" + line + "</untrust>"
	}
	return out
}

func childLineSeq(t *testing.T, owner *pgxpool.Pool, childID, body string) int64 {
	t.Helper()
	return subInt(t, owner, `SELECT seq FROM tasks.chat_events WHERE task_id = $1::uuid AND body = $2 AND from_parent`, childID, body)
}

func parentSeen(t *testing.T, owner *pgxpool.Pool, childID string) int64 {
	t.Helper()
	return subInt(t, owner, `SELECT parent_seen FROM tasks.tasks WHERE id = $1::uuid`, childID)
}

// childTurn runs a Working child turn that calls spawn_subtask, which a child
// gets refused as a result, so the child keeps working.
func childTurn(t *testing.T, store postgres.Store, child taskapp.Task, run taskapp.Run, seq int) {
	t.Helper()
	subTurn(t, store, child, run, seq, subReply(fmt.Sprintf("child-%d", seq), "spawn_subtask", `{"goal":"Go one level deeper","budget":100}`))
}

func TestSendSubtask(t *testing.T) {
	ctx := context.Background()
	r := newSendRig(t)
	c := r.child.ID
	callID := r.send(t, c, "Use the October ledger")
	want := "message sent to subtask " + c
	if body, isError := subToolResult(t, r.owner, r.parent.ID, callID); body != want || isError {
		t.Fatalf("send result = %q error=%t, want %q", body, isError, want)
	}
	if last := subHistory(t, r.owner, r.run.ID); last[len(last)-1].Text != want || last[len(last)-1].IsError {
		t.Fatalf("history last = %+v, want %q", last[len(last)-1], want)
	}
	if got := subText(t, r.owner, `SELECT count(*) || ':' || bool_and(from_parent) || ':' || string_agg(body, ',') FROM tasks.chat_events WHERE task_id = $1::uuid`, c); got != "1:true:Use the October ledger" {
		t.Fatalf("child chat = %q", got)
	}
	if got := taskStatus(t, r.owner, r.parent.ID); got != string(domain.Working) {
		t.Fatalf("parent status = %s", got)
	}
	if got := subInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '3'`, r.parent.ID); got != 1 {
		t.Fatalf("parent seq 3 jobs = %d, want 1", got)
	}
	checkMarks := func(name string, events []taskapp.Event) {
		t.Helper()
		marked := 0
		for _, event := range events {
			if event.FromParent {
				marked++
				if event.Type != taskapp.MessageType || event.Message != "Use the October ledger" {
					t.Fatalf("%s marked event = %+v", name, event)
				}
			}
		}
		if marked != 1 || len(events) < 2 {
			t.Fatalf("%s marked %d of %d events, want 1", name, marked, len(events))
		}
	}
	view, err := r.store.View(ctx, ownerAccess, c)
	if err != nil {
		t.Fatal(err)
	}
	checkMarks("view", view.Events)
	tail, err := r.store.Tail(ctx, ownerAccess, c, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	checkMarks("tail", tail.Events)

	otherParent, otherRun := openRunnerTaskIn(t, r.owner, r.store, "Another parent")
	subTurn(t, r.store, otherParent, otherRun, 1, subReply("spawn-other", "spawn_subtask", `{"goal":"Another child","budget":1000}`))
	others, _ := subChildren(t, r.owner, otherParent.ID)
	if len(others) != 1 {
		t.Fatalf("other children = %+v", others)
	}
	stranger, err := taskapp.ApplyTransition(ctx, r.store, taskapp.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit"}, "", domain.Input{Kind: domain.Open, Goal: "Someone else's task"})
	if err != nil {
		t.Fatal(err)
	}
	unknown := uuid.Must(uuid.NewV7()).String()
	for _, tc := range []struct {
		name, id, message, want string
		before                  func(t *testing.T)
	}{
		{name: "another parent's child", id: others[0].ID, message: "hi", want: "subtask refused: " + others[0].ID + " is not a subtask of this task"},
		{name: "another owner's task", id: stranger.ID, message: "hi", want: "subtask refused: " + stranger.ID + " is not a subtask of this task"},
		{name: "unknown id", id: unknown, message: "hi", want: "subtask refused: " + unknown + " is not a subtask of this task"},
		{name: "invalid input", id: c, message: "", want: "invalid input"},
		{name: "finished child", id: c, message: "hi", want: "subtask refused: " + c + " already finished", before: func(t *testing.T) {
			if _, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, c, domain.Input{Kind: domain.Fail}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.before != nil {
				tc.before(t)
			}
			chats := subInt(t, r.owner, `SELECT count(*) FROM tasks.chat_events`)
			callID := r.send(t, tc.id, tc.message)
			if body, isError := subToolResult(t, r.owner, r.parent.ID, callID); body != tc.want || !isError {
				t.Fatalf("result = %q error=%t, want %q error", body, isError, tc.want)
			}
			if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.chat_events`); got != chats {
				t.Fatalf("chat rows = %d, want %d", got, chats)
			}
			if got := taskStatus(t, r.owner, r.parent.ID); got != string(domain.Working) {
				t.Fatalf("parent status = %s", got)
			}
			if got := subInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = $2`, r.parent.ID, fmt.Sprint(r.seq+1)); got != 1 {
				t.Fatalf("parent seq %d jobs = %d, want 1", r.seq+1, got)
			}
		})
	}
}

func TestParentLinesDelivery(t *testing.T) {
	ctx := context.Background()
	t.Run("once, in order, at the next turn", func(t *testing.T) {
		r := newSendRig(t)
		c := r.child.ID
		r.send(t, c, "First")
		r.send(t, c, "Second")
		if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'never', flow = 'light' WHERE id = $1::uuid`, c); err != nil {
			t.Fatal(err)
		}
		if got, err := taskapp.Admit(ctx, r.store, ownerAccess, c, r.childRun.ID); err != nil || got.State != domain.RunAdmitted {
			t.Fatalf("admit child = %+v %v", got, err)
		}
		subTurn(t, r.store, r.child, r.childRun, 1, subReply("plan-1", "submit_plan", `{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}`))
		if got := taskStatus(t, r.owner, c); got != string(domain.Working) {
			t.Fatalf("child status after the plan = %s", got)
		}
		history := subHistory(t, r.owner, r.childRun.ID)
		if len(history) < 2 || history[0].Text != "Draft the summary" || history[1].Text != wantParentMessage("First", "Second") {
			t.Fatalf("child history = %+v", history)
		}
		if got := parentMessages(t, r.owner, r.childRun.ID); len(got) != 1 {
			t.Fatalf("parent messages = %q, want one", got)
		}
		if got, want := parentSeen(t, r.owner, c), childLineSeq(t, r.owner, c, "Second"); got != want {
			t.Fatalf("parent_seen = %d, want %d", got, want)
		}

		childTurn(t, r.store, r.child, r.childRun, 2)
		if got := parentMessages(t, r.owner, r.childRun.ID); len(got) != 1 {
			t.Fatalf("parent messages after a turn with nothing new = %q", got)
		}

		r.send(t, c, "Third")
		childTurn(t, r.store, r.child, r.childRun, 3)
		got := parentMessages(t, r.owner, r.childRun.ID)
		if len(got) != 2 || got[1] != wantParentMessage("Third") {
			t.Fatalf("parent messages = %q", got)
		}
		if got, want := parentSeen(t, r.owner, c), childLineSeq(t, r.owner, c, "Third"); got != want {
			t.Fatalf("parent_seen = %d, want %d", got, want)
		}
	})

	t.Run("failed turn redelivers", func(t *testing.T) {
		r := newSendRig(t)
		c := r.child.ID
		r.send(t, c, "First")
		workChild(t, r.owner, r.store, r.child, r.childRun)
		if _, err := r.owner.Exec(ctx, `CREATE FUNCTION public.fail_child_turn() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$ BEGIN RAISE EXCEPTION 'probe: child turn'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, fmt.Sprintf(`CREATE TRIGGER fail_child_turn BEFORE INSERT ON tasks.turns FOR EACH ROW WHEN (NEW.task_id = '%s'::uuid) EXECUTE FUNCTION public.fail_child_turn()`, c)); err != nil {
			t.Fatal(err)
		}
		worker, closeServer := taskRunnerForReply(t, r.store, subReply("child-1", "spawn_subtask", `{"goal":"Go one level deeper","budget":100}`))
		err := worker.RunTaskTurn(ctx, taskJob(r.child, r.childRun, 1, time.Now()))
		closeServer()
		if err == nil {
			t.Fatal("child turn committed through the probe")
		}
		if got := parentSeen(t, r.owner, c); got != 0 {
			t.Fatalf("parent_seen after the failed turn = %d, want 0", got)
		}
		if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.turns WHERE task_id = $1::uuid`, c); got != 0 {
			t.Fatalf("child turns after the failed turn = %d, want 0", got)
		}
		if _, err := r.owner.Exec(ctx, `DROP TRIGGER fail_child_turn ON tasks.turns`); err != nil {
			t.Fatal(err)
		}
		childTurn(t, r.store, r.child, r.childRun, 1)
		if got := parentMessages(t, r.owner, r.childRun.ID); len(got) != 1 || got[0] != wantParentMessage("First") {
			t.Fatalf("parent messages after the retry = %q", got)
		}
		if got, want := parentSeen(t, r.owner, c), childLineSeq(t, r.owner, c, "First"); got != want {
			t.Fatalf("parent_seen = %d, want %d", got, want)
		}
	})

	t.Run("Verifying child reads nothing", func(t *testing.T) {
		r := newSendRig(t)
		c := r.child.ID
		r.send(t, c, "First")
		workChild(t, r.owner, r.store, r.child, r.childRun)
		prepareVerifierFixture(t, r.owner, r.store, r.child, true, true)
		request := scriptVerifierTurns(t, r.store, r.child, r.childRun)("submit_verdict", verifierTestPass, 0)
		for _, msg := range request.Messages {
			if strings.Contains(msg.Text, "parent-message") || strings.Contains(msg.Text, "First") {
				t.Fatalf("verifier got a parent line: %+v", msg)
			}
		}
		if got := parentSeen(t, r.owner, c); got != 0 {
			t.Fatalf("parent_seen after the verifier turn = %d, want 0", got)
		}
	})

	t.Run("cap", func(t *testing.T) {
		r := newSendRig(t)
		c := r.child.ID
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO tasks.chat_events (task_id, seq, body, from_parent)
			SELECT $1::uuid, n, 'Line ' || n, true FROM generate_series(1, 12) AS n`, c); err != nil {
			t.Fatal(err)
		}
		workChild(t, r.owner, r.store, r.child, r.childRun)
		var first, second []string
		for n := 1; n <= 12; n++ {
			if n <= domain.ParentLinesPerTurn {
				first = append(first, fmt.Sprintf("Line %d", n))
			} else {
				second = append(second, fmt.Sprintf("Line %d", n))
			}
		}
		childTurn(t, r.store, r.child, r.childRun, 1)
		if got := parentMessages(t, r.owner, r.childRun.ID); len(got) != 1 || got[0] != wantParentMessage(first...) {
			t.Fatalf("first turn parent messages = %q", got)
		}
		if got := parentSeen(t, r.owner, c); got != 10 {
			t.Fatalf("parent_seen after the first turn = %d, want 10", got)
		}
		childTurn(t, r.store, r.child, r.childRun, 2)
		if got := parentMessages(t, r.owner, r.childRun.ID); len(got) != 2 || got[1] != wantParentMessage(second...) {
			t.Fatalf("second turn parent messages = %q", got)
		}
		if got := parentSeen(t, r.owner, c); got != 12 {
			t.Fatalf("parent_seen after the second turn = %d, want 12", got)
		}
	})
}

// cancel runs the parent's next turn with one cancel_subtask call and returns its call id.
func (r *sendRig) cancel(t *testing.T, childID, reason string) string {
	t.Helper()
	r.seq++
	callID := fmt.Sprintf("cancel-%d", r.seq)
	args, err := json.Marshal(map[string]string{"subtask_id": childID, "reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	subTurn(t, r.store, r.parent, r.run, r.seq, subReply(callID, "cancel_subtask", string(args)))
	return callID
}

// childState is the stored state of child a cancel may change.
func childState(t *testing.T, owner *pgxpool.Pool, childID, runID string) string {
	t.Helper()
	return subText(t, owner, `
		SELECT task.status || '|' || task.cause || '|' || COALESCE(task.claim_token::text, '-') || '|' ||
		       (SELECT count(*) FROM tasks.task_events WHERE task_id = task.id) || '|' ||
		       (SELECT count(*) FROM tasks.turns WHERE task_id = task.id) || '|' ||
		       (SELECT count(*) || ':' || COALESCE(string_agg(body || '/' || from_parent, ',' ORDER BY seq), '') FROM tasks.chat_events WHERE task_id = task.id) || '|' ||
		       (SELECT COALESCE(string_agg(state, ',' ORDER BY created_at), '') FROM tasks.runs WHERE task_id = task.id) || '|' ||
		       (SELECT COALESCE(string_agg(state, ',' ORDER BY created_at), '') FROM tasks.approvals WHERE task_id = task.id) || '|' ||
		       COALESCE((SELECT md5(history::text) FROM tasks.run_history WHERE run_id = $2::uuid), '-')
		FROM tasks.tasks AS task WHERE task.id = $1::uuid`, childID, runID)
}

// parentNet is the parent's spent minus what its own turns settled: the
// spend its finished children passed up.
func parentNet(t *testing.T, owner *pgxpool.Pool, parentID string) int64 {
	t.Helper()
	return subInt(t, owner, `
		SELECT task.spent - COALESCE((SELECT sum(amount) FROM tasks.settlements WHERE task_id = task.id), 0)
		FROM tasks.tasks AS task WHERE task.id = $1::uuid`, parentID)
}

func TestCancelSubtask(t *testing.T) {
	ctx := context.Background()
	// working is a send rig whose child C is Working with an admitted run,
	// has spent 123 and waits on one pending approval.
	working := func(t *testing.T, approval bool) *sendRig {
		t.Helper()
		r := newSendRig(t)
		workChild(t, r.owner, r.store, r.child, r.childRun)
		if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET spent = 123 WHERE id = $1::uuid`, r.child.ID); err != nil {
			t.Fatal(err)
		}
		if !approval {
			return r
		}
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO tasks.approvals (task_id, user_id, tool, action, reason, from_status)
			VALUES ($1::uuid, $2::uuid, 'tool', 'Tool', 'ask', 'Working')`, r.child.ID, ownerUser); err != nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("canceled", func(t *testing.T) {
		r := working(t, true)
		c := r.child.ID
		net := parentNet(t, r.owner, r.parent.ID)
		callID := r.cancel(t, c, "Not needed any more")
		want := "subtask " + c + " canceled"
		if body, isError := subToolResult(t, r.owner, r.parent.ID, callID); body != want || isError {
			t.Fatalf("cancel result = %q error=%t, want %q", body, isError, want)
		}
		if last := subHistory(t, r.owner, r.run.ID); last[len(last)-1].Text != want || last[len(last)-1].IsError {
			t.Fatalf("history last = %+v, want %q", last[len(last)-1], want)
		}
		if got := subText(t, r.owner, `SELECT status || ':' || cause || ':' || (claim_token IS NULL) FROM tasks.tasks WHERE id = $1::uuid`, c); got != "Failed:parent_canceled:true" {
			t.Fatalf("child = %q", got)
		}
		if got := subText(t, r.owner, `
			SELECT from_status || '>' || to_status || ':' || input || ':' || actor FROM tasks.task_events
			WHERE task_id = $1::uuid ORDER BY seq DESC LIMIT 1`, c); got != "Working>Failed:fail:core" {
			t.Fatalf("last child event = %q", got)
		}
		if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, c); got != 0 {
			t.Fatalf("live child runs = %d, want 0", got)
		}
		if got := subText(t, r.owner, `SELECT string_agg(state, ',') FROM tasks.approvals WHERE task_id = $1::uuid`, c); got != "closed" {
			t.Fatalf("child approvals = %q, want closed", got)
		}
		if got := subText(t, r.owner, `SELECT count(*) || ':' || bool_and(from_parent) || ':' || string_agg(body, ',') FROM tasks.chat_events WHERE task_id = $1::uuid`, c); got != "1:true:Canceled: Not needed any more" {
			t.Fatalf("child chat = %q", got)
		}
		if got := subInt(t, r.owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID); got != 0 {
			t.Fatalf("parent held = %d, want 0", got)
		}
		if got := parentNet(t, r.owner, r.parent.ID) - net; got != 123 {
			t.Fatalf("parent spent from the child = %d, want 123", got)
		}
		if got := taskStatus(t, r.owner, r.parent.ID); got != string(domain.Working) {
			t.Fatalf("parent status = %s", got)
		}
		if got := subInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '3'`, r.parent.ID); got != 1 {
			t.Fatalf("parent seq 3 jobs = %d, want 1", got)
		}
	})

	t.Run("atomic with the turn", func(t *testing.T) {
		r := working(t, true)
		c := r.child.ID
		if _, err := r.owner.Exec(ctx, `CREATE FUNCTION public.fail_parent_turn() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$ BEGIN RAISE EXCEPTION 'probe: parent turn'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, fmt.Sprintf(`CREATE TRIGGER fail_parent_turn BEFORE INSERT ON tasks.turns FOR EACH ROW WHEN (NEW.task_id = '%s'::uuid) EXECUTE FUNCTION public.fail_parent_turn()`, r.parent.ID)); err != nil {
			t.Fatal(err)
		}
		args, err := json.Marshal(map[string]string{"subtask_id": c, "reason": "Not needed any more"})
		if err != nil {
			t.Fatal(err)
		}
		worker, closeServer := taskRunnerForReply(t, r.store, subReply("cancel-2", "cancel_subtask", string(args)))
		_ = worker.RunTaskTurn(ctx, taskJob(r.parent, r.run, 2, time.Now()))
		closeServer()
		if got := subText(t, r.owner, `SELECT status || ':' || cause FROM tasks.tasks WHERE id = $1::uuid`, c); got != "Working:" {
			t.Fatalf("child after the failed turn = %q, want Working:", got)
		}
		if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, c); got != 0 {
			t.Fatalf("child chat rows = %d, want 0", got)
		}
		if got := subText(t, r.owner, `SELECT string_agg(state, ',') FROM tasks.approvals WHERE task_id = $1::uuid`, c); got != "pending" {
			t.Fatalf("child approvals = %q, want pending", got)
		}
		if got := subText(t, r.owner, `SELECT string_agg(state, ',') FROM tasks.runs WHERE task_id = $1::uuid`, c); got != string(domain.RunAdmitted) {
			t.Fatalf("child runs = %q, want admitted", got)
		}
		if got := subInt(t, r.owner, `SELECT held FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID); got != 5000 {
			t.Fatalf("parent held = %d, want 5000", got)
		}
	})

	t.Run("in-flight child is fenced", func(t *testing.T) {
		r := working(t, false)
		c := r.child.ID
		claim, err := r.store.ClaimRun(ctx, ownerAccess, c, r.childRun.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		r.cancel(t, c, "Not needed any more")
		after := childState(t, r.owner, c, r.childRun.ID)
		if !strings.HasPrefix(after, "Failed|parent_canceled|-|") {
			t.Fatalf("child after the cancel = %q", after)
		}
		turnStore := postgres.TaskTurnStore{Store: r.store, Scope: agentloop.AccessScope{UserID: ownerUser, Allow: ownerAccess.Allow, ObjectID: c}, ClaimToken: claim.Token}
		_, err = turnStore.CommitSettledRunnerTurn(ctx, agentloop.TurnCommit{
			RunID: r.childRun.ID, ObjectID: c, UserID: ownerUser, SeqStart: claim.MsgSeq + 1, Status: agentloop.TurnContinue,
			Messages: []agentloop.Message{{Role: agentloop.RoleAssistant, Text: "late turn"}},
			History:  []agentloop.Message{{Role: agentloop.RoleUser, Text: "Draft the summary"}, {Role: agentloop.RoleAssistant, Text: "late turn"}},
		})
		if !errors.Is(err, taskapp.ErrFenced) {
			t.Fatalf("child commit after the cancel = %v, want ErrFenced", err)
		}
		if got := childState(t, r.owner, c, r.childRun.ID); got != after {
			t.Fatalf("child after its late commit = %q, want %q", got, after)
		}
	})

	for _, tc := range []struct {
		name, reason string
		id           func(r *sendRig) string
		before       func(t *testing.T, r *sendRig)
		want         func(id string) string
	}{
		{name: "finished child", reason: "Not needed any more", id: func(r *sendRig) string { return r.child.ID },
			before: func(t *testing.T, r *sendRig) {
				if _, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, r.child.ID, domain.Input{Kind: domain.Fail}); err != nil {
					t.Fatal(err)
				}
			},
			want: func(id string) string { return "subtask refused: " + id + " already finished" }},
		{name: "not a subtask", reason: "Not needed any more", id: func(r *sendRig) string { return r.parent.ID },
			want: func(id string) string { return "subtask refused: " + id + " is not a subtask of this task" }},
		{name: "reason too long", reason: strings.Repeat("é", domain.CancelReasonRunes+1), id: func(r *sendRig) string { return r.child.ID },
			want: func(string) string { return "invalid input" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := working(t, true)
			if tc.before != nil {
				tc.before(t, r)
			}
			id := tc.id(r)
			before := childState(t, r.owner, r.child.ID, r.childRun.ID)
			chats := subInt(t, r.owner, `SELECT count(*) FROM tasks.chat_events`)
			callID := r.cancel(t, id, tc.reason)
			if body, isError := subToolResult(t, r.owner, r.parent.ID, callID); body != tc.want(id) || !isError {
				t.Fatalf("result = %q error=%t, want %q error", body, isError, tc.want(id))
			}
			if got := childState(t, r.owner, r.child.ID, r.childRun.ID); got != before {
				t.Fatalf("child = %q, want %q", got, before)
			}
			if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.chat_events`); got != chats {
				t.Fatalf("chat rows = %d, want %d", got, chats)
			}
			if got := taskStatus(t, r.owner, r.parent.ID); got != string(domain.Working) {
				t.Fatalf("parent status = %s", got)
			}
			if got := subInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '3'`, r.parent.ID); got != 1 {
				t.Fatalf("parent seq 3 jobs = %d, want 1", got)
			}
		})
	}
}

// TestSendWaitsForChildLock holds C's row in another transaction that fails
// it; the parent's send or cancel waits on that lock and then sees C finished.
func TestSendWaitsForChildLock(t *testing.T) {
	ctx := context.Background()
	for _, tool := range []string{"send_subtask", "cancel_subtask"} {
		t.Run(tool, func(t *testing.T) {
			r := newSendRig(t)
			c := r.child.ID
			x, err := r.owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = x.Rollback(ctx) }()
			var holder int32
			if err := x.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			// Triggers off: release_escrow would lock the parent row, which the
			// parent's commit holds while it waits on C.
			if _, err := x.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				t.Fatal(err)
			}
			if _, err := x.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, c); err != nil {
				t.Fatal(err)
			}
			if _, err := x.Exec(ctx, `
				INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
				VALUES ($1::uuid, 2, 'Planning', 'Failed', 'fail', 'core')`, c); err != nil {
				t.Fatal(err)
			}
			if _, err := x.Exec(ctx, `UPDATE tasks.tasks SET status = 'Failed', cause = 'stalled' WHERE id = $1::uuid`, c); err != nil {
				t.Fatal(err)
			}

			key := "message"
			if tool == "cancel_subtask" {
				key = "reason"
			}
			args, err := json.Marshal(map[string]string{"subtask_id": c, key: "Use the October ledger"})
			if err != nil {
				t.Fatal(err)
			}
			worker, closeServer := taskRunnerForReply(t, r.store, subReply("race-2", tool, string(args)))
			defer closeServer()
			done := make(chan struct{})
			errc := make(chan error, 1)
			go func() {
				errc <- worker.RunTaskTurn(ctx, taskJob(r.parent, r.run, 2, time.Now()))
				close(done)
			}()
			waitUntilBlocked(t, r.owner, holder, "", done)
			if err := x.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-errc; err != nil {
				t.Fatalf("parent turn: %v", err)
			}
			want := "subtask refused: " + c + " already finished"
			if body, isError := subToolResult(t, r.owner, r.parent.ID, "race-2"); body != want || !isError {
				t.Fatalf("result = %q error=%t, want %q error", body, isError, want)
			}
			if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, c); got != 0 {
				t.Fatalf("child chat rows = %d, want 0", got)
			}
			if got := subText(t, r.owner, `SELECT status || ':' || cause FROM tasks.tasks WHERE id = $1::uuid`, c); got != "Failed:stalled" {
				t.Fatalf("child = %q, want Failed:stalled", got)
			}
		})
	}
}

// endRig is an awaiting parent with children C1 and C2 open in Planning, C3
// Done and C4 in Needs approval with a pending plan approval.
type endRig struct {
	awaitingRig
	goals []string
}

func newEndRig(t *testing.T) endRig {
	t.Helper()
	ctx := context.Background()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	goals := []string{"Draft the summary", "Check the totals", "Send the report", "File the claim"}
	for i, goal := range goals {
		subTurn(t, store, parent, run, i+1, subReply(fmt.Sprintf("spawn-%d", i+1), "spawn_subtask", fmt.Sprintf(`{"goal":%q,"budget":1000}`, goal)))
	}
	subTurn(t, store, parent, run, 5, subReply("await-1", "await_subtasks", `{}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 4 {
		t.Fatalf("children = %+v", children)
	}
	r := endRig{awaitingRig: awaitingRig{owner: owner, store: store, parent: parent, run: run, children: children, runs: runs}, goals: goals}
	if !taskBool(t, owner, `SELECT awaiting FROM tasks.tasks WHERE id = $1::uuid`, parent.ID) {
		t.Fatal("parent is not awaiting")
	}

	c4, run4 := children[3], runs[3]
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'always', flow = 'light' WHERE id = $1::uuid`, c4.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := taskapp.Admit(ctx, store, ownerAccess, c4.ID, run4.ID); err != nil || got.State != domain.RunAdmitted {
		t.Fatalf("admit C4 = %+v %v", got, err)
	}
	subTurn(t, store, c4, run4, 1, subReply("plan-1", "submit_plan", `{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}`))
	if got := taskStatus(t, owner, c4.ID); got != string(domain.NeedsApproval) {
		t.Fatalf("C4 status = %s, want Needs approval", got)
	}
	if got := subText(t, owner, `SELECT string_agg(state || ':' || reason, ',') FROM tasks.approvals WHERE task_id = $1::uuid`, c4.ID); got != "pending:plan" {
		t.Fatalf("C4 approvals = %q", got)
	}

	c3, run3 := children[2], runs[2]
	if _, err := owner.Exec(ctx, `
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		VALUES ($1::uuid, 2, 'Planning', 'Working', 'advance', 'planner')`, c3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET status = 'Working' WHERE id = $1::uuid`, c3.ID); err != nil {
		t.Fatal(err)
	}
	prepareVerifierFixture(t, owner, store, c3, true, true)
	if _, err := taskapp.Admit(ctx, store, ownerAccess, c3.ID, run3.ID); err != nil {
		t.Fatal(err)
	}
	scriptVerifierTurns(t, store, c3, run3)("submit_verdict", verifierTestPass, 0)
	if got := taskStatus(t, owner, c3.ID); got != string(domain.Done) {
		t.Fatalf("C3 status = %s, want Done", got)
	}
	return r
}

// wantAwait is the await result after End: C3 Done, the rest parent_ended.
func (r endRig) wantAwait(t *testing.T) string {
	t.Helper()
	summary := subText(t, r.owner, `SELECT COALESCE(result->>'summary', '') FROM tasks.tasks WHERE id = $1::uuid`, r.children[2].ID)
	want := "subtasks:"
	for i, child := range r.children {
		want += fmt.Sprintf("\n- %s %q: ", child.ID, r.goals[i])
		if i == 2 {
			want += "Done: " + trustfence.Wrap(trustfence.TagUntrust, "subtask-result", summary)
		} else {
			want += "Failed (parent_ended)"
		}
	}
	return want
}

// liveParentRuns counts the parent's queued and admitted runs.
func (r endRig) liveParentRuns(t *testing.T) int64 {
	t.Helper()
	return subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, r.parent.ID)
}

// resume resumes the ended parent through the real Wake path.
func (r endRig) resume(t *testing.T) {
	t.Helper()
	workers := river.NewWorkers()
	taskapp.AddRunWorker(workers, wakeTestRunner{})
	client, err := jobs.Open(r.owner, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := r.store
	store.Enqueuer = client
	store.RunnerReady = func() bool { return true }
	if _, err := store.Wake(context.Background(), ownerAccess, r.parent.ID); err != nil {
		t.Fatalf("Wake = %v", err)
	}
}

// runParent runs the parent's live run once and checks its await result.
func (r endRig) runParent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var runID, state string
	if err := r.owner.QueryRow(ctx, `SELECT id::text, state FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, r.parent.ID).Scan(&runID, &state); err != nil {
		t.Fatal(err)
	}
	next := taskapp.Run{TaskID: r.parent.ID, ID: runID}
	if state == string(domain.RunQueued) {
		if got, err := taskapp.Admit(ctx, r.store, ownerAccess, r.parent.ID, runID); err != nil || got.State != domain.RunAdmitted {
			t.Fatalf("admit parent = %+v %v", got, err)
		}
	}
	subTurn(t, r.store, r.parent, next, 1, subReply("done-1", "task_done", `{"summary":"ok","detail":"ok"}`))
	want := r.wantAwait(t)
	var got []string
	for _, msg := range subHistory(t, r.owner, runID) {
		if msg.Role == agentloop.RoleTool && msg.ToolName == "await_subtasks" {
			got = append(got, msg.Text)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("await results = %q, want [%q]", got, want)
	}
}

func TestEndFailsOpenChildren(t *testing.T) {
	ctx := context.Background()
	// end runs End on the parent and checks what it did to the children.
	end := func(t *testing.T, r endRig) {
		t.Helper()
		before := sweepJobs(t, r.owner)
		if _, err := r.store.EndTask(ctx, ownerAccess, r.parent.ID); err != nil {
			t.Fatal(err)
		}
		for i, child := range r.children {
			want := "Failed:parent_ended"
			if i == 2 {
				want = "Done:"
			}
			if got := subText(t, r.owner, `SELECT status || ':' || cause FROM tasks.tasks WHERE id = $1::uuid`, child.ID); got != want {
				t.Fatalf("C%d = %q, want %q", i+1, got, want)
			}
			if got := subInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, child.ID); got != 0 {
				t.Fatalf("C%d live runs = %d, want 0", i+1, got)
			}
		}
		if got := subText(t, r.owner, `SELECT string_agg(state, ',') FROM tasks.approvals WHERE task_id = $1::uuid`, r.children[3].ID); got != "closed" {
			t.Fatalf("C4 approvals = %q, want closed", got)
		}
		if got := subText(t, r.owner, `SELECT COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID); got != "ended" {
			t.Fatalf("parent pause reason = %q, want ended", got)
		}
		if got := sweepJobs(t, r.owner) - before; got != 1 {
			t.Fatalf("task_sweep jobs after End = %d, want 1", got)
		}

		snapshot := func() string {
			return subText(t, r.owner, `
				SELECT string_agg(task.id::text || ':' || task.updated_at::text || ':' ||
				       (SELECT count(*) FROM tasks.task_events WHERE task_id = task.id) || ':' ||
				       (SELECT count(*) FROM tasks.chat_events WHERE task_id = task.id), ',' ORDER BY task.id)
				FROM tasks.tasks AS task WHERE task.parent_id = $1::uuid`, r.parent.ID)
		}
		once := snapshot()
		if _, err := r.store.EndTask(ctx, ownerAccess, r.parent.ID); err != nil {
			t.Fatalf("second End = %v", err)
		}
		if got := snapshot(); got != once {
			t.Fatalf("children after a second End = %q, want %q", got, once)
		}
	}

	t.Run("sweep before resume", func(t *testing.T) {
		r := newEndRig(t)
		end(t, r)
		if woken := r.wake(t); !slices.Equal(woken, []string{r.parent.ID}) {
			t.Fatalf("woken = %v, want [%s]", woken, r.parent.ID)
		}
		if got := r.liveParentRuns(t); got != 0 {
			t.Fatalf("live parent runs while ended = %d, want 0", got)
		}
		r.resume(t)
		if got := r.liveParentRuns(t); got != 1 {
			t.Fatalf("live parent runs after resume = %d, want 1", got)
		}
		r.runParent(t)
	})

	t.Run("resume before sweep", func(t *testing.T) {
		r := newEndRig(t)
		end(t, r)
		r.resume(t)
		if got := r.liveParentRuns(t); got != 0 {
			t.Fatalf("live parent runs after resume while awaiting = %d, want 0", got)
		}
		if woken := r.wake(t); !slices.Equal(woken, []string{r.parent.ID}) {
			t.Fatalf("woken = %v, want [%s]", woken, r.parent.ID)
		}
		if got := r.liveParentRuns(t); got != 1 {
			t.Fatalf("live parent runs after the wake = %d, want 1", got)
		}
		r.runParent(t)
	})
}
