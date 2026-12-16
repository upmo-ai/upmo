//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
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

// choiceRoute adds an installed chat route named name with one hop: model on
// account.
func choiceRoute(t *testing.T, owner *pgxpool.Pool, name, account, model string) string {
	t.Helper()
	var id string
	if err := owner.QueryRow(context.Background(), `INSERT INTO gateway.routes (name, capability, installed) VALUES ($1, 'chat', true) RETURNING id::text`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) VALUES ($1::uuid, 1, $2::uuid, $3)`, id, account, model); err != nil {
		t.Fatal(err)
	}
	return id
}

// choiceAgents serves the agent agent points at, so a test can change its
// route and model between steps.
type choiceAgents struct{ agent *agentapp.Agent }

func (a choiceAgents) GetAgent(context.Context, agentapp.Access, string) (agentapp.Agent, error) {
	return *a.agent, nil
}

func choiceAgent() *agentapp.Agent {
	return &agentapp.Agent{ID: behaviorAgentID, Name: "Runner", Enabled: true, Share: agentapp.AgentShare{CanUse: true}}
}

// savedReader answers each person's saved default from saved and records
// whom it was asked for.
type savedReader struct {
	saved map[string]*domain.SavedChoice
	err   error
	asked []string
}

func (r *savedReader) read(_ context.Context, ownerID string) (*domain.SavedChoice, error) {
	r.asked = append(r.asked, ownerID)
	return r.saved[ownerID], r.err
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

// count is the number of gateway calls so far.
func (g *choiceGateway) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.bodies)
}

// last is the latest request body.
func (g *choiceGateway) last(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) == 0 {
		t.Fatal("no gateway call")
	}
	return g.bodies[len(g.bodies)-1]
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

func TestTaskRunUsesTheOwnersSavedModel(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	account := choiceAccount(t, owner, "saved-model-account", "openai", "subscription", "saved-model")
	recorded := &choiceGateway{}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	reader := &savedReader{saved: map[string]*domain.SavedChoice{ownerUser: {AccountID: account, ModelID: "saved-model"}}}
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := taskStatus(t, owner, task.ID); got == string(domain.Failed) {
		t.Fatalf("status = %s", got)
	}
	body := recorded.first(t)
	requireField(t, body, "route", `"`+choiceInstall+`"`)
	requireField(t, body, "default_route", "true")
	requireField(t, body, "stored", "true")
	requireField(t, body, "pin", `{"account_id":"`+account+`","model":"saved-model"}`)
	requireNoField(t, body, "route_id", "no_fallback", "credential_ref")
}

func TestTaskRunNeverUsesAnotherPersonsSavedDefault(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	choiceAccount(t, owner, "owner-account", "openai", "subscription", "owner-model")
	theirs := choiceAccount(t, owner, "other-account", "openai", "subscription", "other-model")
	// Everyone sees the task; another member and an admin have a saved
	// default, the owner has none.
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET visibility = 'everyone' WHERE id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	recorded := &choiceGateway{}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	reader := &savedReader{saved: map[string]*domain.SavedChoice{
		otherUser: {AccountID: theirs, ModelID: "other-model"},
		adminUser: {AccountID: theirs, ModelID: "other-model"},
	}}
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if len(reader.asked) != 1 || reader.asked[0] != ownerUser {
		t.Fatalf("SavedDefault asked for %v, want [%s]", reader.asked, ownerUser)
	}
	body := recorded.first(t)
	requireField(t, body, "route", `"`+choiceInstall+`"`)
	requireField(t, body, "default_route", "true")
	requireNoField(t, body, "stored", "route_id", "pin")
}

func TestTaskRunAgentLevelWinsWhole(t *testing.T) {
	t.Run("agent route", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		account := choiceAccount(t, owner, "agent-account", "openai", "subscription", "agent-model")
		choiceRoute(t, owner, "agent-route", account, "agent-model")
		saved := choiceRoute(t, owner, "owner-saved", account, "agent-model")
		recorded := &choiceGateway{}
		client, closeServer := openTaskGateway(t, recorded)
		defer closeServer()
		agent := choiceAgent()
		agent.DefaultRoute = "agent-route"
		reader := &savedReader{saved: map[string]*domain.SavedChoice{ownerUser: {RouteID: saved}}}
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: choiceAgents{agent}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if len(reader.asked) != 0 {
			t.Fatalf("SavedDefault asked for %v, want no call", reader.asked)
		}
		body := recorded.first(t)
		requireField(t, body, "route", `"agent-route"`)
		requireNoField(t, body, "default_route", "stored", "route_id", "pin")
	})
	t.Run("agent provider only", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		account := choiceAccount(t, owner, "implicit-account", "openai", "subscription", "implicit-model")
		saved := choiceRoute(t, owner, "owner-saved", account, "implicit-model")
		recorded := &choiceGateway{}
		client, closeServer := openTaskGateway(t, recorded)
		defer closeServer()
		agent := choiceAgent()
		agent.DefaultModelProvider = "openai"
		reader := &savedReader{saved: map[string]*domain.SavedChoice{ownerUser: {RouteID: saved}}}
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: choiceAgents{agent}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if len(reader.asked) != 0 {
			t.Fatalf("SavedDefault asked for %v, want no call", reader.asked)
		}
		body := recorded.first(t)
		requireField(t, body, "route", `"`+choiceInstall+`"`)
		requireField(t, body, "default_route", "true")
		requireNoField(t, body, "stored", "route_id", "pin")
	})
}

func TestTaskRunSavedDefaultReadErrorSnoozes(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	choiceAccount(t, owner, "usable-account", "openai", "subscription", "usable-model")
	recorded := &choiceGateway{}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	reader := &savedReader{err: errors.New("defaults down")}
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
	err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn = %v, want a 30s JobSnooze", err)
	}
	if n := recorded.count(); n != 0 {
		t.Fatalf("gateway calls = %d, want 0", n)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
		t.Fatalf("status = %s, want %s", got, domain.Planning)
	}
	if !taskBool(t, owner, `SELECT claim_token IS NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
		t.Fatal("claim kept, want it released")
	}
	if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 1 {
		t.Fatalf("snoozes = %d, want 1", got)
	}
}

func TestTaskRunResolvesEachStep(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	account := choiceAccount(t, owner, "step-account", "openai", "subscription", "step-model")
	first := choiceRoute(t, owner, "saved-first", account, "step-model")
	second := choiceRoute(t, owner, "saved-second", account, "step-model")
	choiceRoute(t, owner, "agent-route", account, "step-model")
	// Step 1 plans, step 2 answers with no tool (a nudge), step 3 finishes.
	replies := []string{
		choicePlanReply,
		`{"done":{"model":"m","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"text":"thinking"}}`,
		`{"done":{"model":"m","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"done","detail":"finished"}}]}}`,
	}
	recorded := &stepGateway{replies: replies}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	agent := choiceAgent()
	reader := &savedReader{saved: map[string]*domain.SavedChoice{ownerUser: {RouteID: first}}}
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: choiceAgents{agent}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
	step := func(seq int) map[string]json.RawMessage {
		t.Helper()
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, seq, time.Now())); err != nil {
			t.Fatalf("step %d: %v", seq, err)
		}
		if n := recorded.count(); n != seq {
			t.Fatalf("after step %d: gateway calls = %d (status %s)", seq, n, taskStatus(t, owner, task.ID))
		}
		return recorded.last(t)
	}
	if got := string(step(1)["route_id"]); got != `"`+first+`"` {
		t.Fatalf("step 1 route_id = %s, want %q", got, first)
	}
	reader.saved[ownerUser] = &domain.SavedChoice{RouteID: second}
	if got := string(step(2)["route_id"]); got != `"`+second+`"` {
		t.Errorf("step 2 route_id = %s, want %q (the saved route changed)", got, second)
	}
	agent.DefaultRoute = "agent-route"
	body := step(3)
	if got := string(body["route"]); got != `"agent-route"` {
		t.Errorf("step 3 route = %s, want \"agent-route\" (the agent route changed)", got)
	}
	for _, key := range []string{"default_route", "stored", "route_id"} {
		if raw, ok := body[key]; ok {
			t.Errorf("step 3 body has %q = %s, want absent", key, raw)
		}
	}
}

func TestTaskRunAgentModelWithoutRouteFallsBackToAutomatic(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	// No account lists the agent's model, so the call goes on the automatic order.
	choiceAccount(t, owner, "implicit-account", "otherco", "subscription", "implicit-model")
	recorded := &choiceGateway{}
	client, closeServer := openTaskGateway(t, recorded)
	defer closeServer()
	agent := choiceAgent()
	agent.DefaultModelProvider, agent.DefaultModelID = "openai", "agent-model"
	reader := &savedReader{}
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: choiceAgents{agent}, DefaultRoute: choiceInstall, SavedDefault: reader.read}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if got := taskStatus(t, owner, task.ID); got == string(domain.Failed) {
		t.Fatalf("status = %s", got)
	}
	if len(reader.asked) != 0 {
		t.Fatalf("SavedDefault asked for %v, want no call", reader.asked)
	}
	body := recorded.first(t)
	requireField(t, body, "route", `"`+choiceInstall+`"`)
	requireField(t, body, "default_route", "true")
	requireField(t, body, "pin", `{"model":"agent-model","provider":"openai"}`)
	requireNoField(t, body, "stored", "route_id")
}

// stepGateway records each request body and answers call n with replies[n].
type stepGateway struct {
	choiceGateway
	replies []string
}

func (g *stepGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]json.RawMessage
	_ = json.Unmarshal(raw, &body)
	g.mu.Lock()
	g.bodies = append(g.bodies, body)
	reply := g.replies[min(len(g.bodies), len(g.replies))-1]
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-ndjson")
	_, _ = fmt.Fprintln(w, reply)
}
