//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// A listed route names the account every hop calls, and each account carries
// the status and models the usable answer reads: a person sees usable=false
// for a Not connected account's models and for every route through it, and
// usable only once a working outcome has landed.
func TestListedRoutesNameAccountsAUsableAnswerCanRead(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := migrate.Up(ctx, pool, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	providers := postgres.Providers{Pool: pgtest.App(t, pool)}
	store := postgres.Store{Pool: pool}

	made, err := providers.Create(ctx, app.Caller{User: staleOwner}, domain.Provider{
		Provider:      "fake",
		Name:          "usable-check",
		Adapter:       domain.AdapterFake,
		PlanKind:      domain.PlanLocal,
		Status:        domain.StatusNotConnected,
		Models:        []string{"m1"},
		Own:           true,
		CredentialRef: "own_usable",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var routeID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO gateway.routes (name, capability, installed) VALUES ('usable-chat', 'chat', true) RETURNING id::text`,
	).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) VALUES ($1::uuid, 1, $2::uuid, 'm1')`,
		routeID, made.ID); err != nil {
		t.Fatal(err)
	}

	// The listed hop names the account, so the HTTP layer can match it
	// against the person's own list.
	rows, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	route, found := usableRouteRow(rows, "usable-chat")
	if !found || len(route.Hops) != 1 {
		t.Fatalf("listed routes = %+v", rows)
	}
	if route.Hops[0].AccountID != made.ID || route.Hops[0].Model != "m1" {
		t.Fatalf("hop = %+v, want m1 on %s", route.Hops[0], made.ID)
	}

	// Fresh from the wizard the account is Not connected: no usable model,
	// so no usable route through it.
	accounts, err := providers.List(ctx, app.Caller{User: staleOwner})
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Status != domain.StatusNotConnected {
		t.Fatalf("accounts = %+v", accounts)
	}
	if got := domain.UsableModels(accounts[0]); len(got) != 0 {
		t.Fatalf("a Not connected account listed usable models %v", got)
	}
	if domain.UsableRoute(usableRouteView(route), accounts) {
		t.Fatal("a route through a Not connected account read usable")
	}

	// A working outcome lands, and the same rows now read usable.
	if err := store.RecordStatus(ctx, made.CredentialRef, domain.StatusConnected, time.Now()); err != nil {
		t.Fatal(err)
	}
	accounts, err = providers.List(ctx, app.Caller{User: staleOwner})
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Status != domain.StatusConnected {
		t.Fatalf("accounts after the outcome = %+v", accounts)
	}
	if !domain.UsableRoute(usableRouteView(route), accounts) {
		t.Fatal("a route through a Connected account that lists the model read unusable")
	}
}

func usableRouteRow(rows []app.ListedRoute, name string) (app.ListedRoute, bool) {
	for _, r := range rows {
		if r.Name == name {
			return r, true
		}
	}
	return app.ListedRoute{}, false
}

func usableRouteView(r app.ListedRoute) domain.UsableRouteView {
	view := domain.UsableRouteView{Name: r.Name, Capability: domain.Capability(r.Capability)}
	for _, hop := range r.Hops {
		view.Hops = append(view.Hops, domain.UsableHop{AccountID: hop.AccountID, Model: hop.Model})
	}
	return view
}

func TestStoreByNameForWorkerUserAndTeamIsolation(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := migrate.Up(ctx, pool, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: pool}

	addUser := func(name, role string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			RETURNING id::text`, name+"@example.com", name, role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	addTeam := func(name string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ($1) RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	joinTeam := func(teamID, userID string) {
		if _, err := pool.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, teamID, userID); err != nil {
			t.Fatal(err)
		}
	}

	_ = addUser("founder", "owner")
	alice := addUser("alice", "member")
	bob := addUser("bob", "member")
	teamA := addTeam("Alpha")
	teamB := addTeam("Beta")
	joinTeam(teamA, alice)
	joinTeam(teamB, alice)

	var acctID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ('house-acct', 'fake', 'ref_house', 'metered', true, 'everyone')
		RETURNING id::text`).Scan(&acctID); err != nil {
		t.Fatal(err)
	}

	addRoute := func(name, owner, vis string, installed bool, model string, teams ...string) {
		if teams == nil {
			teams = []string{}
		}
		var routeID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.routes (name, capability, owner_user_id, visibility, team_ids, installed)
			VALUES ($1, 'chat', NULLIF($2, '')::uuid, $3, $4::uuid[], $5)
			RETURNING id::text`, name, owner, vis, teams, installed).Scan(&routeID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, 1, $2::uuid, $3, 0)`, routeID, acctID, model); err != nil {
			t.Fatal(err)
		}
	}

	// Installed, everyone, team-A, and two users' private routes with the same name.
	addRoute("inst-route", "", "everyone", true, "m-inst")
	addRoute("every-route", alice, "everyone", false, "m-every")
	addRoute("team-a-route", alice, "team", false, "m-team-a", teamA)
	addRoute("shared-priv-name", alice, "private", false, "m-alice")
	addRoute("shared-priv-name", bob, "private", false, "m-bob")

	// System worker (who.User == "") resolves installed & shared routes, never private.
	for _, okName := range []string{"inst-route", "every-route", "team-a-route"} {
		if _, err := store.ByNameFor(ctx, okName, domain.Principal{}); err != nil {
			t.Errorf("worker ByNameFor(%q) failed: %v", okName, err)
		}
	}
	if _, err := store.ByNameFor(ctx, "shared-priv-name", domain.Principal{}); err == nil {
		t.Fatal("worker resolved a private route")
	}
	if _, err := store.ByName(ctx, "shared-priv-name"); err == nil {
		t.Fatal("Store.ByName resolved a private route")
	}

	// Alice and Bob each resolve their own private route under the same name.
	rAlice, err := store.ByNameFor(ctx, "shared-priv-name", domain.Principal{User: alice})
	if err != nil || len(rAlice.Links) != 1 || rAlice.Links[0].Model != "m-alice" {
		t.Fatalf("alice private route = %+v, err=%v", rAlice, err)
	}
	rBob, err := store.ByNameFor(ctx, "shared-priv-name", domain.Principal{User: bob})
	if err != nil || len(rBob.Links) != 1 || rBob.Links[0].Model != "m-bob" {
		t.Fatalf("bob private route = %+v, err=%v", rBob, err)
	}

	// Team route: Alice is on teamA; Bob is not.
	if _, err := store.ByNameFor(ctx, "team-a-route", domain.Principal{User: alice}); err != nil {
		t.Fatalf("alice team route failed: %v", err)
	}
	if _, err := store.ByNameFor(ctx, "team-a-route", domain.Principal{User: bob}); err == nil {
		t.Fatal("bob resolved a team route he is not on")
	}

	// Single-team narrowing (Principal.TeamID): Alice on teamA & teamB.
	if _, err := store.ByNameFor(ctx, "team-a-route", domain.Principal{User: alice, TeamID: teamA}); err != nil {
		t.Fatalf("alice narrowed to teamA failed: %v", err)
	}
	if _, err := store.ByNameFor(ctx, "team-a-route", domain.Principal{User: alice, TeamID: teamB}); err == nil {
		t.Fatal("alice narrowed to teamB should not resolve teamA route")
	}

	// Dispatch uses ByNameFor: system worker cannot call private route; Alice can.
	adapter := &pinAdapter{}
	disp := app.Dispatch{
		Routes:  store,
		Teams:   store,
		Ledger:  store,
		Secrets: pinSecrets{"ref_house": "house-key"},
		Stream:  map[string]app.StreamChatter{domain.AdapterFake: adapter},
	}
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Text: "hi"}}}
	if err := disp.ChatStreamPinned(ctx, "shared-priv-name", "", domain.Principal{}, in, domain.Pin{}, 0, &pinSink{}); err == nil {
		t.Fatal("Dispatch allowed system worker to call private route")
	}
	sink := &pinSink{}
	if err := disp.ChatStreamPinned(ctx, "shared-priv-name", "", domain.Principal{User: alice, Source: "system"}, in, domain.Pin{}, 0, sink); err != nil {
		t.Fatalf("Dispatch failed for Alice's private route: %v", err)
	}
	if sink.done == nil || sink.done.Model != "m-alice" {
		t.Fatalf("Dispatch used wrong hop: done=%+v fail=%+v", sink.done, sink.fail)
	}
}

func TestChatStreamRPCNoUsableLinkIsAFrameForChatAndA400ForTasks(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := migrate.Up(ctx, pool, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: pool}

	addUser := func(name, role string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			RETURNING id::text`, name+"@example.com", name, role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	_ = addUser("founder", "owner")
	alice := addUser("alice", "member")
	bob := addUser("bob", "member")

	var retiredAcctID, hiddenAcctID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		VALUES ($1::uuid, 'private', '{}'::uuid[], 'bob-retired', 'fake', 'fake', 'ref_bob_ret', 'subscription', false, 'Connected')
		RETURNING id::text`, bob).Scan(&retiredAcctID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO gateway.provider_models (account_id, model, position, retired)
		VALUES ($1::uuid, 'm-retired', 1, true)`, retiredAcctID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
		VALUES ($1::uuid, 'private', '{}'::uuid[], 'bob-hidden', 'fake', 'fake', 'ref_bob_hid', 'subscription', false, 'Connected')
		RETURNING id::text`, bob).Scan(&hiddenAcctID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO gateway.provider_models (account_id, model, position, retired)
		VALUES ($1::uuid, 'm-hidden', 1, false)`, hiddenAcctID); err != nil {
		t.Fatal(err)
	}

	addRoute := func(name, acctID, model string) {
		var routeID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.routes (name, capability, visibility, installed)
			VALUES ($1, 'chat', 'everyone', true)
			RETURNING id::text`, name).Scan(&routeID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, 1, $2::uuid, $3, 0)`, routeID, acctID, model); err != nil {
			t.Fatal(err)
		}
	}
	addRoute("retired-only-link", retiredAcctID, "m-retired")
	addRoute("private-only-link", hiddenAcctID, "m-hidden")
	if _, err := pool.Exec(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ('empty-route', 'chat', true)`); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ByNameFor(ctx, "retired-only-link", domain.Principal{User: alice}); !errors.Is(err, domain.ErrNoLink) {
		t.Fatalf("ByNameFor(retired-only-link) = %v, want ErrNoLink", err)
	}

	disp := app.Dispatch{
		Routes:  store,
		Teams:   store,
		Ledger:  store,
		Secrets: pinSecrets{"ref_bob_ret": "k1", "ref_bob_hid": "k2"},
		Stream:  map[string]app.StreamChatter{domain.AdapterFake: &pinAdapter{}},
	}
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: disp}.Mount(mux)

	const noModel = `{"error":{"failure_class":"no_model","model":"","message":"no usable model yet"}}` + "\n"
	for _, tc := range []struct {
		route, source string
		status        int
		wantBody      string
	}{
		{"retired-only-link", "chat", http.StatusOK, noModel},
		{"private-only-link", "chat", http.StatusOK, noModel},
		{"empty-route", "chat", http.StatusBadRequest, "gateway: route \"empty-route\" has no links\n"},
		{"retired-only-link", "task", http.StatusBadRequest, "gateway: route \"retired-only-link\" has no links\n"},
		{"private-only-link", "task", http.StatusBadRequest, "gateway: route \"private-only-link\" has no link for this person\n"},
	} {
		t.Run(tc.source+"/"+tc.route, func(t *testing.T) {
			body := fmt.Sprintf(`{"route":%q,"prompt":"hi","user_id":%q,"source":%q,"source_id":%q}`, tc.route, alice, tc.source, alice)
			req := httptest.NewRequest(http.MethodPost, httpapi.PathChatStream, strings.NewReader(body))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.status || rec.Body.String() != tc.wantBody {
				t.Fatalf("status = %d body = %q, want %d %q", rec.Code, rec.Body.String(), tc.status, tc.wantBody)
			}
		})
	}
}

func postRouteChat(d app.Dispatch, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: d}.Mount(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, httpapi.PathChatStream, strings.NewReader(body)))
	return rec
}

type beforeRouteLinks func(context.Context)

func (f beforeRouteLinks) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM gateway.route_links AS link") {
		f(ctx)
	}
	return ctx
}

func (beforeRouteLinks) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestChatStreamRPCDeletedRouteIsMissing(t *testing.T) {
	w := newPinWorld(t, nil)
	cfg := w.pool.Config()
	cfg.ConnConfig.Tracer = beforeRouteLinks(func(ctx context.Context) {
		tag, err := w.pool.Exec(ctx, `DELETE FROM gateway.routes WHERE name = 'pin-mixed'`)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("delete between route and link reads: %s, %v", tag, err)
		}
	})
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	w.disp.Routes = postgres.Store{Pool: pool}

	body := fmt.Sprintf(`{"route":"pin-mixed","prompt":"hi","source":"chat","user_id":%q}`, pinAuthor)
	rec := postRouteChat(w.disp, body)
	const noRoute = `{"error":{"failure_class":"no_route","model":"","message":"the chosen route does not exist"}}` + "\n"
	if rec.Code != http.StatusOK || rec.Body.String() != noRoute {
		t.Fatalf("status=%d body=%q, want 200 %q", rec.Code, rec.Body.String(), noRoute)
	}
}

func TestChatStreamRPCWithCredentialRefKeepsTheLiteralRouteName(t *testing.T) {
	w := newPinWorld(t, nil)
	body := fmt.Sprintf(`{"route":" pin-mixed ","prompt":"hi","source":"chat","user_id":%q,"credential_ref":"pin_mine","default_route":true}`, pinAuthor)
	rec := postRouteChat(w.disp, body)
	const want = "gateway: no route \" pin-mixed \"\n"
	if rec.Code != http.StatusBadRequest || rec.Body.String() != want || len(w.adapter.calls) != 0 {
		t.Fatalf("status=%d body=%q provider calls=%d, want 400 %q and no calls", rec.Code, rec.Body.String(), len(w.adapter.calls), want)
	}
}

func TestChatStreamRPCUppercaseIDsReachOwnAndTeamAccounts(t *testing.T) {
	w := newPinWorld(t, map[string]domain.FailureClass{"m-mine": domain.ClassModelAccess})
	ctx := t.Context()
	const team = "018f3b2c-7a10-7c4a-8e11-cccccccccccc"
	if _, err := w.pool.Exec(ctx, `
		WITH payer AS (
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, 'payer@example.com', sha256('payer@example.com'), 'k1', 'Payer',
				(SELECT id FROM identity.roles WHERE key = 'owner'), now()) RETURNING id
		), team AS (
			INSERT INTO identity.teams (id, name) VALUES ($2::uuid, 'Chat team') RETURNING id
		)
		INSERT INTO identity.team_members (team_id, user_id) SELECT team.id, payer.id FROM team, payer`, pinAuthor, team); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `
		UPDATE gateway.provider_accounts SET status = 'Connected' WHERE id = $1::uuid`, pinMine); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(ctx, `
		UPDATE gateway.provider_accounts SET status = 'Connected', visibility = 'team', team_ids = ARRAY[$2::uuid]
		WHERE id = $1::uuid`, pinMine2, team); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: w.pool}
	w.disp.Accounts, w.disp.Teams = store, store

	body := fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"chat","user_id":%q,"team_id":%q,"default_route":true}`, strings.ToUpper(pinAuthor), strings.ToUpper(team))
	rec := postRouteChat(w.disp, body)
	if rec.Code != http.StatusOK || w.adapter.keysSpent() != "key-mine,key-mine2" || !strings.Contains(rec.Body.String(), `"delta":"from x"`) {
		t.Fatalf("status=%d models=%q body=%q, want a reply from the team model after trying the payer's model", rec.Code, w.adapter.models(), rec.Body.String())
	}
}

// routeWorld is the gateway schema with one member on one team and two house
// accounts, for the route rules of source knowledge.
type routeWorld struct {
	pool                  *pgxpool.Pool
	user, team            string
	account, otherAccount string
}

func newRouteWorld(t *testing.T) *routeWorld {
	t.Helper()
	ctx := context.Background()
	w := &routeWorld{pool: pgtest.New(t)}
	if err := migrate.Up(ctx, w.pool, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	// An install keeps one joined workspace owner.
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('founder@example.com', sha256(convert_to('founder@example.com', 'UTF8')), 'k1', 'Founder', (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		dest *string
	}{
		{`INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		  VALUES ('alice@example.com', sha256(convert_to('alice@example.com', 'UTF8')), 'k1', 'Alice', (SELECT id FROM identity.roles WHERE key = 'member'), now())
		  RETURNING id::text`, &w.user},
		{`INSERT INTO identity.teams (name) VALUES ('Alpha') RETURNING id::text`, &w.team},
		{`INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		  VALUES ('house-a', 'fake', 'ref_a', 'metered', true, 'everyone') RETURNING id::text`, &w.account},
		{`INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		  VALUES ('house-b', 'fake', 'ref_b', 'metered', true, 'everyone') RETURNING id::text`, &w.otherAccount},
	} {
		if err := w.pool.QueryRow(ctx, q.sql).Scan(q.dest); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.pool.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, w.team, w.user); err != nil {
		t.Fatal(err)
	}
	return w
}

// route adds a route of the member's, or an installed one, with one hop on
// the first account when model is set, and returns its id.
func (w *routeWorld) route(t *testing.T, name, capability, visibility string, installed bool, model string) string {
	t.Helper()
	ctx := context.Background()
	owner, teams := w.user, []string{}
	if installed {
		owner = ""
	}
	if visibility == "team" {
		teams = []string{w.team}
	}
	var id string
	if err := w.pool.QueryRow(ctx, `
		INSERT INTO gateway.routes (name, capability, owner_user_id, visibility, team_ids, installed)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5::uuid[], $6)
		RETURNING id::text`, name, capability, owner, visibility, teams, installed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if model != "" {
		if _, err := w.pool.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, 1, $2::uuid, $3, 0)`, id, w.account, model); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// TestKnowledgeResolvesOnlyEveryoneRoutes pins example 2.c: source knowledge
// never resolves a private or team route, other sources resolve as before.
func TestKnowledgeResolvesOnlyEveryoneRoutes(t *testing.T) {
	w := newRouteWorld(t)
	ctx := context.Background()
	w.route(t, "knowledge-distill", "chat", "private", false, "m-private")
	team := w.route(t, "knowledge-distill", "chat", "team", false, "m-team")
	store := postgres.Store{Pool: pgtest.Login(t, w.pool, "upmo_gateway")}
	knowledge := domain.Principal{User: w.user, Source: domain.SourceKnowledge}
	if r, err := store.ByNameFor(ctx, "knowledge-distill", knowledge); !errors.Is(err, domain.ErrNoRoute) {
		t.Fatalf("knowledge with a private and a team route = %+v, %v, want ErrNoRoute", r, err)
	}
	r, err := store.ByNameFor(ctx, "knowledge-distill", domain.Principal{User: w.user, Source: domain.SourceChat})
	if err != nil || len(r.Links) != 1 || r.Links[0].Model != "m-team" {
		t.Fatalf("chat = %+v, %v, want the team route", r, err)
	}
	if _, err := w.pool.Exec(ctx, `UPDATE gateway.routes SET visibility = 'everyone', team_ids = '{}' WHERE id = $1::uuid`, team); err != nil {
		t.Fatal(err)
	}
	r, err = store.ByNameFor(ctx, "knowledge-distill", knowledge)
	if err != nil || len(r.Links) != 1 || r.Links[0].Model != "m-team" {
		t.Fatalf("knowledge with an everyone route = %+v, %v, want that route", r, err)
	}
}

// TestSharedChatRoute pins example 2.d: only an installed or everyone chat
// route counts, though upmo_app sees the team and private ones too.
func TestSharedChatRoute(t *testing.T) {
	w := newRouteWorld(t)
	ctx := context.Background()
	w.route(t, "r-installed", "chat", "everyone", true, "")
	w.route(t, "r-everyone", "chat", "everyone", false, "")
	w.route(t, "r-team", "chat", "team", false, "")
	w.route(t, "r-private", "chat", "private", false, "")
	w.route(t, "r-embed", "embed", "everyone", false, "")
	tx, err := pgtest.AppLogin(t, w.pool).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.teams', $2, true)`, w.user, "{"+w.team+"}"); err != nil {
		t.Fatal(err)
	}
	var seen int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM gateway.routes WHERE name IN ('r-team', 'r-private')`).Scan(&seen); err != nil || seen != 2 {
		t.Fatalf("upmo_app sees %d of the team and private routes, %v, want 2", seen, err)
	}
	for name, want := range map[string]bool{
		"r-installed": true, "r-everyone": true,
		"r-team": false, "r-private": false, "r-embed": false, "r-none": false,
	} {
		got, err := gateway.SharedChatRoute(ctx, tx, name)
		if err != nil || got != want {
			t.Errorf("SharedChatRoute(%s) = %t, %v, want %t", name, got, err, want)
		}
	}
}

// TestKnowledgeRouteReadsOneSnapshot pins example 2.e: for source knowledge,
// an edit that makes the route private and moves its hop, committed between
// the route read and the hop read, is never half seen: the old hop serves.
func TestKnowledgeRouteReadsOneSnapshot(t *testing.T) {
	w := newRouteWorld(t)
	ctx := context.Background()
	id := w.route(t, "knowledge-distill", "chat", "everyone", false, "m-old")
	cfg, err := pgxpool.ParseConfig(pgtest.LoginURL(t, w.pool, "upmo_gateway"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = &snapshotEdit{edit: func(ctx context.Context) {
		tx, err := w.pool.Begin(ctx)
		if err != nil {
			t.Errorf("edit: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE gateway.routes SET visibility = 'private' WHERE id = $1::uuid`, id); err != nil {
			t.Errorf("edit: %v", err)
			return
		}
		if _, err := tx.Exec(ctx, `UPDATE gateway.route_links SET provider_account_id = $2::uuid, model = 'm-new' WHERE route_id = $1::uuid`, id, w.otherAccount); err != nil {
			t.Errorf("edit: %v", err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("edit: %v", err)
		}
	}}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r, err := postgres.Store{Pool: pool}.ByNameFor(ctx, "knowledge-distill", domain.Principal{User: w.user, Source: domain.SourceKnowledge})
	if err != nil || len(r.Links) != 1 || r.Links[0].Model != "m-old" || r.Links[0].Account.ID != w.account {
		t.Fatalf("route = %+v, %v, want the old hop m-old on %s", r, err, w.account)
	}
	var visibility string
	if err := w.pool.QueryRow(ctx, `SELECT visibility FROM gateway.routes WHERE id = $1::uuid`, id).Scan(&visibility); err != nil || visibility != "private" {
		t.Fatalf("route after the edit = %q, %v, want private", visibility, err)
	}
}
