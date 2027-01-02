//go:build integration

package identity_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/identity/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/sealer"
)

const grantRefused = "{\"error\":\"connector grant refused\"}\n"

// grantPerson adds a joined person in the role with this name, with a
// password and no passkey, and steps their session up with a fresh password
// verify.
func (r *stepUpRig) grantPerson(t *testing.T, role, email, name string) (domain.UserID, string) {
	t.Helper()
	var id string
	if err := r.owner.QueryRow(r.ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, $2, $3, $4, (SELECT id FROM identity.roles WHERE name = $5), now())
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
	verify, _ := json.Marshal(map[string]string{"password": stepUpPassword})
	if rec := call(r.mux, http.MethodPost, "/api/session/verify/password", cookie, verify); rec.Code != http.StatusNoContent {
		t.Fatalf("%s verify = %d %s", role, rec.Code, rec.Body.String())
	}
	return user, cookie
}

// seedGrantPeople inserts one joined person per system role key and returns
// their ids by key.
func seedGrantPeople(t *testing.T, ctx context.Context, owner *pgxpool.Pool, keys ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, key := range keys {
		var id string
		if err := owner.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $2), now())
			RETURNING id::text`, key+"@example.com", key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		out[key] = id
	}
	return out
}

// asPerson runs one statement as upmo_app in its own transaction, with
// upmo.user_id set to user, or unset when user is empty, and returns the
// rows it touched.
func asPerson(ctx context.Context, app *pgxpool.Pool, user, sql string, args ...any) (int64, error) {
	tx, err := app.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if user != "" {
		if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, user); err != nil {
			return 0, err
		}
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), tx.Commit(ctx)
}

func grantCount(t *testing.T, ctx context.Context, owner *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM identity.connector_grants`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestConnectorGrantsRowSecurity(t *testing.T) {
	owner, _, ctx := upBoth(t)
	var enabled, forced bool
	if err := owner.QueryRow(ctx, `
		SELECT relrowsecurity, relforcerowsecurity FROM pg_class
		WHERE oid = 'identity.connector_grants'::regclass`).Scan(&enabled, &forced); err != nil {
		t.Fatal(err)
	}
	if !enabled || !forced {
		t.Fatalf("connector_grants row security = (%v, %v), want (true, true)", enabled, forced)
	}
	rows, err := owner.Query(ctx, `
		SELECT polname, polcmd::text FROM pg_policy
		WHERE polrelid = 'identity.connector_grants'::regclass ORDER BY polname`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name, cmd string
		if err := rows.Scan(&name, &cmd); err != nil {
			t.Fatal(err)
		}
		got = append(got, name+" "+cmd)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "connector_grants_owner *" {
		t.Fatalf("connector_grants policies = %v, want [connector_grants_owner *]", got)
	}
}

func TestConnectorGrantsOwnerOnlyPerRole(t *testing.T) {
	r := newStepUpRig(t)
	if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.roles (name, permissions) VALUES ('Manager', ARRAY['members:manage', 'settings:manage'])`); err != nil {
		t.Fatal(err)
	}
	r.stepUp(t)
	type person struct {
		role, create, edit string
		user               domain.UserID
		cookie             string
	}
	people := []*person{
		{role: "owner", create: "ask", edit: "allow", user: r.ada, cookie: r.cookie},
		{role: "viewer", create: "block", edit: "ask"},
		{role: "member", create: "ask", edit: "block"},
		{role: "manager", create: "allow", edit: "block"},
		{role: "admin", create: "block", edit: "allow"},
	}
	names := map[string]string{"viewer": "Viewer", "member": "Member", "manager": "Manager", "admin": "Admin"}
	for _, p := range people {
		if p.role != "owner" {
			p.user, p.cookie = r.grantPerson(t, names[p.role], p.role+"@example.com", names[p.role])
		}
	}
	want := map[domain.UserID]string{}
	others := func(t *testing.T, self *person, step string) {
		t.Helper()
		for _, other := range people {
			if other == self {
				continue
			}
			if got := storedGrant(t, r.ctx, r.owner, other.user, "github"); got != want[other.user] {
				t.Fatalf("%s %s: %s row = %q, want %q", self.role, step, other.role, got, want[other.user])
			}
		}
	}

	for _, p := range people {
		created := call(r.mux, http.MethodPut, "/api/connector-grants/github", p.cookie, []byte(`{"resource_scope":"all","resource_ids":[],"changes":"`+p.create+`"}`))
		if created.Code != http.StatusOK {
			t.Fatalf("%s create = %d %s", p.role, created.Code, created.Body.String())
		}
		want[p.user] = "all  " + p.create
	}
	for _, p := range people {
		listed := call(r.mux, http.MethodGet, "/api/connector-grants", p.cookie, nil)
		if body := `[{"changes":"` + p.create + `","connector":"github","resource_ids":[],"resource_scope":"all","scope":"own"}]` + "\n"; listed.Code != http.StatusOK || listed.Body.String() != body {
			t.Fatalf("%s list = %d %q, want 200 %q", p.role, listed.Code, listed.Body.String(), body)
		}
	}

	for _, p := range people {
		t.Run(p.role, func(t *testing.T) {
			body := `{"resource_scope":"these","resource_ids":["` + p.role + `/r"],"changes":"` + p.edit + `"}`
			edited := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", p.cookie, []byte(body), "*")
			if out := `{"changes":"` + p.edit + `","connector":"github","resource_ids":["` + p.role + `/r"],"resource_scope":"these","scope":"own"}` + "\n"; edited.Code != http.StatusOK || edited.Body.String() != out {
				t.Fatalf("edit = %d %q, want 200 %q", edited.Code, edited.Body.String(), out)
			}
			want[p.user] = "these " + p.role + "/r " + p.edit
			others(t, p, "edit")

			if again := call(r.mux, http.MethodPut, "/api/connector-grants/github", p.cookie, []byte(body)); again.Code != http.StatusConflict || again.Body.String() != grantAdded {
				t.Fatalf("create over own row = %d %q, want 409 %q", again.Code, again.Body.String(), grantAdded)
			}

			if removed := call(r.mux, http.MethodDelete, "/api/connector-grants/github", p.cookie, nil); removed.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s", removed.Code, removed.Body.String())
			}
			want[p.user] = ""
			if got := storedGrant(t, r.ctx, r.owner, p.user, "github"); got != "" {
				t.Fatalf("own row after delete = %q, want none", got)
			}
			others(t, p, "delete")

			if back := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", p.cookie, []byte(body), "*"); back.Code != http.StatusPreconditionFailed || back.Body.String() != grantNotAdded {
				t.Fatalf("edit after delete = %d %q, want 412 %q", back.Code, back.Body.String(), grantNotAdded)
			}
		})
	}
}

func TestConnectorGrantsAppWithoutUserSeesNothing(t *testing.T) {
	owner, app, ctx := upBoth(t)
	ids := seedGrantPeople(t, ctx, owner, "owner", "admin", "member", "viewer")
	for _, id := range ids {
		if _, err := owner.Exec(ctx, `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'github', 'all', '{}', 'ask')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if n := grantCount(t, ctx, owner); n != 4 {
		t.Fatalf("owner count = %d, want 4", n)
	}
	if seen, err := asPerson(ctx, app, "", `SELECT 1 FROM identity.connector_grants`); err != nil || seen != 0 {
		t.Fatalf("rows seen without upmo.user_id = %d %v, want 0", seen, err)
	}
	if _, err := asPerson(ctx, app, "", `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'slack', 'all', '{}', 'ask')`, ids["viewer"]); pgCode(err) != "42501" {
		t.Fatalf("insert without upmo.user_id = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, "", `UPDATE identity.connector_grants SET changes = 'allow'`); pgCode(err) != "42501" {
		t.Fatalf("update without upmo.user_id = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, "", `DELETE FROM identity.connector_grants`); pgCode(err) != "42501" {
		t.Fatalf("delete without upmo.user_id = %v, want 42501", err)
	}
	if n := grantCount(t, ctx, owner); n != 4 {
		t.Fatalf("owner count after = %d, want 4", n)
	}
}

func TestConnectorGrantsAppCannotReachAnotherPerson(t *testing.T) {
	owner, app, ctx := upBoth(t)
	ids := seedGrantPeople(t, ctx, owner, "owner", "admin", "member")
	for _, id := range []string{ids["admin"], ids["member"]} {
		if _, err := owner.Exec(ctx, `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'github', 'all', '{}', 'ask')`, id); err != nil {
			t.Fatal(err)
		}
	}
	member, admin := ids["member"], ids["admin"]
	if seen, err := asPerson(ctx, app, member, `SELECT 1 FROM identity.connector_grants WHERE user_id = $1`, member); err != nil || seen != 1 {
		t.Fatalf("member sees own rows = %d %v, want 1", seen, err)
	}
	if seen, err := asPerson(ctx, app, member, `SELECT 1 FROM identity.connector_grants`); err != nil || seen != 1 {
		t.Fatalf("member sees rows = %d %v, want 1", seen, err)
	}
	if _, err := asPerson(ctx, app, member, `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'slack', 'all', '{}', 'ask')`, admin); pgCode(err) != "42501" {
		t.Fatalf("member inserts for admin = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, member, `UPDATE identity.connector_grants SET changes = 'allow' WHERE user_id = $1`, admin); pgCode(err) != "42501" {
		t.Fatalf("member updates admin = %v, want 42501", err)
	}
	// upmo_app writes no grant directly, not even the person's own.
	if _, err := asPerson(ctx, app, member, `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'slack', 'all', '{}', 'ask')`, member); pgCode(err) != "42501" {
		t.Fatalf("member inserts own row = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, member, `UPDATE identity.connector_grants SET changes = 'allow' WHERE user_id = $1`, member); pgCode(err) != "42501" {
		t.Fatalf("member updates own row = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, member, `DELETE FROM identity.connector_grants WHERE user_id = $1`, member); pgCode(err) != "42501" {
		t.Fatalf("member deletes own row = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, member, `UPDATE identity.connector_grants SET user_id = $1 WHERE user_id = $2`, admin, member); pgCode(err) != "42501" {
		t.Fatalf("member moves own row to admin = %v, want 42501", err)
	}
	if _, err := asPerson(ctx, app, member, `UPDATE identity.connector_grants SET connector = 'x' WHERE user_id = $1`, member); pgCode(err) != "42501" {
		t.Fatalf("member renames own connector = %v, want 42501", err)
	}
	var adminChanges string
	if err := owner.QueryRow(ctx, `SELECT changes FROM identity.connector_grants WHERE user_id = $1`, admin).Scan(&adminChanges); err != nil || adminChanges != "ask" {
		t.Fatalf("admin row = %q %v, want ask", adminChanges, err)
	}
	if n := grantCount(t, ctx, owner); n != 2 {
		t.Fatalf("owner count after = %d, want 2", n)
	}
}

func TestConnectorGrantsRefusedRoleIs403(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	refusedMux := http.NewServeMux()
	identity.MountConnectorGrants(refusedMux, identity.ConnectorGrants(pgtest.As(t, r.owner, "upmo_gateway")), r.passkeys)
	for _, step := range []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/connector-grants", nil},
		{http.MethodPut, "/api/connector-grants/github", []byte(grantBody)},
		{http.MethodDelete, "/api/connector-grants/github", nil},
		{http.MethodGet, "/api/connectors/github/rules", nil},
		{http.MethodPut, "/api/connectors/github/rules", []byte(`{"read":"ask","change":"block"}`)},
	} {
		if rec := call(refusedMux, step.method, step.path, r.cookie, step.body); rec.Code != http.StatusForbidden || rec.Body.String() != grantRefused {
			t.Fatalf("%s %s as upmo_gateway = %d %q, want 403 %q", step.method, step.path, rec.Code, rec.Body.String(), grantRefused)
		}
	}
}

func TestConnectorGrantsCascadeOnUserDelete(t *testing.T) {
	owner, _, ctx := upBoth(t)
	member := seedGrantPeople(t, ctx, owner, "owner", "member")["member"]
	if _, err := owner.Exec(ctx, `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'github', 'all', '{}', 'ask'), ($1, 'slack', 'all', '{}', 'block')`, member); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `DELETE FROM identity.users WHERE id = $1`, member); err != nil {
		t.Fatal(err)
	}
	if n := grantCount(t, ctx, owner); n != 0 {
		t.Fatalf("member grants after the user is deleted = %d, want 0", n)
	}
}

func TestConnectorGrantsDownUp(t *testing.T) {
	owner, ctx := upOwner(t)
	db := stdlib.OpenDB(*owner.Config().ConnConfig)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, identity.Migrations(), goose.WithTableName(identity.Schema+".goose_db_version"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("down to 0: %v", err)
	}
	var regclass *string
	if err := owner.QueryRow(ctx, `SELECT to_regclass('identity.connector_grants')::text`).Scan(&regclass); err != nil {
		t.Fatal(err)
	}
	if regclass != nil {
		t.Fatalf("identity.connector_grants still exists after down: %s", *regclass)
	}
	var policies int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_policy WHERE polname = 'connector_grants_owner'`).Scan(&policies); err != nil || policies != 0 {
		t.Fatalf("connector_grants_owner after down = %d %v, want 0", policies, err)
	}
	for _, fn := range []string{
		"identity.connector_grant_save(bytea, text, text, text[], text, boolean)",
		"identity.connector_grant_delete(bytea, text)",
		"identity.connector_rules_save(bytea, text, text, text)",
		"identity.member_connectors_allowed_for(uuid)",
		"identity.member_connectors_allowed()",
		"identity.member_agents_allowed()",
		"identity.may_manage_agent(uuid, text)",
		"identity.recheck_session(bytea)",
	} {
		var proc *string
		if err := owner.QueryRow(ctx, `SELECT to_regprocedure($1)::text`, fn).Scan(&proc); err != nil || proc != nil {
			t.Fatalf("%s after down = %v %v, want absent", fn, proc, err)
		}
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("re-up: %v", err)
	}
	var rulesSave *string
	if err := owner.QueryRow(ctx, `SELECT to_regprocedure('identity.connector_rules_save(bytea, text, text, text)')::text`).Scan(&rulesSave); err != nil || rulesSave == nil {
		t.Fatalf("connector_rules_save after re-up = %v %v, want present", rulesSave, err)
	}
	var forced bool
	if err := owner.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE oid = 'identity.connector_grants'::regclass`).Scan(&forced); err != nil || !forced {
		t.Fatalf("relforcerowsecurity after re-up = %v, %v, want true", forced, err)
	}
}

const (
	grantSaveSQL   = `SELECT * FROM identity.connector_grant_save($1, $2, $3, $4::text[], $5, $6)`
	grantDeleteSQL = `SELECT identity.connector_grant_delete($1, $2)`
	rulesSaveSQL   = `SELECT * FROM identity.connector_rules_save($1, $2, $3, $4)`
	readUserID     = `SELECT COALESCE(current_setting('upmo.user_id', true), '')`
	adaGithubGrant = `INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes) VALUES ($1, 'github', 'all', '{}', 'ask')`
)

// savedGrant is one connector_grant_save answer: whether a row was written,
// and the values it held before as storedGrant writes them, or "" for none.
type savedGrant struct {
	written bool
	old     string
}

// grantDefiner calls one grant definer on its own app connection, in a
// transaction with upmo.user_id set to prev, or never set when prev is nil.
// It answers upmo.user_id right after the call and the definer's error. The
// next transaction on the same connection must read upmo.user_id as empty.
func (r *passkeyRig) grantDefiner(t *testing.T, prev *string, scan func(pgx.Tx) error) (string, error) {
	t.Helper()
	conn, err := r.app.Acquire(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(r.ctx) }()
	if prev != nil {
		if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, *prev); err != nil {
			t.Fatal(err)
		}
	}
	if err := scan(tx); err != nil {
		return "", err
	}
	var after string
	if err := tx.QueryRow(r.ctx, readUserID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	var next string
	if err := conn.QueryRow(r.ctx, readUserID).Scan(&next); err != nil || next != "" {
		t.Fatalf("upmo.user_id in the next transaction = %q %v, want empty", next, err)
	}
	return after, nil
}

func (r *passkeyRig) saveGrant(t *testing.T, prev *string, hash []byte, connector, scope string, ids []string, changes string, edit bool) (savedGrant, string, error) {
	t.Helper()
	var got savedGrant
	after, err := r.grantDefiner(t, prev, func(q pgx.Tx) error {
		var oldScope, oldChanges *string
		var oldIDs []string
		if err := q.QueryRow(r.ctx, grantSaveSQL, hash, connector, scope, ids, changes, edit).Scan(&got.written, &oldScope, &oldIDs, &oldChanges); err != nil {
			return err
		}
		if oldScope != nil && oldChanges != nil {
			got.old = *oldScope + " " + strings.Join(oldIDs, ",") + " " + *oldChanges
		}
		return nil
	})
	return got, after, err
}

func (r *passkeyRig) deleteGrant(t *testing.T, prev *string, hash []byte, connector string) (bool, string, error) {
	t.Helper()
	var removed bool
	after, err := r.grantDefiner(t, prev, func(q pgx.Tx) error {
		return q.QueryRow(r.ctx, grantDeleteSQL, hash, connector).Scan(&removed)
	})
	return removed, after, err
}

// grantOwnerHeldToForce hands the grant table and both definers to a role
// with no superuser and no BYPASSRLS, so row security binds the definers.
func grantOwnerHeldToForce(t *testing.T, r *passkeyRig) {
	t.Helper()
	const role = "connector_grant_owner"
	if _, err := r.owner.Exec(r.ctx, `DROP ROLE IF EXISTS `+role); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(r.ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			_, _ = r.owner.Exec(context.Background(), stmt)
		}
	})
	for _, stmt := range []string{
		`ALTER TABLE identity.connector_grants OWNER TO ` + role,
		`ALTER FUNCTION identity.connector_grant_save(bytea, text, text, text[], text, boolean) OWNER TO ` + role,
		`ALTER FUNCTION identity.connector_grant_delete(bytea, text) OWNER TO ` + role,
		`ALTER FUNCTION identity.connector_rules_save(bytea, text, text, text) OWNER TO ` + role,
		`GRANT USAGE ON SCHEMA identity TO ` + role,
		`GRANT SELECT ON identity.sessions TO ` + role,
		`GRANT SELECT, UPDATE ON identity.users TO ` + role,
		`GRANT EXECUTE ON FUNCTION identity.member_connectors_allowed_for(uuid) TO ` + role,
		`GRANT EXECUTE ON FUNCTION identity.recheck_session(bytea) TO ` + role,
	} {
		if _, err := r.owner.Exec(r.ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// Bob's session acts on Bob's grants only, whatever upmo.user_id says, and
// every normal return puts upmo.user_id back. The owner may skip row
// security or be held to it: both must hold.
func TestConnectorGrantDefinersOwnRowOnly(t *testing.T) {
	for name, force := range map[string]bool{"superuser owner": false, "owner held to FORCE": true} {
		t.Run(name, func(t *testing.T) {
			r := newPasskeyRig(t)
			if force {
				grantOwnerHeldToForce(t, r)
			}
			var super, bypass bool
			if err := r.owner.QueryRow(r.ctx, `
				SELECT role.rolsuper, role.rolbypassrls FROM pg_proc AS proc JOIN pg_roles AS role ON role.oid = proc.proowner
				WHERE proc.oid = 'identity.connector_grant_save(bytea, text, text, text[], text, boolean)'::regprocedure`).Scan(&super, &bypass); err != nil {
				t.Fatal(err)
			}
			if force && (super || bypass) || !force && !super {
				t.Fatalf("definer owner superuser=%v bypassrls=%v, want %s", super, bypass, name)
			}
			for _, user := range []domain.UserID{r.ada, r.bob} {
				if _, err := r.owner.Exec(r.ctx, adaGithubGrant, user); err != nil {
					t.Fatal(err)
				}
			}
			ada := r.ada.String()
			adaSame := func(step string) {
				t.Helper()
				if got := storedGrant(t, r.ctx, r.owner, r.ada, "github"); got != "all  ask" {
					t.Fatalf("%s: Ada's github = %q, want all  ask", step, got)
				}
				if got := storedGrant(t, r.ctx, r.owner, r.ada, "slack"); got != "" {
					t.Fatalf("%s: Ada's slack = %q, want none", step, got)
				}
			}
			bobHas := func(step, connector, want string) {
				t.Helper()
				if got := storedGrant(t, r.ctx, r.owner, r.bob, connector); got != want {
					t.Fatalf("%s: Bob's %s = %q, want %q", step, connector, got, want)
				}
			}
			saved := func(step string, got savedGrant, after string, err error, want savedGrant, wantAfter string) {
				t.Helper()
				if err != nil || got != want || after != wantAfter {
					t.Fatalf("%s = %+v, upmo.user_id %q, %v; want %+v, %q", step, got, after, err, want, wantAfter)
				}
			}
			removed := func(step string, got bool, after string, err error, want bool, wantAfter string) {
				t.Helper()
				if err != nil || got != want || after != wantAfter {
					t.Fatalf("%s = %v, upmo.user_id %q, %v; want %v, %q", step, got, after, err, want, wantAfter)
				}
			}

			got, after, err := r.saveGrant(t, &ada, r.bobSess, "github", "these", []string{"bob/r"}, "block", true)
			saved("edit", got, after, err, savedGrant{true, "all  ask"}, ada)
			bobHas("edit", "github", "these bob/r block")
			adaSame("edit")

			got, after, err = r.saveGrant(t, &ada, r.bobSess, "slack", "all", []string{}, "allow", false)
			saved("create", got, after, err, savedGrant{true, ""}, ada)
			bobHas("create", "slack", "all  allow")
			adaSame("create")

			got, after, err = r.saveGrant(t, &ada, r.bobSess, "slack", "all", []string{}, "block", false)
			saved("create over a saved grant", got, after, err, savedGrant{false, ""}, ada)
			bobHas("create over a saved grant", "slack", "all  allow")

			gone, after, err := r.deleteGrant(t, &ada, r.bobSess, "github")
			removed("delete", gone, after, err, true, ada)
			bobHas("delete", "github", "")
			adaSame("delete")

			got, after, err = r.saveGrant(t, &ada, r.bobSess, "github", "all", []string{}, "allow", true)
			saved("edit of a missing grant", got, after, err, savedGrant{false, ""}, ada)
			bobHas("edit of a missing grant", "github", "")

			gone, after, err = r.deleteGrant(t, &ada, r.bobSess, "github")
			removed("delete of a missing grant", gone, after, err, false, ada)
			adaSame("refusals")

			empty := ""
			for label, prev := range map[string]*string{"never set": nil, "empty": &empty} {
				got, after, err := r.saveGrant(t, prev, r.bobSess, "linear", "all", []string{}, "ask", false)
				saved(label+" create", got, after, err, savedGrant{true, ""}, "")
				bobHas(label+" create", "linear", "all  ask")
				gone, after, err := r.deleteGrant(t, prev, r.bobSess, "linear")
				removed(label+" delete", gone, after, err, true, "")
				bobHas(label+" delete", "linear", "")
			}

			// Inside a caller's savepoint the outer transaction keeps its
			// upmo.user_id after a save, and after a save that raises.
			tx, err := r.app.Begin(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(r.ctx) }()
			if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, ada); err != nil {
				t.Fatal(err)
			}
			outer := func(step string) {
				t.Helper()
				var got string
				if err := tx.QueryRow(r.ctx, readUserID).Scan(&got); err != nil || got != ada {
					t.Fatalf("%s: upmo.user_id = %q %v, want Ada", step, got, err)
				}
			}
			for _, c := range []struct {
				step, code string
				hash       []byte
				scope      string
				ids        []string
			}{
				{"save", "", r.bobSess, "all", []string{}},
				{"save by a bad hash", "42501", randomHash(t), "all", []string{}},
				{"save that breaks a check", "23514", r.bobSess, "these", []string{}},
			} {
				if _, err := tx.Exec(r.ctx, `SAVEPOINT grant_call`); err != nil {
					t.Fatal(err)
				}
				_, err := tx.Exec(r.ctx, grantSaveSQL, c.hash, "notion", c.scope, c.ids, "ask", false)
				if pgCode(err) != c.code || (c.code == "" && err != nil) {
					t.Fatalf("%s = %v, want SQLSTATE %q", c.step, err, c.code)
				}
				if err != nil {
					if _, err := tx.Exec(r.ctx, `ROLLBACK TO SAVEPOINT grant_call`); err != nil {
						t.Fatal(err)
					}
				}
				outer(c.step)
			}
		})
	}
}

// A session that ends while a grant change waits for the person lock
// changes nothing.
func TestConnectorGrantDefinersRecheckTheSession(t *testing.T) {
	for name, change := range map[string]func(*passkeyRig) error{
		"create": func(r *passkeyRig) error {
			_, err := r.app.Exec(r.ctx, grantSaveSQL, r.adaSess, "slack", "all", []string{}, "allow", false)
			return err
		},
		"edit": func(r *passkeyRig) error {
			_, err := r.app.Exec(r.ctx, grantSaveSQL, r.adaSess, "github", "all", []string{}, "block", true)
			return err
		},
		"delete": func(r *passkeyRig) error {
			_, err := r.app.Exec(r.ctx, grantDeleteSQL, r.adaSess, "github")
			return err
		},
		"rules": func(r *passkeyRig) error {
			_, err := r.app.Exec(r.ctx, rulesSaveSQL, r.adaSess, "github", "block", "block")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPasskeyRig(t)
			if _, err := r.owner.Exec(r.ctx, adaGithubGrant, r.ada); err != nil {
				t.Fatal(err)
			}
			err := holdAndRace(t, r,
				func(tx pgx.Tx) error {
					if _, err := tx.Exec(r.ctx, `SELECT true FROM identity.users WHERE id = $1 FOR NO KEY UPDATE`, r.ada); err != nil {
						return err
					}
					_, err := tx.Exec(r.ctx, `DELETE FROM identity.sessions WHERE user_id = $1`, r.ada)
					return err
				},
				func() error { return change(r) })
			assertDenied(t, name+" by a session that ended", err)
			if got := storedGrant(t, r.ctx, r.owner, r.ada, "github"); got != "all  ask" {
				t.Fatalf("github = %q, want all  ask", got)
			}
			if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
				t.Fatalf("github rules = %q, want allow ask", got)
			}
			if got := storedGrant(t, r.ctx, r.owner, r.ada, "slack"); got != "" {
				t.Fatalf("slack = %q, want none", got)
			}
		})
	}
}

// Two edits to the same new values wait on the person lock in turn: the
// second sees what the first wrote, so one connector_grant.set is recorded.
func TestConnectorGrantConcurrentEditAudit(t *testing.T) {
	r := newPasskeyRig(t)
	if _, err := r.owner.Exec(r.ctx, adaGithubGrant, r.ada); err != nil {
		t.Fatal(err)
	}
	grant, err := domain.ParseConnectorGrant("github", "these", []string{"upmo-ai/upmo"}, "allow")
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.Passkeys{Pool: r.app}
	const events = `SELECT count(*) FROM audit.pending WHERE action = 'connector_grant.set'`
	before := r.count(t, events)
	edit := func() error { return store.EditConnectorGrant(r.ctx, r.adaSess, grant) }
	err = holdAndRace(t, r,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(r.ctx, `SELECT true FROM identity.users WHERE id = $1 FOR NO KEY UPDATE`, r.ada)
			return err
		},
		func() error { return atOnce(edit, edit) })
	if err != nil {
		t.Fatalf("two edits at once = %v, want both to succeed", err)
	}
	if got := r.count(t, events) - before; got != 1 {
		t.Fatalf("connector_grant.set events from two equal edits = %d, want 1", got)
	}
	if got := storedGrant(t, r.ctx, r.owner, r.ada, "github"); got != "these upmo-ai/upmo allow" {
		t.Fatalf("github = %q, want these upmo-ai/upmo allow", got)
	}
}

// savedRules is one connector_rules_save answer: whether a row was written,
// and the rules before and after as storedRules writes them.
type savedRules struct {
	written    bool
	old, saved string
}

func (r *passkeyRig) saveRules(t *testing.T, prev *string, hash []byte, connector string, reads, changes any) (savedRules, string, error) {
	t.Helper()
	var got savedRules
	after, err := r.grantDefiner(t, prev, func(q pgx.Tx) error {
		var oldReads, oldChanges, newReads, newChanges *string
		if err := q.QueryRow(r.ctx, rulesSaveSQL, hash, connector, reads, changes).Scan(&got.written, &oldReads, &oldChanges, &newReads, &newChanges); err != nil {
			return err
		}
		if oldReads != nil && oldChanges != nil {
			got.old = *oldReads + " " + *oldChanges
		}
		if newReads != nil && newChanges != nil {
			got.saved = *newReads + " " + *newChanges
		}
		return nil
	})
	return got, after, err
}

// UPM-219 1.d: Bob's session writes Bob's rules only, whatever upmo.user_id
// says, and puts upmo.user_id back, with the owner skipping row security or
// held to it.
func TestConnectorRulesSaveOwnRowOnly(t *testing.T) {
	for name, force := range map[string]bool{"superuser owner": false, "owner held to FORCE": true} {
		t.Run(name, func(t *testing.T) {
			r := newPasskeyRig(t)
			if force {
				grantOwnerHeldToForce(t, r)
			}
			for _, user := range []domain.UserID{r.ada, r.bob} {
				if _, err := r.owner.Exec(r.ctx, adaGithubGrant, user); err != nil {
					t.Fatal(err)
				}
			}
			ada := r.ada.String()
			check := func(step string, got savedRules, after string, err error, want savedRules, wantAfter, bob string) {
				t.Helper()
				if err != nil || got != want || after != wantAfter {
					t.Fatalf("%s = %+v, upmo.user_id %q, %v; want %+v, %q", step, got, after, err, want, wantAfter)
				}
				if got := storedRules(t, r.ctx, r.owner, r.bob, "github"); got != bob {
					t.Fatalf("%s: Bob's rules = %q, want %q", step, got, bob)
				}
				if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
					t.Fatalf("%s: Ada's rules = %q, want allow ask", step, got)
				}
			}

			got, after, err := r.saveRules(t, &ada, r.bobSess, "github", "ask", "block")
			check("save", got, after, err, savedRules{true, "allow ask", "ask block"}, ada, "ask block")

			got, after, err = r.saveRules(t, &ada, r.bobSess, "github", nil, "allow")
			check("save of the change rule only", got, after, err, savedRules{true, "ask block", "ask allow"}, ada, "ask allow")

			got, after, err = r.saveRules(t, &ada, r.bobSess, "github", "block", nil)
			check("save of the read rule only", got, after, err, savedRules{true, "ask allow", "block allow"}, ada, "block allow")

			got, after, err = r.saveRules(t, &ada, r.bobSess, "slack", "ask", "ask")
			check("save of a missing grant", got, after, err, savedRules{}, ada, "block allow")
			if got := storedRules(t, r.ctx, r.owner, r.bob, "slack"); got != "" {
				t.Fatalf("Bob's slack = %q, want none", got)
			}

			empty := ""
			for label, prev := range map[string]*string{"never set": nil, "empty": &empty} {
				got, after, err := r.saveRules(t, prev, r.bobSess, "github", "allow", "ask")
				check(label, got, after, err, savedRules{true, "block allow", "allow ask"}, "", "allow ask")
				if _, _, err := r.saveRules(t, prev, r.bobSess, "github", "block", "allow"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// UPM-219 1.h: a session that expires while the rules save waits for the
// person lock changes nothing. The expiry is read on the database clock.
// Without the expiry the same wait saves.
func TestConnectorRulesSaveRefusesExpiryDuringWait(t *testing.T) {
	for name, expires := range map[string]bool{"expires during the wait": true, "no expiry": false} {
		t.Run(name, func(t *testing.T) {
			r := newPasskeyRig(t)
			if _, err := r.owner.Exec(r.ctx, adaGithubGrant, r.ada); err != nil {
				t.Fatal(err)
			}
			if expires {
				if _, err := r.owner.Exec(r.ctx, `UPDATE identity.sessions SET expires_at = clock_timestamp() + interval '2 seconds' WHERE token_hash = $1`, r.adaSess); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := r.owner.Begin(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(r.ctx) }()
			var pid int32
			if err := tx.QueryRow(r.ctx, `SELECT pg_backend_pid() FROM identity.users WHERE id = $1 FOR NO KEY UPDATE`, r.ada).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := r.app.Exec(r.ctx, rulesSaveSQL, r.adaSess, "github", "ask", "block")
				done <- err
			}()
			waitFor := func(what, query string, args ...any) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
					select {
					case err := <-done:
						t.Fatalf("the save finished before %s: %v", what, err)
					default:
					}
					var ok bool
					if err := r.owner.QueryRow(r.ctx, query, args...).Scan(&ok); err != nil {
						t.Fatal(err)
					}
					if ok {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("never %s", what)
					}
				}
			}
			waitFor("waited on the lock", `
				SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`, pid)
			if expires {
				waitFor("passed the expiry", `SELECT clock_timestamp() > expires_at FROM identity.sessions WHERE token_hash = $1`, r.adaSess)
			}
			if err := tx.Commit(r.ctx); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if !expires {
				if err != nil {
					t.Fatalf("save after the wait = %v, want saved", err)
				}
				if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "ask block" {
					t.Fatalf("rules = %q, want ask block", got)
				}
				return
			}
			assertDenied(t, "save by a session that expired during the wait", err)
			if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "allow ask" {
				t.Fatalf("rules = %q, want allow ask", got)
			}
		})
	}
}

// UPM-219 8.b: two equal rules PUTs wait on the person lock in turn: the
// second sees what the first wrote, so one connector_grant.set is recorded.
func TestConnectorRulesConcurrentSaveAudit(t *testing.T) {
	r := newPasskeyRig(t)
	if _, err := r.owner.Exec(r.ctx, adaGithubGrant, r.ada); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	identity.MountConnectorGrants(mux, identity.ConnectorGrants(r.app), r.pass)
	const events = `SELECT count(*) FROM audit.pending WHERE action = 'connector_grant.set'`
	before := r.count(t, events)
	put := func() error {
		rec := call(mux, http.MethodPut, "/api/connectors/github/rules", r.adaCookie, []byte(`{"read":"ask","change":"block"}`))
		if rec.Code != http.StatusOK {
			return fmt.Errorf("PUT = %d %s", rec.Code, rec.Body.String())
		}
		return nil
	}
	err := holdAndRace(t, r,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(r.ctx, `SELECT true FROM identity.users WHERE id = $1 FOR NO KEY UPDATE`, r.ada)
			return err
		},
		func() error { return atOnce(put, put) })
	if err != nil {
		t.Fatalf("two PUTs at once = %v, want both 200", err)
	}
	if got := r.count(t, events) - before; got != 1 {
		t.Fatalf("connector_grant.set events from two equal PUTs = %d, want 1", got)
	}
	if got := storedRules(t, r.ctx, r.owner, r.ada, "github"); got != "ask block" {
		t.Fatalf("rules = %q, want ask block", got)
	}
}

// UPM-560 1.a and 2.a: with allow_member_connectors off, only a person who
// manages settings may save or remove their own grant. The refused member
// holds connectors:manage, so only the switch refuses them. Reads stay open.
func TestMemberConnectorsSwitch(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		r := newStepUpRig(t)
		if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.roles (name, permissions) VALUES
			('Connector desk', ARRAY['connectors:manage']), ('Manager', ARRAY['members:manage', 'settings:manage'])`); err != nil {
			t.Fatal(err)
		}
		r.stepUp(t)
		type person struct {
			role    string
			allowed bool
			user    domain.UserID
			cookie  string
		}
		people := []*person{
			{role: "Viewer"}, {role: "Connector desk"},
			{role: "Manager", allowed: true}, {role: "Admin", allowed: true},
		}
		for i, p := range people {
			p.user, p.cookie = r.grantPerson(t, p.role, "p"+string(rune('a'+i))+"@example.com", p.role)
			if _, err := r.owner.Exec(r.ctx, adaGithubGrant, p.user); err != nil {
				t.Fatal(err)
			}
		}
		setSwitch := func(on bool) {
			t.Helper()
			if _, err := r.owner.Exec(r.ctx, `UPDATE identity.workspace SET allow_member_connectors = $1 WHERE id`, on); err != nil {
				t.Fatal(err)
			}
		}
		const edit = `{"resource_scope":"all","resource_ids":[],"changes":"block"}`
		setSwitch(false)
		for _, p := range people {
			listed := call(r.mux, http.MethodGet, "/api/connector-grants", p.cookie, nil)
			if body := `[{"changes":"ask","connector":"github","resource_ids":[],"resource_scope":"all","scope":"own"}]` + "\n"; listed.Code != http.StatusOK || listed.Body.String() != body {
				t.Fatalf("off, %s list = %d %q, want 200 %q", p.role, listed.Code, listed.Body.String(), body)
			}
			created := call(r.mux, http.MethodPut, "/api/connector-grants/slack", p.cookie, []byte(grantBody))
			edited := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", p.cookie, []byte(edit), "*")
			if !p.allowed {
				removed := call(r.mux, http.MethodDelete, "/api/connector-grants/github", p.cookie, nil)
				for step, rec := range map[string]*httptest.ResponseRecorder{"create": created, "edit": edited, "delete": removed} {
					if rec.Code != http.StatusForbidden || rec.Body.String() != grantRefused {
						t.Errorf("off, %s %s = %d %q, want 403 %q", p.role, step, rec.Code, rec.Body.String(), grantRefused)
					}
				}
				if got := storedGrant(t, r.ctx, r.owner, p.user, "github"); got != "all  ask" {
					t.Errorf("off, %s github = %q, want all  ask", p.role, got)
				}
				if got := storedGrant(t, r.ctx, r.owner, p.user, "slack"); got != "" {
					t.Errorf("off, %s slack = %q, want none", p.role, got)
				}
				continue
			}
			if created.Code != http.StatusOK || edited.Code != http.StatusOK {
				t.Errorf("off, %s create = %d %s, edit = %d %s, want 200 200", p.role, created.Code, created.Body.String(), edited.Code, edited.Body.String())
			}
			if removed := call(r.mux, http.MethodDelete, "/api/connector-grants/github", p.cookie, nil); removed.Code != http.StatusNoContent {
				t.Errorf("off, %s delete = %d %s, want 204", p.role, removed.Code, removed.Body.String())
			}
			if got := storedGrant(t, r.ctx, r.owner, p.user, "github"); got != "" {
				t.Errorf("off, %s github after delete = %q, want none", p.role, got)
			}
		}
		setSwitch(true)
		desk := people[1]
		if edited := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", desk.cookie, []byte(edit), "*"); edited.Code != http.StatusOK {
			t.Fatalf("on again, Connector desk edit = %d %s, want 200", edited.Code, edited.Body.String())
		}
	})

	t.Run("definers", func(t *testing.T) {
		r := newPasskeyRig(t)
		admin := r.person(t, "admin@example.com", "admin", false)
		gone := r.person(t, "gone@example.com", "admin", true)
		if _, err := r.owner.Exec(r.ctx, adaGithubGrant, r.bob); err != nil {
			t.Fatal(err)
		}
		allowedFor := func(step string, want map[string]bool) {
			t.Helper()
			for name, user := range map[string]*domain.UserID{"ada": &r.ada, "bob": &r.bob, "admin": &admin, "disabled admin": &gone, "nobody": nil} {
				var arg any
				if user != nil {
					arg = user.String()
				}
				var got bool
				if err := r.owner.QueryRow(r.ctx, `SELECT identity.member_connectors_allowed_for($1::uuid)`, arg).Scan(&got); err != nil {
					t.Fatalf("%s: member_connectors_allowed_for(%s): %v", step, name, err)
				}
				if got != want[name] {
					t.Errorf("%s: member_connectors_allowed_for(%s) = %v, want %v", step, name, got, want[name])
				}
				var session bool
				tx, err := r.app.Begin(r.ctx)
				if err != nil {
					t.Fatal(err)
				}
				if arg != nil {
					if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, arg); err != nil {
						t.Fatal(err)
					}
				}
				err = tx.QueryRow(r.ctx, `SELECT identity.member_connectors_allowed()`).Scan(&session)
				_ = tx.Rollback(r.ctx)
				if err != nil || session != want[name] {
					t.Errorf("%s: member_connectors_allowed() as %s = %v %v, want %v", step, name, session, err, want[name])
				}
			}
		}
		allowedFor("on", map[string]bool{"ada": true, "bob": true, "admin": true, "disabled admin": true, "nobody": true})
		if _, err := r.owner.Exec(r.ctx, `UPDATE identity.workspace SET allow_member_connectors = false WHERE id`); err != nil {
			t.Fatal(err)
		}
		off := map[string]bool{"ada": true, "admin": true}
		allowedFor("off", off)

		if _, _, err := r.saveGrant(t, nil, r.bobSess, "slack", "all", []string{}, "ask", false); pgCode(err) != "42501" {
			t.Errorf("off, Bob's create = %v, want 42501", err)
		}
		if _, _, err := r.saveGrant(t, nil, r.bobSess, "github", "all", []string{}, "block", true); pgCode(err) != "42501" {
			t.Errorf("off, Bob's edit = %v, want 42501", err)
		}
		if _, _, err := r.deleteGrant(t, nil, r.bobSess, "github"); pgCode(err) != "42501" {
			t.Errorf("off, Bob's delete = %v, want 42501", err)
		}
		if got := storedGrant(t, r.ctx, r.owner, r.bob, "github"); got != "all  ask" {
			t.Errorf("off, Bob's github = %q, want all  ask", got)
		}
		if got := storedGrant(t, r.ctx, r.owner, r.bob, "slack"); got != "" {
			t.Errorf("off, Bob's slack = %q, want none", got)
		}
		if got, _, err := r.saveGrant(t, nil, r.adaSess, "slack", "all", []string{}, "ask", false); err != nil || !got.written {
			t.Errorf("off, Ada's create = %+v %v, want written", got, err)
		}
		if gone, _, err := r.deleteGrant(t, nil, r.adaSess, "slack"); err != nil || !gone {
			t.Errorf("off, Ada's delete = %v %v, want removed", gone, err)
		}

		// No workspace row reads as off: only settings managers pass.
		if _, err := r.owner.Exec(r.ctx, `UPDATE identity.workspace SET allow_member_connectors = true WHERE id`); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(r.ctx, `DELETE FROM identity.workspace WHERE id`); err != nil {
			t.Fatal(err)
		}
		allowedFor("no workspace row", off)
		if _, _, err := r.saveGrant(t, nil, r.bobSess, "slack", "all", []string{}, "ask", false); pgCode(err) != "42501" {
			t.Errorf("no workspace row, Bob's create = %v, want 42501", err)
		}
	})
}
