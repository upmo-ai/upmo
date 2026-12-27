//go:build integration

package identity_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/webauthn"
	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/testutil/sealer"
)

const unauthorizedBody = "{\"error\":\"unauthorized\"}\n"

// seedPerson adds a joined member with no passkey and no session.
func (r *stepUpRig) seedPerson(t *testing.T, email, name string) domain.UserID {
	t.Helper()
	var id string
	if err := r.owner.QueryRow(r.ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, $2, $3, $4, (SELECT id FROM identity.roles WHERE key = 'member'), now())
		RETURNING id::text`, append(sealUser(t, sealer.NewEmail(t), email), name)...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	user, err := domain.ParseUserID(id)
	if err != nil {
		t.Fatal(err)
	}
	return user
}

// seedBob adds Bob with a real passkey and his own session, through a recover link.
func (r *stepUpRig) seedBob(t *testing.T) (domain.UserID, *webauthn.Soft, string) {
	t.Helper()
	bob := r.seedPerson(t, "bob@example.com", "Bob")
	token, err := asOwner(r.passkeys, r.owner).IssueLink(r.ctx, bob, "recover")
	if err != nil {
		t.Fatal(err)
	}
	soft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	return bob, soft, finishLink(t, r.mux, soft, token)
}

func (r *stepUpRig) handle(t *testing.T, user domain.UserID) []byte {
	t.Helper()
	var handle []byte
	if err := r.owner.QueryRow(r.ctx, `SELECT webauthn_handle FROM identity.users WHERE id = $1`, user).Scan(&handle); err != nil {
		t.Fatal(err)
	}
	return handle
}

// credentialIDs are the person's stored credential ids, base64url as the options carry them.
func (r *stepUpRig) credentialIDs(t *testing.T, user domain.UserID) []string {
	t.Helper()
	rows, err := r.owner.Query(r.ctx, `SELECT credential_id FROM identity.passkeys WHERE user_id = $1`, user)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id []byte
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, base64.RawURLEncoding.EncodeToString(id))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func (r *stepUpRig) insertPasskey(t *testing.T, user domain.UserID, credentialID []byte) {
	t.Helper()
	if _, err := r.owner.Exec(r.ctx, `
		INSERT INTO identity.passkeys (
		  user_id, credential_id, public_key, sign_count, aaguid, transports,
		  backup_eligible, backup_state, attestation, name, created_at)
		VALUES ($1, $2, $2, 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Spare', now())`,
		user, credentialID); err != nil {
		t.Fatal(err)
	}
}

// finishStepUp posts an assertion to step-up finish with the session and challenge cookies.
func finishStepUp(mux http.Handler, session, challenge string, assertion []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/passkeys/step-up/finish", bytes.NewReader(assertion))
	req.RemoteAddr = "198.51.100.9:1000"
	req.AddCookie(&http.Cookie{Name: httpapi.CookieName, Value: session})
	req.AddCookie(&http.Cookie{Name: httpapi.ChallengeCookie, Value: challenge})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// signedOut reports whether the answer clears the session cookie.
func signedOut(rec *httptest.ResponseRecorder) bool {
	for _, item := range rec.Result().Cookies() {
		if item.Name == httpapi.CookieName && item.Value == "" && item.MaxAge <= 0 {
			return true
		}
	}
	return false
}

// refusedKept asserts a 401 that leaves the session working.
func (r *stepUpRig) refusedKept(t *testing.T, label string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != unauthorizedBody {
		t.Fatalf("%s = %d %q, want 401 %q", label, rec.Code, rec.Body.String(), unauthorizedBody)
	}
	if signedOut(rec) {
		t.Fatalf("%s cleared the session cookie", label)
	}
	if session := call(r.mux, http.MethodGet, "/api/session", r.cookie, nil); session.Code != http.StatusOK {
		t.Fatalf("%s: session after = %d %s, want 200", label, session.Code, session.Body.String())
	}
}

func TestStepUpOptionsListOnlyOwnPasskeys(t *testing.T) {
	r := newStepUpRig(t)
	r.insertPasskey(t, r.ada, []byte("ada-second-passkey"))
	bob := r.seedPerson(t, "bob@example.com", "Bob")
	r.insertPasskey(t, bob, []byte("bob-only-passkey"))
	want := r.credentialIDs(t, r.ada)
	if len(want) != 2 {
		t.Fatalf("ada passkeys = %v, want 2", want)
	}

	rec := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", r.cookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("step-up options = %d %s", rec.Code, rec.Body.String())
	}
	var options struct {
		PublicKey struct {
			AllowCredentials []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"allowCredentials"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range options.PublicKey.AllowCredentials {
		if item.Type != "public-key" {
			t.Fatalf("descriptor type = %q, want public-key", item.Type)
		}
		got = append(got, item.ID)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("allowCredentials = %v, want %v", got, want)
	}
}

func TestStepUpUnknownCredentialKeepsSession(t *testing.T) {
	r := newStepUpRig(t)
	stranger, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	options := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", r.cookie, nil)
	if options.Code != http.StatusOK {
		t.Fatalf("step-up options = %d %s", options.Code, options.Body.String())
	}
	assertion, err := stranger.Login("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), r.handle(t, r.ada))
	if err != nil {
		t.Fatal(err)
	}
	r.refusedKept(t, "unknown passkey", finishStepUp(r.mux, r.cookie, cookie(t, options, httpapi.ChallengeCookie), assertion))
}

func TestStepUpForeignCredentialKeepsSession(t *testing.T) {
	r := newStepUpRig(t)
	bob, bobSoft, _ := r.seedBob(t)
	options := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", r.cookie, nil)
	if options.Code != http.StatusOK {
		t.Fatalf("step-up options = %d %s", options.Code, options.Body.String())
	}
	assertion, err := bobSoft.Login("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), r.handle(t, bob))
	if err != nil {
		t.Fatal(err)
	}
	r.refusedKept(t, "bob's passkey", finishStepUp(r.mux, r.cookie, cookie(t, options, httpapi.ChallengeCookie), assertion))
}

func TestStepUpOwnPasskeyPasses(t *testing.T) {
	r := newStepUpRig(t)
	r.insertPasskey(t, r.ada, []byte("ada-second-passkey"))
	r.at(t, r.ada, "passkey", r.when(-24, 11))
	refused(t, "stale PUT", call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(grantBody)))

	options := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", r.cookie, nil)
	if options.Code != http.StatusOK {
		t.Fatalf("step-up options = %d %s", options.Code, options.Body.String())
	}
	assertion, err := r.soft.Login("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), r.handle(t, r.ada))
	if err != nil {
		t.Fatal(err)
	}
	if rec := finishStepUp(r.mux, r.cookie, cookie(t, options, httpapi.ChallengeCookie), assertion); rec.Code != http.StatusNoContent {
		t.Fatalf("step-up finish = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if saved := call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(grantBody)); saved.Code != http.StatusOK {
		t.Fatalf("PUT after step-up = %d %s, want 200", saved.Code, saved.Body.String())
	}
}

func TestStepUpDisabledPersonSignsOut(t *testing.T) {
	r := newStepUpRig(t)
	options := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", r.cookie, nil)
	if options.Code != http.StatusOK {
		t.Fatalf("step-up options = %d %s", options.Code, options.Body.String())
	}
	assertion, err := r.soft.Login("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), r.handle(t, r.ada))
	if err != nil {
		t.Fatal(err)
	}
	// A second owner lets Ada be disabled.
	seedOwner(t, r.owner, r.ctx, "eve@example.com")
	if _, err := r.owner.Exec(r.ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1`, r.ada); err != nil {
		t.Fatal(err)
	}
	rec := finishStepUp(r.mux, r.cookie, cookie(t, options, httpapi.ChallengeCookie), assertion)
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != unauthorizedBody {
		t.Fatalf("disabled finish = %d %q, want 401 %q", rec.Code, rec.Body.String(), unauthorizedBody)
	}
	if !signedOut(rec) {
		t.Fatal("disabled finish kept the session cookie")
	}
}

func TestStepUpRefusesSignInChallenge(t *testing.T) {
	r := newStepUpRig(t)
	signIn := callJSON(r.mux, http.MethodPost, "/api/passkeys/sign-in/options", "", map[string]string{})
	if signIn.Code != http.StatusOK {
		t.Fatalf("sign-in options = %d %s", signIn.Code, signIn.Body.String())
	}
	assertion, err := r.soft.Login("localhost", "http://localhost:5173", publicChallenge(t, signIn.Body.Bytes()), r.handle(t, r.ada))
	if err != nil {
		t.Fatal(err)
	}
	r.refusedKept(t, "sign-in challenge", finishStepUp(r.mux, r.cookie, cookie(t, signIn, httpapi.ChallengeCookie), assertion))
}

func TestStepUpOptionsRefuseWithoutPasskeys(t *testing.T) {
	r := newStepUpRig(t)
	bob := r.seedPerson(t, "bob@example.com", "Bob")
	bobCookie, bobSession, err := ownerSessions(r.passkeys.Sessions, r.owner).Start(r.ctx, bob, "password", "")
	if err != nil {
		t.Fatal(err)
	}
	options := func() *httptest.ResponseRecorder {
		return call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", bobCookie, nil)
	}
	// No ceremony starts, and the session stays signed in.
	untouched := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		if signedOut(rec) {
			t.Fatal("options without a passkey cleared the session cookie")
		}
		for _, item := range rec.Result().Cookies() {
			if item.Name == httpapi.ChallengeCookie && item.Value != "" {
				t.Fatal("options without a passkey set a challenge cookie")
			}
		}
		var saved int
		if err := r.owner.QueryRow(r.ctx, `SELECT count(*) FROM identity.webauthn_challenges WHERE user_id = $1 OR user_id IS NULL`, bob).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if saved != 0 {
			t.Fatalf("challenges saved = %d, want 0", saved)
		}
		if session := call(r.mux, http.MethodGet, "/api/session", bobCookie, nil); session.Code != http.StatusOK {
			t.Fatalf("bob session after = %d %s, want 200", session.Code, session.Body.String())
		}
	}

	// No passkey and no password: there is no way to step up.
	rec := options()
	if rec.Code != http.StatusBadRequest || rec.Body.String() != unauthorizedBody {
		t.Fatalf("options with no passkey and no password = %d %q, want 400 %q", rec.Code, rec.Body.String(), unauthorizedBody)
	}
	untouched(rec)

	// No passkey but a password: the server says which one to ask for.
	if err := r.passwords.Set(r.ctx, bob, bobSession.ID, "bob@example.com", "Bob", stepUpPassword); err != nil {
		t.Fatal(err)
	}
	rec = options()
	if rec.Code != http.StatusConflict || rec.Body.String() != usePasswordBody {
		t.Fatalf("options with a password and no passkey = %d %q, want 409 %q", rec.Code, rec.Body.String(), usePasswordBody)
	}
	untouched(rec)
}

func TestStepUpRefusesAnotherPersonsChallenge(t *testing.T) {
	r := newStepUpRig(t)
	_, _, bobCookie := r.seedBob(t)
	bobOptions := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", bobCookie, nil)
	if bobOptions.Code != http.StatusOK {
		t.Fatalf("bob step-up options = %d %s", bobOptions.Code, bobOptions.Body.String())
	}
	assertion, err := r.soft.Login("localhost", "http://localhost:5173", publicChallenge(t, bobOptions.Body.Bytes()), r.handle(t, r.ada))
	if err != nil {
		t.Fatal(err)
	}
	r.refusedKept(t, "bob's challenge", finishStepUp(r.mux, r.cookie, cookie(t, bobOptions, httpapi.ChallengeCookie), assertion))
}

// hashOf is the token hash of a session cookie, the proof brain sends the
// worker.
func hashOf(t *testing.T, cookie string) []byte {
	t.Helper()
	token, err := domain.ParseToken(cookie)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Hash(token)
}

// Invariant 5: a passkey step-up freshens the live session that asked. With
// no session brain refuses, and the worker itself refuses a session that
// ended after its options were issued, leaving no step-up event.
func TestStepUpPasskey(t *testing.T) {
	r := newStepUpRig(t)
	r.at(t, r.ada, "passkey", r.when(-1, 0))
	if rec := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", "", nil); rec.Code != http.StatusUnauthorized || rec.Body.String() != unauthorizedBody {
		t.Fatalf("options without a session = %d %q, want 401", rec.Code, rec.Body.String())
	}
	r.stepUp(t)
	if method, at := r.signedIn(t, r.ada); method != "passkey" || !at.Equal(*r.clock) {
		t.Fatalf("step-up left (%s, %s), want (passkey, %s)", method, at, *r.clock)
	}

	options := call(r.mux, http.MethodPost, "/api/passkeys/step-up/options", r.cookie, nil)
	if options.Code != http.StatusOK {
		t.Fatalf("options = %d %s", options.Code, options.Body.String())
	}
	assertion, err := r.soft.Login("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), r.handle(t, r.ada))
	if err != nil {
		t.Fatal(err)
	}
	challenge := cookie(t, options, httpapi.ChallengeCookie)
	var stepUps int
	if err := r.owner.QueryRow(r.ctx, `SELECT count(*) FROM audit.pending WHERE action = 'auth.step_up'`).Scan(&stepUps); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(r.ctx, `DELETE FROM identity.sessions WHERE user_id = $1`, r.ada); err != nil {
		t.Fatal(err)
	}
	if err := r.worker.Auth(t).FinishStepUp(r.ctx, hashOf(t, r.cookie), challenge, assertion); !errors.Is(err, app.ErrNotSignedIn) {
		t.Fatalf("worker step-up of an ended session = %v, want %v", err, app.ErrNotSignedIn)
	}
	if rec := finishStepUp(r.mux, r.cookie, challenge, assertion); rec.Code != http.StatusUnauthorized {
		t.Fatalf("brain step-up of an ended session = %d %s, want 401", rec.Code, rec.Body.String())
	}
	var after int
	if err := r.owner.QueryRow(r.ctx, `SELECT count(*) FROM audit.pending WHERE action = 'auth.step_up'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != stepUps {
		t.Fatalf("step-up events = %d after the refusals, want %d", after, stepUps)
	}
}
