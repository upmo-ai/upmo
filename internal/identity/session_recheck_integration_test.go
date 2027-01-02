//go:build integration

package identity_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// freshID marks a live answer that is a new row's id, so it cannot be pinned.
const freshID = "<new id>"

// writesDigest is one value over every row a session write can touch.
const writesDigest = `
	SELECT md5(concat_ws('|',
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.passkeys AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.users AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.roles AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.teams AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.team_members AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.shares AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.api_tokens AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.sign_in_links AS r),
	  (SELECT string_agg(r::text, ',' ORDER BY r::text) FROM identity.connector_grants AS r)))`

// recheckWorld is Ada, a joined owner with a live session, and Bob, a joined
// member, on a database of their own.
type recheckWorld struct {
	owner, app            *pgxpool.Pool
	ctx                   context.Context
	ada, bob              string
	memberRole, adminRole string
	sess                  []byte
}

func newRecheckWorld(t *testing.T) *recheckWorld {
	t.Helper()
	owner, ctx := upOwner(t)
	w := &recheckWorld{owner: owner, app: pgtest.AppLogin(t, owner), ctx: ctx}
	w.memberRole, w.adminRole = w.role(t, "member"), w.role(t, "admin")
	w.ada = seedPerson(t, owner, ctx, "ada@example.com", w.role(t, "owner"), true, false)
	w.bob = seedPerson(t, owner, ctx, "bob@example.com", w.memberRole, true, false)
	w.sess = randomHash(t)
	seedSess(t, owner, ctx, w.ada, w.sess, time.Now().Add(time.Hour))
	return w
}

func (w *recheckWorld) role(t *testing.T, key string) string {
	t.Helper()
	var id string
	if err := w.owner.QueryRow(w.ctx, `SELECT id::text FROM identity.roles WHERE key = $1`, key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// text runs one owner query that answers one text value.
func (w *recheckWorld) text(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var got string
	if err := w.owner.QueryRow(w.ctx, sql, args...).Scan(&got); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return got
}

func (w *recheckWorld) passkey(t *testing.T, credential string) string {
	t.Helper()
	return w.text(t, `
		INSERT INTO identity.passkeys (
		  user_id, credential_id, public_key, sign_count, aaguid, transports,
		  backup_eligible, backup_state, attestation, name, created_at)
		VALUES ($1::uuid, $2, $2, 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Passkey', now())
		RETURNING id::text`, w.ada, []byte(credential))
}

func (w *recheckWorld) customRole(t *testing.T, name string) string {
	t.Helper()
	return w.text(t, `INSERT INTO identity.roles (name, permissions) VALUES ($1, ARRAY['task:view']) RETURNING id::text`, name)
}

func (w *recheckWorld) team(t *testing.T) string {
	t.Helper()
	return w.text(t, `INSERT INTO identity.teams (name) VALUES ('Tea') RETURNING id::text`)
}

func (w *recheckWorld) githubGrant(t *testing.T) {
	t.Helper()
	if _, err := w.owner.Exec(w.ctx, adaGithubGrant, w.ada); err != nil {
		t.Fatal(err)
	}
}

// recheckRace is one call, the blocker that holds its last lock wait, and
// what the call answers when the session stays live.
type recheckRace struct {
	block     string
	blockArgs []any
	// call answers one text value; its $1 is Ada's session hash.
	call     string
	callArgs []any
	// want is the live answer ("NULL" for none, freshID for a new id), or
	// liveCode is the SQLSTATE the live call fails its own rule with.
	want     string
	liveCode string
	// writes says whether the live call changes the digest.
	writes bool
}

// lockPerson holds Ada's users row the way another writer of her row does.
const lockPerson = `SELECT 1 FROM identity.users WHERE id = $1::uuid FOR NO KEY UPDATE`

const (
	recheckAdd    = `SELECT identity.passkey_add($1, $2, $2, 0, '00000000-0000-0000-0000-000000000000'::uuid, '{}'::text[], false, false, 'none', 'Late', now())::text`
	recheckRename = `SELECT identity.passkey_rename($1, $2::uuid, 'Late')::text`
	recheckRemove = `SELECT convert_from(identity.passkey_remove($1, $2::uuid), 'UTF8')`
)

// recheckCases are the session-bound identity writes, each with a blocker on
// the last statement of the call that can wait. fn is the function it covers.
var recheckCases = []struct {
	name, fn string
	seed     func(*testing.T, *recheckWorld) recheckRace
}{
	{"passkey_add", "passkey_add", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{
			block: `
				INSERT INTO identity.passkeys (
				  user_id, credential_id, public_key, sign_count, aaguid, transports,
				  backup_eligible, backup_state, attestation, name, created_at)
				VALUES ($1::uuid, 'shared', 'shared', 0, '00000000-0000-0000-0000-000000000000', '{}', false, false, 'none', 'Bob key', now())`,
			blockArgs: []any{w.bob},
			call:      recheckAdd, callArgs: []any{[]byte("shared")},
			want: freshID, writes: true,
		}
	}},
	{"passkey_add_person", "passkey_add", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: recheckAdd, callArgs: []any{[]byte("ada-late")}, want: freshID, writes: true}
	}},
	{"passkey_rename", "passkey_rename", func(t *testing.T, w *recheckWorld) recheckRace {
		id := w.passkey(t, "ada-1")
		return recheckRace{block: `SELECT 1 FROM identity.passkeys WHERE id = $1::uuid FOR UPDATE`, blockArgs: []any{id},
			call: recheckRename, callArgs: []any{id}, want: "true", writes: true}
	}},
	{"passkey_rename_person", "passkey_rename", func(t *testing.T, w *recheckWorld) recheckRace {
		id := w.passkey(t, "ada-1")
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: recheckRename, callArgs: []any{id}, want: "true", writes: true}
	}},
	{"passkey_remove", "passkey_remove", func(t *testing.T, w *recheckWorld) recheckRace {
		id := w.passkey(t, "ada-1")
		w.passkey(t, "ada-2")
		return recheckRace{block: `SELECT 1 FROM identity.passkeys WHERE id = $1::uuid FOR UPDATE`, blockArgs: []any{id},
			call: recheckRemove, callArgs: []any{id}, want: "ada-1", writes: true}
	}},
	{"passkey_remove_person", "passkey_remove", func(t *testing.T, w *recheckWorld) recheckRace {
		id := w.passkey(t, "ada-1")
		w.passkey(t, "ada-2")
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: recheckRemove, callArgs: []any{id}, want: "ada-1", writes: true}
	}},
	{"passkey_remove_unknown", "passkey_remove", func(t *testing.T, w *recheckWorld) recheckRace {
		w.passkey(t, "ada-1")
		w.passkey(t, "ada-2")
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: recheckRemove, callArgs: []any{w.text(t, `SELECT gen_random_uuid()::text`)}, want: "NULL"}
	}},
	{"passkey_remove_last", "passkey_remove", func(t *testing.T, w *recheckWorld) recheckRace {
		id := w.passkey(t, "ada-only")
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: recheckRemove, callArgs: []any{id}, liveCode: "23514"}
	}},
	{"member_set_role", "member_set_role", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: `SELECT 1 FROM identity.roles WHERE id = $1::uuid FOR UPDATE`, blockArgs: []any{w.adminRole},
			call:     `SELECT old_role_id::text || ' ' || new_role_id::text FROM identity.member_set_role($1, $2::uuid, $3::uuid)`,
			callArgs: []any{w.bob, w.adminRole}, want: w.memberRole + " " + w.adminRole, writes: true}
	}},
	{"replace_object_grants", "replace_object_grants", func(t *testing.T, w *recheckWorld) recheckRace {
		task := w.text(t, `SELECT gen_random_uuid()::text`)
		grants := `[{"subject_type": "person", "subject_id": "` + w.bob + `", "level": "viewer"}]`
		return recheckRace{block: `SELECT pg_advisory_xact_lock(hashtextextended($1::uuid::text, 0))`, blockArgs: []any{task},
			call:     `SELECT 'done' FROM identity.replace_object_grants($1, 'task', $2::uuid, $3::jsonb) AS call`,
			callArgs: []any{task, grants}, want: "done", writes: true}
	}},
	{"add_team_member", "add_team_member", func(t *testing.T, w *recheckWorld) recheckRace {
		team := w.team(t)
		return recheckRace{block: `SELECT 1 FROM identity.teams WHERE id = $1::uuid FOR UPDATE`, blockArgs: []any{team},
			call:     `SELECT identity.add_team_member($1, $2::uuid, $3::uuid)::text`,
			callArgs: []any{team, w.bob}, want: "true", writes: true}
	}},
	{"remove_team_member", "remove_team_member", func(t *testing.T, w *recheckWorld) recheckRace {
		team := w.team(t)
		if _, err := w.owner.Exec(w.ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, team, w.bob); err != nil {
			t.Fatal(err)
		}
		return recheckRace{block: `SELECT 1 FROM identity.team_members WHERE team_id = $1::uuid AND user_id = $2::uuid FOR UPDATE`,
			blockArgs: []any{team, w.bob},
			call:      `SELECT identity.remove_team_member($1, $2::uuid, $3::uuid)::text`,
			callArgs:  []any{team, w.bob}, want: "true", writes: true}
	}},
	{"team_create", "team_create", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: `INSERT INTO identity.teams (name) VALUES ('Late')`,
			call: `SELECT identity.team_create($1, 'Late')::text`, want: freshID, writes: true}
	}},
	{"member_disable", "member_disable", func(t *testing.T, w *recheckWorld) recheckRace {
		token := w.text(t, `
			INSERT INTO identity.api_tokens (user_id, name, token_hash, scope, created_at, expires_at)
			VALUES ($1::uuid, 'ci', $2, ARRAY['task:view'], now(), now() + interval '1 hour')
			RETURNING id::text`, w.bob, randomHash(t))
		return recheckRace{block: `SELECT 1 FROM identity.api_tokens WHERE id = $1::uuid FOR UPDATE`, blockArgs: []any{token},
			call:     `SELECT 'done' FROM identity.member_disable($1, $2::uuid, now()) AS call`,
			callArgs: []any{w.bob}, want: "done", writes: true}
	}},
	{"avatar_set", "avatar_set", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call:     `SELECT identity.avatar_set($1, $2)`,
			callArgs: []any{w.text(t, `SELECT gen_random_uuid()::text`)}, want: "", writes: true}
	}},
	{"member_invite", "member_invite", func(t *testing.T, w *recheckWorld) recheckRace {
		email := inviteEmail(t, "late@example.com")
		return recheckRace{
			block: `
				INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, invited_at)
				VALUES ($1, ($2::bytea[])[1], $3, 'Other', $4::uuid, now())`,
			blockArgs: append(slices.Clone(email), w.memberRole),
			call:      `SELECT identity.member_invite($1, $2, $3, $4, 'Late', $5::uuid, $6, $7, now(), now() + interval '1 hour')::text`,
			callArgs:  append(slices.Clone(email), w.memberRole, randomHash(t), randomHash(t)),
			want:      freshID, writes: true,
		}
	}},
	{"token_create", "token_create", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: `SELECT 1 FROM identity.users WHERE id = $1::uuid FOR UPDATE`, blockArgs: []any{w.ada},
			call:     `SELECT identity.token_create($1, 'ci', $2, ARRAY['task:view'], now(), now() + interval '1 hour')::text`,
			callArgs: []any{randomHash(t)}, want: freshID, writes: true}
	}},
	{"role_create", "role_create", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: `INSERT INTO identity.roles (name, permissions) VALUES ('Late', ARRAY['task:view'])`,
			call: `SELECT identity.role_create($1, 'Late', ARRAY['task:view'])::text`, want: freshID, writes: true}
	}},
	{"role_change", "role_change", func(t *testing.T, w *recheckWorld) recheckRace {
		role := w.customRole(t, "Old")
		return recheckRace{block: `INSERT INTO identity.roles (name, permissions) VALUES ('Late', ARRAY['task:view'])`,
			call:     `SELECT identity.role_change($1, $2::uuid, 'Late', ARRAY['task:view', 'task:edit'])::text`,
			callArgs: []any{role}, want: "{task:view}", writes: true}
	}},
	{"role_delete", "role_delete", func(t *testing.T, w *recheckWorld) recheckRace {
		role := w.customRole(t, "Spare")
		return recheckRace{block: `SELECT 1 FROM identity.roles WHERE id = $1::uuid FOR NO KEY UPDATE`, blockArgs: []any{role},
			call: `SELECT identity.role_delete($1, $2::uuid)::text`, callArgs: []any{role}, want: "0", writes: true}
	}},
	{"role_delete_held", "role_delete", func(t *testing.T, w *recheckWorld) recheckRace {
		role := w.customRole(t, "Held")
		seedPerson(t, w.owner, w.ctx, "cy@example.com", role, true, false)
		return recheckRace{block: `SELECT 1 FROM identity.roles WHERE id = $1::uuid FOR NO KEY UPDATE`, blockArgs: []any{role},
			call: `SELECT identity.role_delete($1, $2::uuid)::text`, callArgs: []any{role}, want: "1"}
	}},
	{"connector_grant_save", "connector_grant_save", func(t *testing.T, w *recheckWorld) recheckRace {
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: `SELECT written::text FROM identity.connector_grant_save($1, 'github', 'all', '{}'::text[], 'ask', false)`,
			want: "true", writes: true}
	}},
	{"connector_grant_save_edit", "connector_grant_save", func(t *testing.T, w *recheckWorld) recheckRace {
		w.githubGrant(t)
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: `SELECT written::text FROM identity.connector_grant_save($1, 'github', 'all', '{}'::text[], 'block', true)`,
			want: "true", writes: true}
	}},
	{"connector_grant_delete", "connector_grant_delete", func(t *testing.T, w *recheckWorld) recheckRace {
		w.githubGrant(t)
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: `SELECT identity.connector_grant_delete($1, 'github')::text`, want: "true", writes: true}
	}},
	{"connector_rules_save", "connector_rules_save", func(t *testing.T, w *recheckWorld) recheckRace {
		w.githubGrant(t)
		return recheckRace{block: lockPerson, blockArgs: []any{w.ada},
			call: `SELECT written::text FROM identity.connector_rules_save($1, 'github', 'ask', 'block')`,
			want: "true", writes: true}
	}},
}

// recheckSkipped are the session-bound definers the cases above leave out,
// each with the reason.
var recheckSkipped = map[string]string{
	"share_set": "needs the knowledge schema; TestShareSetRechecksTheSession in internal/knowledge/adapters/postgres covers it",
}

// sessionActs are what happens to Ada's session while the call waits.
var sessionActs = map[string]string{
	"expired": `UPDATE identity.sessions SET expires_at = clock_timestamp() WHERE token_hash = $1`,
	"deleted": `DELETE FROM identity.sessions WHERE token_hash = $1`,
	"live":    ``,
}

// race opens the blocker on the owner pool, starts the call on the app pool,
// waits until the call waits on the blocker, acts on the session, rolls the
// blocker back and answers the call's result.
func (w *recheckWorld) race(t *testing.T, r recheckRace, act string) (*string, error) {
	t.Helper()
	tx, err := w.owner.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(w.ctx) }()
	if _, err := tx.Exec(w.ctx, r.block, r.blockArgs...); err != nil {
		t.Fatalf("blocker: %v", err)
	}
	var pid int32
	if err := tx.QueryRow(w.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	type result struct {
		answer *string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var got *string
		err := w.app.QueryRow(w.ctx, r.call, append([]any{w.sess}, r.callArgs...)...).Scan(&got)
		done <- result{got, err}
	}()
	for {
		select {
		case res := <-done:
			t.Fatalf("the call did not wait on the blocker: %v %v", res.answer, res.err)
		default:
		}
		blocked, err := pgtest.BlockedBy(w.ctx, w.owner, pid)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sql := sessionActs[act]; sql != "" {
		if _, err := w.owner.Exec(w.ctx, sql, w.sess); err != nil {
			t.Fatalf("%s: %v", act, err)
		}
	}
	if err := tx.Rollback(w.ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	return res.answer, res.err
}

// A session that expires or ends while a session-bound write waits for its
// last lock writes nothing and is refused; a live one writes as today.
func TestSessionWritesRecheckAfterTheWait(t *testing.T) {
	t.Run("every_session_write", func(t *testing.T) {
		w := newRecheckWorld(t)
		rows, err := w.owner.Query(w.ctx, `
			SELECT DISTINCT proc.proname::text
			FROM pg_proc AS proc
			WHERE proc.pronamespace = 'identity'::regnamespace
			  AND proc.prosecdef
			  AND proc.provolatile = 'v'
			  AND ('actor_token_hash' = ANY (COALESCE(proc.proargnames, '{}'))
			       OR proc.prosrc LIKE '%identity.sessions%')
			ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got = append(got, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, c := range recheckCases {
			want = append(want, c.fn)
		}
		for name := range recheckSkipped {
			want = append(want, name)
		}
		slices.Sort(want)
		want = slices.Compact(want)
		if !slices.Equal(got, want) {
			t.Fatalf("session-bound write definers = %v, want the covered ones %v", got, want)
		}
	})
	for _, c := range recheckCases {
		t.Run(c.name, func(t *testing.T) {
			for _, act := range []string{"expired", "deleted", "live"} {
				t.Run(act, func(t *testing.T) {
					w := newRecheckWorld(t)
					r := c.seed(t, w)
					before := w.text(t, writesDigest)
					got, err := w.race(t, r, act)
					after := w.text(t, writesDigest)
					if act != "live" {
						var pgErr *pgconn.PgError
						if !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.Message != "identity: invalid actor session" {
							t.Fatalf("%s %s = %v %v, want SQLSTATE 42501 identity: invalid actor session", c.name, act, show(got), err)
						}
						if after != before {
							t.Fatalf("%s %s changed the rows", c.name, act)
						}
						return
					}
					if r.liveCode != "" {
						if pgCode(err) != r.liveCode {
							t.Fatalf("%s live = %v %v, want SQLSTATE %s", c.name, show(got), err, r.liveCode)
						}
					} else {
						if err != nil {
							t.Fatalf("%s live: %v", c.name, err)
						}
						if r.want == freshID {
							if got == nil || w.text(t, `SELECT $1::uuid::text`, *got) != *got {
								t.Fatalf("%s live = %s, want a new id", c.name, show(got))
							}
						} else if show(got) != r.want {
							t.Fatalf("%s live = %q, want %q", c.name, show(got), r.want)
						}
					}
					if (after != before) != r.writes {
						t.Fatalf("%s live changed the rows = %t, want %t", c.name, after != before, r.writes)
					}
				})
			}
		})
	}
}

func show(s *string) string {
	if s == nil {
		return "NULL"
	}
	return *s
}

// The definers that answer from FOUND keep their false answers with a live
// session and no wait.
func TestSessionWritesKeepTheirAnswers(t *testing.T) {
	w := newRecheckWorld(t)
	team := w.team(t)
	if _, err := w.owner.Exec(w.ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, team, w.bob); err != nil {
		t.Fatal(err)
	}
	carol := seedPerson(t, w.owner, w.ctx, "carol@example.com", w.memberRole, true, false)
	before := w.text(t, writesDigest)
	for name, call := range map[string]struct {
		sql  string
		args []any
	}{
		"passkey_rename of an unknown id":          {`SELECT identity.passkey_rename($1, gen_random_uuid(), 'Late')`, nil},
		"add_team_member already on the team":      {`SELECT identity.add_team_member($1, $2::uuid, $3::uuid)`, []any{team, w.bob}},
		"remove_team_member of a person not on it": {`SELECT identity.remove_team_member($1, $2::uuid, $3::uuid)`, []any{team, carol}},
	} {
		var got bool
		if err := w.app.QueryRow(w.ctx, call.sql, append([]any{w.sess}, call.args...)...).Scan(&got); err != nil || got {
			t.Fatalf("%s = %t %v, want false", name, got, err)
		}
	}
	if after := w.text(t, writesDigest); after != before {
		t.Fatal("calls that answer false changed the rows")
	}
}

// recheck_session runs only inside the definers: no app or other login role
// may call it.
func TestRecheckSessionIsPrivate(t *testing.T) {
	w := newRecheckWorld(t)
	for _, role := range []string{"public", "upmo_app", "upmo_gateway", "upmo_runner", "upmo_sandbox"} {
		var exists bool
		if err := w.owner.QueryRow(w.ctx, `SELECT $1 = 'public' OR EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			continue
		}
		var may bool
		if err := w.owner.QueryRow(w.ctx, `SELECT has_function_privilege($1, 'identity.recheck_session(bytea)', 'EXECUTE')`, role).Scan(&may); err != nil || may {
			t.Fatalf("%s may execute recheck_session = %t %v, want false", role, may, err)
		}
	}
}
