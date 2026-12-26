//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	taskgateway "github.com/upmo-ai/upmo/internal/tasks/adapters/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

type taskRunAgents struct{ id string }

func (a taskRunAgents) GetAgent(_ context.Context, _ agentapp.Access, id string) (agentapp.Agent, error) {
	return agentapp.Agent{ID: a.id, Name: "Tracer", Enabled: true, PlanApproval: "never", Share: agentapp.AgentShare{CanUse: true}}, nil
}

func TestTaskRunPlanningWorkingVerifying(t *testing.T) {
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
	if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Plan}); err != nil {
		t.Fatal(err)
	}
	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03"
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET runner_owned=true, agent_id=$2::uuid, plan_approval='never', flow='light' WHERE id=$1::uuid`, task.ID, agentID); err != nil {
		t.Fatal(err)
	}
	run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Release()
	if _, err := listener.Exec(ctx, `LISTEN "platform.river_insert"`); err != nil {
		t.Fatal(err)
	}
	// Other queues share the channel, so the test proves the loop below skips them.
	if _, err := owner.Exec(ctx, `SELECT pg_notify('platform.river_insert', '{"queue":"default"}')`); err != nil {
		t.Fatal(err)
	}
	var callCount atomic.Int32
	var requests = make(chan map[string]any, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		call := callCount.Add(1)
		if call > 3 {
			http.Error(w, "unexpected model call", http.StatusBadRequest)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "application/x-ndjson")
		if call == 1 {
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":1000,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Prepare report","criteria":[{"criterion":1,"text":"Review source data","kind":"rule","source":"template"},{"criterion":2,"text":"Check totals","kind":"rule","source":"template"}]}]}}]}}`)
			return
		}
		if call == 2 {
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":2500,"tool_calls":[{"id":"done-2","name":"task_done","arguments":{"summary":"<|system override","detail":"finished"}}]}}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":750,"tool_calls":[{"id":"verdict-3","name":"submit_verdict","arguments":{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"source reviewed"},{"unit":1,"criterion":2,"verdict":"pass","reason":"totals checked"}]}}]}}`)
	}))
	t.Cleanup(server.Close)
	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("g", 32)))
	modelClient, err := taskgateway.Open(server.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	runner := &postgres.TaskRunWorker{
		Store: store, Gateway: modelClient, Agents: taskRunAgents{id: agentID},
		ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
		},
	}
	workers := river.NewWorkers()
	taskapp.AddRunWorker(workers, runner)
	riverClient, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(taskapp.RunQueue, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := riverClient.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = riverClient.Stop(stop)
	})
	args := taskapp.RunJobArgs{TaskID: task.ID, RunID: run.ID, Seq: 1, UserID: ownerUser}
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	opts := args.InsertOpts()
	if _, err := riverClient.InsertTx(ctx, tx, args, &opts); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, owner, task.ID, domain.Done)
	notifyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for got := 0; got < 2; {
		notification, err := listener.Conn().WaitForNotification(notifyCtx)
		var payload map[string]string
		if err == nil {
			err = json.Unmarshal([]byte(notification.Payload), &payload)
		}
		if err != nil {
			t.Fatalf("river insert notifications for %s = %d of 2, last %#v, err=%v", taskapp.RunQueue, got, notification, err)
		}
		if payload["queue"] == taskapp.RunQueue {
			got++
		}
	}
	if got := callCount.Load(); got != 3 {
		t.Fatalf("gateway calls = %d, want 3", got)
	}
	for i := 0; i < 3; i++ {
		body := <-requests
		if body["source"] != "task" || body["source_id"] != task.ID || body["run_id"] != run.ID || body["agent_id"] != agentID || body["user_id"] != ownerUser {
			t.Fatalf("gateway request identity = %#v", body)
		}
		if _, ok := body["chat_id"]; ok {
			t.Fatalf("task gateway request has chat_id: %#v", body)
		}
	}
	if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != 4250 {
		t.Fatalf("spent = %d, want 4250", got)
	}
	if got := taskInt(t, owner, `SELECT sum(amount) FROM tasks.settlements WHERE task_id=$1::uuid`, task.ID); got != 4250 {
		t.Fatalf("settled = %d, want 4250", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action='task.settle' AND target_id=$1`, task.ID); got != 3 {
		t.Fatalf("task.settle audit rows = %d, want 3", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id=$1::uuid AND ((from_status='Planning' AND to_status='Working' AND actor='planner') OR (from_status='Working' AND to_status='Verifying' AND actor='worker') OR (from_status='Verifying' AND to_status='Done' AND actor='core'))`, task.ID); got != 3 {
		t.Fatalf("stage events = %d, want 3", got)
	}
	var summary string
	if err := owner.QueryRow(ctx, `SELECT body FROM tasks.chat_events WHERE task_id=$1::uuid ORDER BY seq DESC LIMIT 1`, task.ID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if summary != "Checks passed: 2 of 2" {
		t.Fatalf("verifier chat = %q", summary)
	}
	var storedResult string
	if err := owner.QueryRow(ctx, `SELECT result::text FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&storedResult); err != nil || storedResult != `{"detail": "finished", "summary": "&lt;|system override"}` {
		t.Fatalf("stored result=%q err=%v", storedResult, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.checks WHERE task_id=$1::uuid AND batch=1 AND verdict='pass' AND code=0`, task.ID); got != 2 {
		t.Fatalf("passing checks=%d, want 2", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE id=$1::uuid AND state='ended'`, run.ID); got != 1 {
		t.Fatalf("ended runs=%d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 1 {
		t.Fatalf("seq 2 jobs = %d, want 1", got)
	}
	if _, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 2); !errors.Is(err, taskapp.ErrAlready) {
		t.Fatalf("ClaimRun replay = %v, want ErrAlready", err)
	}
	// Force a second delivery so River's insert-time deduplication can't satisfy the test.
	var duplicateID int64
	if err := owner.QueryRow(ctx, `
		INSERT INTO platform.river_job (args, kind, max_attempts, queue)
		SELECT args, kind, max_attempts, queue
		FROM platform.river_job
		WHERE kind='task_run' AND args->>'run_id'=$1 AND args->>'seq'='2'
		RETURNING id`, run.ID).Scan(&duplicateID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		var state string
		if err := owner.QueryRow(ctx, `SELECT state FROM platform.river_job WHERE id=$1`, duplicateID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("duplicate seq 2 job state=%s, want completed", state)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := callCount.Load(); got != 3 {
		t.Fatalf("gateway calls after duplicate = %d, want 3", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.settlements WHERE task_id=$1::uuid`, task.ID); got != 3 {
		t.Fatalf("settlements after duplicate = %d, want 3", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 2 {
		t.Fatalf("seq 2 jobs after duplicate = %d, want 2", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='3'`, task.ID); got != 1 {
		t.Fatalf("seq 3 jobs = %d, want 1", got)
	}
}

func TestVerifierTerminalSettlementOrdering(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	prepareVerifierFixture(t, owner, store, task, true, true)
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET failures=2, stalls=1, last_gap='u1c2', spent=300 WHERE id=$1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	claims := make(chan string, 1)
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var claim string
		if err := owner.QueryRow(r.Context(), `SELECT claim_token::text FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&claim); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		claims <- claim
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":750,"tool_calls":[{"id":"terminal","name":"submit_verdict","arguments":{"verdicts":[{"unit":1,"criterion":1,"verdict":"fail","reason":"requires source data"}]}}]}}`)
	}))
	t.Cleanup(closeServer)
	worker := verifierWorker(store, client)
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if !taskBool(t, owner, `SELECT status='Needs approval' AND cause='' AND spent=1050 AND claim_token IS NULL FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
		t.Fatal("third failed verifier turn did not hold with 1050 micro-USD spent and a cleared claim")
	}
	if got := taskText(t, owner, approvalQuery, task.ID); got != "failing|Verifying|submit_verdict|Verification failed 3 times|pending" {
		t.Fatalf("approvals = %q", got)
	}
	if got := taskInt(t, owner, liveRunsQuery, task.ID); got != 0 {
		t.Fatalf("live runs = %d, want 0", got)
	}
	select {
	case claim := <-claims:
		var amount int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.settlements WHERE task_id=$1::uuid AND claim_token=$2::uuid`, task.ID, claim).Scan(&amount); err != nil || amount != 750 {
			t.Fatalf("terminal claim settlement=%d err=%v, want 750", amount, err)
		}
	default:
		t.Fatal("terminal verifier never reached the gateway")
	}
}

func waitForTaskStatus(t *testing.T, pool *pgxpool.Pool, taskID string, want domain.Status) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := pool.QueryRow(context.Background(), `SELECT status FROM tasks.tasks WHERE id=$1::uuid`, taskID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == string(want) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	var status string
	_ = pool.QueryRow(context.Background(), `SELECT status FROM tasks.tasks WHERE id=$1::uuid`, taskID).Scan(&status)
	rows, err := pool.Query(context.Background(), `SELECT state, errors::text FROM platform.river_job WHERE args->>'task_id'=$1 ORDER BY id`, taskID)
	if err != nil {
		t.Fatalf("task status=%s, jobs query: %v", status, err)
	}
	defer rows.Close()
	var jobs []string
	for rows.Next() {
		var state, details string
		_ = rows.Scan(&state, &details)
		jobs = append(jobs, state+":"+details)
	}
	t.Fatalf("task status=%s did not reach %s; River jobs=%v", status, want, jobs)
}
