//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestRunTaskTurnLostAccessAtClaimDisabledMember(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer closeServer()

	if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
		t.Fatal(err)
	}

	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("RunTaskTurn(disabled member) = %v, want nil", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("gateway calls = %d, want 0", calls.Load())
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
		t.Fatalf("status = %q, want Failed", got)
	}
	var cause string
	if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
		t.Fatalf("cause = %q, err = %v, want %q", cause, err, domain.CauseAccess)
	}
	if taskBool(t, owner, `SELECT claim_token IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
		t.Fatal("claim_token remained set after lost access")
	}
	var runState string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
		t.Fatalf("run state = %q, err = %v, want ended", runState, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed' AND actor = 'core'`, task.ID); got != 1 {
		t.Fatalf("failure events = %d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 1 {
		t.Fatalf("release audit rows = %d, want 1", got)
	}
}

func TestFailLostAccessOutcomesAndIdempotence(t *testing.T) {
	t.Run("active owner returns LostIntact without writes", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		outcome, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
		if err != nil || outcome != postgres.LostIntact {
			t.Fatalf("FailLostAccess(active) = (%v, %v), want (LostIntact, nil)", outcome, err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
			t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 0 {
			t.Fatalf("failure events = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 0 {
			t.Fatalf("release audit rows = %d, want 0", got)
		}
	})

	t.Run("missing user zero rows returns LostFailed and repeated delivery is LostObsolete", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		if _, err := owner.Exec(ctx, `DELETE FROM identity.users WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}

		outcome, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
		if err != nil || outcome != postgres.LostFailed {
			t.Fatalf("first FailLostAccess(missing user) = (%v, %v), want (LostFailed, nil)", outcome, err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want %q", cause, err, domain.CauseAccess)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
			t.Fatalf("run state = %q, err = %v, want ended", runState, err)
		}

		second, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
		if err != nil || second != postgres.LostObsolete {
			t.Fatalf("second FailLostAccess = (%v, %v), want (LostObsolete, nil)", second, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 1 {
			t.Fatalf("failure events after repeated delivery = %d, want 1", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 1 {
			t.Fatalf("release audit rows after repeated delivery = %d, want 1", got)
		}
	})
}
