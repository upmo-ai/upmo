//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const revokeAgentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaa0455"

// holdAdmissionLock opens an owner transaction holding userID's admission lock
// and returns it with its backend pid.
func holdAdmissionLock(t *testing.T, owner *pgxpool.Pool, userID string) (pgx.Tx, int32) {
	t.Helper()
	ctx := context.Background()
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, userID); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

// blockedOrDone waits until some backend waits on a lock held by holderPID
// (true) or done is closed (false).
func blockedOrDone(t *testing.T, owner *pgxpool.Pool, holderPID int32, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return false
		default:
		}
		var n int
		if err := owner.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1::int = ANY (pg_blocking_pids(pid))`, holderPID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("call neither waited on pid %d nor returned within 5s", holderPID)
	return false
}

func setOwnerRole(t *testing.T, owner *pgxpool.Pool, key string) {
	t.Helper()
	if _, err := owner.Exec(context.Background(), `
		UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = $2)
		WHERE id = $1::uuid`, ownerUser, key); err != nil {
		t.Fatal(err)
	}
}

func setOwnerDisabled(t *testing.T, owner *pgxpool.Pool, disabled bool) {
	t.Helper()
	if _, err := owner.Exec(context.Background(), `
		UPDATE identity.users SET disabled_at = CASE WHEN $2 THEN now() END WHERE id = $1::uuid`, ownerUser, disabled); err != nil {
		t.Fatal(err)
	}
}

const seedRunnerTaskSQL = `
	WITH task AS (
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, budget, runner_owned, agent_id, paused)
		VALUES ($1::uuid, 'private', $2, 'Planning', 'task:create,task:view,task:edit', 2000000, true, $3::uuid, $4)
		RETURNING id
	), event AS (
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		SELECT id, 1, '', 'Planning', 'open', 'person' FROM task
	), run AS (
		INSERT INTO tasks.runs (task_id, state) SELECT id, 'queued' FROM task RETURNING id
	), run_event AS (
		INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
		SELECT id, 1, '', 'queued', 'admit' FROM run
	)
	SELECT (SELECT id::text FROM task), (SELECT id::text FROM run)`

// seedQueuedRunnerTask inserts, as the schema owner, a runner-owned Planning
// task of ownerUser with one queued run.
func seedQueuedRunnerTask(t *testing.T, owner *pgxpool.Pool, goal string, paused bool) (string, string) {
	t.Helper()
	var taskID, runID string
	if err := owner.QueryRow(context.Background(), seedRunnerTaskSQL, ownerUser, goal, revokeAgentID, paused).Scan(&taskID, &runID); err != nil {
		t.Fatal(err)
	}
	return taskID, runID
}

func TestSweepWaitsForAdmissionLock(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()
	setOwnerDisabled(t, owner, true)

	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}
	var taskID, runID string
	if err := tx.QueryRow(ctx, seedRunnerTaskSQL, ownerUser, "Admitted under the lock", revokeAgentID, false).Scan(&taskID, &runID); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var workErr error
	go func() {
		defer close(done)
		workErr = (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}})
	}()
	blockedOrDone(t, owner, pid, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if workErr != nil {
		t.Fatalf("SweepWorker.Work = %v, want nil", workErr)
	}
	var status, cause, runState string
	if err := owner.QueryRow(ctx, `
		SELECT task.status, task.cause, run.state
		FROM tasks.tasks AS task JOIN tasks.runs AS run ON run.task_id = task.id
		WHERE task.id = $1::uuid AND run.id = $2::uuid`, taskID, runID).Scan(&status, &cause, &runState); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.Failed) || cause != "access" || runState != string(domain.RunEnded) {
		t.Fatalf("task status/cause/run = %s/%s/%s, want Failed/access/ended", status, cause, runState)
	}
}

func TestOpenAutoRechecksAccessUnderLock(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()

	for _, tc := range []struct {
		name   string
		revoke func(t *testing.T)
	}{
		{"disabled", func(t *testing.T) { setOwnerDisabled(t, owner, true) }},
		{"viewer", func(t *testing.T) { setOwnerRole(t, owner, "viewer") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setOwnerDisabled(t, owner, false)
			setOwnerRole(t, owner, "member")
			tx, pid := holdAdmissionLock(t, owner, ownerUser)
			key := uuid.NewString()
			done := make(chan struct{})
			var openErr error
			go func() {
				defer close(done)
				_, openErr = store.OpenAuto(ctx, ownerAccess, taskapp.AutoOpenInput{
					Goal: "Open while revoked", AgentID: revokeAgentID, Budget: domain.DefaultBudget,
					OpenKey: key, OpenDigest: strings.Repeat("a", 64),
				})
			}()
			if !blockedOrDone(t, owner, pid, done) {
				t.Fatalf("OpenAuto returned %v before waiting on the admission lock", openErr)
			}
			tc.revoke(t)
			commitHeld(t, tx)
			<-done
			if !errors.Is(openErr, taskapp.ErrAccess) {
				t.Fatalf("OpenAuto = %v, want ErrAccess", openErr)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key); got != 0 {
				t.Fatalf("tasks with open_key = %d, want 0", got)
			}
		})
	}
}

func TestWakeRechecksAccessUnderLock(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()
	taskID, _ := seedQueuedRunnerTask(t, owner, "Wake while revoked", true)

	tx, pid := holdAdmissionLock(t, owner, ownerUser)
	done := make(chan struct{})
	var wakeErr error
	go func() {
		defer close(done)
		_, wakeErr = store.Wake(ctx, ownerAccess, taskID)
	}()
	if !blockedOrDone(t, owner, pid, done) {
		t.Fatalf("Wake returned %v before waiting on the admission lock", wakeErr)
	}
	setOwnerRole(t, owner, "viewer")
	commitHeld(t, tx)
	<-done
	if !errors.Is(wakeErr, taskapp.ErrAccess) {
		t.Fatalf("Wake = %v, want ErrAccess", wakeErr)
	}
	if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, taskID) {
		t.Fatal("task paused = false, want true")
	}
}

func TestReadmitRechecksAccessUnderLock(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _, stop := openRunnerSweepRig(t, owner)
	defer stop()
	task := reach(t, store, "Resume while revoked", domain.NeedsApproval)
	markTaskRunnerOwned(t, owner, task.ID)

	tx, pid := holdAdmissionLock(t, owner, ownerUser)
	done := make(chan struct{})
	var resumeErr error
	go func() {
		defer close(done)
		_, resumeErr = taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Resume})
	}()
	if !blockedOrDone(t, owner, pid, done) {
		t.Fatalf("Resume returned %v before waiting on the admission lock", resumeErr)
	}
	setOwnerRole(t, owner, "viewer")
	commitHeld(t, tx)
	<-done
	if !errors.Is(resumeErr, taskapp.ErrAccess) {
		t.Fatalf("Resume = %v, want ErrAccess", resumeErr)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, task.ID); got != 0 {
		t.Fatalf("live runs = %d, want 0", got)
	}
}

func commitHeld(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// fencedWorker returns a TaskRunWorker whose gateway takes over the task's
// claim and then answers with frame.
func fencedWorker(t *testing.T, owner *pgxpool.Pool, store postgres.Store, taskID, frame string, calls *atomic.Int32) postgres.TaskRunWorker {
	t.Helper()
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET claim_token = gen_random_uuid() WHERE id = $1::uuid`, taskID); err != nil {
			t.Errorf("fence claim token: %v", err)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(frame + "\n"))
	}))
	t.Cleanup(closeServer)
	return postgres.TaskRunWorker{
		Store:   store,
		Gateway: client,
		Agents:  behaviorAgents{enabled: true},
		ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
		},
	}
}

func TestRunTaskTurnFailRunnerFencedSnoozes(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	var calls atomic.Int32
	worker := fencedWorker(t, owner, store, task.ID, `{"error":{"failure_class":"credential","message":"denied"}}`, &calls)

	err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn(fenced FailRunner) = %v, want JobSnooze(30s)", err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %q, want Working", got)
	}
	if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("replay after end = %v, want nil", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("gateway calls = %d, want 1", got)
	}
}

func TestRunTaskTurnLimitReachedFencedSnoozes(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	var calls atomic.Int32
	worker := fencedWorker(t, owner, store, task.ID, `{"error":{"failure_class":"limit_reached","message":"blocked"}}`, &calls)

	err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn(fenced PauseLimitRunner) = %v, want JobSnooze(30s)", err)
	}
	if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
		t.Fatal("task paused = true, want false")
	}
	if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("replay after end = %v, want nil", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("gateway calls = %d, want 1", got)
	}
}
