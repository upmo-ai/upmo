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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const startTaskAuthor = "018f3b2c-7a10-7c4a-8e11-111111111439"

type startTaskEnv struct {
	ctx    context.Context
	owner  *pgxpool.Pool
	brain  *App
	cookie *http.Cookie
	agentA string
	agentB string
}

// newStartTaskEnv is a full brain whose fake gateway answers a chat round
// that offers start_task with one start_task call (id c1), the round after
// a tool result with text, and refuses every other request.
func newStartTaskEnv(t *testing.T, goal string) *startTaskEnv {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('start-install@example.test', sha256('start-install@example.test'::bytea), 'test', 'Install Owner',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, 'start-author@example.test', sha256('start-author@example.test'::bytea), 'test', 'Author',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`, startTaskAuthor); err != nil {
		t.Fatal(err)
	}
	// A passkey makes a fresh passkey session pass the hold approval step-up.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.passkeys (
		  user_id, credential_id, public_key, sign_count, aaguid, transports,
		  backup_eligible, backup_state, attestation, name, created_at)
		VALUES ($1::uuid, '\x01', '\x01', 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Passkey', now())`, startTaskAuthor); err != nil {
		t.Fatal(err)
	}
	var accountID, routeID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		VALUES ($1::uuid, 'everyone', '{}'::uuid[], 'start-provider', 'openai', 'fake', 'start_key', 'subscription', false, 'Connected')
		RETURNING id::text`, startTaskAuthor).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'chat-model', 1)`, accountID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ('test', 'chat', true) RETURNING id::text`).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) VALUES ($1::uuid, 1, $2::uuid, 'chat-model')`, routeID, accountID); err != nil {
		t.Fatal(err)
	}

	args, err := json.Marshal(map[string]string{"goal": goal})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		offered, answered := false, false
		for _, tool := range req.Tools {
			offered = offered || tool.Name == "start_task"
		}
		for _, m := range req.Messages {
			answered = answered || m.Role == "tool"
		}
		if !offered {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		if answered {
			_, _ = fmt.Fprintln(w, `{"delta":"Started."}`)
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null}}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"c1","name":"start_task","arguments":`+string(args)+`}]}}`)
	}))
	t.Cleanup(server.Close)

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
	t.Cleanup(brain.Close)

	agentStore := agents.NewStore(brain.deps.App)
	makeAgent := func(name string) string {
		agent, err := agents.CreateAgent(ctx, agentStore, nil, agents.Access{UserID: startTaskAuthor, Allow: "agent:create,agent:view,agent:edit"}, agents.AgentFields{
			Name: name, Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityPrivate,
		})
		if err != nil {
			t.Fatal(err)
		}
		return agent.ID
	}
	uid, err := identity.ParseUserID(startTaskAuthor)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	return &startTaskEnv{
		ctx: ctx, owner: owner, brain: brain,
		cookie: &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true},
		agentA: makeAgent("Inbox helper"), agentB: makeAgent("Other helper"),
	}
}

func (e *startTaskEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.AddCookie(e.cookie)
	rec := httptest.NewRecorder()
	e.brain.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *startTaskEnv) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out string
	if err := e.owner.QueryRow(e.ctx, query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// say opens a chat, sends a line with agent A and waits for its pending hold.
func (e *startTaskEnv) say(t *testing.T) (chatID, holdID, replyID string, holdSeq int) {
	t.Helper()
	opened := e.do(t, http.MethodPost, "/api/chats", "")
	if opened.Code != http.StatusCreated {
		t.Fatalf("open chat = %d %s", opened.Code, opened.Body.String())
	}
	var chat struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(opened.Body.Bytes(), &chat); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chat.ID, `{"body":"Start the inbox task","agent_id":"`+e.agentA+`"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("say = %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		err := e.owner.QueryRow(e.ctx, `SELECT id::text, line_id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chat.ID).Scan(&holdID, &replyID, &holdSeq)
		if err == nil {
			return chat.ID, holdID, replyID, holdSeq
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no pending hold in chat %s", chat.ID)
	return "", "", "", 0
}

// settle waits for the reply run to end and returns its state.
func (e *startTaskEnv) settle(t *testing.T, replyID string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		state := e.text(t, `SELECT state FROM chat.runs WHERE id = $1::uuid`, replyID)
		if state != "running" && state != "waiting" {
			return state
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("reply %s did not end", replyID)
	return ""
}

func (e *startTaskEnv) toolMessage(t *testing.T, replyID string) (string, bool) {
	t.Helper()
	var body string
	var isError bool
	if err := e.owner.QueryRow(e.ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'c1' ORDER BY seq DESC LIMIT 1`, replyID).Scan(&body, &isError); err != nil {
		t.Fatal(err)
	}
	return body, isError
}

func TestStartTaskHoldApproveOpensOneTask(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the inbox")
	chatID, holdID, replyID, holdSeq := e.say(t)

	// The hold shows the fixed action and preview, and the run's agent is stored and stamped.
	read := e.do(t, http.MethodGet, "/api/chats/"+chatID, "")
	if read.Code != http.StatusOK {
		t.Fatalf("read chat = %d %s", read.Code, read.Body.String())
	}
	var view struct {
		Hold struct {
			ID     string `json:"id"`
			Action string `json:"action"`
			Calls  []struct {
				CallID   string `json:"call_id"`
				ToolName string `json:"tool_name"`
				Preview  string `json:"preview"`
			} `json:"calls"`
		} `json:"hold"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	wantPreview := "Start a task that runs on its own after approval.\nAgent: \"Inbox helper\"\nBudget: 2.00 USD\nGoal: \"Summarize the inbox\""
	if view.Hold.ID != holdID || view.Hold.Action != "start a task that runs on its own (budget 2.00 USD)" ||
		len(view.Hold.Calls) != 1 || view.Hold.Calls[0].CallID != "c1" || view.Hold.Calls[0].ToolName != "start_task" || view.Hold.Calls[0].Preview != wantPreview {
		t.Fatalf("hold = %+v", view.Hold)
	}
	if got := e.text(t, `SELECT COALESCE(agent_id::text, '') FROM chat.runs WHERE id = $1::uuid`, replyID); got != e.agentA {
		t.Fatalf("chat.runs.agent_id = %q, want agent A %s", got, e.agentA)
	}
	if got := e.text(t, `SELECT COALESCE(calls[1]->>'agent_id', '') FROM chat.holds WHERE id = $1::uuid`, holdID); got != e.agentA {
		t.Fatalf("held call agent_id = %q, want agent A %s", got, e.agentA)
	}

	approvePath := "/api/chats/" + chatID + "/holds/" + holdID + "/approve"
	if rec := e.do(t, http.MethodPost, approvePath, `{}`); rec.Code != http.StatusAccepted {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if state := e.settle(t, replyID); state != "done" {
		t.Fatalf("reply state = %s, want done", state)
	}

	// Exactly one runner-owned Planning task for the author, with agent A, the default budget and the derived key.
	if got := e.text(t, `SELECT count(*)::text FROM tasks.tasks`); got != "1" {
		t.Fatalf("tasks = %s, want 1", got)
	}
	var taskID, taskOwner, taskAgent, visibility, openKey string
	var budget int64
	var runnerOwned bool
	if err := e.owner.QueryRow(e.ctx, `SELECT id::text, owner_user_id::text, agent_id::text, budget, runner_owned, visibility, open_key::text FROM tasks.tasks`).
		Scan(&taskID, &taskOwner, &taskAgent, &budget, &runnerOwned, &visibility, &openKey); err != nil {
		t.Fatal(err)
	}
	wantKey := agentloop.DeriveIdempotencyKey(replyID, "t"+strconv.Itoa(holdSeq)+":c1")
	if taskOwner != startTaskAuthor || taskAgent != e.agentA || budget != 2_000_000 || !runnerOwned || visibility != "private" || openKey != wantKey {
		t.Fatalf("task = owner %s agent %s budget %d runner_owned %v visibility %s open_key %s, want key %s", taskOwner, taskAgent, budget, runnerOwned, visibility, openKey, wantKey)
	}
	if got := e.text(t, `SELECT to_status FROM tasks.task_events WHERE task_id = $1::uuid ORDER BY seq LIMIT 1`, taskID); got != "Planning" {
		t.Fatalf("first task event = %s, want Planning", got)
	}
	if got := e.text(t, `SELECT count(*)::text FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID); got != "1" {
		t.Fatalf("task_run jobs = %s, want 1", got)
	}
	body, isError := e.toolMessage(t, replyID)
	wantBody := `{"id":"` + taskID + `","status":"Planning","goal":"Summarize the inbox","agent_id":"` + e.agentA + `","budget":2000000}`
	if body != wantBody || isError {
		t.Fatalf("tool message = %q error=%v, want %q", body, isError, wantBody)
	}
	audited := func(action, target string) string {
		return e.text(t, `SELECT ((SELECT count(*) FROM audit.pending WHERE action = $1 AND target_id = $2) +
		                         (SELECT count(*) FROM audit.events WHERE action = $1 AND target_id = $2))::text`, action, target)
	}
	if got := audited("chat.hold_approve", holdID); got != "1" {
		t.Fatalf("chat.hold_approve audit rows = %s, want 1", got)
	}
	if got := audited("task.create", taskID); got != "1" {
		t.Fatalf("task.create audit rows = %s, want 1", got)
	}

	// A decided hold cannot be decided again.
	again := e.do(t, http.MethodPost, approvePath, `{}`)
	if again.Code != http.StatusConflict || strings.TrimSpace(again.Body.String()) != `{"error":"that hold was already decided"}` {
		t.Fatalf("second approve = %d %s", again.Code, again.Body.String())
	}
	if got := e.text(t, `SELECT count(*)::text FROM tasks.tasks`); got != "1" {
		t.Fatalf("tasks after second approve = %s, want 1", got)
	}

	// The run's agent changes after the hold: the approval runs nothing.
	chat2, hold2, reply2, _ := e.say(t)
	if _, err := e.owner.Exec(e.ctx, `UPDATE chat.runs SET agent_id = $2::uuid WHERE id = $1::uuid`, reply2, e.agentB); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chat2+"/holds/"+hold2+"/approve", `{}`); rec.Code != http.StatusAccepted {
		t.Fatalf("approve after agent change = %d %s", rec.Code, rec.Body.String())
	}
	if state := e.settle(t, reply2); state != "done" {
		t.Fatalf("reply after agent change = %s, want done", state)
	}
	if body, isError := e.toolMessage(t, reply2); body != "blocked: agent changed since approval" || !isError {
		t.Fatalf("tool message after agent change = %q error=%v", body, isError)
	}
	if got := e.text(t, `SELECT count(*)::text FROM tasks.tasks`); got != "1" {
		t.Fatalf("tasks after agent change = %s, want 1", got)
	}
}
