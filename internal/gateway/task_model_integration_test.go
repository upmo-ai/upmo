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
	addRoute := func(name, account, model string) {
		var route string
		if err := r.owner.QueryRow(ctx, `INSERT INTO gateway.routes (name,capability,installed) VALUES ($1,'chat',true) RETURNING id::text`, name).Scan(&route); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.route_links (route_id,position,provider_account_id,model) VALUES ($1::uuid,1,$2::uuid,$3)`, route, account, model); err != nil {
			t.Fatal(err)
		}
	}

	_ = addAccount(ada, "task_pin", "everyone", "pin_model")
	if got, err := ResolveTaskModel(ctx, r.app, ada, nil, "", TaskModelChoice{Route: "chat", PinProvider: "openai", PinModel: "pin_model"}); err != nil || got.Route != "chat" || got.PinProvider != "openai" || got.PinModel != "pin_model" {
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
}
