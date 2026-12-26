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

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestBrainMemberRoutesOff(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
	withWorker(t, owner, &cfg)
	app, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("brain.New: %v", err)
	}
	defer app.Close()

	var adminID, memberID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('owner@example.com', sha256('owner@example.com'::bytea), 'k1', 'Owner', (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		RETURNING id::text`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('ada@example.com', sha256('ada@example.com'::bytea), 'k1', 'Ada', (SELECT id FROM identity.roles WHERE key = 'member'), now())
		RETURNING id::text`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	const account = "20000000-0000-7000-8000-0000000000b1"
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.provider_accounts (id, owner_user_id, name, adapter, credential_ref, plan_kind, house, provider, visibility, status)
		VALUES ($1::uuid, $2::uuid, 'Shared', 'openai_compat', 'ref_shared', 'metered', false, 'openai', 'everyone', 'Connected')`, account, adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'm1', 1)`, account); err != nil {
		t.Fatal(err)
	}

	uid, err := identity.ParseUserID(memberID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(appPool, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	call := func(method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	routeBody := `{"name":"ada-route","capability":"chat","hops":[{"account_id":"` + account + `","model":"m1"}]}`
	code, raw := call(http.MethodPost, "/api/gateway/routes", routeBody)
	if code != http.StatusCreated {
		t.Fatalf("on, POST route = %d %s", code, raw)
	}
	var route struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &route); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO agents.agents (owner_user_id, visibility, team_ids, name, slug, default_route)
		VALUES ($1::uuid, 'private', '{}'::uuid[], 'Routed agent', 'routed-agent', 'ada-route')`, memberID); err != nil {
		t.Fatal(err)
	}
	agentUsable := func() bool {
		t.Helper()
		code, raw := call(http.MethodGet, "/api/agents", "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/agents = %d %s", code, raw)
		}
		var agents []struct {
			Name   string `json:"name"`
			Usable bool   `json:"usable"`
		}
		if err := json.Unmarshal([]byte(raw), &agents); err != nil {
			t.Fatal(err)
		}
		for _, a := range agents {
			if a.Name == "Routed agent" {
				return a.Usable
			}
		}
		t.Fatalf("no Routed agent in %s", raw)
		return false
	}
	defaultBody := `{"route_id":"` + route.ID + `"}`
	if !agentUsable() {
		t.Fatal("on, the agent that names the route is not usable")
	}
	if code, raw := call(http.MethodPut, "/api/chat/default", defaultBody); code != http.StatusOK {
		t.Fatalf("on, PUT chat default = %d %s", code, raw)
	}

	if _, err := owner.Exec(ctx, `UPDATE identity.workspace SET allow_member_routes = false WHERE id`); err != nil {
		t.Fatal(err)
	}
	code, raw = call(http.MethodPost, "/api/gateway/routes", strings.Replace(routeBody, "ada-route", "ada-second", 1))
	if code != http.StatusForbidden || raw != `{"error":"Your workspace has turned off member routes."}`+"\n" {
		t.Errorf("off, POST route = %d %s, want 403 off copy", code, raw)
	}
	if agentUsable() {
		t.Error("off, the agent that names the route is usable")
	}
	if code, raw := call(http.MethodPut, "/api/chat/default", defaultBody); code != http.StatusBadRequest || !strings.Contains(raw, "You cannot use that route for chat.") {
		t.Errorf("off, PUT chat default = %d %s, want 400 route refusal", code, raw)
	}
	if code, raw := call(http.MethodGet, "/api/gateway/routes", ""); code != http.StatusOK {
		t.Errorf("off, GET routes = %d %s, want 200", code, raw)
	}
}
