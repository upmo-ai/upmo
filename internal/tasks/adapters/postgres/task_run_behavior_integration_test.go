//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	taskgateway "github.com/upmo-ai/upmo/internal/tasks/adapters/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const behaviorAgentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03"

type behaviorAgents struct {
	enabled bool
	err     error
}

func (a behaviorAgents) GetAgent(context.Context, agentapp.Access, string) (agentapp.Agent, error) {
	return agentapp.Agent{ID: behaviorAgentID, Name: "Runner", Enabled: a.enabled}, a.err
}

func setupRunnerTask(t *testing.T, budget int64, status domain.Status) (*pgxpool.Pool, postgres.Store, taskapp.Task, taskapp.Run, string) {
	t.Helper()
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	task, err := taskapp.ApplyTransition(ctx, store, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Prepare a report"})
	if err != nil {
		t.Fatal(err)
	}
	if budget > domain.DefaultBudget {
		if err := taskapp.Fund(ctx, store, ownerAccess, task.ID, budget); err != nil {
			t.Fatal(err)
		}
	}
	if status == domain.Planning {
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Plan}); err != nil {
			t.Fatal(err)
		}
	} else if status == domain.Working {
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Plan}); err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Advance}); err != nil {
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
	return owner, store, task, run, behaviorAgentID
}

func openTaskGateway(t *testing.T, handler http.Handler) (taskgateway.Client, func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("g", 32)))
	client, err := taskgateway.Open(server.URL, secret)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	return client, server.Close
}

func taskJob(task taskapp.Task, run taskapp.Run, seq int, created time.Time) *river.Job[taskapp.RunJobArgs] {
	return &river.Job[taskapp.RunJobArgs]{JobRow: &rivertype.JobRow{CreatedAt: created}, Args: taskapp.RunJobArgs{TaskID: task.ID, RunID: run.ID, Seq: seq, UserID: ownerUser}}
}

func TestTaskRunSnoozeCapAndBusyBounds(t *testing.T) {
	owner, store, task, run, agentID := setupRunnerTask(t, 1_000_000, domain.Planning)
	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "retry", http.StatusServiceUnavailable)
	}))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}
	for n, want := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second} {
		err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now()))
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != want {
			t.Fatalf("snooze %d = %v, want %v", n+1, err, want)
		}
		if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id=$1::uuid`, run.ID); got != int64(n+1) {
			t.Fatalf("snoozes = %d, want %d", got, n+1)
		}
	}
	if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("sixth transient result = %v, want completed job", err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
		t.Fatalf("status = %s, want Failed", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id=$1::uuid AND to_status='Failed' AND actor='core'`, task.ID); got != 1 {
		t.Fatalf("core failure events = %d, want 1", got)
	}
	if calls.Load() != 6 {
		t.Fatalf("gateway calls = %d, want 6", calls.Load())
	}

	owner, store, task, run, _ = setupRunnerTask(t, 1_000_000, domain.Planning)
	claim, err := store.ClaimRun(context.Background(), ownerAccess, task.ID, run.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	worker.Store = store
	err = worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now()))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != taskpostgresBusySnooze {
		t.Fatalf("busy snooze = %v, want %s", err, taskpostgresBusySnooze)
	}
	if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id=$1::uuid`, run.ID); got != 0 {
		t.Fatalf("busy snoozes = %d, want 0", got)
	}
	job := taskJob(task, run, 1, time.Now().Add(-13*time.Minute))
	err = worker.RunTaskTurn(context.Background(), job)
	var cancel *river.JobCancelError
	if !errors.As(err, &cancel) || !errors.Is(err, taskapp.ErrBusy) {
		t.Fatalf("stale busy result = %v, want JobCancel(ErrBusy)", err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
		t.Fatalf("busy task status = %s, want Planning", got)
	}
	_ = claim
	_ = agentID
}

const taskpostgresBusySnooze = 30 * time.Second

func TestTaskRunFailClosedAndReserveAndLimitReached(t *testing.T) {
	t.Run("disabled agent", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: false}}
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) || calls.Load() != 0 {
			t.Fatalf("disabled agent status=%s calls=%d", got, calls.Load())
		}
		var cause, actor string
		if err := owner.QueryRow(context.Background(), `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause=%q err=%v, want access", cause, err)
		}
		if err := owner.QueryRow(context.Background(), `SELECT actor FROM tasks.task_events WHERE task_id=$1::uuid AND to_status='Failed'`, task.ID).Scan(&actor); err != nil || actor != "core" {
			t.Fatalf("actor=%q err=%v, want core", actor, err)
		}
	})
	t.Run("route", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{}, errors.New("missing route")
		}}
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		var cause string
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) || calls.Load() != 0 {
			t.Fatalf("route failure status=%s calls=%d", got, calls.Load())
		}
		if err := owner.QueryRow(context.Background(), `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseUnknown {
			t.Fatalf("cause=%q err=%v, want unknown", cause, err)
		}
	})
	t.Run("reserve", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1, domain.Planning)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: "test", PlanKind: gateway.PlanMetered, EstimateRate: 1_000_000_000_000_000, ContextWindow: 8192}, nil
		}}
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 0 || !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatalf("reserve refusal calls=%d paused=%v", calls.Load(), taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID))
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id=$1::uuid AND body='Budget exhausted.'`, task.ID); got != 1 {
			t.Fatalf("budget notices=%d, want 1", got)
		}
	})
	t.Run("limit reached", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "limit", http.StatusTooManyRequests) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
		}}
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) || !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatalf("limit status=%s paused=%v", got, taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID))
		}
		var count int
		var body string
		if err := owner.QueryRow(context.Background(), `SELECT count(*),min(body) FROM tasks.chat_events WHERE task_id=$1::uuid AND body='Model spend limit reached. Raise the limit or wait for the next period, then resume.'`, task.ID).Scan(&count, &body); err != nil || count != 1 || body != "Model spend limit reached. Raise the limit or wait for the next period, then resume." {
			t.Fatalf("limit chat count=%d body=%q err=%v", count, body, err)
		}
	})
	t.Run("unexpected client error fails", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(w, "invalid caller", http.StatusBadRequest)
		}))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
		}}
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) || calls.Load() != 1 {
			t.Fatalf("caller failure status=%s calls=%d", got, calls.Load())
		}
	})
}

func TestTaskRunRejectsNullAgentBeforeGateway(t *testing.T) {
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET agent_id=NULL WHERE id=$1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || taskStatus(t, owner, task.ID) != string(domain.Failed) {
		t.Fatalf("null-agent calls=%d status=%s", calls.Load(), taskStatus(t, owner, task.ID))
	}
}

func TestTaskRunGracefulCancellationReleasesClaim(t *testing.T) {
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	started, release := make(chan struct{}), make(chan struct{})
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())) }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled turn=%v, want context.Canceled", err)
	}
	close(release)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
		t.Fatalf("status=%s, want Planning", got)
	}
	if taskBool(t, owner, `SELECT claim_token IS NOT NULL OR reserved <> 0 FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
		t.Fatal("graceful shutdown retained the claim or reservation")
	}
	if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id=$1::uuid`, run.ID); got != 0 {
		t.Fatalf("shutdown snoozes=%d, want 0", got)
	}
}
