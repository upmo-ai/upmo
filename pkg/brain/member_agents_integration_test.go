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

// UPM-560 3.a: with allow_member_agents off, a member holding agent:create,
// agent:edit and agent:delete is refused every private agent write with 403,
// while an admin with settings:manage still writes theirs and a manager
// still creates a team agent. Reads stay open.
func TestMemberAgentsSwitch(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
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

	if _, err := owner.Exec(ctx, `INSERT INTO identity.roles (name, permissions) VALUES ('Manager', ARRAY['agent:create', 'agent:view', 'agent:edit', 'agent:delete', 'settings:manage'])`); err != nil {
		t.Fatal(err)
	}
	const team = "30000000-0000-7000-8000-0000000000c1"
	if _, err := owner.Exec(ctx, `INSERT INTO identity.teams (id, name) VALUES ($1::uuid, 'Finance')`, team); err != nil {
		t.Fatal(err)
	}
	sessions := identity.Sessions(owner, cfg.SessionIdle, cfg.SessionMaxAge)
	person := func(email, role string) *http.Cookie {
		t.Helper()
		var id string
		if err := owner.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $2 OR (key IS NULL AND name = $2)), now())
			RETURNING id::text`, email, role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		uid, err := identity.ParseUserID(id)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := sessions.Start(ctx, uid, "passkey", "")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	}
	person("owner@example.com", "owner")
	viewer := person("viewer@example.com", "viewer")
	member := person("member@example.com", "member")
	manager := person("manager@example.com", "Manager")
	admin := person("admin@example.com", "admin")

	call := func(cookie *http.Cookie, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	create := func(cookie *http.Cookie, body string) (int, string, string) {
		t.Helper()
		code, raw := call(cookie, http.MethodPost, "/api/agents", body)
		var made struct {
			ID string `json:"id"`
		}
		if code == http.StatusCreated {
			if err := json.Unmarshal([]byte(raw), &made); err != nil {
				t.Fatal(err)
			}
		}
		return code, raw, made.ID
	}
	setSwitch := func(on bool) {
		t.Helper()
		if _, err := owner.Exec(ctx, `UPDATE identity.workspace SET allow_member_agents = $1 WHERE id`, on); err != nil {
			t.Fatal(err)
		}
	}
	const managed = `{"error":"This agent is managed by your workspace."}` + "\n"

	code, raw, memberAgent := create(member, `{"name":"Member agent"}`)
	if code != http.StatusCreated {
		t.Fatalf("on, member POST = %d %s, want 201", code, raw)
	}

	setSwitch(false)
	if code, raw, _ := create(member, `{"name":"Second"}`); code != http.StatusForbidden || raw != managed {
		t.Errorf("off, member POST default visibility = %d %q, want 403 %q", code, raw, managed)
	}
	if code, raw, _ := create(member, `{"name":"Third","visibility":"private"}`); code != http.StatusForbidden || raw != managed {
		t.Errorf("off, member POST private = %d %q, want 403 %q", code, raw, managed)
	}
	if code, raw := call(member, http.MethodPatch, "/api/agents/"+memberAgent, `{"description":"changed"}`); code != http.StatusForbidden || raw != managed {
		t.Errorf("off, member PATCH = %d %q, want 403 %q", code, raw, managed)
	}
	if code, raw := call(member, http.MethodDelete, "/api/agents/"+memberAgent, ""); code != http.StatusForbidden || raw != managed {
		t.Errorf("off, member DELETE = %d %q, want 403 %q", code, raw, managed)
	}
	code, raw = call(member, http.MethodGet, "/api/agents/"+memberAgent, "")
	var got struct {
		Description string `json:"description"`
		CanManage   bool   `json:"can_manage"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &got) != nil || got.CanManage || got.Description != "" {
		t.Errorf("off, member GET own agent = %d %s, want 200 with can_manage false and no change", code, raw)
	}
	if code, raw := call(member, http.MethodGet, "/api/agents", ""); code != http.StatusOK || !strings.Contains(raw, `"name":"Member agent"`) {
		t.Errorf("off, member GET list = %d %s, want 200 with the agent", code, raw)
	}
	if code, raw, _ := create(viewer, `{"name":"Viewer agent"}`); code != http.StatusForbidden || raw != `{"error":"You cannot create an agent."}`+"\n" {
		t.Errorf("off, viewer POST = %d %q, want 403 You cannot create an agent.", code, raw)
	}
	if code, _ := call(viewer, http.MethodGet, "/api/agents", ""); code != http.StatusOK {
		t.Errorf("off, viewer GET list = %d, want 200", code)
	}

	code, raw, adminAgent := create(admin, `{"name":"Admin agent","visibility":"private"}`)
	if code != http.StatusCreated {
		t.Fatalf("off, admin POST private = %d %s, want 201", code, raw)
	}
	if code, raw := call(admin, http.MethodPatch, "/api/agents/"+adminAgent, `{"description":"changed"}`); code != http.StatusOK {
		t.Errorf("off, admin PATCH = %d %s, want 200", code, raw)
	}
	if code, raw := call(admin, http.MethodDelete, "/api/agents/"+adminAgent, ""); code != http.StatusNoContent {
		t.Errorf("off, admin DELETE = %d %s, want 204", code, raw)
	}
	if code, raw, _ := create(manager, `{"name":"Team agent","visibility":"team","team_ids":["`+team+`"]}`); code != http.StatusCreated {
		t.Errorf("off, manager POST team = %d %s, want 201", code, raw)
	}

	setSwitch(true)
	if code, raw := call(member, http.MethodPatch, "/api/agents/"+memberAgent, `{"description":"changed"}`); code != http.StatusOK {
		t.Errorf("on again, member PATCH = %d %s, want 200", code, raw)
	}
}
