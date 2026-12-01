//go:build integration

package brain

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"plan","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input files","kind":"rule"},{"criterion":2,"text":"Verify output summary","kind":"rule"}]}]}}]}}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"done","name":"task_done","arguments":{"summary":"complete"}}]}}`)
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

	// 4. Wait for worker turn 2 to finish and reach Verifying.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := owner.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == string(taskdomain.Verifying) {
			if calls.Load() != 2 {
				t.Fatalf("gateway calls = %d, want 2", calls.Load())
			}
			getRec := do(http.MethodGet, "/api/tasks/"+taskID, "", "")
			if getRec.Code != http.StatusOK {
				t.Fatalf("get = %d %s", getRec.Code, getRec.Body.String())
			}
			var got map[string]any
			if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["phase"] != string(taskdomain.Verifying) || got["runner_owned"] != true || got["agent_id"] != agent.ID || got["run_state"] != "admitted" || got["can_control"] != true {
				t.Fatalf("verifying task JSON = %#v", got)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("task_run worker did not reach Verifying after owner approval")
}
