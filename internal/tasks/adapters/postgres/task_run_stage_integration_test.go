//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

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
			if err := owner.QueryRow(context.Background(), `SELECT id::text,reason,action FROM tasks.approvals WHERE task_id=$1::uuid AND state='pending'`, task.ID).Scan(&approvalID, &reason, &action); err != nil || reason != "plan" || action != "Review the proposed plan" {
				t.Fatalf("approval reason=%q action=%q err=%v", reason, action, err)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 0 {
				t.Fatalf("seq 2 before decision=%d, want 0", got)
			}
			if err := taskapp.WakeTask(context.Background(), store, ownerAccess, task.ID); !errors.Is(err, domain.ErrPending) {
				t.Fatalf("wake with approval pending=%v, want ErrPending", err)
			}
			workers := river.NewWorkers()
			taskapp.AddRunWorker(workers, wakeTestRunner{})
			enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
			if err != nil {
				t.Fatal(err)
			}
			store.Enqueuer = enqueuer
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
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 1 {
				t.Fatalf("seq 2 after decision=%d, want 1", got)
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
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
		t.Fatalf("status=%s, want Failed", got)
	}
	if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != 2500 {
		t.Fatalf("orphan spend=%d, want 2500", got)
	}
	if got := taskInt(t, owner, `SELECT sum(amount) FROM tasks.settlements WHERE task_id=$1::uuid`, task.ID); got != 2500 {
		t.Fatalf("orphan settlement=%d, want 2500", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='2'`, task.ID); got != 0 {
		t.Fatalf("seq 2 jobs=%d, want 0", got)
	}
}
