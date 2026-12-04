//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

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
		assertRunEndedWithAudit(t, owner, run.ID, string(domain.RunAdmitted), 2)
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
