//go:build integration

package brain

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// The fixture ids of the saved default tests.
const (
	defMember    = "00000000-0000-4000-8000-000000000001"
	defOwn       = "00000000-0000-4000-8000-000000000011"
	defWorkspace = "00000000-0000-4000-8000-000000000013"
)

// defaultsEnv is a full brain whose chat replies cross the real signed
// gateway on the same Postgres, with fake provider adapters.
type defaultsEnv struct {
	ctx    context.Context
	owner  *pgxpool.Pool
	brain  *App
	cookie *http.Cookie
}

// gatewaySecrets hands the gateway the key behind a credential ref.
type gatewaySecrets map[string]string

func (s gatewaySecrets) Get(ref string) (string, error) {
	if v, ok := s[ref]; ok {
		return v, nil
	}
	return "", io.EOF
}

// newDefaultsEnv seeds a member with an own account (own-1) and the
// installed chat route, whose one hop is the workspace account
// (workspace-1), and signs the member in.
func newDefaultsEnv(t *testing.T) *defaultsEnv {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		  VALUES ('def-owner@example.test', sha256('def-owner@example.test'::bytea), 'test', 'Install Owner',
		          (SELECT id FROM identity.roles WHERE key = 'owner'), now())`, nil},
		{`INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		  VALUES ($1::uuid, 'def-member@example.test', sha256('def-member@example.test'::bytea), 'test', 'Member',
		          (SELECT id FROM identity.roles WHERE key = 'member'), now())`, []any{defMember}},
		{`INSERT INTO gateway.provider_accounts (id, owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		  VALUES ($1::uuid, $2::uuid, 'private', '{}'::uuid[], 'own', 'openai', 'fake', 'ref_own', 'subscription', false, 'Connected')`, []any{defOwn, defMember}},
		{`INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'own-1', 1)`, []any{defOwn}},
		{`INSERT INTO gateway.provider_accounts (id, owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		  VALUES ($1::uuid, (SELECT id FROM identity.users WHERE email = 'def-owner@example.test'), 'everyone', '{}'::uuid[], 'workspace', 'openai', 'fake', 'ref_ws', 'subscription', false, 'Connected')`, []any{defWorkspace}},
		{`INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'workspace-1', 1)`, []any{defWorkspace}},
		{`WITH r AS (INSERT INTO gateway.routes (name, capability, installed) VALUES ('chat', 'chat', true) RETURNING id)
		  INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) SELECT id, 1, $1::uuid, 'workspace-1' FROM r`, []any{defWorkspace}},
	} {
		if _, err := owner.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.sql, err)
		}
	}

	mux := http.NewServeMux()
	gateway.Mount(mux, pgtest.Login(t, owner, "upmo_gateway"), gatewaySecrets{"ref_own": "k", "ref_ws": "k"}, nil)
	secret := serviceKey(t, 'd')
	derived, err := svcsig.ParseAudienceKey(secret, svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceGateway, 1<<20, mux)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(signed)
	t.Cleanup(server.Close)

	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: "chat", TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(brain.Close)
	uid, err := identity.ParseUserID(defMember)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	return &defaultsEnv{
		ctx: ctx, owner: owner, brain: brain,
		cookie: &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true},
	}
}

func (e *defaultsEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.AddCookie(e.cookie)
	rec := httptest.NewRecorder()
	e.brain.Handler().ServeHTTP(rec, req)
	return rec
}

// served is one chat reply as the gateway ledger and the chat store saw it.
type served struct {
	state, model                 string
	rows, position               int
	account, user, class, lineModel string
}

// reply opens a chat, says one line with no picks, waits for the reply to
// end and reads what served it.
func (e *defaultsEnv) reply(t *testing.T) served {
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
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chat.ID, `{"body":"hi"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("say = %d %s", rec.Code, rec.Body.String())
	}
	var out served
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := e.owner.QueryRow(e.ctx, `SELECT state FROM chat.runs WHERE chat_id = $1::uuid ORDER BY created_at DESC LIMIT 1`, chat.ID).Scan(&out.state)
		if err == nil && out.state != "running" && out.state != "waiting" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reply in chat %s did not end (state %q, err %v)", chat.ID, out.state, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := e.owner.QueryRow(e.ctx, `
		SELECT count(*) OVER (), link_position, COALESCE(provider_account_id::text, ''), model, COALESCE(user_id::text, ''), failure_class
		FROM gateway.ledger WHERE source = 'chat' AND source_id = $1::uuid
		ORDER BY at LIMIT 1`, chat.ID).Scan(&out.rows, &out.position, &out.account, &out.model, &out.user, &out.class); err != nil {
		t.Fatal(err)
	}
	if err := e.owner.QueryRow(e.ctx, `
		SELECT COALESCE(model, '') FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant'`, chat.ID).Scan(&out.lineModel); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSavedChatModelGoesFirstThroughTheRealBrainAndGateway is the tracer of
// the saved chat default: a member saves their own model with PUT
// /api/chat/default, and a reply with no picks calls it first, at ledger
// position 0, billed to them. Before the save the same reply takes the
// installed route's hop, as UPM-474 does.
func TestSavedChatModelGoesFirstThroughTheRealBrainAndGateway(t *testing.T) {
	e := newDefaultsEnv(t)

	// No saved row: the installed chat route serves the reply unchanged.
	before := e.reply(t)
	if want := (served{state: "done", model: "workspace-1", rows: 1, position: 1, account: defWorkspace, user: defMember, class: "", lineModel: "workspace-1"}); before != want {
		t.Fatalf("before the save = %+v, want %+v", before, want)
	}

	put := e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":" `+strings.ToUpper(defOwn)+` ","model_id":" own-1 "}`)
	if put.Code != http.StatusOK || put.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("PUT = %d %q %s", put.Code, put.Header().Get("Cache-Control"), put.Body.String())
	}
	if got, want := strings.TrimSpace(put.Body.String()), `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`; got != want {
		t.Fatalf("PUT body = %s, want %s", got, want)
	}
	var routeID, accountID, modelID *string
	if err := e.owner.QueryRow(e.ctx, `SELECT route_id::text, account_id::text, model_id FROM chat.defaults WHERE user_id = $1::uuid AND role = 'chat'`, defMember).Scan(&routeID, &accountID, &modelID); err != nil {
		t.Fatal(err)
	}
	if routeID != nil || accountID == nil || *accountID != defOwn || modelID == nil || *modelID != "own-1" {
		t.Fatalf("stored row = %v %v %v", routeID, accountID, modelID)
	}
	var audited int
	if err := e.owner.QueryRow(e.ctx, `
		SELECT (SELECT count(*) FROM audit.pending WHERE action = 'chat.default_set' AND target_type = 'chat_default' AND target_id = $1) +
		       (SELECT count(*) FROM audit.events WHERE action = 'chat.default_set' AND target_type = 'chat_default' AND target_id = $1)`, defMember).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatalf("chat.default_set audit rows = %d, want 1", audited)
	}

	// Saved row, empty picks: the saved model is called first and billed to the member.
	after := e.reply(t)
	if want := (served{state: "done", model: "own-1", rows: 1, position: 0, account: defOwn, user: defMember, class: "", lineModel: "own-1"}); after != want {
		t.Fatalf("after the save = %+v, want %+v", after, want)
	}
}
