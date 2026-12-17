//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func taskRunnerForReply(t *testing.T, store postgres.Store, reply string) (postgres.TaskRunWorker, func()) {
	t.Helper()
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, reply)
	}))
	return postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}, closeServer
}

func TestTaskRunPlanApprovalAndBudgetEdgeCases(t *testing.T) {
	for _, decision := range []domain.Kind{domain.Approve, domain.Deny} {
		t.Run("plan approval then "+string(decision), func(t *testing.T) {
			owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
			if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET plan_approval='always' WHERE id=$1::uuid`, task.ID); err != nil {
				t.Fatal(err)
			}
			reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}}]}}`
			worker, closeServer := taskRunnerForReply(t, store, reply)
			defer closeServer()
			if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
				t.Fatal(err)
			}
			if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
				t.Fatalf("status=%s, want Needs approval", got)
			}
			var approvalID, reason, action string
			if err := owner.QueryRow(context.Background(), `SELECT id::text,reason,action FROM tasks.approvals WHERE task_id=$1::uuid AND state='pending'`, task.ID).Scan(&approvalID, &reason, &action); err != nil || reason != "plan" || action != "Plan" {
				t.Fatalf("approval reason=%q action=%q err=%v", reason, action, err)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 0 {
				t.Fatalf("seq 2 before decision=%d, want 0", got)
			}
			if _, err := taskapp.WakeTask(context.Background(), store, ownerAccess, task.ID); !errors.Is(err, domain.ErrPending) {
				t.Fatalf("wake with approval pending=%v, want ErrPending", err)
			}
			workers := river.NewWorkers()
			taskapp.AddRunWorker(workers, wakeTestRunner{})
			enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
			if err != nil {
				t.Fatal(err)
			}
			store.Enqueuer = enqueuer
			store.RunnerReady = func() bool { return true }
			if _, err := store.Decide(context.Background(), ownerAccess, approvalID, decision); err != nil {
				t.Fatal(err)
			}
			want := domain.Planning
			if decision == domain.Approve {
				want = domain.Working
			}
			if got := taskStatus(t, owner, task.ID); got != string(want) {
				t.Fatalf("decision status=%s, want %s", got, want)
			}
			var oldState string
			if err := owner.QueryRow(context.Background(), `SELECT state FROM tasks.runs WHERE id=$1::uuid`, run.ID).Scan(&oldState); err != nil {
				t.Fatal(err)
			}
			if oldState != string(domain.RunEnded) {
				t.Fatalf("old run state=%s, want ended", oldState)
			}
			var newRunID string
			if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.runs WHERE task_id=$1::uuid AND state='admitted'`, task.ID).Scan(&newRunID); err != nil {
				t.Fatalf("new admitted run missing: %v", err)
			}
			if newRunID == run.ID {
				t.Fatalf("decision reused old run id %s, want new run", newRunID)
			}
			var jobCount int
			if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'run_id'=$2 AND args->>'seq'='1'`, task.ID, newRunID).Scan(&jobCount); err != nil {
				t.Fatal(err)
			}
			if jobCount != 1 {
				t.Fatalf("new run seq 1 after decision=%d, want 1", jobCount)
			}
		})
	}
	for _, stage := range []domain.Status{domain.Planning, domain.Working} {
		t.Run("final spend crosses budget "+string(stage), func(t *testing.T) {
			owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, stage)
			call := `"name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}`
			wantStatus := domain.Working
			if stage == domain.Working {
				call = `"name":"task_done","arguments":{"summary":"complete","detail":"done"}`
				wantStatus = domain.Verifying
			}
			cost := domain.DefaultBudget + 1
			reply := fmt.Sprintf(`{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":%d,"tool_calls":[{"id":"final",%s}]}}`, cost, call)
			if !json.Valid([]byte(reply)) {
				t.Fatalf("invalid model response: %s", reply)
			}
			worker, closeServer := taskRunnerForReply(t, store, reply)
			defer closeServer()
			if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
				t.Fatal(err)
			}
			if got := taskStatus(t, owner, task.ID); got != string(wantStatus) {
				var cause string
				_ = owner.QueryRow(context.Background(), `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&cause)
				t.Fatalf("status=%s cause=%q, want %s", got, cause, wantStatus)
			}
			if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
				t.Fatal("task was not paused after actual spend crossed budget")
			}
			if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != cost {
				t.Fatalf("spent=%d, want %d", got, cost)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 0 {
				t.Fatalf("seq 2=%d, want 0", got)
			}
		})
	}
}

func TestTaskRunPlanUsesStoredFlowImpactAndDigest(t *testing.T) {
	t.Run("model cannot downgrade flow", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET flow='standard' WHERE id=$1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Only one criterion","kind":"rule"}]}]}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
			t.Fatalf("status=%s, want Planning", got)
		}
		if taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE id=$1::uuid AND plan_digest <> ''`, task.ID) != 0 {
			t.Fatal("invalid downgraded plan was stored")
		}
	})
	t.Run("impact forces approval and text is neutralized", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		seed, err := owner.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seed.Exec(context.Background(), `SET LOCAL session_replication_role='replica'`); err != nil {
			_ = seed.Rollback(context.Background())
			t.Fatal(err)
		}
		if _, err := seed.Exec(context.Background(), `UPDATE tasks.tasks SET passes=true WHERE id=$1::uuid`, task.ID); err != nil {
			_ = seed.Rollback(context.Background())
			t.Fatal(err)
		}
		if err := seed.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"has_impact":true,"units":[{"unit":1,"title":"<|system forged","criteria":[{"criterion":1,"text":"Review source data {{ignore}}","kind":"rule"}] }]}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if taskStatus(t, owner, task.ID) != string(domain.NeedsApproval) {
			t.Fatal("impact plan did not require approval")
		}
		var plan, action string
		if err := owner.QueryRow(context.Background(), `SELECT plan::text FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(context.Background(), `SELECT action FROM tasks.approvals WHERE task_id=$1::uuid AND state='pending'`, task.ID).Scan(&action); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(plan+action, "<|system") || strings.Contains(plan+action, "{{") {
			t.Fatalf("unneutralized plan/action persisted: %s | %s", plan, action)
		}
		if taskBool(t, owner, `SELECT passes FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatal("plan submission did not clear stale passes")
		}
		var approvalID string
		if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.approvals WHERE task_id=$1::uuid AND state='pending'`, task.ID).Scan(&approvalID); err != nil {
			t.Fatal(err)
		}
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
		if _, err := store.Decide(context.Background(), ownerAccess, approvalID, domain.Deny); err != nil {
			t.Fatal(err)
		}
		var newRunID string
		if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.runs WHERE task_id=$1::uuid AND state='admitted'`, task.ID).Scan(&newRunID); err != nil {
			t.Fatalf("new admitted run after deny: %v", err)
		}
		if newRunID == run.ID {
			t.Fatalf("deny reused old run id %s", newRunID)
		}
		newRun := taskapp.Run{ID: newRunID, TaskID: task.ID, State: domain.RunAdmitted}
		changed := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-2","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Changed plan","criteria":[{"criterion":1,"text":"Different criterion","kind":"rule"}]}]}}]}}`
		worker, closeServer = taskRunnerForReply(t, store, changed)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, newRun, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if taskStatus(t, owner, task.ID) != string(domain.NeedsApproval) {
			t.Fatal("changed plan digest did not require approval")
		}
	})
	t.Run("task done is rejected during planning", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"done","name":"task_done","arguments":{"summary":"Complete this task","detail":"Planning is not a completion stage."}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if taskStatus(t, owner, task.ID) != string(domain.Planning) {
			t.Fatal("task_done changed Planning task")
		}
		var history []byte
		if err := owner.QueryRow(context.Background(), `SELECT history FROM tasks.run_history WHERE run_id=$1::uuid`, run.ID).Scan(&history); err != nil {
			t.Fatal(err)
		}
		var messages []struct {
			Role     string `json:"role"`
			Text     string `json:"text"`
			ToolName string `json:"tool_name"`
			IsError  bool   `json:"is_error"`
		}
		if err := json.Unmarshal(history, &messages); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, message := range messages {
			if message.Role == "tool" && message.ToolName == "task_done" {
				found = message.IsError && message.Text == "task_done is only available while working"
			}
		}
		if !found {
			t.Fatalf("task_done result missing exact wrong-stage error: %s", history)
		}
	})
	t.Run("plain text is not a completion tool", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		worker, closeServer := taskRunnerForReply(t, store, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"text":"done\nupmo:end"}}`)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if taskStatus(t, owner, task.ID) != string(domain.Working) {
			t.Fatal("plain text transitioned Working task")
		}
	})
	t.Run("model exists criterion is rejected", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Find it","kind":"exists"}]}]}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if taskStatus(t, owner, task.ID) != string(domain.Planning) || taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE id=$1::uuid AND plan_digest <> ''`, task.ID) != 0 {
			t.Fatal("exists criterion changed plan or stage")
		}
	})
	t.Run("subscription null cost is zero", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"plan","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}}]}}`
		worker, closeServer := taskRunnerForReply(t, store, reply)
		defer closeServer()
		if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if taskStatus(t, owner, task.ID) != string(domain.Working) || taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, task.ID) != 0 {
			t.Fatal("subscription null-cost turn did not commit at zero spend")
		}
	})
}

func TestTaskRunNoToolNudgeThenFail(t *testing.T) {
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	var call int
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call++
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintf(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"text":"thinking %d"}}`+"\n", call)
	}))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}
	if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id=$1::uuid AND body='Continue by calling submit_plan or task_done.'`, task.ID); got != 1 {
		t.Fatalf("nudge lines=%d, want 1", got)
	}
	var history []byte
	if err := owner.QueryRow(context.Background(), `SELECT history FROM tasks.run_history WHERE run_id=$1::uuid`, run.ID).Scan(&history); err != nil {
		t.Fatal(err)
	}
	var messages []struct {
		Role string `json:"role"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(history, &messages); err != nil || len(messages) < 2 || messages[len(messages)-1].Role != "user" || messages[len(messages)-1].Text != "Continue by calling submit_plan or task_done." {
		t.Fatalf("nudge history=%s err=%v", history, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 1 {
		t.Fatalf("seq 2=%d, want 1", got)
	}
	if err := worker.RunTaskTurn(context.Background(), taskJob(task, run, 2, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
		t.Fatalf("status=%s calls=%d history=%s, want Failed", got, call, history)
	}
	var cause, actor string
	if err := owner.QueryRow(context.Background(), `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseUnknown {
		t.Fatalf("cause=%q err=%v, want unknown", cause, err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT actor FROM tasks.task_events WHERE task_id=$1::uuid AND to_status='Failed'`, task.ID).Scan(&actor); err != nil || actor != "core" {
		t.Fatalf("actor=%q err=%v, want core", actor, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='3'`, task.ID); got != 0 {
		t.Fatalf("seq 3=%d, want 0", got)
	}
}

func TestTaskRunFailDuringGatewaySettlesOrphan(t *testing.T) {
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	started, release := make(chan struct{}), make(chan struct{})
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":2500,"text":"finished"}}`)
	}))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}
	done := make(chan error, 1)
	go func() { done <- worker.RunTaskTurn(context.Background(), taskJob(task, run, 1, time.Now())) }()
	<-started
	if _, err := taskapp.ApplyTransition(context.Background(), store, ownerAccess, task.ID, domain.Input{Kind: domain.Fail}); err != nil {
		t.Fatal(err)
	}
	close(release)
	var snooze *river.JobSnoozeError
	if err := <-done; !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("fenced turn=%v, want JobSnooze(30s)", err)
	}
	runSettleJobs(t, owner, store, task.ID, 2500)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
		t.Fatalf("status=%s, want Failed", got)
	}
	if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != 2500 {
		t.Fatalf("orphan spend=%d, want 2500", got)
	}
	if got := taskInt(t, owner, `SELECT sum(amount) FROM tasks.settlements WHERE task_id=$1::uuid`, task.ID); got != 2500 {
		t.Fatalf("orphan settlement=%d, want 2500", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action='task.settle' AND target_id=$1 AND credential_type='run'`, task.ID); got != 1 {
		t.Fatalf("orphan settlement run audit rows=%d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 0 {
		t.Fatalf("seq 2 jobs=%d, want 0", got)
	}
}

func TestTaskRunCancellationAfterPaidResponseSettlesOrphan(t *testing.T) {
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	ctx := context.Background()
	started, send, readDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-send
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":2500,"text":"paid"}}`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		close(readDone)
	}))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}
	turnCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker.RunTaskTurn(turnCtx, taskJob(task, run, 1, time.Now())) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("gateway request did not start")
	}
	lock, err := owner.Begin(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if _, err := lock.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id=$1::uuid FOR UPDATE`, task.ID); err != nil {
		_ = lock.Rollback(ctx)
		cancel()
		t.Fatal(err)
	}
	close(send)
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		_ = lock.Rollback(ctx)
		cancel()
		t.Fatal("gateway response was not consumed")
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	_ = lock.Rollback(ctx)
	var snooze *river.JobSnoozeError
	if err := <-done; !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("canceled paid turn=%v, want JobSnooze(30s)", err)
	}
	runSettleJobs(t, owner, store, task.ID, 2500)
	if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != 2500 {
		t.Fatalf("orphan spend=%d, want 2500", got)
	}
	if taskStatus(t, owner, task.ID) != string(domain.Planning) {
		t.Fatal("canceled paid turn changed task status")
	}
}

func runSettleJobs(t *testing.T, owner *pgxpool.Pool, store postgres.Store, taskID string, wantSpent int64) {
	t.Helper()
	ctx := context.Background()
	workers := river.NewWorkers()
	postgres.AddSettleWorker(workers, store)
	client, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(taskapp.RunQueue, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, taskID) == wantSpent {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for settle worker on task %s", taskID)
}

func TestTaskRunAskPersonRoundTrip(t *testing.T) {
	ctx := context.Background()
	const ask = `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"ask-1","name":"ask_person","arguments":{"question":"Which currency?\nThe supplier quotes EUR and USD."}}]}}`
	const plan = `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}}]}}`

	type toolMessage struct {
		Role     string `json:"role"`
		Text     string `json:"text"`
		ToolName string `json:"tool_name"`
		ToolID   string `json:"tool_id"`
	}
	askResults := func(t *testing.T, owner *pgxpool.Pool, runID string) []toolMessage {
		t.Helper()
		var raw []byte
		if err := owner.QueryRow(ctx, `SELECT history FROM tasks.run_history WHERE run_id=$1::uuid`, runID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var messages []toolMessage
		if err := json.Unmarshal(raw, &messages); err != nil {
			t.Fatal(err)
		}
		var out []toolMessage
		for _, message := range messages {
			if message.Role == "tool" && message.ToolName == "ask_person" {
				out = append(out, message)
			}
		}
		return out
	}
	// askTurn runs one ask_person turn and returns the pending question approval id.
	askTurn := func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, task taskapp.Task, run taskapp.Run, from domain.Status, tainted bool) string {
		t.Helper()
		worker, closeServer := taskRunnerForReply(t, store, ask)
		defer closeServer()
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status=%s, want Needs approval", got)
		}
		var id, tool, reason, action, preview, fromStatus, state, call string
		var untrusted bool
		var count int
		if err := owner.QueryRow(ctx, `SELECT count(*) OVER (), id::text, tool, reason, action, preview, from_status, state, calls[1]::text, untrusted_origin FROM tasks.approvals WHERE task_id=$1::uuid`, task.ID).Scan(&count, &id, &tool, &reason, &action, &preview, &fromStatus, &state, &call, &untrusted); err != nil {
			t.Fatal(err)
		}
		if count != 1 || tool != "ask_person" || reason != "question" || action != "Which currency?" || preview != "Which currency?\nThe supplier quotes EUR and USD." || fromStatus != string(from) || state != "pending" || untrusted != tainted {
			t.Fatalf("approval count=%d tool=%q reason=%q action=%q preview=%q from=%q state=%q untrusted=%t", count, tool, reason, action, preview, fromStatus, state, untrusted)
		}
		if call != `{"call_id": "ask-1", "tool_name": "ask_person"}` {
			t.Fatalf("calls[1]=%s", call)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id=$1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
			t.Fatalf("old run state=%q err=%v, want ended", runState, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 0 {
			t.Fatalf("seq 2=%d, want 0", got)
		}
		if got := askResults(t, owner, run.ID); len(got) != 1 || got[0].ToolID != "ask-1" || got[0].Text != "waiting for the task owner's answer" {
			t.Fatalf("ask results=%+v", got)
		}
		return id
	}
	// decide sets the runner up, decides, and returns the new admitted run.
	decide := func(t *testing.T, owner *pgxpool.Pool, store *postgres.Store, task taskapp.Task, oldRun taskapp.Run, approvalID string, kind domain.Kind, answer string) taskapp.Run {
		t.Helper()
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
		chats := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id=$1::uuid`, task.ID)
		if _, err := taskapp.DecideApproval(ctx, *store, ownerAccess, approvalID, kind, answer); err != nil {
			t.Fatal(err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id=$1::uuid`, task.ID); got != chats {
			t.Fatalf("chat events=%d, want %d", got, chats)
		}
		var newRunID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id=$1::uuid AND state='admitted'`, task.ID).Scan(&newRunID); err != nil {
			t.Fatalf("new admitted run: %v", err)
		}
		if newRunID == oldRun.ID {
			t.Fatalf("decision reused run %s", newRunID)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'run_id'=$1 AND args->>'seq'='1'`, newRunID); got != 1 {
			t.Fatalf("new run seq 1=%d, want 1", got)
		}
		return taskapp.Run{ID: newRunID, TaskID: task.ID, State: domain.RunAdmitted}
	}

	t.Run("planning answer returns to Planning", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		approvalID := askTurn(t, owner, store, task, run, domain.Planning, false)
		newRun := decide(t, owner, &store, task, run, approvalID, domain.Approve, "  Use EUR  ")
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
			t.Fatalf("status=%s, want Planning", got)
		}
		if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id=$1::uuid`, approvalID); got != "Use EUR" {
			t.Fatalf("answer=%q, want Use EUR", got)
		}

		var prompt []byte
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			prompt, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, plan)
		}))
		defer closeServer()
		worker, closeUnused := taskRunnerForReply(t, store, plan)
		closeUnused()
		worker.Gateway = client
		if err := worker.RunTaskTurn(ctx, taskJob(task, newRun, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(prompt), "The task owner answered: Use EUR") || strings.Contains(string(prompt), "waiting for the task owner's answer") {
			t.Fatalf("model prompt does not carry the answer: %s", prompt)
		}
		if got := askResults(t, owner, newRun.ID); len(got) != 1 || got[0].ToolID != "ask-1" || got[0].Text != "The task owner answered: Use EUR" {
			t.Fatalf("new run ask results=%+v", got)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status after plan=%s, want Working", got)
		}

		third, closeThird := taskRunnerForReply(t, store, plan)
		defer closeThird()
		if err := third.RunTaskTurn(ctx, taskJob(task, newRun, 2, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := askResults(t, owner, newRun.ID); len(got) != 1 || got[0].ToolID != "ask-1" || got[0].Text != "The task owner answered: Use EUR" {
			t.Fatalf("third turn ask results=%+v", got)
		}
	})

	t.Run("working decline returns to Working", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		approvalID := askTurn(t, owner, store, task, run, domain.Working, false)
		newRun := decide(t, owner, &store, task, run, approvalID, domain.Deny, "")
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status=%s, want Working", got)
		}
		if got := taskText(t, owner, `SELECT answer FROM tasks.approvals WHERE id=$1::uuid`, approvalID); got != "" {
			t.Fatalf("answer=%q, want empty", got)
		}
		if got := taskText(t, owner, `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != "" {
			t.Fatalf("cause=%q, want empty", got)
		}
		worker, closeServer := taskRunnerForReply(t, store, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"done","detail":"finished"}}]}}`)
		defer closeServer()
		if err := worker.RunTaskTurn(ctx, taskJob(task, newRun, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := askResults(t, owner, newRun.ID); len(got) != 1 || got[0].ToolID != "ask-1" || got[0].Text != "the task owner declined to answer" {
			t.Fatalf("new run ask results=%+v", got)
		}
	})

	t.Run("tainted question is marked", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		seed, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seed.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
			_ = seed.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := seed.Exec(ctx, `UPDATE tasks.tasks SET tainted=true WHERE id=$1::uuid`, task.ID); err != nil {
			_ = seed.Rollback(ctx)
			t.Fatal(err)
		}
		if err := seed.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		askTurn(t, owner, store, task, run, domain.Working, true)
	})

	t.Run("invalid question opens nothing", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		worker, closeServer := taskRunnerForReply(t, store, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"ask-1","name":"ask_person","arguments":{"question":"  "}}]}}`)
		defer closeServer()
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status=%s, want Working", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.approvals WHERE task_id=$1::uuid`, task.ID); got != 0 {
			t.Fatalf("approvals=%d, want 0", got)
		}
		if got := askResults(t, owner, run.ID); len(got) != 1 || got[0].Text != "invalid question" {
			t.Fatalf("ask results=%+v", got)
		}
	})
}
