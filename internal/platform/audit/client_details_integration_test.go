//go:build integration

package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/identity"
	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/webauthn"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

const clientDetailsAgent = "upmo-audit-test/1"

func clientDetailsRequest(t *testing.T, k *kit, method, path, session string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body *bytes.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	} else {
		body = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, body)
	req.RemoteAddr = "192.0.2.1:1000"
	req.Header.Set("User-Agent", clientDetailsAgent)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: httpapi.CookieName, Value: session})
	}
	rec := httptest.NewRecorder()
	k.served.ServeHTTP(rec, req)
	return rec
}

func clientDetailsWorkspace(name string, allowed bool) map[string]any {
	return map[string]any{
		"name":                    name,
		"logo_url":                "",
		"time_zone":               "UTC",
		"locale":                  "en-GB",
		"default_route":           "",
		"default_agent_id":        nil,
		"allow_member_providers":  true,
		"allow_member_routes":     true,
		"allow_member_connectors": true,
		"allow_member_agents":     true,
		"audit_client_details":    allowed,
		"sso_required":            false,
	}
}

func setClientDetails(t *testing.T, k *kit, allowed bool) {
	t.Helper()
	if _, err := k.owner.Exec(context.Background(), `UPDATE identity.workspace SET audit_client_details = $1 WHERE id = true`, allowed); err != nil {
		t.Fatal(err)
	}
}

func TestClientDetailsStoredByDefault(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")

	if rec := clientDetailsRequest(t, k, http.MethodDelete, "/api/session", cookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("sign out = %d %s, want 204", rec.Code, rec.Body.String())
	}
	row, _ := lastEvent(t, k.owner)
	if row.SourceIP != "192.0.2.1" || row.UserAgent != clientDetailsAgent {
		t.Fatalf("default client details = (%q, %q), want (%q, %q)", row.SourceIP, row.UserAgent, "192.0.2.1", clientDetailsAgent)
	}
}

func TestClientDetailsOffStoresNeither(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")
	k.passkeySessions(t)
	setClientDetails(t, k, false)

	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Off", false)); rec.Code != http.StatusOK {
		t.Fatalf("owner PUT /api/workspace = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var sourceIP *string
	var userAgent, requestID, actorID string
	if err := k.owner.QueryRow(context.Background(), `
		SELECT host(source_ip), user_agent, request_id::text, actor_id::text
		FROM audit.pending WHERE action = 'workspace.update' ORDER BY id DESC LIMIT 1`,
	).Scan(&sourceIP, &userAgent, &requestID, &actorID); err != nil {
		t.Fatal(err)
	}
	if sourceIP != nil || userAgent != "" || requestID == "" || actorID == "" {
		t.Fatalf("off pending row = (ip=%v agent=%q request=%q actor=%q), want (nil, \"\", set, set)", sourceIP, userAgent, requestID, actorID)
	}
	row, _ := lastEvent(t, k.owner)
	if row.SourceIP != "" || row.UserAgent != "" {
		t.Fatalf("off sealed row = (%q, %q), want (\"\", \"\")", row.SourceIP, row.UserAgent)
	}
}

func TestClientDetailsOffCoversDeniedEvents(t *testing.T) {
	k := newKit(t)
	setClientDetails(t, k, false)
	k.signInOwner(t, "ada@example.com")
	memberID := seedJoinedMember(t, k.owner, "lee@example.com", "Lee")
	member, err := identity.ParseUserID(memberID)
	if err != nil {
		t.Fatal(err)
	}
	cookie, _, err := identity.Sessions(k.owner, identity.IdleTimeout, identity.MaxAge).Start(context.Background(), member, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}

	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Denied", false)); rec.Code != http.StatusForbidden {
		t.Fatalf("member PUT /api/workspace = %d %s, want 403", rec.Code, rec.Body.String())
	}
	row, _ := lastEvent(t, k.owner)
	if row.Outcome != audit.Denied || row.SourceIP != "" || row.UserAgent != "" {
		t.Fatalf("off denied row = outcome %q, ip %q, agent %q; want denied and empty client details", row.Outcome, row.SourceIP, row.UserAgent)
	}
}

func TestClientDetailsChangeEventUsesTheOldValue(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")
	k.passkeySessions(t)

	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Off", false)); rec.Code != http.StatusOK {
		t.Fatalf("turn off = %d %s, want 200", rec.Code, rec.Body.String())
	}
	turnedOff, onPosition := lastEvent(t, k.owner)
	change := turnedOff.Changes.Values["audit_client_details"]
	if turnedOff.SourceIP != "192.0.2.1" || turnedOff.UserAgent != clientDetailsAgent || change.From != true || change.To != false {
		t.Fatalf("turn-off row = ip %q agent %q change %+v, want old client details and true -> false", turnedOff.SourceIP, turnedOff.UserAgent, change)
	}

	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Still off", false)); rec.Code != http.StatusOK {
		t.Fatalf("off follow-up = %d %s, want 200", rec.Code, rec.Body.String())
	}
	offRow, _ := lastEvent(t, k.owner)
	if offRow.SourceIP != "" || offRow.UserAgent != "" {
		t.Fatalf("off follow-up = (%q, %q), want empty client details", offRow.SourceIP, offRow.UserAgent)
	}
	if kept, _, _ := readEvent(t, k.owner, onPosition); kept.SourceIP != "192.0.2.1" || kept.UserAgent != clientDetailsAgent {
		t.Fatalf("row recorded while on = (%q, %q) after the switch, want it unchanged", kept.SourceIP, kept.UserAgent)
	}

	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("On", true)); rec.Code != http.StatusOK {
		t.Fatalf("turn on = %d %s, want 200", rec.Code, rec.Body.String())
	}
	turnedOn, _ := lastEvent(t, k.owner)
	if turnedOn.SourceIP != "" || turnedOn.UserAgent != "" {
		t.Fatalf("turn-on row = (%q, %q), want empty client details from the old off value", turnedOn.SourceIP, turnedOn.UserAgent)
	}
	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("On again", true)); rec.Code != http.StatusOK {
		t.Fatalf("on follow-up = %d %s, want 200", rec.Code, rec.Body.String())
	}
	onRow, _ := lastEvent(t, k.owner)
	if onRow.SourceIP != "192.0.2.1" || onRow.UserAgent != clientDetailsAgent {
		t.Fatalf("on follow-up = (%q, %q), want stored client details", onRow.SourceIP, onRow.UserAgent)
	}
}

func TestClientDetailsRefusedForAMember(t *testing.T) {
	k := newKit(t)
	k.signInOwner(t, "ada@example.com")
	memberID := seedJoinedMember(t, k.owner, "lee@example.com", "Lee")
	member, err := identity.ParseUserID(memberID)
	if err != nil {
		t.Fatal(err)
	}
	cookie, _, err := identity.Sessions(k.owner, identity.IdleTimeout, identity.MaxAge).Start(context.Background(), member, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Denied", false)); rec.Code != http.StatusForbidden {
		t.Fatalf("member PUT /api/workspace = %d %s, want 403", rec.Code, rec.Body.String())
	}
	var allowed bool
	if err := k.owner.QueryRow(context.Background(), `SELECT audit_client_details FROM identity.workspace WHERE id = true`).Scan(&allowed); err != nil {
		t.Fatal(err)
	}
	if !allowed {
		t.Fatal("member PUT changed audit_client_details to false, want true")
	}

	tx, err := k.app.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', '', true)`, memberID); err != nil {
		t.Fatal(err)
	}
	tag, err := tx.Exec(context.Background(), `UPDATE identity.workspace SET audit_client_details = false WHERE id = true`)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("member SQL UPDATE changed %d rows, want 0", tag.RowsAffected())
	}
}

func TestVerifyPassesAcrossTheClientDetailsSwitch(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")
	k.passkeySessions(t)
	for _, update := range []struct {
		name    string
		allowed bool
	}{{"Off", false}, {"On", true}} {
		if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace(update.name, update.allowed)); rec.Code != http.StatusOK {
			t.Fatalf("set %v = %d %s, want 200", update.allowed, rec.Code, rec.Body.String())
		}
		lastEvent(t, k.owner)
	}
	result, err := audit.Verify(context.Background(), k.owner, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK {
		t.Fatalf("audit.Verify = %+v, want OK across on, off, on rows", result)
	}
}

func TestAuditEventsShowEmptyClientDetails(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")
	k.passkeySessions(t)
	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Off", false)); rec.Code != http.StatusOK {
		t.Fatalf("turn off = %d %s, want 200", rec.Code, rec.Body.String())
	}
	lastEvent(t, k.owner)
	if rec := clientDetailsRequest(t, k, http.MethodPut, "/api/workspace", cookie, clientDetailsWorkspace("Off period", false)); rec.Code != http.StatusOK {
		t.Fatalf("off-period update = %d %s, want 200", rec.Code, rec.Body.String())
	}
	lastEvent(t, k.owner)
	rec := clientDetailsRequest(t, k, http.MethodGet, "/api/audit/events", cookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/audit/events = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var answer eventsAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	for _, raw := range answer.Events {
		if strings.Contains(string(raw), `"operation":"workspace.update"`) && strings.Contains(string(raw), `"ip":""`) && strings.Contains(string(raw), `"user_agent":""`) {
			return
		}
	}
	t.Fatalf("off-period audit response = %s, want workspace.update with empty src_endpoint.ip and http_request.user_agent", rec.Body.String())
}

func TestClientDetailsMissingWorkspaceStoresNeither(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")
	if _, err := k.owner.Exec(context.Background(), `DELETE FROM identity.workspace WHERE id = true`); err != nil {
		t.Fatal(err)
	}
	if rec := clientDetailsRequest(t, k, http.MethodDelete, "/api/session", cookie, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("sign out without workspace = %d %s, want 204", rec.Code, rec.Body.String())
	}
	row, _ := lastEvent(t, k.owner)
	if row.SourceIP != "" || row.UserAgent != "" {
		t.Fatalf("missing workspace row = (%q, %q), want empty client details", row.SourceIP, row.UserAgent)
	}
}

func TestClientDetailsFailedLookupStoresNothing(t *testing.T) {
	k := newKit(t)
	cookie := k.signInOwner(t, "ada@example.com")
	if _, err := k.owner.Exec(context.Background(), `REVOKE EXECUTE ON FUNCTION identity.audit_client_details_allowed() FROM upmo_app`); err != nil {
		t.Fatal(err)
	}
	if rec := clientDetailsRequest(t, k, http.MethodDelete, "/api/session", cookie, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("sign out after revoke = %d %s, want 500", rec.Code, rec.Body.String())
	}
	var pending int
	if err := k.owner.QueryRow(context.Background(), `SELECT count(*) FROM audit.pending WHERE action = 'auth.sign_out'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("revoked lookup stored %d auth.sign_out rows, want 0 after SQLSTATE 42501", pending)
	}
	_, err := k.app.Exec(context.Background(), `SELECT identity.audit_client_details_allowed()`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("revoked function call = %v, want SQLSTATE 42501", err)
	}
}

func TestClientDetailsFunctionGrants(t *testing.T) {
	owner, _ := setup(t)
	for _, role := range []struct {
		name string
		want bool
	}{{"upmo_app", true}, {"upmo_runner", false}, {"upmo_gateway", false}} {
		var got bool
		if err := owner.QueryRow(context.Background(), `SELECT has_function_privilege($1, 'identity.audit_client_details_allowed()'::regprocedure, 'EXECUTE')`, role.name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != role.want {
			t.Fatalf("%s EXECUTE audit_client_details_allowed = %v, want %v", role.name, got, role.want)
		}
	}
}

// Invariant 8: a sign-in the worker records for brain keeps brain's request
// id, address and user agent when the workspace stores client details, and
// neither when it does not, on the pending row and the sealed event.
func TestAuthAuditClientDetails(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		k := newKit(t)
		setClientDetails(t, k, allowed)
		token, err := k.passkeys.Bootstrap(context.Background(), "ada@example.com", "Ada")
		if err != nil {
			t.Fatal(err)
		}
		soft, err := webauthn.NewSoft()
		if err != nil {
			t.Fatal(err)
		}
		options := clientDetailsRequest(t, k, http.MethodPost, "/api/passkeys/link/options", "", map[string]string{"token": token})
		if options.Code != http.StatusOK {
			t.Fatalf("link options = %d %s", options.Code, options.Body.String())
		}
		registered, err := soft.Register("localhost", "http://localhost:5173", challengeOf(t, options.Body.Bytes()), userHandleOf(t, options.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string]any{"token": token, "response": json.RawMessage(registered)})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/passkeys/link/finish", bytes.NewReader(raw))
		req.RemoteAddr = "192.0.2.1:1000"
		req.Header.Set("User-Agent", clientDetailsAgent)
		req.AddCookie(&http.Cookie{Name: httpapi.ChallengeCookie, Value: cookieValue(t, options, httpapi.ChallengeCookie)})
		finish := httptest.NewRecorder()
		k.served.ServeHTTP(finish, req)
		if finish.Code != http.StatusNoContent {
			t.Fatalf("link finish = %d %s", finish.Code, finish.Body.String())
		}
		var sourceIP *string
		var userAgent, requestID, actorID, credentialID string
		if err := k.owner.QueryRow(context.Background(), `
			SELECT host(source_ip), user_agent, request_id::text, actor_id::text, credential_id::text
			FROM audit.pending WHERE action = 'auth.sign_in' AND outcome = 'success'`,
		).Scan(&sourceIP, &userAgent, &requestID, &actorID, &credentialID); err != nil {
			t.Fatal(err)
		}
		var sessionID, userID string
		if err := k.owner.QueryRow(context.Background(), `SELECT id::text, user_id::text FROM identity.sessions`).Scan(&sessionID, &userID); err != nil {
			t.Fatal(err)
		}
		if requestID != finish.Header().Get("X-Request-Id") || actorID != userID || credentialID != sessionID {
			t.Fatalf("sign-in row = (request %s actor %s credential %s), want (%s %s %s)", requestID, actorID, credentialID, finish.Header().Get("X-Request-Id"), userID, sessionID)
		}
		wantIP, wantAgent := "192.0.2.1", clientDetailsAgent
		if !allowed {
			wantIP, wantAgent = "", ""
		}
		gotIP := ""
		if sourceIP != nil {
			gotIP = *sourceIP
		}
		if gotIP != wantIP || (sourceIP == nil) == allowed || userAgent != wantAgent {
			t.Fatalf("allowed %t pending row = (ip %v agent %q), want (%q %q)", allowed, sourceIP, userAgent, wantIP, wantAgent)
		}
		row, _ := lastEvent(t, k.owner)
		if row.Action != audit.AuthSignIn || row.SourceIP != wantIP || row.UserAgent != wantAgent {
			t.Fatalf("allowed %t sealed row = (%s ip %q agent %q), want (auth.sign_in %q %q)", allowed, row.Action, row.SourceIP, row.UserAgent, wantIP, wantAgent)
		}
	}
}
