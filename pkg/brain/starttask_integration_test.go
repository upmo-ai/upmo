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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/tasks"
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
	calls  atomic.Pointer[string]
}

// newStartTaskEnv is a full brain whose fake gateway answers a chat round
// that offers start_task with the calls set by setCalls (at first one
// start_task call c1 with goal), a round that ends in a tool result with
// text, and refuses every other request.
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

	e := &startTaskEnv{ctx: ctx, owner: owner}
	e.setGoal(t, goal)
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
		offered := false
		for _, tool := range req.Tools {
			offered = offered || tool.Name == "start_task"
		}
		if !offered {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
			_, _ = fmt.Fprintln(w, `{"delta":"Started."}`)
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null}}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":`+*e.calls.Load()+`}}`)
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
	e.brain = brain
	e.cookie = &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	e.agentA, e.agentB = makeAgent("Mail helper"), makeAgent("Other helper")
	return e
}

// setGoal makes the model answer the next user line with one start_task call c1.
func (e *startTaskEnv) setGoal(t *testing.T, goal string) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"goal": goal})
	if err != nil {
		t.Fatal(err)
	}
	e.setCalls(t, `[{"id":"c1","name":"start_task","arguments":`+string(args)+`}]`)
}

// setCalls makes the model answer the next user line with these tool calls (JSON array).
func (e *startTaskEnv) setCalls(t *testing.T, calls string) {
	t.Helper()
	e.calls.Store(&calls)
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
	chatID = e.openChat(t)
	e.sayIn(t, chatID, e.agentA)
	holdID, replyID, holdSeq = e.pendingHold(t, chatID)
	return chatID, holdID, replyID, holdSeq
}

func (e *startTaskEnv) openChat(t *testing.T) string {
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
	return chat.ID
}

// sayIn sends a user line to chatID with agentID, or with no agent when it is empty.
func (e *startTaskEnv) sayIn(t *testing.T, chatID, agentID string) {
	t.Helper()
	body := `{"body":"Start the mail task"}`
	if agentID != "" {
		body = `{"body":"Start the mail task","agent_id":"` + agentID + `"}`
	}
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chatID, body); rec.Code != http.StatusAccepted {
		t.Fatalf("say = %d %s", rec.Code, rec.Body.String())
	}
}

// pendingHold waits for the pending hold of chatID.
func (e *startTaskEnv) pendingHold(t *testing.T, chatID string) (holdID, replyID string, holdSeq int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		err := e.owner.QueryRow(e.ctx, `SELECT id::text, line_id::text, hold_turn_seq FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &replyID, &holdSeq)
		if err == nil {
			return holdID, replyID, holdSeq
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no pending hold in chat %s", chatID)
	return "", "", 0
}

// lastReply waits for the newest reply run of chatID to end and returns its id and state.
func (e *startTaskEnv) lastReply(t *testing.T, chatID string) (replyID, state string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		err := e.owner.QueryRow(e.ctx, `SELECT id::text, state FROM chat.runs WHERE chat_id = $1::uuid ORDER BY created_at DESC, id DESC LIMIT 1`, chatID).Scan(&replyID, &state)
		if err == nil && state != "running" && state != "waiting" {
			return replyID, state
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no ended reply in chat %s", chatID)
	return "", ""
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
	e := newStartTaskEnv(t, "Summarize the mail")
	if _, err := e.owner.Exec(e.ctx, `UPDATE agents.agents SET plan_approval = 'never' WHERE id = $1::uuid`, e.agentA); err != nil {
		t.Fatal(err)
	}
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
	wantPreview := "Start a task that runs on its own after approval.\nAgent: \"Mail helper\"\nBudget: 2.00 USD\nGoal: \"Summarize the mail\""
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
	var taskID, taskOwner, taskAgent, visibility, openKey, planApproval string
	var budget int64
	var runnerOwned bool
	if err := e.owner.QueryRow(e.ctx, `SELECT id::text, owner_user_id::text, agent_id::text, budget, runner_owned, visibility, open_key::text, plan_approval FROM tasks.tasks`).
		Scan(&taskID, &taskOwner, &taskAgent, &budget, &runnerOwned, &visibility, &openKey, &planApproval); err != nil {
		t.Fatal(err)
	}
	wantKey := agentloop.DeriveIdempotencyKey(replyID, "t"+strconv.Itoa(holdSeq)+":c1")
	if taskOwner != startTaskAuthor || taskAgent != e.agentA || budget != 2_000_000 || !runnerOwned || visibility != "private" || openKey != wantKey {
		t.Fatalf("task = owner %s agent %s budget %d runner_owned %v visibility %s open_key %s, want key %s", taskOwner, taskAgent, budget, runnerOwned, visibility, openKey, wantKey)
	}
	if planApproval != "never" {
		t.Fatalf("task plan_approval = %s, want the agent's never", planApproval)
	}
	if got := e.text(t, `SELECT to_status FROM tasks.task_events WHERE task_id = $1::uuid ORDER BY seq LIMIT 1`, taskID); got != "Planning" {
		t.Fatalf("first task event = %s, want Planning", got)
	}
	if got := e.text(t, `SELECT count(*)::text FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID); got != "1" {
		t.Fatalf("task_run jobs = %s, want 1", got)
	}
	body, isError := e.toolMessage(t, replyID)
	wantBody := `{"id":"` + taskID + `","status":"Planning","goal":"Summarize the mail","agent_id":"` + e.agentA + `","budget":2000000}`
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

type startHold struct {
	ID              string `json:"id"`
	Action          string `json:"action"`
	Preview         string `json:"preview"`
	CanAllowForChat bool   `json:"can_allow_for_chat"`
	Calls           []struct {
		CallID   string `json:"call_id"`
		ToolName string `json:"tool_name"`
		Preview  string `json:"preview"`
	} `json:"calls"`
}

// hold reads the hold of chatID as its author sees it.
func (e *startTaskEnv) hold(t *testing.T, chatID string) startHold {
	t.Helper()
	read := e.do(t, http.MethodGet, "/api/chats/"+chatID, "")
	if read.Code != http.StatusOK {
		t.Fatalf("read chat = %d %s", read.Code, read.Body.String())
	}
	var view struct {
		Hold *startHold `json:"hold"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Hold == nil {
		t.Fatalf("chat %s has no hold", chatID)
	}
	return *view.Hold
}

// approve approves holdID and waits for the resumed reply to end in state want.
func (e *startTaskEnv) approve(t *testing.T, chatID, holdID, replyID, body, want string) {
	t.Helper()
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chatID+"/holds/"+holdID+"/approve", body); rec.Code != http.StatusAccepted {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if state := e.settle(t, replyID); state != want {
		t.Fatalf("reply state = %s, want %s", state, want)
	}
}

func (e *startTaskEnv) wantToolMessage(t *testing.T, replyID, want string, wantError bool) {
	t.Helper()
	if body, isError := e.toolMessage(t, replyID); body != want || isError != wantError {
		t.Fatalf("tool message = %q error=%v, want %q error=%v", body, isError, want, wantError)
	}
}

func (e *startTaskEnv) count(t *testing.T, query string, args ...any) string {
	t.Helper()
	return e.text(t, "SELECT ("+query+")::text", args...)
}

// taint marks chatID tainted as its author does.
func (e *startTaskEnv) taint(t *testing.T, chatID string) {
	t.Helper()
	tx, err := e.brain.deps.App.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if _, err := tx.Exec(e.ctx, `
		SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', 'chat:view,chat:edit', true),
		       set_config('upmo.teams', '{}', true), set_config('upmo.shared_view', '{}', true), set_config('upmo.shared_edit', '{}', true)`, startTaskAuthor); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `SELECT chat.advance_chat_exposure($1::uuid, true, false)`, chatID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
}

// direct is the production chat action tools on the brain's pools, with a
// gate whose worker flag is registered.
func (e *startTaskEnv) direct(registered bool) chatActionTools {
	pool := e.brain.deps.App
	members := identity.Members(pool, nil, "", nil, nil)
	agentStore := agents.NewStore(pool)
	return chatActionTools{tasks: tasks.NewStore(pool, e.brain.runner, e.brain.work), agents: agentStore, members: members,
		gate: tasks.AutoGate{Registered: func() bool { return registered }, AgentUsable: agentUsable(members, agentStore)}}
}

func (e *startTaskEnv) startDirect(tools chatActionTools, userID, goal, key string) (chat.StartedTask, error) {
	return tools.StartTask(e.ctx, chat.Access{UserID: userID}, chat.AccessScope{UserID: userID, ObjectVisibility: agentloop.VisibilityPrivate},
		chat.StartTaskInput{Goal: goal, AgentID: e.agentA, OpenKey: key})
}

// role adds a custom role with every object permission except those in without.
func (e *startTaskEnv) role(t *testing.T, name string, without ...string) string {
	t.Helper()
	return e.text(t, `
		INSERT INTO identity.roles (name, permissions)
		SELECT $1, array_agg(o || ':' || a ORDER BY o, a)
		FROM unnest('{task,chat,folder,automation,agent,artifact}'::text[]) AS o, unnest('{create,view,edit,share,delete}'::text[]) AS a
		WHERE NOT (o || ':' || a = ANY (COALESCE($2::text[], '{}')))
		RETURNING id::text`, name, without)
}

func (e *startTaskEnv) setRole(t *testing.T, roleID string, without ...string) {
	t.Helper()
	if _, err := e.owner.Exec(e.ctx, `
		UPDATE identity.roles SET permissions = (
		  SELECT array_agg(o || ':' || a ORDER BY o, a)
		  FROM unnest('{task,chat,folder,automation,agent,artifact}'::text[]) AS o, unnest('{create,view,edit,share,delete}'::text[]) AS a
		  WHERE NOT (o || ':' || a = ANY (COALESCE($2::text[], '{}'))))
		WHERE id = $1::uuid`, roleID, without); err != nil {
		t.Fatal(err)
	}
}

// person adds a joined person with role, a system role key or a role id.
func (e *startTaskEnv) person(t *testing.T, name, role string) string {
	t.Helper()
	email := strings.ToLower(name) + "@example.test"
	return e.text(t, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, sha256(convert_to($1, 'UTF8')), 'test', $2,
		        (SELECT id FROM identity.roles WHERE key = $3 OR id::text = $3), now())
		RETURNING id::text`, email, name, role)
}

func (e *startTaskEnv) assistantLine(t *testing.T, chatID string) string {
	t.Helper()
	return e.text(t, `SELECT id::text FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant' ORDER BY seq DESC LIMIT 1`, chatID)
}

func TestStartTaskNeverAllowedForChat(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	chatID, holdID, replyID, _ := e.say(t)
	if h := e.hold(t, chatID); h.CanAllowForChat {
		t.Fatalf("hold can_allow_for_chat = true, want false")
	}
	e.approve(t, chatID, holdID, replyID, `{"allow_for_chat":true}`, "done")
	if got := e.count(t, `SELECT count(*) FROM chat.tool_allowances`); got != "0" {
		t.Fatalf("tool allowances = %s, want 0", got)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "1" {
		t.Fatalf("tasks = %s, want 1", got)
	}

	// A seeded start_task allowance still holds the next call.
	seeded := e.openChat(t)
	if _, err := e.owner.Exec(e.ctx, `INSERT INTO chat.tool_allowances (chat_id, user_id, tool) VALUES ($1::uuid, $2::uuid, 'start_task')`, seeded, startTaskAuthor); err != nil {
		t.Fatal(err)
	}
	e.sayIn(t, seeded, e.agentA)
	seededHold, seededReply, _ := e.pendingHold(t, seeded)
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "1" {
		t.Fatalf("tasks before the seeded chat's approval = %s, want 1", got)
	}
	e.approve(t, seeded, seededHold, seededReply, `{}`, "done")

	// Retry of the first reply with the same goal holds again, replays nothing and opens a new task.
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chatID+"/lines/"+e.assistantLine(t, chatID)+"/retry", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body.String())
	}
	retryHold, retryReply, _ := e.pendingHold(t, chatID)
	if retryReply == replyID || retryHold == holdID {
		t.Fatalf("retry reused reply %s or hold %s", retryReply, retryHold)
	}
	if got := e.count(t, `SELECT count(*) FROM chat.turns WHERE chat_id = $1::uuid AND role = 'simulated'`, chatID); got != "0" {
		t.Fatalf("replayed rows after retry = %s, want 0", got)
	}
	e.approve(t, chatID, retryHold, retryReply, `{}`, "done")
	if got := e.count(t, `SELECT count(DISTINCT open_key) FROM tasks.tasks`); got != "3" {
		t.Fatalf("distinct open keys = %s, want 3 (one per approval)", got)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "3" {
		t.Fatalf("tasks = %s, want 3", got)
	}
}

func TestStartTaskTaintBlocks(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	tainted := e.openChat(t)
	e.taint(t, tainted)
	e.sayIn(t, tainted, e.agentA)
	replyID, state := e.lastReply(t, tainted)
	if state != "done" {
		t.Fatalf("tainted reply = %s, want done", state)
	}
	if got := e.count(t, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid`, tainted); got != "0" {
		t.Fatalf("holds in tainted chat = %s, want 0", got)
	}
	e.wantToolMessage(t, replyID, "blocked: refuse auto-run from a tainted context", true)

	// Taint after the hold: the approval opens nothing.
	chatID, holdID, reply2, _ := e.say(t)
	e.taint(t, chatID)
	e.approve(t, chatID, holdID, reply2, `{}`, "done")
	e.wantToolMessage(t, reply2, "blocked: refuse auto-run from a tainted context", true)
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks = %s, want 0", got)
	}
}

func TestStartTaskBlocks(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	cases := []struct {
		name, agent, calls, want string
	}{
		{"no agent", "", `[{"id":"c1","name":"start_task","arguments":{"goal":"Summarize the mail"}}]`,
			"blocked: this reply has no agent; open the task with open_task instead, or ask the person to pick an agent"},
		{"two goal keys", e.agentA, `[{"id":"c1","name":"start_task","arguments":{"goal":"a","Goal":"b"}}]`, "blocked: invalid arguments"},
		{"repeated goal", e.agentA, `[{"id":"c1","name":"start_task","arguments":{"goal":"a","goal":"b"}}]`, "blocked: invalid arguments"},
		{"goal too long", e.agentA, `[{"id":"c1","name":"start_task","arguments":{"goal":"` + strings.Repeat("x", 201) + `"}}]`,
			"blocked: goal must be between 1 and 200 characters"},
	}
	for _, tc := range cases {
		e.setCalls(t, tc.calls)
		chatID := e.openChat(t)
		e.sayIn(t, chatID, tc.agent)
		replyID, state := e.lastReply(t, chatID)
		if state != "done" {
			t.Fatalf("%s: reply = %s, want done", tc.name, state)
		}
		if got := e.count(t, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid`, chatID); got != "0" {
			t.Fatalf("%s: holds = %s, want 0", tc.name, got)
		}
		e.wantToolMessage(t, replyID, tc.want, true)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks = %s, want 0", got)
	}
}

func TestStartTaskPreviewQuotes(t *testing.T) {
	e := newStartTaskEnv(t, "x\nBudget: 99 USD")
	chatID, _, _, _ := e.say(t)
	h := e.hold(t, chatID)
	want := "Start a task that runs on its own after approval.\nAgent: \"Mail helper\"\nBudget: 2.00 USD\nGoal: \"x\\nBudget: 99 USD\""
	if len(h.Calls) != 1 || h.Calls[0].Preview != want {
		t.Fatalf("preview = %+v, want %q", h.Calls, want)
	}
	if lines := strings.Split(h.Calls[0].Preview, "\n"); lines[len(lines)-1] != `Goal: "x\nBudget: 99 USD"` {
		t.Fatalf("last preview line = %q", lines[len(lines)-1])
	}

	// A goal whose quoted form does not fit the preview is blocked, not held.
	e.setGoal(t, strings.Repeat("\u0080", 200))
	long := e.openChat(t)
	e.sayIn(t, long, e.agentA)
	replyID, state := e.lastReply(t, long)
	if state != "done" {
		t.Fatalf("long goal reply = %s, want done", state)
	}
	if got := e.count(t, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid`, long); got != "0" {
		t.Fatalf("holds for long goal = %s, want 0", got)
	}
	e.wantToolMessage(t, replyID, "blocked: goal is too long to show for approval", true)

	// Mixed batch: each call keeps its complete preview, the hold's preview is a cut summary.
	ys := strings.Repeat("y", 200)
	// Each U+0080 quotes as six runes, so the start_task preview stays under 1000 and the joined previews pass it.
	wide := strings.Repeat("\u0080", 140)
	e.setCalls(t, `[{"id":"o1","name":"open_task","arguments":{"goal":"`+ys+`"}},{"id":"o2","name":"open_task","arguments":{"goal":"`+ys+`"}},{"id":"c1","name":"start_task","arguments":{"goal":"`+wide+`"}}]`)
	mixed := e.openChat(t)
	e.sayIn(t, mixed, e.agentA)
	e.pendingHold(t, mixed)
	h = e.hold(t, mixed)
	wantStart := "Start a task that runs on its own after approval.\nAgent: \"Mail helper\"\nBudget: 2.00 USD\nGoal: " + strconv.Quote(wide)
	if n := len([]rune(wantStart)); n > 1000 {
		t.Fatalf("start_task preview has %d runes, want at most 1000", n)
	}
	if len(h.Calls) != 3 || h.Calls[2].CallID != "c1" || h.Calls[2].Preview != wantStart {
		t.Fatalf("mixed hold calls = %+v, want calls[2] preview %q", h.Calls, wantStart)
	}
	joined := []rune(h.Calls[0].Preview + "\n" + h.Calls[1].Preview + "\n" + h.Calls[2].Preview)
	if len(joined) <= 1000 {
		t.Fatalf("joined previews have %d runes, want more than 1000", len(joined))
	}
	if wantSummary := string(joined[:997]) + "..."; h.Preview != wantSummary {
		t.Fatalf("hold preview = %q, want %q", h.Preview, wantSummary)
	}
	if strings.Contains(h.Preview, wantStart) {
		t.Fatalf("hold preview holds the whole start_task text, want it cut")
	}
}

func TestStartTaskPrivateToAuthor(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	chatID, holdID, replyID, _ := e.say(t)
	member := e.person(t, "Second", "member")
	if _, err := e.owner.Exec(e.ctx, `
		INSERT INTO identity.passkeys (
		  user_id, credential_id, public_key, sign_count, aaguid, transports,
		  backup_eligible, backup_state, attestation, name, created_at)
		VALUES ($1::uuid, '\x02', '\x02', 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Passkey', now())`, member); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.Exec(e.ctx, `
		INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, member, startTaskAuthor); err != nil {
		t.Fatal(err)
	}
	uid, err := identity.ParseUserID(member)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(e.brain.deps.App, identity.IdleTimeout, identity.MaxAge).Start(e.ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	asMember := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true})
		rec := httptest.NewRecorder()
		e.brain.Handler().ServeHTTP(rec, req)
		return rec
	}
	read := asMember(http.MethodGet, "/api/chats/"+chatID, "")
	if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), `"hold":null`) {
		t.Fatalf("member read = %d %s, want 200 with \"hold\":null", read.Code, read.Body.String())
	}
	approve := asMember(http.MethodPost, "/api/chats/"+chatID+"/holds/"+holdID+"/approve", `{}`)
	if approve.Code != http.StatusForbidden || strings.TrimSpace(approve.Body.String()) != `{"error":"unauthorized"}` {
		t.Fatalf("member approve = %d %s, want 403 unauthorized", approve.Code, approve.Body.String())
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks after member approve = %s, want 0", got)
	}
	e.approve(t, chatID, holdID, replyID, `{}`, "done")
	if got := e.text(t, `SELECT owner_user_id::text || ' ' || visibility FROM tasks.tasks`); got != startTaskAuthor+" private" {
		t.Fatalf("task owner and visibility = %q, want author private", got)
	}
}

func TestStartTaskGateRefusals(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	// Agent A disabled between hold and approve: the reply fails before any tool runs.
	chatID, holdID, replyID, _ := e.say(t)
	if _, err := e.owner.Exec(e.ctx, `UPDATE agents.agents SET enabled = false WHERE id = $1::uuid`, e.agentA); err != nil {
		t.Fatal(err)
	}
	e.approve(t, chatID, holdID, replyID, `{}`, "failed")
	read := e.do(t, http.MethodGet, "/api/chats/"+chatID, "")
	var view struct {
		Lines []struct {
			Role     string `json:"role"`
			Status   string `json:"status"`
			Attempts []struct {
				Reason string `json:"reason"`
			} `json:"attempts"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	last := view.Lines[len(view.Lines)-1]
	if last.Role != "assistant" || last.Status != "failed" || len(last.Attempts) == 0 || last.Attempts[0].Reason != "that agent is not available" {
		t.Fatalf("reply line = %+v, want failed with %q", last, "that agent is not available")
	}

	// Direct calls through the production gate.
	if _, err := e.startDirect(e.direct(false), startTaskAuthor, "Gate refusal", uuid.NewString()); err == nil || err.Error() != "tasks: runner unavailable" {
		t.Fatalf("unregistered worker = %v, want tasks: runner unavailable", err)
	}
	if _, err := e.startDirect(e.direct(true), startTaskAuthor, "Gate refusal", uuid.NewString()); err == nil || err.Error() != "tasks: agent not usable" {
		t.Fatalf("disabled agent = %v, want tasks: agent not usable", err)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks = %s, want 0", got)
	}
}

func TestStartTaskAccessMatrix(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	if _, err := e.owner.Exec(e.ctx, `UPDATE agents.agents SET visibility = 'everyone' WHERE id = $1::uuid`, e.agentA); err != nil {
		t.Fatal(err)
	}
	tools := e.direct(true)
	keyed := func(key string) string {
		return e.count(t, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key)
	}
	for _, role := range []string{"member", "admin"} {
		who := e.person(t, "Open "+role, role)
		key := uuid.NewString()
		got, err := e.startDirect(tools, who, "Open as "+role, key)
		if err != nil || got.Status != "Planning" || got.AgentID != e.agentA || got.Budget != 2_000_000 || keyed(key) != "1" {
			t.Fatalf("%s: StartTask = %+v, %v; rows %s", role, got, err, keyed(key))
		}
	}
	refused := map[string]string{
		"viewer":         e.person(t, "Viewer", "viewer"),
		"no task create": e.person(t, "NoCreate", e.role(t, "No task create", "task:create")),
		"no task edit":   e.person(t, "NoEdit", e.role(t, "No task edit", "task:edit")),
		"no task view":   e.person(t, "NoView", e.role(t, "No task view", "task:view")),
	}
	for name, who := range refused {
		key := uuid.NewString()
		if _, err := e.startDirect(tools, who, "Refused", key); !errors.Is(err, tasks.ErrAccess) {
			t.Fatalf("%s: StartTask = %v, want tasks.ErrAccess", name, err)
		}
		if got := keyed(key); got != "0" {
			t.Fatalf("%s: rows = %s, want 0", name, got)
		}
	}

	// Replay needs the three permissions live, too.
	roleID := e.role(t, "All task")
	who := e.person(t, "Replayer", roleID)
	key := uuid.NewString()
	first, err := e.startDirect(tools, who, "Replay me", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, lost := range []string{"task:create", "task:edit"} {
		e.setRole(t, roleID, lost)
		if got, err := e.startDirect(tools, who, "Replay me", key); !errors.Is(err, tasks.ErrAccess) {
			t.Fatalf("replay without %s = %+v, %v; want tasks.ErrAccess", lost, got, err)
		}
		e.setRole(t, roleID)
	}
	if again, err := e.startDirect(tools, who, "Replay me", key); err != nil || again.ID != first.ID {
		t.Fatalf("replay with all three = %+v, %v; want task %s", again, err, first.ID)
	}
	removed := e.person(t, "Removed", "member")
	removedKey := uuid.NewString()
	if _, err := e.startDirect(tools, removed, "Then removed", removedKey); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.Exec(e.ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, removed); err != nil {
		t.Fatal(err)
	}
	if _, err := e.startDirect(tools, removed, "Then removed", removedKey); !errors.Is(err, tasks.ErrAccess) {
		t.Fatalf("removed member replay = %v, want tasks.ErrAccess", err)
	}

	// Held: the author loses task:create between hold and approve.
	before := e.count(t, `SELECT count(*) FROM tasks.tasks`)
	chatID, holdID, replyID, _ := e.say(t)
	noCreate := e.role(t, "Author without create", "task:create")
	if _, err := e.owner.Exec(e.ctx, `UPDATE identity.users SET role_id = $2::uuid WHERE id = $1::uuid`, startTaskAuthor, noCreate); err != nil {
		t.Fatal(err)
	}
	e.approve(t, chatID, holdID, replyID, `{}`, "done")
	e.wantToolMessage(t, replyID, "tasks: access", true)
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != before {
		t.Fatalf("tasks after held refusal = %s, want %s", got, before)
	}
}

func TestStartTaskCrashRecovery(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	type crash struct {
		chatID, holdID, replyID, scoped, digest, key string
	}
	held := func() crash {
		chatID, holdID, replyID, seq := e.say(t)
		scoped := "t" + strconv.Itoa(seq) + ":c1"
		return crash{chatID, holdID, replyID, scoped,
			e.text(t, `SELECT calls[1]->>'args_digest' FROM chat.holds WHERE id = $1::uuid`, holdID),
			agentloop.DeriveIdempotencyKey(replyID, scoped)}
	}
	logged := func(c crash, tool, state string) {
		if _, err := e.owner.Exec(e.ctx, `
			INSERT INTO chat.action_logs (scope_id, call_id, chat_id, line_id, user_id, tool_name, state, args_digest)
			VALUES ($1::uuid, $2, $3::uuid, $1::uuid, $4::uuid, $5, $7, $6)`, c.replyID, c.scoped, c.chatID, startTaskAuthor, tool, c.digest, state); err != nil {
			t.Fatal(err)
		}
	}
	dialing := func(c crash, tool string) { logged(c, tool, "dialing") }
	saved := func(c crash) {
		if _, err := e.owner.Exec(e.ctx, `
			INSERT INTO chat.findings (chat_id, line_id, kind, title, body, source_ref, author_id)
			VALUES ($1::uuid, $2::uuid, 'output', 'start_task', $3, $4, $5::uuid)`,
			c.chatID, c.replyID, `{"Output":"{\"saved\":true}","IsError":false,"Untrusted":false,"Private":false}`, c.scoped, startTaskAuthor); err != nil {
			t.Fatal(err)
		}
	}
	logState := func(c crash) string {
		return e.text(t, `SELECT state FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, c.replyID, c.scoped)
	}
	keyed := func(c crash) string {
		return e.count(t, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, c.key)
	}
	output := func(id string) string {
		return `{"id":"` + id + `","status":"Planning","goal":"Summarize the mail","agent_id":"` + e.agentA + `","budget":2000000}`
	}

	// (a) Crash before the task commit: the approval opens it with the derived key.
	a := held()
	dialing(a, "start_task")
	e.approve(t, a.chatID, a.holdID, a.replyID, `{}`, "done")
	if keyed(a) != "1" || logState(a) != "done" {
		t.Fatalf("(a) tasks %s log %s, want 1 done", keyed(a), logState(a))
	}
	e.wantToolMessage(t, a.replyID, output(e.text(t, `SELECT id::text FROM tasks.tasks WHERE open_key = $1::uuid`, a.key)), false)

	// (b) Crash after the task commit: the approval answers with that task.
	b := held()
	dialing(b, "start_task")
	opened, err := e.startDirect(e.direct(true), startTaskAuthor, "Summarize the mail", b.key)
	if err != nil {
		t.Fatal(err)
	}
	// The runner moves it on before the recovery; the receipt stays the open's.
	advance, err := e.owner.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := advance.Exec(e.ctx, `SET LOCAL session_replication_role = 'replica'`); err != nil {
		t.Fatal(err)
	}
	if _, err := advance.Exec(e.ctx, `UPDATE tasks.tasks SET status = 'Working' WHERE id = $1::uuid`, opened.ID); err != nil {
		t.Fatal(err)
	}
	if err := advance.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.text(t, `SELECT status FROM tasks.tasks WHERE id = $1::uuid`, opened.ID); got != "Working" {
		t.Fatalf("(b) task status = %s, want Working", got)
	}
	e.approve(t, b.chatID, b.holdID, b.replyID, `{}`, "done")
	e.wantToolMessage(t, b.replyID, output(opened.ID), false)
	if keyed(b) != "1" || logState(b) != "done" {
		t.Fatalf("(b) tasks %s log %s, want 1 done", keyed(b), logState(b))
	}

	// (c) Crash after the output was saved: the saved output answers, nothing runs.
	c := held()
	dialing(c, "start_task")
	saved(c)
	e.approve(t, c.chatID, c.holdID, c.replyID, `{}`, "done")
	e.wantToolMessage(t, c.replyID, `{"saved":true}`, false)
	findings := e.count(t, `SELECT count(*) FROM chat.findings WHERE line_id = $1::uuid AND source_ref = $2`, c.replyID, c.scoped)
	if keyed(c) != "0" || findings != "1" || logState(c) != "done" {
		t.Fatalf("(c) tasks %s findings %s log %s, want 0 1 done", keyed(c), findings, logState(c))
	}

	// (d) The key opened a task with another payload: the call is refused.
	d := held()
	dialing(d, "start_task")
	if _, err := e.startDirect(e.direct(true), startTaskAuthor, "Another goal", d.key); err != nil {
		t.Fatal(err)
	}
	e.approve(t, d.chatID, d.holdID, d.replyID, `{}`, "done")
	e.wantToolMessage(t, d.replyID, "tasks: idempotency key reused", true)
	if keyed(d) != "1" {
		t.Fatalf("(d) tasks %s, want 1", keyed(d))
	}

	// (e) The dialing row belongs to another tool: nothing runs and the row stays.
	x := held()
	dialing(x, "open_task")
	e.approve(t, x.chatID, x.holdID, x.replyID, `{}`, "done")
	e.wantToolMessage(t, x.replyID, "blocked: call id reused by another call", true)
	if keyed(x) != "0" || logState(x) != "dialing" {
		t.Fatalf("(e) tasks %s log %s, want 0 dialing", keyed(x), logState(x))
	}

	// (f) A completed row of another tool with a saved result: never its output.
	f := held()
	logged(f, "open_task", "done")
	saved(f)
	e.approve(t, f.chatID, f.holdID, f.replyID, `{}`, "done")
	e.wantToolMessage(t, f.replyID, "blocked: call id reused by another call", true)
	if keyed(f) != "0" || logState(f) != "done" {
		t.Fatalf("(f) tasks %s log %s, want 0 done", keyed(f), logState(f))
	}

	// (h) A completed start_task row for other arguments with a saved result:
	// never its output.
	h := held()
	h.digest = "wrong digest"
	logged(h, "start_task", "done")
	saved(h)
	e.approve(t, h.chatID, h.holdID, h.replyID, `{}`, "done")
	e.wantToolMessage(t, h.replyID, "blocked: call id reused by another call", true)
	if keyed(h) != "0" || logState(h) != "done" {
		t.Fatalf("(h) tasks %s log %s, want 0 done", keyed(h), logState(h))
	}

	// (g) The author lost task:view after the result was saved: the saved
	// result of a done row, and of a dialing row, is refused.
	g1, g2 := held(), held()
	logged(g1, "start_task", "done")
	saved(g1)
	dialing(g2, "start_task")
	saved(g2)
	noView := e.role(t, "Author without view", "task:view")
	if _, err := e.owner.Exec(e.ctx, `UPDATE identity.users SET role_id = $2::uuid WHERE id = $1::uuid`, startTaskAuthor, noView); err != nil {
		t.Fatal(err)
	}
	for name, g := range map[string]crash{"done": g1, "dialing": g2} {
		e.approve(t, g.chatID, g.holdID, g.replyID, `{}`, "done")
		e.wantToolMessage(t, g.replyID, "tasks: access", true)
		if keyed(g) != "0" || logState(g) != "done" {
			t.Fatalf("(g) %s: tasks %s log %s, want 0 done", name, keyed(g), logState(g))
		}
	}
}

func TestStartTaskAgentBinding(t *testing.T) {
	e := newStartTaskEnv(t, "Summarize the mail")
	chatID, holdID, replyID, _ := e.say(t)
	e.approve(t, chatID, holdID, replyID, `{}`, "done")
	wantB := "Start a task that runs on its own after approval.\nAgent: \"Other helper\"\nBudget: 2.00 USD\nGoal: \"Summarize the mail\""
	agentsOf := func() string {
		return e.text(t, `SELECT count(*) FILTER (WHERE agent_id = $1::uuid) || ' A, ' || count(*) FILTER (WHERE agent_id = $2::uuid) || ' B' FROM tasks.tasks`, e.agentA, e.agentB)
	}

	// Retry with agent B: the preview names B and the approval opens with B.
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chatID+"/lines/"+e.assistantLine(t, chatID)+"/retry", `{"agent_id":"`+e.agentB+`"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body.String())
	}
	retryHold, retryReply, _ := e.pendingHold(t, chatID)
	if h := e.hold(t, chatID); len(h.Calls) != 1 || h.Calls[0].Preview != wantB {
		t.Fatalf("retry hold = %+v, want preview %q", h.Calls, wantB)
	}
	e.approve(t, chatID, retryHold, retryReply, `{}`, "done")
	if got := agentsOf(); got != "1 A, 1 B" {
		t.Fatalf("task agents = %s, want 1 A, 1 B", got)
	}

	// Branch and retry with B keeps B.
	userLine := e.text(t, `SELECT id::text FROM chat.lines WHERE chat_id = $1::uuid AND role = 'user' ORDER BY seq LIMIT 1`, chatID)
	branched := e.do(t, http.MethodPost, "/api/chats/"+chatID+"/branch", `{"up_to_line_id":"`+userLine+`","retry":true,"agent_id":"`+e.agentB+`"}`)
	if branched.Code != http.StatusCreated {
		t.Fatalf("branch = %d %s", branched.Code, branched.Body.String())
	}
	var summary struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(branched.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	branchHold, branchReply, _ := e.pendingHold(t, summary.ID)
	if got := e.text(t, `SELECT COALESCE(agent_id::text, '') FROM chat.runs WHERE id = $1::uuid`, branchReply); got != e.agentB {
		t.Fatalf("branch run agent = %s, want B %s", got, e.agentB)
	}
	if h := e.hold(t, summary.ID); len(h.Calls) != 1 || h.Calls[0].Preview != wantB {
		t.Fatalf("branch hold = %+v, want preview %q", h.Calls, wantB)
	}
	e.approve(t, summary.ID, branchHold, branchReply, `{}`, "done")
	if got := agentsOf(); got != "1 A, 2 B" {
		t.Fatalf("task agents = %s, want 1 A, 2 B", got)
	}
	if got := e.text(t, `SELECT has_column_privilege('upmo_app', 'chat.runs', 'agent_id', 'UPDATE')::text`); got != "false" {
		t.Fatalf("upmo_app may update chat.runs.agent_id = %s, want false", got)
	}
}
