//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// choiceInstall is the worker's install route; no route of that name exists.
const choiceInstall = "task-install"

const choicePlanReply = `{"done":{"model":"m","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"}]}]}}]}}`

// choiceAccount adds an account everyone may use, of vendor, listing model.
func choiceAccount(t *testing.T, owner *pgxpool.Pool, name, vendor, plan, model string) string {
	t.Helper()
	var id string
	if err := owner.QueryRow(context.Background(), `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		VALUES ($1::uuid, 'everyone', '{}'::uuid[], $2, $3, 'fake', $2, $4, false, 'Connected')
		RETURNING id::text`, ownerUser, name, vendor, plan).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 1)`, id, model); err != nil {
		t.Fatal(err)
	}
	return id
}

// choiceGateway records each request body and answers with a plan.
type choiceGateway struct {
	mu     sync.Mutex
	bodies []map[string]json.RawMessage
	// before runs under mu before the answer, so the test reads what it
	// saw after first.
	before func()
}

func (g *choiceGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]json.RawMessage
	_ = json.Unmarshal(raw, &body)
	g.mu.Lock()
	if g.before != nil {
		g.before()
	}
	g.bodies = append(g.bodies, body)
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-ndjson")
	_, _ = fmt.Fprintln(w, choicePlanReply)
}

func (g *choiceGateway) first(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) == 0 {
		t.Fatal("no gateway call")
	}
	return g.bodies[0]
}

func requireField(t *testing.T, body map[string]json.RawMessage, key, want string) {
	t.Helper()
	if got := string(body[key]); got != want {
		t.Fatalf("body[%q] = %s, want %s (body %v)", key, got, want, body)
	}
}

func requireNoField(t *testing.T, body map[string]json.RawMessage, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if raw, ok := body[key]; ok {
			t.Fatalf("body has %q = %s, want absent", key, raw)
		}
	}
}

func TestTaskRunUsesTheOwnersSavedRoute(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	account := choiceAccount(t, owner, "saved-route-account", "openai", "subscription", "saved-route-model")
	var routeID string
	if err := owner.QueryRow(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ('owner-saved', 'chat', true) RETURNING id::text`).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) VALUES ($1::uuid, 1, $2::uuid, 'saved-route-model')`, routeID, account); err != nil {
		t.Fatal(err)
	}
	recorded := &choiceGateway{}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	var asked []string
	worker := postgres.TaskRunWorker{
		Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, DefaultRoute: choiceInstall,
		SavedDefault: func(_ context.Context, ownerID string) (*domain.SavedChoice, error) {
			asked = append(asked, ownerID)
			return &domain.SavedChoice{RouteID: routeID}, nil
		},
	}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := taskStatus(t, owner, task.ID); got == string(domain.Failed) {
		t.Fatalf("status = %s", got)
	}
	if len(asked) != 1 || asked[0] != ownerUser {
		t.Fatalf("SavedDefault asked for %v, want [%s]", asked, ownerUser)
	}
	body := recorded.first(t)
	requireField(t, body, "route", `"`+choiceInstall+`"`)
	requireField(t, body, "default_route", "true")
	requireField(t, body, "stored", "true")
	requireField(t, body, "route_id", `"`+routeID+`"`)
	requireField(t, body, "source", `"task"`)
	requireNoField(t, body, "pin", "no_fallback", "credential_ref")
}

func TestTaskRunWithNoChatRouteRunsOnTheAutomaticOrder(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	// The cheaper vendor's account comes first in the implicit order (by name).
	choiceAccount(t, owner, "a-cheap", "cheapco", gateway.PlanMetered, "cheap-model")
	choiceAccount(t, owner, "b-dear", "dearco", gateway.PlanMetered, "dear-model")
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.prices (vendor, model, version, input_usd_per_mtok, output_usd_per_mtok)
		VALUES ('cheapco', 'cheap-model', 'test', 1, 1), ('dearco', 'dear-model', 'test', 1000, 1000)`); err != nil {
		t.Fatal(err)
	}
	var reserved int64 = -1
	recorded := &choiceGateway{}
	recorded.before = func() {
		if reserved < 0 {
			// The handler runs off the test goroutine: a failed read leaves -1.
			_ = owner.QueryRow(ctx, `SELECT reserved FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&reserved)
		}
	}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, DefaultRoute: choiceInstall}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := taskStatus(t, owner, task.ID); got == string(domain.Failed) {
		t.Fatalf("status = %s", got)
	}
	body := recorded.first(t)
	requireField(t, body, "route", `"`+choiceInstall+`"`)
	requireField(t, body, "default_route", "true")
	requireNoField(t, body, "stored", "route_id", "pin", "no_fallback")
	// cheapco's highest rate is 2 USD per Mtok (twice the input), dearco's 2000.
	const cheapRate, dearRate = 2_000_000, 2_000_000_000
	low := gateway.ReserveEstimate(gateway.PlanMetered, cheapRate, 0, 4096)
	high := gateway.ReserveEstimate(gateway.PlanMetered, cheapRate, 64<<10, 4096)
	if reserved < low || reserved > high || high >= gateway.ReserveEstimate(gateway.PlanMetered, dearRate, 0, 4096) {
		t.Fatalf("reserved = %d, want the cheapco estimate in [%d, %d]", reserved, low, high)
	}
}
