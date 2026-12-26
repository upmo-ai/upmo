//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// slotRig is one owner with a sweep-ready store whose River client is not started.
type slotRig struct {
	owner *pgxpool.Pool
	store postgres.Store
}

func newSlotRig(t *testing.T) slotRig {
	t.Helper()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	t.Cleanup(stop)
	return slotRig{owner: owner, store: store}
}

// admitted opens a Working runner task and admits its run with the wanted state.
func (r slotRig) admitted(t *testing.T, goal string, want domain.RunState) (taskapp.Task, taskapp.Run) {
	t.Helper()
	task := createRunnerTaskWithAgent(t, r.owner, r.store, domain.Working, goal)
	run, err := taskapp.Admit(context.Background(), r.store, ownerAccess, task.ID, "")
	if err != nil || run.State != want {
		t.Fatalf("admit %s = %+v, %v, want %s", goal, run, err, want)
	}
	return task, run
}

// fail fails taskID as the owner through a store without the job client, as a
// web request does; the scout job is not registered in these tests.
func (r slotRig) fail(t *testing.T, taskID string) {
	t.Helper()
	plain := postgres.Store{Pool: r.store.Pool, Runner: r.store.Runner}
	if _, err := taskapp.ApplyTransition(context.Background(), plain, ownerAccess, taskID, domain.Input{Kind: domain.Fail}); err != nil {
		t.Fatalf("fail %s = %v", taskID, err)
	}
}

func (r slotRig) claim(t *testing.T, task taskapp.Task, run taskapp.Run) string {
	t.Helper()
	claim, err := r.store.ClaimRun(context.Background(), ownerAccess, task.ID, run.ID, 1)
	if err != nil {
		t.Fatalf("ClaimRun = %v", err)
	}
	return claim.Token
}

// reserveRefused pauses task on its budget through a refused Reserve; the claim stays live.
func (r slotRig) reserveRefused(t *testing.T, task taskapp.Task, token string) {
	t.Helper()
	remaining := taskInt(t, r.owner, `SELECT budget - held - spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID)
	if err := r.store.Reserve(context.Background(), ownerAccess, task.ID, token, remaining+1); !errors.Is(err, taskapp.ErrReserve) {
		t.Fatalf("Reserve = %v, want ErrReserve", err)
	}
}

func (r slotRig) release(t *testing.T, task taskapp.Task, token string) {
	t.Helper()
	if err := r.store.Release(context.Background(), ownerAccess, task.ID, token); err != nil {
		t.Fatalf("Release = %v", err)
	}
}

func (r slotRig) sweep(t *testing.T) {
	t.Helper()
	worker := postgres.SweepWorker{Store: r.store}
	if err := worker.Work(context.Background(), &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}}); err != nil {
		t.Fatalf("SweepWorker.Work = %v", err)
	}
}

func (r slotRig) runState(t *testing.T, runID string) string {
	t.Helper()
	return taskText(t, r.owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runID)
}

func (r slotRig) liveRuns(t *testing.T, taskID string) int64 {
	t.Helper()
	return taskInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, taskID)
}

func (r slotRig) dropJobs(t *testing.T) {
	t.Helper()
	if _, err := r.owner.Exec(context.Background(), `DELETE FROM platform.river_job`); err != nil {
		t.Fatal(err)
	}
}

// pausedBudget leaves task paused on its budget with its run ended by one sweep.
func (r slotRig) pausedBudget(t *testing.T, task taskapp.Task, run taskapp.Run) {
	t.Helper()
	token := r.claim(t, task, run)
	r.reserveRefused(t, task, token)
	r.release(t, task, token)
	r.sweep(t)
	if got := r.runState(t, run.ID); got != string(domain.RunEnded) {
		t.Fatalf("paused run = %s, want ended", got)
	}
}

func TestBudgetPauseFreesTheSlot(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		reason string
		pause  func(t *testing.T, r slotRig, task taskapp.Task, run taskapp.Run)
	}{
		{name: "reserve refused, then the worker releases", reason: "budget", pause: func(t *testing.T, r slotRig, task taskapp.Task, run taskapp.Run) {
			token := r.claim(t, task, run)
			r.reserveRefused(t, task, token)
			if got := sweepJobs(t, r.owner); got != 0 {
				t.Fatalf("task_sweep jobs under the live claim = %d, want 0", got)
			}
			r.release(t, task, token)
		}},
		{name: "settlement", reason: "budget", pause: func(t *testing.T, r slotRig, task taskapp.Task, run taskapp.Run) {
			token := r.claim(t, task, run)
			budget := taskInt(t, r.owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, task.ID)
			if err := settleViaRunnerTx(ctx, r.store, task.ID, run.ID, token, budget, 1, 0); err != nil {
				t.Fatalf("SettleTx = %v", err)
			}
		}},
		{name: "orphan settlement", reason: "budget", pause: func(t *testing.T, r slotRig, task taskapp.Task, run taskapp.Run) {
			token := r.claim(t, task, run)
			r.release(t, task, token)
			budget := taskInt(t, r.owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, task.ID)
			if err := r.store.SettleOrphan(ctx, ownerAccess, task.ID, token, budget); err != nil {
				t.Fatalf("SettleOrphan = %v", err)
			}
		}},
		{name: "release_escrow on a parent", reason: "budget", pause: func(t *testing.T, r slotRig, task taskapp.Task, run taskapp.Run) {
			token := r.claim(t, task, run)
			child, err := runnerSpawn(t, r.store.Runner, ownerAccess, task.ID, token, "Child", 1000, true)
			if err != nil {
				t.Fatalf("spawn = %v", err)
			}
			r.release(t, task, token)
			if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET spent = (SELECT budget FROM tasks.tasks WHERE id = $2::uuid) WHERE id = $1::uuid`, child, task.ID); err != nil {
				t.Fatal(err)
			}
			r.fail(t, child)
		}},
		{name: "limit pause", reason: "limit", pause: func(t *testing.T, r slotRig, task taskapp.Task, run taskapp.Run) {
			token := r.claim(t, task, run)
			if err := r.store.PauseLimitRunner(ctx, ownerAccess, task.ID, token); err != nil {
				t.Fatalf("PauseLimitRunner = %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSlotRig(t)
			a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
			_, runB := r.admitted(t, "Task B", domain.RunAdmitted)
			_, runC := r.admitted(t, "Task C", domain.RunQueued)
			r.dropJobs(t)

			tc.pause(t, r, a, runA)
			if !taskBool(t, r.owner, `SELECT paused AND pause_reason = '`+tc.reason+`' AND claim_token IS NULL FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
				t.Fatalf("A is not paused %s without a claim", tc.reason)
			}
			if got := r.runState(t, runA.ID); got != string(domain.RunAdmitted) {
				t.Fatalf("A run before the sweep = %s, want admitted", got)
			}
			if got := sweepJobs(t, r.owner); got != 1 {
				t.Fatalf("task_sweep jobs after the pause = %d, want 1", got)
			}

			r.sweep(t)
			// 1.a and 1.b: A's run ended once, with its event and audit; C took the slot.
			assertRunEndedWithAudit(t, r.owner, runA.ID, string(domain.RunAdmitted), 2)
			if got := r.runState(t, runC.ID); got != string(domain.RunAdmitted) {
				t.Fatalf("C run after the sweep = %s, want admitted", got)
			}
			if got := r.runState(t, runB.ID); got != string(domain.RunAdmitted) {
				t.Fatalf("B run after the sweep = %s, want admitted", got)
			}
			if !taskBool(t, r.owner, `SELECT paused AND pause_reason = '`+tc.reason+`' FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
				t.Fatalf("A after the sweep is not paused %s", tc.reason)
			}

			// 1.c: a second sweep changes nothing.
			events := taskInt(t, r.owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runA.ID)
			r.sweep(t)
			assertRunEndedWithAudit(t, r.owner, runA.ID, string(domain.RunAdmitted), 2)
			if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runA.ID); got != events || got != 2 {
				t.Fatalf("A run events after a second sweep = %d, want 2", got)
			}
			if got := r.liveRuns(t, a.ID); got != 0 {
				t.Fatalf("A live runs after a second sweep = %d, want 0", got)
			}
			if got := taskInt(t, r.owner, `
				SELECT count(*) FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id
				WHERE task.owner_user_id = $1::uuid AND run.state = 'admitted'`, ownerUser); got != 2 {
				t.Fatalf("admitted runs after a second sweep = %d, want 2", got)
			}
			if got := r.runState(t, runC.ID); got != string(domain.RunAdmitted) {
				t.Fatalf("C run after a second sweep = %s, want admitted", got)
			}
		})
	}
}

func TestPausedClaimIsReleasedAfterItsLease(t *testing.T) {
	ctx := context.Background()
	r := newSlotRig(t)
	a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
	token := r.claim(t, a, runA)
	r.reserveRefused(t, a, token)
	insertTaskLedger(t, r.owner, a.ID, token, 300)
	spent := spentOf(t, r.owner, a.ID)

	r.sweep(t)
	if got := r.runState(t, runA.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("run under a live lease after the sweep = %s, want admitted", got)
	}
	if got := taskText(t, r.owner, `SELECT COALESCE(claim_token::text, '') FROM tasks.tasks WHERE id = $1::uuid`, a.ID); got != token {
		t.Fatalf("claim after the sweep = %q, want %q", got, token)
	}

	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, a.ID); err != nil {
		t.Fatal(err)
	}
	reconcileAll(t, r.store)
	if got, now := settlementAmount(t, r.owner, a.ID, token), spentOf(t, r.owner, a.ID); got != 300 || now != spent+300 {
		t.Fatalf("settlement = %d, spent = %d, want 300, %d", got, now, spent+300)
	}
	assertClaimCleared(t, r.owner, a.ID)
	assertRunEndedWithAudit(t, r.owner, runA.ID, string(domain.RunAdmitted), 2)
	if !taskBool(t, r.owner, `SELECT paused AND pause_reason = 'budget' FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
		t.Fatal("A is not paused budget after the reconcile")
	}
}

func TestFundReadmits(t *testing.T) {
	ctx := context.Background()

	t.Run("one slot free", func(t *testing.T) {
		r := newSlotRig(t)
		a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
		r.admitted(t, "Task B", domain.RunAdmitted)
		r.pausedBudget(t, a, runA)
		r.dropJobs(t)

		if err := taskapp.Fund(ctx, r.store, ownerAccess, a.ID, 1_000_000); err != nil {
			t.Fatalf("Fund = %v", err)
		}
		if !taskBool(t, r.owner, `SELECT NOT paused AND pause_reason IS NULL FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
			t.Fatal("A is still paused after Fund")
		}
		var newRun, state string
		if err := r.owner.QueryRow(ctx, `SELECT id::text, state FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, a.ID).Scan(&newRun, &state); err != nil {
			t.Fatalf("A live run: %v", err)
		}
		if newRun == runA.ID || state != string(domain.RunAdmitted) {
			t.Fatalf("A live run = %s (%s), want a new admitted run", newRun, state)
		}
		var jobs int
		var jobRun string
		var seq int
		if err := r.owner.QueryRow(ctx, `
			SELECT count(*), COALESCE(max(args->>'run_id'), ''), COALESCE(max((args->>'seq')::int), 0)
			FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, a.ID).Scan(&jobs, &jobRun, &seq); err != nil {
			t.Fatal(err)
		}
		if jobs != 1 || jobRun != newRun || seq != 1 {
			t.Fatalf("task_run jobs = %d run %s seq %d, want 1 run %s seq 1", jobs, jobRun, seq, newRun)
		}
	})

	t.Run("both slots taken", func(t *testing.T) {
		r := newSlotRig(t)
		a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
		b, _ := r.admitted(t, "Task B", domain.RunAdmitted)
		_, runC := r.admitted(t, "Task C", domain.RunQueued)
		r.pausedBudget(t, a, runA)
		if got := r.runState(t, runC.ID); got != string(domain.RunAdmitted) {
			t.Fatalf("C run = %s, want admitted", got)
		}
		r.dropJobs(t)

		if err := taskapp.Fund(ctx, r.store, ownerAccess, a.ID, 1_000_000); err != nil {
			t.Fatalf("Fund = %v", err)
		}
		var newRun string
		if err := r.owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'queued'`, a.ID).Scan(&newRun); err != nil {
			t.Fatalf("A queued run: %v", err)
		}
		if got := r.liveRuns(t, a.ID); got != 1 {
			t.Fatalf("A live runs = %d, want 1", got)
		}
		if got := taskInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, a.ID); got != 0 {
			t.Fatalf("task_run jobs for a queued run = %d, want 0", got)
		}

		r.fail(t, b.ID)
		r.sweep(t)
		if got := r.runState(t, newRun); got != string(domain.RunAdmitted) {
			t.Fatalf("A run after a later sweep = %s, want admitted", got)
		}
		if got := taskInt(t, r.owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1`, newRun); got != 1 {
			t.Fatalf("task_run jobs for the admitted run = %d, want 1", got)
		}
	})
}

// holdAdmission takes the owner admission lock in its own transaction and
// returns its backend pid and a release function.
func holdAdmission(t *testing.T, owner *pgxpool.Pool) (int32, func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := owner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = tx.Rollback(context.Background())
		}
	}
	t.Cleanup(release)
	return pid, release
}

// inOrder starts first, waits until it blocks on the held admission lock,
// starts second, waits until both block, then lets them run in that order.
func inOrder(t *testing.T, owner *pgxpool.Pool, first, second func() error) (error, error) {
	t.Helper()
	pid, release := holdAdmission(t, owner)
	errs := [2]chan error{make(chan error, 1), make(chan error, 1)}
	done := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	for i, op := range []func() error{first, second} {
		go func() {
			defer close(done[i])
			errs[i] <- op()
		}()
		waitUntilBlockedCount(t, owner, pid, i+1, done[i])
	}
	release()
	var out [2]error
	for i := range errs {
		select {
		case out[i] = <-errs[i]:
		case <-time.After(10 * time.Second):
			t.Fatalf("operation %d did not finish: deadlock", i+1)
		}
	}
	return out[0], out[1]
}

func TestFundRacesSweep(t *testing.T) {
	ctx := context.Background()
	sweep := func(r slotRig) func() error {
		return func() error {
			worker := postgres.SweepWorker{Store: r.store}
			return worker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}})
		}
	}
	fund := func(r slotRig, taskID string) func() error {
		return func() error { return taskapp.Fund(ctx, r.store, ownerAccess, taskID, 1_000_000) }
	}
	// A is paused on its budget with its admitted run not yet released.
	setup := func(t *testing.T) (slotRig, taskapp.Task, taskapp.Run) {
		r := newSlotRig(t)
		a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
		r.admitted(t, "Task B", domain.RunAdmitted)
		token := r.claim(t, a, runA)
		r.reserveRefused(t, a, token)
		r.release(t, a, token)
		return r, a, runA
	}

	t.Run("sweep then Fund", func(t *testing.T) {
		r, a, runA := setup(t)
		sweepErr, fundErr := inOrder(t, r.owner, sweep(r), fund(r, a.ID))
		if sweepErr != nil || fundErr != nil {
			t.Fatalf("sweep = %v, Fund = %v, want nil, nil", sweepErr, fundErr)
		}
		if got := r.runState(t, runA.ID); got != string(domain.RunEnded) {
			t.Fatalf("A first run = %s, want ended", got)
		}
		if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, a.ID); got != 1 {
			t.Fatalf("A admitted runs = %d, want 1", got)
		}
		if got := r.liveRuns(t, a.ID); got != 1 {
			t.Fatalf("A live runs = %d, want 1", got)
		}
	})

	t.Run("Fund then sweep", func(t *testing.T) {
		r, a, runA := setup(t)
		fundErr, sweepErr := inOrder(t, r.owner, fund(r, a.ID), sweep(r))
		if sweepErr != nil || fundErr != nil {
			t.Fatalf("sweep = %v, Fund = %v, want nil, nil", sweepErr, fundErr)
		}
		if got := r.runState(t, runA.ID); got != string(domain.RunAdmitted) {
			t.Fatalf("A run = %s, want admitted", got)
		}
		if got := r.liveRuns(t, a.ID); got != 1 {
			t.Fatalf("A live runs = %d, want 1", got)
		}
		if !taskBool(t, r.owner, `SELECT NOT paused FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
			t.Fatal("A is still paused")
		}
	})

	t.Run("Fund and Admit of another task", func(t *testing.T) {
		r := newSlotRig(t)
		a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
		r.admitted(t, "Task B", domain.RunAdmitted)
		r.pausedBudget(t, a, runA)
		d := createRunnerTaskWithAgent(t, r.owner, r.store, domain.Working, "Task D")
		var runD taskapp.Run
		fundErr, admitErr := inOrder(t, r.owner, fund(r, a.ID), func() error {
			var err error
			runD, err = taskapp.Admit(ctx, r.store, ownerAccess, d.ID, "")
			return err
		})
		if fundErr != nil || admitErr != nil {
			t.Fatalf("Fund = %v, Admit = %v, want nil, nil", fundErr, admitErr)
		}
		if got := taskInt(t, r.owner, `
			SELECT count(*) FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id
			WHERE task.owner_user_id = $1::uuid AND run.state = 'admitted'`, ownerUser); got != 2 {
			t.Fatalf("admitted runs = %d, want 2", got)
		}
		if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, a.ID); got != 1 {
			t.Fatalf("A admitted runs = %d, want 1", got)
		}
		if runD.State != domain.RunQueued {
			t.Fatalf("D run = %+v, want queued", runD)
		}
	})
}

func TestFundAwaitingParentBothOrders(t *testing.T) {
	ctx := context.Background()
	// pausedAwaiting is an awaiting parent paused on its budget by its last child.
	pausedAwaiting := func(t *testing.T) (awaitingRig, postgres.Store) {
		r := newAwaitingRig(t)
		store, _, stop := openRunnerSweepRig(t, r.owner)
		t.Cleanup(stop)
		r.failFirst(t)
		if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET spent = budget WHERE id = $1::uuid`, r.parent.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, r.children[1].ID, domain.Input{Kind: domain.Fail}); err != nil {
			t.Fatal(err)
		}
		if !taskBool(t, r.owner, `SELECT paused AND pause_reason = 'budget' AND awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("parent is not an awaiting task paused on its budget")
		}
		return r, store
	}
	sweep := func(t *testing.T, store postgres.Store) {
		t.Helper()
		worker := postgres.SweepWorker{Store: store}
		if err := worker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}}); err != nil {
			t.Fatalf("SweepWorker.Work = %v", err)
		}
	}
	fund := func(t *testing.T, store postgres.Store, taskID string) {
		t.Helper()
		if err := taskapp.Fund(ctx, store, ownerAccess, taskID, 1_000_000); err != nil {
			t.Fatalf("Fund = %v", err)
		}
	}
	want := func(t *testing.T, r awaitingRig) {
		t.Helper()
		if !taskBool(t, r.owner, `SELECT NOT paused AND NOT awaiting FROM tasks.tasks WHERE id = $1::uuid`, r.parent.ID) {
			t.Fatal("parent is paused or awaiting")
		}
		if got := r.parentRuns(t, domain.RunQueued) + r.parentRuns(t, domain.RunAdmitted); got != 1 {
			t.Fatalf("parent live runs = %d, want 1", got)
		}
	}

	t.Run("sweep before Fund", func(t *testing.T) {
		r, store := pausedAwaiting(t)
		sweep(t, store)
		if got := r.parentRuns(t, domain.RunQueued) + r.parentRuns(t, domain.RunAdmitted); got != 0 {
			t.Fatalf("paused parent live runs after the sweep = %d, want 0", got)
		}
		fund(t, store, r.parent.ID)
		want(t, r)
	})

	t.Run("Fund before sweep", func(t *testing.T) {
		r, store := pausedAwaiting(t)
		fund(t, store, r.parent.ID)
		sweep(t, store)
		want(t, r)
	})
}

func TestSweepReleaseFailureStillAdmits(t *testing.T) {
	ctx := context.Background()
	r := newSlotRig(t)
	a, runA := r.admitted(t, "Task A", domain.RunAdmitted)
	_, runB := r.admitted(t, "Task B", domain.RunAdmitted)
	_, runC := r.admitted(t, "Task C", domain.RunQueued)
	// A's claim expires while paused; the ledger lookup its release needs fails.
	token := r.claim(t, a, runA)
	r.reserveRefused(t, a, token)
	insertTaskLedger(t, r.owner, a.ID, token, 300)
	for _, stmt := range []string{
		`UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = '` + a.ID + `'::uuid`,
		`REVOKE EXECUTE ON FUNCTION gateway.task_ledger_totals(uuid, uuid) FROM upmo_runner`,
	} {
		if _, err := r.owner.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	endRunnerRunFixture(t, r.owner, runB.ID)

	worker := postgres.SweepWorker{Store: r.store}
	if err := worker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}}); err == nil {
		t.Fatal("SweepWorker.Work = nil, want the release error so River retries")
	}
	if got := r.runState(t, runC.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("C run = %s, want admitted", got)
	}
	if got := r.runState(t, runA.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("A run = %s, want admitted", got)
	}
}
