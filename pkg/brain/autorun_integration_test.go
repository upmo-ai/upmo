//go:build integration

package brain

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/tasks"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	taskdomain "github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestBrainAutoRunOpenPlanApproveVerifying(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}

	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('autorun-install@example.test', sha256('autorun-install@example.test'::bytea), 'test', 'Install Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}

	const userID = "018f3b2c-7a10-7c4a-8e11-111111111111"
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, 'autorun-owner@example.test', sha256('autorun-owner@example.test'::bytea), 'test', 'Task Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`, userID); err != nil {
		t.Fatal(err)
	}

	var accountID, routeID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		VALUES ($1::uuid, 'everyone', '{}'::uuid[], 'autorun-provider', 'openai', 'fake', 'autorun_key', 'subscription', false, 'Connected')
		RETURNING id::text`, userID).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'task-model', 1)`, accountID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ('test', 'chat', true) RETURNING id::text`).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) VALUES ($1::uuid, 1, $2::uuid, 'task-model')`, routeID, accountID); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := calls.Add(1)
		w.Header().Set("Content-Type", "application/x-ndjson")
		if call == 1 {
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"plan","name":"submit_plan","arguments":{"has_impact":true,"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input files","kind":"rule"},{"criterion":2,"text":"Verify output summary","kind":"rule"}]}]}}]}}`)
			return
		}
		if call == 2 {
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"done","name":"task_done","arguments":{"summary":"complete"}}]}}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"verdict","name":"submit_verdict","arguments":{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"input checked"},{"unit":1,"criterion":2,"verdict":"pass","reason":"summary checked"}]}}]}}`)
	}))
	defer server.Close()

	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'g'}, 32))
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: "test", TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer brain.Close()

	agentStore := agents.NewStore(brain.deps.App)
	agent, err := agents.CreateAgent(ctx, agentStore, nil, agents.Access{UserID: userID, Allow: "agent:create,agent:view,agent:edit"}, agents.AgentFields{
		Name: "Auto runner agent", Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}

	sessions := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge)
	uid, err := identity.ParseUserID(userID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := sessions.Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}

	do := func(method, path, body, idempotencyKey string) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, reader)
		req.AddCookie(cookie)
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}
		rec := httptest.NewRecorder()
		brain.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Open auto_run task over authenticated HTTP -> 201 with full task JSON.
	openRec := do(http.MethodPost, "/api/tasks", `{"goal":"Run end to end","auto_run":true,"agent_id":"`+agent.ID+`"}`, uuid.NewString())
	if openRec.Code != http.StatusCreated {
		t.Fatalf("open = %d %s, want 201", openRec.Code, openRec.Body.String())
	}
	var opened map[string]any
	if err := json.Unmarshal(openRec.Body.Bytes(), &opened); err != nil {
		t.Fatal(err)
	}
	taskID, _ := opened["id"].(string)
	if taskID == "" || opened["phase"] != string(taskdomain.Planning) || opened["status"] != string(taskdomain.ShownWorking) ||
		opened["runner_owned"] != true || opened["agent_id"] != agent.ID || opened["run_state"] != "admitted" || opened["can_control"] != true {
		t.Fatalf("opened task JSON = %#v", opened)
	}

	// 2. Wait for River worker to plan and pause in Needs approval.
	deadline := time.Now().Add(5 * time.Second)
	var approvalID string
	for time.Now().Before(deadline) {
		var status string
		if err := owner.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == string(taskdomain.NeedsApproval) {
			if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending'`, taskID).Scan(&approvalID); err != nil {
				t.Fatal(err)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatal("task_run worker did not reach Needs approval with pending plan approval")
	}

	// 3. Owner approves the plan over authenticated HTTP.
	approveRec := do(http.MethodPost, "/api/approvals/"+approvalID+"/approve", `{}`, "")
	if approveRec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s, want 200", approveRec.Code, approveRec.Body.String())
	}

	// 4. Wait for the verifier turn to finish and reach Done.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := owner.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == string(taskdomain.Done) {
			if calls.Load() != 3 {
				t.Fatalf("gateway calls = %d, want 3", calls.Load())
			}
			getRec := do(http.MethodGet, "/api/tasks/"+taskID, "", "")
			if getRec.Code != http.StatusOK {
				t.Fatalf("get = %d %s", getRec.Code, getRec.Body.String())
			}
			var got map[string]any
			if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["phase"] != string(taskdomain.Verifying) || got["status"] != string(taskdomain.Done) || got["runner_owned"] != true || got["agent_id"] != agent.ID || got["run_state"] != "ended" || got["can_control"] != true {
				t.Fatalf("done task JSON = %#v", got)
			}
			sweepDeadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(sweepDeadline) {
				var completed, pending int
				if err := owner.QueryRow(ctx, `
					SELECT count(*) FILTER (WHERE state = 'completed'),
					       count(*) FILTER (WHERE state <> 'completed')
					FROM platform.river_job
					WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, userID).Scan(&completed, &pending); err != nil {
					t.Fatal(err)
				}
				if completed > 0 && pending == 0 {
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
			t.Fatalf("task_sweep job for user %s did not reach completed", userID)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("task_run worker did not reach Done after owner approval")
}

func TestAutoRunAgentUsabilityAtOpen(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}

	const (
		ownerID   = "018f3b2c-7a10-7c4a-8e11-111111111112"
		memberID  = "018f3b2c-7a10-7c4a-8e11-222222222222"
		managerID = "018f3b2c-7a10-7c4a-8e11-333333333332"
		teamID    = "018f3b2c-7a10-7c4a-8e11-444444444442"
	)
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('autorun-i2-install@example.test', sha256('autorun-i2-install@example.test'::bytea), 'test', 'Install Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES
			($1::uuid, 'autorun-i2-owner@example.test', sha256('autorun-i2-owner@example.test'::bytea), 'test', 'Owner', (SELECT id FROM identity.roles WHERE key = 'owner'), now()),
			($2::uuid, 'autorun-i2-member@example.test', sha256('autorun-i2-member@example.test'::bytea), 'test', 'Member', (SELECT id FROM identity.roles WHERE key = 'member'), now()),
			($3::uuid, 'autorun-i2-manager@example.test', sha256('autorun-i2-manager@example.test'::bytea), 'test', 'Manager', (SELECT id FROM identity.roles WHERE key = 'admin'), now())`,
		ownerID, memberID, managerID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO identity.teams (id, name) VALUES ($1::uuid, 'Agent Team A')`, teamID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, teamID, memberID); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"plan","name":"submit_plan","arguments":{"has_impact":true,"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"},{"criterion":2,"text":"Verify output","kind":"rule"}]}]}}]}}`)
	}))
	defer server.Close()

	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'g'}, 32))
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: "test", TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer brain.Close()

	agentStore := agents.NewStore(brain.deps.App)
	ownerAgentAccess := agents.Access{UserID: ownerID, Allow: "agent:create,agent:view,agent:edit,settings:manage"}
	memberAgentAccess := agents.Access{UserID: memberID, Allow: "agent:create,agent:view,agent:edit", Teams: "{" + teamID + "}"}

	disabledOwn, err := agents.CreateAgent(ctx, agentStore, nil, ownerAgentAccess, agents.AgentFields{
		Name: "Disabled own", Enabled: false, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	enabledOwn, err := agents.CreateAgent(ctx, agentStore, nil, ownerAgentAccess, agents.AgentFields{
		Name: "Enabled own", Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherPrivate, err := agents.CreateAgent(ctx, agentStore, nil, memberAgentAccess, agents.AgentFields{
		Name: "Member private", Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Team agent created directly so member owns a team-scoped agent that manager can view but not use.
	var teamAgentID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO agents.agents (owner_user_id, name, slug, enabled, visibility, team_ids, default_route, plan_approval)
		VALUES ($1::uuid, 'Team A agent', 'team-a-agent', true, 'team', ARRAY[$2::uuid], 'test', 'risky')
		RETURNING id::text`, memberID, teamID).Scan(&teamAgentID); err != nil {
		t.Fatal(err)
	}
	everyoneAgent, err := agents.CreateAgent(ctx, agentStore, nil, ownerAgentAccess, agents.AgentFields{
		Name: "Shared everyone", Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityEveryone,
	})
	if err != nil {
		t.Fatal(err)
	}

	sessions := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge)
	cookieFor := func(userID string) *http.Cookie {
		t.Helper()
		uid, err := identity.ParseUserID(userID)
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := sessions.Start(ctx, uid, "passkey", "")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: "__Host-upmo_session", Value: tok, Path: "/", Secure: true, HttpOnly: true}
	}
	ownerCookie := cookieFor(ownerID)
	memberCookie := cookieFor(memberID)
	managerCookie := cookieFor(managerID)

	doAs := func(cookie *http.Cookie, method, path, body, key string) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, reader)
		req.AddCookie(cookie)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		brain.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Manager (settings:manage, not on Team A) can see the team agent, proving visibility != usability.
	if see := doAs(managerCookie, http.MethodGet, "/api/agents/"+teamAgentID, "", ""); see.Code != http.StatusOK {
		t.Fatalf("manager GET team agent = %d %s, want 200", see.Code, see.Body.String())
	}

	refused := []struct {
		name    string
		cookie  *http.Cookie
		agentID string
	}{
		{name: "disabled own agent", cookie: ownerCookie, agentID: disabledOwn.ID},
		{name: "another person private agent", cookie: ownerCookie, agentID: otherPrivate.ID},
		{name: "team agent visible to manager but not usable", cookie: managerCookie, agentID: teamAgentID},
		{name: "unknown uuid", cookie: ownerCookie, agentID: uuid.NewString()},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			key := uuid.NewString()
			rec := doAs(tc.cookie, http.MethodPost, "/api/tasks", `{"goal":"Refused agent","auto_run":true,"agent_id":"`+tc.agentID+`"}`, key)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d %s, want 400", tc.name, rec.Code, rec.Body.String())
			}
			if strings.TrimSpace(rec.Body.String()) != `{"error":"agent not usable"}` {
				t.Fatalf("%s: body = %s, want agent not usable", tc.name, rec.Body.String())
			}
			var count int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("%s: created %d tasks, want 0", tc.name, count)
			}
		})
	}

	accepted := []struct {
		name    string
		cookie  *http.Cookie
		agentID string
	}{
		{name: "usable own agent", cookie: ownerCookie, agentID: enabledOwn.ID},
		{name: "usable shared everyone agent", cookie: memberCookie, agentID: everyoneAgent.ID},
		{name: "usable shared team agent", cookie: memberCookie, agentID: teamAgentID},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			rec := doAs(tc.cookie, http.MethodPost, "/api/tasks", `{"goal":"Usable agent","auto_run":true,"agent_id":"`+tc.agentID+`"}`, uuid.NewString())
			if rec.Code != http.StatusCreated {
				t.Fatalf("%s: status = %d %s, want 201", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

// An auto_run task stores the plan approval of its agent at open; a replay
// of the same key and body keeps the first value after the agent changed.
func TestAutoRunPinsPlanApproval(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	const userID = "018f3b2c-7a10-7c4a-8e11-111111111291"
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('pin-install@example.test', sha256('pin-install@example.test'::bytea), 'test', 'Install Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, 'pin-owner@example.test', sha256('pin-owner@example.test'::bytea), 'test', 'Task Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`, userID); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no model in this test", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'g'}, 32))
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: "test", TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer brain.Close()

	agentStore := agents.NewStore(brain.deps.App)
	uid, err := identity.ParseUserID(userID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	open := func(body, key string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		req.AddCookie(cookie)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		brain.Handler().ServeHTTP(rec, req)
		return rec
	}
	openedID := func(t *testing.T, rec *httptest.ResponseRecorder) string {
		t.Helper()
		var opened struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &opened); err != nil || opened.ID == "" {
			t.Fatalf("open body = %s, %v", rec.Body.String(), err)
		}
		return opened.ID
	}
	approvalOf := func(t *testing.T, taskID string) string {
		t.Helper()
		var got string
		if err := owner.QueryRow(ctx, `SELECT plan_approval FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	agentIDs := map[string]string{}
	for _, pref := range []string{"always", "risky", "never"} {
		agent, err := agents.CreateAgent(ctx, agentStore, nil, agents.Access{UserID: userID, Allow: "agent:create,agent:view,agent:edit"}, agents.AgentFields{
			Name: "Agent " + pref, Enabled: true, DefaultRoute: "test", PlanApproval: pref, Visibility: agents.VisibilityPrivate,
		})
		if err != nil {
			t.Fatal(err)
		}
		agentIDs[pref] = agent.ID
		t.Run("1.a "+pref, func(t *testing.T) {
			rec := open(`{"goal":"Pin `+pref+`","auto_run":true,"agent_id":"`+agent.ID+`"}`, uuid.NewString())
			if rec.Code != http.StatusCreated {
				t.Fatalf("open = %d %s, want 201", rec.Code, rec.Body.String())
			}
			if got := approvalOf(t, openedID(t, rec)); got != pref {
				t.Fatalf("task plan_approval = %s, want %s", got, pref)
			}
		})
	}

	t.Run("8.a replay keeps the first preference", func(t *testing.T) {
		key := uuid.NewString()
		body := `{"goal":"Pin on replay","auto_run":true,"agent_id":"` + agentIDs["risky"] + `"}`
		first := open(body, key)
		if first.Code != http.StatusCreated {
			t.Fatalf("open = %d %s, want 201", first.Code, first.Body.String())
		}
		firstID := openedID(t, first)
		if _, err := owner.Exec(ctx, `UPDATE agents.agents SET plan_approval = 'always' WHERE id = $1::uuid`, agentIDs["risky"]); err != nil {
			t.Fatal(err)
		}
		again := open(body, key)
		if again.Code != http.StatusOK {
			t.Fatalf("replay = %d %s, want 200", again.Code, again.Body.String())
		}
		if got := openedID(t, again); got != firstID {
			t.Fatalf("replay id = %s, want %s", got, firstID)
		}
		if got := approvalOf(t, firstID); got != "risky" {
			t.Fatalf("task plan_approval after agent change = %s, want risky", got)
		}
		var count int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key).Scan(&count); err != nil || count != 1 {
			t.Fatalf("tasks for key = %d %v, want 1", count, err)
		}
	})
}

func TestFireUsesTheRealAgentCheck(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('automation-fire-install@example.test', sha256('automation-fire-install@example.test'::bytea), 'test', 'Install Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}
	const userID = "018f3b2c-7a10-7c4a-8e11-111111111571"
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, 'automation-fire-owner@example.test', sha256('automation-fire-owner@example.test'::bytea), 'test', 'Task Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`, userID); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unused gateway", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'g'}, 32))
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: "test", TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer brain.Close()

	access := taskapp.Access{UserID: userID, Allow: "task:create,task:view,task:edit,automation:create,automation:view,automation:edit"}
	agentStore := agents.NewStore(brain.deps.App)
	agent, err := agents.CreateAgent(ctx, agentStore, nil, agents.Access{UserID: userID, Allow: "agent:create,agent:view,agent:edit"}, agents.AgentFields{
		Name: "Automation agent", Enabled: true, DefaultRoute: "test", PlanApproval: "always", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := tasks.NewStore(brain.deps.App, nil, brain.deps.Jobs)
	templateID, err := taskapp.SaveTemplate(ctx, store, access, "", taskdomain.Template{Goal: "Use the real agent", AgentID: agent.ID, Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	automationID, err := taskapp.SaveAutomation(ctx, store, access, taskdomain.NewAutomation{Name: "Real agent", TemplateID: templateID, Kind: taskdomain.KindCron, Spec: "daily", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := taskapp.SetMode(ctx, store, access, automationID, taskdomain.ModeOn); err != nil {
		t.Fatal(err)
	}
	gate := taskapp.AutoGate{
		Registered:  func() bool { return true },
		AgentUsable: agentUsable(identity.Members(brain.deps.App, nil, "", nil, nil), agentStore),
	}
	taskID, reused, err := taskapp.Fire(ctx, store, gate, access, automationID, "enabled", nil, "")
	if err != nil || reused || taskID == "" {
		t.Fatalf("enabled Fire = %q reused=%t err=%v", taskID, reused, err)
	}
	if _, err := owner.Exec(ctx, `UPDATE agents.agents SET enabled = false WHERE id = $1::uuid`, agent.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := taskapp.Fire(ctx, store, gate, access, automationID, "disabled", nil, ""); !errors.Is(err, taskapp.ErrAgentUnusable) {
		t.Fatalf("disabled Fire = %v, want %v", err, taskapp.ErrAgentUnusable)
	}
	var opened, failures int
	if err := owner.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid),
		       (SELECT failures FROM tasks.automations WHERE id = $1::uuid)`, automationID).Scan(&opened, &failures); err != nil {
		t.Fatal(err)
	}
	if opened != 1 || failures != 1 {
		t.Fatalf("opened/failures = %d/%d, want 1/1", opened, failures)
	}
}
