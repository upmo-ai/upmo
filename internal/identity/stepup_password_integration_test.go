//go:build integration

package identity_test

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/identity"
	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/testutil/sealer"
)

const usePasswordBody = "{\"error\":\"use password\"}\n"

// mountAdmin adds the team, role, member and token routes to the rig, on its clock.
func (r *stepUpRig) mountAdmin(t *testing.T) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	now := func() time.Time { return *r.clock }
	teams := identity.Teams(r.pool, log)
	teams.Now = now
	roles := identity.Roles(r.pool, log)
	roles.Now = now
	members := identity.Members(r.pool, sealer.NewEmail(t), "https://upmo.test", nil, log)
	members.Now = now
	members.Worker = r.passkeys.Worker
	tokens := identity.APITokens(r.pool, log)
	tokens.Now = now
	identity.MountTeams(r.mux, teams, r.passkeys.Sessions)
	identity.MountRoles(r.mux, roles, r.passkeys.Sessions)
	identity.MountMembers(r.mux, members, r.passkeys.Sessions)
	(httpapi.Tokens{Tokens: tokens, Sessions: r.passkeys.Sessions}).Mount(r.mux)
}

// passwordSession adds a person with a system role, a password, no passkey and
// a password session signed in before the step-up window.
func (r *stepUpRig) passwordSession(t *testing.T, role, email, name string) string {
	t.Helper()
	var id string
	if err := r.owner.QueryRow(r.ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, $2, $3, $4, (SELECT id FROM identity.roles WHERE key = $5), now())
		RETURNING id::text`, append(sealUser(t, sealer.NewEmail(t), email), name, role)...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	user, err := domain.ParseUserID(id)
	if err != nil {
		t.Fatal(err)
	}
	cookie, session, err := ownerSessions(r.passkeys.Sessions, r.owner).Start(r.ctx, user, "password", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.passwords.Set(r.ctx, user, session.ID, email, name, stepUpPassword); err != nil {
		t.Fatal(err)
	}
	r.at(t, user, "password", r.when(-24, 11))
	return cookie
}

// A person with a password and no passkey steps up with that password. It
// opens what their role allows: teams, roles and members for an admin.
func TestPasswordOnlyStepUpUnlocksTeamsRolesMembers(t *testing.T) {
	r := newStepUpRig(t)
	r.mountAdmin(t)
	pat := r.passwordSession(t, "admin", "pat@example.com", "Pat")
	team := []byte(`{"name":"Platform"}`)
	role := []byte(`{"name":"Planner","permissions":["task:view"]}`)
	verify := []byte(`{"password":"` + stepUpPassword + `"}`)

	refused(t, "stale team", call(r.mux, http.MethodPost, "/api/teams", pat, team))
	refused(t, "stale role", call(r.mux, http.MethodPost, "/api/roles", pat, role))
	if rec := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", pat, nil); rec.Code != http.StatusConflict || rec.Body.String() != usePasswordBody {
		t.Fatalf("options = %d %q, want 409 %q", rec.Code, rec.Body.String(), usePasswordBody)
	}
	if rec := call(r.mux, http.MethodPost, "/api/session/verify/password", pat, []byte(`{"password":"wrong horse battery"}`)); rec.Code != http.StatusUnauthorized || rec.Body.String() != wrongPasswordBody {
		t.Fatalf("verify with a wrong password = %d %q, want 401 %q", rec.Code, rec.Body.String(), wrongPasswordBody)
	}
	refused(t, "team after a wrong password", call(r.mux, http.MethodPost, "/api/teams", pat, team))

	if rec := call(r.mux, http.MethodPost, "/api/session/verify/password", pat, verify); rec.Code != http.StatusNoContent {
		t.Fatalf("verify = %d %q, want 204", rec.Code, rec.Body.String())
	}
	created := call(r.mux, http.MethodPost, "/api/teams", pat, team)
	var madeTeam struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &madeTeam); created.Code != http.StatusOK || err != nil {
		t.Fatalf("team after verify = %d %s, want 200 with an id", created.Code, created.Body.String())
	}

	createdRole := call(r.mux, http.MethodPost, "/api/roles", pat, role)
	var madeRole struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createdRole.Body.Bytes(), &madeRole); createdRole.Code != http.StatusOK || err != nil {
		t.Fatalf("role after verify = %d %s, want 200 with an id", createdRole.Code, createdRole.Body.String())
	}
	if rec := call(r.mux, http.MethodPut, "/api/roles/"+madeRole.ID, pat, []byte(`{"name":"Planners","permissions":["task:view"]}`)); rec.Code != http.StatusNoContent {
		t.Fatalf("role change after verify = %d %s, want 204", rec.Code, rec.Body.String())
	}

	var memberRole string
	if err := r.pool.QueryRow(r.ctx, `SELECT id::text FROM identity.roles WHERE key = 'member'`).Scan(&memberRole); err != nil {
		t.Fatal(err)
	}
	var madeMember struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	invited := call(r.mux, http.MethodPost, "/api/members", pat, jsonBody(t, map[string]string{
		"email": "lee@example.com", "name": "Lee", "role_id": memberRole,
	}))
	if err := json.Unmarshal(invited.Body.Bytes(), &madeMember); invited.Code != http.StatusOK || err != nil || madeMember.Token == "" {
		t.Fatalf("invite after verify = %d %s, want 200 with a token", invited.Code, invited.Body.String())
	}
	added := call(r.mux, http.MethodPost, "/api/teams/"+madeTeam.ID+"/members", pat, jsonBody(t, map[string]string{"user_id": r.ada.String()}))
	if added.Code < 200 || added.Code >= 300 {
		t.Fatalf("team member after verify = %d %s, want 2xx", added.Code, added.Body.String())
	}
	if rec := call(r.mux, http.MethodPost, "/api/tokens", pat, []byte(`{"name":"ci","scope":["task:view"],"days":7}`)); rec.Code != http.StatusCreated {
		t.Fatalf("token after verify = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if rec := call(r.mux, http.MethodPut, "/api/password", pat, verify); rec.Code != http.StatusNoContent {
		t.Fatalf("password set after verify = %d %s, want 204", rec.Code, rec.Body.String())
	}
}

// A confirmed password opens only what the role allows: a viewer still cannot manage teams.
func TestPasswordOnlyStepUpKeepsViewerOutOfTeams(t *testing.T) {
	r := newStepUpRig(t)
	r.mountAdmin(t)
	val := r.passwordSession(t, "viewer", "val@example.com", "Val")
	team := []byte(`{"name":"Platform"}`)

	refused(t, "stale team", call(r.mux, http.MethodPost, "/api/teams", val, team))
	if rec := call(r.mux, http.MethodPost, "/api/session/verify/password", val, []byte(`{"password":"`+stepUpPassword+`"}`)); rec.Code != http.StatusNoContent {
		t.Fatalf("verify = %d %q, want 204", rec.Code, rec.Body.String())
	}
	if rec := call(r.mux, http.MethodPost, "/api/teams", val, team); rec.Code != http.StatusForbidden || rec.Body.String() != "{\"error\":\"you cannot manage teams\"}\n" {
		t.Fatalf("team after verify = %d %q, want 403 you cannot manage teams", rec.Code, rec.Body.String())
	}
}

// Invariant 4: a password step-up freshens only a session whose person has
// no passkey, checked by the worker, which also refuses one brain did not.
func TestStepUpPassword(t *testing.T) {
	r := newAuthRig(t)
	verify := func(session string) *httptest.ResponseRecorder {
		return postPassword(t, r.mux, http.MethodPost, "/api/session/verify/password", session, map[string]string{"password": stepUpPassword})
	}
	old := r.clock.Add(-time.Hour)

	bea := r.person(t, "bea@example.com", "owner", stepUpPassword)
	beaCookie, beaHash := r.session(t, bea, "password", old)
	if rec := verify(beaCookie); rec.Code != http.StatusNoContent {
		t.Fatalf("step-up without a passkey = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if method, at := r.signedIn(t, beaHash); method != "password" || !at.Equal(r.clock) {
		t.Fatalf("step-up left (%s, %s), want (password, %s)", method, at, r.clock)
	}

	ada := r.person(t, "ada@example.com", "owner", stepUpPassword)
	r.passkey(t, ada)
	adaCookie, adaHash := r.session(t, ada, "password", old)
	if rec := verify(adaCookie); rec.Code != http.StatusForbidden || rec.Body.String() != usePasskeyBody {
		t.Fatalf("step-up with a passkey = %d %q, want 403 %q", rec.Code, rec.Body.String(), usePasskeyBody)
	}
	if method, at := r.signedIn(t, adaHash); method != "password" || !at.Equal(old) {
		t.Fatalf("refused step-up left (%s, %s), want (password, %s)", method, at, old)
	}
	if _, err := r.worker.Auth(t).PasswordStepUp(r.ctx, adaHash, "ada@example.com", stepUpPassword, "198.51.100.20"); !errors.Is(err, app.ErrUsePasskey) {
		t.Fatalf("worker step-up with a passkey = %v, want %v", err, app.ErrUsePasskey)
	}
	if method, at := r.signedIn(t, adaHash); method != "password" || !at.Equal(old) {
		t.Fatalf("worker-refused step-up left (%s, %s), want (password, %s)", method, at, old)
	}
	if n := r.count(t, `SELECT count(*) FROM audit.pending WHERE action = 'auth.step_up' AND target_id = (SELECT id::text FROM identity.sessions WHERE token_hash = $1)`, adaHash); n != 0 {
		t.Fatalf("step-up events for a refused session = %d, want 0", n)
	}
}
