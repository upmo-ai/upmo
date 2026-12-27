//go:build integration

package identity_test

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

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/webauthn"
	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/testutil/sealer"
	"github.com/upmo-ai/upmo/internal/testutil/workerkeys"
)

// authRig is brain's identity routes on the app pool behind the audit
// middleware, and the real worker on the owner pool, on one clock that
// starts at the database's now.
type authRig struct {
	owner, app *pgxpool.Pool
	ctx        context.Context
	clock      time.Time
	worker     *workerkeys.Worker
	passkeys   app.Passkeys
	mux        http.Handler
}

func newAuthRig(t *testing.T) *authRig {
	t.Helper()
	owner, pool, ctx := upBoth(t)
	r := &authRig{owner: owner, app: pool, ctx: ctx, clock: dbNow(t, ctx, owner)}
	now := func() time.Time { return r.clock }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.worker = workerkeys.StartAt(t, owner, sealer.Ring(t), now)
	emails := sealer.WorkerEmailOn(t, r.worker)
	sessions := identity.Sessions(pool, domain.IdleTimeout, domain.MaxAge)
	sessions.Now = now
	passkeys, err := identity.Passkeys(pool, emails, sessions, "http://localhost:5173", "localhost", log)
	if err != nil {
		t.Fatal(err)
	}
	passkeys.Now = now
	passwords := identity.Passwords(pool, emails, sessions)
	passwords.Keys = sealer.PasswordsOn(t, r.worker)
	passwords.Now = now
	members := identity.Members(pool, emails, "http://localhost:5173", nil, log)
	members.Now = now
	auth := r.worker.Auth(t)
	passkeys.Worker, passwords.Worker, members.Worker = auth, auth, auth
	mux := http.NewServeMux()
	identity.MountSessions(mux, sessions, log, passwords.HasPassword)
	identity.MountPasskeys(mux, passkeys, passwords, nil)
	identity.MountMembers(mux, members, sessions)
	r.passkeys = passkeys
	r.mux = audit.Middleware(audit.Routes(), mux, pool, "brain", nil, log)(mux)
	return r
}

// person seeds a joined, enabled person with role, and password when it is
// not empty, sealed as the worker stores it.
func (r *authRig) person(t *testing.T, email, role, password string) domain.UserID {
	t.Helper()
	roleID := ""
	if err := r.owner.QueryRow(r.ctx, `SELECT id::text FROM identity.roles WHERE key = $1`, role).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	id, err := domain.ParseUserID(seedPerson(t, r.owner, r.ctx, email, roleID, true, false))
	if err != nil {
		t.Fatal(err)
	}
	if password != "" {
		hash, err := domain.HashPassword(password)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(r.ctx, `UPDATE identity.users SET password_hash = $2 WHERE id = $1`, id, sealer.Seal(t, id, hash)); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// session opens a session for user as the worker would, with method and
// signedIn as its last sign-in, and returns the cookie and the token hash.
func (r *authRig) session(t *testing.T, user domain.UserID, method string, signedIn time.Time) (string, []byte) {
	t.Helper()
	sessions := identity.Sessions(r.owner, domain.IdleTimeout, domain.MaxAge)
	sessions.Now = func() time.Time { return r.clock }
	text, session, err := sessions.Start(r.ctx, user, method, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(r.ctx, `UPDATE identity.sessions SET signed_in_at = $2 WHERE id = $1`, session.ID, signedIn); err != nil {
		t.Fatal(err)
	}
	return text, session.TokenHash
}

// passkey seeds a passkey for user as the owner.
func (r *authRig) passkey(t *testing.T, user domain.UserID) {
	t.Helper()
	if _, err := r.owner.Exec(r.ctx, `
		INSERT INTO identity.passkeys (
		  user_id, credential_id, public_key, sign_count, aaguid, transports,
		  backup_eligible, backup_state, attestation, name, created_at)
		VALUES ($1, $2, $2, 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Passkey', now())`, user, randomHash(t)); err != nil {
		t.Fatal(err)
	}
}

func (r *authRig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.owner.QueryRow(r.ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// signedIn is the stored method and sign-in time of the session hash.
func (r *authRig) signedIn(t *testing.T, hash []byte) (string, time.Time) {
	t.Helper()
	var method string
	var at time.Time
	if err := r.owner.QueryRow(r.ctx, `SELECT sign_in_method, signed_in_at FROM identity.sessions WHERE token_hash = $1`, hash).Scan(&method, &at); err != nil {
		t.Fatal(err)
	}
	return method, at.UTC()
}

// Invariants 4 and 8: brain's password sign-in reaches the worker, which
// checks the password and opens the session with its sign-in event, named
// for the person and the session. A wrong password opens none, and the
// denied event still names whom it was for.
func TestPasswordFlows(t *testing.T) {
	r := newAuthRig(t)
	ada := r.person(t, "ada@example.com", "owner", "correct horse battery")
	signIn := func(password string) *httptest.ResponseRecorder {
		return postPassword(t, r.mux, http.MethodPost, "/api/sign-in/password", "", map[string]string{"email": "ada@example.com", "password": password})
	}

	ok := signIn("correct horse battery")
	if ok.Code != http.StatusOK || ok.Body.String() != `{"offer_passkey":true}`+"\n" {
		t.Fatalf("sign-in = %d %q, want 200 and the passkey offer", ok.Code, ok.Body.String())
	}
	cookieText := cookie(t, ok, httpapi.CookieName)
	if got := call(r.mux, http.MethodGet, "/api/session", cookieText, nil); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"sign_in_method":"password"`) {
		t.Fatalf("session = %d %s", got.Code, got.Body.String())
	}
	var sessionID string
	if err := r.owner.QueryRow(r.ctx, `SELECT id::text FROM identity.sessions WHERE user_id = $1`, ada).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	var actor, credential, target, service, method, requestID string
	if err := r.owner.QueryRow(r.ctx, `
		SELECT actor_id::text, credential_id::text, target_id, service, changes->'values'->'method'->>'to', request_id::text
		FROM audit.pending WHERE action = 'auth.sign_in' AND outcome = 'success'`).Scan(&actor, &credential, &target, &service, &method, &requestID); err != nil {
		t.Fatal(err)
	}
	if actor != ada.String() || credential != sessionID || target != sessionID || service != "brain" || method != "password" || requestID != ok.Header().Get("X-Request-Id") {
		t.Fatalf("sign-in event = (%s %s %s %s %s %s), want (%s %s %s brain password %s)", actor, credential, target, service, method, requestID, ada, sessionID, sessionID, ok.Header().Get("X-Request-Id"))
	}

	wrong := signIn("wrong horse battery")
	if wrong.Code != http.StatusUnauthorized || wrong.Body.String() != wrongPasswordBody {
		t.Fatalf("wrong password = %d %q, want 401 %q", wrong.Code, wrong.Body.String(), wrongPasswordBody)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.sessions WHERE user_id = $1`, ada); n != 1 {
		t.Fatalf("sessions after a wrong password = %d, want 1", n)
	}
	var reason, denied string
	if err := r.owner.QueryRow(r.ctx, `
		SELECT reason, target_id FROM audit.pending WHERE action = 'auth.sign_in' AND outcome = 'denied'`).Scan(&reason, &denied); err != nil {
		t.Fatal(err)
	}
	if reason != "bad_credential" || denied != ada.String() {
		t.Fatalf("denied event = (%q %q), want (bad_credential %s)", reason, denied, ada)
	}
}

const (
	tryAgain          = `{"error":"try again"}` + "\n"
	wrongPasswordBody = `{"error":"Email or password is wrong"}` + "\n"
)

// storedPassword is a person's stored password as the owner reads it, ""
// for none. A set one must be five fields under k1 that open to a PHC.
func storedPassword(t *testing.T, ctx context.Context, owner *pgxpool.Pool, id string) string {
	t.Helper()
	var stored *string
	if err := owner.QueryRow(ctx, `SELECT password_hash FROM identity.users WHERE id = $1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == nil {
		return ""
	}
	user, err := domain.ParseUserID(id)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(*stored, ":")
	hash, err := sealer.Open(t, user, *stored)
	if len(parts) != 5 || parts[0] != "k1" || strings.Contains(*stored, "$argon2id$") || err != nil || !strings.HasPrefix(hash, "$argon2id$") {
		t.Fatalf("stored password %s opens to a PHC %t (%v), want five fields under k1", *stored, strings.HasPrefix(hash, "$argon2id$"), err)
	}
	return *stored
}

// Invariant 9: brain's password routes over the real worker. Change, clear
// while a passkey remains, a recover link then a new password, an invite
// accepted with a password, and the step-up re-check all work; with the
// worker stopped, sign-in and set answer try again and start no session.
func TestPasswordFlowsThroughTheWorker(t *testing.T) {
	owner, pool, ctx := upBoth(t)
	clock := dbNow(t, ctx, owner)
	now := func() time.Time { return clock }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	worker := workerkeys.StartAt(t, owner, sealer.Ring(t), now)
	emails := sealer.WorkerEmailOn(t, worker)
	sessions := identity.Sessions(pool, domain.IdleTimeout, domain.MaxAge)
	sessions.Now = now
	passkeys, err := identity.Passkeys(pool, emails, sessions, "http://localhost:5173", "localhost", log)
	if err != nil {
		t.Fatal(err)
	}
	passkeys.Now = now
	passwords := identity.Passwords(pool, emails, sessions)
	passwords.Keys = sealer.PasswordsOn(t, worker)
	passwords.Now = now
	members := identity.Members(pool, emails, "https://upmo.test", nil, log)
	members.Now = now
	auth := worker.Auth(t)
	passkeys.Worker, passwords.Worker, members.Worker = auth, auth, auth
	mux := http.NewServeMux()
	identity.MountSessions(mux, sessions, log, passwords.HasPassword)
	identity.MountPasskeys(mux, passkeys, passwords, nil)
	identity.MountMembers(mux, members, sessions)
	signIn := func(email, password string) *httptest.ResponseRecorder {
		return postPassword(t, mux, http.MethodPost, "/api/sign-in/password", "", map[string]string{"email": email, "password": password})
	}
	set := func(session, password string) *httptest.ResponseRecorder {
		return postPassword(t, mux, http.MethodPut, "/api/password", session, map[string]string{"password": password})
	}

	link, err := passkeys.Bootstrap(ctx, "ada@example.com", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	soft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	ada := steppedLink(t, mux, soft, link)
	adaID := userByEmail(t, pool, ctx, "ada@example.com")

	// Set, then change: each is a new five-field value, and only the new
	// password signs in.
	if rec := set(ada, "correct horse battery"); rec.Code != http.StatusNoContent {
		t.Fatalf("set = %d %s", rec.Code, rec.Body.String())
	}
	first := storedPassword(t, ctx, owner, adaID)
	if rec := set(ada, "another horse battery"); rec.Code != http.StatusNoContent {
		t.Fatalf("change = %d %s", rec.Code, rec.Body.String())
	}
	if changed := storedPassword(t, ctx, owner, adaID); changed == first {
		t.Fatal("the change kept the stored value")
	}
	if rec := signIn("ada@example.com", "correct horse battery"); rec.Code != http.StatusUnauthorized || rec.Body.String() != wrongPasswordBody {
		t.Fatalf("old password = %d %q", rec.Code, rec.Body.String())
	}
	adaPassword := signIn("ada@example.com", "another horse battery")
	if adaPassword.Code != http.StatusOK {
		t.Fatalf("new password = %d %s", adaPassword.Code, adaPassword.Body.String())
	}
	// A password session on a passkey account adds and removes no passkey,
	// and a password is no step-up for it.
	lostSession := cookie(t, adaPassword, httpapi.CookieName)
	var oldPasskey string
	if err := owner.QueryRow(ctx, `SELECT id::text FROM identity.passkeys WHERE user_id = $1`, adaID).Scan(&oldPasskey); err != nil {
		t.Fatal(err)
	}
	refused(t, "add options on a password session", call(mux, http.MethodPost, "/api/passkeys/options", lostSession, nil))
	refused(t, "remove on a password session", call(mux, http.MethodDelete, "/api/passkeys/"+oldPasskey, lostSession, nil))
	if rec := postPassword(t, mux, http.MethodPost, "/api/session/verify/password", lostSession, map[string]string{"password": "another horse battery"}); rec.Code != http.StatusForbidden || rec.Body.String() != usePasskeyBody {
		t.Fatalf("verify on a passkey account = %d %q, want 403 %q", rec.Code, rec.Body.String(), usePasskeyBody)
	}

	// Clear while the passkey remains: nothing is stored and the password no
	// longer signs in.
	if rec := postPassword(t, mux, http.MethodDelete, "/api/password", ada, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("clear = %d %s", rec.Code, rec.Body.String())
	}
	if stored := storedPassword(t, ctx, owner, adaID); stored != "" {
		t.Fatalf("stored after clear = %q", stored)
	}
	if rec := call(mux, http.MethodGet, "/api/session", ada, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"has_password":false`) {
		t.Fatalf("session after clear = %d %s", rec.Code, rec.Body.String())
	}
	if rec := signIn("ada@example.com", "another horse battery"); rec.Code != http.StatusUnauthorized || rec.Body.String() != wrongPasswordBody {
		t.Fatalf("cleared password = %d %q", rec.Code, rec.Body.String())
	}

	// A recover link, then a new password.
	token, err := ownerMembers(members, owner).Recover(ctx, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// A recover link is for a lost device: a new authenticator.
	lost, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	recovered := finishLink(t, mux, lost, token)
	refused(t, "set on the recover link session", set(recovered, "recovered horse battery"))
	passkeyStepUp(t, mux, lost, recovered, handleOf(t, ctx, pool))
	if rec := set(recovered, "recovered horse battery"); rec.Code != http.StatusNoContent {
		t.Fatalf("set after recover = %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(mux, http.MethodDelete, "/api/passkeys/"+oldPasskey, recovered, nil); rec.Code != http.StatusOK {
		t.Fatalf("remove the lost passkey = %d %s", rec.Code, rec.Body.String())
	}
	var left []struct {
		ID string `json:"id"`
	}
	if rec := call(mux, http.MethodGet, "/api/passkeys", recovered, nil); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &left) != nil || len(left) != 1 {
		t.Fatalf("passkeys after recover = %d %s, want exactly 1", rec.Code, rec.Body.String())
	}
	storedPassword(t, ctx, owner, adaID)
	if rec := signIn("ada@example.com", "recovered horse battery"); rec.Code != http.StatusOK {
		t.Fatalf("sign-in after recover = %d %s", rec.Code, rec.Body.String())
	}

	// An invite accepted, then a password for the new member.
	var memberRole string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM identity.roles WHERE key = 'member'`).Scan(&memberRole); err != nil {
		t.Fatal(err)
	}
	rec := call(mux, http.MethodPost, "/api/members", recovered, jsonBody(t, map[string]string{
		"email": "bob@example.com", "name": "Bob", "role_id": memberRole,
	}))
	var invited struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &invited); rec.Code != http.StatusOK || err != nil || invited.Token == "" {
		t.Fatalf("invite = %d %s", rec.Code, rec.Body.String())
	}
	bobSoft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	bob := steppedLink(t, mux, bobSoft, invited.Token)
	if rec := set(bob, "tide copper leaflet"); rec.Code != http.StatusNoContent {
		t.Fatalf("invited set = %d %s", rec.Code, rec.Body.String())
	}
	storedPassword(t, ctx, owner, invited.ID)
	// The re-check below is a password-only step-up, so Bob gives up the passkey he made from the link.
	var keys []struct {
		ID string `json:"id"`
	}
	if rec := call(mux, http.MethodGet, "/api/passkeys", bob, nil); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &keys) != nil {
		t.Fatalf("bob passkeys = %d %s", rec.Code, rec.Body.String())
	}
	for _, key := range keys {
		if rec := call(mux, http.MethodDelete, "/api/passkeys/"+key.ID, bob, nil); rec.Code != http.StatusOK {
			t.Fatalf("bob removes his passkey = %d %s", rec.Code, rec.Body.String())
		}
	}
	signed := signIn("bob@example.com", "tide copper leaflet")
	if signed.Code != http.StatusOK {
		t.Fatalf("invited sign-in = %d %s", signed.Code, signed.Body.String())
	}
	bobPassword := cookie(t, signed, httpapi.CookieName)

	// The step-up re-check: a stale session may not set, the session's own
	// password makes it fresh, and another person's password does not.
	clock = clock.Add(11 * time.Minute)
	if rec := set(bobPassword, "tide copper leaflet!"); rec.Code != http.StatusForbidden {
		t.Fatalf("stale set = %d %s", rec.Code, rec.Body.String())
	}
	if rec := postPassword(t, mux, http.MethodPost, "/api/session/verify/password", bobPassword, map[string]string{"password": "recovered horse battery"}); rec.Code != http.StatusUnauthorized || rec.Body.String() != wrongPasswordBody {
		t.Fatalf("verify with Ada's password = %d %q", rec.Code, rec.Body.String())
	}
	if rec := postPassword(t, mux, http.MethodPost, "/api/session/verify/password", bobPassword, map[string]string{"password": "tide copper leaflet"}); rec.Code != http.StatusNoContent {
		t.Fatalf("verify = %d %s", rec.Code, rec.Body.String())
	}
	if rec := set(bobPassword, "tide copper leaflet!"); rec.Code != http.StatusNoContent {
		t.Fatalf("set after verify = %d %s", rec.Code, rec.Body.String())
	}

	// The worker stops: try again, never a match, and no session starts.
	before := storedPassword(t, ctx, owner, invited.ID)
	var count int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM identity.sessions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	worker.Stop()
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"sign-in": signIn("bob@example.com", "tide copper leaflet!"),
		"set":     set(bobPassword, "tide copper leaflet?"),
	} {
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != tryAgain || rec.Header().Get("Retry-After") != "1" {
			t.Errorf("%s with the worker down = %d %q retry %q, want 503 %q", name, rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"), tryAgain)
		}
	}
	var after int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM identity.sessions`).Scan(&after); err != nil || after != count {
		t.Fatalf("sessions = %d %v, want %d", after, err, count)
	}
	if stored := storedPassword(t, ctx, owner, invited.ID); stored != before {
		t.Fatal("the stored password changed while the worker was down")
	}
}

// Five wrong passwords a minute is the worker's limit for an address. The
// sixth check is refused with the right password too, and the session stays stale.
func TestStepUpPasswordVerifyIsLimited(t *testing.T) {
	owner, pool, ctx := upBoth(t)
	clock := dbNow(t, ctx, owner)
	now := func() time.Time { return clock }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	worker := workerkeys.StartAt(t, owner, sealer.Ring(t), now)
	sessions := identity.Sessions(pool, domain.IdleTimeout, domain.MaxAge)
	sessions.Now = now
	emails := sealer.WorkerEmailOn(t, worker)
	passkeys, err := identity.Passkeys(pool, emails, sessions, "http://localhost:5173", "localhost", log)
	if err != nil {
		t.Fatal(err)
	}
	passkeys.Now = now
	passwords := identity.Passwords(pool, emails, sessions)
	passwords.Keys = sealer.PasswordsOn(t, worker)
	passwords.Now = now
	passkeys.Worker = worker.Auth(t)
	passwords.Worker = passkeys.Worker
	mux := http.NewServeMux()
	identity.MountPasskeys(mux, passkeys, passwords, nil)

	// The install needs a joined owner before anyone else is added.
	link, err := passkeys.Bootstrap(ctx, "ada@example.com", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	soft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	finishLink(t, mux, soft, link)

	const password = "correct horse battery"
	var id string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, $2, $3, 'Cy', (SELECT id FROM identity.roles WHERE key = 'member'), now())
		RETURNING id::text`, sealUser(t, emails, "cy@example.com")...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	cy, err := domain.ParseUserID(id)
	if err != nil {
		t.Fatal(err)
	}
	cyCookie, cySession, err := ownerSessions(sessions, owner).Start(ctx, cy, "password", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := passwords.Set(ctx, cy, cySession.ID, "cy@example.com", "Cy", password); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(11 * time.Minute)
	verify := func(typed string) *httptest.ResponseRecorder {
		return postPassword(t, mux, http.MethodPost, "/api/session/verify/password", cyCookie, map[string]string{"password": typed})
	}
	session := func() (string, time.Time) {
		t.Helper()
		var method string
		var signed time.Time
		if err := owner.QueryRow(ctx, `SELECT sign_in_method, signed_in_at FROM identity.sessions WHERE user_id = $1`, cy).Scan(&method, &signed); err != nil {
			t.Fatal(err)
		}
		return method, signed.UTC()
	}
	method, stale := session()
	if method != "password" {
		t.Fatalf("method before = %s, want password", method)
	}

	for range 5 {
		if rec := verify("wrong horse battery"); rec.Code != http.StatusUnauthorized || rec.Body.String() != wrongPasswordBody {
			t.Fatalf("wrong verify = %d %q, want 401 %q", rec.Code, rec.Body.String(), wrongPasswordBody)
		}
	}
	if rec := verify(password); rec.Code != http.StatusTooManyRequests || rec.Body.String() != "{\"error\":\"slow down\"}\n" || rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("sixth verify = %d %q retry %q, want 429 slow down and Retry-After 60", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
	if method, signed := session(); method != "password" || !signed.Equal(stale) {
		t.Fatalf("session after the limited verify = %s %s, want password %s", method, signed, stale)
	}
}
