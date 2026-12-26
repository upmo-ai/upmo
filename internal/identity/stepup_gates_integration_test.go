//go:build integration

package identity_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/webauthn"
	"github.com/upmo-ai/upmo/internal/identity/domain"
)

type gateCall struct {
	label, method, path string
	body                []byte
}

// gateCalls are every route that needs a passkey step-up on a passkey
// account, aimed at Carl (joined), the Ops team and the Ops lead role.
func gateCalls(t *testing.T, carl domain.UserID, team, role, viewer, passkey string) []gateCall {
	return []gateCall{
		{"invite", http.MethodPost, "/api/members", jsonBody(t, map[string]string{"email": "lee@example.com", "name": "Lee", "role_id": viewer})},
		{"invite link", http.MethodPost, "/api/members/" + carl.String() + "/invite-link", nil},
		{"reset link", http.MethodPost, "/api/members/" + carl.String() + "/reset-link", nil},
		{"remove member", http.MethodDelete, "/api/members/" + carl.String(), nil},
		{"team create", http.MethodPost, "/api/teams", []byte(`{"name":"Platform"}`)},
		{"team add", http.MethodPost, "/api/teams/" + team + "/members", jsonBody(t, map[string]string{"user_id": carl.String()})},
		{"team remove", http.MethodDelete, "/api/teams/" + team + "/members/" + carl.String(), nil},
		{"role create", http.MethodPost, "/api/roles", []byte(`{"name":"Planner","permissions":["task:view"]}`)},
		{"role change", http.MethodPut, "/api/roles/" + role, []byte(`{"name":"Planners","permissions":["task:view"]}`)},
		{"role duplicate", http.MethodPost, "/api/roles/" + role + "/duplicate", []byte(`{"name":"Ops copy"}`)},
		{"role delete", http.MethodDelete, "/api/roles/" + role, nil},
		{"role set", http.MethodPut, "/api/members/" + carl.String() + "/role", jsonBody(t, map[string]string{"role_id": viewer})},
		{"token create", http.MethodPost, "/api/tokens", []byte(`{"name":"ci","scope":["task:view"],"days":7}`)},
		{"passkey add options", http.MethodPost, "/api/passkeys/options", nil},
		{"passkey add finish", http.MethodPost, "/api/passkeys/finish", []byte(`{}`)},
		{"passkey remove", http.MethodDelete, "/api/passkeys/" + passkey, nil},
		{"password set", http.MethodPut, "/api/password", []byte(`{"password":"` + stepUpPassword + `"}`)},
		{"password clear", http.MethodDelete, "/api/password", nil},
	}
}

// rows is every row the gated routes could write, as one text.
func (r *stepUpRig) rows(t *testing.T) string {
	t.Helper()
	var out string
	if err := r.owner.QueryRow(r.ctx, `SELECT concat_ws('|',
		(SELECT string_agg(concat_ws(',', id, role_id, joined_at, disabled_at, password_hash IS NULL), ';' ORDER BY id) FROM identity.users),
		(SELECT string_agg(concat_ws(',', id, name), ';' ORDER BY id) FROM identity.teams),
		(SELECT string_agg(concat_ws(',', team_id, user_id), ';' ORDER BY team_id, user_id) FROM identity.team_members),
		(SELECT string_agg(concat_ws(',', id, name, permissions::text), ';' ORDER BY id) FROM identity.roles),
		(SELECT count(*) FROM identity.api_tokens),
		(SELECT count(*) FROM identity.passkeys),
		(SELECT count(*) FROM identity.sign_in_links),
		(SELECT count(*) FROM identity.webauthn_challenges))`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *stepUpRig) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out string
	if err := r.owner.QueryRow(r.ctx, query, args...).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantField(t *testing.T, label string, rec *httptest.ResponseRecorder, want int, field string) string {
	t.Helper()
	var body map[string]any
	if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("%s = %d %s, want %d with %s", label, rec.Code, rec.Body.String(), want, field)
	}
	value, _ := body[field].(string)
	if value == "" {
		t.Fatalf("%s = %d %s, want a %s", label, rec.Code, rec.Body.String(), field)
	}
	return value
}

func wantStatus(t *testing.T, label string, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("%s = %d %s, want %d", label, rec.Code, rec.Body.String(), want)
	}
}

// A password, link or sso session, or a stale one, on a passkey account
// changes no member, team, role, token, passkey or password until a passkey
// step-up.
func TestStepUpGatesRefuseNonPasskeySessions(t *testing.T) {
	r := newStepUpRig(t)
	r.mountAdmin(t)
	carl := r.seedPerson(t, "carl@example.com", "Carl")
	team := r.text(t, `INSERT INTO identity.teams (name) VALUES ('Ops') RETURNING id::text`)
	if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1, $2)`, team, carl); err != nil {
		t.Fatal(err)
	}
	role := r.text(t, `INSERT INTO identity.roles (name, permissions) VALUES ('Ops lead', '{task:view}') RETURNING id::text`)
	viewer := r.text(t, `SELECT id::text FROM identity.roles WHERE key = 'viewer'`)
	passkey := r.text(t, `SELECT id::text FROM identity.passkeys WHERE user_id = $1`, r.ada)

	for _, tc := range []struct {
		name, method string
		h, m         int
	}{
		{"link", "link", 0, 10},
		{"password", "password", 0, 10},
		{"sso", "sso", 0, 10},
		{"stale passkey", "passkey", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.at(t, r.ada, tc.method, r.when(tc.h, tc.m))
			before := r.rows(t)
			for _, c := range gateCalls(t, carl, team, role, viewer, passkey) {
				refused(t, c.label, call(r.mux, c.method, c.path, r.cookie, c.body))
			}
			if after := r.rows(t); after != before {
				t.Fatalf("rows changed:\nbefore %s\nafter  %s", before, after)
			}
		})
	}

	t.Run("after step-up", func(t *testing.T) {
		r.at(t, r.ada, "link", r.when(0, 10))
		r.stepUp(t)
		do := func(method, path string, body []byte) *httptest.ResponseRecorder {
			return call(r.mux, method, path, r.cookie, body)
		}
		invited := do(http.MethodPost, "/api/members", jsonBody(t, map[string]string{"email": "lee@example.com", "name": "Lee", "role_id": viewer}))
		wantField(t,"invite", invited, http.StatusOK, "token")
		lee := wantField(t,"invite", invited, http.StatusOK, "id")
		wantField(t,"invite link", do(http.MethodPost, "/api/members/"+lee+"/invite-link", nil), http.StatusOK, "token")
		wantField(t,"reset link", do(http.MethodPost, "/api/members/"+carl.String()+"/reset-link", nil), http.StatusOK, "token")

		platform := wantField(t,"team create", do(http.MethodPost, "/api/teams", []byte(`{"name":"Platform"}`)), http.StatusOK, "id")
		wantStatus(t,"team add", do(http.MethodPost, "/api/teams/"+platform+"/members", jsonBody(t, map[string]string{"user_id": carl.String()})), http.StatusNoContent)
		wantStatus(t,"team remove", do(http.MethodDelete, "/api/teams/"+platform+"/members/"+carl.String(), nil), http.StatusNoContent)

		planner := wantField(t,"role create", do(http.MethodPost, "/api/roles", []byte(`{"name":"Planner","permissions":["task:view"]}`)), http.StatusOK, "id")
		wantStatus(t,"role change", do(http.MethodPut, "/api/roles/"+planner, []byte(`{"name":"Planners","permissions":["task:view"]}`)), http.StatusNoContent)
		copied := wantField(t,"role duplicate", do(http.MethodPost, "/api/roles/"+planner+"/duplicate", []byte(`{"name":"Planners copy"}`)), http.StatusOK, "id")
		wantStatus(t,"role delete", do(http.MethodDelete, "/api/roles/"+copied, nil), http.StatusNoContent)
		wantStatus(t,"role set", do(http.MethodPut, "/api/members/"+carl.String()+"/role", jsonBody(t, map[string]string{"role_id": viewer})), http.StatusNoContent)
		wantStatus(t,"remove member", do(http.MethodDelete, "/api/members/"+carl.String(), nil), http.StatusNoContent)

		if secret := wantField(t,"token create", do(http.MethodPost, "/api/tokens", []byte(`{"name":"ci","scope":["task:view"],"days":7}`)), http.StatusCreated, "secret"); !strings.HasPrefix(secret, "upmo_pat_") {
			t.Fatalf("token secret = %q, want upmo_pat_", secret)
		}

		addPasskey(t, r.mux, r.cookie)
		secondID := r.text(t, `SELECT id::text FROM identity.passkeys WHERE user_id = $1 AND id::text <> $2`, r.ada, passkey)
		wantField(t,"passkey remove", do(http.MethodDelete, "/api/passkeys/"+secondID, nil), http.StatusOK, "credential_id")
		wantStatus(t,"password set", do(http.MethodPut, "/api/password", []byte(`{"password":"`+stepUpPassword+`"}`)), http.StatusNoContent)
		wantStatus(t,"password clear", do(http.MethodDelete, "/api/password", nil), http.StatusNoContent)
	})
}

// addPasskey adds a new soft passkey through the add routes.
func addPasskey(t *testing.T, mux http.Handler, session string) {
	t.Helper()
	soft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	options := call(mux, http.MethodPost, "/api/passkeys/options", session, nil)
	wantStatus(t,"passkey add options", options, http.StatusOK)
	body, err := soft.Register("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/passkeys/finish", bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.9:1000"
	req.AddCookie(&http.Cookie{Name: httpapi.CookieName, Value: session})
	req.AddCookie(&http.Cookie{Name: httpapi.ChallengeCookie, Value: cookie(t, options, httpapi.ChallengeCookie)})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	wantStatus(t,"passkey add finish", rec, http.StatusNoContent)
}

// Every role meets the same step-up, then its own permissions.
func TestStepUpGatesByRole(t *testing.T) {
	const team, role = `{"name":"Platform"}`, `{"name":"Planner","permissions":["task:view"]}`
	const token = `{"name":"ci","scope":["task:view"],"days":7}`
	cases := []struct {
		name, role, method string
		run                func(t *testing.T, r *stepUpRig, bob string, stepUp func())
	}{
		{"admin", "admin", "link", func(t *testing.T, r *stepUpRig, bob string, stepUp func()) {
			invite := jsonBody(t, map[string]string{"email": "lee@example.com", "name": "Lee", "role_id": r.text(t, `SELECT id::text FROM identity.roles WHERE key = 'viewer'`)})
			refused(t, "invite", call(r.mux, http.MethodPost, "/api/members", bob, invite))
			stepUp()
			wantField(t,"invite", call(r.mux, http.MethodPost, "/api/members", bob, invite), http.StatusOK, "token")
			wantField(t,"team create", call(r.mux, http.MethodPost, "/api/teams", bob, []byte(team)), http.StatusOK, "id")
			wantField(t,"role create", call(r.mux, http.MethodPost, "/api/roles", bob, []byte(role)), http.StatusOK, "id")
		}},
		{"manager", "", "password", func(t *testing.T, r *stepUpRig, bob string, stepUp func()) {
			refused(t, "team create", call(r.mux, http.MethodPost, "/api/teams", bob, []byte(team)))
			stepUp()
			wantField(t,"team create", call(r.mux, http.MethodPost, "/api/teams", bob, []byte(team)), http.StatusOK, "id")
			invite := jsonBody(t, map[string]string{"email": "lee@example.com", "name": "Lee", "role_id": r.text(t, `SELECT id::text FROM identity.roles WHERE key = 'viewer'`)})
			if rec := call(r.mux, http.MethodPost, "/api/members", bob, invite); rec.Code != http.StatusForbidden || rec.Body.String() != "{\"error\":\"only owners and admins manage members\"}\n" {
				t.Fatalf("invite = %d %q, want 403 only owners and admins manage members", rec.Code, rec.Body.String())
			}
		}},
		{"member", "member", "link", func(t *testing.T, r *stepUpRig, bob string, stepUp func()) {
			refused(t, "token create", call(r.mux, http.MethodPost, "/api/tokens", bob, []byte(token)))
			stepUp()
			wantStatus(t,"token create", call(r.mux, http.MethodPost, "/api/tokens", bob, []byte(token)), http.StatusCreated)
			if rec := call(r.mux, http.MethodPost, "/api/teams", bob, []byte(team)); rec.Code != http.StatusForbidden || rec.Body.String() != "{\"error\":\"you cannot manage teams\"}\n" {
				t.Fatalf("team create = %d %q, want 403 you cannot manage teams", rec.Code, rec.Body.String())
			}
			if rec := call(r.mux, http.MethodPost, "/api/roles", bob, []byte(role)); rec.Code != http.StatusForbidden || rec.Body.String() != "{\"error\":\"you cannot manage roles\"}\n" {
				t.Fatalf("role create = %d %q, want 403 you cannot manage roles", rec.Code, rec.Body.String())
			}
		}},
		{"viewer", "viewer", "password", func(t *testing.T, r *stepUpRig, bob string, stepUp func()) {
			password := []byte(`{"password":"` + stepUpPassword + `"}`)
			refused(t, "password set", call(r.mux, http.MethodPut, "/api/password", bob, password))
			stepUp()
			wantStatus(t,"password set", call(r.mux, http.MethodPut, "/api/password", bob, password), http.StatusNoContent)
			wantStatus(t,"passkey add options", call(r.mux, http.MethodPost, "/api/passkeys/options", bob, nil), http.StatusOK)
			wantStatus(t,"token create", call(r.mux, http.MethodPost, "/api/tokens", bob, []byte(token)), http.StatusCreated)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newStepUpRig(t)
			r.mountAdmin(t)
			bobID, soft, bob := r.seedBob(t)
			roleKey := tc.role
			if roleKey == "" {
				lead := r.text(t, `INSERT INTO identity.roles (name, permissions) VALUES ('Team lead', '{teams:manage}') RETURNING id::text`)
				if _, err := r.owner.Exec(r.ctx, `UPDATE identity.users SET role_id = $2 WHERE id = $1`, bobID, lead); err != nil {
					t.Fatal(err)
				}
			} else if _, err := r.owner.Exec(r.ctx, `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = $2) WHERE id = $1`, bobID, roleKey); err != nil {
				t.Fatal(err)
			}
			r.at(t, bobID, tc.method, r.when(0, 10))
			tc.run(t, r, bob, func() { passkeyStepUp(t, r.mux, soft, bob, r.handle(t, bobID)) })
		})
	}
}
