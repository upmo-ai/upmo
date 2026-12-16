//go:build integration

package gateway

import (
	"context"
	"errors"
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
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
