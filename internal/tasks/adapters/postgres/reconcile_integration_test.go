//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	gatewaypg "github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	gatewaydomain "github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	taskgateway "github.com/upmo-ai/upmo/internal/tasks/adapters/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const ledgerRoute = "ledger-route"

// ledgerStream is the provider behind the real gateway: every call answers a
// plan and reports cost micro-USD, so the gateway prices and records it.
type ledgerStream struct{ cost int64 }

func (ledgerStream) ChatStream(context.Context, gatewayapp.Attempt, gatewaydomain.Request, func(string) error) (gatewaydomain.Usage, gatewaydomain.FailureClass, error) {
	return gatewaydomain.Usage{}, gatewaydomain.ClassInternal, errors.New("ledger test: tool stream only")
}

func (s ledgerStream) ChatStreamTools(context.Context, gatewayapp.Attempt, gatewaydomain.Request, gatewayapp.StreamEvents) (gatewaydomain.ChatResult, gatewaydomain.FailureClass, error) {
	cost := s.cost
	return gatewaydomain.ChatResult{
		ToolCalls: []gatewaydomain.ToolCall{{ID: "plan-1", Name: "submit_plan", Arguments: json.RawMessage(
			`{"flow":"light","units":[{"unit":1,"title":"Prepare report","criteria":[{"criterion":1,"text":"Review source data","kind":"rule","source":"template"}]}]}`)}},
		StopReason: "tool_use",
		Usage:      gatewaydomain.Usage{Arrived: true, Input: 10, Output: 2, ReportedCostMicroUSD: &cost},
	}, gatewaydomain.ClassOK, nil
}

// openLedgerGateway serves the real gateway handler on a metered house link
// that writes gateway.ledger through a upmo_gateway login.
func openLedgerGateway(t *testing.T, owner *pgxpool.Pool, cost int64) taskgateway.Client {
	t.Helper()
	route := gatewaydomain.Route{
		Name:       ledgerRoute,
		Capability: gatewaydomain.CapChat,
		Links: []gatewaydomain.Link{{
			Position: 1,
			Account:  gatewaydomain.Account{ID: uuid.NewString(), Adapter: gatewaydomain.AdapterFake, CredentialRef: "ledger-ref", PlanKind: gatewaydomain.PlanMetered, House: true},
			Model:    "m1",
		}},
	}
	disp := gatewayapp.Dispatch{
		Routes:  coolingRouteReader{route: route},
		Secrets: coolingSecrets{"ledger-ref": "secret"},
		Ledger:  gatewaypg.Store{Pool: pgtest.Login(t, owner, "upmo_gateway")},
		Caps:    func(string) ([]string, bool) { return []string{"tools"}, true },
		Stream:  map[string]gatewayapp.StreamChatter{gatewaydomain.AdapterFake: ledgerStream{cost: cost}},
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
		}); err != nil {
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
	})
}
