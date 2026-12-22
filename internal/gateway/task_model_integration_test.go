//go:build integration

package gateway

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestResolveTaskModelPinsRoutesAndCatalog(t *testing.T) {
	r := newRig(t, masterKeys(t, 1))
	ctx := context.Background()
	_ = r.session(ada)
	_ = r.session(bob)

	addAccount := func(owner, name, visibility, model string) string {
		var id string
		if err := r.owner.QueryRow(ctx, `
			INSERT INTO gateway.provider_accounts (owner_user_id,visibility,team_ids,name,provider,adapter,credential_ref,plan_kind,house,status)
			VALUES (NULLIF($1,'')::uuid,$2,'{}'::uuid[],$3,'openai','fake',$4,'subscription',false,'Connected') RETURNING id::text`, owner, visibility, name, "task_model_"+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id,model,position) VALUES ($1::uuid,$2,1)`, id, model); err != nil {
			t.Fatal(err)
		}
		return id
	}
	addRoute := func(name, account, model string) string {
		var route string
		if err := r.owner.QueryRow(ctx, `INSERT INTO gateway.routes (name,capability,installed) VALUES ($1,'chat',true) RETURNING id::text`, name).Scan(&route); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.route_links (route_id,position,provider_account_id,model) VALUES ($1::uuid,1,$2::uuid,$3)`, route, account, model); err != nil {
			t.Fatal(err)
		}
		return route
	}

	pinAccount := addAccount(ada, "task_pin", "everyone", "pin_model")
	// An agent model with no route is the default mode with the agent's pin.
	if got, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "chat", Default: true, PinProvider: "openai", PinModel: "pin_model"}); err != nil || got.Route != "chat" || !got.DefaultRoute || got.PinProvider != "openai" || got.PinModel != "pin_model" {
		t.Fatalf("pinned route metadata=%+v err=%v", got, err)
	}
	foreign := addAccount(bob, "task_foreign", "private", "foreign_model")
	addRoute("task_private_filter", foreign, "foreign_model")
	if _, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "task_private_filter"}); !errors.Is(err, ErrTaskModelUnavailable) || !errors.Is(err, domain.ErrNoLink) {
		t.Fatalf("private link err = %v, want ErrTaskModelUnavailable + ErrNoLink", err)
	}
	if _, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "missing_route_name"}); !errors.Is(err, ErrTaskModelUnavailable) || !errors.Is(err, domain.ErrNoRoute) {
		t.Fatalf("missing route err = %v, want ErrTaskModelUnavailable + ErrNoRoute", err)
	}
	if _, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "chat", PinProvider: "openai", PinModel: "no_such_model"}); !errors.Is(err, ErrTaskModelUnavailable) {
		t.Fatalf("unavailable pin err = %v, want ErrTaskModelUnavailable", err)
	}
	if _, err := ResolveTaskModel(ctx, nil, ada, nil, "", TaskModelChoice{Route: "task_private_filter"}); err == nil || errors.Is(err, ErrTaskModelUnavailable) {
		t.Fatalf("nil pool err = %v, want untyped non-nil error", err)
	}
	catalog := addAccount(ada, "task_catalog", "everyone", "catalog_model")
	addRoute("task_catalog_route", catalog, "catalog_model")
	if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.prices(vendor,model,version,context_window) VALUES('openai','catalog_model','test',54321)`); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "task_catalog_route"})
	if err != nil || got.ContextWindow != 54321 || got.PinProvider != "" || got.PinModel != "" {
		t.Fatalf("non-pinned catalog metadata=%+v err=%v", got, err)
	}

	// No route named chat: the default mode is the first account of the
	// owner's implicit order (task_catalog before task_pin, by name).
	if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.prices(vendor,model,version,context_window) VALUES('openai','pin_model','test',22222)`); err != nil {
		t.Fatal(err)
	}
	const catalogWindow, pinWindow = 54321, 22222
	defaultMeta := TaskModelMeta{Route: "chat", DefaultRoute: true, PlanKind: "subscription", ContextWindow: catalogWindow}
	pinRoute := addRoute("task_saved_route", pinAccount, "pin_model")
	for _, tc := range []struct {
		name   string
		choice TaskModelChoice
		want   TaskModelMeta
	}{
		{"default with no route", TaskModelChoice{Route: "chat", Default: true}, defaultMeta},
		{"saved route", TaskModelChoice{Route: "chat", Default: true, Stored: true, RouteID: pinRoute},
			TaskModelMeta{Route: "chat", DefaultRoute: true, Stored: true, RouteID: pinRoute, PlanKind: "subscription", ContextWindow: pinWindow}},
		{"saved route gone", TaskModelChoice{Route: "chat", Default: true, Stored: true, RouteID: "018f3b2c-7a10-7c4a-8e11-0000000000ff"},
			TaskModelMeta{Route: "chat", DefaultRoute: true, Stored: true, RouteID: "018f3b2c-7a10-7c4a-8e11-0000000000ff", PlanKind: "subscription", ContextWindow: catalogWindow}},
		{"saved model", TaskModelChoice{Route: "chat", Default: true, Stored: true, PinAccount: pinAccount, PinModel: "pin_model"},
			TaskModelMeta{Route: "chat", DefaultRoute: true, Stored: true, PinAccount: pinAccount, PinModel: "pin_model", PlanKind: "subscription", ContextWindow: pinWindow}},
		{"saved model on another person's account", TaskModelChoice{Route: "chat", Default: true, Stored: true, PinAccount: foreign, PinModel: "foreign_model"},
			TaskModelMeta{Route: "chat", DefaultRoute: true, Stored: true, PinAccount: foreign, PinModel: "foreign_model", PlanKind: "subscription", ContextWindow: catalogWindow}},
	} {
		got, err := ResolveTaskModel(ctx, r.app, ada, nil, "", tc.choice)
		if err != nil {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
		got.EstimateRate = 0 // every account here is openai: one rate
		if got != tc.want {
			t.Fatalf("%s: meta = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if _, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "missing_agent_route"}); !errors.Is(err, ErrTaskModelUnavailable) {
		t.Fatalf("missing agent route err = %v, want ErrTaskModelUnavailable", err)
	}
}

// TestResolveTaskModelNarrowsTeamsToTheTaskTeam: the estimate sees the teams
// the turn's gateway call sees. The owner is on Alpha and Beta, and the Beta
// account sorts first, so a task on Alpha is priced from the Alpha account
// and a saved pin on the Beta account is not the first model. A task on a
// team the owner is not on reaches nothing.
func TestResolveTaskModelNarrowsTeamsToTheTaskTeam(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	migrateWithIdentity(t, pool)

	addUser := func(name, role string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			RETURNING id::text`, name+"@example.com", name, role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	_ = addUser("narrow-founder", "owner")
	owner := addUser("narrow-member", "member")
	addTeam := func(name string, join bool) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ($1) RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if join {
			if _, err := pool.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, id, owner); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	alpha, beta, outside := addTeam("Alpha", true), addTeam("Beta", true), addTeam("Gamma", false)

	// Both accounts are reachable only through their one team. "a_beta" sorts
	// before "b_alpha", so the Beta account leads the owner's implicit order.
	addAccount := func(name, team, plan, model string, window int) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.provider_accounts (owner_user_id,visibility,team_ids,name,provider,adapter,credential_ref,plan_kind,house,status)
			VALUES ($1::uuid,'team',ARRAY[$2]::uuid[],$3,'openai','fake',$4,$5,false,'Connected') RETURNING id::text`,
			owner, team, name, "narrow_"+name, plan).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gateway.provider_models (account_id,model,position) VALUES ($1::uuid,$2,1)`, id, model); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gateway.prices(vendor,model,version,context_window) VALUES('openai',$1,'test',$2)`, model, window); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const betaWindow, alphaWindow, alpha2Window = 61111, 62222, 63333
	betaAccount := addAccount("a_beta", beta, "metered", "beta_model", betaWindow)
	alphaAccount := addAccount("b_alpha", alpha, "subscription", "alpha_model", alphaWindow)
	// A second Alpha account; it sorts after b_alpha, so it never leads.
	alpha2Account := addAccount("c_alpha", alpha, "metered", "alpha2_model", alpha2Window)
	addRoute := func(name, account, model string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO gateway.routes (name,capability,installed) VALUES ($1,'chat',true) RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gateway.route_links (route_id,position,provider_account_id,model) VALUES ($1::uuid,1,$2::uuid,$3)`, id, account, model); err != nil {
			t.Fatal(err)
		}
		return id
	}
	alphaRoute := addRoute("alpha_route", alphaAccount, "alpha_model")
	addRoute("beta_route", betaAccount, "beta_model")
	app := pgtest.App(t, pool)

	both := []string{alpha, beta}
	savedPin := TaskModelChoice{Route: "chat", Default: true, Stored: true, PinAccount: betaAccount, PinModel: "beta_model"}
	type taskCase struct {
		name   string
		teamID string
		choice TaskModelChoice
		plan   string
		window int
	}
	routeOnAlpha := taskCase{"an installed route to the Alpha account on an Alpha task", alpha, TaskModelChoice{Route: "alpha_route"}, "subscription", alphaWindow}
	savedRoute := taskCase{"a saved route to the Alpha account, no task team", "", TaskModelChoice{Route: "chat", Default: true, Stored: true, RouteID: alphaRoute}, "subscription", alphaWindow}
	savedAlphaPin := taskCase{"a saved pin on the second Alpha account on an Alpha task", alpha, TaskModelChoice{Route: "chat", Default: true, Stored: true, PinAccount: alpha2Account, PinModel: "alpha2_model"}, "metered", alpha2Window}
	agentAlphaPin := taskCase{"an agent pin to the second Alpha model on an Alpha task", alpha, TaskModelChoice{Route: "chat", Default: true, PinProvider: "openai", PinModel: "alpha2_model"}, "metered", alpha2Window}
	implicitAlpha := taskCase{"a task on Alpha is priced from Alpha", alpha, TaskModelChoice{Route: "chat", Default: true}, "subscription", alphaWindow}
	check := func(p *pgxpool.Pool, tc taskCase) {
		t.Helper()
		got, err := ResolveTaskModel(ctx, p, owner, both, tc.teamID, tc.choice)
		if err != nil || got.PlanKind != tc.plan || got.ContextWindow != tc.window {
			t.Fatalf("%s: meta = %+v, err = %v, want plan %q window %d", tc.name, got, err, tc.plan, tc.window)
		}
	}
	for _, tc := range []taskCase{
		{"no task team takes the whole order", "", TaskModelChoice{Route: "chat", Default: true}, "metered", betaWindow},
		implicitAlpha,
		{"a saved pin on Beta serves a task with no team", "", savedPin, "metered", betaWindow},
		{"a saved pin on Beta is skipped by a task on Alpha", alpha, savedPin, "subscription", alphaWindow},
		routeOnAlpha,
		savedRoute,
		savedAlphaPin,
		agentAlphaPin,
		{"an agent pin to the Beta model is skipped by an Alpha task", alpha, TaskModelChoice{Route: "chat", Default: true, PinProvider: "openai", PinModel: "beta_model"}, "subscription", alphaWindow},
	} {
		check(app, tc)
	}
	if _, err := ResolveTaskModel(ctx, app, owner, both, outside, TaskModelChoice{Route: "chat", Default: true}); !errors.Is(err, ErrTaskModelUnavailable) {
		t.Fatalf("task on a team the owner is not on: err = %v, want ErrTaskModelUnavailable", err)
	}
	if _, err := ResolveTaskModel(ctx, app, owner, both, alpha, TaskModelChoice{Route: "beta_route"}); !errors.Is(err, ErrTaskModelUnavailable) || !errors.Is(err, domain.ErrNoLink) {
		t.Fatalf("an installed route to the Beta account on an Alpha task: err = %v, want ErrTaskModelUnavailable + ErrNoLink", err)
	}

	// The settings end with each call: one pooled connection, read after
	// every store path, holds no person and no teams.
	cfg := app.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	var pid int
	if err := one.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []taskCase{savedAlphaPin, agentAlphaPin, routeOnAlpha, savedRoute, implicitAlpha} {
		check(one, tc)
		var gotPid int
		var role, teams, user string
		if err := one.QueryRow(ctx, `SELECT pg_backend_pid(), current_user, COALESCE(current_setting('upmo.teams', true), ''), COALESCE(current_setting('upmo.user_id', true), '')`).Scan(&gotPid, &role, &teams, &user); err != nil {
			t.Fatal(err)
		}
		if gotPid != pid || role != "upmo_app" || teams != "" || user != "" {
			t.Fatalf("after %s: pid %d role %q teams %q user %q, want pid %d role upmo_app and no settings", tc.name, gotPid, role, teams, user, pid)
		}
	}
}

// TestResolveTaskModelSeesTheOwnersOwnRoutes: on upmo_app the estimate
// prices a person's own route that is not installed, by name and by id, and
// never another person's private route.
func TestResolveTaskModelSeesTheOwnersOwnRoutes(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	migrateWithIdentity(t, pool)
	app := pgtest.App(t, pool)

	addUser := func(name, role string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			RETURNING id::text`, name+"@example.com", name, role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	_ = addUser("route-founder", "owner")
	member := addUser("route-member", "member")
	other := addUser("route-other", "member")

	addAccount := func(name, plan, model string, window int) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.provider_accounts (owner_user_id,visibility,team_ids,name,provider,adapter,credential_ref,plan_kind,house,status)
			VALUES ($1::uuid,'everyone','{}'::uuid[],$2,'openai','fake',$3,$4,false,'Connected') RETURNING id::text`,
			member, name, "own_route_"+name, plan).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gateway.provider_models (account_id,model,position) VALUES ($1::uuid,$2,1)`, id, model); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gateway.prices(vendor,model,version,context_window) VALUES('openai',$1,'test',$2)`, model, window); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const defaultWindow, routeWindow = 65555, 64444
	addAccount("a_default", "subscription", "default_model", defaultWindow)
	routeAccount := addAccount("z_route", "metered", "route_model", routeWindow)
	addRoute := func(name, owner string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.routes (name, capability, owner_user_id, visibility, team_ids, installed)
			VALUES ($1, 'chat', $2::uuid, 'private', '{}'::uuid[], false)
			RETURNING id::text`, name, owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO gateway.route_links (route_id,position,provider_account_id,model) VALUES ($1::uuid,1,$2::uuid,'route_model')`, id, routeAccount); err != nil {
			t.Fatal(err)
		}
		return id
	}
	ownRoute := addRoute("own_route", member)
	otherRoute := addRoute("other_route", other)

	for _, tc := range []struct {
		name   string
		choice TaskModelChoice
		plan   string
		window int
	}{
		{"own non-installed route by name", TaskModelChoice{Route: "own_route"}, "metered", routeWindow},
		{"own non-installed route by id", TaskModelChoice{Route: "chat", Default: true, Stored: true, RouteID: ownRoute}, "metered", routeWindow},
		{"another person's private route by id is stale", TaskModelChoice{Route: "chat", Default: true, Stored: true, RouteID: otherRoute}, "subscription", defaultWindow},
	} {
		got, err := ResolveTaskModel(ctx, app, member, nil, "", tc.choice)
		if err != nil || got.PlanKind != tc.plan || got.ContextWindow != tc.window {
			t.Fatalf("%s: meta = %+v, err = %v, want plan %q window %d", tc.name, got, err, tc.plan, tc.window)
		}
	}
	for _, tc := range []struct{ name, user, route string }{
		{"another person's private route by name", member, "other_route"},
		{"a non-UUID person keeps the installed-only path", "not-a-uuid", "own_route"},
	} {
		if _, err := ResolveTaskModel(ctx, app, tc.user, nil, "", TaskModelChoice{Route: tc.route}); !errors.Is(err, ErrTaskModelUnavailable) || !errors.Is(err, domain.ErrNoRoute) {
			t.Fatalf("%s: err = %v, want ErrTaskModelUnavailable + ErrNoRoute", tc.name, err)
		}
	}
}

// TestResolveReviewerModelPicksADifferentModel: the reviewer takes a route
// named review, then another model on the worker's route (a different
// provider first), and falls back to the worker's own model.
func TestResolveReviewerModelPicksADifferentModel(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	migrateWithIdentity(t, pool)
	app := pgtest.App(t, pool)

	addUser := func(name, role string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			RETURNING id::text`, name+"@example.com", name, role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	_ = addUser("reviewer-founder", "owner")
	member := addUser("reviewer-member", "member")

	accounts := map[string]string{}
	for provider, models := range map[string][]string{
		"openai":    {"m_worker", "m_two", "m_review", "m_saved_two"},
		"anthropic": {"m_three", "m_review_two"},
	} {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.provider_accounts (owner_user_id,visibility,team_ids,name,provider,adapter,credential_ref,plan_kind,house,status)
			VALUES ($1::uuid,'everyone','{}'::uuid[],$2,$2,'fake',$3,'subscription',false,'Connected') RETURNING id::text`,
			member, provider, "reviewer_"+provider).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for i, model := range models {
			if _, err := pool.Exec(ctx, `INSERT INTO gateway.provider_models (account_id,model,position) VALUES ($1::uuid,$2,$3)`, id, model, i+1); err != nil {
				t.Fatal(err)
			}
		}
		accounts[provider] = id
	}
	// addRoute saves the member's private chat route; each link is provider/model.
	addRoute := func(name string, links ...[2]string) string {
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO gateway.routes (name, capability, owner_user_id, visibility, team_ids, installed)
			VALUES ($1, 'chat', $2::uuid, 'private', '{}'::uuid[], false)
			RETURNING id::text`, name, member).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for i, link := range links {
			if _, err := pool.Exec(ctx, `INSERT INTO gateway.route_links (route_id,position,provider_account_id,model) VALUES ($1::uuid,$2,$3::uuid,$4)`, id, i+1, accounts[link[0]], link[1]); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	// Each case has its own review route, or none.
	dropReview := func() {
		if _, err := pool.Exec(ctx, `DELETE FROM gateway.routes WHERE name = 'review'`); err != nil {
			t.Fatal(err)
		}
	}
	worker, two, three := [2]string{"openai", "m_worker"}, [2]string{"openai", "m_two"}, [2]string{"anthropic", "m_three"}
	resolve := func(choice TaskModelChoice) string {
		t.Helper()
		got, err := ResolveReviewerModel(ctx, app, member, nil, "", choice, "m_worker")
		if err != nil {
			t.Fatalf("%+v: err = %v", choice, err)
		}
		return fmt.Sprintf("%s|%s|%s|%v", got.Meta.Route, got.Meta.PinProvider, got.Meta.PinModel, got.SameModel)
	}

	addRoute("a_work", worker)
	addRoute("review", [2]string{"openai", "m_review"})
	if got := resolve(TaskModelChoice{Route: "a_work"}); got != "review|||false" {
		t.Fatalf("3.a review route = %q, want review|||false", got)
	}
	dropReview()

	addRoute("b_work", worker, two, three)
	if got := resolve(TaskModelChoice{Route: "b_work"}); got != "b_work|anthropic|m_three|false" {
		t.Fatalf("3.b another provider = %q, want b_work|anthropic|m_three|false", got)
	}

	addRoute("c_work", worker, two)
	if got := resolve(TaskModelChoice{Route: "c_work"}); got != "c_work|openai|m_two|false" {
		t.Fatalf("3.c another model = %q, want c_work|openai|m_two|false", got)
	}

	addRoute("d_work", worker)
	single := TaskModelChoice{Route: "d_work"}
	got, err := ResolveReviewerModel(ctx, app, member, nil, "", single, "m_worker")
	want, werr := ResolveTaskModel(ctx, app, member, nil, "", single)
	if err != nil || werr != nil || got.Meta != want || !got.SameModel {
		t.Fatalf("3.d one model = %+v err %v, want %+v err %v and SameModel", got, err, want, werr)
	}

	addRoute("review", worker, [2]string{"anthropic", "m_review_two"})
	if got := resolve(TaskModelChoice{Route: "a_work"}); got != "review|anthropic|m_review_two|false" {
		t.Fatalf("3.e(i) later review link = %q, want review|anthropic|m_review_two|false", got)
	}
	dropReview()
	addRoute("review", worker)
	if got := resolve(TaskModelChoice{Route: "c_work"}); got != "c_work|openai|m_two|false" {
		t.Fatalf("3.e(ii) review on the worker's model = %q, want c_work|openai|m_two|false", got)
	}
	dropReview()

	addRoute("chat", worker)
	saved := addRoute("h_saved", worker, [2]string{"openai", "m_saved_two"})
	if got := resolve(TaskModelChoice{Route: "chat", Default: true, Stored: true, RouteID: saved}); got != "chat|openai|m_saved_two|false" {
		t.Fatalf("3.h saved route = %q, want chat|openai|m_saved_two|false", got)
	}
}
