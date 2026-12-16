//go:build integration

package brain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/fake"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	gatewaypg "github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// The fixture ids of the saved default tests.
const (
	defMember       = "00000000-0000-4000-8000-000000000001"
	defManager      = "00000000-0000-4000-8000-000000000002"
	defAdmin        = "00000000-0000-4000-8000-000000000003"
	defInstaller    = "00000000-0000-4000-8000-000000000004"
	defOwn          = "00000000-0000-4000-8000-000000000011"
	defTeam         = "00000000-0000-4000-8000-000000000012"
	defWorkspace    = "00000000-0000-4000-8000-000000000013"
	defOther        = "00000000-0000-4000-8000-000000000015"
	defManaged      = "00000000-0000-4000-8000-000000000016"
	defOffline      = "00000000-0000-4000-8000-000000000017"
	defMissing      = "00000000-0000-4000-8000-000000000019"
	defInstall      = "00000000-0000-4000-8000-000000000020"
	defRoute        = "00000000-0000-4000-8000-000000000021"
	defTheirsRoute  = "00000000-0000-4000-8000-000000000023"
	defManagedRoute = "00000000-0000-4000-8000-000000000024"
	defStreamRoute  = "00000000-0000-4000-8000-000000000026"
	defDeadRoute    = "00000000-0000-4000-8000-000000000027"
	defMissingRoute = "00000000-0000-4000-8000-000000000029"
	defTeamID       = "00000000-0000-4000-8000-000000000031"
	defOtherTeam    = "00000000-0000-4000-8000-000000000032"
)

// gatewaySecrets hands the gateway the key behind a credential ref.
type gatewaySecrets map[string]string

func (s gatewaySecrets) Get(ref string) (string, error) {
	if v, ok := s[ref]; ok {
		return v, nil
	}
	return "", io.EOF
}

func (s gatewaySecrets) Read(_ context.Context, req gatewayapp.KeyRequest) (gatewayapp.Key, error) {
	v, err := s.Get(req.Link.Account.CredentialRef)
	return gatewayapp.Key{Secret: v, ViaTeam: req.Link.ViaTeam}, err
}

// defaultsAdapter is the provider behind every account of the saved default
// tests: it answers "from <model>" unless the model is in fail, and records
// each call as key/model.
type defaultsAdapter struct {
	mu    sync.Mutex
	calls []string
	fail  map[string]domain.FailureClass
}

func (a *defaultsAdapter) ChatStream(_ context.Context, attempt gatewayapp.Attempt, _ domain.Request, emit func(string) error) (domain.Usage, domain.FailureClass, error) {
	a.mu.Lock()
	a.calls = append(a.calls, attempt.Secret+"/"+attempt.Model)
	class, bad := a.fail[attempt.Model]
	a.mu.Unlock()
	if bad {
		return domain.Usage{}, class, fmt.Errorf("defaults test: %s", class)
	}
	if err := emit("from " + attempt.Model); err != nil {
		return domain.Usage{}, domain.ClassCanceled, err
	}
	return domain.Usage{Arrived: true, Input: 1, Output: 1}, domain.ClassOK, nil
}

func (a *defaultsAdapter) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.calls
	a.calls = nil
	return out
}

func (a *defaultsAdapter) script(fail map[string]domain.FailureClass) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fail = fail
}

// streamTap counts the chat streams the gateway serves and keeps their bodies.
type streamTap struct {
	mu     sync.Mutex
	bodies []string
}

type tapWriter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (w *tapWriter) Write(p []byte) (int, error) {
	_, _ = w.buf.Write(p)
	return w.ResponseWriter.Write(p)
}

func (w *tapWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *streamTap) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != httpapi.PathChatStream {
			next.ServeHTTP(w, r)
			return
		}
		tw := &tapWriter{ResponseWriter: w}
		next.ServeHTTP(tw, r)
		s.mu.Lock()
		s.bodies = append(s.bodies, tw.buf.String())
		s.mu.Unlock()
	})
}

func (s *streamTap) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.bodies
	s.bodies = nil
	return out
}

// defaultsEnv is a full brain whose chat replies cross a real signed gateway
// on the same Postgres, with the recording provider behind every account.
type defaultsEnv struct {
	ctx     context.Context
	owner   *pgxpool.Pool
	brain   *App
	cookie  *http.Cookie
	cookies map[string]*http.Cookie
	adapter *defaultsAdapter
	tap     *streamTap
}

// newDefaultsEnv seeds a member (01) on a team, a manager (02) with
// settings:manage, an admin (03) and the install owner (04). The accounts are
// the member's own (11: own-1, the embedding model embed-1, the retired
// own-old), the team's (12: team-1), the workspace's (13: workspace-1),
// the manager's private one (15: other-1), one shared only with a team
// nobody here is on (16: managed-1) and the member's offline one (17:
// offline-1). The routes are the installed chat route (20: workspace-1),
// the member's own (21: own-1), the manager's private one (23), one for
// the other team (24: workspace-1), the member's stream route (26: own-1),
// the member's route with no usable hop (27: other-1) and the shared "alt"
// route (team-1). Everyone is signed in.
func newDefaultsEnv(t *testing.T) *defaultsEnv {
	t.Helper()
	return newDefaultsEnvOn(t, "chat")
}

// newDefaultsEnvOn is newDefaultsEnv with chatRoute as the install's chat
// route. A name other than "chat" also gets an installed chat route of its
// own with one hop, workspace-1.
func newDefaultsEnvOn(t *testing.T, chatRoute string) *defaultsEnv {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var managerRole string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.roles (name, permissions)
		VALUES ('Manager', ARRAY['chat:create', 'chat:view', 'chat:edit', 'agent:view', 'settings:manage'])
		RETURNING id::text`).Scan(&managerRole); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct{ id, email, role string }{
		{defInstaller, "def-owner@example.test", "owner"},
		{defMember, "def-member@example.test", "member"},
		{defManager, "def-manager@example.test", ""},
		{defAdmin, "def-admin@example.test", "admin"},
	} {
		if _, err := owner.Exec(ctx, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'test', $2,
			        COALESCE((SELECT id FROM identity.roles WHERE key = $3), $4::uuid), now())`, u.id, u.email, u.role, managerRole); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO identity.teams (id, name) VALUES ($1::uuid, 'Chat team'), ($2::uuid, 'Other team')`, defTeamID, defOtherTeam)
	exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, defTeamID, defMember)
	for _, a := range []struct {
		id, owner, visibility, teams, name, status string
		models                                     []string
	}{
		{defOwn, defMember, "private", "{}", "own", "Connected", []string{"own-1", "embed-1"}},
		{defTeam, defInstaller, "team", "{" + defTeamID + "}", "team", "Connected", []string{"team-1"}},
		{defWorkspace, defInstaller, "everyone", "{}", "workspace", "Connected", []string{"workspace-1"}},
		{defOther, defManager, "private", "{}", "other", "Connected", []string{"other-1"}},
		{defManaged, defInstaller, "team", "{" + defOtherTeam + "}", "managed", "Connected", []string{"managed-1"}},
		{defOffline, defMember, "private", "{}", "offline", "Offline", []string{"offline-1"}},
	} {
		exec(`
			INSERT INTO gateway.provider_accounts (id, owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
			VALUES ($1::uuid, $2::uuid, $3, $4::uuid[], $5, 'openai', 'fake', $6, 'subscription', false, $7)`,
			a.id, a.owner, a.visibility, a.teams, a.name, "r"+a.id[len(a.id)-2:], a.status)
		for i, model := range a.models {
			exec(`INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, $3)`, a.id, model, i+1)
		}
	}
	exec(`INSERT INTO gateway.provider_models (account_id, model, position, retired) VALUES ($1::uuid, 'own-old', 3, true)`, defOwn)
	exec(`INSERT INTO gateway.prices (vendor, model, version, kind) VALUES ('', 'embed-1', 'test', 'embedding')`)
	for _, r := range []struct {
		id, owner, visibility, teams, name, capability, account, model string
	}{
		{defInstall, "", "everyone", "{}", "chat", "chat", defWorkspace, "workspace-1"},
		{defRoute, defMember, "private", "{}", "mine", "chat", defOwn, "own-1"},
		{defTheirsRoute, defManager, "private", "{}", "theirs", "chat", defWorkspace, "workspace-1"},
		{defManagedRoute, defInstaller, "team", "{" + defOtherTeam + "}", "managed", "chat", defWorkspace, "workspace-1"},
		{defStreamRoute, defMember, "private", "{}", "mine-stream", "stream", defOwn, "own-1"},
		{defDeadRoute, defMember, "private", "{}", "mine-dead", "chat", defOther, "other-1"},
		{"", defInstaller, "everyone", "{}", "alt", "chat", defTeam, "team-1"},
	} {
		if r.name == "chat" && chatRoute != "chat" {
			exec(`
				WITH r AS (
					INSERT INTO gateway.routes (id, owner_user_id, visibility, team_ids, installed, name, capability)
					VALUES (uuidv7(), NULL, 'everyone', '{}', true, $1, 'chat')
					RETURNING id)
				INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
				SELECT id, 1, $2::uuid, 'workspace-1', 0 FROM r`, chatRoute, defWorkspace)
		}
		exec(`
			WITH r AS (
				INSERT INTO gateway.routes (id, owner_user_id, visibility, team_ids, installed, name, capability)
				VALUES (COALESCE(NULLIF($1, '')::uuid, uuidv7()), NULLIF($2, '')::uuid, $3, $4::uuid[], $2 = '', $5, $6)
				RETURNING id)
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			SELECT id, 1, $7::uuid, $8, 0 FROM r`, r.id, r.owner, r.visibility, r.teams, r.name, r.capability, r.account, r.model)
	}

	adapter := &defaultsAdapter{}
	gwPool := pgtest.Login(t, owner, "upmo_gateway")
	store := gatewaypg.Store{Pool: gwPool}
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: gatewayapp.Dispatch{
		Routes:   store,
		Pins:     store,
		Accounts: store,
		Teams:    store,
		Secrets:  gatewaySecrets{"r11": "k11", "r12": "k12", "r13": "k13", "r15": "k15", "r16": "k16", "r17": "k17"},
		Prices:   store,
		Ledger:   store,
		Limits:   store,
		Bundles:  store,
		Decide:   map[string]gatewayapp.Decider{domain.AdapterFake: fake.Adapter{YesNo: true, Reply: "ok"}},
		Chat:     map[string]gatewayapp.Chatter{domain.AdapterFake: fake.Adapter{YesNo: true, Reply: "ok"}},
		Stream:   map[string]gatewayapp.StreamChatter{domain.AdapterFake: adapter},
	}}.Mount(mux)
	tap := &streamTap{}
	secret := serviceKey(t, 'd')
	derived, err := svcsig.ParseAudienceKey(secret, svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceGateway, 1<<20, tap.wrap(mux))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(signed)
	t.Cleanup(server.Close)

	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: chatRoute, TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(brain.Close)
	cookies := map[string]*http.Cookie{}
	for _, id := range []string{defMember, defManager, defAdmin} {
		uid, err := identity.ParseUserID(id)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
		if err != nil {
			t.Fatal(err)
		}
		cookies[id] = &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	}
	return &defaultsEnv{ctx: ctx, owner: owner, brain: brain, cookie: cookies[defMember], cookies: cookies, adapter: adapter, tap: tap}
}

func (e *defaultsEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.owner.Exec(e.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (e *defaultsEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.send(t, method, path, body, e.cookie, "")
}

// send serves one request with the cookie and the Authorization header
// given, each left off when nil or empty.
func (e *defaultsEnv) send(t *testing.T, method, path, body string, cookie *http.Cookie, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	e.brain.Handler().ServeHTTP(rec, req)
	return rec
}

// requireAnswer checks one answer's status and exact body.
func requireAnswer(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		t.Fatalf("%s = %d %q, want %d %q", name, rec.Code, rec.Body.String(), status, body)
	}
}

// saved reads the person's default for role as the table owner: "none", or
// "route <id>", or "model <account>/<model>".
func (e *defaultsEnv) saved(t *testing.T, user, role string) string {
	t.Helper()
	var routeID, accountID, modelID *string
	err := e.owner.QueryRow(e.ctx, `SELECT route_id::text, account_id::text, model_id FROM chat.defaults WHERE user_id = $1::uuid AND role = $2`, user, role).Scan(&routeID, &accountID, &modelID)
	return savedText(t, err, routeID, accountID, modelID)
}

func savedText(t *testing.T, err error, routeID, accountID, modelID *string) string {
	t.Helper()
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "none"
	case err != nil:
		t.Fatal(err)
	case routeID != nil && accountID == nil && modelID == nil:
		return "route " + *routeID
	case routeID == nil && accountID != nil && modelID != nil:
		return "model " + *accountID + "/" + *modelID
	}
	return fmt.Sprintf("malformed %v %v %v", routeID, accountID, modelID)
}

// read is the person's default for role as the reply worker reads it.
func (e *defaultsEnv) read(t *testing.T, user, role string) string {
	t.Helper()
	chatRow, summarizeRow, err := chat.NewStore(e.brain.deps.App, nil).PersonalDefaults(e.ctx, chat.Access{UserID: user})
	if err != nil {
		t.Fatal(err)
	}
	got := chatRow
	if role == "summarize" {
		got = summarizeRow
	}
	switch {
	case got == nil:
		return "none"
	case got.RouteID != "":
		return "route " + got.RouteID
	default:
		return "model " + got.AccountID + "/" + got.ModelID
	}
}

// asApp runs sql as upmo_app in one transaction. user, when set, is the
// caller identity the policies read.
func (e *defaultsEnv) asApp(t *testing.T, user, sql string, args ...any) (int64, error) {
	t.Helper()
	tx, err := e.brain.deps.App.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if user != "" {
		if _, err := tx.Exec(e.ctx, `SELECT set_config('upmo.user_id', $1, true)`, user); err != nil {
			t.Fatal(err)
		}
	}
	tag, err := tx.Exec(e.ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), tx.Commit(e.ctx)
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// served is one chat reply as the gateway ledger and the chat store saw it.
type served struct {
	state, model                    string
	rows, position                  int
	account, user, class, lineModel string
}

// reply opens a chat, says one line with no picks, waits for the reply to
// end and reads what served it.
func (e *defaultsEnv) reply(t *testing.T) served {
	t.Helper()
	return e.replyWith(t, `{"body":"hi"}`)
}

// say opens a chat and says one line with body, which may carry picks.
func (e *defaultsEnv) say(t *testing.T, body string) string {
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
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chat.ID, body); rec.Code != http.StatusAccepted {
		t.Fatalf("say = %d %s", rec.Code, rec.Body.String())
	}
	return chat.ID
}

// ended waits for the last run of the chat to end and returns its state.
func (e *defaultsEnv) ended(t *testing.T, chatID string) string {
	t.Helper()
	var state string
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := e.owner.QueryRow(e.ctx, `SELECT state FROM chat.runs WHERE chat_id = $1::uuid ORDER BY created_at DESC LIMIT 1`, chatID).Scan(&state)
		if err == nil && state != "running" && state != "waiting" {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reply in chat %s did not end (state %q, err %v)", chatID, state, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (e *defaultsEnv) replyWith(t *testing.T, body string) served {
	t.Helper()
	chatID := e.say(t, body)
	out := served{state: e.ended(t, chatID)}
	if err := e.owner.QueryRow(e.ctx, `
		SELECT count(*) OVER (), link_position, COALESCE(provider_account_id::text, ''), model, COALESCE(user_id::text, ''), failure_class
		FROM gateway.ledger WHERE source = 'chat' AND source_id = $1::uuid
		ORDER BY at LIMIT 1`, chatID).Scan(&out.rows, &out.position, &out.account, &out.model, &out.user, &out.class); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	// No ledger row or no reply line leaves those fields empty, so the caller's
	// comparison says what is missing.
	if err := e.owner.QueryRow(e.ctx, `
		SELECT COALESCE(model, '') FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant'`, chatID).Scan(&out.lineModel); err != nil && !errors.Is(err, pgx.ErrNoRows) {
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
	if got := e.saved(t, defMember, "chat"); got != "model "+defOwn+"/own-1" {
		t.Fatalf("stored row = %s", got)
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

// TestChatDefaultIsSelfOnly: each person, whatever their role, saves and
// clears only their own default, and the reader returns only their own. As
// upmo_app nobody sees, changes or forges another person's row, and with no
// identity nobody sees any. A bad session is 401, a Bearer token 403 with
// or without a cookie, and a user_id in the body or the query 400.
func TestChatDefaultIsSelfOnly(t *testing.T) {
	e := newDefaultsEnv(t)
	choices := []struct{ user, body, answer, saved string }{
		{defMember, `{"account_id":"` + defOwn + `","model_id":"own-1"}`, `{"role":"chat","account_id":"` + defOwn + `","model_id":"own-1"}`, "model " + defOwn + "/own-1"},
		{defManager, `{"account_id":"` + defWorkspace + `","model_id":"workspace-1"}`, `{"role":"chat","account_id":"` + defWorkspace + `","model_id":"workspace-1"}`, "model " + defWorkspace + "/workspace-1"},
		{defAdmin, `{"route_id":"` + defInstall + `"}`, `{"role":"chat","route_id":"` + defInstall + `"}`, "route " + defInstall},
	}
	for _, c := range choices {
		requireAnswer(t, "PUT as "+c.user, e.send(t, http.MethodPut, "/api/chat/default", c.body, e.cookies[c.user], ""), http.StatusOK, c.answer)
	}
	for _, c := range choices {
		if got := e.read(t, c.user, "chat"); got != c.saved {
			t.Fatalf("reader for %s = %s, want %s", c.user, got, c.saved)
		}
	}

	var seen int
	if err := func() error {
		tx, err := e.brain.deps.App.Begin(e.ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(e.ctx) }()
		if _, err := tx.Exec(e.ctx, `SELECT set_config('upmo.user_id', $1, true)`, defMember); err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `SELECT count(*) FROM chat.defaults WHERE user_id <> $1::uuid`, defMember).Scan(&seen)
	}(); err != nil || seen != 0 {
		t.Fatalf("member sees %d rows of others: %v", seen, err)
	}
	if n, err := e.asApp(t, defMember, `UPDATE chat.defaults SET model_id = 'own-1', account_id = $2::uuid WHERE user_id = $1::uuid`, defManager, defOwn); err != nil || n != 0 {
		t.Fatalf("member UPDATE of the manager's row = %d, %v", n, err)
	}
	if n, err := e.asApp(t, defMember, `DELETE FROM chat.defaults WHERE user_id = $1::uuid`, defManager); err != nil || n != 0 {
		t.Fatalf("member DELETE of the manager's row = %d, %v", n, err)
	}
	if _, err := e.asApp(t, defMember, `INSERT INTO chat.defaults (user_id, role, route_id) VALUES ($1::uuid, 'chat', $2::uuid)`, defInstaller, defInstall); sqlState(err) != "42501" {
		t.Fatalf("forged INSERT = %v, want 42501", err)
	}
	if err := func() error {
		tx, err := e.brain.deps.App.Begin(e.ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(e.ctx) }()
		return tx.QueryRow(e.ctx, `SELECT count(*) FROM chat.defaults`).Scan(&seen)
	}(); err != nil || seen != 0 {
		t.Fatalf("no identity sees %d rows: %v", seen, err)
	}

	bad := &http.Cookie{Name: "__Host-upmo_session", Value: "not-a-session", Path: "/", Secure: true, HttpOnly: true}
	requireAnswer(t, "PUT with a bad session", e.send(t, http.MethodPut, "/api/chat/default", choices[0].body, bad, ""), http.StatusUnauthorized, `{"error":"unauthorized"}`)
	requireAnswer(t, "DELETE with a bad session", e.send(t, http.MethodDelete, "/api/chat/default", "", bad, ""), http.StatusUnauthorized, `{"error":"unauthorized"}`)
	for _, cookie := range []*http.Cookie{nil, e.cookie} {
		for _, scheme := range []string{"Bearer", "bearer", "BEARER"} {
			requireAnswer(t, scheme+" PUT", e.send(t, http.MethodPut, "/api/chat/default", `{"route_id":"`+defInstall+`"}`, cookie, scheme+" upmo_pat_x"), http.StatusForbidden, `{"error":"needs a signed-in person"}`)
			requireAnswer(t, scheme+" DELETE", e.send(t, http.MethodDelete, "/api/chat/default", "", cookie, scheme+" upmo_pat_x"), http.StatusForbidden, `{"error":"needs a signed-in person"}`)
		}
	}
	requireAnswer(t, "PUT with a user_id", e.do(t, http.MethodPut, "/api/chat/default", `{"user_id":"`+defManager+`","route_id":"`+defInstall+`"}`), http.StatusBadRequest, `{"error":"Choose one route or one account and model."}`)
	requireAnswer(t, "PUT with a user_id query", e.do(t, http.MethodPut, "/api/chat/default?user_id="+defManager, `{"route_id":"`+defInstall+`"}`), http.StatusBadRequest, `{"error":"Choose one route or one account and model."}`)
	requireAnswer(t, "DELETE with a user_id query", e.do(t, http.MethodDelete, "/api/chat/default?user_id="+defManager, ""), http.StatusBadRequest, `{"error":"Send an empty request to clear the chat default."}`)
	requireAnswer(t, "DELETE with a user_id", e.do(t, http.MethodDelete, "/api/chat/default", `{"user_id":"`+defManager+`"}`), http.StatusBadRequest, `{"error":"Send an empty request to clear the chat default."}`)
	for _, c := range choices {
		if got := e.saved(t, c.user, "chat"); got != c.saved {
			t.Fatalf("row of %s after the refusals = %s, want %s", c.user, got, c.saved)
		}
	}

	for _, c := range choices {
		rec := e.send(t, http.MethodDelete, "/api/chat/default", "", e.cookies[c.user], "")
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("DELETE as %s = %d %q", c.user, rec.Code, rec.Body.String())
		}
		if got := e.read(t, c.user, "chat"); got != "none" {
			t.Fatalf("reader for %s after clear = %s", c.user, got)
		}
		for _, other := range choices {
			if other.user > c.user && e.saved(t, other.user, "chat") != other.saved {
				t.Fatalf("clear as %s changed the row of %s", c.user, other.user)
			}
		}
	}
	if rec := e.do(t, http.MethodDelete, "/api/chat/default", ""); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("DELETE with no row = %d %q", rec.Code, rec.Body.String())
	}
}

// TestChatDefaultChoiceShape: a route and a model replace the same one row,
// with the other side NULL. Every half, mixed, null, empty, malformed or
// trailing body is 400 and changes nothing; a 120-rune cataloged model is
// saved and a 121-rune one is not. The table refuses mixed and partial rows,
// a role other than chat and summarize, and a second row for the same person
// and role; a summarize row sits beside the chat one.
func TestChatDefaultChoiceShape(t *testing.T) {
	e := newDefaultsEnv(t)
	long := strings.Repeat("ü", 120)
	e.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 9)`, defOwn, long)

	requireAnswer(t, "PUT route", e.do(t, http.MethodPut, "/api/chat/default", `{"route_id":"`+defRoute+`"}`), http.StatusOK, `{"role":"chat","route_id":"`+defRoute+`"}`)
	if got := e.saved(t, defMember, "chat"); got != "route "+defRoute {
		t.Fatalf("after the route = %s", got)
	}
	requireAnswer(t, "PUT model", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"own-1"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	var rows int
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM chat.defaults WHERE user_id = $1::uuid`, defMember).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("member rows = %d, %v", rows, err)
	}
	if got := e.saved(t, defMember, "chat"); got != "model "+defOwn+"/own-1" {
		t.Fatalf("after the model = %s", got)
	}

	const shape = `{"error":"Choose one route or one account and model."}`
	for _, body := range []string{
		``,
		`null`,
		`{}`,
		`[]`,
		`{"route_id":null}`,
		`{"route_id":""}`,
		`{"route_id":"  "}`,
		`{"route_id":21}`,
		`{"route_id":"not-a-uuid"}`,
		`{"route_id":"` + strings.ReplaceAll(defRoute, "-", "") + `"}`,
		`{"route_id":"` + defRoute + `"} {}`,
		`{"route_id":"` + defRoute + `"}` + strings.Repeat(" ", 1<<12) + `{}`,
		`{"route_id":"` + defRoute + `","account_id":"` + defOwn + `","model_id":"own-1"}`,
		`{"route_id":"` + defRoute + `","model_id":"own-1"}`,
		`{"account_id":"` + defOwn + `"}`,
		`{"model_id":"own-1"}`,
		`{"account_id":null,"model_id":"own-1"}`,
		`{"account_id":"` + defOwn + `","model_id":null}`,
		`{"account_id":"` + defOwn + `","model_id":""}`,
		`{"account_id":"","model_id":"own-1"}`,
		`{"role":"chat","route_id":"` + defRoute + `"}`,
		`{"role":"summarize","route_id":"` + defRoute + `"}`,
		`{"account_id":"` + defOwn + `","model_id":"own\u0007"}`,
		`{"account_id":"` + defOwn + `","model_id":"` + long + `ü"}`,
	} {
		requireAnswer(t, "PUT "+body, e.do(t, http.MethodPut, "/api/chat/default", body), http.StatusBadRequest, shape)
		if got := e.saved(t, defMember, "chat"); got != "model "+defOwn+"/own-1" {
			t.Fatalf("after PUT %s the row = %s", body, got)
		}
	}
	// A DELETE whose body cannot be read clears nothing.
	cut := httptest.NewRequest(http.MethodDelete, "/api/chat/default", iotest.ErrReader(errors.New("connection reset")))
	cut.AddCookie(e.cookie)
	cutRec := httptest.NewRecorder()
	e.brain.Handler().ServeHTTP(cutRec, cut)
	requireAnswer(t, "DELETE with an unreadable body", cutRec, http.StatusBadRequest, `{"error":"Send an empty request to clear the chat default."}`)
	if got := e.saved(t, defMember, "chat"); got != "model "+defOwn+"/own-1" {
		t.Fatalf("after the unreadable DELETE the row = %s", got)
	}
	requireAnswer(t, "PUT 120 runes", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"`+long+`"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"`+long+`"}`)

	// The table refuses what the API refuses, as the person themself.
	for _, tc := range []struct {
		name, sql string
		args      []any
		state     string
	}{
		{"mixed", `INSERT INTO chat.defaults (user_id, role, route_id, account_id, model_id) VALUES ($1::uuid, 'chat', $2::uuid, $3::uuid, 'own-1')`, []any{defAdmin, defInstall, defWorkspace}, "23514"},
		{"route and model", `INSERT INTO chat.defaults (user_id, role, route_id, model_id) VALUES ($1::uuid, 'chat', $2::uuid, 'own-1')`, []any{defAdmin, defInstall}, "23514"},
		{"account only", `INSERT INTO chat.defaults (user_id, role, account_id) VALUES ($1::uuid, 'chat', $2::uuid)`, []any{defAdmin, defWorkspace}, "23514"},
		{"model only", `INSERT INTO chat.defaults (user_id, role, model_id) VALUES ($1::uuid, 'chat', 'own-1')`, []any{defAdmin}, "23514"},
		{"empty model", `INSERT INTO chat.defaults (user_id, role, account_id, model_id) VALUES ($1::uuid, 'chat', $2::uuid, '')`, []any{defAdmin, defWorkspace}, "23514"},
		{"121-rune model", `INSERT INTO chat.defaults (user_id, role, account_id, model_id) VALUES ($1::uuid, 'chat', $2::uuid, $3)`, []any{defAdmin, defWorkspace, long + "ü"}, "23514"},
		{"nothing", `INSERT INTO chat.defaults (user_id, role) VALUES ($1::uuid, 'chat')`, []any{defAdmin}, "23514"},
		{"summarize", `INSERT INTO chat.defaults (user_id, role, route_id) VALUES ($1::uuid, 'summarize', $2::uuid)`, []any{defAdmin, defInstall}, ""},
		{"other role", `INSERT INTO chat.defaults (user_id, role, route_id) VALUES ($1::uuid, 'reply', $2::uuid)`, []any{defAdmin, defInstall}, "23514"},
		{"second summarize row", `INSERT INTO chat.defaults (user_id, role, route_id) VALUES ($1::uuid, 'summarize', $2::uuid)`, []any{defAdmin, defRoute}, "23505"},
		{"second chat row", `INSERT INTO chat.defaults (user_id, role, route_id) VALUES ($1::uuid, 'chat', $2::uuid)`, []any{defMember, defRoute}, "23505"},
	} {
		user := tc.args[0].(string)
		if _, err := e.asApp(t, user, tc.sql, tc.args...); sqlState(err) != tc.state {
			t.Fatalf("%s = %v, want %s", tc.name, err, tc.state)
		}
	}
	if got := e.saved(t, defAdmin, "chat"); got != "none" {
		t.Fatalf("admin chat row after the refused inserts = %s", got)
	}
	if got := e.saved(t, defAdmin, "summarize"); got != "route "+defInstall {
		t.Fatalf("admin summarize row = %s", got)
	}

	// The chat DELETE clears only the caller's chat row.
	if rec := e.do(t, http.MethodDelete, "/api/chat/default", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM chat.defaults WHERE user_id = $1::uuid`, defMember).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("member rows after the clear = %d, %v", rows, err)
	}
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM chat.defaults`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows after the clear = %d, %v", rows, err)
	}
	if got := e.saved(t, defAdmin, "summarize"); got != "route "+defInstall {
		t.Fatalf("admin summarize row after the member's clear = %s", got)
	}
}

// TestChatDefaultRequiresUsableChoice: only a model or a route the person can
// use for chat now is saved. Another person's account, a missing one, a
// model that is not chat, retired or on an offline account, a missing,
// stream or hop-less route, and for a manager and an admin an account or a
// route they manage but may not use, are each refused before any write.
func TestChatDefaultRequiresUsableChoice(t *testing.T) {
	e := newDefaultsEnv(t)
	const (
		model = `{"error":"You cannot use that model for chat."}`
		route = `{"error":"You cannot use that route for chat."}`
	)
	requireAnswer(t, "own model", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"own-1"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	requireAnswer(t, "own route", e.do(t, http.MethodPut, "/api/chat/default", `{"route_id":"`+defRoute+`"}`), http.StatusOK, `{"role":"chat","route_id":"`+defRoute+`"}`)
	for _, tc := range []struct{ name, body, want string }{
		{"another person's account", `{"account_id":"` + defOther + `","model_id":"other-1"}`, model},
		{"a missing account", `{"account_id":"` + defMissing + `","model_id":"own-1"}`, model},
		{"a model the account does not list", `{"account_id":"` + defOwn + `","model_id":"team-1"}`, model},
		{"an embedding model", `{"account_id":"` + defOwn + `","model_id":"embed-1"}`, model},
		{"a retired model", `{"account_id":"` + defOwn + `","model_id":"own-old"}`, model},
		{"an offline account", `{"account_id":"` + defOffline + `","model_id":"offline-1"}`, model},
		{"a missing route", `{"route_id":"` + defMissingRoute + `"}`, route},
		{"another person's route", `{"route_id":"` + defTheirsRoute + `"}`, route},
		{"a stream route", `{"route_id":"` + defStreamRoute + `"}`, route},
		{"a route with no usable hop", `{"route_id":"` + defDeadRoute + `"}`, route},
	} {
		requireAnswer(t, tc.name, e.do(t, http.MethodPut, "/api/chat/default", tc.body), http.StatusBadRequest, tc.want)
		if got := e.saved(t, defMember, "chat"); got != "route "+defRoute {
			t.Fatalf("after %s the row = %s", tc.name, got)
		}
	}
	for _, user := range []string{defManager, defAdmin} {
		cookie := e.cookies[user]
		requireAnswer(t, "workspace model as "+user, e.send(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defWorkspace+`","model_id":"workspace-1"}`, cookie, ""), http.StatusOK, `{"role":"chat","account_id":"`+defWorkspace+`","model_id":"workspace-1"}`)
		requireAnswer(t, "managed account as "+user, e.send(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defManaged+`","model_id":"managed-1"}`, cookie, ""), http.StatusBadRequest, model)
		requireAnswer(t, "managed route as "+user, e.send(t, http.MethodPut, "/api/chat/default", `{"route_id":"`+defManagedRoute+`"}`, cookie, ""), http.StatusBadRequest, route)
		if got := e.saved(t, user, "chat"); got != "model "+defWorkspace+"/workspace-1" {
			t.Fatalf("row of %s after the managed refusals = %s", user, got)
		}
	}
}

// TestStoredRouteExhaustionFailsReply: a saved route whose one hop fails
// before any output fails the reply after that one call. The installed
// route's account would answer but is never called or billed.
func TestStoredRouteExhaustionFailsReply(t *testing.T) {
	e := newDefaultsEnv(t)
	e.exec(t, `UPDATE gateway.route_links SET provider_account_id = $1::uuid, model = 'team-1' WHERE route_id = $2::uuid`, defTeam, defInstall)
	requireAnswer(t, "PUT route", e.do(t, http.MethodPut, "/api/chat/default", `{"route_id":"`+defRoute+`"}`), http.StatusOK, `{"role":"chat","route_id":"`+defRoute+`"}`)
	e.adapter.script(map[string]domain.FailureClass{"own-1": domain.ClassOverloaded})
	chatID := e.say(t, `{"body":"hi"}`)
	if state := e.ended(t, chatID); state != "failed" {
		t.Fatalf("run state = %s, want failed", state)
	}
	var status string
	if err := e.owner.QueryRow(e.ctx, `SELECT status FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant'`, chatID).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("assistant line status = %q, %v", status, err)
	}
	bodies := e.tap.take()
	if len(bodies) != 1 {
		t.Fatalf("gateway streams = %d %q, want 1", len(bodies), bodies)
	}
	var frames []string
	for _, line := range strings.Split(strings.TrimSpace(bodies[0]), "\n") {
		var f map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("frame %q: %v", line, err)
		}
		for k, v := range f {
			frames = append(frames, k+" "+string(v))
		}
	}
	want := []string{
		`attempt {"failed_model":"own-1","failure_class":"overloaded","next_model":""}`,
		`error {"failure_class":"overloaded","model":"own-1","message":"the provider was overloaded"}`,
	}
	if !slices.Equal(frames, want) {
		t.Fatalf("frames = %q, want %q", frames, want)
	}
	if calls := e.adapter.take(); !slices.Equal(calls, []string{"k11/own-1"}) {
		t.Fatalf("provider calls = %q, want [k11/own-1]", calls)
	}
	var ledger []string
	rows, err := e.owner.Query(e.ctx, `
		SELECT route || ' ' || provider_account_id::text || '/' || model || '@' || link_position || ' ' || failure_class
		FROM gateway.ledger WHERE source = 'chat' AND source_id = $1::uuid ORDER BY at, id`, chatID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		ledger = append(ledger, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"mine " + defOwn + "/own-1@1 overloaded"}; !slices.Equal(ledger, want) {
		t.Fatalf("ledger = %q, want %q", ledger, want)
	}
	var elsewhere int
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM gateway.ledger WHERE provider_account_id <> $1::uuid`, defOwn).Scan(&elsewhere); err != nil || elsewhere != 0 {
		t.Fatalf("ledger rows on other accounts = %d, %v", elsewhere, err)
	}
}

// TestStaleStoredChoiceFallsBack: a saved model on an account switched off
// after the save, and another person's model saved while shared and then
// made private, are each skipped with a notice that names no model, the
// installed route serves the reply, and the saved row stays for its owner.
func TestStaleStoredChoiceFallsBack(t *testing.T) {
	e := newDefaultsEnv(t)
	requireAnswer(t, "PUT model", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"own-1"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	e.exec(t, `UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, defOwn)
	got := e.reply(t)
	if want := (served{state: "done", model: "workspace-1", rows: 1, position: 1, account: defWorkspace, user: defMember, class: "", lineModel: "workspace-1"}); got != want {
		t.Fatalf("stale reply = %+v, want %+v", got, want)
	}
	if calls := e.adapter.take(); !slices.Equal(calls, []string{"k13/workspace-1"}) {
		t.Fatalf("provider calls = %q", calls)
	}
	bodies := e.tap.take()
	if len(bodies) != 1 || !strings.HasPrefix(bodies[0], `{"attempt":{"failed_model":"","failure_class":"model_access","next_model":"workspace-1"}}`+"\n") {
		t.Fatalf("streams = %q", bodies)
	}
	if got := e.saved(t, defMember, "chat"); got != "model "+defOwn+"/own-1" {
		t.Fatalf("saved row after the stale reply = %s", got)
	}

	// Another person's model saved while shared with everyone, then made
	// private again: the installed route's team model serves, account 15 is
	// never called or billed, and the saved row stays.
	e.exec(t, `UPDATE gateway.route_links SET provider_account_id = $1::uuid, model = 'team-1' WHERE route_id = $2::uuid`, defTeam, defInstall)
	e.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'everyone' WHERE id = $1::uuid`, defOther)
	requireAnswer(t, "PUT shared model", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOther+`","model_id":"other-1"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOther+`","model_id":"other-1"}`)
	e.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, defOther)
	got = e.reply(t)
	if want := (served{state: "done", model: "team-1", rows: 1, position: 1, account: defTeam, user: defMember, class: "", lineModel: "team-1"}); got != want {
		t.Fatalf("revoked reply = %+v, want %+v", got, want)
	}
	if calls := e.adapter.take(); !slices.Equal(calls, []string{"k12/team-1"}) {
		t.Fatalf("provider calls after the revoke = %q", calls)
	}
	bodies = e.tap.take()
	if len(bodies) != 1 || !strings.HasPrefix(bodies[0], `{"attempt":{"failed_model":"","failure_class":"model_access","next_model":"team-1"}}`+"\n") {
		t.Fatalf("streams after the revoke = %q", bodies)
	}
	var billed int
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM gateway.ledger WHERE provider_account_id = $1::uuid`, defOther).Scan(&billed); err != nil || billed != 0 {
		t.Fatalf("ledger rows on account 15 = %d, %v", billed, err)
	}
	if got := e.saved(t, defMember, "chat"); got != "model "+defOther+"/other-1" {
		t.Fatalf("saved row after the revoked reply = %s", got)
	}
}

// TestPersonalChoiceAppliesOnlyToEmptyPicks: the saved model serves only a
// reply with no picks. A composer route or pin, an agent route or model,
// each keep their own target; a composer route with an agent model uses the
// composer route alone.
// After the clear, a reply with no picks is automatic again.
func TestPersonalChoiceAppliesOnlyToEmptyPicks(t *testing.T) {
	e := newDefaultsEnv(t)
	agents := map[string]string{}
	for _, a := range []struct{ name, route, model string }{
		{"Route agent", "alt", ""},
		{"Team model agent", "", "team-1"},
		{"Workspace model agent", "", "workspace-1"},
	} {
		var id string
		if err := e.owner.QueryRow(e.ctx, `
			INSERT INTO agents.agents (owner_user_id, visibility, team_ids, name, slug, default_route, default_model_provider, default_model_id)
			VALUES ($1::uuid, 'private', '{}'::uuid[], $2, lower(replace($2, ' ', '-')), NULLIF($3, ''), CASE WHEN $4 = '' THEN NULL ELSE 'openai' END, NULLIF($4, ''))
			RETURNING id::text`, defMember, a.name, a.route, a.model).Scan(&id); err != nil {
			t.Fatal(err)
		}
		agents[a.name] = id
	}
	requireAnswer(t, "PUT model", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"own-1"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	for _, tc := range []struct {
		name, body string
		want       served
	}{
		{"no picks", `{"body":"hi"}`, served{state: "done", model: "own-1", rows: 1, position: 0, account: defOwn, user: defMember, lineModel: "own-1"}},
		{"composer route", `{"body":"hi","route":"alt"}`, served{state: "done", model: "team-1", rows: 1, position: 1, account: defTeam, user: defMember, lineModel: "team-1"}},
		{"composer pin", `{"body":"hi","pin":{"account_id":"` + defWorkspace + `","model":"workspace-1"}}`, served{state: "done", model: "workspace-1", rows: 1, position: 0, account: defWorkspace, user: defMember, lineModel: "workspace-1"}},
		{"agent route", `{"body":"hi","agent_id":"` + agents["Route agent"] + `"}`, served{state: "done", model: "team-1", rows: 1, position: 1, account: defTeam, user: defMember, lineModel: "team-1"}},
		{"agent model", `{"body":"hi","agent_id":"` + agents["Team model agent"] + `"}`, served{state: "done", model: "team-1", rows: 1, position: 0, account: defTeam, user: defMember, lineModel: "team-1"}},
		{"composer route and agent model", `{"body":"hi","route":"alt","agent_id":"` + agents["Workspace model agent"] + `"}`, served{state: "done", model: "team-1", rows: 1, position: 1, account: defTeam, user: defMember, lineModel: "team-1"}},
	} {
		if got := e.replyWith(t, tc.body); got != tc.want {
			t.Fatalf("%s = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if rec := e.do(t, http.MethodDelete, "/api/chat/default", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
	if got, want := e.reply(t), (served{state: "done", model: "workspace-1", rows: 1, position: 1, account: defWorkspace, user: defMember, lineModel: "workspace-1"}); got != want {
		t.Fatalf("after the clear = %+v, want %+v", got, want)
	}
}

// noAgents finds no agent.
type noAgents struct{}

func (noAgents) Agent(context.Context, chat.Access, string) (chat.Agent, error) {
	return chat.Agent{}, chat.ErrAgentNotFound
}

// TestDefaultLookupFailsClosed: when the saved default cannot be read, an
// eligible reply's job returns the error for River to retry, the reply stays
// unfinished, and the gateway is never called. With the read back, a
// person with no row gets the automatic target. A reply worker cannot be
// built without the reader.
func TestDefaultLookupFailsClosed(t *testing.T) {
	e := newDefaultsEnv(t)
	e.exec(t, `REVOKE SELECT ON chat.defaults FROM upmo_app`)
	chatID := e.say(t, `{"body":"hi"}`)
	var (
		attempts int
		lastErr  string
	)
	deadline := time.Now().Add(15 * time.Second)
	for {
		var finished bool
		if err := e.owner.QueryRow(e.ctx, `
			SELECT COALESCE(array_length(j.errors, 1), 0), COALESCE(j.errors[array_length(j.errors, 1)]->>'error', ''),
			       EXISTS (SELECT 1 FROM chat.runs WHERE chat_id = $1::uuid AND finished_at IS NOT NULL)
			FROM platform.river_job AS j
			WHERE j.kind = 'chat_reply' AND j.args->>'chat_id' = $2`, chatID, chatID).Scan(&attempts, &lastErr, &finished); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		if attempts > 0 || finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reply job never ran")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if attempts < 1 || !strings.Contains(lastErr, "permission denied for table defaults") {
		t.Fatalf("job errors = %d, last %q, want the lookup error", attempts, lastErr)
	}
	var open, assistant, ledger int
	if err := e.owner.QueryRow(e.ctx, `
		SELECT (SELECT count(*) FROM chat.runs WHERE chat_id = $1::uuid AND finished_at IS NULL),
		       (SELECT count(*) FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant'),
		       (SELECT count(*) FROM gateway.ledger)`, chatID).Scan(&open, &assistant, &ledger); err != nil {
		t.Fatal(err)
	}
	if open != 1 || assistant != 0 || ledger != 0 {
		t.Fatalf("open runs = %d, assistant lines = %d, ledger rows = %d, want 1, 0, 0", open, assistant, ledger)
	}
	if bodies := e.tap.take(); len(bodies) != 0 {
		t.Fatalf("gateway streams = %q, want none", bodies)
	}
	if calls := e.adapter.take(); len(calls) != 0 {
		t.Fatalf("provider calls = %q, want none", calls)
	}

	e.exec(t, `GRANT SELECT ON chat.defaults TO upmo_app`)
	got := e.reply(t)
	if want := (served{state: "done", model: "workspace-1", rows: 1, position: 1, account: defWorkspace, user: defMember, lineModel: "workspace-1"}); got != want {
		t.Fatalf("with no row = %+v, want %+v", got, want)
	}

	if err := chat.AddReplyWorker(river.NewWorkers(), chat.ReplyDeps{Agents: noAgents{}}); err == nil || err.Error() != "chat: reply worker needs a default reader" {
		t.Fatalf("worker without a default reader = %v", err)
	}
}

// committed lists the committed chat default events of the person as
// action:changes, oldest first.
func (e *defaultsEnv) committed(t *testing.T, user string) []string {
	t.Helper()
	rows, err := e.owner.Query(e.ctx, `
		SELECT action || ' ' || target_type || '/' || target_id || ' ' || changes::text
		FROM (
			SELECT id, occurred_at, action, outcome, target_type, target_id, changes FROM audit.pending
			UNION
			SELECT id, occurred_at, action, outcome, target_type, target_id, changes FROM audit.events
		) AS e
		WHERE action LIKE 'chat.default%' AND outcome = 'success' AND target_id = $1
		ORDER BY occurred_at, id`, user)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func actionsOf(events []string) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		out[i], _, _ = strings.Cut(ev, " ")
	}
	return out
}

// TestChatDefaultAuditIsAtomic: a change and its audit event commit together.
// Saving the same value again and clearing with no row record nothing. When
// the audit write fails the change rolls back. Two identical saves at once
// leave one row and one event; a save and a clear at once end in the state
// their committed events say.
func TestChatDefaultAuditIsAtomic(t *testing.T) {
	e := newDefaultsEnv(t)
	put := func(body string) int {
		return e.do(t, http.MethodPut, "/api/chat/default", body).Code
	}
	own := `{"account_id":"` + defOwn + `","model_id":"own-1"}`
	mine := `{"route_id":"` + defRoute + `"}`
	if put(own) != http.StatusOK || put(own) != http.StatusOK || put(mine) != http.StatusOK {
		t.Fatal("set, duplicate or replace was not 200")
	}

	e.exec(t, `
		CREATE FUNCTION public.refuse_default_audit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.action LIKE 'chat.default%' AND NEW.outcome = 'success' THEN
				RAISE EXCEPTION 'audit refused';
			END IF;
			RETURN NEW;
		END $$`)
	e.exec(t, `CREATE TRIGGER refuse_default_audit BEFORE INSERT ON audit.pending FOR EACH ROW EXECUTE FUNCTION public.refuse_default_audit()`)
	requireAnswer(t, "PUT with the audit refused", e.do(t, http.MethodPut, "/api/chat/default", own), http.StatusInternalServerError, `{"error":"Could not save your chat default."}`)
	requireAnswer(t, "DELETE with the audit refused", e.do(t, http.MethodDelete, "/api/chat/default", ""), http.StatusInternalServerError, `{"error":"Could not clear your chat default."}`)
	if got := e.saved(t, defMember, "chat"); got != "route "+defRoute {
		t.Fatalf("row after the refused audit = %s", got)
	}
	e.exec(t, `DROP TRIGGER refuse_default_audit ON audit.pending`)

	if rec := e.do(t, http.MethodDelete, "/api/chat/default", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("clear = %d", rec.Code)
	}
	if rec := e.do(t, http.MethodDelete, "/api/chat/default", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("clear with no row = %d", rec.Code)
	}
	events := e.committed(t, defMember)
	if got, want := actionsOf(events), []string{"chat.default_set", "chat.default_set", "chat.default_clear"}; !slices.Equal(got, want) {
		t.Fatalf("committed = %q, want %q", events, want)
	}
	for _, ev := range events {
		if !strings.Contains(ev, " chat_default/"+defMember+" ") {
			t.Fatalf("event target = %q", ev)
		}
	}

	race := func(reqs ...func() int) []int {
		codes := make([]int, len(reqs))
		var wg sync.WaitGroup
		for i, req := range reqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = req()
			}()
		}
		wg.Wait()
		return codes
	}
	drop := func() int {
		req := httptest.NewRequest(http.MethodDelete, "/api/chat/default", nil)
		req.AddCookie(e.cookie)
		rec := httptest.NewRecorder()
		e.brain.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	save := func(body string) func() int {
		return func() int {
			req := httptest.NewRequest(http.MethodPut, "/api/chat/default", strings.NewReader(body))
			req.AddCookie(e.cookie)
			rec := httptest.NewRecorder()
			e.brain.Handler().ServeHTTP(rec, req)
			return rec.Code
		}
	}
	if codes := race(save(own), save(own)); !slices.Equal(codes, []int{http.StatusOK, http.StatusOK}) {
		t.Fatalf("identical saves = %v", codes)
	}
	if got := e.saved(t, defMember, "chat"); got != "model "+defOwn+"/own-1" {
		t.Fatalf("row after identical saves = %s", got)
	}
	if got := actionsOf(e.committed(t, defMember))[3:]; !slices.Equal(got, []string{"chat.default_set"}) {
		t.Fatalf("events of identical saves = %q", got)
	}

	if codes := race(save(mine), drop); !slices.Equal(codes, []int{http.StatusOK, http.StatusNoContent}) {
		t.Fatalf("save and clear = %v", codes)
	}
	last := actionsOf(e.committed(t, defMember))[4:]
	switch got := e.saved(t, defMember, "chat"); {
	case slices.Equal(last, []string{"chat.default_set", "chat.default_clear"}) && got == "none":
	case slices.Equal(last, []string{"chat.default_clear", "chat.default_set"}) && got == "route "+defRoute:
	default:
		t.Fatalf("save and clear left %s with events %q", got, last)
	}
}

// summaryLedger is one ledger row of a chat reply's round, as the owner reads it.
type summaryLedger struct {
	route, account, model, user, agent, source, sourceID, runID string
	position                                                    int
}

// summarizeRound fills one chat with a long first exchange and a short second
// one on the install's route, makes workspace-1's window small enough that
// the third line needs a summary, saves the member's summarize model, and
// says the third line (body) to an agent with no route and no model. It
// returns the round's ledger rows in order, the provider calls of the round,
// the agent and the reply.
func summarizeRound(t *testing.T, e *defaultsEnv, body func(agentID string) string) (rows []summaryLedger, calls []string, agentID, replyID, chatID string) {
	t.Helper()
	chatID = e.say(t, `{"body":"`+strings.Repeat("a", 30000)+`"}`)
	if state := e.ended(t, chatID); state != "done" {
		t.Fatalf("first reply = %s", state)
	}
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chatID, `{"body":"second"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("second line = %d %s", rec.Code, rec.Body.String())
	}
	if state := e.ended(t, chatID); state != "done" {
		t.Fatalf("second reply = %s", state)
	}
	var models []string
	if err := e.owner.QueryRow(e.ctx, `SELECT array_agg(model ORDER BY seq) FROM chat.lines WHERE chat_id = $1::uuid AND role = 'assistant'`, chatID).Scan(&models); err != nil || !slices.Equal(models, []string{"workspace-1", "workspace-1"}) {
		t.Fatalf("prior assistant models = %v, %v", models, err)
	}
	// 30,000 characters are 7,500 tokens: over 60 percent of 10,000.
	e.exec(t, `INSERT INTO gateway.prices (vendor, model, version, context_window) VALUES ('', 'workspace-1', 'test', 10000)`)
	requireAnswer(t, "PUT summarize", e.do(t, http.MethodPut, "/api/chat/default/summarize", `{"account_id":"`+defOwn+`","model_id":"own-1"}`),
		http.StatusOK, `{"role":"summarize","account_id":"`+defOwn+`","model_id":"own-1"}`)
	if err := e.owner.QueryRow(e.ctx, `
		INSERT INTO agents.agents (owner_user_id, visibility, team_ids, name, slug)
		VALUES ($1::uuid, 'private', '{}'::uuid[], 'Plain agent', 'plain-agent')
		RETURNING id::text`, defMember).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	e.adapter.take()
	var before int
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM gateway.ledger WHERE source_id = $1::uuid`, chatID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(t, http.MethodPost, "/api/chats/"+chatID, body(agentID)); rec.Code != http.StatusAccepted {
		t.Fatalf("third line = %d %s", rec.Code, rec.Body.String())
	}
	if state := e.ended(t, chatID); state != "done" {
		t.Fatalf("third reply = %s", state)
	}
	calls = e.adapter.take()
	if err := e.owner.QueryRow(e.ctx, `SELECT id::text FROM chat.runs WHERE chat_id = $1::uuid ORDER BY created_at DESC LIMIT 1`, chatID).Scan(&replyID); err != nil {
		t.Fatal(err)
	}
	var summary string
	if err := e.owner.QueryRow(e.ctx, `SELECT COALESCE(rolling_summary, '') FROM chat.chats WHERE id = $1::uuid`, chatID).Scan(&summary); err != nil || summary != "from own-1" {
		t.Fatalf("rolling summary = %q, %v", summary, err)
	}
	got, err := e.owner.Query(e.ctx, `
		SELECT route, link_position, COALESCE(provider_account_id::text, ''), model, COALESCE(user_id::text, ''),
		       COALESCE(agent_id::text, ''), source, COALESCE(source_id::text, ''), COALESCE(run_id::text, '')
		FROM gateway.ledger WHERE source_id = $1::uuid
		ORDER BY at OFFSET $2`, chatID, before)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	for got.Next() {
		var row summaryLedger
		if err := got.Scan(&row.route, &row.position, &row.account, &row.model, &row.user, &row.agent, &row.source, &row.sourceID, &row.runID); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := got.Err(); err != nil {
		t.Fatal(err)
	}
	return rows, calls, agentID, replyID, chatID
}

// TestSummarizeThroughTheRealBrainAndGateway is the tracer of the summarize
// default: a member saves a summarize model with PUT
// /api/chat/default/summarize, and the next reply that needs a rolling
// summary calls it first, on the install's chat route at position 0, with
// the reply's agent, person, chat and run on the ledger. The reply itself
// then runs on its own binding. With an install chat route of another name
// and a composer route, the summary still runs on the install's route.
func TestSummarizeThroughTheRealBrainAndGateway(t *testing.T) {
	t.Run("install route chat", func(t *testing.T) {
		e := newDefaultsEnv(t)
		rows, calls, agentID, replyID, chatID := summarizeRound(t, e, func(agentID string) string {
			return `{"body":"third","agent_id":"` + agentID + `"}`
		})
		want := []summaryLedger{
			{route: "chat", position: 0, account: defOwn, model: "own-1", user: defMember, agent: agentID, source: "chat", sourceID: chatID, runID: replyID},
			{route: "chat", position: 1, account: defWorkspace, model: "workspace-1", user: defMember, agent: agentID, source: "chat", sourceID: chatID, runID: replyID},
		}
		if !slices.Equal(rows, want) {
			t.Fatalf("round ledger = %+v, want %+v", rows, want)
		}
		if !slices.Equal(calls, []string{"k11/own-1", "k13/workspace-1"}) {
			t.Fatalf("provider calls = %v", calls)
		}
	})
	t.Run("install route house-chat", func(t *testing.T) {
		e := newDefaultsEnvOn(t, "house-chat")
		rows, calls, agentID, replyID, chatID := summarizeRound(t, e, func(agentID string) string {
			return `{"body":"third","route":"alt","agent_id":"` + agentID + `"}`
		})
		want := []summaryLedger{
			{route: "house-chat", position: 0, account: defOwn, model: "own-1", user: defMember, agent: agentID, source: "chat", sourceID: chatID, runID: replyID},
			{route: "alt", position: 1, account: defTeam, model: "team-1", user: defMember, agent: agentID, source: "chat", sourceID: chatID, runID: replyID},
		}
		if !slices.Equal(rows, want) {
			t.Fatalf("round ledger = %+v, want %+v", rows, want)
		}
		if !slices.Equal(calls, []string{"k11/own-1", "k12/team-1"}) {
			t.Fatalf("provider calls = %v", calls)
		}
	})
}

// TestSummarizeDefaultIsSeparateFromChat: the summarize default is saved and
// cleared on its own paths, beside the chat default and never in place of
// it. Only the signed-in person sets their own: a token caller is refused
// with or without a cookie, no cookie is 401, and each person's rows stay
// theirs. The body and usable-choice rules are the chat ones. A save and a
// clear each record one event naming the summarize role, a no-op records
// none, and a failed audit write rolls the change back.
func TestSummarizeDefaultIsSeparateFromChat(t *testing.T) {
	e := newDefaultsEnv(t)
	const path = "/api/chat/default/summarize"
	mine := `{"route_id":"` + defRoute + `"}`
	own := `{"account_id":"` + defOwn + `","model_id":"own-1"}`
	ownModel := "model " + defOwn + "/own-1"
	workspaceModel := "model " + defWorkspace + "/workspace-1"
	both := func(user string) string {
		t.Helper()
		return e.read(t, user, "chat") + " | " + e.read(t, user, "summarize")
	}

	requireAnswer(t, "PUT summarize route", e.do(t, http.MethodPut, path, mine), http.StatusOK, `{"role":"summarize","route_id":"`+defRoute+`"}`)
	requireAnswer(t, "PUT chat model", e.do(t, http.MethodPut, "/api/chat/default", own), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	var rows int
	if err := e.owner.QueryRow(e.ctx, `SELECT count(*) FROM chat.defaults WHERE user_id = $1::uuid`, defMember).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("member rows = %d, %v", rows, err)
	}
	if c, s := e.saved(t, defMember, "chat"), e.saved(t, defMember, "summarize"); c != ownModel || s != "route "+defRoute {
		t.Fatalf("member rows = chat %s, summarize %s", c, s)
	}
	if got := both(defMember); got != ownModel+" | route "+defRoute {
		t.Fatalf("member reads %s", got)
	}
	if got := both(defManager); got != "none | none" {
		t.Fatalf("manager reads %s", got)
	}

	rec := e.do(t, http.MethodDelete, path, "")
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("DELETE summarize = %d %q", rec.Code, rec.Body.String())
	}
	if c, s := e.saved(t, defMember, "chat"), e.saved(t, defMember, "summarize"); c != ownModel || s != "none" {
		t.Fatalf("after the summarize clear: chat %s, summarize %s", c, s)
	}

	for _, cookie := range []*http.Cookie{nil, e.cookie} {
		requireAnswer(t, "Bearer PUT", e.send(t, http.MethodPut, path, mine, cookie, "Bearer upmo_pat_x"), http.StatusForbidden, `{"error":"needs a signed-in person"}`)
		requireAnswer(t, "Bearer DELETE", e.send(t, http.MethodDelete, path, "", cookie, "Bearer upmo_pat_x"), http.StatusForbidden, `{"error":"needs a signed-in person"}`)
	}
	requireAnswer(t, "PUT with no cookie", e.send(t, http.MethodPut, path, mine, nil, ""), http.StatusUnauthorized, `{"error":"unauthorized"}`)
	requireAnswer(t, "DELETE with no cookie", e.send(t, http.MethodDelete, path, "", nil, ""), http.StatusUnauthorized, `{"error":"unauthorized"}`)
	requireAnswer(t, "another person's account", e.do(t, http.MethodPut, path, `{"account_id":"`+defOther+`","model_id":"other-1"}`), http.StatusBadRequest, `{"error":"You cannot use that model for chat."}`)
	requireAnswer(t, "another person's route", e.do(t, http.MethodPut, path, `{"route_id":"`+defTheirsRoute+`"}`), http.StatusBadRequest, `{"error":"You cannot use that route for chat."}`)
	requireAnswer(t, "DELETE with a body", e.do(t, http.MethodDelete, path, `{}`), http.StatusBadRequest, `{"error":"Send an empty request to clear the summarize default."}`)
	requireAnswer(t, "PUT with a role query", e.do(t, http.MethodPut, path+"?role=chat", mine), http.StatusBadRequest, `{"error":"Choose one route or one account and model."}`)
	if c, s := e.saved(t, defMember, "chat"), e.saved(t, defMember, "summarize"); c != ownModel || s != "none" {
		t.Fatalf("after the refusals: chat %s, summarize %s", c, s)
	}

	base := len(e.committed(t, defMember))
	for i, step := range []struct {
		method, body string
		status       int
	}{
		{http.MethodPut, mine, http.StatusOK},
		{http.MethodPut, mine, http.StatusOK},
		{http.MethodDelete, "", http.StatusNoContent},
		{http.MethodDelete, "", http.StatusNoContent},
	} {
		if rec := e.do(t, step.method, path, step.body); rec.Code != step.status {
			t.Fatalf("audit step %d %s = %d %s", i, step.method, rec.Code, rec.Body.String())
		}
	}
	events := e.committed(t, defMember)[base:]
	if got, want := actionsOf(events), []string{"chat.default_set", "chat.default_clear"}; !slices.Equal(got, want) {
		t.Fatalf("summarize events = %q, want %q", events, want)
	}
	for _, ev := range events {
		if !strings.Contains(ev, " chat_default/"+defMember+" ") || !strings.Contains(ev, `"summarize"`) {
			t.Fatalf("summarize event = %q", ev)
		}
	}

	for _, user := range []string{defManager, defAdmin} {
		cookie := e.cookies[user]
		requireAnswer(t, "workspace model as "+user, e.send(t, http.MethodPut, path, `{"account_id":"`+defWorkspace+`","model_id":"workspace-1"}`, cookie, ""), http.StatusOK, `{"role":"summarize","account_id":"`+defWorkspace+`","model_id":"workspace-1"}`)
		requireAnswer(t, "managed account as "+user, e.send(t, http.MethodPut, path, `{"account_id":"`+defManaged+`","model_id":"managed-1"}`, cookie, ""), http.StatusBadRequest, `{"error":"You cannot use that model for chat."}`)
		requireAnswer(t, "managed route as "+user, e.send(t, http.MethodPut, path, `{"route_id":"`+defManagedRoute+`"}`, cookie, ""), http.StatusBadRequest, `{"error":"You cannot use that route for chat."}`)
		if got := e.saved(t, user, "summarize"); got != workspaceModel {
			t.Fatalf("summarize row of %s after the managed refusals = %s", user, got)
		}
	}

	// Each person reads and changes only their own rows.
	requireAnswer(t, "PUT summarize route again", e.do(t, http.MethodPut, path, mine), http.StatusOK, `{"role":"summarize","route_id":"`+defRoute+`"}`)
	if got := both(defMember); got != ownModel+" | route "+defRoute {
		t.Fatalf("member reads %s", got)
	}
	for _, user := range []string{defManager, defAdmin} {
		if got := both(user); got != "none | "+workspaceModel {
			t.Fatalf("%s reads %s", user, got)
		}
	}
	if n, err := e.asApp(t, defMember, `UPDATE chat.defaults SET route_id = $2::uuid, account_id = NULL, model_id = NULL WHERE user_id = $1::uuid AND role = 'summarize'`, defManager, defRoute); err != nil || n != 0 {
		t.Fatalf("member UPDATE of the manager's summarize row = %d, %v", n, err)
	}
	if n, err := e.asApp(t, defMember, `DELETE FROM chat.defaults WHERE user_id = $1::uuid AND role = 'summarize'`, defAdmin); err != nil || n != 0 {
		t.Fatalf("member DELETE of the admin's summarize row = %d, %v", n, err)
	}
	for _, user := range []string{defManager, defAdmin} {
		if rec := e.send(t, http.MethodDelete, path, "", e.cookies[user], ""); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("DELETE summarize as %s = %d %q", user, rec.Code, rec.Body.String())
		}
		if got := e.saved(t, user, "summarize"); got != "none" {
			t.Fatalf("summarize row of %s after their clear = %s", user, got)
		}
		if got := e.saved(t, defMember, "summarize"); got != "route "+defRoute {
			t.Fatalf("member summarize row after the clear as %s = %s", user, got)
		}
	}
	if got := e.saved(t, defAdmin, "summarize"); got != "none" {
		t.Fatalf("admin summarize row = %s", got)
	}

	// A failed audit write rolls the change back.
	base = len(e.committed(t, defMember))
	e.exec(t, `
		CREATE FUNCTION public.refuse_default_audit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.action LIKE 'chat.default%' AND NEW.outcome = 'success' THEN
				RAISE EXCEPTION 'audit refused';
			END IF;
			RETURN NEW;
		END $$`)
	e.exec(t, `CREATE TRIGGER refuse_default_audit BEFORE INSERT ON audit.pending FOR EACH ROW EXECUTE FUNCTION public.refuse_default_audit()`)
	requireAnswer(t, "PUT with the audit refused", e.do(t, http.MethodPut, path, own), http.StatusInternalServerError, `{"error":"Could not save your summarize default."}`)
	requireAnswer(t, "DELETE with the audit refused", e.do(t, http.MethodDelete, path, ""), http.StatusInternalServerError, `{"error":"Could not clear your summarize default."}`)
	if c, s := e.saved(t, defMember, "chat"), e.saved(t, defMember, "summarize"); c != ownModel || s != "route "+defRoute {
		t.Fatalf("after the refused audit: chat %s, summarize %s", c, s)
	}
	if got := e.committed(t, defMember)[base:]; len(got) != 0 {
		t.Fatalf("events after the refused audit = %q", got)
	}
	e.exec(t, `DROP TRIGGER refuse_default_audit ON audit.pending`)
}

// TestTaskSavedDefaultReadsTheOwnersChatRow: the reader brain gives the task
// worker reads, through row security as the app role, the owner's chat
// default only: never the summarize row, never another person's row.
func TestTaskSavedDefaultReadsTheOwnersChatRow(t *testing.T) {
	e := newDefaultsEnv(t)
	read := ownerSavedDefault(chat.NewStore(e.brain.deps.App, nil))
	requireSaved := func(name, owner string, want *tasks.SavedChoice) {
		t.Helper()
		got, err := read(e.ctx, owner)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("%s = %+v, want %+v", name, got, want)
		}
	}
	requireAnswer(t, "PUT member summarize", e.do(t, http.MethodPut, "/api/chat/default/summarize", `{"route_id":"`+defRoute+`"}`), http.StatusOK, `{"role":"summarize","route_id":"`+defRoute+`"}`)
	requireSaved("member with only a summarize default", defMember, nil)

	requireAnswer(t, "PUT member chat", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"own-1"}`), http.StatusOK, `{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	requireSaved("member", defMember, &tasks.SavedChoice{AccountID: defOwn, ModelID: "own-1"})
	requireSaved("manager with no default", defManager, nil)

	manager := e.send(t, http.MethodPut, "/api/chat/default", `{"route_id":"`+defTheirsRoute+`"}`, e.cookies[defManager], "")
	requireAnswer(t, "PUT manager chat", manager, http.StatusOK, `{"role":"chat","route_id":"`+defTheirsRoute+`"}`)
	requireSaved("manager", defManager, &tasks.SavedChoice{RouteID: defTheirsRoute})
	requireSaved("member after the manager saved", defMember, &tasks.SavedChoice{AccountID: defOwn, ModelID: "own-1"})
}
