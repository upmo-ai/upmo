//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestVerifyingRunnerLifecycle(t *testing.T) {
	t.Run("retains slot until End", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		scriptVerifierTurns(t, store, task, run)("task_done", verifierTestResult, 100)
		if got := taskStatus(t, owner, task.ID); got != string(domain.Verifying) {
			t.Fatalf("status=%s, want Verifying", got)
		}
		if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id=$1::uuid`, run.ID); got != string(domain.RunAdmitted) {
			t.Fatalf("verifier run state=%s, want admitted", got)
		}
		second := createRunnerTaskWithAgent(t, owner, store, domain.Working, "Second task")
		if secondRun, err := taskapp.Admit(ctx, store, ownerAccess, second.ID, ""); err != nil || secondRun.State != domain.RunAdmitted {
			t.Fatalf("second admission=%+v err=%v, want admitted", secondRun, err)
		}
		third := createRunnerTaskWithAgent(t, owner, store, domain.Working, "Third task")
		if thirdRun, err := taskapp.Admit(ctx, store, ownerAccess, third.ID, ""); err != nil || thirdRun.State != domain.RunQueued {
			t.Fatalf("third admission=%+v err=%v, want queued", thirdRun, err)
		}
		if _, err := taskapp.EndTask(ctx, store, nil, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
		if !taskBool(t, owner, `SELECT status='Verifying' AND paused AND pause_reason='ended' FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatal("End did not leave the Verifying task paused with reason ended")
		}
	})
	t.Run("Wake and Fund", testVerifyingRunnerResume)
	t.Run("lost access", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		prepareVerifierFixture(t, owner, store, task, true, true)
		if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at=now() WHERE id=$1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		worker := postgres.TaskRunWorker{Store: store}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status=%s, want Failed", got)
		}
		if got := taskText(t, owner, `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != domain.CauseAccess {
			t.Fatalf("cause=%q, want access", got)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
		assertClaimCleared(t, owner, task.ID)
	})
}

func assertRunEndedWithAudit(t *testing.T, owner *pgxpool.Pool, runID, wantFrom string, wantSeq int) {
	t.Helper()
	ctx := context.Background()

	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runID).Scan(&state); err != nil {
		t.Fatalf("query run state: %v", err)
	}
	if state != string(domain.RunEnded) {
		t.Fatalf("run %s state = %q, want %q", runID, state, domain.RunEnded)
	}

	var fromState, toState, input string
	if err := owner.QueryRow(ctx, `
		SELECT from_state, to_state, input
		FROM tasks.run_events
		WHERE run_id = $1::uuid AND seq = $2`, runID, wantSeq).Scan(&fromState, &toState, &input); err != nil {
		t.Fatalf("query run_events seq=%d: %v", wantSeq, err)
	}
	if fromState != wantFrom || toState != string(domain.RunEnded) || input != string(domain.RunEnd) {
		t.Fatalf("run_events seq=%d = (%q -> %q, %q), want (%q -> ended, end)", wantSeq, fromState, toState, input, wantFrom)
	}

	var auditCount int
	var targetType, outcome, credType, changesJSON string
	if err := owner.QueryRow(ctx, `
		SELECT count(*)
		FROM audit.pending
		WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, runID).Scan(&auditCount); err != nil {
		t.Fatalf("count task.run audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("task.run release audit count for %s = %d, want 1", runID, auditCount)
	}
	if err := owner.QueryRow(ctx, `
		SELECT target_type, outcome, credential_type, changes::text
		FROM audit.pending
		WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, runID).Scan(&targetType, &outcome, &credType, &changesJSON); err != nil {
		t.Fatalf("read task.run audit: %v", err)
	}
	if targetType != "run" || outcome != "success" || credType != "run" {
		t.Fatalf("audit metadata = (%q, %q, %q), want (run, success, run)", targetType, outcome, credType)
	}
	var parsed struct {
		Values map[string]struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"values"`
	}
	if err := json.Unmarshal([]byte(changesJSON), &parsed); err != nil {
		t.Fatalf("unmarshal audit changes: %v", err)
	}
	if got := parsed.Values["state"]; got.From != wantFrom || got.To != string(domain.RunEnded) {
		t.Fatalf("audit state change = %+v, want {%s -> ended}", got, wantFrom)
	}
}

func assertClaimCleared(t *testing.T, owner *pgxpool.Pool, taskID string) {
	t.Helper()
	var token, lease *string
	var reserved int64
	if err := owner.QueryRow(context.Background(), `
		SELECT claim_token::text, lease_until::text, reserved
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&token, &lease, &reserved); err != nil {
		t.Fatalf("query claim: %v", err)
	}
	if token != nil || lease != nil || reserved != 0 {
		t.Fatalf("claim not cleared: token=%v lease=%v reserved=%d", token, lease, reserved)
	}
}

func TestSlotReleaseRunnerCommitAndStatusWriters(t *testing.T) {
	ctx := context.Background()

	t.Run("submit_plan needing approval", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'always' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":1234,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"}]}]}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %q, want %q", got, domain.NeedsApproval)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
		assertClaimCleared(t, owner, task.ID)
		var settledAmount int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid`, task.ID).Scan(&settledAmount); err != nil {
			t.Fatalf("query settlement: %v", err)
		}
		if settledAmount != 1234 {
			t.Fatalf("settlement amount = %d, want 1234", settledAmount)
		}
		if spent := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); spent != 1234 {
			t.Fatalf("spent = %d, want 1234", spent)
		}
	})

	t.Run("task_done moves to Verifying", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":2500,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"done","detail":"finished"}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Verifying) {
			t.Fatalf("status = %q, want %q", got, domain.Verifying)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id=$1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
			t.Fatalf("verifying run state=%q err=%v, want admitted", runState, err)
		}
		assertClaimCleared(t, owner, task.ID)
		if settled := taskInt(t, owner, `SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid`, task.ID); settled != 2500 {
			t.Fatalf("settlement amount = %d, want 2500", settled)
		}
	})

	t.Run("no-tool second turn fails via applyRunnerFailure", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"text":"plain reply without tool call"}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 2, time.Now())); err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want %q", got, domain.Failed)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
		assertClaimCleared(t, owner, task.ID)
	})

	t.Run("FailRunner ends run and clears claim", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatalf("ClaimRun: %v", err)
		}
		if err := store.FailRunner(ctx, ownerAccess, task.ID, claim.Token, domain.CauseUnknown); err != nil {
			t.Fatalf("FailRunner: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want %q", got, domain.Failed)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
		assertClaimCleared(t, owner, task.ID)
	})

	t.Run("owner Fail via Transition ends run", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Fail}); err != nil {
			t.Fatalf("Fail transition: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want %q", got, domain.Failed)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
	})
}

func TestReleaseRunsSweepJobCount(t *testing.T) {
	ctx := context.Background()

	t.Run("one admitted run enqueues one task_sweep job", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Fail}); err != nil {
			t.Fatalf("Fail transition: %v", err)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)

		var count int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("task_sweep job count = %d, want 1", count)
		}
		var userID, queue string
		var maxAttempts int
		if err := owner.QueryRow(ctx, `
			SELECT args->>'user_id', queue, max_attempts
			FROM platform.river_job
			WHERE kind = 'task_sweep'`).Scan(&userID, &queue, &maxAttempts); err != nil {
			t.Fatal(err)
		}
		if userID != ownerUser || queue != taskapp.RunQueue || maxAttempts != 25 {
			t.Fatalf("sweep job = (user=%q queue=%q max_attempts=%d), want (%q, %q, 25)", userID, queue, maxAttempts, ownerUser, taskapp.RunQueue)
		}
	})

	t.Run("two admitted runs on one task enqueue one task_sweep job", func(t *testing.T) {
		owner, store, task, run1, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		run2, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatalf("second Admit: %v", err)
		}
		if run2.State != domain.RunAdmitted {
			t.Fatalf("second run state = %q, want admitted", run2.State)
		}
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Fail}); err != nil {
			t.Fatalf("Fail transition: %v", err)
		}
		assertRunEndedWithAudit(t, owner, run1.ID, string(domain.RunAdmitted), 2)
		assertRunEndedWithAudit(t, owner, run2.ID, string(domain.RunAdmitted), 2)

		if count := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, ownerUser); count != 1 {
			t.Fatalf("task_sweep job count = %d, want 1", count)
		}
	})

	t.Run("only queued run released enqueues zero task_sweep jobs", func(t *testing.T) {
		owner, store, _, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		task2 := reach(t, store, "Second admitted slot", domain.Working)
		if r2, err := taskapp.Admit(ctx, store, ownerAccess, task2.ID, ""); err != nil || r2.State != domain.RunAdmitted {
			t.Fatalf("task2 admit = %+v %v", r2, err)
		}
		task3 := reach(t, store, "Queued only task", domain.Working)
		queuedRun, err := taskapp.Admit(ctx, store, ownerAccess, task3.ID, "")
		if err != nil || queuedRun.State != domain.RunQueued {
			t.Fatalf("task3 admit = %+v %v", queuedRun, err)
		}
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task3.ID, domain.Input{Kind: domain.Fail}); err != nil {
			t.Fatalf("Fail task3: %v", err)
		}
		assertRunEndedWithAudit(t, owner, queuedRun.ID, string(domain.RunQueued), 2)
		if count := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, ownerUser); count != 0 {
			t.Fatalf("task_sweep job count = %d, want 0", count)
		}
	})
}

type slotLazyEnqueuer struct {
	mu     sync.Mutex
	client *jobs.Client
}

func (l *slotLazyEnqueuer) set(c *jobs.Client) {
	l.mu.Lock()
	l.client = c
	l.mu.Unlock()
}

func (l *slotLazyEnqueuer) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	l.mu.Lock()
	c := l.client
	l.mu.Unlock()
	if c == nil {
		return nil, errors.New("lazy enqueuer not initialized")
	}
	return c.InsertTx(ctx, tx, args, opts)
}

func setSessionAccessTx(ctx context.Context, tx pgx.Tx, access taskapp.Access) error {
	teams := access.Teams
	if teams == "" {
		teams = "{}"
	}
	sv := access.SharedView
	if sv == "" {
		sv = "{}"
	}
	se := access.SharedEdit
	if se == "" {
		se = "{}"
	}
	_, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', $3, true),
		       set_config('upmo.shared_view', $4, true),
		       set_config('upmo.shared_edit', $5, true)`,
		access.UserID, access.Allow, teams, sv, se)
	return err
}

func assertPgCodeMsg(t *testing.T, err error, code, msg string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code || pgErr.Message != msg {
		t.Fatalf("err = %v (code=%v msg=%v), want (%s, %q)", err, pgErr, func() string {
			if pgErr != nil {
				return pgErr.Message
			}
			return ""
		}(), code, msg)
	}
}

func openRunnerSweepRig(t *testing.T, owner *pgxpool.Pool) (postgres.Store, *jobs.Client, func()) {
	t.Helper()
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	lazy := &slotLazyEnqueuer{}
	store := postgres.Store{
		Pool:        pgtest.App(t, owner),
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    lazy,
		RunnerReady: func() bool { return true },
	}
	workers := river.NewWorkers()
	taskapp.AddRunWorker(workers, wakeTestRunner{})
	postgres.AddSweepWorker(workers, store)
	client, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(taskapp.RunQueue, 1))
	if err != nil {
		t.Fatal(err)
	}
	lazy.set(client)
	stop := func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	}
	return store, client, stop
}

func TestReleaseRunsAccessStatusRepeatAndFence(t *testing.T) {
	ctx := context.Background()

	t.Run("shared editor Fail succeeds without RunnerReady", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		editor := taskapp.Access{
			UserID:     otherUser,
			Allow:      otherAccess.Allow,
			SharedView: "{" + task.ID + "}",
			SharedEdit: "{" + task.ID + "}",
		}
		got, err := taskapp.ApplyTransition(ctx, store, editor, task.ID, domain.Input{Kind: domain.Fail})
		if err != nil || got.Status != domain.Failed {
			t.Fatalf("editor Fail = %+v, %v, want Failed", got, err)
		}
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
	})

	t.Run("unauthorized callers NULL fence Working status and repeat call", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := reach(t, store, "Release auth check", domain.Working)
		markTaskRunnerOwned(t, owner, task.ID)
		run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}

		// Working task call fails with tasks: slot and leaves run admitted.
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			var runID, fromState string
			err := tx.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.release_runs($1::uuid, true)`, task.ID).Scan(&runID, &fromState)
			assertPgCodeMsg(t, err, "P0001", "tasks: slot")
		})
		var liveState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&liveState); err != nil {
			t.Fatal(err)
		}
		if liveState != string(domain.RunAdmitted) {
			t.Fatalf("run state after Working release_runs = %q, want admitted", liveState)
		}

		// Rollback-only tx stages a Needs approval task with a live admitted run (constraint triggers deferred).
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 3, 'Working', 'Needs approval', 'hold', 'core')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status = 'Needs approval' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}

		unauthorized := []struct {
			name   string
			access taskapp.Access
		}{
			{"member without edit", otherAccess},
			{"manager without edit", taskapp.Access{UserID: otherUser, Allow: "members:manage,settings:manage,task:view,task:edit"}},
			{"admin without edit", adminAccess},
		}
		for _, tc := range unauthorized {
			sp, err := tx.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sp.Exec(ctx, `SET LOCAL ROLE upmo_app`); err != nil {
				t.Fatal(err)
			}
			if err := setSessionAccessTx(ctx, sp, tc.access); err != nil {
				t.Fatal(err)
			}
			var gotID, gotFrom string
			err = sp.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.release_runs($1::uuid, true)`, task.ID).Scan(&gotID, &gotFrom)
			assertPgCodeMsg(t, err, "P0001", "tasks: slot")
			if err := sp.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var st string
			if err := tx.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&st); err != nil {
				t.Fatal(err)
			}
			if st != string(domain.RunAdmitted) {
				t.Fatalf("%s call changed run state to %q", tc.name, st)
			}
		}

		// NULL fence raises tasks: slot.
		spNull, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spNull.Exec(ctx, `SET LOCAL ROLE upmo_app`); err != nil {
			t.Fatal(err)
		}
		if err := setSessionAccessTx(ctx, spNull, ownerAccess); err != nil {
			t.Fatal(err)
		}
		var dummyID, dummyFrom string
		err = spNull.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.release_runs($1::uuid, NULL)`, task.ID).Scan(&dummyID, &dummyFrom)
		assertPgCodeMsg(t, err, "P0001", "tasks: slot")
		if err := spNull.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		// Owner settings succeed, ending the run, and a second call returns 0 rows.
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE upmo_app`); err != nil {
			t.Fatal(err)
		}
		if err := setSessionAccessTx(ctx, tx, ownerAccess); err != nil {
			t.Fatal(err)
		}
		var relID, relFrom string
		if err := tx.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.release_runs($1::uuid, true)`, task.ID).Scan(&relID, &relFrom); err != nil {
			t.Fatalf("owner release_runs = %v", err)
		}
		if relID != run.ID || relFrom != string(domain.RunAdmitted) {
			t.Fatalf("released = (%s, %s), want (%s, admitted)", relID, relFrom, run.ID)
		}
		rows, err := tx.Query(ctx, `SELECT run_id::text, from_state FROM tasks.release_runs($1::uuid, true)`, task.ID)
		if err != nil {
			t.Fatalf("second release_runs = %v", err)
		}
		defer rows.Close()
		if rows.Next() {
			t.Fatal("second release_runs returned a row, want 0 rows")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("runner role audit policy allows admitted queued and ended and refuses other states", func(t *testing.T) {
		owner, _, _, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		asRole(t, owner, "upmo_runner", ownerAccess, false, func(tx pgx.Tx) {
			for _, to := range []string{string(domain.RunAdmitted), string(domain.RunQueued), string(domain.RunEnded)} {
				err := audit.Record(audit.WithRunner(ctx, audit.CredentialRun), tx, audit.Event{
					Action:   audit.TaskRun,
					Outcome:  audit.Success,
					TargetID: run.ID,
					Changes: audit.Changes{
						Fields: []string{"state"},
						Values: map[string]audit.Change{"state": {From: string(domain.RunQueued), To: to}},
					},
				})
				if err != nil {
					t.Fatalf("runner task.run -> %s err = %v, want nil", to, err)
				}
			}
			err := audit.Record(audit.WithRunner(ctx, audit.CredentialRun), tx, audit.Event{
				Action:   audit.TaskRun,
				Outcome:  audit.Success,
				TargetID: run.ID,
				Changes: audit.Changes{
					Fields: []string{"state"},
					Values: map[string]audit.Change{"state": {From: string(domain.RunQueued), To: "canceled"}},
				},
			})
			if sqlState(err) != "42501" {
				t.Fatalf("runner task.run -> canceled err = %v (code %s), want 42501", err, sqlState(err))
			}
		})
	})

	t.Run("fence clears claim and reserved and fences CommitSettledRunnerTurn", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatalf("ClaimRun: %v", err)
		}
		if err := store.Reserve(ctx, ownerAccess, task.ID, claim.Token, 500); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if _, err := store.Request(ctx, ownerAccess, task.ID, domain.Ask{
			Tool: "bash", Reason: domain.ReasonAsk, Action: "Run tool",
		}); err != nil {
			t.Fatalf("Request: %v", err)
		}
		assertClaimCleared(t, owner, task.ID)
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)

		turnStore := postgres.TaskTurnStore{
			Store:      store,
			Scope:      agentloop.AccessScope{UserID: ownerUser, Allow: ownerAccess.Allow, ObjectID: task.ID},
			ClaimToken: claim.Token,
		}
		_, err = turnStore.CommitSettledRunnerTurn(ctx, agentloop.TurnCommit{
			UserID:       ownerUser,
			ObjectID:     task.ID,
			RunID:        run.ID,
			SeqStart:     1,
			CostMicroUSD: 100,
			Messages:     []agentloop.Message{{Role: agentloop.RoleAssistant, Text: "late turn"}},
		})
		if !errors.Is(err, taskapp.ErrFenced) {
			t.Fatalf("CommitSettledRunnerTurn after Request fence = %v, want ErrFenced", err)
		}
	})
}

func waitForSweepCompleted(t *testing.T, owner *pgxpool.Pool, userID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending int
		if err := owner.QueryRow(context.Background(), `
			SELECT count(*) FROM platform.river_job
			WHERE kind = 'task_sweep' AND args->>'user_id' = $1 AND state <> 'completed'`, userID).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		var total int
		if err := owner.QueryRow(context.Background(), `
			SELECT count(*) FROM platform.river_job
			WHERE kind = 'task_sweep' AND args->>'user_id' = $1 AND state = 'completed'`, userID).Scan(&total); err != nil {
			t.Fatal(err)
		}
		if total > 0 && pending == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task_sweep job completion for user %s", userID)
}

func createRunnerWorkingTask(t *testing.T, owner *pgxpool.Pool, store postgres.Store, goal string) taskapp.Task {
	t.Helper()
	task := reach(t, store, goal, domain.Working)
	markTaskRunnerOwned(t, owner, task.ID)
	return task
}

func endRunnerRunFixture(t *testing.T, owner *pgxpool.Pool, runID string) {
	t.Helper()
	ctx := context.Background()
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var taskID, state string
	if err := tx.QueryRow(ctx, `SELECT task_id::text, state FROM tasks.runs WHERE id = $1::uuid FOR UPDATE`, runID).Scan(&taskID, &state); err != nil {
		t.Fatal(err)
	}
	if state == string(domain.RunQueued) || state == string(domain.RunAdmitted) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			SELECT $1::uuid,
			       COALESCE((SELECT MAX(seq) FROM tasks.run_events WHERE run_id = $1::uuid), 0) + 1,
			       $2, 'ended', 'end'`, runID, state); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.runs SET state = 'ended' WHERE id = $1::uuid`, runID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE tasks.tasks
		SET claim_token = NULL, lease_until = NULL, reserved = 0
		WHERE id = $1::uuid
		  AND (claim_token IS NOT NULL OR lease_until IS NOT NULL OR reserved <> 0)`, taskID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSweepAdmitsOldestAndEnqueuesExactRun(t *testing.T) {
	ctx := context.Background()

	t.Run("sweep admits C with seq turn_seq+1 and leaves D queued", func(t *testing.T) {
		owner := up(t)
		store, client, stop := openRunnerSweepRig(t, owner)
		defer stop()

		taskA := createRunnerWorkingTask(t, owner, store, "Task A")
		taskB := createRunnerWorkingTask(t, owner, store, "Task B")
		taskC := createRunnerWorkingTask(t, owner, store, "Task C")
		taskD := createRunnerWorkingTask(t, owner, store, "Task D")

		runA, err := taskapp.Admit(ctx, store, ownerAccess, taskA.ID, "")
		if err != nil || runA.State != domain.RunAdmitted {
			t.Fatalf("admit A = %+v, %v", runA, err)
		}
		runB, err := taskapp.Admit(ctx, store, ownerAccess, taskB.ID, "")
		if err != nil || runB.State != domain.RunAdmitted {
			t.Fatalf("admit B = %+v, %v", runB, err)
		}
		runC, err := taskapp.Admit(ctx, store, ownerAccess, taskC.ID, "")
		if err != nil || runC.State != domain.RunQueued {
			t.Fatalf("admit C = %+v, %v", runC, err)
		}
		runD, err := taskapp.Admit(ctx, store, ownerAccess, taskD.ID, "")
		if err != nil || runD.State != domain.RunQueued {
			t.Fatalf("admit D = %+v, %v", runD, err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.runs SET turn_seq = 3 WHERE id = $1::uuid`, runC.ID); err != nil {
			t.Fatal(err)
		}

		if err := client.Start(ctx); err != nil {
			t.Fatal(err)
		}

		if _, err := store.Request(ctx, ownerAccess, taskA.ID, domain.Ask{
			Tool: "bash", Reason: domain.ReasonAsk, Action: "Approve A",
		}); err != nil {
			t.Fatalf("Request A: %v", err)
		}

		waitForSweepCompleted(t, owner, ownerUser)

		var stateC, stateD string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&stateC); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runD.ID).Scan(&stateD); err != nil {
			t.Fatal(err)
		}
		if stateC != string(domain.RunAdmitted) {
			t.Fatalf("run C state = %q, want admitted", stateC)
		}
		if stateD != string(domain.RunQueued) {
			t.Fatalf("run D state = %q, want queued", stateD)
		}

		var jobCount int
		var gotRunID, gotUserID string
		var gotSeq int
		if err := owner.QueryRow(ctx, `
			SELECT count(*), COALESCE(max(args->>'run_id'), ''), COALESCE(max((args->>'seq')::int), 0), COALESCE(max(args->>'user_id'), '')
			FROM platform.river_job
			WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskC.ID).Scan(&jobCount, &gotRunID, &gotSeq, &gotUserID); err != nil {
			t.Fatal(err)
		}
		if jobCount != 1 || gotRunID != runC.ID || gotSeq != 4 || gotUserID != ownerUser {
			t.Fatalf("task_run job for C = count:%d run:%s seq:%d user:%s, want count:1 run:%s seq:4 user:%s",
				jobCount, gotRunID, gotSeq, gotUserID, runC.ID, ownerUser)
		}

		var auditCount int
		if err := owner.QueryRow(ctx, `
			SELECT count(*)
			FROM audit.pending
			WHERE action = 'task.run'
			  AND target_id = $1
			  AND changes #>> '{values,state,from}' = 'queued'
			  AND changes #>> '{values,state,to}' = 'admitted'`, runC.ID).Scan(&auditCount); err != nil {
			t.Fatal(err)
		}
		if auditCount != 1 {
			t.Fatalf("task.run queued->admitted audit count for C = %d, want 1", auditCount)
		}
	})

	t.Run("older queued run promoted on task with newer admitted run targets promoted run id", func(t *testing.T) {
		owner := up(t)
		store, client, stop := openRunnerSweepRig(t, owner)
		defer stop()

		taskY := createRunnerWorkingTask(t, owner, store, "Task Y")
		taskZ := createRunnerWorkingTask(t, owner, store, "Task Z")
		taskX := createRunnerWorkingTask(t, owner, store, "Task X")

		runY, err := taskapp.Admit(ctx, store, ownerAccess, taskY.ID, "")
		if err != nil || runY.State != domain.RunAdmitted {
			t.Fatalf("admit Y = %+v, %v", runY, err)
		}
		runZ, err := taskapp.Admit(ctx, store, ownerAccess, taskZ.ID, "")
		if err != nil || runZ.State != domain.RunAdmitted {
			t.Fatalf("admit Z = %+v, %v", runZ, err)
		}
		runOld, err := taskapp.Admit(ctx, store, ownerAccess, taskX.ID, "")
		if err != nil || runOld.State != domain.RunQueued {
			t.Fatalf("admit X old = %+v, %v", runOld, err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.runs SET turn_seq = 2 WHERE id = $1::uuid`, runOld.ID); err != nil {
			t.Fatal(err)
		}
		endRunnerRunFixture(t, owner, runY.ID)
		endRunnerRunFixture(t, owner, runZ.ID)
		runNew, err := taskapp.Admit(ctx, store, ownerAccess, taskX.ID, "")
		if err != nil || runNew.State != domain.RunAdmitted {
			t.Fatalf("admit X new = %+v, %v", runNew, err)
		}
		if _, err := owner.Exec(ctx, `DELETE FROM platform.river_job`); err != nil {
			t.Fatal(err)
		}

		if err := client.Start(ctx); err != nil {
			t.Fatal(err)
		}
		args := taskapp.SweepJobArgs{UserID: ownerUser}
		opts := args.InsertOpts()
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.InsertTx(ctx, tx, args, &opts); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		waitForSweepCompleted(t, owner, ownerUser)

		var oldState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runOld.ID).Scan(&oldState); err != nil {
			t.Fatal(err)
		}
		if oldState != string(domain.RunAdmitted) {
			t.Fatalf("runOld state = %q, want admitted", oldState)
		}

		var gotRunID string
		var gotSeq int
		if err := owner.QueryRow(ctx, `
			SELECT args->>'run_id', (args->>'seq')::int
			FROM platform.river_job
			WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskX.ID).Scan(&gotRunID, &gotSeq); err != nil {
			t.Fatalf("query task_run job for X: %v", err)
		}
		if gotRunID != runOld.ID || gotSeq != 3 {
			t.Fatalf("task_run job = (run_id=%s, seq=%d), want (run_id=%s, seq=3) [newer admitted was %s]",
				gotRunID, gotSeq, runOld.ID, runNew.ID)
		}
	})

	t.Run("sweep waits for in-flight owner admission lock before listing queued runs", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()

		taskA := createRunnerWorkingTask(t, owner, store, "Lock sweep A")
		taskB := createRunnerWorkingTask(t, owner, store, "Lock sweep B")
		taskC := createRunnerWorkingTask(t, owner, store, "Lock sweep C")

		runA, err := taskapp.Admit(ctx, store, ownerAccess, taskA.ID, "")
		if err != nil || runA.State != domain.RunAdmitted {
			t.Fatalf("admit A = %+v, %v", runA, err)
		}
		runB, err := taskapp.Admit(ctx, store, ownerAccess, taskB.ID, "")
		if err != nil || runB.State != domain.RunAdmitted {
			t.Fatalf("admit B = %+v, %v", runB, err)
		}

		raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		t1, err := owner.BeginTx(raceCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = t1.Rollback(context.Background()) }()
		var t1PID int32
		if err := t1.QueryRow(raceCtx, `SELECT pg_backend_pid()`).Scan(&t1PID); err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Exec(raceCtx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
			t.Fatal(err)
		}
		var runCID string
		if err := t1.QueryRow(raceCtx, `
			INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, taskC.ID).Scan(&runCID); err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Exec(raceCtx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runCID); err != nil {
			t.Fatal(err)
		}

		sweepWorker := postgres.SweepWorker{Store: store}
		sweepErrCh := make(chan error, 1)
		sweepDone := make(chan struct{})
		go func() {
			defer close(sweepDone)
			sweepErrCh <- sweepWorker.Work(raceCtx, &river.Job[taskapp.SweepJobArgs]{
				Args: taskapp.SweepJobArgs{UserID: ownerUser},
			})
		}()

		waiterPID := waitUntilBlocked(t, owner, t1PID, "advisory", sweepDone)
		var ungrantedAdv int
		if err := owner.QueryRow(raceCtx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = $1 AND NOT granted`, waiterPID).Scan(&ungrantedAdv); err != nil {
			t.Fatal(err)
		}
		if ungrantedAdv != 1 {
			t.Fatalf("waiting advisory locks for pid %d = %d, want 1", waiterPID, ungrantedAdv)
		}

		endRunnerRunFixture(t, owner, runA.ID)
		if err := t1.Commit(raceCtx); err != nil {
			t.Fatalf("T1 commit: %v", err)
		}

		select {
		case err := <-sweepErrCh:
			if err != nil {
				t.Fatalf("SweepWorker.Work = %v", err)
			}
		case <-raceCtx.Done():
			t.Fatalf("SweepWorker.Work timed out: %v", raceCtx.Err())
		}

		var stateC string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runCID).Scan(&stateC); err != nil {
			t.Fatal(err)
		}
		if stateC != string(domain.RunAdmitted) {
			t.Fatalf("run C state = %q, want admitted", stateC)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1`, runCID); jobsCount != 1 {
			t.Fatalf("task_run jobs for C = %d, want 1", jobsCount)
		}
	})
}

type failingEnqueuer struct {
	err error
}

func (f failingEnqueuer) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, f.err
}

func TestSweepWorkerAccessAndBadInput(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()

	worker := postgres.SweepWorker{Store: store}

	t.Run("bad user id returns JobCancel", func(t *testing.T) {
		err := worker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: "not-a-uuid"},
		})
		var cancel *river.JobCancelError
		if !errors.As(err, &cancel) {
			t.Fatalf("Work(bad user id) = %v, want river.JobCancelError", err)
		}
	})

	taskA := createRunnerWorkingTask(t, owner, store, "Sweep access A")
	taskB := createRunnerWorkingTask(t, owner, store, "Sweep access B")
	taskC := createRunnerWorkingTask(t, owner, store, "Sweep access C")
	runA, err := taskapp.Admit(ctx, store, ownerAccess, taskA.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskapp.Admit(ctx, store, ownerAccess, taskB.ID, ""); err != nil {
		t.Fatal(err)
	}
	runC, err := taskapp.Admit(ctx, store, ownerAccess, taskC.ID, "")
	if err != nil || runC.State != domain.RunQueued {
		t.Fatalf("admit C = %+v, %v", runC, err)
	}
	endRunnerRunFixture(t, owner, runA.ID)

	t.Run("active owner with viewer role fails queued task with access", func(t *testing.T) {
		subOwner := up(t)
		subStore, _, subStop := openRunnerSweepRig(t, subOwner)
		defer subStop()
		subWorker := postgres.SweepWorker{Store: subStore}
		subA := createRunnerWorkingTask(t, subOwner, subStore, "Sweep viewer A")
		subB := createRunnerWorkingTask(t, subOwner, subStore, "Sweep viewer B")
		subC := createRunnerWorkingTask(t, subOwner, subStore, "Sweep viewer C")
		subRunA, err := taskapp.Admit(ctx, subStore, ownerAccess, subA.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.Admit(ctx, subStore, ownerAccess, subB.ID, ""); err != nil {
			t.Fatal(err)
		}
		subRunC, err := taskapp.Admit(ctx, subStore, ownerAccess, subC.ID, "")
		if err != nil || subRunC.State != domain.RunQueued {
			t.Fatalf("admit C = %+v, %v", subRunC, err)
		}
		endRunnerRunFixture(t, subOwner, subRunA.ID)

		if _, err := subOwner.Exec(ctx, `
			UPDATE identity.users
			SET role_id = (SELECT id FROM identity.roles WHERE key = 'viewer')
			WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		if err := subWorker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		}); err != nil {
			t.Fatalf("Work(viewer owner) = %v, want nil", err)
		}
		var state, status, cause string
		if err := subOwner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, subRunC.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != string(domain.RunEnded) {
			t.Fatalf("run C state = %q, want ended", state)
		}
		if err := subOwner.QueryRow(ctx, `SELECT status, cause FROM tasks.tasks WHERE id = $1::uuid`, subC.ID).Scan(&status, &cause); err != nil {
			t.Fatal(err)
		}
		if status != string(domain.Failed) || cause != domain.CauseAccess {
			t.Fatalf("task C (status, cause) = (%q, %q), want (Failed, access)", status, cause)
		}
	})

	t.Run("inactive owner fails queued Verifying task with access", func(t *testing.T) {
		subOwner := up(t)
		subStore, _, subStop := openRunnerSweepRig(t, subOwner)
		defer subStop()
		subWorker := postgres.SweepWorker{Store: subStore}
		subA := createRunnerWorkingTask(t, subOwner, subStore, "Sweep inactive A")
		subB := createRunnerWorkingTask(t, subOwner, subStore, "Sweep inactive B")
		subC := createRunnerWorkingTask(t, subOwner, subStore, "Sweep inactive C")
		subRunA, err := taskapp.Admit(ctx, subStore, ownerAccess, subA.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.Admit(ctx, subStore, ownerAccess, subB.ID, ""); err != nil {
			t.Fatal(err)
		}
		subRunC, err := taskapp.Admit(ctx, subStore, ownerAccess, subC.ID, "")
		if err != nil || subRunC.State != domain.RunQueued {
			t.Fatalf("admit C = %+v, %v", subRunC, err)
		}
		prepareVerifierFixture(t, subOwner, subStore, subC, true, true)
		endRunnerRunFixture(t, subOwner, subRunA.ID)

		if _, err := subOwner.Exec(ctx, `
			UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		if err := subWorker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		}); err != nil {
			t.Fatalf("Work(disabled owner) = %v, want nil", err)
		}
		var state, status, cause string
		if err := subOwner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, subRunC.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != string(domain.RunEnded) {
			t.Fatalf("run C state = %q, want ended", state)
		}
		if err := subOwner.QueryRow(ctx, `SELECT status, cause FROM tasks.tasks WHERE id = $1::uuid`, subC.ID).Scan(&status, &cause); err != nil {
			t.Fatal(err)
		}
		if status != string(domain.Failed) || cause != domain.CauseAccess {
			t.Fatalf("task C (status, cause) = (%q, %q), want (Failed, access)", status, cause)
		}

		missingID := uuid.NewString()
		if err := subWorker.Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: missingID},
		}); err != nil {
			t.Fatalf("Work(missing owner) = %v, want nil", err)
		}
	})

	t.Run("nil Enqueuer returns error and leaves candidate queued", func(t *testing.T) {
		nilStore := store
		nilStore.Enqueuer = nil
		err := (postgres.SweepWorker{Store: nilStore}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		})
		if err == nil {
			t.Fatalf("Work(nil Enqueuer) = nil, want error")
		}
		var state string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != string(domain.RunQueued) {
			t.Fatalf("run C state = %q, want queued", state)
		}
	})

	t.Run("enqueuer InsertTx error returns error, leaves candidate queued, and writes no audit row", func(t *testing.T) {
		errStore := store
		errStore.Enqueuer = failingEnqueuer{err: errors.New("enqueue boom")}
		err := (postgres.SweepWorker{Store: errStore}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		})
		if err == nil {
			t.Fatalf("Work(failing Enqueuer) = nil, want error")
		}
		var state string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != string(domain.RunQueued) {
			t.Fatalf("run C state = %q, want queued", state)
		}
		var auditCount int
		if err := owner.QueryRow(ctx, `
			SELECT count(*)
			FROM audit.pending
			WHERE action = 'task.run'
			  AND target_id = $1
			  AND changes #>> '{values,state,from}' = 'queued'
			  AND changes #>> '{values,state,to}' = 'admitted'`, runC.ID).Scan(&auditCount); err != nil {
			t.Fatal(err)
		}
		if auditCount != 0 {
			t.Fatalf("queued->admitted audit rows = %d, want 0", auditCount)
		}
	})
}

func TestRunSlotCheckTriggerAndConcurrency(t *testing.T) {
	ctx := context.Background()

	t.Run("tasks_run_slot rejects move to Needs approval with live run", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := createRunnerWorkingTask(t, owner, store, "Slot trigger tasks")
		if _, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 3, 'Working', 'Needs approval', 'hold', 'core')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status = 'Needs approval' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		assertPgCodeMsg(t, tx.Commit(ctx), "P0001", "tasks: slot")
	})

	t.Run("runs_slot allows admitted run insert on Verifying task", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := reach(t, store, "Slot trigger runs", domain.Verifying)
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var runID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted') RETURNING id::text`, task.ID).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			VALUES ($1::uuid, 1, '', 'admitted', 'admit')`, runID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("tasks_run_slot rejects runner-owned Needs approval to Working without live run", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := reach(t, store, "Slot trigger readmit", domain.NeedsApproval)
		markTaskRunnerOwned(t, owner, task.ID)
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 4, 'Needs approval', 'Working', 'resume', 'person')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status = 'Working' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		assertPgCodeMsg(t, tx.Commit(ctx), "P0001", "tasks: slot")
	})

	t.Run("two connections observe T2 commit waiting on T1 row lock then failing tasks: slot", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := createRunnerWorkingTask(t, owner, store, "Slot trigger two conn")

		raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		t1, err := owner.Begin(raceCtx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = t1.Rollback(context.Background()) }()
		var t1PID int32
		if err := t1.QueryRow(raceCtx, `SELECT pg_backend_pid()`).Scan(&t1PID); err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Exec(raceCtx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 3, 'Working', 'Needs approval', 'hold', 'core')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := t1.Exec(raceCtx, `UPDATE tasks.tasks SET status = 'Needs approval' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}

		t2ErrCh := make(chan error, 1)
		t2Done := make(chan struct{})
		go func() {
			defer close(t2Done)
			t2, err := owner.Begin(raceCtx)
			if err != nil {
				t2ErrCh <- err
				return
			}
			var runID string
			if err := t2.QueryRow(raceCtx, `
				INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, task.ID).Scan(&runID); err != nil {
				_ = t2.Rollback(context.Background())
				t2ErrCh <- err
				return
			}
			if _, err := t2.Exec(raceCtx, `
				INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
				VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID); err != nil {
				_ = t2.Rollback(context.Background())
				t2ErrCh <- err
				return
			}
			t2ErrCh <- t2.Commit(raceCtx)
		}()

		waiterPID := waitUntilBlocked(t, owner, t1PID, "", t2Done)
		var ungranted int
		if err := owner.QueryRow(raceCtx, `SELECT count(*) FROM pg_locks WHERE pid = $1 AND NOT granted`, waiterPID).Scan(&ungranted); err != nil {
			t.Fatal(err)
		}
		if ungranted == 0 {
			t.Fatalf("expected ungranted lock for waiting T2 pid %d", waiterPID)
		}

		if err := t1.Commit(raceCtx); err != nil {
			t.Fatalf("T1 commit = %v", err)
		}
		select {
		case err := <-t2ErrCh:
			assertPgCodeMsg(t, err, "P0001", "tasks: slot")
		case <-raceCtx.Done():
			t.Fatalf("T2 commit timed out: %v", raceCtx.Err())
		}
	})

	t.Run("run_slot_check rejects REPEATABLE READ status update at commit", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := createRunnerWorkingTask(t, owner, store, "Slot check isolation")

		tx, err := owner.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadWrite})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 3, 'Working', 'Verifying', 'advance', 'worker')`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status = 'Verifying' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		assertPgCodeMsg(t, tx.Commit(ctx), "P0001", "tasks: isolation")
	})
}

func setupPlanApprovalPending(t *testing.T, owner *pgxpool.Pool, store postgres.Store) (taskapp.Task, taskapp.Run, string) {
	t.Helper()
	ctx := context.Background()
	task := reach(t, store, "Plan approval task", domain.Planning)
	markTaskRunnerOwned(t, owner, task.ID)
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'always', flow = 'light', agent_id = $2::uuid WHERE id = $1::uuid`, task.ID, behaviorAgentID); err != nil {
		t.Fatal(err)
	}
	run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"}]}]}}]}}`
	worker, closeServer := taskRunnerForReply(t, store, reply)
	defer closeServer()
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("RunTaskTurn: %v", err)
	}
	var approvalID string
	if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending'`, task.ID).Scan(&approvalID); err != nil {
		t.Fatal(err)
	}
	return task, run, approvalID
}

func TestReadmitOnDecideAndTransition(t *testing.T) {
	ctx := context.Background()

	t.Run("plan approve admits new run and enqueues seq 1", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, oldRun, approvalID := setupPlanApprovalPending(t, owner, store)

		if _, err := store.Decide(ctx, ownerAccess, approvalID, domain.Approve); err != nil {
			t.Fatalf("Decide approve: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		var newRunID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID).Scan(&newRunID); err != nil {
			t.Fatalf("query new admitted run: %v", err)
		}
		if newRunID == oldRun.ID {
			t.Fatalf("reused old run id %s", newRunID)
		}
		var jobCount, seq int
		if err := owner.QueryRow(ctx, `
			SELECT count(*), COALESCE(max((args->>'seq')::int), 0)
			FROM platform.river_job
			WHERE kind = 'task_run' AND args->>'run_id' = $1`, newRunID).Scan(&jobCount, &seq); err != nil {
			t.Fatal(err)
		}
		if jobCount != 1 || seq != 1 {
			t.Fatalf("task_run job = (count=%d, seq=%d), want (1, 1)", jobCount, seq)
		}
	})

	t.Run("plan approve at cap queues new run with no job and decides approval", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, oldRun, approvalID := setupPlanApprovalPending(t, owner, store)

		other1 := createRunnerWorkingTask(t, owner, store, "Cap 1")
		other2 := createRunnerWorkingTask(t, owner, store, "Cap 2")
		if _, err := taskapp.Admit(ctx, store, ownerAccess, other1.ID, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.Admit(ctx, store, ownerAccess, other2.ID, ""); err != nil {
			t.Fatal(err)
		}

		decided, err := store.Decide(ctx, ownerAccess, approvalID, domain.Approve)
		if err != nil || decided.State != domain.ApprovalApproved {
			t.Fatalf("Decide at cap = %+v, %v", decided, err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		var newRunID, newState string
		if err := owner.QueryRow(ctx, `
			SELECT id::text, state FROM tasks.runs WHERE task_id = $1::uuid AND id <> $2::uuid`, task.ID, oldRun.ID).Scan(&newRunID, &newState); err != nil {
			t.Fatal(err)
		}
		if newState != string(domain.RunQueued) {
			t.Fatalf("new run state = %q, want queued", newState)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1`, newRunID); jobsCount != 0 {
			t.Fatalf("task_run jobs for queued run = %d, want 0", jobsCount)
		}
	})

	t.Run("plan deny moves to Planning with new admitted run", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, oldRun, approvalID := setupPlanApprovalPending(t, owner, store)

		if _, err := store.DecideWithInput(ctx, ownerAccess, approvalID, domain.Deny, "revise steps"); err != nil {
			t.Fatalf("Decide deny: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
			t.Fatalf("status = %q, want Planning", got)
		}
		var newRunID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID).Scan(&newRunID); err != nil {
			t.Fatal(err)
		}
		if newRunID == oldRun.ID {
			t.Fatalf("plan deny reused old run %s", newRunID)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1 AND args->>'seq' = '1'`, newRunID); jobsCount != 1 {
			t.Fatalf("task_run seq 1 jobs = %d, want 1", jobsCount)
		}
	})

	t.Run("connector deny on runner-owned task returns ErrRunnerOwned", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task := createRunnerWorkingTask(t, owner, store, "Connector deny")
		if _, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
		approval, err := store.Request(ctx, ownerAccess, task.ID, domain.Ask{
			Tool: "bash", Reason: domain.ReasonAsk, Action: "Run bash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Decide(ctx, ownerAccess, approval.ID, domain.Deny); !errors.Is(err, taskapp.ErrRunnerOwned) {
			t.Fatalf("connector deny = %v, want ErrRunnerOwned", err)
		}
		var state string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.approvals WHERE id = $1::uuid`, approval.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != string(domain.ApprovalPending) {
			t.Fatalf("approval state = %q, want pending", state)
		}
	})

	t.Run("RunnerReady false returns ErrRunnerUnavailable with nothing written", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, oldRun, approvalID := setupPlanApprovalPending(t, owner, store)

		store.RunnerReady = func() bool { return false }
		if _, err := store.Decide(ctx, ownerAccess, approvalID, domain.Approve); !errors.Is(err, taskapp.ErrRunnerUnavailable) {
			t.Fatalf("Decide with RunnerReady=false = %v, want ErrRunnerUnavailable", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %q, want Needs approval", got)
		}
		var approvalState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.approvals WHERE id = $1::uuid`, approvalID).Scan(&approvalState); err != nil {
			t.Fatal(err)
		}
		if approvalState != string(domain.ApprovalPending) {
			t.Fatalf("approval state = %q, want pending", approvalState)
		}
		var extraRuns int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND id <> $2::uuid`, task.ID, oldRun.ID).Scan(&extraRuns); err != nil {
			t.Fatal(err)
		}
		if extraRuns != 0 {
			t.Fatalf("extra runs = %d, want 0", extraRuns)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); jobsCount != 0 {
			t.Fatalf("task_run jobs = %d, want 0", jobsCount)
		}
	})

	t.Run("Transition owner Rework returns ErrRunnerOwned", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task := reach(t, store, "Rework unavailable", domain.Verifying)
		markTaskRunnerOwned(t, owner, task.ID)

		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Rework}); !errors.Is(err, taskapp.ErrRunnerOwned) {
			t.Fatalf("owner Rework = %v, want ErrRunnerOwned", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Verifying) {
			t.Fatalf("status = %q, want Verifying", got)
		}
		if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, task.ID); runs != 0 {
			t.Fatalf("runs = %d, want 0", runs)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); jobsCount != 0 {
			t.Fatalf("task_run jobs = %d, want 0", jobsCount)
		}
	})

	t.Run("Decide plan approve with Enqueuer nil and RunnerReady true returns ErrRunnerUnavailable", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, oldRun, approvalID := setupPlanApprovalPending(t, owner, store)

		store.Enqueuer = nil
		store.RunnerReady = func() bool { return true }
		if _, err := store.Decide(ctx, ownerAccess, approvalID, domain.Approve); !errors.Is(err, taskapp.ErrRunnerUnavailable) {
			t.Fatalf("Decide with Enqueuer=nil = %v, want ErrRunnerUnavailable", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %q, want Needs approval", got)
		}
		var approvalState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.approvals WHERE id = $1::uuid`, approvalID).Scan(&approvalState); err != nil {
			t.Fatal(err)
		}
		if approvalState != string(domain.ApprovalPending) {
			t.Fatalf("approval state = %q, want pending", approvalState)
		}
		var extraRuns int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND id <> $2::uuid`, task.ID, oldRun.ID).Scan(&extraRuns); err != nil {
			t.Fatal(err)
		}
		if extraRuns != 0 {
			t.Fatalf("extra runs = %d, want 0", extraRuns)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); jobsCount != 0 {
			t.Fatalf("task_run jobs = %d, want 0", jobsCount)
		}
	})

	t.Run("viewer Fail on runner-owned task returns ErrAccess without waiting on admission lock", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task := createRunnerWorkingTask(t, owner, store, "Viewer Fail lock")
		run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}

		probe, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Rollback(ctx) }()
		if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
			t.Fatal(err)
		}

		viewer := taskapp.Access{
			UserID:     otherUser,
			Allow:      "task:view",
			SharedView: "{" + task.ID + "}",
		}
		fastCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := taskapp.ApplyTransition(fastCtx, store, viewer, task.ID, domain.Input{Kind: domain.Fail}); !errors.Is(err, taskapp.ErrAccess) {
			t.Fatalf("viewer Fail while lock held = %v, want ErrAccess", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil {
			t.Fatal(err)
		}
		if runState != string(domain.RunAdmitted) {
			t.Fatalf("run state = %q, want admitted", runState)
		}
	})

	t.Run("Transition Resume re-admits for owner and Rework refuses shared editor", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()

		resumeTask := reach(t, store, "Runner resume", domain.NeedsApproval)
		markTaskRunnerOwned(t, owner, resumeTask.ID)
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, resumeTask.ID, domain.Input{Kind: domain.Resume}); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if got := taskStatus(t, owner, resumeTask.ID); got != string(domain.Working) {
			t.Fatalf("Resume status = %q, want Working", got)
		}
		var resumeRunID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, resumeTask.ID).Scan(&resumeRunID); err != nil {
			t.Fatalf("Resume run missing: %v", err)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1 AND args->>'seq' = '1'`, resumeRunID); jobsCount != 1 {
			t.Fatalf("Resume task_run jobs = %d, want 1", jobsCount)
		}

		reworkTask := reach(t, store, "Runner rework", domain.Verifying)
		markTaskRunnerOwned(t, owner, reworkTask.ID)
		editor := taskapp.Access{
			UserID:     otherUser,
			Allow:      otherAccess.Allow,
			SharedView: "{" + reworkTask.ID + "}",
			SharedEdit: "{" + reworkTask.ID + "}",
		}
		if _, err := taskapp.ApplyTransition(ctx, store, editor, reworkTask.ID, domain.Input{Kind: domain.Rework}); !errors.Is(err, taskapp.ErrRunnerOwned) {
			t.Fatalf("shared editor Rework = %v, want ErrRunnerOwned", err)
		}
		if got := taskStatus(t, owner, reworkTask.ID); got != string(domain.Verifying) {
			t.Fatalf("editor Rework status = %q, want Verifying", got)
		}
		if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, reworkTask.ID); runs != 0 {
			t.Fatalf("editor Rework created %d runs, want 0", runs)
		}
	})

	// questionPending opens a runner-owned task in from with an admitted run,
	// then asks one question through Request.
	questionPending := func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, from domain.Status) (taskapp.Task, taskapp.Run, string) {
		t.Helper()
		task := reach(t, store, "Question task", from)
		markTaskRunnerOwned(t, owner, task.ID)
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'never', flow = 'light', agent_id = $2::uuid WHERE id = $1::uuid`, task.ID, behaviorAgentID); err != nil {
			t.Fatal(err)
		}
		run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		approval, err := store.Request(ctx, ownerAccess, task.ID, domain.Ask{Tool: "ask_person", Reason: domain.ReasonQuestion, Action: "Which currency?"})
		if err != nil {
			t.Fatalf("Request question: %v", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status after question = %q, want Needs approval", got)
		}
		return task, run, approval.ID
	}

	t.Run("question approve on runner-owned re-admits to from_status", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, oldRun, approvalID := questionPending(t, owner, store, domain.Planning)

		decided, err := store.DecideWithInput(ctx, ownerAccess, approvalID, domain.Approve, "Use EUR")
		if err != nil || decided.State != domain.ApprovalApproved {
			t.Fatalf("DecideWithInput approve question = %+v, %v", decided, err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
			t.Fatalf("status = %q, want Planning", got)
		}
		if got := approvalState(t, owner, approvalID); got != string(domain.ApprovalApproved) {
			t.Fatalf("approval state = %q, want approved", got)
		}
		if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, approvalID); got != "Use EUR" {
			t.Fatalf("answer = %q, want Use EUR", got)
		}
		var newRunID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID).Scan(&newRunID); err != nil {
			t.Fatalf("new admitted run: %v", err)
		}
		if newRunID == oldRun.ID {
			t.Fatalf("reused old run id %s", newRunID)
		}
		if jobsCount := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1 AND args->>'seq' = '1'`, newRunID); jobsCount != 1 {
			t.Fatalf("task_run seq 1 jobs = %d, want 1", jobsCount)
		}
	})

	t.Run("bare Transition approve question returns ErrRunnerOwned", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, _, approvalID := questionPending(t, owner, store, domain.Working)
		events := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid`, task.ID)

		for _, kind := range []domain.Kind{domain.Approve, domain.Deny} {
			if _, err := store.Transition(ctx, ownerAccess, task.ID, domain.Input{Kind: kind, Reason: domain.ReasonQuestion, Body: "x"}); !errors.Is(err, taskapp.ErrRunnerOwned) {
				t.Fatalf("Transition(%s, question) = %v, want ErrRunnerOwned", kind, err)
			}
		}
		if got := approvalState(t, owner, approvalID); got != string(domain.ApprovalPending) {
			t.Fatalf("approval state = %q, want pending", got)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %q, want Needs approval", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid`, task.ID); got != events {
			t.Fatalf("task_events = %d, want %d", got, events)
		}
	})

	t.Run("writeguard approve on runner-owned returns ErrRunnerOwned", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task := createRunnerWorkingTask(t, owner, store, "Writeguard approve")
		if _, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
		approval, err := store.Request(ctx, ownerAccess, task.ID, domain.Ask{Tool: "bash", Reason: domain.ReasonWriteguard, Action: "Write the file"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DecideWithInput(ctx, ownerAccess, approval.ID, domain.Approve, ""); !errors.Is(err, taskapp.ErrRunnerOwned) {
			t.Fatalf("writeguard approve = %v, want ErrRunnerOwned", err)
		}
		if got := approvalState(t, owner, approval.ID); got != string(domain.ApprovalPending) {
			t.Fatalf("approval state = %q, want pending", got)
		}
	})

	t.Run("only the owner answers a runner-owned question", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, _, approvalID := questionPending(t, owner, store, domain.Working)
		events := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid`, task.ID)
		editor := taskapp.Access{
			UserID: otherUser, Allow: "task:view,task:edit",
			SharedView: "{" + task.ID + "}", SharedEdit: "{" + task.ID + "}",
		}
		for _, kind := range []domain.Kind{domain.Approve, domain.Deny} {
			if _, err := store.DecideWithInput(ctx, editor, approvalID, kind, "Use EUR"); !errors.Is(err, taskapp.ErrApprovalOwner) {
				t.Fatalf("editor %s question = %v, want ErrApprovalOwner", kind, err)
			}
		}
		if got := approvalState(t, owner, approvalID); got != string(domain.ApprovalPending) {
			t.Fatalf("approval state = %q, want pending", got)
		}
		if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, approvalID); got != "" {
			t.Fatalf("answer = %q, want empty", got)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %q, want Needs approval", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid`, task.ID); got != events {
			t.Fatalf("task_events = %d, want %d", got, events)
		}
	})

	t.Run("second question decide is ErrDecided", func(t *testing.T) {
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		defer stop()
		task, _, approvalID := questionPending(t, owner, store, domain.Working)
		if _, err := store.DecideWithInput(ctx, ownerAccess, approvalID, domain.Approve, "Use EUR"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DecideWithInput(ctx, ownerAccess, approvalID, domain.Deny, ""); !errors.Is(err, domain.ErrDecided) {
			t.Fatalf("second decide = %v, want ErrDecided", err)
		}
		if got := approvalState(t, owner, approvalID); got != string(domain.ApprovalApproved) {
			t.Fatalf("approval state = %q, want approved", got)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
	})

	for _, entry := range []string{"Decide", "Transition"} {
		t.Run("lock order "+entry+" takes advisory lock before task row lock", func(t *testing.T) {
			owner := up(t)
			store, _, stop := openRunnerSweepRig(t, owner)
			defer stop()

			var taskID, approvalID string
			if entry == "Decide" {
				task, _, aid := setupPlanApprovalPending(t, owner, store)
				taskID, approvalID = task.ID, aid
			} else {
				task := reach(t, store, "Lock order resume", domain.NeedsApproval)
				markTaskRunnerOwned(t, owner, task.ID)
				taskID = task.ID
			}

			probe, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = probe.Rollback(ctx) }()
			var probePID int32
			if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
				t.Fatal(err)
			}
			if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
				t.Fatal(err)
			}

			errCh := make(chan error, 1)
			doneCh := make(chan struct{})
			go func() {
				var opErr error
				if entry == "Decide" {
					_, opErr = store.Decide(ctx, ownerAccess, approvalID, domain.Approve)
				} else {
					_, opErr = taskapp.ApplyTransition(ctx, store, ownerAccess, taskID, domain.Input{Kind: domain.Resume})
				}
				close(doneCh)
				errCh <- opErr
			}()

			waiterPID := waitUntilBlocked(t, owner, probePID, "advisory", doneCh)
			var ungrantedAdv int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = $1 AND NOT granted`, waiterPID).Scan(&ungrantedAdv); err != nil {
				t.Fatal(err)
			}
			if ungrantedAdv != 1 {
				t.Fatalf("waiting advisory locks for pid %d = %d, want 1", waiterPID, ungrantedAdv)
			}

			nowaitTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var lockedTaskID string
			if err := nowaitTx.QueryRow(ctx, `SELECT id::text FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE NOWAIT`, taskID).Scan(&lockedTaskID); err != nil {
				_ = nowaitTx.Rollback(ctx)
				t.Fatalf("%s FOR UPDATE NOWAIT while waiting on advisory lock = %v", entry, err)
			}
			if err := nowaitTx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			if err := probe.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-errCh; err != nil {
				t.Fatalf("%s after advisory lock release = %v", entry, err)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, taskID); got != 1 {
				t.Fatalf("admitted runs after %s = %d, want 1", entry, got)
			}
		})
	}
}

func TestLoadHistoryFallbackToPreviousRun(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()

	task := createRunnerWorkingTask(t, owner, store, "History fallback task")
	runA, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	claimA, err := store.ClaimRun(ctx, ownerAccess, task.ID, runA.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	wantA := []agentloop.Message{
		{Role: agentloop.RoleUser, Text: "start work"},
		{Role: agentloop.RoleAssistant, Text: "prior run final note"},
	}
	if err := saveHistoryViaRunnerTx(ctx, store, ownerAccess, task.ID, runA.ID, claimA.Token, wantA); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Request(ctx, ownerAccess, task.ID, domain.Ask{
		Tool: "bash", Reason: domain.ReasonAsk, Action: "Pause",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `DELETE FROM tasks.approvals WHERE task_id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Resume}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	var runB string
	if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID).Scan(&runB); err != nil {
		t.Fatal(err)
	}
	if runB == runA.ID {
		t.Fatalf("expected new run id")
	}

	gotFallback, err := store.LoadHistory(ctx, ownerAccess, task.ID, runB)
	if err != nil {
		t.Fatalf("LoadHistory fallback: %v", err)
	}
	if len(gotFallback) != 2 || gotFallback[1].Text != "prior run final note" {
		t.Fatalf("fallback history = %+v, want 2 msgs with last text %q", gotFallback, "prior run final note")
	}

	claimB, err := store.ClaimRun(ctx, ownerAccess, task.ID, runB, 1)
	if err != nil {
		t.Fatal(err)
	}
	wantB := []agentloop.Message{
		{Role: agentloop.RoleUser, Text: "new run"},
		{Role: agentloop.RoleAssistant, Text: "own run history"},
	}
	if err := saveHistoryViaRunnerTx(ctx, store, ownerAccess, task.ID, runB, claimB.Token, wantB); err != nil {
		t.Fatal(err)
	}
	gotOwn, err := store.LoadHistory(ctx, ownerAccess, task.ID, runB)
	if err != nil {
		t.Fatalf("LoadHistory own: %v", err)
	}
	if len(gotOwn) != 2 || gotOwn[1].Text != "own run history" {
		t.Fatalf("own history = %+v, want 2 msgs with last text %q", gotOwn, "own run history")
	}

	// Third run with no history row must fall back to the newer earlier run (runB), not runA.
	time.Sleep(2 * time.Millisecond)
	if _, err := store.Request(ctx, ownerAccess, task.ID, domain.Ask{
		Tool: "bash", Reason: domain.ReasonAsk, Action: "Pause again",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `DELETE FROM tasks.approvals WHERE task_id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Resume}); err != nil {
		t.Fatalf("second Resume: %v", err)
	}
	var runC string
	if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID).Scan(&runC); err != nil {
		t.Fatal(err)
	}
	if runC == runA.ID || runC == runB {
		t.Fatalf("expected third run id, got %s", runC)
	}
	gotSecondFallback, err := store.LoadHistory(ctx, ownerAccess, task.ID, runC)
	if err != nil {
		t.Fatalf("LoadHistory second fallback: %v", err)
	}
	if len(gotSecondFallback) != 2 || gotSecondFallback[1].Text != "own run history" {
		t.Fatalf("second fallback history = %+v, want 2 msgs with last text %q", gotSecondFallback, "own run history")
	}

	sharedEditor := taskapp.Access{
		UserID:     otherUser,
		Allow:      otherAccess.Allow,
		SharedView: "{" + task.ID + "}",
		SharedEdit: "{" + task.ID + "}",
	}
	if _, err := store.LoadHistory(ctx, sharedEditor, task.ID, runB); !errors.Is(err, taskapp.ErrAccess) {
		t.Fatalf("LoadHistory shared editor = %v, want ErrAccess", err)
	}
	if _, err := store.LoadHistory(ctx, otherAccess, task.ID, runB); !errors.Is(err, taskapp.ErrGone) {
		t.Fatalf("LoadHistory stranger = %v, want ErrGone", err)
	}
}

func TestAdmitRefusesSlotFreeTasks(t *testing.T) {
	ctx := context.Background()

	t.Run("admitNewRun refuses Needs approval and Verifying and keeps ErrTerminal", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

		for _, status := range []domain.Status{domain.NeedsApproval, domain.Verifying} {
			task := reach(t, store, "Refuse "+string(status), status)
			if _, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, ""); !errors.Is(err, taskapp.ErrNotRunnable) {
				t.Fatalf("Admit(%s) = %v, want ErrNotRunnable", status, err)
			}
			if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, task.ID); runs != 0 {
				t.Fatalf("Admit(%s) stored %d runs, want 0", status, runs)
			}
		}
		for _, status := range []domain.Status{domain.Done, domain.Failed} {
			task := reach(t, store, "Terminal "+string(status), status)
			if _, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, ""); !errors.Is(err, domain.ErrTerminal) {
				t.Fatalf("Admit(%s) = %v, want ErrTerminal", status, err)
			}
		}
	})

	t.Run("admitExistingRun refuses Verifying with ErrNotRunnable and Done with ErrTerminal", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		ownerUUID := uuid.MustParse(ownerUser)

		for _, tc := range []struct {
			status domain.Status
			want   error
		}{
			{domain.Verifying, taskapp.ErrNotRunnable},
			{domain.Done, domain.ErrTerminal},
		} {
			task := reach(t, store, "Existing "+string(tc.status), tc.status)
			taskUUID := uuid.MustParse(task.ID)

			tx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := setSessionAccessTx(ctx, tx, ownerAccess); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			var runID string
			if err := tx.QueryRow(ctx, `
				INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, task.ID).Scan(&runID); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
				VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			runUUID := uuid.MustParse(runID)
			_, err = postgres.AdmitExistingRunTx(ctx, tx, nil, ownerUUID, true, taskUUID, runUUID)
			_ = tx.Rollback(ctx)
			if !errors.Is(err, tc.want) {
				t.Fatalf("AdmitExistingRunTx(%s) = %v, want %v", tc.status, err, tc.want)
			}
		}
	})
}

func TestConcurrentReleaseAndSweepNoDeadlock(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()

	taskA := reach(t, store, "Concurrent A", domain.Planning)
	markTaskRunnerOwned(t, owner, taskA.ID)
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = 'always', flow = 'light', agent_id = $2::uuid WHERE id = $1::uuid`, taskA.ID, behaviorAgentID); err != nil {
		t.Fatal(err)
	}
	taskB := createRunnerWorkingTask(t, owner, store, "Concurrent B")
	taskC := createRunnerWorkingTask(t, owner, store, "Concurrent C")

	runA, err := taskapp.Admit(ctx, store, ownerAccess, taskA.ID, "")
	if err != nil || runA.State != domain.RunAdmitted {
		t.Fatalf("admit A = %+v, %v", runA, err)
	}
	runC, err := taskapp.Admit(ctx, store, ownerAccess, taskC.ID, "")
	if err != nil || runC.State != domain.RunAdmitted {
		t.Fatalf("admit C = %+v, %v", runC, err)
	}
	runB, err := taskapp.Admit(ctx, store, ownerAccess, taskB.ID, "")
	if err != nil || runB.State != domain.RunQueued {
		t.Fatalf("admit B = %+v, %v", runB, err)
	}
	endRunnerRunFixture(t, owner, runC.ID)

	reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check","kind":"rule"}]}]}}]}}`
	runWorker, closeServer := taskRunnerForReply(t, store, reply)
	defer closeServer()
	sweepWorker := postgres.SweepWorker{Store: store}

	raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var errRelease, errSweep error
	var doneCount atomic.Int32

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errRelease = runWorker.RunTaskTurn(raceCtx, taskJob(taskA, runA, 1, time.Now()))
		doneCount.Add(1)
	}()
	go func() {
		defer wg.Done()
		<-start
		errSweep = sweepWorker.Work(raceCtx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		})
		doneCount.Add(1)
	}()
	close(start)
	wg.Wait()

	if errRelease != nil {
		t.Fatalf("concurrent release RunTaskTurn = %v", errRelease)
	}
	if errSweep != nil {
		t.Fatalf("concurrent sweep Work = %v", errSweep)
	}
	if doneCount.Load() != 2 {
		t.Fatalf("completed goroutines = %d, want 2", doneCount.Load())
	}

	var stateA, stateB string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runA.ID).Scan(&stateA); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runB.ID).Scan(&stateB); err != nil {
		t.Fatal(err)
	}
	if stateA != string(domain.RunEnded) || stateB != string(domain.RunAdmitted) {
		t.Fatalf("states = (A:%s, B:%s), want (ended, admitted)", stateA, stateB)
	}
	admitted := taskInt(t, owner, `
		SELECT count(*)
		FROM tasks.runs AS r
		JOIN tasks.tasks AS t ON t.id = r.task_id
		WHERE t.owner_user_id = $1::uuid AND r.state = 'admitted'`, ownerUser)
	if admitted > 2 {
		t.Fatalf("admitted count = %d, want <= 2", admitted)
	}
}

func TestDownDropsSlotReleaseObjects(t *testing.T) {
	ctx := context.Background()
	entries, err := fs.ReadDir(tasks.Migrations(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "00001_tasks.sql" {
		t.Fatalf("tasks migrations = %v, want only 00001_tasks.sql", entries)
	}
	raw, err := fs.ReadFile(tasks.Migrations(), "00001_tasks.sql")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "-- +goose Down"
	idx := strings.Index(string(raw), marker)
	if idx < 0 {
		t.Fatalf("missing %q in 00001_tasks.sql", marker)
	}
	downSQL := string(raw)[idx+len(marker):]

	owner := up(t)
	if _, err := owner.Exec(ctx, downSQL); err != nil {
		t.Fatalf("exec goose Down SQL: %v", err)
	}

	var procs, triggers int
	if err := owner.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'tasks'
		  AND p.proname IN ('release_runs', 'run_slot_check', 'end_task', 'pause_reason_fill', 'paused_sweep')`).Scan(&procs); err != nil {
		t.Fatal(err)
	}
	if procs != 0 {
		t.Fatalf("remaining slot release functions after Down = %d, want 0", procs)
	}
	if err := owner.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'tasks'
		  AND t.tgname IN ('tasks_run_slot', 'runs_slot', 'tasks_pause_reason_fill', 'tasks_paused_sweep')`).Scan(&triggers); err != nil {
		t.Fatal(err)
	}
	if triggers != 0 {
		t.Fatalf("remaining slot release triggers after Down = %d, want 0", triggers)
	}
	var orphanTable *string
	if err := owner.QueryRow(ctx, `SELECT to_regclass('tasks.orphan_charges')::text`).Scan(&orphanTable); err != nil {
		t.Fatal(err)
	}
	if orphanTable != nil {
		t.Fatalf("tasks.orphan_charges still exists after Down: %q", *orphanTable)
	}

	owner2 := up(t)
	if err := migrate.Down(ctx, owner2, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatalf("migrate.Down: %v", err)
	}
	if err := migrate.Up(ctx, owner2, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatalf("re-migrate Up after Down: %v", err)
	}
	// The gateway definer resolves tasks.tasks at call time, so it works again after the tasks cycle.
	runnerTx, err := pgtest.Runner(t, owner2).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runnerTx.Rollback(ctx) }()
	if _, err := runnerTx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	var totals int
	if err := runnerTx.QueryRow(ctx, `SELECT count(*) FROM gateway.task_ledger_totals(NULL, NULL)`).Scan(&totals); err != nil || totals != 0 {
		t.Fatalf("runner task_ledger_totals after tasks Down and Up = %d, %v, want 0 rows and no error", totals, err)
	}
}
