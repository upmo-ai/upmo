//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	gatewaypg "github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	gatewaydomain "github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	taskgateway "github.com/upmo-ai/upmo/internal/tasks/adapters/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const ledgerRoute = "ledger-route"

const planArgs = `{"flow":"light","units":[{"unit":1,"title":"Prepare report","criteria":[{"criterion":1,"text":"Review source data","kind":"rule","source":"template"}]}]}`

// planAnswer is a successful provider answer that submits a plan and reports
// cost micro-USD, so the gateway prices and records it.
func planAnswer(cost int64) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
	return gatewaydomain.ChatResult{
		ToolCalls:  []gatewaydomain.ToolCall{{ID: "plan-1", Name: "submit_plan", Arguments: json.RawMessage(planArgs)}},
		StopReason: "tool_use",
		Usage:      gatewaydomain.Usage{Arrived: true, Input: 10, Output: 2, ReportedCostMicroUSD: &cost},
	}, gatewaydomain.ClassOK, nil
}

// failedAnswer is a provider failure after usage arrived, priced at cost, so
// the gateway writes a paid ledger row and fails over to the next link.
func failedAnswer(cost int64) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
	return gatewaydomain.ChatResult{
		Usage: gatewaydomain.Usage{Arrived: true, Input: 10, ReportedCostMicroUSD: &cost},
	}, gatewaydomain.ClassTransient, errors.New("ledger test: link down")
}

// scriptedStream is the provider behind the real gateway. It answers each
// attempt by the link's model name.
type scriptedStream func(model string) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error)

func (scriptedStream) ChatStream(context.Context, gatewayapp.Attempt, gatewaydomain.Request, func(string) error) (gatewaydomain.Usage, gatewaydomain.FailureClass, error) {
	return gatewaydomain.Usage{}, gatewaydomain.ClassInternal, errors.New("ledger test: tool stream only")
}

func (s scriptedStream) ChatStreamTools(_ context.Context, attempt gatewayapp.Attempt, _ gatewaydomain.Request, _ gatewayapp.StreamEvents) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
	return s(attempt.Model)
}

// openLedgerGateway serves the real gateway handler on one metered house link
// that answers a plan priced at cost.
func openLedgerGateway(t *testing.T, owner *pgxpool.Pool, cost int64) taskgateway.Client {
	t.Helper()
	return openRouteGateway(t, owner, []string{"m1"}, scriptedStream(func(string) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
		return planAnswer(cost)
	}))
}

// openRouteGateway serves the real gateway handler on one metered house link
// per model, in order, writing gateway.ledger through a upmo_gateway login.
func openRouteGateway(t *testing.T, owner *pgxpool.Pool, models []string, stream scriptedStream) taskgateway.Client {
	t.Helper()
	route := gatewaydomain.Route{Name: ledgerRoute, Capability: gatewaydomain.CapChat}
	secrets := coolingSecrets{}
	for i, model := range models {
		ref := fmt.Sprintf("ledger-ref-%d", i+1)
		secrets[ref] = "secret"
		route.Links = append(route.Links, gatewaydomain.Link{
			Position: i + 1,
			Account:  gatewaydomain.Account{ID: uuid.NewString(), Adapter: gatewaydomain.AdapterFake, CredentialRef: ref, PlanKind: gatewaydomain.PlanMetered, House: true},
			Model:    model,
		})
	}
	disp := gatewayapp.Dispatch{
		Routes:  coolingRouteReader{route: route},
		Secrets: secrets,
		Ledger:  gatewaypg.Store{Pool: pgtest.Login(t, owner, "upmo_gateway")},
		Caps:    func(string) ([]string, bool) { return []string{"tools"}, true },
		Stream:  map[string]gatewayapp.StreamChatter{gatewaydomain.AdapterFake: stream},
	}
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: disp}.Mount(mux)
	client, closeServer := openTaskGateway(t, mux)
	t.Cleanup(closeServer)
	return client
}

func ledgerWorker(store postgres.Store, client taskgateway.Client) postgres.TaskRunWorker {
	return postgres.TaskRunWorker{
		Store: store, Gateway: client, Agents: behaviorAgents{enabled: true},
		ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
			return gateway.TaskModelMeta{Route: ledgerRoute, PlanKind: "subscription", ContextWindow: 8192}, nil
		},
	}
}

func TestTaskTurnTagsLedgerWithClaim(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	worker := ledgerWorker(store, openLedgerGateway(t, owner, 200))

	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("RunTaskTurn = %v", err)
	}

	var rows int
	var ledgerClaim, settledClaim, auditClaim string
	if err := owner.QueryRow(ctx, `
		SELECT count(*), COALESCE(min(claim_token::text), '')
		FROM gateway.ledger
		WHERE source = 'task' AND source_id = $1::uuid`, task.ID).Scan(&rows, &ledgerClaim); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("task ledger rows = %d, want 1", rows)
	}
	if err := owner.QueryRow(ctx, `SELECT claim_token::text FROM tasks.settlements WHERE task_id = $1::uuid`, task.ID).Scan(&settledClaim); err != nil {
		t.Fatalf("settlement: %v", err)
	}
	if err := owner.QueryRow(ctx, `
		SELECT changes->'values'->'claim_token'->>'to'
		FROM audit.pending
		WHERE action = 'task.settle' AND target_id = $1 AND changes->'values'->'mode'->>'to' = 'turn'`, task.ID).Scan(&auditClaim); err != nil {
		t.Fatalf("turn audit: %v", err)
	}
	if ledgerClaim == "" || ledgerClaim != settledClaim || ledgerClaim != auditClaim {
		t.Fatalf("ledger claim = %q, settlement claim = %q, audit claim = %q, want one non-empty token", ledgerClaim, settledClaim, auditClaim)
	}
	if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 200 {
		t.Fatalf("spent = %d, want 200", got)
	}
}

func TestClaimRunReconcilesBeforeMint(t *testing.T) {
	// A claim spends at the gateway, never commits, and its lease runs out.
	// The next ClaimRun charges that spend before it mints a new claim.
	expiredSpend := func(t *testing.T, budget int64) (*pgxpool.Pool, postgres.Store, string, string, string) {
		t.Helper()
		ctx := context.Background()
		owner, store, task, run, agentID := setupRunnerTask(t, budget, domain.Planning)
		client := openLedgerGateway(t, owner, 300)
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatalf("ClaimRun A = %v", err)
		}
		if _, err := client.Complete(ctx, taskgateway.Request{
			TaskID: task.ID, ClaimToken: claim.Token, RunID: run.ID, AgentID: agentID, UserID: ownerUser, Route: ledgerRoute,
			Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "Prepare a report"}},
		}, nil); err != nil {
			t.Fatalf("gateway call = %v", err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		return owner, store, task.ID, run.ID, claim.Token
	}
	reconcileAudit := func(t *testing.T, owner *pgxpool.Pool, taskID, token string, spentFrom, spentTo int64, pausedTo bool) {
		t.Helper()
		var count int
		var matches bool
		if err := owner.QueryRow(context.Background(), `
			SELECT count(*), COALESCE(bool_and(
				service = 'brain' AND outcome = 'success' AND target_type = 'task' AND credential_type = 'run'
				AND changes = jsonb_build_object(
					'fields', ARRAY['amount', 'claim_token', 'mode', 'paused', 'spent']::text[],
					'values', jsonb_build_object(
						'amount', jsonb_build_object('from', NULL, 'to', 300),
						'claim_token', jsonb_build_object('from', NULL, 'to', $2::text),
						'mode', jsonb_build_object('from', NULL, 'to', 'reconcile'),
						'paused', jsonb_build_object('from', false, 'to', $5::boolean),
						'spent', jsonb_build_object('from', $3::bigint, 'to', $4::bigint)
					)
				)
			), false)
			FROM audit.pending
			WHERE action = 'task.settle' AND target_id = $1`,
			taskID, token, spentFrom, spentTo, pausedTo).Scan(&count, &matches); err != nil {
			t.Fatal(err)
		}
		if count != 1 || !matches {
			t.Fatalf("task.settle audit rows = %d, exact reconcile row = %t", count, matches)
		}
	}

	t.Run("under budget settles and mints", func(t *testing.T) {
		ctx := context.Background()
		owner, store, taskID, runID, tokenA := expiredSpend(t, 1_000_000)
		claim, err := store.ClaimRun(ctx, ownerAccess, taskID, runID, 1)
		if err != nil {
			t.Fatalf("ClaimRun B = %v", err)
		}
		if claim.Token == "" || claim.Token == tokenA {
			t.Fatalf("token B = %q, want a new token, A = %q", claim.Token, tokenA)
		}
		var amount int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid AND claim_token = $2::uuid`, taskID, tokenA).Scan(&amount); err != nil || amount != 300 {
			t.Fatalf("settlement A = (%d, %v), want 300", amount, err)
		}
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, taskID); got != 300 {
			t.Fatalf("spent = %d, want 300", got)
		}
		reconcileAudit(t, owner, taskID, tokenA, 0, 300, false)
	})

	t.Run("budget exhausted pauses without a claim", func(t *testing.T) {
		ctx := context.Background()
		owner, store, taskID, runID, tokenA := expiredSpend(t, 1_000_000)
		budget := taskInt(t, owner, `SELECT budget - held FROM tasks.tasks WHERE id = $1::uuid`, taskID)
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET spent = $2 WHERE id = $1::uuid`, taskID, budget-250); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimRun(ctx, ownerAccess, taskID, runID, 1); !errors.Is(err, taskapp.ErrNotRunnable) {
			t.Fatalf("ClaimRun B = %v, want ErrNotRunnable", err)
		}
		var claimNull, paused bool
		var reason string
		var spent int64
		if err := owner.QueryRow(ctx, `
			SELECT claim_token IS NULL, paused, COALESCE(pause_reason, ''), spent
			FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&claimNull, &paused, &reason, &spent); err != nil {
			t.Fatal(err)
		}
		if !claimNull || !paused || reason != "budget" || spent != budget+50 {
			t.Fatalf("claim null = %t, paused = %t, reason = %q, spent = %d, want true, true, budget, %d", claimNull, paused, reason, spent, budget+50)
		}
		reconcileAudit(t, owner, taskID, tokenA, budget-250, budget+50, true)

		// The paused task's job ends without a model call.
		client, calls := countedGateway(t)
		job := taskJob(taskapp.Task{ID: taskID}, taskapp.Run{ID: runID}, 1, time.Now())
		if err := ledgerWorker(store, client).RunTaskTurn(ctx, job); err != nil {
			t.Fatalf("RunTaskTurn on the paused task = %v, want nil", err)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("gateway calls = %d, want 0", n)
		}
	})
}

// countedGateway refuses every call and counts them.
func countedGateway(t *testing.T) (taskgateway.Client, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "no model call expected", http.StatusServiceUnavailable)
	}))
	t.Cleanup(closeServer)
	return client, calls
}

// insertTaskLedger writes one metered task ledger row as the table owner. A
// negative cost writes an unpriced row (cost_micro_usd NULL); an empty token
// writes an untagged row.
func insertTaskLedger(t *testing.T, owner *pgxpool.Pool, taskID, token string, cost int64) {
	t.Helper()
	var claim, micro any
	priceSource := "unknown"
	if token != "" {
		claim = token
	}
	if cost >= 0 {
		micro, priceSource = cost, "provider"
	}
	if _, err := owner.Exec(context.Background(), `
		INSERT INTO gateway.ledger (route, link_position, model, plan_kind, failure_class, user_id, source, source_id, claim_token, cost_micro_usd, price_source)
		VALUES ($1, 1, 'm1', 'metered', 'ok', $2::uuid, 'task', $3::uuid, $4::uuid, $5::bigint, $6)`,
		ledgerRoute, ownerUser, taskID, claim, micro, priceSource); err != nil {
		t.Fatal(err)
	}
}

func reconcileAll(t *testing.T, store postgres.Store) {
	t.Helper()
	worker := postgres.ReconcileWorker{Store: store}
	if err := worker.Work(context.Background(), &river.Job[taskapp.ReconcileJobArgs]{}); err != nil {
		t.Fatalf("ReconcileWorker.Work = %v", err)
	}
}

// settlementAmount is the claim's settled amount, or -1 when it has none.
func settlementAmount(t *testing.T, owner *pgxpool.Pool, taskID, token string) int64 {
	t.Helper()
	var amount int64
	if err := owner.QueryRow(context.Background(), `
		SELECT COALESCE((SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid AND claim_token = $2::uuid), -1)`,
		taskID, token).Scan(&amount); err != nil {
		t.Fatal(err)
	}
	return amount
}

func spentOf(t *testing.T, owner *pgxpool.Pool, taskID string) int64 {
	t.Helper()
	return taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, taskID)
}

type settleAudit struct {
	Mode, Claim, Credential    string
	Amount, SpentFrom, SpentTo int64
	PausedFrom, PausedTo       bool
}

// settleAudits lists the task's task.settle events in order. It fails the
// test when an event's envelope differs from the shape every writer uses.
func settleAudits(t *testing.T, owner *pgxpool.Pool, taskID string) []settleAudit {
	t.Helper()
	rows, err := owner.Query(context.Background(), `
		SELECT changes->'values'->'mode'->>'to', changes->'values'->'claim_token'->>'to', credential_type,
		       (changes->'values'->'amount'->>'to')::bigint,
		       (changes->'values'->'spent'->>'from')::bigint, (changes->'values'->'spent'->>'to')::bigint,
		       (changes->'values'->'paused'->>'from')::boolean, (changes->'values'->'paused'->>'to')::boolean,
		       COALESCE(service = 'brain' AND outcome = 'success' AND target_type = 'task'
		         AND changes->'fields' = '["amount", "claim_token", "mode", "paused", "spent"]'::jsonb
		         AND changes->'values'->'amount'->>'from' IS NULL
		         AND changes->'values'->'claim_token'->>'from' IS NULL
		         AND changes->'values'->'mode'->>'from' IS NULL, false)
		FROM audit.pending
		WHERE action = 'task.settle' AND target_id = $1
		ORDER BY occurred_at, id`, taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []settleAudit
	for rows.Next() {
		var a settleAudit
		var shaped bool
		if err := rows.Scan(&a.Mode, &a.Claim, &a.Credential, &a.Amount, &a.SpentFrom, &a.SpentTo, &a.PausedFrom, &a.PausedTo, &shaped); err != nil {
			t.Fatal(err)
		}
		if !shaped {
			t.Fatalf("task.settle audit %+v has the wrong envelope", a)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// claimedTask is a Working runner task with a live claim on turn 1.
func claimedTask(t *testing.T, owner *pgxpool.Pool, store postgres.Store, goal string) (string, string, string) {
	t.Helper()
	ctx := context.Background()
	task := reach(t, store, goal, domain.Working)
	markTaskRunnerOwned(t, owner, task.ID)
	run, err := taskapp.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
	if err != nil {
		t.Fatalf("ClaimRun = %v", err)
	}
	return task.ID, run.ID, claim.Token
}

// startTaskRiver runs the task workers on a real River client until the test ends.
func startTaskRiver(t *testing.T, owner *pgxpool.Pool, store postgres.Store) *jobs.Client {
	t.Helper()
	workers := river.NewWorkers()
	postgres.AddSettleWorker(workers, store)
	postgres.AddSweepWorker(workers, store)
	postgres.AddReconcileWorker(workers, store)
	taskapp.AddRunWorker(workers, wakeTestRunner{})
	client, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(taskapp.RunQueue, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})
	return client
}

func TestTaskLedgerTotalsScope(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := reach(t, store, "Ledger totals scope", domain.Working)
	claimA, claimB := uuid.NewString(), uuid.NewString()
	insertTaskLedger(t, owner, task.ID, claimA, 100)
	insertTaskLedger(t, owner, task.ID, claimA, 200)
	insertTaskLedger(t, owner, task.ID, claimB, -1)
	insertTaskLedger(t, owner, task.ID, "", 50)

	type total struct {
		task, claim string
		micro       int64
	}
	totals := func(pool *pgxpool.Pool, settings map[string]string) ([]total, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for key, value := range settings {
			if _, err := tx.Exec(ctx, `SELECT set_config($1, $2, true)`, key, value); err != nil {
				return nil, err
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT task_id::text, claim_token::text, total_micro_usd
			FROM gateway.task_ledger_totals(NULL, NULL)
			ORDER BY claim_token`)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(row pgx.CollectableRow) (total, error) {
			var r total
			err := row.Scan(&r.task, &r.claim, &r.micro)
			return r, err
		})
	}
	ownerSettings := map[string]string{"upmo.user_id": ownerUser}
	want := []total{{task.ID, claimA, 300}, {task.ID, claimB, 0}}
	if claimB < claimA {
		want = []total{{task.ID, claimB, 0}, {task.ID, claimA, 300}}
	}
	expect := func(name string, pool *pgxpool.Pool, settings map[string]string, want []total) {
		t.Helper()
		got, err := totals(pool, settings)
		if err != nil {
			t.Fatalf("%s: task_ledger_totals = %v", name, err)
		}
		if len(want) == 0 && len(got) == 0 {
			return
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: task_ledger_totals = %+v, want %+v", name, got, want)
		}
	}

	runner := store.Runner
	expect("owner", runner, ownerSettings, want)
	expect("teammate with an edit share", runner, map[string]string{
		"upmo.user_id": otherUser, "upmo.allow": "task:view,task:edit", "upmo.shared_edit": "{" + task.ID + "}",
	}, nil)
	expect("user unset", runner, nil, nil)
	expect("user empty", runner, map[string]string{"upmo.user_id": ""}, nil)
	if err := gateway.AnonymiseUser(ctx, owner, ownerUser); err != nil {
		t.Fatal(err)
	}
	expect("owner after anonymise", runner, ownerSettings, want)

	for name, pool := range map[string]*pgxpool.Pool{
		"upmo_app login":       pgtest.AppLogin(t, owner),
		"upmo_gateway login":   pgtest.Login(t, owner, "upmo_gateway"),
		"upmo_sandbox login":   pgtest.Login(t, owner, "upmo_sandbox"),
		"SET ROLE upmo_runner": pgtest.As(t, owner, "upmo_runner"),
	} {
		if got, err := totals(pool, ownerSettings); sqlState(err) != "42501" {
			t.Fatalf("%s: task_ledger_totals = %+v, %v, want 42501", name, got, err)
		}
	}
}

func TestReconcileSumsRetriesAndNullCost(t *testing.T) {
	ctx := context.Background()

	t.Run("every paid attempt of one call is charged", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		client := openRouteGateway(t, owner, []string{"m1", "m2"}, scriptedStream(func(model string) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
			if model == "m1" {
				return failedAnswer(100)
			}
			return planAnswer(200)
		}))
		if err := ledgerWorker(store, client).RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn = %v", err)
		}
		var token string
		if err := owner.QueryRow(ctx, `SELECT claim_token::text FROM tasks.settlements WHERE task_id = $1::uuid`, task.ID).Scan(&token); err != nil {
			t.Fatalf("turn settlement: %v", err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM gateway.ledger WHERE source_id = $1::uuid AND claim_token IS NOT NULL`, task.ID); got != 2 {
			t.Fatalf("tagged ledger rows = %d, want 2", got)
		}
		if got, spent := settlementAmount(t, owner, task.ID, token), spentOf(t, owner, task.ID); got != 200 || spent != 200 {
			t.Fatalf("after the turn: settlement = %d, spent = %d, want 200, 200", got, spent)
		}

		reconcileAll(t, store)
		if got, spent := settlementAmount(t, owner, task.ID, token), spentOf(t, owner, task.ID); got != 300 || spent != 300 {
			t.Fatalf("after reconcile: settlement = %d, spent = %d, want 300, 300", got, spent)
		}
		audits := settleAudits(t, owner, task.ID)
		wantReconcile := settleAudit{Mode: "reconcile", Claim: token, Credential: "service", Amount: 100, SpentFrom: 200, SpentTo: 300}
		if len(audits) != 2 || audits[0].Mode != "turn" || audits[0].Amount != 200 || audits[1] != wantReconcile {
			t.Fatalf("task.settle audits = %+v, want a turn of 200 then %+v", audits, wantReconcile)
		}
	})

	t.Run("unpriced rows count as zero and never lower a settlement", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		released := reach(t, store, "Unpriced released claim", domain.Working)
		releasedToken := uuid.NewString()
		insertTaskLedger(t, owner, released.ID, releasedToken, -1)
		taskID, runID, token := claimedTask(t, owner, store, "Estimated turn")
		insertTaskLedger(t, owner, taskID, token, -1)
		if err := settleViaRunnerTx(ctx, store, taskID, runID, token, 500, 1, 0); err != nil {
			t.Fatalf("SettleTx = %v", err)
		}

		for pass := 1; pass <= 2; pass++ {
			reconcileAll(t, store)
			if got, spent := settlementAmount(t, owner, released.ID, releasedToken), spentOf(t, owner, released.ID); got != 0 || spent != 0 {
				t.Fatalf("pass %d: unpriced claim settlement = %d, spent = %d, want 0, 0", pass, got, spent)
			}
			if audits := settleAudits(t, owner, released.ID); len(audits) != 0 {
				t.Fatalf("pass %d: unpriced claim audits = %+v, want none", pass, audits)
			}
			if got, spent := settlementAmount(t, owner, taskID, token), spentOf(t, owner, taskID); got != 500 || spent != 500 {
				t.Fatalf("pass %d: estimated turn settlement = %d, spent = %d, want 500, 500", pass, got, spent)
			}
			if audits := settleAudits(t, owner, taskID); len(audits) != 1 || audits[0].Mode != "turn" {
				t.Fatalf("pass %d: estimated turn audits = %+v, want one turn", pass, audits)
			}
		}
	})
}

func TestSettleOrphanUsesLedgerTotal(t *testing.T) {
	ctx := context.Background()

	// fencedTurn runs one real turn: link 1 fails after a paid attempt (100),
	// link 2 answers (200) only after the owner moved the claim token, so the
	// turn cannot commit and records an orphan charge of 200.
	fencedTurn := func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, task taskapp.Task, run taskapp.Run) string {
		t.Helper()
		inModel := make(chan struct{})
		release := make(chan struct{})
		client := openRouteGateway(t, owner, []string{"m1", "m2"}, scriptedStream(func(model string) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
			if model == "m1" {
				return failedAnswer(100)
			}
			close(inModel)
			<-release
			return planAnswer(200)
		}))
		unblock := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unblock)
		workerErr := make(chan error, 1)
		go func() {
			workerErr <- ledgerWorker(store, client).RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		}()
		select {
		case <-inModel:
		case err := <-workerErr:
			t.Fatalf("worker exited before the second link: %v", err)
		}
		var token string
		err := owner.QueryRow(ctx, `SELECT claim_token::text FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&token)
		if err == nil {
			_, err = owner.Exec(ctx, `UPDATE tasks.tasks SET claim_token = uuidv7() WHERE id = $1::uuid`, task.ID)
		}
		unblock()
		if err != nil {
			t.Fatal(err)
		}
		var snooze *river.JobSnoozeError
		if err := <-workerErr; !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("RunTaskTurn = %v, want JobSnooze(30s) (fenced)", err)
		}
		return token
	}
	wantOrphan := func(t *testing.T, owner *pgxpool.Pool, taskID, token string) {
		t.Helper()
		if got, spent := settlementAmount(t, owner, taskID, token), spentOf(t, owner, taskID); got != 300 || spent != 300 {
			t.Fatalf("orphan settlement = %d, spent = %d, want 300, 300", got, spent)
		}
		want := settleAudit{Mode: "orphan", Claim: token, Credential: "run", Amount: 300, SpentFrom: 0, SpentTo: 300}
		if audits := settleAudits(t, owner, taskID); len(audits) != 1 || audits[0] != want {
			t.Fatalf("task.settle audits = %+v, want only %+v", audits, want)
		}
	}

	t.Run("River settle worker charges the ledger total", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		token := fencedTurn(t, owner, store, task, run)
		if got := taskInt(t, owner, `SELECT amount FROM tasks.orphan_charges WHERE task_id = $1::uuid`, task.ID); got != 200 {
			t.Fatalf("orphan charge = %d, want 200", got)
		}
		startTaskRiver(t, owner, store)
		deadline := time.Now().Add(10 * time.Second)
		for spentOf(t, owner, task.ID) == 0 && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		wantOrphan(t, owner, task.ID, token)
	})

	t.Run("inline fallback charges the ledger total", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		// Without orphan_charges the runner cannot record the charge and settles inline.
		if _, err := owner.Exec(ctx, `DROP TABLE tasks.orphan_charges`); err != nil {
			t.Fatal(err)
		}
		token := fencedTurn(t, owner, store, task, run)
		wantOrphan(t, owner, task.ID, token)
	})

	t.Run("untagged claim settles at actual and a later ledger row tops up", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		untagged := reach(t, store, "Untagged orphan", domain.Working)
		untaggedToken := uuid.NewString()
		if err := store.SettleOrphan(ctx, ownerAccess, untagged.ID, untaggedToken, 700); err != nil {
			t.Fatalf("untagged SettleOrphan = %v", err)
		}
		if got, spent := settlementAmount(t, owner, untagged.ID, untaggedToken), spentOf(t, owner, untagged.ID); got != 700 || spent != 700 {
			t.Fatalf("untagged settlement = %d, spent = %d, want 700, 700", got, spent)
		}

		tagged := reach(t, store, "Orphan before a late ledger row", domain.Working)
		token := uuid.NewString()
		insertTaskLedger(t, owner, tagged.ID, token, 200)
		if err := store.SettleOrphan(ctx, ownerAccess, tagged.ID, token, 200); err != nil {
			t.Fatalf("tagged SettleOrphan = %v", err)
		}
		insertTaskLedger(t, owner, tagged.ID, token, 100)
		reconcileAll(t, store)
		if got, spent := settlementAmount(t, owner, tagged.ID, token), spentOf(t, owner, tagged.ID); got != 300 || spent != 300 {
			t.Fatalf("topped up settlement = %d, spent = %d, want 300, 300", got, spent)
		}
		audits := settleAudits(t, owner, tagged.ID)
		wantReconcile := settleAudit{Mode: "reconcile", Claim: token, Credential: "service", Amount: 100, SpentFrom: 200, SpentTo: 300}
		if len(audits) != 2 || audits[0].Mode != "orphan" || audits[0].Amount != 200 || audits[1] != wantReconcile {
			t.Fatalf("task.settle audits = %+v, want an orphan of 200 then %+v", audits, wantReconcile)
		}
		if got, spent := settlementAmount(t, owner, untagged.ID, untaggedToken), spentOf(t, owner, untagged.ID); got != 700 || spent != 700 {
			t.Fatalf("untagged after reconcile: settlement = %d, spent = %d, want 700, 700", got, spent)
		}
	})
}

func TestReconcileFencesExpiredAndSkipsLive(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	// (a) A paused task whose current claim expired: only the periodic job can charge it.
	expiredID, expiredRun, expiredToken := claimedTask(t, owner, store, "Expired claim")
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true, lease_until = now() - interval '1 second' WHERE id = $1::uuid`, expiredID); err != nil {
		t.Fatal(err)
	}
	insertTaskLedger(t, owner, expiredID, expiredToken, 300)
	expiredSpent := spentOf(t, owner, expiredID)

	// (b) A task whose current claim is still live.
	liveID, liveRun, liveToken := claimedTask(t, owner, store, "Live claim")
	insertTaskLedger(t, owner, liveID, liveToken, 300)
	liveSpent := spentOf(t, owner, liveID)
	leaseOf := func() (string, string) {
		t.Helper()
		var token, lease string
		if err := owner.QueryRow(ctx, `SELECT COALESCE(claim_token::text, ''), COALESCE(lease_until::text, '') FROM tasks.tasks WHERE id = $1::uuid`, liveID).Scan(&token, &lease); err != nil {
			t.Fatal(err)
		}
		return token, lease
	}
	_, liveLease := leaseOf()

	reconcileAll(t, store)

	var claimNull, leaseNull bool
	var reserved int64
	if err := owner.QueryRow(ctx, `SELECT claim_token IS NULL, lease_until IS NULL, reserved FROM tasks.tasks WHERE id = $1::uuid`, expiredID).Scan(&claimNull, &leaseNull, &reserved); err != nil {
		t.Fatal(err)
	}
	if !claimNull || !leaseNull || reserved != 0 {
		t.Fatalf("expired claim after reconcile: claim null = %t, lease null = %t, reserved = %d, want true, true, 0", claimNull, leaseNull, reserved)
	}
	if got, spent := settlementAmount(t, owner, expiredID, expiredToken), spentOf(t, owner, expiredID); got != 300 || spent != expiredSpent+300 {
		t.Fatalf("expired claim settlement = %d, spent = %d, want 300, %d", got, spent, expiredSpent+300)
	}
	wantExpired := []settleAudit{{Mode: "reconcile", Claim: expiredToken, Credential: "service", Amount: 300, SpentFrom: expiredSpent, SpentTo: expiredSpent + 300, PausedFrom: true, PausedTo: true}}
	if audits := settleAudits(t, owner, expiredID); !slices.Equal(audits, wantExpired) {
		t.Fatalf("expired claim audits = %+v, want %+v", audits, wantExpired)
	}
	// The paused task gives its slot back once its claim is fenced.
	assertRunEndedWithAudit(t, owner, expiredRun, string(domain.RunAdmitted), 2)

	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.settlements WHERE task_id = $1::uuid`, liveID); got != 0 {
		t.Fatalf("live claim settlements = %d, want 0", got)
	}
	if audits := settleAudits(t, owner, liveID); len(audits) != 0 {
		t.Fatalf("live claim audits = %+v, want none", audits)
	}
	if token, lease := leaseOf(); token != liveToken || lease != liveLease {
		t.Fatalf("live claim = (%s, %s), want unchanged (%s, %s)", token, lease, liveToken, liveLease)
	}
	if err := settleViaRunnerTx(ctx, store, liveID, liveRun, liveToken, 300, 1, 0); err != nil {
		t.Fatalf("live claim SettleTx = %v", err)
	}
	if got := spentOf(t, owner, liveID); got != liveSpent+300 {
		t.Fatalf("live claim spent = %d, want %d", got, liveSpent+300)
	}

	// (c) Nothing is left to charge.
	reconcileAll(t, store)
	if audits := settleAudits(t, owner, liveID); len(audits) != 1 || audits[0].Mode != "turn" || audits[0].Amount != 300 {
		t.Fatalf("live claim audits after a second reconcile = %+v, want one turn of 300", audits)
	}
	if got, spent := settlementAmount(t, owner, liveID, liveToken), spentOf(t, owner, liveID); got != 300 || spent != liveSpent+300 {
		t.Fatalf("live claim after a second reconcile: settlement = %d, spent = %d, want 300, %d", got, spent, liveSpent+300)
	}
	if audits := settleAudits(t, owner, expiredID); !slices.Equal(audits, wantExpired) {
		t.Fatalf("expired claim audits after a second reconcile = %+v, want %+v", audits, wantExpired)
	}
}

func TestLateWriteTopsUpOnce(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	inModel := make(chan struct{})
	release := make(chan struct{})
	client := openRouteGateway(t, owner, []string{"m1", "m2"}, scriptedStream(func(model string) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
		if model == "m1" {
			return failedAnswer(100)
		}
		close(inModel)
		<-release
		return planAnswer(200)
	}))
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workerErr := make(chan error, 1)
	go func() {
		workerErr <- ledgerWorker(store, client).RunTaskTurn(workerCtx, taskJob(task, run, 1, time.Now()))
	}()
	select {
	case <-inModel:
	case err := <-workerErr:
		t.Fatalf("worker exited before the second link: %v", err)
	}
	cancel()
	var snooze *river.JobSnoozeError
	if err := <-workerErr; !errors.As(err, &snooze) {
		t.Fatalf("canceled RunTaskTurn = %v, want a JobSnooze", err)
	}
	if !taskBool(t, owner, `SELECT claim_token IS NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
		t.Fatal("canceled turn kept its claim, want it released")
	}
	var token string
	if err := owner.QueryRow(ctx, `SELECT claim_token::text FROM gateway.ledger WHERE source_id = $1::uuid AND claim_token IS NOT NULL`, task.ID).Scan(&token); err != nil {
		t.Fatalf("first ledger row: %v", err)
	}

	reconcileAll(t, store)
	if got, spent := settlementAmount(t, owner, task.ID, token), spentOf(t, owner, task.ID); got != 100 || spent != 100 {
		t.Fatalf("first reconcile: settlement = %d, spent = %d, want 100, 100", got, spent)
	}
	first := settleAudit{Mode: "reconcile", Claim: token, Credential: "service", Amount: 100, SpentFrom: 0, SpentTo: 100}
	if audits := settleAudits(t, owner, task.ID); !slices.Equal(audits, []settleAudit{first}) {
		t.Fatalf("first reconcile audits = %+v, want %+v", audits, first)
	}

	// The second link answers late; the gateway still writes its row.
	unblock()
	deadline := time.Now().Add(10 * time.Second)
	for taskInt(t, owner, `SELECT count(*) FROM gateway.ledger WHERE source_id = $1::uuid AND claim_token IS NOT NULL`, task.ID) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the late ledger row never arrived")
		}
		time.Sleep(25 * time.Millisecond)
	}

	second := settleAudit{Mode: "reconcile", Claim: token, Credential: "service", Amount: 200, SpentFrom: 100, SpentTo: 300}
	for pass := 2; pass <= 3; pass++ {
		reconcileAll(t, store)
		if got, spent := settlementAmount(t, owner, task.ID, token), spentOf(t, owner, task.ID); got != 300 || spent != 300 {
			t.Fatalf("reconcile %d: settlement = %d, spent = %d, want 300, 300", pass, got, spent)
		}
		if audits := settleAudits(t, owner, task.ID); !slices.Equal(audits, []settleAudit{first, second}) {
			t.Fatalf("reconcile %d audits = %+v, want %+v", pass, audits, []settleAudit{first, second})
		}
	}
}

func TestReconcileChainsClaimsInOnePass(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	// An open task starts under budget: held 0, spent 0, not paused, no claim.
	task := reach(t, store, "Two released claims", domain.Working)
	costs := map[string]int64{uuid.NewString(): 100, uuid.NewString(): 200}
	var tokens []string
	for token, cost := range costs {
		insertTaskLedger(t, owner, task.ID, token, cost)
		tokens = append(tokens, token)
	}
	slices.Sort(tokens)

	reconcileAll(t, store)

	for _, token := range tokens {
		if got := settlementAmount(t, owner, task.ID, token); got != costs[token] {
			t.Fatalf("settlement %s = %d, want %d", token, got, costs[token])
		}
	}
	if spent, paused := spentOf(t, owner, task.ID), taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID); spent != 300 || paused {
		t.Fatalf("spent = %d, paused = %t, want 300, false", spent, paused)
	}
	lo, hi := costs[tokens[0]], costs[tokens[1]]
	want := []settleAudit{
		{Mode: "reconcile", Claim: tokens[0], Credential: "service", Amount: lo, SpentFrom: 0, SpentTo: lo},
		{Mode: "reconcile", Claim: tokens[1], Credential: "service", Amount: hi, SpentFrom: lo, SpentTo: 300},
	}
	if audits := settleAudits(t, owner, task.ID); !slices.Equal(audits, want) {
		t.Fatalf("task.settle audits = %+v, want %+v", audits, want)
	}
}

func TestReconcileJobOnRiver(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := reach(t, store, "Failed task with spend", domain.Failed)
	token := uuid.NewString()
	insertTaskLedger(t, owner, task.ID, token, 150)

	client := startTaskRiver(t, owner, store)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inserted, err := client.InsertTx(ctx, tx, taskapp.ReconcileJobArgs{}, nil)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var state string
		if err := owner.QueryRow(ctx, `SELECT state::text FROM platform.river_job WHERE id = $1`, inserted.Job.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task_reconcile job state = %q after 10s, want completed", state)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := settlementAmount(t, owner, task.ID, token); got != 150 {
		t.Fatalf("settlement = %d, want 150", got)
	}
}

func TestLedgerLookupFailsClosed(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
	if err != nil {
		t.Fatalf("ClaimRun A = %v", err)
	}
	insertTaskLedger(t, owner, task.ID, claim.Token, 300)
	for _, stmt := range []string{
		`UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`,
		`INSERT INTO tasks.orphan_charges (task_id, token, amount) VALUES ($1::uuid, $2::uuid, 300)`,
	} {
		args := []any{task.ID}
		if strings.Contains(stmt, "$2") {
			args = append(args, claim.Token)
		}
		if _, err := owner.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `REVOKE EXECUTE ON FUNCTION gateway.task_ledger_totals(uuid, uuid) FROM upmo_runner`); err != nil {
		t.Fatal(err)
	}
	spent := spentOf(t, owner, task.ID)
	status := taskStatus(t, owner, task.ID)

	_, err = store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
	if err == nil || errors.Is(err, taskapp.ErrAccess) || errors.Is(err, taskapp.ErrGone) || errors.Is(err, taskapp.ErrNotRunnable) {
		t.Fatalf("ClaimRun B = %v, want a lookup error that is not ErrAccess, ErrGone or ErrNotRunnable", err)
	}
	client, calls := countedGateway(t)
	var snooze *river.JobSnoozeError
	if err := ledgerWorker(store, client).RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn = %v, want JobSnooze(30s)", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("gateway calls = %d, want 0", n)
	}
	settle := postgres.SettleWorker{Store: store}
	settleErr := settle.Work(ctx, &river.Job[taskapp.SettleJobArgs]{Args: taskapp.SettleJobArgs{TaskID: task.ID, UserID: ownerUser, Token: claim.Token}})
	var cancelErr *river.JobCancelError
	if settleErr == nil || errors.As(settleErr, &cancelErr) {
		t.Fatalf("SettleWorker.Work = %v, want a retryable error", settleErr)
	}
	reconcile := postgres.ReconcileWorker{Store: store}
	if err := reconcile.Work(ctx, &river.Job[taskapp.ReconcileJobArgs]{}); err == nil {
		t.Fatal("ReconcileWorker.Work = nil, want the lookup error")
	}

	var current string
	if err := owner.QueryRow(ctx, `SELECT COALESCE(claim_token::text, '') FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if current != claim.Token {
		t.Fatalf("claim token = %q, want unchanged %q", current, claim.Token)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.settlements WHERE task_id = $1::uuid`, task.ID); got != 0 {
		t.Fatalf("settlements = %d, want 0", got)
	}
	if got := spentOf(t, owner, task.ID); got != spent {
		t.Fatalf("spent = %d, want unchanged %d", got, spent)
	}
	if audits := settleAudits(t, owner, task.ID); len(audits) != 0 {
		t.Fatalf("task.settle audits = %+v, want none", audits)
	}
	if got := taskStatus(t, owner, task.ID); got != status {
		t.Fatalf("status = %q, want unchanged %q", got, status)
	}
}
