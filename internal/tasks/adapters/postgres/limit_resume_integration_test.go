//go:build integration

package postgres_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// thisPeriod is the current spend period, as the gateway counts it.
const thisPeriod = `date_trunc('month', now() AT TIME ZONE identity.workspace_time_zone())::date`

// pausedLimit leaves task paused on a spend limit with its run ended by one sweep.
func (r slotRig) pausedLimit(t *testing.T, task taskapp.Task, run taskapp.Run) {
	t.Helper()
	token := r.claim(t, task, run)
	if err := r.store.PauseLimitRunner(context.Background(), ownerAccess, task.ID, token); err != nil {
		t.Fatalf("PauseLimitRunner = %v", err)
	}
	r.sweep(t)
	if got := r.runState(t, run.ID); got != string(domain.RunEnded) {
		t.Fatalf("limit paused run = %s, want ended", got)
	}
}

// limitPausedTask opens a runner task, admits it and leaves it paused on a spend limit with no live run.
func (r slotRig) limitPausedTask(t *testing.T, goal string) (taskapp.Task, taskapp.Run) {
	t.Helper()
	task, run := r.admitted(t, goal, domain.RunAdmitted)
	r.pausedLimit(t, task, run)
	return task, run
}

// workspaceSpend sets the workspace limit (nil removes it) and one workspace
// spend row for period, refused at 1000 as when the task paused.
func workspaceSpend(t *testing.T, owner *pgxpool.Pool, limit any, period string, spent int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `DELETE FROM gateway.usage_limits WHERE kind = 'workspace'`); err != nil {
		t.Fatal(err)
	}
	if limit != nil {
		if _, err := owner.Exec(ctx, `INSERT INTO gateway.usage_limits (kind, amount_micro_usd) VALUES ('workspace', $1)`, limit); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.usage_spend (kind, period_start, spent_micro_usd, refused_limit_micro_usd)
		VALUES ('workspace', `+period+`, $1, 1000)`, spent); err != nil {
		t.Fatal(err)
	}
}

// resumeAudits counts the task.update audits of taskID, and those whose actor is the runner service.
func resumeAudits(t *testing.T, owner *pgxpool.Pool, taskID string) (all, service int64) {
	t.Helper()
	if err := owner.QueryRow(context.Background(), `
		SELECT count(*), count(*) FILTER (WHERE actor_type = 'system' AND actor_id IS NULL AND credential_type = 'service')
		FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, taskID).Scan(&all, &service); err != nil {
		t.Fatal(err)
	}
	return all, service
}

// liveRun is the task's one live run and its state.
func (r slotRig) liveRun(t *testing.T, taskID string) (string, string) {
	t.Helper()
	var id, state string
	if err := r.owner.QueryRow(context.Background(), `SELECT id::text, state FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, taskID).Scan(&id, &state); err != nil {
		t.Fatalf("live run of %s: %v", taskID, err)
	}
	return id, state
}

func TestLimitPauseResumes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   any
		period  string
		spent   int64
		resumed bool
	}{
		{name: "limit raised", limit: int64(2000), period: thisPeriod, spent: 1000, resumed: true},
		{name: "limit not raised", limit: int64(1000), period: thisPeriod, spent: 1000},
		{name: "next month with no spend row yet", limit: int64(1000), period: `(` + thisPeriod + ` - interval '1 month')::date`, spent: 1000, resumed: true},
		{name: "limit removed", period: thisPeriod, spent: 1000, resumed: true},
		{name: "raised but spent is over it", limit: int64(2000), period: thisPeriod, spent: 2500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSlotRig(t)
			a, runA := r.limitPausedTask(t, "Task A")
			workspaceSpend(t, r.owner, tc.limit, tc.period, tc.spent)
			r.dropJobs(t)
			audits, _ := resumeAudits(t, r.owner, a.ID)

			reconcileAll(t, r.store)
			if !tc.resumed {
				if !taskBool(t, r.owner, `SELECT paused AND pause_reason = 'limit' FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
					t.Fatal("A is not paused limit")
				}
				if got := r.liveRuns(t, a.ID); got != 0 {
					t.Fatalf("A live runs = %d, want 0", got)
				}
				if got := taskInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, a.ID); got != 0 {
					t.Fatalf("task_run jobs = %d, want 0", got)
				}
				return
			}
			if !taskBool(t, r.owner, `SELECT NOT paused AND pause_reason IS NULL FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
				t.Fatal("A is still paused after the reconcile")
			}
			newRun, state := r.liveRun(t, a.ID)
			if newRun == runA.ID || state != string(domain.RunAdmitted) {
				t.Fatalf("A live run = %s (%s), want a new admitted run", newRun, state)
			}
			if got := taskInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1 AND (args->>'seq')::int = 1`, newRun); got != 1 {
				t.Fatalf("task_run jobs for the new run at seq 1 = %d, want 1", got)
			}
			// The resume is the runner service's, never the person's.
			all, service := resumeAudits(t, r.owner, a.ID)
			if all != audits+1 || service != 1 {
				t.Fatalf("task.update audits = %d (service %d), want %d (service 1)", all, service, audits+1)
			}
		})
	}
}

func TestAutoResumeKeepsEnded(t *testing.T) {
	ctx := context.Background()
	r := newSlotRig(t)
	a, _ := r.limitPausedTask(t, "Task A")

	// The resume queues behind the held admission lock; the owner ends A meanwhile.
	pid, release := holdAdmission(t, r.owner)
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		errs <- postgres.ReconcileWorker{Store: r.store}.Work(ctx, &river.Job[taskapp.ReconcileJobArgs]{})
	}()
	waitUntilBlocked(t, r.owner, pid, "", done)
	if _, err := r.store.EndTask(ctx, ownerAccess, a.ID); err != nil {
		t.Fatalf("EndTask = %v", err)
	}
	release()
	select {
	case err := <-errs:
		if err != nil {
			t.Fatalf("ReconcileWorker.Work = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reconcile did not finish: deadlock")
	}
	if !taskBool(t, r.owner, `SELECT paused AND pause_reason = 'ended' FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
		t.Fatal("A is not paused ended")
	}
	if got := r.liveRuns(t, a.ID); got != 0 {
		t.Fatalf("A live runs = %d, want 0", got)
	}
}

func TestAutoResumeSkipsBlockedTasksOldestFirst(t *testing.T) {
	ctx := context.Background()
	r := newSlotRig(t)
	pending, _ := r.limitPausedTask(t, "Pending approval")
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO tasks.approvals (task_id, user_id, tool, action, reason, from_status)
		VALUES ($1::uuid, $2::uuid, 'tool', 'Tool', 'ask', 'Working')`, pending.ID, ownerUser); err != nil {
		t.Fatal(err)
	}
	spent, _ := r.limitPausedTask(t, "Spent budget")
	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET spent = budget WHERE id = $1::uuid`, spent.ID); err != nil {
		t.Fatal(err)
	}
	first, _ := r.limitPausedTask(t, "First")
	second, _ := r.limitPausedTask(t, "Second")
	third, _ := r.limitPausedTask(t, "Third")

	reconcileAll(t, r.store)
	for _, skipped := range []taskapp.Task{pending, spent} {
		if !taskBool(t, r.owner, `SELECT paused AND pause_reason = 'limit' FROM tasks.tasks WHERE id = $1::uuid`, skipped.ID) {
			t.Fatalf("%s is not paused limit", skipped.Goal)
		}
		if got := r.liveRuns(t, skipped.ID); got != 0 {
			t.Fatalf("%s live runs = %d, want 0", skipped.Goal, got)
		}
	}
	for _, want := range []struct {
		task  taskapp.Task
		state domain.RunState
	}{{first, domain.RunAdmitted}, {second, domain.RunAdmitted}, {third, domain.RunQueued}} {
		if !taskBool(t, r.owner, `SELECT NOT paused FROM tasks.tasks WHERE id = $1::uuid`, want.task.ID) {
			t.Fatalf("%s is still paused", want.task.Goal)
		}
		if _, state := r.liveRun(t, want.task.ID); state != string(want.state) {
			t.Fatalf("%s live run = %s, want %s", want.task.Goal, state, want.state)
		}
	}
}

// TestLimitRiseBeforeTheSweepResumesTheSameRun is the interleaving where the
// limit rises while a limit-paused run is still admitted and the sweep the
// pause queued has not run yet: the reconcile job must resume that same run,
// not release it and replace it with a new one.
func TestLimitRiseBeforeTheSweepResumesTheSameRun(t *testing.T) {
	ctx := context.Background()
	r := newSlotRig(t)
	a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
	token := r.claim(t, a, runA)
	if err := r.store.PauseLimitRunner(ctx, ownerAccess, a.ID, token); err != nil {
		t.Fatalf("PauseLimitRunner = %v", err)
	}
	if got := r.runState(t, runA.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("A run after the pause = %s, want admitted", got)
	}
	// The limit rises before the queued sweep releases the run.
	workspaceSpend(t, r.owner, int64(2000), thisPeriod, 1000)
	r.dropJobs(t)
	beforeEvents := taskInt(t, r.owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runA.ID)

	reconcileAll(t, r.store)
	if !taskBool(t, r.owner, `SELECT NOT paused AND pause_reason IS NULL FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
		t.Fatal("A is still paused after the reconcile")
	}
	id, state := r.liveRun(t, a.ID)
	if id != runA.ID || state != string(domain.RunAdmitted) {
		t.Fatalf("A live run = %s (%s), want the same run %s admitted", id, state, runA.ID)
	}
	if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid AND to_state = 'ended'`, runA.ID); got != 0 {
		t.Fatalf("A run ended events = %d, want 0", got)
	}
	if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runA.ID); got != beforeEvents {
		t.Fatalf("A run events = %d, want %d", got, beforeEvents)
	}
	if got := taskInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1 AND (args->>'seq')::int = 1`, runA.ID); got != 1 {
		t.Fatalf("task_run jobs resuming run %s = %d, want 1 at seq 1", runA.ID, got)
	}
}

func TestResumeAfterLimitDoesNotRepeat(t *testing.T) {
	ctx := context.Background()
	r := newSandboxRig(t, domain.Working, []string{"shell"})
	r.sandboxd.Reply = func(args []string) string {
		if slices.Equal(args, []string{"sh", "-c", "echo once"}) {
			return "ran once\n"
		}
		return ""
	}
	ranOnce := func() int {
		n := 0
		for _, exec := range r.sandboxd.Execs() {
			if slices.Equal(exec.Args, []string{"sh", "-c", "echo once"}) {
				n++
			}
		}
		return n
	}

	r.step(t, "shell", `{"command":"echo once"}`)
	if _, err := r.turn(t, ctx, `{"error":{"failure_class":"limit_reached","message":"blocked"}}`); err != nil {
		t.Fatalf("limit turn = %v", err)
	}
	if !taskBool(t, r.owner, `SELECT paused AND pause_reason = 'limit' FROM tasks.tasks WHERE id = $1::uuid`, r.task.ID) {
		t.Fatal("task is not paused limit")
	}

	// The sweep ends the paused run; with no limit set the reconcile resumes the task on a new run.
	store, _, stop := openRunnerSweepRig(t, r.owner)
	t.Cleanup(stop)
	slots := slotRig{owner: r.owner, store: store}
	slots.sweep(t)
	reconcileAll(t, store)
	newRun, state := slots.liveRun(t, r.task.ID)
	if newRun == r.run.ID || state != string(domain.RunAdmitted) {
		t.Fatalf("live run = %s (%s), want a new admitted run", newRun, state)
	}

	r.run, r.seq = taskapp.Run{ID: newRun}, 0
	body, err := r.turn(t, ctx, toolReply(1, "task_done", `{"summary":5}`))
	if err != nil {
		t.Fatalf("first turn of the new run = %v", err)
	}
	if !strings.Contains(string(body), "ran once") {
		t.Fatalf("first prompt of the new run lacks turn 1's tool result: %s", body)
	}
	if n := ranOnce(); n != 1 {
		t.Fatalf("shell ran %d times, want 1", n)
	}
}
