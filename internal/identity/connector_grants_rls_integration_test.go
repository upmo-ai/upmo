//go:build integration

package identity_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/upmo-ai/upmo/internal/identity"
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
	cookie, session, err := r.passkeys.Sessions.Start(r.ctx, user, "password", "")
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
		if body := `[{"changes":"` + p.create + `","connector":"github","resource_ids":[],"resource_scope":"all"}]` + "\n"; listed.Code != http.StatusOK || listed.Body.String() != body {
			t.Fatalf("%s list = %d %q, want 200 %q", p.role, listed.Code, listed.Body.String(), body)
		}
	}

	for _, p := range people {
		t.Run(p.role, func(t *testing.T) {
			body := `{"resource_scope":"these","resource_ids":["` + p.role + `/r"],"changes":"` + p.edit + `"}`
			edited := grantCall(r.mux, http.MethodPut, "/api/connector-grants/github", p.cookie, []byte(body), "*")
			if out := `{"changes":"` + p.edit + `","connector":"github","resource_ids":["` + p.role + `/r"],"resource_scope":"these"}` + "\n"; edited.Code != http.StatusOK || edited.Body.String() != out {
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
	if n, err := asPerson(ctx, app, "", `UPDATE identity.connector_grants SET changes = 'allow'`); err != nil || n != 0 {
		t.Fatalf("update without upmo.user_id = %d %v, want 0 rows", n, err)
	}
	if n, err := asPerson(ctx, app, "", `DELETE FROM identity.connector_grants`); err != nil || n != 0 {
		t.Fatalf("delete without upmo.user_id = %d %v, want 0 rows", n, err)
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
	if n, err := asPerson(ctx, app, member, `UPDATE identity.connector_grants SET changes = 'allow' WHERE user_id = $1`, admin); err != nil || n != 0 {
		t.Fatalf("member updates admin = %d %v, want 0 rows", n, err)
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
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("re-up: %v", err)
	}
	var forced bool
	if err := owner.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE oid = 'identity.connector_grants'::regclass`).Scan(&forced); err != nil || !forced {
		t.Fatalf("relforcerowsecurity after re-up = %v, %v, want true", forced, err)
	}
}
