//go:build integration

package gateway

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const memberRoutesOff = "Your workspace has turned off member routes."

// storedMemberRoutes reads identity.member_routes_allowed() for the person as
// the request role does, the way the brain wires the service.
func storedMemberRoutes(pool *pgxpool.Pool) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, user string) (bool, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, user); err != nil {
			return false, err
		}
		var allowed bool
		err = tx.QueryRow(ctx, `SELECT identity.member_routes_allowed()`).Scan(&allowed)
		return allowed, err
	}
}

// withMemberRoutes serves the routes API with this member routes reader.
func (w *routeVisWorld) withMemberRoutes(read func(context.Context, string) (bool, error)) {
	w.routes.MemberRoutesAllowed = read
	mux := http.NewServeMux()
	RoutesHandler{
		Service:  w.routes,
		Accounts: w.providers,
		Access: func(r *http.Request) (string, bool) {
			u := r.Header.Get("X-Test-User")
			return u, u != ""
		},
	}.MountRoutes(mux, nil)
	w.handler = mux
}

func (w *routeVisWorld) memberRoutes(on bool) {
	w.t.Helper()
	w.exec(`UPDATE identity.workspace SET allow_member_routes = $1 WHERE id`, on)
}

func (w *routeVisWorld) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.owner.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// routeState is a route row, its links and the route audit rows, to prove a
// refusal changed nothing.
func (w *routeVisWorld) routeState(id string) [3]int {
	w.t.Helper()
	return [3]int{
		w.count(`SELECT count(*) FROM gateway.routes WHERE id = $1::uuid AND name = 'route-own-member' AND visibility = 'private'`, id),
		w.count(`SELECT count(*) FROM gateway.route_links WHERE route_id = $1::uuid AND weight = 1`, id),
		w.count(`SELECT count(*) FROM audit.pending WHERE action LIKE 'route.%'`),
	}
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestMemberRoutesOffRefusesDirectWrites(t *testing.T) {
	w := newRouteVisWorld(t)
	type write struct {
		name string
		sql  string
		rows int64
	}
	writes := func(role string) []write {
		route, acct, user := w.own[role], w.ownAcc[role], w.people[role]
		return []write{
			{"insert route", `INSERT INTO gateway.routes (owner_user_id, name, capability, decision, visibility, team_ids, installed)
				VALUES ('` + user + `'::uuid, 'direct-` + role + `', 'chat', '', 'private', '{}', false)`, 1},
			{"update route", `UPDATE gateway.routes SET name = 'direct-renamed' WHERE id = '` + route + `'::uuid`, 1},
			{"delete route", `DELETE FROM gateway.routes WHERE id = '` + route + `'::uuid`, 1},
			{"insert link", `INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, weight, retry_budget)
				VALUES ('` + route + `'::uuid, 2, '` + acct + `'::uuid, 'm', 1, 1)`, 1},
			{"update link", `UPDATE gateway.route_links SET weight = 2 WHERE route_id = '` + route + `'::uuid`, 1},
			{"delete link", `DELETE FROM gateway.route_links WHERE route_id = '` + route + `'::uuid`, 1},
		}
	}

	w.memberRoutes(false)
	for _, c := range writes("member") {
		n, err := w.tryAs(visMember, "", c.sql)
		switch c.name {
		case "insert route", "insert link":
			if sqlState(err) != "42501" {
				t.Errorf("off, member %s: err %v, want SQLSTATE 42501", c.name, err)
			}
		default:
			if err != nil || n != 0 {
				t.Errorf("off, member %s: %d rows, err %v, want 0 rows", c.name, n, err)
			}
		}
	}
	// A settings manager keeps their own private route: the stored role decides,
	// with or without the permission in the request settings.
	for _, allow := range []string{"", domain.SharePermission} {
		for _, c := range writes("custom") {
			if n, err := w.tryAs(visCustom, allow, c.sql); err != nil || n != c.rows {
				t.Errorf("off, settings manager (allow %q) %s: %d rows, err %v, want %d", allow, c.name, n, err, c.rows)
			}
		}
	}

	w.memberRoutes(true)
	for _, c := range writes("member") {
		if n, err := w.tryAs(visMember, "", c.sql); err != nil || n != c.rows {
			t.Errorf("on, member %s: %d rows, err %v, want %d", c.name, n, err, c.rows)
		}
	}
}

func TestMemberRoutesAllowedRule(t *testing.T) {
	w := newRouteVisWorld(t)
	const gone = "10000000-0000-7000-8000-0000000000d1"
	w.exec(`
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at, disabled_at)
		VALUES ($1::uuid, 'gone@example.com', sha256(convert_to('gone@example.com', 'UTF8')), 'k1', 'Gone', (SELECT id FROM identity.roles WHERE key = 'admin'), now(), now())`, gone)
	ask := func(user string) bool {
		t.Helper()
		ctx := context.Background()
		tx, err := w.app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var allowed bool
		if err := tx.QueryRow(ctx, `SELECT set_config('upmo.user_id', $1, true), identity.member_routes_allowed()`, user).Scan(new(string), &allowed); err != nil {
			t.Fatal(err)
		}
		return allowed
	}
	people := []struct {
		name, id string
		off      bool
	}{
		{"member", visMember, false},
		{"settings manager", visCustom, true},
		{"disabled settings manager", gone, false},
		{"no person", "", false},
	}
	w.memberRoutes(false)
	for _, p := range people {
		if got := ask(p.id); got != p.off {
			t.Errorf("off, %s: member_routes_allowed = %v, want %v", p.name, got, p.off)
		}
	}
	w.memberRoutes(true)
	for _, p := range people {
		if !ask(p.id) {
			t.Errorf("on, %s: member_routes_allowed = false, want true", p.name)
		}
	}

	for _, fn := range []string{"identity.member_routes_allowed()", "identity.may_manage_route(uuid, text)"} {
		for role, want := range map[string]bool{"public": false, "upmo_app": true, "upmo_gateway": true} {
			var got bool
			if err := w.owner.QueryRow(context.Background(), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&got); err != nil {
				t.Fatalf("%s for %s: %v", fn, role, err)
			}
			if got != want {
				t.Errorf("%s EXECUTE for %s = %v, want %v", fn, role, got, want)
			}
		}
	}
}

func TestMemberRoutesOffDoesNotResolve(t *testing.T) {
	w := newRouteVisWorld(t)
	w.exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, visTeam, visMember)
	ctx := context.Background()
	for _, pool := range []struct {
		role string
		pool *pgxpool.Pool
	}{
		{"upmo_app", w.app},
		{"upmo_gateway", pgtest.Login(t, w.owner, "upmo_gateway")},
	} {
		t.Run(pool.role, func(t *testing.T) {
			store := postgres.Store{Pool: pool.pool}
			// The teams come with the caller, as the task runner passes them.
			member := domain.Principal{User: visMember, Source: domain.SourceChat, TeamIDs: []string{visTeam}}
			w.memberRoutes(true)
			byName, err := store.ByNameFor(ctx, "route-own-member", member)
			if err != nil {
				t.Fatalf("on, by name: %v", err)
			}
			byID, err := store.ByIDFor(ctx, w.own["member"], member)
			if err != nil {
				t.Fatalf("on, by id: %v", err)
			}

			w.memberRoutes(false)
			if _, err := store.ByNameFor(ctx, "route-own-member", member); !errors.Is(err, domain.ErrNoRoute) {
				t.Errorf("off, member's route by name: %v, want ErrNoRoute", err)
			}
			if _, err := store.ByIDFor(ctx, w.own["member"], member); !errors.Is(err, domain.ErrNoRoute) {
				t.Errorf("off, member's route by id: %v, want ErrNoRoute", err)
			}
			for _, name := range []string{"route-team", "route-everyone", "route-installed"} {
				if got, err := store.ByNameFor(ctx, name, member); err != nil || got.Name != name {
					t.Errorf("off, member resolves %s: %q, %v", name, got.Name, err)
				}
			}
			manager := domain.Principal{User: visCustom, Source: domain.SourceChat, TeamIDs: []string{}}
			if got, err := store.ByNameFor(ctx, "route-own-custom", manager); err != nil || got.Name != "route-own-custom" {
				t.Errorf("off, settings manager's route by name: %q, %v", got.Name, err)
			}
			if got, err := store.ByIDFor(ctx, w.own["custom"], manager); err != nil || got.Name != "route-own-custom" {
				t.Errorf("off, settings manager's route by id: %q, %v", got.Name, err)
			}

			w.memberRoutes(true)
			again, err := store.ByNameFor(ctx, "route-own-member", member)
			if err != nil || !reflect.DeepEqual(again, byName) {
				t.Errorf("on again, by name: %+v, %v, want %+v", again, err, byName)
			}
			againID, err := store.ByIDFor(ctx, w.own["member"], member)
			if err != nil || !reflect.DeepEqual(againID, byID) || len(againID.Links) != 1 {
				t.Errorf("on again, by id: %+v, %v, want %+v", againID, err, byID)
			}
		})
	}
}

func TestMemberRoutesOffHTTP(t *testing.T) {
	w := newRouteVisWorld(t)
	w.withMemberRoutes(storedMemberRoutes(w.app))
	w.exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, visTeam, visMember)
	own := w.own["member"]
	teamBefore := w.listFor(visMember)[w.shared["team"]]

	w.memberRoutes(false)
	before := w.routeState(own)
	if before != [3]int{1, 1, before[2]} {
		t.Fatalf("member's route before = %v", before)
	}
	hop := []map[string]any{{"account_id": w.ownAcc["member"], "model": "m"}}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/gateway/routes", map[string]any{"name": "member-new", "capability": "chat", "hops": hop}},
		{http.MethodPatch, "/api/gateway/routes/" + own, map[string]any{"name": "member-renamed"}},
		{http.MethodPut, "/api/gateway/routes/" + own + "/share", map[string]any{"visibility": "everyone"}},
		{http.MethodDelete, "/api/gateway/routes/" + own, nil},
	} {
		code, raw := w.call(visMember, c.method, c.path, c.body)
		if code != http.StatusForbidden || string(raw) != `{"error":"`+memberRoutesOff+`"}`+"\n" {
			t.Errorf("off, member %s %s = %d %s, want 403 off copy", c.method, c.path, code, raw)
		}
	}
	code, raw := w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name": "member-shared", "capability": "chat", "visibility": "everyone",
		"hops": []map[string]any{{"account_id": w.sharedAcc["everyone"], "model": "m"}},
	})
	if code != http.StatusForbidden || message(t, raw) != "Only workspace admins can share a route." {
		t.Errorf("off, member POST everyone = %d %s, want 403 share copy", code, raw)
	}
	if after := w.routeState(own); after != before {
		t.Errorf("off, member's route, links, route audit rows = %v, want %v", after, before)
	}
	if n := w.count(`SELECT count(*) FROM gateway.routes WHERE name IN ('member-new', 'member-shared')`); n != 0 {
		t.Errorf("%d refused routes stored", n)
	}

	listed := w.listFor(visMember)
	if got := listed[own]; got.CanManage || got.CanUse || got.Usable || !got.IsOwner {
		t.Errorf("off, member's own route listed as can_manage %v can_use %v usable %v is_owner %v",
			got.CanManage, got.CanUse, got.Usable, got.IsOwner)
	}
	if got := listed[w.shared["team"]]; !reflect.DeepEqual(got, teamBefore) || !got.CanUse {
		t.Errorf("off, team route = %+v, want %+v", got, teamBefore)
	}

	// A settings manager keeps every write.
	code, raw = w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name": "admin-new", "capability": "chat",
		"hops": []map[string]any{{"account_id": w.sharedAcc["everyone"], "model": "m"}},
	})
	if code != http.StatusCreated {
		t.Fatalf("off, settings manager POST = %d %s, want 201", code, raw)
	}
	made := decode[map[string]any](t, raw)["id"].(string)
	if code, raw := w.call(visAdmin, http.MethodPatch, "/api/gateway/routes/"+made, map[string]any{"name": "admin-renamed"}); code != http.StatusOK {
		t.Errorf("off, settings manager PATCH = %d %s, want 200", code, raw)
	}
	if code, raw := w.call(visAdmin, http.MethodPut, "/api/gateway/routes/"+made+"/share", map[string]any{"visibility": "everyone"}); code != http.StatusOK {
		t.Errorf("off, settings manager PUT share = %d %s, want 200", code, raw)
	}
	if code, raw := w.call(visAdmin, http.MethodDelete, "/api/gateway/routes/"+made, nil); code != http.StatusNoContent {
		t.Errorf("off, settings manager DELETE = %d %s, want 204", code, raw)
	}

	w.memberRoutes(true)
	if got := w.listFor(visMember)[own]; !got.CanManage || !got.CanUse || !got.Usable || !got.IsOwner {
		t.Errorf("on, member's own route listed as can_manage %v can_use %v usable %v is_owner %v",
			got.CanManage, got.CanUse, got.Usable, got.IsOwner)
	}
}

func TestMemberRoutesDatabaseRefusalIsNot500(t *testing.T) {
	w := newRouteVisWorld(t)
	w.withMemberRoutes(func(context.Context, string) (bool, error) { return true, nil })
	own := w.own["member"]
	w.memberRoutes(false)
	before := w.routeState(own)

	code, raw := w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name": "member-new", "capability": "chat",
		"hops": []map[string]any{{"account_id": w.ownAcc["member"], "model": "m"}},
	})
	if code != http.StatusForbidden || message(t, raw) != "This route cannot be changed." {
		t.Errorf("refused insert = %d %s, want 403 This route cannot be changed.", code, raw)
	}
	if code, raw := w.call(visMember, http.MethodDelete, "/api/gateway/routes/"+own, nil); code != http.StatusNotFound {
		t.Errorf("refused delete = %d %s, want 404", code, raw)
	}
	if after := w.routeState(own); after != before {
		t.Errorf("member's route, links, route audit rows = %v, want %v", after, before)
	}
	if n := w.count(`SELECT count(*) FROM gateway.routes WHERE name = 'member-new'`); n != 0 {
		t.Errorf("%d refused routes stored", n)
	}
}

func TestMemberRoutesFlipDuringDelete(t *testing.T) {
	w := newRouteVisWorld(t)
	w.withMemberRoutes(storedMemberRoutes(w.app))
	own := w.own["member"]
	before := w.routeState(own)
	ctx := context.Background()

	lock, err := w.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	var pid int32
	if err := lock.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(ctx, `SELECT 1 FROM gateway.route_links WHERE route_id = $1::uuid FOR UPDATE`, own); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		code int
		raw  []byte
	}
	done := make(chan answer, 1)
	go func() {
		code, raw := w.call(visMember, http.MethodDelete, "/api/gateway/routes/"+own, nil)
		done <- answer{code, raw}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		blocked, err := pgtest.BlockedBy(ctx, w.owner, pid)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the delete never waited on the locked link")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := w.owner.Exec(ctx, `UPDATE identity.workspace SET allow_member_routes = false WHERE id`); err != nil {
		t.Fatal(err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.code != http.StatusNotFound {
		t.Errorf("delete across the flip = %d %s, want 404", got.code, got.raw)
	}
	if after := w.routeState(own); after != before {
		t.Errorf("member's route, links, route audit rows = %v, want %v", after, before)
	}
}

func TestMemberRoutesReadFailureRefuses(t *testing.T) {
	w := newRouteVisWorld(t)
	w.withMemberRoutes(func(context.Context, string) (bool, error) { return false, errors.New("read failed") })
	routes := w.count(`SELECT count(*) FROM gateway.routes`)
	code, raw := w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name": "member-new", "capability": "chat",
		"hops": []map[string]any{{"account_id": w.ownAcc["member"], "model": "m"}},
	})
	if code != http.StatusInternalServerError {
		t.Errorf("POST with the switch unread = %d %s, want 500", code, raw)
	}
	if code, raw := w.call(visMember, http.MethodGet, "/api/gateway/routes", nil); code != http.StatusInternalServerError {
		t.Errorf("GET with the switch unread = %d %s, want 500", code, raw)
	}
	if n := w.count(`SELECT count(*) FROM gateway.routes`); n != routes {
		t.Errorf("%d routes after the refused POST, want %d", n, routes)
	}
}
