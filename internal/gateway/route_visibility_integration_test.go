//go:build integration

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

type routeVisWant struct {
	see, use, manage bool
}

func routeVisAccess(role, kind string, onTeam bool) routeVisWant {
	manage := role == "owner" || role == "admin" || role == "custom"
	switch kind {
	case "own":
		return routeVisWant{see: true, use: true, manage: true}
	case "private":
		return routeVisWant{}
	case "team":
		return routeVisWant{see: onTeam || manage, use: onTeam, manage: manage}
	case "everyone":
		return routeVisWant{see: true, use: true, manage: manage}
	case "installed":
		return routeVisWant{see: true, use: true, manage: false}
	default:
		return routeVisWant{}
	}
}

type routeVisWorld struct {
	t         *testing.T
	owner     *pgxpool.Pool
	app       *pgxpool.Pool
	people    map[string]string
	shared    map[string]string
	own       map[string]string
	sharedAcc map[string]string
	ownAcc    map[string]string
	handler   http.Handler
	providers app.Providers
	routes    app.RouteService
}

func newRouteVisWorld(t *testing.T) *routeVisWorld {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := audit.Up(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, pool, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, pool, Schema, Migrations()); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, pool)
	keys := masterKeys(t, 'r')
	members := identity.Members(appPool, nil, "http://example.test", nil, nil)
	providers := NewProviders(appPool, keys, nil)
	providers.LocalPlan = func(context.Context, string) bool { return true }
	providers.Allow = func(ctx context.Context, user string) (string, error) {
		id, err := identity.ParseUserID(user)
		if err != nil {
			return "", err
		}
		return members.SettingsAllow(ctx, id)
	}
	providers.Teams = func(ctx context.Context, user string) ([]string, error) {
		id, err := identity.ParseUserID(user)
		if err != nil {
			return nil, err
		}
		return members.TeamsOf(ctx, id)
	}
	// The team names come from identity.names_of, which needs a live session:
	// the owner's, added below once the people exist.
	var namesHash []byte
	providers.Names = func(ctx context.Context, teams []string) (map[string]string, error) {
		_, names, err := members.NamesOf(ctx, namesHash, nil, teams)
		return names, err
	}
	routesSvc := NewRoutes(appPool, nil)
	routesSvc.Allow = providers.Allow
	routesSvc.Teams = providers.Teams
	routesSvc.Names = providers.Names

	mux := http.NewServeMux()
	access := func(r *http.Request) (string, bool) {
		u := r.Header.Get("X-Test-User")
		return u, u != ""
	}
	ProvidersHandler{Service: providers, Access: access, StepUp: func(*http.Request) bool { return true }}.MountProviders(mux, nil)
	RoutesHandler{
		Book:     NewRouteBook(appPool),
		Service:  routesSvc,
		Accounts: providers,
		Access:   access,
	}.MountRoutes(mux, nil)

	w := &routeVisWorld{
		t:         t,
		owner:     pool,
		app:       appPool,
		people:    map[string]string{"owner": visOwner, "admin": visAdmin, "member": visMember, "viewer": visViewer, "custom": visCustom},
		shared:    map[string]string{},
		own:       map[string]string{},
		sharedAcc: map[string]string{},
		ownAcc:    map[string]string{},
		handler:   mux,
		providers: providers,
		routes:    routesSvc,
	}

	w.exec(`INSERT INTO identity.roles (name, permissions) VALUES ('Desk', '{settings:manage}')`)
	for _, person := range []struct{ id, email, role string }{
		{visOwner, "owner@example.com", "owner"},
		{visAdmin, "admin@example.com", "admin"},
		{visMember, "member@example.com", "member"},
		{visViewer, "viewer@example.com", "viewer"},
		{visCustom, "custom@example.com", "Desk"},
		{visStranger, "stranger@example.com", "member"},
	} {
		w.exec(`
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3 OR (key IS NULL AND name = $3)), now())`,
			person.id, person.email, person.role)
	}
	w.exec(`INSERT INTO identity.teams (id, name) VALUES ($1::uuid, 'Finance')`, visTeam)
	if err := pool.QueryRow(ctx, `
		INSERT INTO identity.sessions (user_id, token_hash, created_at, last_seen_at, expires_at)
		VALUES ($1::uuid, decode(md5(random()::text) || md5(random()::text), 'hex'), now(), now(), now() + interval '1 hour')
		RETURNING token_hash`, visOwner).Scan(&namesHash); err != nil {
		t.Fatal(err)
	}

	insertAcct := func(id, ref, owner, vis string, house bool) {
		teams := "{}"
		if vis == "team" {
			teams = "{" + visTeam + "}"
		}
		w.exec(`
			INSERT INTO gateway.provider_accounts
				(id, owner_user_id, name, adapter, credential_ref, plan_kind, house, provider, visibility, team_ids, status)
			VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, 'fake', $4, 'metered', $5, 'fake', $6, $7::uuid[], 'Connected')`,
			id, owner, ref, ref, house, vis, teams)
		w.exec(`INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'm', 1)`, id)
		w.exec(`INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1, decode('00', 'hex'), decode('000000000000000000000000', 'hex'), 'k', decode('00', 'hex'), decode('000000000000000000000000', 'hex'))`, ref)
	}

	w.sharedAcc["private"] = "20000000-0000-7000-8000-000000000001"
	w.sharedAcc["team"] = "20000000-0000-7000-8000-000000000002"
	w.sharedAcc["everyone"] = "20000000-0000-7000-8000-000000000003"
	w.sharedAcc["house"] = "20000000-0000-7000-8000-000000000004"
	insertAcct(w.sharedAcc["private"], "ref_stranger", visStranger, "private", false)
	insertAcct(w.sharedAcc["team"], "ref_team", visAdmin, "team", false)
	insertAcct(w.sharedAcc["everyone"], "ref_everyone", visAdmin, "everyone", false)
	insertAcct(w.sharedAcc["house"], "ref_house", "", "everyone", true)

	for role, uid := range w.people {
		id := "30000000-0000-7000-8000-00000000000" + uid[len(uid)-1:]
		w.ownAcc[role] = id
		insertAcct(id, "ref_own_"+role, uid, "private", false)
	}

	insertRoute := func(id, name, owner, vis string, installed bool, acctID string) {
		teams := "{}"
		if vis == "team" {
			teams = "{" + visTeam + "}"
		}
		w.exec(`
			INSERT INTO gateway.routes (id, name, capability, decision, owner_user_id, visibility, team_ids, installed)
			VALUES ($1::uuid, $2, 'chat', '', NULLIF($3, '')::uuid, $4, $5::uuid[], $6)`,
			id, name, owner, vis, teams, installed)
		w.exec(`
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, weight, retry_budget)
			VALUES ($1::uuid, 1, $2::uuid, 'm', 1, 1)`, id, acctID)
	}

	w.shared["private"] = "40000000-0000-7000-8000-000000000001"
	w.shared["team"] = "40000000-0000-7000-8000-000000000002"
	w.shared["everyone"] = "40000000-0000-7000-8000-000000000003"
	w.shared["installed"] = "40000000-0000-7000-8000-000000000004"
	insertRoute(w.shared["private"], "route-stranger", visStranger, "private", false, w.sharedAcc["private"])
	insertRoute(w.shared["team"], "route-team", visAdmin, "team", false, w.sharedAcc["team"])
	insertRoute(w.shared["everyone"], "route-everyone", visAdmin, "everyone", false, w.sharedAcc["everyone"])
	insertRoute(w.shared["installed"], "route-installed", "", "everyone", true, w.sharedAcc["house"])

	for role, uid := range w.people {
		id := "50000000-0000-7000-8000-00000000000" + uid[len(uid)-1:]
		w.own[role] = id
		insertRoute(id, "route-own-"+role, uid, "private", false, w.ownAcc[role])
	}
	return w
}

func (w *routeVisWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.owner.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

func (w *routeVisWorld) call(user, method, path string, body any) (int, []byte) {
	w.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			w.t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	rec := httptest.NewRecorder()
	w.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (w *routeVisWorld) listFor(user string) map[string]app.ListedRoute {
	w.t.Helper()
	code, raw := w.call(user, http.MethodGet, "/api/gateway/routes", nil)
	if code != http.StatusOK {
		w.t.Fatalf("list for %s = %d %s", user, code, raw)
	}
	var rows []app.ListedRoute
	if err := json.Unmarshal(raw, &rows); err != nil {
		w.t.Fatal(err)
	}
	out := make(map[string]app.ListedRoute, len(rows))
	for _, r := range rows {
		out[r.ID] = r
	}
	return out
}

func (w *routeVisWorld) tryAs(user, allow, sql string, args ...any) (int64, error) {
	w.t.Helper()
	ctx := context.Background()
	tx, err := w.app.Begin(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	teams := "{}"
	if user != "" {
		var got *string
		if err := w.owner.QueryRow(ctx, `
			SELECT array_agg(team_id ORDER BY team_id)::text
			FROM identity.team_members WHERE user_id = $1::uuid`, user).Scan(&got); err != nil {
			w.t.Fatal(err)
		}
		if got != nil {
			teams = *got
		}
	}
	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
			set_config('upmo.allow', $2, true),
			set_config('upmo.teams', $3, true)`, user, allow, teams); err != nil {
		w.t.Fatal(err)
	}
	tag, err := tx.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

func TestRouteAccessMatrixAndRLS(t *testing.T) {
	w := newRouteVisWorld(t)

	for _, onTeam := range []bool{false, true} {
		label := "off-team"
		if onTeam {
			label = "on-team"
			for _, uid := range w.people {
				w.exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid) ON CONFLICT DO NOTHING`, visTeam, uid)
			}
		}
		t.Run(label, func(t *testing.T) {
			for role, uid := range w.people {
				allow := ""
				if role == "owner" || role == "admin" || role == "custom" {
					allow = domain.SharePermission
				}
				listed := w.listFor(uid)
				for _, kind := range []string{"own", "private", "team", "everyone", "installed"} {
					id := w.shared[kind]
					if kind == "own" {
						id = w.own[role]
					}
					want := routeVisAccess(role, kind, onTeam)
					got, seen := listed[id]
					if seen != want.see {
						t.Errorf("%s %s see = %v, want %v", role, kind, seen, want.see)
					}
					if seen {
						if got.CanUse != want.use {
							t.Errorf("%s %s can_use = %v, want %v", role, kind, got.CanUse, want.use)
						}
						if got.CanManage != want.manage {
							t.Errorf("%s %s can_manage = %v, want %v", role, kind, got.CanManage, want.manage)
						}
						if got.Usable != want.use {
							t.Errorf("%s %s usable = %v, want %v", role, kind, got.Usable, want.use)
						}
					}
					// Direct SQL RLS checks on gateway.routes and gateway.route_links.
					n, err := w.tryAs(uid, allow, `SELECT 1 FROM gateway.routes WHERE id = $1::uuid`, id)
					if err != nil {
						t.Fatalf("%s %s select route: %v", role, kind, err)
					}
					if (n == 1) != want.see {
						t.Errorf("%s %s sql routes select = %d, want see=%v", role, kind, n, want.see)
					}
					ln, err := w.tryAs(uid, allow, `SELECT 1 FROM gateway.route_links WHERE route_id = $1::uuid`, id)
					if err != nil {
						t.Fatalf("%s %s select link: %v", role, kind, err)
					}
					if (ln == 1) != want.see {
						t.Errorf("%s %s sql route_links select = %d, want see=%v", role, kind, ln, want.see)
					}
					un, err := w.tryAs(uid, allow, `UPDATE gateway.routes SET name = name || '-x' WHERE id = $1::uuid`, id)
					if err != nil {
						t.Fatalf("%s %s update route: %v", role, kind, err)
					}
					if (un == 1) != want.manage {
						t.Errorf("%s %s sql routes update = %d, want manage=%v", role, kind, un, want.manage)
					}
					dn, err := w.tryAs(uid, allow, `DELETE FROM gateway.route_links WHERE route_id = $1::uuid`, id)
					if err != nil {
						t.Fatalf("%s %s delete link: %v", role, kind, err)
					}
					if (dn == 1) != want.manage {
						t.Errorf("%s %s sql route_links delete = %d, want manage=%v", role, kind, dn, want.manage)
					}
				}
			}
		})
	}
}

func TestRouteValidationShareAndAntiShadowingHTTP(t *testing.T) {
	w := newRouteVisWorld(t)

	// 1. Private route anti-shadowing against installed, everyone, and non-member team routes (422).
	for _, shadowed := range []string{"route-installed", "route-everyone", "route-team"} {
		code, raw := w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
			"name":       shadowed,
			"capability": "chat",
			"hops":       []map[string]any{{"account_id": w.ownAcc["member"], "model": "m"}},
		})
		if code != http.StatusUnprocessableEntity {
			t.Errorf("shadow %q = %d %s, want 422", shadowed, code, raw)
		}
	}

	// 2. Two users can each create a private route with the same name; duplicate for same user is 409.
	code, raw := w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "personal-fast",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": w.ownAcc["member"], "model": "m"}},
	})
	if code != http.StatusCreated {
		t.Fatalf("member create = %d %s", code, raw)
	}
	var memberRoute app.ListedRoute
	if err := json.Unmarshal(raw, &memberRoute); err != nil {
		t.Fatal(err)
	}
	code, raw = w.call(visViewer, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "personal-fast",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": w.ownAcc["viewer"], "model": "m"}},
	})
	if code != http.StatusCreated {
		t.Fatalf("viewer same private name = %d %s", code, raw)
	}
	code, raw = w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "personal-fast",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": w.ownAcc["member"], "model": "m"}},
	})
	if code != http.StatusConflict {
		t.Fatalf("member duplicate = %d %s, want 409", code, raw)
	}

	// 3. MaxRouteHops = 3 and cycle rejection (422).
	code, raw = w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "too-long",
		"capability": "chat",
		"hops": []map[string]any{
			{"account_id": w.ownAcc["member"], "model": "m1"},
			{"account_id": w.ownAcc["member"], "model": "m2"},
			{"account_id": w.sharedAcc["everyone"], "model": "m3"},
			{"account_id": w.sharedAcc["house"], "model": "m4"},
		},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf(">3 hops = %d %s, want 422", code, raw)
	}
	code, raw = w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "cycle-route",
		"capability": "chat",
		"hops": []map[string]any{
			{"account_id": w.ownAcc["member"], "model": "m1"},
			{"account_id": w.ownAcc["member"], "model": "m1"},
		},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("cycle = %d %s, want 422", code, raw)
	}

	// 4. Actor must have can_use on every hop's provider_account_id.
	// Stranger's private account -> 422.
	code, raw = w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "bad-hop-stranger",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": w.sharedAcc["private"], "model": "m"}},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("stranger account hop = %d %s, want 422", code, raw)
	}
	// Team account that admin manages (may_manage) but is NOT on the team (may_use=false) -> 403.
	code, raw = w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "bad-hop-team",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": w.sharedAcc["team"], "model": "m"}},
	})
	if code != http.StatusForbidden {
		t.Fatalf("unusable team account hop = %d %s, want 403", code, raw)
	}

	// 5. Shared routes cannot reference a private provider account on create, update, or share (422).
	code, raw = w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "shared-with-priv",
		"capability": "chat",
		"visibility": "everyone",
		"hops":       []map[string]any{{"account_id": w.ownAcc["admin"], "model": "m"}},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("create shared with private account = %d %s, want 422", code, raw)
	}
	// Admin creates a private route with their private account, then tries to share it -> 422.
	code, raw = w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "admin-priv",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": w.ownAcc["admin"], "model": "m"}},
	})
	if code != http.StatusCreated {
		t.Fatalf("admin private create = %d %s", code, raw)
	}
	var adminPriv app.ListedRoute
	if err := json.Unmarshal(raw, &adminPriv); err != nil {
		t.Fatal(err)
	}
	code, raw = w.call(visAdmin, http.MethodPut, "/api/gateway/routes/"+adminPriv.ID+"/share", map[string]any{
		"visibility": "everyone",
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("share private route with private account = %d %s, want 422", code, raw)
	}
	// Replace hop with everyone account, then sharing succeeds!
	code, raw = w.call(visAdmin, http.MethodPatch, "/api/gateway/routes/"+adminPriv.ID, map[string]any{
		"hops": []map[string]any{{"account_id": w.sharedAcc["everyone"], "model": "m"}},
	})
	if code != http.StatusOK {
		t.Fatalf("patch hop = %d %s", code, raw)
	}
	code, raw = w.call(visAdmin, http.MethodPut, "/api/gateway/routes/"+adminPriv.ID+"/share", map[string]any{
		"visibility": "team",
		"team_ids":   []string{visTeam},
	})
	if code != http.StatusOK {
		t.Fatalf("share valid team route = %d %s", code, raw)
	}
	// Trying to PATCH a private account hop back into the now-shared route -> 422.
	code, raw = w.call(visAdmin, http.MethodPatch, "/api/gateway/routes/"+adminPriv.ID, map[string]any{
		"hops": []map[string]any{{"account_id": w.ownAcc["admin"], "model": "m"}},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("patch shared route with private account = %d %s, want 422", code, raw)
	}
	// Trying to make the shared everyone provider account private while shared route uses it -> 422.
	code, raw = w.call(visAdmin, http.MethodPut, "/api/providers/"+w.sharedAcc["everyone"], map[string]any{
		"visibility": "private",
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("unshare provider used by shared route = %d %s, want 422", code, raw)
	}

	// 6. Member cannot share their own route (403); owner cannot edit/share/delete installed route (403).
	code, _ = w.call(visMember, http.MethodPut, "/api/gateway/routes/"+memberRoute.ID+"/share", map[string]any{
		"visibility": "everyone",
	})
	if code != http.StatusForbidden {
		t.Fatalf("member share = %d, want 403", code)
	}
	for _, req := range []struct{ method, path string }{
		{http.MethodPatch, "/api/gateway/routes/" + w.shared["installed"]},
		{http.MethodPut, "/api/gateway/routes/" + w.shared["installed"] + "/share"},
		{http.MethodDelete, "/api/gateway/routes/" + w.shared["installed"]},
	} {
		code, raw = w.call(visOwner, req.method, req.path, map[string]any{"name": "x", "visibility": "everyone"})
		if code != http.StatusForbidden {
			t.Errorf("%s %s installed = %d %s, want 403", req.method, req.path, code, raw)
		}
	}
}

func TestRouteDefaultsAndDownUp(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := migrate.Up(ctx, pool, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, pool, Schema, Migrations()); err != nil {
		t.Fatal(err)
	}

	const routeOwner = "019a0000-0000-7000-8000-000000000001"
	var routeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO gateway.routes (owner_user_id, name, capability, decision)
		VALUES ($1::uuid, 'default-chat', 'chat', '')
		RETURNING id::text`, routeOwner).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	var installed bool
	var vis, owner string
	var teams []string
	if err := pool.QueryRow(ctx, `
		SELECT installed, visibility, COALESCE(owner_user_id::text, ''), team_ids::text[]
		FROM gateway.routes WHERE id = $1::uuid`, routeID).Scan(&installed, &vis, &owner, &teams); err != nil {
		t.Fatal(err)
	}
	if installed || vis != "everyone" || owner != routeOwner || len(teams) != 0 {
		t.Fatalf("default route = installed:%v vis:%q owner:%q teams:%v", installed, vis, owner, teams)
	}

	var forced int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_class
		WHERE oid IN ('gateway.routes'::regclass, 'gateway.route_links'::regclass)
		  AND relrowsecurity AND relforcerowsecurity`).Scan(&forced); err != nil || forced != 2 {
		t.Fatalf("forced RLS tables = %d, %v", forced, err)
	}

	if err := migrate.Down(ctx, pool, Schema, Migrations()); err != nil {
		t.Fatalf("down: %v", err)
	}
	var ns *string
	if err := pool.QueryRow(ctx, `SELECT to_regnamespace('gateway')::text`).Scan(&ns); err != nil {
		t.Fatal(err)
	}
	if ns != nil {
		t.Fatalf("gateway schema survived down: %q", *ns)
	}
	if err := migrate.Up(ctx, pool, Schema, Migrations()); err != nil {
		t.Fatalf("re-up: %v", err)
	}
	var version int
	if err := pool.QueryRow(ctx, `SELECT max(version_id) FROM gateway.goose_db_version WHERE is_applied`).Scan(&version); err != nil || version != 1 {
		t.Fatalf("version after re-up = %d, %v", version, err)
	}
}

func TestSharedRouteAccountVisibilityBlindSpots(t *testing.T) {
	w := newRouteVisWorld(t)

	createEveryoneAccount := func(owner, name string) string {
		t.Helper()
		code, raw := w.call(owner, http.MethodPost, "/api/providers", map[string]any{
			"provider":   "custom",
			"name":       name,
			"adapter":    "openai_compat",
			"plan_kind":  "local",
			"base_url":   "http://127.0.0.1:11434",
			"models":     []string{"m"},
			"visibility": "everyone",
		})
		if code != http.StatusCreated {
			t.Fatalf("create provider %q = %d %s", name, code, raw)
		}
		return decode[struct {
			ID string `json:"id"`
		}](t, raw).ID
	}

	queryBoolAs := func(user, allow, sql string, arg string) bool {
		t.Helper()
		ctx := context.Background()
		tx, err := w.app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			SELECT set_config('upmo.user_id', $1, true),
				set_config('upmo.allow', $2, true),
				set_config('upmo.teams', '{}', true)`, user, allow); err != nil {
			t.Fatal(err)
		}
		var out bool
		if err := tx.QueryRow(ctx, sql, arg).Scan(&out); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}

	t.Run("invisible team route blocks making account private", func(t *testing.T) {
		acctID := createEveryoneAccount(visOwner, "Owner Everyone A")

		code, raw := w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
			"name":       "team-only-route-a",
			"capability": "chat",
			"visibility": "team",
			"team_ids":   []string{visTeam},
			"hops":       []map[string]any{{"account_id": acctID, "model": "m"}},
		})
		if code != http.StatusCreated {
			t.Fatalf("create team route = %d %s", code, raw)
		}
		teamRoute := decode[app.ListedRoute](t, raw)

		// Under RLS, a caller without settings:manage and off visTeam cannot see
		// the team route, yet the SECURITY DEFINER helper detects the shared use.
		n, err := w.tryAs(visMember, "", `SELECT 1 FROM gateway.routes WHERE id = $1::uuid`, teamRoute.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("off-team member saw %d rows for team route, want 0", n)
		}
		if !queryBoolAs(visMember, "", `SELECT gateway.provider_account_used_by_shared_route($1::uuid)`, acctID) {
			t.Fatal("provider_account_used_by_shared_route = false, want true")
		}

		// Account owner (also off visTeam) cannot make the account private.
		code, raw = w.call(visOwner, http.MethodPut, "/api/providers/"+acctID, map[string]any{
			"visibility": "private",
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("make account private = %d %s, want 422", code, raw)
		}
		if got := message(t, raw); got != "A provider used by a shared route cannot be made private." {
			t.Fatalf("error = %q", got)
		}
	})

	t.Run("invisible private account blocks sharing existing private route", func(t *testing.T) {
		acctID := createEveryoneAccount(visOwner, "Owner Everyone B")

		code, raw := w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
			"name":       "admin-priv-b",
			"capability": "chat",
			"hops":       []map[string]any{{"account_id": acctID, "model": "m"}},
		})
		if code != http.StatusCreated {
			t.Fatalf("create private route = %d %s", code, raw)
		}
		privRoute := decode[app.ListedRoute](t, raw)

		// Only a private route links acctID, so visOwner can make it private.
		code, raw = w.call(visOwner, http.MethodPut, "/api/providers/"+acctID, map[string]any{
			"visibility": "private",
		})
		if code != http.StatusOK {
			t.Fatalf("make account private = %d %s, want 200", code, raw)
		}

		// Under RLS, visAdmin (even with settings:manage) can no longer see acctID,
		// yet the SECURITY DEFINER helper detects the private account on privRoute.
		n, err := w.tryAs(visAdmin, domain.SharePermission, `SELECT 1 FROM gateway.provider_accounts WHERE id = $1::uuid`, acctID)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("admin saw %d rows for owner's private account, want 0", n)
		}
		if !queryBoolAs(visAdmin, domain.SharePermission, `SELECT gateway.route_has_private_account($1::uuid)`, privRoute.ID) {
			t.Fatal("route_has_private_account = false, want true")
		}

		// Sharing the existing private route via PUT .../share must fail with 422.
		code, raw = w.call(visAdmin, http.MethodPut, "/api/gateway/routes/"+privRoute.ID+"/share", map[string]any{
			"visibility": "everyone",
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("PUT share = %d %s, want 422", code, raw)
		}
		if got := message(t, raw); got != "A shared route cannot use a private provider account." {
			t.Fatalf("PUT share error = %q", got)
		}

		// Changing visibility via PATCH without replacing hops must also fail with 422.
		code, raw = w.call(visAdmin, http.MethodPatch, "/api/gateway/routes/"+privRoute.ID, map[string]any{
			"visibility": "team",
			"team_ids":   []string{visTeam},
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH share = %d %s, want 422", code, raw)
		}
		if got := message(t, raw); got != "A shared route cannot use a private provider account." {
			t.Fatalf("PATCH share error = %q", got)
		}
	})
}

// seedAccount adds a connected account that lists one model, as superuser.
func (w *routeVisWorld) seedAccount(id, ref, owner, vis, model string) {
	w.t.Helper()
	teams := "{}"
	if vis == "team" {
		teams = "{" + visTeam + "}"
	}
	w.exec(`
		INSERT INTO gateway.provider_accounts
			(id, owner_user_id, name, adapter, credential_ref, plan_kind, house, provider, visibility, team_ids, status)
		VALUES ($1::uuid, $2::uuid, $3, 'fake', $3, 'metered', false, 'fake', $4, $5::uuid[], 'Connected')`,
		id, owner, ref, vis, teams)
	w.exec(`INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 1)`, id, model)
	w.exec(`INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1, decode('00', 'hex'), decode('000000000000000000000000', 'hex'), 'k', decode('00', 'hex'), decode('000000000000000000000000', 'hex'))`, ref)
}

func TestRouteListHidesStepsOfAccountsTheReaderCannotSee(t *testing.T) {
	w := newRouteVisWorld(t)
	const (
		acctE     = "60000000-0000-7000-8000-000000000001"
		acctT     = "60000000-0000-7000-8000-000000000002"
		routeR    = "70000000-0000-7000-8000-000000000001"
		routeR2   = "70000000-0000-7000-8000-000000000002"
		linkE     = "71000000-0000-7000-8000-000000000001"
		linkT     = "71000000-0000-7000-8000-000000000002"
		linkOnlyT = "71000000-0000-7000-8000-000000000003"
	)
	// Scenario A: a team account T on visTeam (an admin may not create one for a
	// team they are not on, so it is seeded), and a route shared with everyone
	// that walks an everyone account E and then T.
	w.seedAccount(acctE, "ref_487_e", visAdmin, "everyone", "m-e")
	w.seedAccount(acctT, "ref_487_t", visAdmin, "team", "m-team")
	w.exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, visTeam, visMember)
	w.exec(`
		INSERT INTO gateway.routes (id, name, capability, decision, owner_user_id, visibility, team_ids)
		VALUES ($1::uuid, 'r-mixed', 'chat', '', $3::uuid, 'everyone', '{}'),
		       ($2::uuid, 'r-team-only', 'chat', '', $3::uuid, 'everyone', '{}')`, routeR, routeR2, visAdmin)
	w.exec(`
		INSERT INTO gateway.route_links (id, route_id, position, provider_account_id, model, weight, retry_budget, required_capabilities)
		VALUES ($1::uuid, $4::uuid, 1, $6::uuid, 'm-e', 1, 1, '{}'),
		       ($2::uuid, $4::uuid, 2, $7::uuid, 'm-team', 2, 3, '{tools}'),
		       ($3::uuid, $5::uuid, 1, $7::uuid, 'm-team', 1, 1, '{}')`,
		linkE, linkT, linkOnlyT, routeR, routeR2, acctE, acctT)

	stepE := app.ListedHop{Position: 1, Adapter: "fake", Model: "m-e", Weight: 1, Retry: 1, AccountID: acctE, LinkID: linkE}
	stepT := app.ListedHop{Position: 2, Adapter: "fake", Model: "m-team", Weight: 2, Retry: 3, AccountID: acctT, RequiredCapabilities: []string{"tools"}, LinkID: linkT}
	masked := app.ListedHop{Position: 2, Weight: 2, Retry: 3, LinkID: linkT, Unavailable: true}
	hopsOf := func(user, route string) ([]app.ListedHop, bool) {
		t.Helper()
		got, ok := w.listFor(user)[route]
		if !ok {
			t.Fatalf("%s does not see route %s", user, route)
		}
		return got.Hops, got.Usable
	}
	for _, c := range []struct {
		who  string
		user string
		want []app.ListedHop
	}{
		{"member on the team", visMember, []app.ListedHop{stepE, stepT}},
		{"member off the team", visStranger, []app.ListedHop{stepE, masked}},
		// An admin manages team accounts, so sees T without being on the team.
		{"admin off the team", visAdmin, []app.ListedHop{stepE, stepT}},
	} {
		hops, usable := hopsOf(c.user, routeR)
		if !reflect.DeepEqual(hops, c.want) {
			t.Errorf("%s: hops = %+v, want %+v", c.who, hops, c.want)
		}
		if !usable {
			t.Errorf("%s: r-mixed usable = false, want true (step 1)", c.who)
		}
	}
	if _, usable := hopsOf(visStranger, routeR2); usable {
		t.Error("member off the team: r-team-only usable = true, want false")
	}
	if _, usable := hopsOf(visMember, routeR2); !usable {
		t.Error("member on the team: r-team-only usable = false, want true")
	}

	// The raw body names neither T nor its model, and the masked step has no
	// account or capabilities key.
	code, raw := w.call(visStranger, http.MethodGet, "/api/gateway/routes", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, raw)
	}
	for _, secret := range []string{acctT, "m-team"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("list body for member off the team contains %q: %s", secret, raw)
		}
	}
	var rows []struct {
		ID   string                       `json:"id"`
		Hops []map[string]json.RawMessage `json:"hops"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID != routeR {
			continue
		}
		hop := r.Hops[1]
		for _, key := range []string{"account_id", "required_capabilities"} {
			if _, ok := hop[key]; ok {
				t.Errorf("masked step carries %q: %s", key, raw)
			}
		}
		if string(hop["link_id"]) != `"`+linkT+`"` || string(hop["unavailable"]) != "true" || string(hop["model"]) != `""` {
			t.Errorf("masked step = %v", hop)
		}
	}

	// Scenario B: an account shared with everyone, used on a member's private
	// route, then made private by its owner.
	code, raw = w.call(visOwner, http.MethodPost, "/api/providers", map[string]any{
		"provider":   "custom",
		"name":       "Owner Shared S",
		"adapter":    "openai_compat",
		"plan_kind":  "local",
		"base_url":   "http://127.0.0.1:11434",
		"models":     []string{"m-s"},
		"visibility": "everyone",
	})
	if code != http.StatusCreated {
		t.Fatalf("create account S = %d %s", code, raw)
	}
	acctS := decode[struct {
		ID string `json:"id"`
	}](t, raw).ID
	code, raw = w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name":       "p-hidden",
		"capability": "chat",
		"hops":       []map[string]any{{"account_id": acctS, "model": "m-s"}},
	})
	if code != http.StatusCreated {
		t.Fatalf("create route P = %d %s", code, raw)
	}
	routeP := decode[app.ListedRoute](t, raw)
	if code, raw := w.call(visOwner, http.MethodPut, "/api/providers/"+acctS, map[string]any{"visibility": "private"}); code != http.StatusOK {
		t.Fatalf("make S private = %d %s", code, raw)
	}
	var linkS string
	if err := w.owner.QueryRow(context.Background(), `SELECT id::text FROM gateway.route_links WHERE route_id = $1::uuid`, routeP.ID).Scan(&linkS); err != nil {
		t.Fatal(err)
	}
	hops, _ := hopsOf(visMember, routeP.ID)
	if want := []app.ListedHop{{Position: 1, Weight: 1, Retry: 1, LinkID: linkS, Unavailable: true}}; !reflect.DeepEqual(hops, want) {
		t.Errorf("P hops for its owner = %+v, want %+v", hops, want)
	}
	code, raw = w.call(visMember, http.MethodGet, "/api/gateway/routes", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, raw)
	}
	for _, secret := range []string{acctS, `"m-s"`} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("list body for P's owner contains %s: %s", secret, raw)
		}
	}
}

// hiddenRoute is scenario B: visOwner shares an account with everyone that
// lists models, visMember makes a private route walking them in order (weight
// 2, retry 3, needs tools), then visOwner makes the account private. It
// returns the account, the route and its link ids in position order.
func (w *routeVisWorld) hiddenRoute(name string, models ...string) (acct, route string, links []string) {
	w.t.Helper()
	code, raw := w.call(visOwner, http.MethodPost, "/api/providers", map[string]any{
		"provider":   "custom",
		"name":       "Shared for " + name,
		"adapter":    "openai_compat",
		"plan_kind":  "local",
		"base_url":   "http://127.0.0.1:11434",
		"models":     models,
		"visibility": "everyone",
	})
	if code != http.StatusCreated {
		w.t.Fatalf("create account = %d %s", code, raw)
	}
	acct = decode[struct {
		ID string `json:"id"`
	}](w.t, raw).ID
	hops := []map[string]any{}
	for _, m := range models {
		hops = append(hops, map[string]any{"account_id": acct, "model": m, "weight": 2, "retry": 3, "required_capabilities": []string{"tools"}})
	}
	code, raw = w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name": name, "capability": "chat", "hops": hops,
	})
	if code != http.StatusCreated {
		w.t.Fatalf("create route = %d %s", code, raw)
	}
	route = decode[app.ListedRoute](w.t, raw).ID
	if code, raw := w.call(visOwner, http.MethodPut, "/api/providers/"+acct, map[string]any{"visibility": "private"}); code != http.StatusOK {
		w.t.Fatalf("make account private = %d %s", code, raw)
	}
	for _, row := range w.linkRows(route) {
		links = append(links, strings.SplitN(row, "|", 2)[0])
	}
	return acct, route, links
}

// linkRows reads a route's links as superuser, one "id|position|account|model|
// weight|retry|capabilities" line each, in position order.
func (w *routeVisWorld) linkRows(route string) []string {
	w.t.Helper()
	rows, err := w.owner.Query(context.Background(), `
		SELECT concat_ws('|', id, position, provider_account_id, model, weight, retry_budget, required_capabilities::text)
		FROM gateway.route_links WHERE route_id = $1::uuid ORDER BY position`, route)
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *routeVisWorld) patchHops(user, route string, hops ...map[string]any) (int, []byte) {
	w.t.Helper()
	return w.call(user, http.MethodPatch, "/api/gateway/routes/"+route, map[string]any{"hops": hops})
}

const acct487V = "60000000-0000-7000-8000-0000000000a1"

// keepHiddenStep is test 2's edit: visMember keeps the hidden step of their
// route at position 2 and puts a step on their own account at 1.
func keepHiddenStep(t *testing.T) (w *routeVisWorld, acctS, routeP, linkS string, raw []byte) {
	t.Helper()
	w = newRouteVisWorld(t)
	w.seedAccount(acct487V, "ref_487_v", visMember, "private", "m-v")
	acctS, routeP, links := w.hiddenRoute("p-keep", "m-s")
	linkS = links[0]
	code, raw := w.patchHops(visMember, routeP,
		map[string]any{"link_id": linkS, "position": 2},
		map[string]any{"account_id": acct487V, "model": "m-v", "position": 1})
	if code != http.StatusOK {
		t.Fatalf("PATCH keeping the hidden step = %d %s, want 200", code, raw)
	}
	return w, acctS, routeP, linkS, raw
}

func TestRoutePatchKeepsHiddenStepsByLinkID(t *testing.T) {
	w, acctS, routeP, linkS, raw := keepHiddenStep(t)
	rows := w.linkRows(routeP)
	if len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	if want := linkS + "|2|" + acctS + "|m-s|2|3|{tools}"; rows[1] != want {
		t.Errorf("kept row = %q, want %q", rows[1], want)
	}
	if _, rest, _ := strings.Cut(rows[0], "|"); rest != "1|"+acct487V+"|m-v|1|1|{}" {
		t.Errorf("new row = %q", rows[0])
	}
	// The answer masks the kept step as the list does.
	if bytes.Contains(raw, []byte(acctS)) || bytes.Contains(raw, []byte(`"m-s"`)) {
		t.Errorf("PATCH body names the hidden step: %s", raw)
	}
	got := decode[app.ListedRoute](t, raw)
	if want := (app.ListedHop{Position: 2, Weight: 2, Retry: 3, LinkID: linkS, Unavailable: true}); len(got.Hops) != 2 || !reflect.DeepEqual(got.Hops[1], want) {
		t.Errorf("PATCH hops = %+v, want step 2 %+v", got.Hops, want)
	}
}

func TestRouteAuditNeverRecordsHiddenStep(t *testing.T) {
	w, acctS, routeP, _, _ := keepHiddenStep(t)
	var events []string
	rows, err := w.owner.Query(context.Background(), `
		SELECT p::text FROM audit.pending AS p WHERE target_id = $1 AND action = $2`, routeP, string(audit.RouteUpdate))
	if err != nil {
		t.Fatal(err)
	}
	if events, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !strings.Contains(events[0], "hops") {
		t.Fatalf("route.update events = %v, want one naming hops", events)
	}
	for _, secret := range []string{acctS, "m-s"} {
		if strings.Contains(events[0], secret) {
			t.Errorf("audit row names %q: %s", secret, events[0])
		}
	}
}

func TestRoutePatchKeepsTwoHiddenSteps(t *testing.T) {
	w := newRouteVisWorld(t)
	_, routeP, links := w.hiddenRoute("p-two", "m-s1", "m-s2")
	before := w.linkRows(routeP)
	code, raw := w.patchHops(visMember, routeP,
		map[string]any{"link_id": links[0], "position": 1},
		map[string]any{"link_id": links[1], "position": 2})
	if code != http.StatusOK {
		t.Fatalf("PATCH keeping two hidden steps = %d %s, want 200", code, raw)
	}
	if after := w.linkRows(routeP); !reflect.DeepEqual(after, before) {
		t.Fatalf("rows = %v, want %v", after, before)
	}
}

func TestRoutePatchKeepingStepsIsRetrySafe(t *testing.T) {
	w := newRouteVisWorld(t)
	_, routeP, links := w.hiddenRoute("p-retry", "m-s1", "m-s2")
	before := w.linkRows(routeP)
	// Swap the two steps, twice: the second send finds the first's rows.
	want := []string{
		strings.Replace(before[1], "|2|", "|1|", 1),
		strings.Replace(before[0], "|1|", "|2|", 1),
	}
	for i := range 2 {
		code, raw := w.patchHops(visMember, routeP,
			map[string]any{"link_id": links[0], "position": 2},
			map[string]any{"link_id": links[1], "position": 1})
		if code != http.StatusOK {
			t.Fatalf("send %d = %d %s, want 200", i+1, code, raw)
		}
		if got := w.linkRows(routeP); !reflect.DeepEqual(got, want) {
			t.Fatalf("send %d rows = %v, want %v", i+1, got, want)
		}
	}
}

func TestRoutePatchRefusesForeignOrBadLinkIDs(t *testing.T) {
	w := newRouteVisWorld(t)
	_, routeP, links := w.hiddenRoute("p-refuse", "m-s")
	linkS := links[0]
	otherLink := func(route string) string {
		t.Helper()
		var id string
		if err := w.owner.QueryRow(context.Background(), `SELECT id::text FROM gateway.route_links WHERE route_id = $1::uuid`, route).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// The member sees their own other route; the stranger's private route is
	// out of their row security.
	visible, unseen := otherLink(w.own["member"]), otherLink(w.shared["private"])
	if n, err := w.tryAs(visMember, "", `SELECT 1 FROM gateway.route_links WHERE id = $1::uuid`, unseen); err != nil || n != 0 {
		t.Fatalf("member sees the stranger's link: %d, %v", n, err)
	}
	before := w.linkRows(routeP)
	refused := func(name, want string, hops ...map[string]any) []byte {
		t.Helper()
		code, raw := w.patchHops(visMember, routeP, hops...)
		if code != http.StatusUnprocessableEntity || message(t, raw) != want {
			t.Errorf("%s = %d %s, want 422 %q", name, code, raw, want)
		}
		if after := w.linkRows(routeP); !reflect.DeepEqual(after, before) {
			t.Errorf("%s changed rows to %v, want %v", name, after, before)
		}
		return raw
	}
	var bodies [][]byte
	for _, c := range []struct {
		name string
		hops []map[string]any
	}{
		{"a link of another route", []map[string]any{{"link_id": visible, "position": 1}}},
		{"a link the member cannot see", []map[string]any{{"link_id": unseen, "position": 1}}},
		{"a random uuid", []map[string]any{{"link_id": "71000000-0000-7000-8000-0000000000ff", "position": 1}}},
		{"not a uuid", []map[string]any{{"link_id": "not-a-uuid", "position": 1}}},
		{"the same link twice", []map[string]any{{"link_id": linkS, "position": 1}, {"link_id": linkS, "position": 2}}},
	} {
		bodies = append(bodies, refused(c.name, "Choose steps from this route.", c.hops...))
	}
	for i, b := range bodies {
		if !bytes.Equal(b, bodies[0]) {
			t.Errorf("refusal %d body %s differs from %s", i, b, bodies[0])
		}
	}
	for _, extra := range []map[string]any{
		{"model": "x"},
		{"model": ""},
		{"account_id": nil},
		{"weight": 0},
		{"required_capabilities": []string{}},
	} {
		hop := map[string]any{"link_id": linkS, "position": 1}
		for k, v := range extra {
			hop[k] = v
		}
		raw, _ := json.Marshal(extra)
		refused("kept step with "+string(raw), "A kept step takes only its position.", hop)
	}
	// A null link_id is not a new step, even with an account the member can use.
	const usable = "60000000-0000-7000-8000-0000000000d1"
	w.seedAccount(usable, "ref_487_n", visOwner, "everyone", "m-n")
	refused("a null link_id", "Choose steps from this route.",
		map[string]any{"link_id": nil, "account_id": usable, "model": "m-n"})
}

func TestRouteCreateRefusesLinkIDs(t *testing.T) {
	w := newRouteVisWorld(t)
	const acct = "60000000-0000-7000-8000-0000000000d2"
	w.seedAccount(acct, "ref_487_c", visOwner, "everyone", "m-c")
	for _, c := range []struct {
		name string
		hop  map[string]any
	}{
		{"new-with-link", map[string]any{"link_id": "71000000-0000-7000-8000-0000000000ff", "position": 1}},
		{"new-with-empty-link", map[string]any{"link_id": "", "account_id": acct, "model": "m-c"}},
		{"new-with-null-link", map[string]any{"link_id": nil, "account_id": acct, "model": "m-c"}},
	} {
		code, raw := w.call(visMember, http.MethodPost, "/api/gateway/routes", map[string]any{
			"name":       c.name,
			"capability": "chat",
			"hops":       []map[string]any{c.hop},
		})
		if code != http.StatusUnprocessableEntity || message(t, raw) != "A new route has no steps to keep." {
			t.Errorf("POST %s = %d %s", c.name, code, raw)
		}
		var n int
		if err := w.owner.QueryRow(context.Background(), `SELECT count(*) FROM gateway.routes WHERE name = $1`, c.name).Scan(&n); err != nil || n != 0 {
			t.Errorf("routes named %s = %d, %v", c.name, n, err)
		}
	}
}

// sharedRouteOnPrivateAccount is an admin's route shared with everyone whose
// one step is on an account that went private behind the API's back (the API
// refuses that while a shared route uses it).
func sharedRouteOnPrivateAccount(t *testing.T) (w *routeVisWorld, route, link string) {
	t.Helper()
	w = newRouteVisWorld(t)
	const acct = "60000000-0000-7000-8000-0000000000b1"
	w.seedAccount(acct, "ref_487_x", visOwner, "everyone", "m-x")
	code, raw := w.call(visAdmin, http.MethodPost, "/api/gateway/routes", map[string]any{
		"name": "shared-keep", "capability": "chat", "visibility": "everyone",
		"hops": []map[string]any{{"account_id": acct, "model": "m-x"}},
	})
	if code != http.StatusCreated {
		t.Fatalf("create shared route = %d %s", code, raw)
	}
	route = decode[app.ListedRoute](t, raw).ID
	w.exec(`UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, acct)
	link = strings.SplitN(w.linkRows(route)[0], "|", 2)[0]
	return w, route, link
}

func TestSharedRoutePatchStillRefusesPrivateKeptStep(t *testing.T) {
	w, route, link := sharedRouteOnPrivateAccount(t)
	code, raw := w.patchHops(visAdmin, route, map[string]any{"link_id": link, "position": 1})
	if code != http.StatusUnprocessableEntity || message(t, raw) != "A shared route cannot use a private provider account." {
		t.Fatalf("PATCH keeping a private step on a shared route = %d %s", code, raw)
	}
}

func TestRoutePatchRefusalRollsBack(t *testing.T) {
	w, route, link := sharedRouteOnPrivateAccount(t)
	state := func() string {
		t.Helper()
		var s string
		if err := w.owner.QueryRow(context.Background(), `SELECT concat_ws('|', name, visibility, team_ids::text) FROM gateway.routes WHERE id = $1::uuid`, route).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before, beforeLinks := state(), w.linkRows(route)
	code, raw := w.call(visAdmin, http.MethodPatch, "/api/gateway/routes/"+route, map[string]any{
		"name": "shared-keep-renamed",
		"hops": []map[string]any{{"link_id": link, "position": 2}},
	})
	if code != http.StatusUnprocessableEntity || message(t, raw) != "A shared route cannot use a private provider account." {
		t.Fatalf("PATCH = %d %s", code, raw)
	}
	if got := state(); got != before {
		t.Errorf("route = %q, want %q", got, before)
	}
	if got := w.linkRows(route); !reflect.DeepEqual(got, beforeLinks) {
		t.Errorf("links = %v, want %v", got, beforeLinks)
	}
}

func TestRoutePatchesOfOneRouteSerialize(t *testing.T) {
	w := newRouteVisWorld(t)
	_, routeP, links := w.hiddenRoute("p-lock", "m-s1", "m-s2")
	ctx := context.Background()
	tx, err := w.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM gateway.routes WHERE id = $1::uuid FOR UPDATE`, routeP); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM gateway.route_links WHERE id = $1::uuid`, links[1]); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		code int
		raw  []byte
	}
	done := make(chan answer, 1)
	body, err := json.Marshal(map[string]any{"hops": []map[string]any{
		{"link_id": links[0], "position": 1},
		{"link_id": links[1], "position": 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		req := httptest.NewRequest(http.MethodPatch, "/api/gateway/routes/"+routeP, bytes.NewReader(body))
		req.Header.Set("X-Test-User", visMember)
		rec := httptest.NewRecorder()
		w.handler.ServeHTTP(rec, req)
		done <- answer{rec.Code, rec.Body.Bytes()}
	}()
	select {
	case got := <-done:
		t.Fatalf("PATCH returned while the route was locked: %d %s", got.code, got.raw)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.code != http.StatusUnprocessableEntity || message(t, got.raw) != "Choose steps from this route." {
		t.Fatalf("PATCH after the lock = %d %s, want 422", got.code, got.raw)
	}
	if rows := w.linkRows(routeP); len(rows) != 1 || !strings.HasPrefix(rows[0], links[0]+"|1|") {
		t.Fatalf("rows = %v, want only %s at 1", rows, links[0])
	}
}

// streamByKey answers every stream call, except one on the failing key.
type streamByKey struct {
	fail string
	mu   sync.Mutex
	keys []string
}

func (s *streamByKey) ChatStream(_ context.Context, attempt app.Attempt, _ domain.Request, emit func(string) error) (domain.Usage, domain.FailureClass, error) {
	s.mu.Lock()
	s.keys = append(s.keys, attempt.Secret+"/"+attempt.Model)
	s.mu.Unlock()
	if attempt.Secret == s.fail {
		return domain.Usage{}, domain.ClassTransient, errors.New("boom")
	}
	if err := emit("ok"); err != nil {
		return domain.Usage{}, domain.ClassCanceled, err
	}
	return domain.Usage{Arrived: true, Input: 1, Output: 1}, domain.ClassOK, nil
}

func TestDispatchStillWalksEveryStepAfterMasking(t *testing.T) {
	w := newRouteVisWorld(t)
	const (
		acctE = "60000000-0000-7000-8000-0000000000c1"
		acctT = "60000000-0000-7000-8000-0000000000c2"
		route = "70000000-0000-7000-8000-0000000000c1"
	)
	w.seedAccount(acctE, "ref_487_de", visAdmin, "everyone", "m-e")
	w.seedAccount(acctT, "ref_487_dt", visAdmin, "team", "m-team")
	w.exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, visTeam, visMember)
	w.exec(`
		INSERT INTO gateway.routes (id, name, capability, decision, owner_user_id, visibility, team_ids)
		VALUES ($1::uuid, 'r-dispatch', 'chat', '', $2::uuid, 'everyone', '{}')`, route, visAdmin)
	w.exec(`
		INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, weight, retry_budget)
		VALUES ($1::uuid, 1, $2::uuid, 'm-e', 1, 0), ($1::uuid, 2, $3::uuid, 'm-team', 1, 0)`, route, acctE, acctT)
	// The member off the team sees step 2 masked, as the list shows it.
	if hops := w.listFor(visStranger)[route].Hops; len(hops) != 2 || !hops[1].Unavailable {
		t.Fatalf("off-team hops = %+v", hops)
	}

	store := postgres.Store{Pool: pgtest.Login(t, w.owner, "upmo_gateway")}
	rec := &streamByKey{fail: "key-e"}
	dispatch := app.Dispatch{
		Routes:  store,
		Teams:   store,
		Secrets: staticSecrets{"ref_487_de": "key-e", "ref_487_dt": "key-t"},
		Stream:  map[string]app.StreamChatter{"fake": rec},
	}
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Text: "hi"}}}
	call := func(user string) (*collectSink, error) {
		rec.keys = nil
		sink := &collectSink{}
		err := dispatch.ChatStreamCall(context.Background(), "r-dispatch", "", domain.Principal{User: user, Source: domain.SourceChat}, in, 0, sink)
		return sink, err
	}

	sink, err := call(visMember)
	if err != nil || sink.done == nil || sink.text.String() != "ok" {
		t.Fatalf("member on the team: err %v, done %+v, fail %+v", err, sink.done, sink.fail)
	}
	// A team account comes before an everyone account for its members
	// (LinksForUser), so T answers first; the masked list changes nothing.
	if want := []string{"key-t/m-team"}; !reflect.DeepEqual(rec.keys, want) {
		t.Fatalf("member on the team tried %v, want %v", rec.keys, want)
	}

	sink, err = call(visStranger)
	if err == nil && sink.fail == nil {
		t.Fatalf("member off the team: the call succeeded: %+v", sink.done)
	}
	if want := []string{"key-e/m-e"}; !reflect.DeepEqual(rec.keys, want) {
		t.Fatalf("member off the team tried %v, want %v", rec.keys, want)
	}
}
