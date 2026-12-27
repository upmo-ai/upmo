//go:build integration

package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/identity/adapters/webauthn"
	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	lastWayBody     = "{\"error\":\"the last way to sign in cannot be removed\"}\n"
	invalidLinkBody = "{\"error\":\"invalid link\"}\n"
	// The credential fields every direct definer call here passes after the credential id.
	addSQL    = `SELECT identity.passkey_add($1, $2, $2, $3, '00000000-0000-0000-0000-000000000000'::uuid, '{}'::text[], false, false, 'none', $4, $5)::text`
	redeemSQL = `SELECT * FROM identity.passkey_redeem($1, $2, $2, 0, '00000000-0000-0000-0000-000000000000'::uuid, '{}'::text[], false, false, 'none', 'Link key', $3)`
	touchSQL  = `SELECT identity.passkey_touch($1, $2, $3, $4)`
)

// passkeyRig is Ada (owner) and Bob (member) with live sessions on the
// identity routes. The definers check sessions by the database clock, so the
// rig's clock is the real time.
type passkeyRig struct {
	owner, app           *pgxpool.Pool
	ctx                  context.Context
	mux                  http.Handler
	pass                 app.Passkeys
	now                  time.Time
	ada, bob             domain.UserID
	adaCookie, bobCookie string
	adaSess, bobSess     []byte
}

func newPasskeyRig(t *testing.T) *passkeyRig {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	owner, pool, mux, pass, ctx := identityMuxWithOwner(t, now)
	r := &passkeyRig{owner: owner, app: pool, ctx: ctx, mux: mux, pass: pass, now: now}
	r.ada = r.person(t, "ada@example.com", "owner", false)
	r.bob = r.person(t, "bob@example.com", "member", false)
	r.adaCookie, r.adaSess = r.session(t, r.ada)
	r.bobCookie, r.bobSess = r.session(t, r.bob)
	return r
}

func (r *passkeyRig) person(t *testing.T, email, role string, disabled bool) domain.UserID {
	t.Helper()
	var roleID string
	if err := r.owner.QueryRow(r.ctx, `SELECT id::text FROM identity.roles WHERE key = $1`, role).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	id, err := domain.ParseUserID(seedPerson(t, r.owner, r.ctx, email, roleID, true, disabled))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *passkeyRig) session(t *testing.T, user domain.UserID) (string, []byte) {
	t.Helper()
	text, session, err := ownerSessions(r.pass.Sessions, r.owner).Start(r.ctx, user, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	return text, session.TokenHash
}

// passkey seeds a passkey as the owner and returns its id.
func (r *passkeyRig) passkey(t *testing.T, user domain.UserID, credential []byte) string {
	t.Helper()
	var id string
	if err := r.owner.QueryRow(r.ctx, `
		INSERT INTO identity.passkeys (
		  user_id, credential_id, public_key, sign_count, aaguid, transports,
		  backup_eligible, backup_state, attestation, name, created_at)
		VALUES ($1, $2, $2, 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Passkey', now())
		RETURNING id::text`, user, credential).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// link seeds a recover link as the owner and returns its hash.
func (r *passkeyRig) link(t *testing.T, user domain.UserID, expires time.Time) []byte {
	t.Helper()
	hash := randomHash(t)
	if _, err := r.owner.Exec(r.ctx, `
		INSERT INTO identity.sign_in_links (token_hash, user_id, purpose, expires_at)
		VALUES ($1, $2, 'recover', $3)`, hash, user, expires); err != nil {
		t.Fatal(err)
	}
	return hash
}

// challenge saves a challenge as the owner, and spends it through
// challenge_take as the app when spent is true.
func (r *passkeyRig) challenge(t *testing.T, purpose string, user *domain.UserID, spent bool) []byte {
	t.Helper()
	hash := randomHash(t)
	if _, err := r.owner.Exec(r.ctx, `
		INSERT INTO identity.webauthn_challenges (token_hash, session, purpose, user_id, expires_at)
		VALUES ($1, '{}', $2, $3, now() + interval '5 minutes')`, hash, purpose, user); err != nil {
		t.Fatal(err)
	}
	if spent {
		var got string
		if err := r.app.QueryRow(r.ctx, `SELECT purpose FROM identity.challenge_take($1, now())`, hash).Scan(&got); err != nil || got != purpose {
			t.Fatalf("challenge_take %s = %q %v", purpose, got, err)
		}
	}
	return hash
}

func (r *passkeyRig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.owner.QueryRow(r.ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// passkeyState is a passkey's sign count and last use, read as the owner.
func (r *passkeyRig) passkeyState(t *testing.T, credential []byte) (int64, *time.Time) {
	t.Helper()
	var count int64
	var used *time.Time
	if err := r.owner.QueryRow(r.ctx, `SELECT sign_count, last_used_at FROM identity.passkeys WHERE credential_id = $1`, credential).Scan(&count, &used); err != nil {
		t.Fatal(err)
	}
	return count, used
}

// holdAndRace runs first inside a transaction on the app pool, starts second
// once first holds its locks, waits until second waits on that transaction,
// commits, and returns second's result.
func holdAndRace(t *testing.T, r *passkeyRig, first func(pgx.Tx) error, second func() error) error {
	t.Helper()
	tx, err := r.app.Begin(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(r.ctx) }()
	if err := first(tx); err != nil {
		t.Fatalf("first side: %v", err)
	}
	var pid int32
	if err := tx.QueryRow(r.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- second() }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("second side did not wait on the first: %v", err)
		default:
		}
		blocked, err := pgtest.BlockedBy(r.ctx, r.owner, pid)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second side never waited on the first")
		}
	}
	if err := tx.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// upmo_app reads passkeys only, holds nothing on throttle, and cannot mark
// a challenge spent.
func TestAppCannotWritePasskeysOrThrottle(t *testing.T) {
	r := newPasskeyRig(t)
	id := r.passkey(t, r.ada, []byte("ada-1"))
	for name, stmt := range map[string]struct {
		sql  string
		args []any
	}{
		"passkeys insert": {`
			INSERT INTO identity.passkeys (
			  user_id, credential_id, public_key, sign_count, aaguid, transports,
			  backup_eligible, backup_state, attestation, name, created_at)
			VALUES ($1, 'stray', 'stray', 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Stray', now())`, []any{r.ada}},
		"passkeys update":   {`UPDATE identity.passkeys SET sign_count = 0 WHERE id = $1::uuid`, []any{id}},
		"passkeys delete":   {`DELETE FROM identity.passkeys WHERE id = $1::uuid`, []any{id}},
		"throttle select":   {`SELECT count(*) FROM identity.throttle`, nil},
		"throttle insert":   {`INSERT INTO identity.throttle (key, tokens, updated_at) VALUES ('stray', 10, now())`, nil},
		"throttle update":   {`UPDATE identity.throttle SET tokens = 10`, nil},
		"throttle delete":   {`DELETE FROM identity.throttle`, nil},
		"challenges update": {`UPDATE identity.webauthn_challenges SET expires_at = now()`, nil},
		"challenges insert spent_at": {`
			INSERT INTO identity.webauthn_challenges (token_hash, session, purpose, user_id, expires_at, spent_at)
			VALUES ($1, '{}', 'sign-in', NULL, now() + interval '5 minutes', now())`, []any{randomHash(t)}},
	} {
		_, err := r.app.Exec(r.ctx, stmt.sql, stmt.args...)
		assertDenied(t, name, err)
	}
	if got := r.count(t, `SELECT count(*) FROM identity.passkeys`); got != 1 {
		t.Fatalf("passkeys = %d, want 1 unchanged", got)
	}
}

// Bob's session cannot rename or remove Ada's passkey, through the routes or
// the definers, and an add lands on the session's own person.
func TestPasskeyDefinersOwnRowOnly(t *testing.T) {
	r := newPasskeyRig(t)
	adaKey := r.passkey(t, r.ada, []byte("ada-1"))
	r.passkey(t, r.bob, []byte("bob-1"))
	r.passkey(t, r.bob, []byte("bob-2"))

	if rec := call(r.mux, http.MethodPatch, "/api/passkeys/"+adaKey, r.bobCookie, []byte(`{"name":"Mine now"}`)); rec.Code != http.StatusNotFound || rec.Body.String() != unauthorizedBody {
		t.Fatalf("rename of another's passkey = %d %q, want 404 %q", rec.Code, rec.Body.String(), unauthorizedBody)
	}
	if rec := call(r.mux, http.MethodDelete, "/api/passkeys/"+adaKey, r.bobCookie, nil); rec.Code != http.StatusNotFound || rec.Body.String() != unauthorizedBody {
		t.Fatalf("remove of another's passkey = %d %q, want 404 %q", rec.Code, rec.Body.String(), unauthorizedBody)
	}

	var renamed bool
	if err := r.app.QueryRow(r.ctx, `SELECT identity.passkey_rename($1, $2::uuid, 'Mine now')`, r.bobSess, adaKey).Scan(&renamed); err != nil || renamed {
		t.Fatalf("passkey_rename of another's passkey = %t %v, want false", renamed, err)
	}
	var removed []byte
	if err := r.app.QueryRow(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, r.bobSess, adaKey).Scan(&removed); err != nil || removed != nil {
		t.Fatalf("passkey_remove of another's passkey = %x %v, want null", removed, err)
	}
	var name string
	if err := r.owner.QueryRow(r.ctx, `SELECT name FROM identity.passkeys WHERE id = $1::uuid`, adaKey).Scan(&name); err != nil || name != "Passkey" {
		t.Fatalf("Ada's passkey = %q %v, want Passkey", name, err)
	}

	var added string
	if err := r.app.QueryRow(r.ctx, addSQL, r.bobSess, []byte("bob-3"), 0, "Bob key", r.now).Scan(&added); err != nil {
		t.Fatal(err)
	}
	if got := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE id = $1::uuid AND user_id = $2`, added, r.bob); got != 1 {
		t.Fatalf("added passkey on Bob = %d, want 1", got)
	}
	if err := r.app.QueryRow(r.ctx, `SELECT identity.passkey_rename($1, $2::uuid, 'Renamed')`, r.bobSess, added).Scan(&renamed); err != nil || !renamed {
		t.Fatalf("passkey_rename of an own passkey = %t %v, want true", renamed, err)
	}
	if got := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE id = $1::uuid AND name = 'Renamed'`, added); got != 1 {
		t.Fatalf("renamed passkeys = %d, want 1", got)
	}
}

// The database keeps the last way to sign in: with no other passkey and no
// password, passkey_remove refuses and the passkey stays.
func TestPasskeyRemoveKeepsTheLastWay(t *testing.T) {
	r := newPasskeyRig(t)
	only := r.passkey(t, r.ada, []byte("ada-only"))
	if rec := call(r.mux, http.MethodDelete, "/api/passkeys/"+only, r.adaCookie, nil); rec.Code != http.StatusConflict || rec.Body.String() != lastWayBody {
		t.Fatalf("remove of the last way = %d %q, want 409 %q", rec.Code, rec.Body.String(), lastWayBody)
	}
	_, err := r.app.Exec(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, r.adaSess, only)
	if pgCode(err) != "23514" {
		t.Fatalf("passkey_remove of the last way = %v, want SQLSTATE 23514", err)
	}
	if got := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1`, r.ada); got != 1 {
		t.Fatalf("passkeys after a refused removal = %d, want 1", got)
	}

	spare := r.passkey(t, r.ada, []byte("ada-spare"))
	var removed []byte
	if err := r.app.QueryRow(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, r.adaSess, spare).Scan(&removed); err != nil || string(removed) != "ada-spare" {
		t.Fatalf("passkey_remove with another passkey left = %q %v, want ada-spare", removed, err)
	}

	if _, err := r.owner.Exec(r.ctx, `UPDATE identity.users SET password_hash = 'hash' WHERE id = $1`, r.ada); err != nil {
		t.Fatal(err)
	}
	if err := r.app.QueryRow(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, r.adaSess, only).Scan(&removed); err != nil || string(removed) != "ada-only" {
		t.Fatalf("passkey_remove with a password = %q %v, want ada-only", removed, err)
	}
	if got := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1`, r.ada); got != 0 {
		t.Fatalf("passkeys after removal with a password = %d, want 0", got)
	}
}

// Two direct removals wait on each other's person lock, so the second sees
// that its passkey became the last way to sign in.
func TestPasskeyRemoveLocksThePerson(t *testing.T) {
	r := newPasskeyRig(t)
	one, two := r.passkey(t, r.ada, []byte("ada-1")), r.passkey(t, r.ada, []byte("ada-2"))
	err := holdAndRace(t, r,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, r.adaSess, one)
			return err
		},
		func() error {
			_, err := r.app.Exec(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, r.adaSess, two)
			return err
		})
	if pgCode(err) != "23514" {
		t.Fatalf("second removal = %v, want SQLSTATE 23514", err)
	}
}

// A session that ends while a change waits for the person lock changes nothing.
func TestPasskeyDefinersRecheckTheSession(t *testing.T) {
	for name, change := range map[string]func(*passkeyRig, []byte, string) error{
		"add": func(r *passkeyRig, hash []byte, _ string) error {
			_, err := r.app.Exec(r.ctx, addSQL, hash, []byte("ada-late"), 0, "Late", r.now)
			return err
		},
		"rename": func(r *passkeyRig, hash []byte, id string) error {
			_, err := r.app.Exec(r.ctx, `SELECT identity.passkey_rename($1, $2::uuid, 'Late')`, hash, id)
			return err
		},
		"remove": func(r *passkeyRig, hash []byte, id string) error {
			_, err := r.app.Exec(r.ctx, `SELECT identity.passkey_remove($1, $2::uuid)`, hash, id)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPasskeyRig(t)
			id := r.passkey(t, r.ada, []byte("ada-1"))
			r.passkey(t, r.ada, []byte("ada-2"))
			err := holdAndRace(t, r,
				func(tx pgx.Tx) error {
					if _, err := tx.Exec(r.ctx, `SELECT true FROM identity.users WHERE id = $1 FOR NO KEY UPDATE`, r.ada); err != nil {
						return err
					}
					_, err := tx.Exec(r.ctx, `DELETE FROM identity.sessions WHERE user_id = $1`, r.ada)
					return err
				},
				func() error { return change(r, r.adaSess, id) })
			assertDenied(t, name+" by a session that ended", err)
			if n := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1 AND name = 'Passkey'`, r.ada); n != 2 {
				t.Fatalf("unchanged passkeys = %d, want 2", n)
			}
			if n := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1`, r.ada); n != 2 {
				t.Fatalf("passkeys = %d, want 2", n)
			}
		})
	}
}

// RedeemLink rolls everything back when the link belongs to someone else.
func TestRedeemLinkRefusesAnotherPersonsLink(t *testing.T) {
	r := newPasskeyRig(t)
	link := r.link(t, r.bob, r.now.Add(time.Hour))
	err := postgres.Passkeys{Pool: r.app}.RedeemLink(r.ctx, r.ada, link, domain.Credential{ID: []byte("stray"), PublicKey: []byte("stray"), Transports: []string{}, Attestation: "none"}, "Stray", r.now)
	if !errors.Is(err, app.ErrInvalidLink) {
		t.Fatalf("redeem of another person's link = %v, want ErrInvalidLink", err)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.sign_in_links WHERE token_hash = $1 AND used_at IS NULL`, link); n != 1 {
		t.Fatalf("Bob's live links = %d, want 1", n)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.passkeys`); n != 0 {
		t.Fatalf("passkeys = %d, want 0", n)
	}
}

// passkey_redeem spends a live link and stores the passkey for the link's
// person in one step. A dead link or a disabled person stores nothing.
func TestPasskeyRedeemSpendsTheLink(t *testing.T) {
	r := newPasskeyRig(t)
	link := r.link(t, r.bob, r.now.Add(time.Hour))
	var got domain.UserID
	if err := r.app.QueryRow(r.ctx, redeemSQL, link, []byte("bob-link-1"), r.now).Scan(&got); err != nil || got != r.bob {
		t.Fatalf("first redeem = %s %v, want %s", got, err, r.bob)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1 AND credential_id = 'bob-link-1'`, r.bob); n != 1 {
		t.Fatalf("redeemed passkeys = %d, want 1", n)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.sign_in_links WHERE token_hash = $1 AND used_at = $2`, link, r.now); n != 1 {
		t.Fatalf("spent links = %d, want 1", n)
	}

	gone := r.person(t, "gone@example.com", "member", true)
	for name, hash := range map[string][]byte{
		"again":    link,
		"expired":  r.link(t, r.bob, r.now.Add(-time.Minute)),
		"unknown":  randomHash(t),
		"disabled": r.link(t, gone, r.now.Add(time.Hour)),
	} {
		if err := r.app.QueryRow(r.ctx, redeemSQL, hash, []byte("stray-"+name), r.now).Scan(&got); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("redeem %s = %s %v, want no row", name, got, err)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM identity.passkeys`); n != 1 {
		t.Fatalf("passkeys after refused redeems = %d, want 1", n)
	}

	race := r.link(t, r.ada, r.now.Add(time.Hour))
	err := holdAndRace(t, r,
		func(tx pgx.Tx) error {
			return tx.QueryRow(r.ctx, redeemSQL, race, []byte("ada-race-1"), r.now).Scan(&got)
		},
		func() error {
			return r.app.QueryRow(r.ctx, redeemSQL, race, []byte("ada-race-2"), r.now).Scan(&got)
		})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second redeem of one link = %v, want no row", err)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1`, r.ada); n != 1 {
		t.Fatalf("passkeys from two redeems = %d, want 1", n)
	}
}

// A link ceremony for Ada cannot redeem Bob's link: the finish is refused,
// Bob's link stays live and Bob gets no passkey.
func TestFinishLinkWrongCeremony(t *testing.T) {
	r := newPasskeyRig(t)
	adaLink, err := asOwner(r.pass, r.owner).IssueLink(r.ctx, r.ada, "recover")
	if err != nil {
		t.Fatal(err)
	}
	bobLink, err := asOwner(r.pass, r.owner).IssueLink(r.ctx, r.bob, "recover")
	if err != nil {
		t.Fatal(err)
	}
	options := callJSON(r.mux, http.MethodPost, "/api/passkeys/link/options", "", map[string]string{"token": adaLink})
	if options.Code != http.StatusOK {
		t.Fatalf("link options %d %s", options.Code, options.Body.String())
	}
	soft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	body, err := soft.Register("localhost", "http://localhost:5173", publicChallenge(t, options.Body.Bytes()), userHandle(t, options.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	finish := callJSON(r.mux, http.MethodPost, "/api/passkeys/link/finish", cookie(t, options, httpapi.ChallengeCookie), map[string]any{"token": bobLink, "response": json.RawMessage(body)})
	if finish.Code != http.StatusBadRequest || finish.Body.String() != invalidLinkBody {
		t.Fatalf("finish with another's ceremony = %d %q, want 400 %q", finish.Code, finish.Body.String(), invalidLinkBody)
	}
	raw, err := domain.ParseLinkToken(bobLink)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.sign_in_links WHERE token_hash = $1 AND used_at IS NULL`, domain.Hash(raw)); n != 1 {
		t.Fatalf("Bob's live links = %d, want 1", n)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.passkeys WHERE user_id = $1`, r.bob); n != 0 {
		t.Fatalf("Bob's passkeys = %d, want 0", n)
	}
	bobSoft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	if finishLink(t, r.mux, bobSoft, bobLink) == "" {
		t.Fatal("Bob's own link did not sign in")
	}
}

// A sign count moves only with a spent sign-in or step-up challenge, once,
// and never down.
func TestPasskeyTouchNeedsASpentChallenge(t *testing.T) {
	r := newPasskeyRig(t)
	credential := []byte("ada-touch")
	r.passkey(t, r.ada, credential)
	touch := func(hash []byte, count int, at time.Time) error {
		_, err := r.app.Exec(r.ctx, touchSQL, hash, credential, count, at)
		return err
	}
	for name, hash := range map[string][]byte{
		"saved":       r.challenge(t, "sign-in", nil, false),
		"random":      randomHash(t),
		"add":         r.challenge(t, "add", &r.ada, true),
		"bob step-up": r.challenge(t, "step-up", &r.bob, true),
	} {
		assertDenied(t, "touch with "+name, touch(hash, 9, r.now.Add(time.Minute)))
	}
	if count, used := r.passkeyState(t, credential); count != 0 || used != nil {
		t.Fatalf("passkey after refused touches = %d %v, want 0 never used", count, used)
	}

	signIn := r.challenge(t, "sign-in", nil, true)
	first := r.now.Add(2 * time.Minute)
	if err := touch(signIn, 5, first); err != nil {
		t.Fatalf("touch with a spent sign-in challenge = %v", err)
	}
	if count, used := r.passkeyState(t, credential); count != 5 || used == nil || !used.Equal(first) {
		t.Fatalf("passkey after a touch = %d %v, want 5 %s", count, used, first)
	}
	assertDenied(t, "second touch", touch(signIn, 6, first.Add(time.Second)))
	if n := r.count(t, `SELECT count(*) FROM identity.webauthn_challenges WHERE token_hash = $1`, signIn); n != 0 {
		t.Fatalf("used challenges = %d, want 0", n)
	}

	stepUp := r.challenge(t, "step-up", &r.ada, true)
	later := first.Add(time.Minute)
	if err := touch(stepUp, 3, later); err != nil {
		t.Fatalf("touch with Ada's step-up challenge = %v", err)
	}
	if count, used := r.passkeyState(t, credential); count != 5 || used == nil || !used.Equal(later) {
		t.Fatalf("passkey after a lower count = %d %v, want 5 %s", count, used, later)
	}
}

// One challenge is taken once and touched once, however two callers race.
func TestChallengeTakenAndTouchedOnce(t *testing.T) {
	r := newPasskeyRig(t)
	credential := []byte("ada-race")
	r.passkey(t, r.ada, credential)
	hash := r.challenge(t, "sign-in", nil, false)

	err := holdAndRace(t, r,
		func(tx pgx.Tx) error {
			var purpose string
			return tx.QueryRow(r.ctx, `SELECT purpose FROM identity.challenge_take($1, now())`, hash).Scan(&purpose)
		},
		func() error {
			var purpose string
			return r.app.QueryRow(r.ctx, `SELECT purpose FROM identity.challenge_take($1, now())`, hash).Scan(&purpose)
		})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second take of one challenge = %v, want no row", err)
	}

	err = holdAndRace(t, r,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(r.ctx, touchSQL, hash, credential, 1, r.now)
			return err
		},
		func() error {
			_, err := r.app.Exec(r.ctx, touchSQL, hash, credential, 2, r.now)
			return err
		})
	assertDenied(t, "second touch of one challenge", err)
	if count, _ := r.passkeyState(t, credential); count != 1 {
		t.Fatalf("sign count after two touches = %d, want 1", count)
	}
}

// A challenge spent before it expired survives the sweep for a minute, so a
// slow finish can still touch its passkey.
func TestSpentChallengeOutlivesTheSweepBriefly(t *testing.T) {
	r := newPasskeyRig(t)
	credential := []byte("ada-late")
	r.passkey(t, r.ada, credential)
	// The worker saves and sweeps challenges, on the owner pool.
	store := postgres.Passkeys{Pool: r.owner}
	expires := r.now.Add(domain.ChallengeLifetime)
	touched, swept := randomHash(t), randomHash(t)
	for _, hash := range [][]byte{touched, swept} {
		if err := store.SaveChallenge(r.ctx, hash, []byte(`{}`), "sign-in", nil, expires); err != nil {
			t.Fatal(err)
		}
		if _, _, _, ok, err := store.TakeChallenge(r.ctx, hash, r.now); err != nil || !ok {
			t.Fatalf("take = %t %v", ok, err)
		}
	}

	pass := asOwner(r.pass, r.owner)
	late := expires.Add(time.Second)
	pass.Now = func() time.Time { return late }
	if _, _, err := pass.BeginSignIn(r.ctx); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.webauthn_challenges WHERE token_hash = ANY($1)`, [][]byte{touched, swept}); n != 2 {
		t.Fatalf("spent challenges one second past expiry = %d, want 2", n)
	}
	if _, err := r.app.Exec(r.ctx, touchSQL, touched, credential, 1, late); err != nil {
		t.Fatalf("touch one second past expiry = %v", err)
	}

	pass.Now = func() time.Time { return expires.Add(time.Minute) }
	if _, _, err := pass.BeginSignIn(r.ctx); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM identity.webauthn_challenges WHERE token_hash = $1`, swept); n != 0 {
		t.Fatalf("spent challenges one minute past expiry = %d, want 0", n)
	}
}

// Twenty takes at once on a bucket of ten: exactly ten pass, and each
// refusal still counts.
func TestThrottleTakeConcurrent(t *testing.T) {
	owner, pool, ctx := upBoth(t)
	store := postgres.Passkeys{Pool: pool}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const key = "198.51.100.30"
	results := make(chan bool, 20)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _, err := store.Take(ctx, key, now, domain.ThrottleBurst, domain.ThrottlePerSecond)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	wg.Wait()
	close(results)
	passed := 0
	for ok := range results {
		if ok {
			passed++
		}
	}
	if passed != domain.ThrottleBurst {
		t.Fatalf("takes passed = %d, want %d", passed, domain.ThrottleBurst)
	}
	var tokens float64
	if err := owner.QueryRow(ctx, `SELECT tokens FROM identity.throttle WHERE key = $1`, key).Scan(&tokens); err != nil || tokens != -10 {
		t.Fatalf("tokens = %v %v, want -10", tokens, err)
	}
}

// A take stamped before the last one counts as no time passed, so two brains
// with slightly different clocks never charge a bucket twice.
func TestThrottleTakeIgnoresAClockGoingBack(t *testing.T) {
	owner, pool, ctx := upBoth(t)
	store := postgres.Passkeys{Pool: pool}
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{at, at.Add(-30 * time.Second)} {
		if ok, _, err := store.Take(ctx, "198.51.100.50", now, domain.ThrottleBurst, domain.ThrottlePerSecond); err != nil || !ok {
			t.Fatalf("take %v %v", ok, err)
		}
	}
	var tokens float64
	if err := owner.QueryRow(ctx, `SELECT tokens FROM identity.throttle WHERE key = '198.51.100.50'`).Scan(&tokens); err != nil || tokens != 8 {
		t.Fatalf("tokens = %v %v, want 8", tokens, err)
	}
}

// A bucket never holds more than its burst, however long it was idle.
func TestThrottleTakeCapsAtTheBurst(t *testing.T) {
	_, pool, ctx := upBoth(t)
	store := postgres.Passkeys{Pool: pool}
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	take := func(now time.Time) bool {
		t.Helper()
		ok, _, err := store.Take(ctx, "198.51.100.60", now, domain.ThrottleBurst, domain.ThrottlePerSecond)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	take(at)
	passed := 0
	for range domain.ThrottleBurst + 1 {
		if take(at.Add(time.Hour)) {
			passed++
		}
	}
	if passed != domain.ThrottleBurst {
		t.Fatalf("takes passed after an idle hour = %d, want %d", passed, domain.ThrottleBurst)
	}
}

// throttle_take refuses limits that are not above zero.
func TestThrottleTakeRefusesBadLimits(t *testing.T) {
	pool, ctx := up(t)
	for name, limits := range map[string][2]float64{
		"zero burst":    {0, 1},
		"negative rate": {10, -1},
		"zero rate":     {10, 0},
	} {
		_, err := pool.Exec(ctx, `SELECT * FROM identity.throttle_take('k', now(), $1, $2)`, limits[0], limits[1])
		if pgCode(err) != "22023" {
			t.Fatalf("throttle_take with %s = %v, want SQLSTATE 22023", name, err)
		}
	}
}

// The sweep deletes only buckets that are full again: an emptied account-ip
// bucket outlives an address take 121 s later, and goes once it is full.
func TestThrottleSweepKeepsPartBuckets(t *testing.T) {
	owner, pool, ctx := upBoth(t)
	store := postgres.Passkeys{Pool: pool}
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	key := domain.AccountIPKey("ada@example.com", "198.51.100.9")
	for range domain.AccountIPBurst {
		if ok, _, err := store.Take(ctx, key, at, domain.AccountIPBurst, domain.AccountIPPerSecond); err != nil || !ok {
			t.Fatalf("take %v %v", ok, err)
		}
	}
	if _, _, err := store.Take(ctx, "198.51.100.40", at.Add(121*time.Second), domain.ThrottleBurst, domain.ThrottlePerSecond); err != nil {
		t.Fatal(err)
	}
	var tokens float64
	var updated time.Time
	if err := owner.QueryRow(ctx, `SELECT tokens, updated_at FROM identity.throttle WHERE key = $1`, key).Scan(&tokens, &updated); err != nil {
		t.Fatalf("account-ip bucket after an address take 121 s later: %v, want it kept", err)
	}
	if tokens != 0 || !updated.Equal(at) {
		t.Fatalf("account-ip bucket = %v tokens at %s, want 0 at %s", tokens, updated, at)
	}
	var full time.Time
	if err := owner.QueryRow(ctx, `SELECT full_at FROM identity.throttle WHERE key = $1`, key).Scan(&full); err != nil {
		t.Fatal(err)
	}
	if want := at.Add(300 * time.Second); !full.Equal(want) {
		t.Fatalf("full_at = %s, want %s", full, want)
	}

	if _, _, err := store.Take(ctx, "198.51.100.41", full, domain.ThrottleBurst, domain.ThrottlePerSecond); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM identity.throttle WHERE key = $1`, key).Scan(&left); err != nil || left != 0 {
		t.Fatalf("account-ip buckets at full_at = %d %v, want 0", left, err)
	}
}
