//go:build integration

package brain

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/identity"
)

// roleJSON is one row of the roles answer as the handler writes it.
func roleJSON(role, source, state, route, model string) string {
	return fmt.Sprintf(`{"role":%q,"source":%q,"state":%q,"route":%s,"model":%s}`, role, source, state, route, model)
}

func routeJSON(id, name string) string {
	if id == "" {
		return fmt.Sprintf(`{"id":null,"name":%q}`, name)
	}
	return fmt.Sprintf(`{"id":%q,"name":%q}`, id, name)
}

func modelJSON(account, model string) string {
	return fmt.Sprintf(`{"account_id":%q,"model_id":%q}`, account, model)
}

// rolesJSON is the whole roles answer with chat and the two memory rows given.
func rolesJSON(chatRow, extract, embed string) string {
	return `{"roles":[` + chatRow + `,` + roleJSON("summarize", "reply", "same_as_reply", "null", "null") + `,` + extract + `,` + embed + `]}`
}

// TestModelRolesMatchDispatch reads GET /api/models/roles through the mounted
// brain on Postgres as the member, the manager and the admin, and pins what
// each role would use the way dispatch would pick it, with nothing sent to a
// provider and nothing named the caller may not use.
func TestModelRolesMatchDispatch(t *testing.T) {
	e := newDefaultsEnv(t)
	roles := func(t *testing.T, user string) string {
		t.Helper()
		rec := e.send(t, http.MethodGet, "/api/models/roles", "", e.cookies[user], "")
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("roles = %d %q %v", rec.Code, rec.Body.String(), rec.Header())
		}
		return strings.TrimSpace(rec.Body.String())
	}
	want := func(t *testing.T, name, user, body string) {
		t.Helper()
		if got := roles(t, user); got != body {
			t.Fatalf("%s:\n got %s\nwant %s", name, got, body)
		}
	}
	extractMissing := roleJSON("memory_extract", "configured", "route_missing", routeJSON("", "memory-extract"), "null")
	embedMissing := roleJSON("memory_embed", "configured", "route_missing", routeJSON("", "memory-embed"), "null")
	installed := roleJSON("chat", "automatic", "ready", routeJSON(defInstall, "chat"), "null")

	requireAnswer(t, "GET signed out", e.send(t, http.MethodGet, "/api/models/roles", "", nil, ""), http.StatusUnauthorized, `{"error":"unauthorized"}`)
	for _, cookie := range []*http.Cookie{nil, e.cookie} {
		rec := e.send(t, http.MethodGet, "/api/models/roles", "", cookie, "Bearer upmo_x")
		requireAnswer(t, "GET with a Bearer token", rec, http.StatusForbidden, `{"error":"needs a signed-in person"}`)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Bearer refusal Cache-Control = %q", rec.Header().Get("Cache-Control"))
		}
	}

	want(t, "installed chat route", defMember, rolesJSON(installed, extractMissing, embedMissing))

	// The memory routes are read for the caller: extraction on a chat route
	// they can use, embedding with no house hop.
	e.exec(t, `
		WITH r AS (
			INSERT INTO gateway.routes (id, owner_user_id, visibility, installed, name, capability)
			VALUES ('00000000-0000-4000-8000-000000000041', $1::uuid, 'private', false, 'memory-extract', 'chat'),
			       ('00000000-0000-4000-8000-000000000042', $1::uuid, 'private', false, 'memory-embed', 'embed')
			RETURNING id, capability)
		INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
		SELECT id, 1, $2::uuid, CASE capability WHEN 'chat' THEN 'own-1' ELSE 'embed-1' END, 0 FROM r`, defMember, defOwn)
	extractReady := roleJSON("memory_extract", "configured", "ready", routeJSON("00000000-0000-4000-8000-000000000041", "memory-extract"), "null")
	embedNoHouse := roleJSON("memory_embed", "configured", "no_usable_model", routeJSON("00000000-0000-4000-8000-000000000042", "memory-embed"), "null")
	want(t, "member memory routes", defMember, rolesJSON(installed, extractReady, embedNoHouse))
	want(t, "manager does not see the member's memory routes", defManager, rolesJSON(installed, extractMissing, embedMissing))

	// A present chat route that cannot carry chat stays the route.
	e.exec(t, `UPDATE gateway.routes SET capability = 'stream' WHERE id = $1::uuid`, defInstall)
	want(t, "installed chat route made stream", defMember, rolesJSON(
		roleJSON("chat", "automatic", "no_usable_model", routeJSON(defInstall, "chat"), "null"), extractReady, embedNoHouse))

	// With no chat route the first implicit link of each caller answers.
	e.exec(t, `DELETE FROM gateway.routes WHERE id = $1::uuid`, defInstall)
	want(t, "member implicit", defMember, rolesJSON(roleJSON("chat", "automatic", "ready", "null", modelJSON(defOffline, "offline-1")), extractReady, embedNoHouse))
	want(t, "manager implicit", defManager, rolesJSON(roleJSON("chat", "automatic", "ready", "null", modelJSON(defOther, "other-1")), extractMissing, embedMissing))
	want(t, "admin implicit", defAdmin, rolesJSON(roleJSON("chat", "automatic", "ready", "null", modelJSON(defWorkspace, "workspace-1")), extractMissing, embedMissing))

	// A saved model stays ready while dispatch would still try it, Offline too.
	requireAnswer(t, "PUT own-1", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOwn+`","model_id":"own-1"}`), http.StatusOK,
		`{"role":"chat","account_id":"`+defOwn+`","model_id":"own-1"}`)
	savedOwn := roleJSON("chat", "saved", "ready", "null", modelJSON(defOwn, "own-1"))
	want(t, "saved own-1", defMember, rolesJSON(savedOwn, extractReady, embedNoHouse))
	e.exec(t, `UPDATE gateway.provider_accounts SET status = 'Offline' WHERE id = $1::uuid`, defOwn)
	want(t, "saved own-1 offline", defMember, rolesJSON(savedOwn, extractReady, embedNoHouse))

	// Choices dispatch would skip are stale, and one the member may not use
	// is never named, even through a visible route that still has its hop.
	for _, c := range []struct{ name, route, account, model, row string }{
		{"saved model of another person", "", defOther, "other-1", roleJSON("chat", "saved", "stale", "null", "null")},
		{"saved missing route", defMissingRoute, "", "", roleJSON("chat", "saved", "stale", "null", "null")},
		{"saved route with no hop they may use", defDeadRoute, "", "", roleJSON("chat", "saved", "stale", routeJSON(defDeadRoute, "mine-dead"), "null")},
		{"saved stream route", defStreamRoute, "", "", roleJSON("chat", "saved", "stale", routeJSON(defStreamRoute, "mine-stream"), "null")},
		{"saved route ready", defRoute, "", "", roleJSON("chat", "saved", "ready", routeJSON(defRoute, "mine"), "null")},
	} {
		e.exec(t, `DELETE FROM chat.defaults WHERE user_id = $1::uuid`, defMember)
		e.exec(t, `INSERT INTO chat.defaults (user_id, role, route_id, account_id, model_id) VALUES ($1::uuid, 'chat', NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, NULLIF($4, ''))`,
			defMember, c.route, c.account, c.model)
		got := roles(t, defMember)
		if got != rolesJSON(c.row, extractReady, embedNoHouse) {
			t.Fatalf("%s:\n got %s\nwant %s", c.name, got, rolesJSON(c.row, extractReady, embedNoHouse))
		}
		if strings.Contains(got, "000000000015") || strings.Contains(got, "other-1") {
			t.Fatalf("%s names an account the member may not use: %s", c.name, got)
		}
	}

	savedRoute := roleJSON("chat", "saved", "ready", routeJSON(defRoute, "mine"), "null")
	embedRoute := routeJSON("00000000-0000-4000-8000-000000000042", "memory-embed")
	embedReady := roleJSON("memory_embed", "configured", "ready", embedRoute, "null")

	// Embedding takes only a house hop, and an OpenAI-compatible one only
	// where its base URL has an embed path.
	e.exec(t, `
		INSERT INTO gateway.provider_accounts (id, owner_user_id, visibility, name, provider, adapter, credential_ref, plan_kind, house, status)
		VALUES ('00000000-0000-4000-8000-000000000018', NULL, 'everyone', 'house', 'openai', 'fake', 'house', 'metered', true, 'Connected')`)
	e.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ('00000000-0000-4000-8000-000000000018', 'house-embed-1', 1)`)
	e.exec(t, `
		INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
		VALUES ('00000000-0000-4000-8000-000000000042', 2, '00000000-0000-4000-8000-000000000018', 'house-embed-1', 0)`)
	want(t, "embed on a house hop", defMember, rolesJSON(savedRoute, extractReady, embedReady))
	e.exec(t, `UPDATE gateway.provider_accounts SET adapter = 'openai_compat', base_url = 'https://bedrock-mantle.us-east-1.api.aws' WHERE id = '00000000-0000-4000-8000-000000000018'`)
	want(t, "embed on an OpenAI-compatible house hop with no embed path", defMember, rolesJSON(savedRoute, extractReady,
		roleJSON("memory_embed", "configured", "no_usable_model", embedRoute, "null")))
	e.exec(t, `UPDATE gateway.provider_accounts SET base_url = 'https://api.openai.com' WHERE id = '00000000-0000-4000-8000-000000000018'`)
	want(t, "embed on an OpenAI house hop", defMember, rolesJSON(savedRoute, extractReady, embedReady))

	// With no gateway URL or key both memory roles are off.
	for _, off := range []struct{ url, key string }{{"", "k"}, {"http://gateway.invalid", ""}} {
		cfg := Config{
			Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
			SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
			GatewayURL: off.url, GatewayKey: off.key, ChatRoute: "chat", TaskWorkers: 1,
		}
		withWorker(t, e.owner, &cfg)
		app, err := New(e.ctx, cfg, servingPools(t, e.owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/models/roles", nil)
		req.AddCookie(e.cookies[defMember])
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		app.Close()
		requireAnswer(t, "memory off "+off.url, rec, http.StatusOK, rolesJSON(savedRoute,
			roleJSON("memory_extract", "configured", "memory_off", routeJSON("", "memory-extract"), "null"),
			roleJSON("memory_embed", "configured", "memory_off", routeJSON("", "memory-embed"), "null")))
	}

	// A saved model the member could once use is no longer named once the
	// account stops being shared with them.
	e.exec(t, `DELETE FROM chat.defaults WHERE user_id = $1::uuid`, defMember)
	e.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'everyone' WHERE id = $1::uuid`, defOther)
	requireAnswer(t, "PUT other-1", e.do(t, http.MethodPut, "/api/chat/default", `{"account_id":"`+defOther+`","model_id":"other-1"}`), http.StatusOK,
		`{"role":"chat","account_id":"`+defOther+`","model_id":"other-1"}`)
	want(t, "saved other-1 while shared", defMember, rolesJSON(roleJSON("chat", "saved", "ready", "null", modelJSON(defOther, "other-1")), extractReady, embedReady))
	e.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, defOther)
	revoked := roles(t, defMember)
	if stale := rolesJSON(roleJSON("chat", "saved", "stale", "null", "null"), extractReady, embedReady); revoked != stale {
		t.Fatalf("saved other-1 after revocation:\n got %s\nwant %s", revoked, stale)
	}
	if strings.Contains(revoked, "000000000015") || strings.Contains(revoked, "other-1") {
		t.Fatalf("revoked choice is still named: %s", revoked)
	}

	// With nothing left to use the automatic chat names neither a route nor
	// a model, and the memory routes cannot serve.
	e.exec(t, `DELETE FROM chat.defaults WHERE user_id = $1::uuid`, defMember)
	e.exec(t, `UPDATE gateway.provider_accounts SET enabled = false`)
	want(t, "nothing usable", defMember, rolesJSON(roleJSON("chat", "automatic", "no_usable_model", "null", "null"),
		roleJSON("memory_extract", "configured", "no_usable_model", routeJSON("00000000-0000-4000-8000-000000000041", "memory-extract"), "null"),
		roleJSON("memory_embed", "configured", "no_usable_model", embedRoute, "null")))

	if calls := e.adapter.take(); len(calls) != 0 {
		t.Fatalf("provider calls = %v, want none", calls)
	}
	if streams := e.tap.take(); len(streams) != 0 {
		t.Fatalf("gateway streams = %d, want none", len(streams))
	}

	e.exec(t, `REVOKE SELECT ON chat.defaults FROM upmo_app`)
	requireAnswer(t, "GET with the default unreadable", e.do(t, http.MethodGet, "/api/models/roles", ""), http.StatusInternalServerError, `{"error":"Could not read model roles."}`)
}
