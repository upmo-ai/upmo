//go:build integration

package gateway

import (
	"context"
	"errors"
	"testing"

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
	const betaWindow, alphaWindow = 61111, 62222
	betaAccount := addAccount("a_beta", beta, "metered", "beta_model", betaWindow)
	addAccount("b_alpha", alpha, "subscription", "alpha_model", alphaWindow)

	both := []string{alpha, beta}
	savedPin := TaskModelChoice{Route: "chat", Default: true, Stored: true, PinAccount: betaAccount, PinModel: "beta_model"}
	for _, tc := range []struct {
		name   string
		teamID string
		choice TaskModelChoice
		plan   string
		window int
	}{
		{"no task team takes the whole order", "", TaskModelChoice{Route: "chat", Default: true}, "metered", betaWindow},
		{"a task on Alpha is priced from Alpha", alpha, TaskModelChoice{Route: "chat", Default: true}, "subscription", alphaWindow},
		{"a saved pin on Beta serves a task with no team", "", savedPin, "metered", betaWindow},
		{"a saved pin on Beta is skipped by a task on Alpha", alpha, savedPin, "subscription", alphaWindow},
	} {
		got, err := ResolveTaskModel(ctx, pool, owner, both, tc.teamID, tc.choice)
		if err != nil || got.PlanKind != tc.plan || got.ContextWindow != tc.window {
			t.Fatalf("%s: meta = %+v, err = %v, want plan %q window %d", tc.name, got, err, tc.plan, tc.window)
		}
	}
	if _, err := ResolveTaskModel(ctx, pool, owner, both, outside, TaskModelChoice{Route: "chat", Default: true}); !errors.Is(err, ErrTaskModelUnavailable) {
		t.Fatalf("task on a team the owner is not on: err = %v, want ErrTaskModelUnavailable", err)
	}
}
