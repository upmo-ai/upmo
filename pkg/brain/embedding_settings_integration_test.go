//go:build integration

package brain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	gatewaypg "github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	embManager = "018f3b2c-7a10-7c4a-8e11-366000000001"
	embMember  = "018f3b2c-7a10-7c4a-8e11-366000000002"
	embOld     = "018f3b2c-7a10-7c4a-8e11-366000000011" // house account of the live model "old"
	embNext    = "018f3b2c-7a10-7c4a-8e11-366000000012" // the member's account, shared with everyone
	embPriced  = "018f3b2c-7a10-7c4a-8e11-366000000013" // house account on the priced vendor
	embFolder  = "018f3b2c-7a10-7c4a-8e11-366000000021"
	embSource  = "018f3b2c-7a10-7c4a-8e11-366000000022"
	embSecret  = "PROVIDER-SAID-THIS"

	embAccountText = `{"error":"Choose a house account, or one shared with everyone, that can embed text."}`
	embFailedText  = `{"error":"The test call to this model failed."}`
	embRunningText = `{"error":"A reindex is already running."}`
)

// embProvider is the provider behind every account. A chunk or a query sits on
// the axis that axis gives it for the model asked.
type embProvider struct {
	mu    sync.Mutex
	calls int
	size  int
	fail  domain.FailureClass
	hang  bool
	axis  func(model, text string) int
}

func (p *embProvider) Embed(ctx context.Context, attempt gatewayapp.Attempt, inputs []string) ([][]float32, domain.Usage, domain.FailureClass, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.hang {
		<-ctx.Done()
		return nil, domain.Usage{}, domain.ClassTransient, ctx.Err()
	}
	if p.fail != "" {
		return nil, domain.Usage{}, p.fail, errors.New(embSecret)
	}
	vectors := make([][]float32, len(inputs))
	for i, text := range inputs {
		vectors[i] = make([]float32, p.size)
		if p.size == 0 {
			continue
		}
		if p.axis != nil {
			vectors[i][p.axis(attempt.Model, text)] = 1
		} else {
			vectors[i][0] = 1
		}
	}
	return vectors, domain.Usage{Arrived: true, Input: len(inputs)}, domain.ClassOK, nil
}

// embChatter is the chat model behind every account. It keeps the prompts in
// order; answer gets the number of the call, from 1, and runs unlocked.
type embChatter struct {
	mu      sync.Mutex
	prompts []string
	answer  func(n int) (string, domain.FailureClass)
}

func (c *embChatter) Chat(_ context.Context, _ gatewayapp.Attempt, req domain.Request) (domain.ChatResult, domain.FailureClass, error) {
	c.mu.Lock()
	c.prompts = append(c.prompts, req.Messages[0].Text)
	n, answer := len(c.prompts), c.answer
	c.mu.Unlock()
	if answer == nil {
		return domain.ChatResult{}, domain.ClassTransient, errors.New("no answer set")
	}
	text, class := answer(n)
	if class != domain.ClassOK {
		return domain.ChatResult{}, class, errors.New(embSecret)
	}
	return domain.ChatResult{Text: text, Usage: domain.Usage{Arrived: true, Input: 10, Output: 5}}, domain.ClassOK, nil
}

// embLog is a log two servers write to.
type embLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *embLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *embLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// embRig is the whole brain and the signed gateway handler on one database,
// with model "old" live.
type embRig struct {
	owner                  *pgxpool.Pool
	brain                  *App
	provider               *embProvider
	chat                   *embChatter
	log                    *embLog
	client                 knowledge.EmbedClient
	manager, stale, member *http.Cookie
}

func newEmbRig(t *testing.T) *embRig {
	t.Helper()
	return newEmbRigWithEmbedHook(t, nil)
}

func newEmbRigWithEmbedHook(t *testing.T, after func(*embRig, []string, int)) *embRig {
	t.Helper()
	ctx := t.Context()
	r := &embRig{owner: pgtest.New(t), provider: &embProvider{size: 1024}, chat: &embChatter{}, log: &embLog{}}
	if err := brainops.MigrateAll(ctx, r.owner); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct{ id, role string }{{embManager, "owner"}, {embMember, "member"}} {
		r.exec(t, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, $2 || '@example.test', sha256(convert_to($2, 'UTF8')), 'test', $2, (SELECT id FROM identity.roles WHERE key = $2), now())`, p.id, p.role)
	}
	for _, a := range []struct{ id, owner, name, adapter, baseURL, plan string }{
		{embOld, "", "old", "fake", "", "subscription"},
		{embNext, embMember, "next", "fake", "", "subscription"},
		{embPriced, "", "priced", "openai_compat", "https://api.openai.com", "metered"},
	} {
		r.exec(t, `
			INSERT INTO gateway.provider_accounts (id, owner_user_id, name, adapter, base_url, credential_ref, plan_kind, house, visibility)
			VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $3, $6, $2 = '', 'everyone')`, a.id, a.owner, a.name, a.adapter, a.baseURL, a.plan)
		r.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 1)`, a.id, a.name)
	}
	pgtest.SetEmbeddingModel(t, r.owner, embOld, "old")

	log := slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	store := gatewaypg.Store{Pool: pgtest.Login(t, r.owner, "upmo_gateway")}
	mux := http.NewServeMux()
	httpapi.Handler{Log: log, Dispatch: gatewayapp.Dispatch{
		Routes: store, Workspace: store, Ledger: store, Limits: store, Prices: store, Log: log,
		Secrets: gatewaySecrets{"old": "k", "next": "k", "priced": "k"},
		Embed:   map[string]gatewayapp.Embedder{domain.AdapterFake: r.provider},
		Chat:    map[string]gatewayapp.Chatter{domain.AdapterFake: r.chat},
	}}.Mount(mux)
	key := serviceKey(t, 'e')
	derived, err := svcsig.ParseAudienceKey(key, svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceGateway, 1<<20, mux)
	if err != nil {
		t.Fatal(err)
	}
	handler := signed
	if after != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasSuffix(req.URL.Path, "/Embed") {
				signed.ServeHTTP(w, req)
				return
			}
			// Hold the real reply until the test has crossed the embed with a model switch.
			var body bytes.Buffer
			req.Body = io.NopCloser(io.TeeReader(req.Body, &body))
			rec := httptest.NewRecorder()
			signed.ServeHTTP(rec, req)
			var in struct{ Inputs []string }
			if err := json.Unmarshal(body.Bytes(), &in); err != nil {
				t.Error(err)
			}
			after(r, in.Inputs, rec.Code)
			w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		})
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	if r.client, err = knowledge.OpenEmbedder(server.URL, key, true, ""); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: key, ChatRoute: "chat", TaskWorkers: 1,
	}
	withWorker(t, r.owner, &cfg)
	if r.brain, err = New(ctx, cfg, servingPools(t, r.owner), WithLogger(log)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.brain.Close)
	session := func(id string) *http.Cookie {
		uid, err := identity.ParseUserID(id)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := identity.Sessions(r.owner, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	}
	r.stale = session(embManager)
	r.exec(t, `UPDATE identity.sessions SET signed_in_at = now() - interval '1 day'`)
	r.manager, r.member = session(embManager), session(embMember)
	return r
}

func (r *embRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.owner.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (r *embRig) call(t *testing.T, who *http.Cookie, method, path, account, model string) (int, string) {
	t.Helper()
	body := ""
	if method != http.MethodGet {
		raw, err := json.Marshal(map[string]string{"account_id": account, "model": model})
		if err != nil {
			t.Fatal(err)
		}
		body = string(raw)
	}
	req := httptest.NewRequest(method, "/api/settings/embedding"+path, strings.NewReader(body))
	if who != nil {
		req.AddCookie(who)
	}
	rec := httptest.NewRecorder()
	r.brain.Handler().ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func (r *embRig) want(t *testing.T, who *http.Cookie, method, path, account, model string, status int, body string) {
	t.Helper()
	if got, text := r.call(t, who, method, path, account, model); got != status || (body != "" && text != body) {
		t.Fatalf("%s %q %s/%s = %d %s, want %d %s", method, path, account, model, got, text, status, body)
	}
}

// untouched fails when a refused change left a run, an event or another model.
func (r *embRig) untouched(t *testing.T) {
	t.Helper()
	var runs, events int
	var account, model string
	if err := r.owner.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM gateway.embedding_reindex),
		       (SELECT count(*) FROM audit.pending WHERE action = 'embedding.update' AND outcome = 'success'),
		       embed_account_id::text, embed_model FROM identity.workspace WHERE id`).Scan(&runs, &events, &account, &model); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || events != 0 || account != embOld || model != "old" {
		t.Fatalf("after a refusal: runs %d, events %d, setting %s %s; want none and the old setting", runs, events, account, model)
	}
}

type embSetting struct {
	Account *struct {
		ID, Label string
		House     bool
	} `json:"account"`
	Model     string `json:"model"`
	CanChange bool   `json:"can_change"`
	Reindex   *struct {
		State     string `json:"state"`
		AccountID string `json:"account_id"`
		Model     string `json:"model"`
	} `json:"reindex"`
}

func readEmbSetting(t *testing.T, body string) embSetting {
	t.Helper()
	var out embSetting
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return out
}

// UPM-366 1.a and 1.b.
func TestEmbeddingSettingAccess(t *testing.T) {
	r := newEmbRig(t)
	for _, route := range [][2]string{{http.MethodGet, ""}, {http.MethodPut, ""}, {http.MethodPost, "/estimate"}} {
		r.want(t, nil, route[0], route[1], embNext, "next", http.StatusUnauthorized, "")
	}
	r.want(t, r.member, http.MethodPut, "", embNext, "next", http.StatusForbidden, `{"error":"forbidden"}`)
	r.want(t, r.member, http.MethodPost, "/estimate", embNext, "next", http.StatusForbidden, `{"error":"forbidden"}`)
	// The refusal comes before the input is judged.
	r.want(t, r.member, http.MethodPut, "", strings.Repeat("x", 65<<10), "next", http.StatusForbidden, `{"error":"forbidden"}`)
	r.want(t, r.member, http.MethodPost, "/estimate", strings.Repeat("x", 65<<10), "next", http.StatusForbidden, `{"error":"forbidden"}`)
	r.want(t, r.manager, http.MethodPut, "", strings.Repeat("x", 65<<10), "next", http.StatusBadRequest, `{"error":"bad request"}`)
	r.want(t, r.stale, http.MethodPut, "", embNext, "next", http.StatusForbidden, `{"error":"sign in again"}`)
	r.want(t, r.stale, http.MethodPost, "/estimate", embNext, "next", http.StatusOK, "")
	r.untouched(t)
	if r.provider.calls != 0 {
		t.Fatalf("provider calls = %d, want 0", r.provider.calls)
	}

	r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusAccepted, "")
	_, body := r.call(t, r.member, http.MethodGet, "", "", "")
	got := readEmbSetting(t, body)
	if got.CanChange || got.Reindex != nil || got.Model != "old" || got.Account == nil || got.Account.ID != embOld || got.Account.Label != "old" || !got.Account.House {
		t.Fatalf("member reads %s, want the old model and no reindex", body)
	}
	_, body = r.call(t, r.manager, http.MethodGet, "", "", "")
	if got = readEmbSetting(t, body); !got.CanChange || got.Reindex == nil || got.Reindex.State != "running" {
		t.Fatalf("manager reads %s, want can_change and a running reindex", body)
	}
}

// UPM-366 2.a and 2.b.
func TestEmbeddingSettingWrongSize(t *testing.T) {
	r := newEmbRig(t)
	r.provider.size = 1536
	r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusUnprocessableEntity, `{"error":"This model returns 1536 numbers per vector. Upmo needs 1024 or fewer."}`)
	r.untouched(t)
	r.provider.size = 0
	r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusUnprocessableEntity, `{"error":"The test embedding is not usable."}`)
	r.untouched(t)
	r.provider.size = 1024
	for _, class := range []domain.FailureClass{domain.ClassCredential, domain.ClassTransient} {
		r.provider.fail = class
		before := r.provider.calls
		r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusUnprocessableEntity, embFailedText)
		if r.provider.calls != before+1 {
			t.Fatalf("%s: provider calls = %d, want one", class, r.provider.calls-before)
		}
		r.untouched(t)
	}
	r.provider.fail, r.provider.hang = "", true
	started := time.Now()
	r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusUnprocessableEntity, embFailedText)
	if took := time.Since(started); took > 15*time.Second {
		t.Fatalf("a silent provider took %s, want under 15 s", took)
	}
	r.untouched(t)
	if strings.Contains(r.log.String(), embSecret) {
		t.Fatalf("the provider's text is in the log:\n%s", r.log)
	}
}

// UPM-366 3.a and 3.b.
func TestEmbeddingSettingStarts(t *testing.T) {
	r := newEmbRig(t)
	r.provider.size = 768
	status, body := r.call(t, r.manager, http.MethodPut, "", embNext, " next ")
	got := readEmbSetting(t, body)
	if status != http.StatusAccepted || got.Model != "old" || got.Account == nil || got.Account.ID != embOld ||
		got.Reindex == nil || got.Reindex.State != "running" || got.Reindex.AccountID != embNext || got.Reindex.Model != "next" {
		t.Fatalf("PUT = %d %s, want 202, the old setting and a run to next", status, body)
	}
	var actor, fromAccount, toAccount, fromModel, toModel string
	if err := r.owner.QueryRow(t.Context(), `
		SELECT actor_id::text, changes #>> '{values,account_id,from}', changes #>> '{values,account_id,to}',
		       changes #>> '{values,model,from}', changes #>> '{values,model,to}'
		FROM audit.pending WHERE action = 'embedding.update'`).Scan(&actor, &fromAccount, &toAccount, &fromModel, &toModel); err != nil {
		t.Fatal(err)
	}
	if want := []string{embManager, embOld, embNext, "old", "next"}; !slices.Equal([]string{actor, fromAccount, toAccount, fromModel, toModel}, want) {
		t.Fatalf("event = %s %s %s %s %s, want %v", actor, fromAccount, toAccount, fromModel, toModel, want)
	}
	calls := r.provider.calls
	r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusConflict, embRunningText)
	if r.provider.calls != calls {
		t.Fatalf("a second change made %d provider calls, want 0", r.provider.calls-calls)
	}
}

// UPM-366 3.c.
func TestEmbeddingSettingAccount(t *testing.T) {
	for name, tc := range map[string]struct{ change, account string }{
		"private":      {`UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, embNext},
		"own private":  {`UPDATE gateway.provider_accounts SET visibility = 'private', owner_user_id = '` + embManager + `' WHERE id = $1::uuid`, embNext},
		"team":         {`UPDATE gateway.provider_accounts SET visibility = 'team', team_ids = ARRAY[gen_random_uuid()] WHERE id = $1::uuid`, embNext},
		"disabled":     {`UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, embNext},
		"unknown":      {`DELETE FROM gateway.provider_accounts WHERE id = $1::uuid`, embNext},
		"cannot embed": {`UPDATE gateway.provider_accounts SET adapter = 'anthropic' WHERE id = $1::uuid`, embNext},
		"retired":      {`UPDATE gateway.provider_models SET retired = true WHERE account_id = $1::uuid`, embNext},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEmbRig(t)
			r.exec(t, tc.change, tc.account)
			r.want(t, r.manager, http.MethodPut, "", tc.account, "next", http.StatusUnprocessableEntity, embAccountText)
			r.want(t, r.manager, http.MethodPost, "/estimate", tc.account, "next", http.StatusUnprocessableEntity, embAccountText)
			if r.provider.calls != 0 {
				t.Fatalf("provider calls = %d, want 0", r.provider.calls)
			}
			r.untouched(t)
		})
	}
	t.Run("not listed", func(t *testing.T) {
		r := newEmbRig(t)
		r.want(t, r.manager, http.MethodPut, "", embNext, strings.Repeat("é", 120), http.StatusAccepted, "")
	})
	t.Run("bad input", func(t *testing.T) {
		r := newEmbRig(t)
		r.want(t, r.manager, http.MethodPut, "", "x", "next", http.StatusUnprocessableEntity, "")
		r.want(t, r.manager, http.MethodPut, "", embNext, " ", http.StatusUnprocessableEntity, "")
		r.want(t, r.manager, http.MethodPut, "", embNext, strings.Repeat("é", 121), http.StatusUnprocessableEntity, "")
		r.untouched(t)
	})
}

// seedEmbText stores one source with two chunks of its live revision.
func (r *embRig) seedEmbText(t *testing.T, bodies ...string) {
	t.Helper()
	r.exec(t, `INSERT INTO knowledge.folders (id, owner_user_id, visibility, name) VALUES ($1::uuid, $2::uuid, 'private', 'tea')`, embFolder, embMember)
	r.exec(t, `
		INSERT INTO knowledge.sources (id, folder_id, title, body, sha256, revision, updated_at)
		VALUES ($1::uuid, $2::uuid, 'tea', 'tea', decode(repeat('ab', 32), 'hex'), 2, now())`, embSource, embFolder)
	for i, body := range bodies {
		vector := make([]string, 1024)
		for j := range vector {
			vector[j] = "0"
		}
		vector[i+1] = "1"
		r.exec(t, `
			INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, context_prefix, embedding, embedding_model)
			VALUES ($1::uuid, $2::uuid, 2, $3, $4, '', $5::halfvec(1024), 'old')`, embSource, embFolder, i, body, "["+strings.Join(vector, ",")+"]")
	}
}

// UPM-366 4.a and 4.b.
func TestEmbeddingEstimate(t *testing.T) {
	r := newEmbRig(t)
	r.seedEmbText(t, "alpha", "beta")
	r.exec(t, `
		INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, context_prefix)
		VALUES ($1::uuid, $2::uuid, 1, 0, 'gone', 'About tea')`, embSource, embFolder)
	for i, who := range []string{embManager, embMember} {
		r.exec(t, `
			INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, invalid_at, last_confirmed_at, source_kind, source_id, source_seq, created_at)
			VALUES ($1::uuid, 'user', $2, sha256(convert_to($2, 'UTF8')), now(), CASE WHEN $3 THEN now() END, now(), 'person', $1::uuid, 0, now())`,
			who, strings.Repeat("é", 5000), i == 0)
	}
	// alpha, beta, "About tea\ngone", and the first 4000 two-byte letters of
	// each fact: 5 + 4 + 14 + 16000 = 16023 bytes, so 4006 tokens.
	r.exec(t, `INSERT INTO gateway.prices (vendor, model, version, input_usd_per_mtok) VALUES ('openai', 'priced', 'v', 1000)`)
	estimate := func(account, model string, wantCost any, wantSource string) {
		t.Helper()
		status, body := r.call(t, r.manager, http.MethodPost, "/estimate", account, model)
		var got map[string]any
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK || got["chunks"] != 3.0 || got["facts"] != 2.0 || got["tokens"] != 4006.0 ||
			got["cost_micro_usd"] != wantCost || got["cost_source"] != wantSource || got["account"].(map[string]any)["id"] != account {
			t.Fatalf("estimate = %d %s, want 3 chunks, 2 facts, 4006 tokens, cost %v from %q", status, body, wantCost, wantSource)
		}
	}
	estimate(embPriced, "priced", 4006000.0, "models_dev")
	r.exec(t, `INSERT INTO gateway.price_overrides (account_id, model, input_micro_usd_per_mtok, updated_by) VALUES ($1::uuid, 'priced', 2000000000, $2::uuid)`, embPriced, embManager)
	estimate(embPriced, "priced", 8012000.0, "override")
	r.exec(t, `DELETE FROM gateway.price_overrides`)
	r.exec(t, `DELETE FROM gateway.prices WHERE model = 'priced'`)
	// No price for the model: the vendor's highest rate, as billing does, and
	// nothing at all for a vendor with no prices.
	r.exec(t, `INSERT INTO gateway.prices (vendor, model, version, input_usd_per_mtok) VALUES ('openai', 'dearest', 'v', 3000)`)
	estimate(embPriced, "priced", 12018000.0, "estimate")
	r.exec(t, `UPDATE gateway.provider_accounts SET base_url = 'https://embed.example.test' WHERE id = $1::uuid`, embPriced)
	estimate(embPriced, "priced", nil, "unknown")
	estimate(embNext, "next", nil, "")
	r.untouched(t)
	if r.provider.calls != 0 {
		t.Fatalf("provider calls = %d, want 0", r.provider.calls)
	}

	tx, err := r.brain.deps.App.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', 'agent:view', true)`, embMember); err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	if _, err := tx.Exec(t.Context(), `SELECT * FROM gateway.embedding_reindex_size()`); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("size without settings:manage = %v, want 42501", err)
	}
	for _, role := range []string{"upmo_gateway", "upmo_runner"} {
		var may bool
		if err := r.owner.QueryRow(t.Context(), `SELECT has_function_privilege($1, 'gateway.embedding_reindex_size()', 'EXECUTE')`, role).Scan(&may); err != nil || may {
			t.Fatalf("%s may run the size function: %v %v, want false", role, may, err)
		}
	}
}

// UPM-366 6.a: search uses the old vectors until the job has switched.
func TestEmbeddingSettingEndToEnd(t *testing.T) {
	r := newEmbRig(t)
	r.seedEmbText(t, "alpha", "beta")
	// The query is near alpha in the old model and near beta in the new one.
	r.provider.axis = func(model, text string) int {
		if text == "alpha" || (text == "drink" && model == "old") {
			return 1
		}
		return 2
	}
	top := func() string {
		t.Helper()
		hits, err := knowledge.Search(t.Context(), knowledge.NewStore(r.brain.deps.App, nil), r.client.For(embMember), nil,
			knowledge.Access{UserID: embMember, Allow: "folder:view"}, embFolder, "drink")
		if err != nil || len(hits) == 0 {
			t.Fatalf("search = %v %v, want a hit", hits, err)
		}
		return hits[0].Body
	}
	r.want(t, r.manager, http.MethodPut, "", embNext, "next", http.StatusAccepted, "")
	if got := top(); got != "alpha" {
		t.Fatalf("before the switch search finds %q, want alpha", got)
	}
	if err := brainops.RunEmbeddingReindex(t.Context(), brainops.EmbeddingReindexDeps{Owner: r.owner, Embedder: r.client.Reindex()}); err != nil {
		t.Fatal(err)
	}
	_, body := r.call(t, r.manager, http.MethodGet, "", "", "")
	if got := readEmbSetting(t, body); got.Model != "next" || got.Account == nil || got.Account.ID != embNext || got.Reindex == nil || got.Reindex.State != "done" {
		t.Fatalf("after the job the setting is %s, want next and done", body)
	}
	if got := top(); got != "beta" {
		t.Fatalf("after the switch search finds %q, want beta", got)
	}
}
