//go:build integration

package postgres_test

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

type seedHop struct{ account, model string }

func seedRoute(t *testing.T, owner *pgxpool.Pool, name, capability, visibility string, installed bool, hops ...seedHop) {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := owner.QueryRow(ctx, `
		INSERT INTO gateway.routes (owner_user_id, visibility, installed, name, capability)
		VALUES (CASE WHEN $3 THEN NULL ELSE $5::uuid END, $1, $3, $2, $4) RETURNING id::text`,
		visibility, name, installed, capability, wsPerson).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i, hop := range hops {
		if _, err := owner.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, $2, $3::uuid, $4, 0)`, id, i+1, hop.account, hop.model); err != nil {
			t.Fatal(err)
		}
	}
}

// embedSetting is the workspace setting and the count of embedding.update events.
func embedSetting(t *testing.T, owner *pgxpool.Pool) (setting string, events int) {
	t.Helper()
	if err := owner.QueryRow(context.Background(), `
		SELECT COALESCE(embed_account_id::text, '') || '/' || embed_model,
		       (SELECT count(*) FROM audit.pending WHERE action = 'embedding.update')
		FROM identity.workspace WHERE id`).Scan(&setting, &events); err != nil {
		t.Fatal(err)
	}
	return setting, events
}

func seedOnce(t *testing.T, owner *pgxpool.Pool, route string, want bool) {
	t.Helper()
	got, err := postgres.SeedEmbeddingModel(context.Background(), owner, route, gateway.EmbedAdapter)
	if err != nil || got != want {
		t.Fatalf("seed %q = %t %v, want %t", route, got, err, want)
	}
}

// UPM-338 6.a to 6.c and 6.e.
func TestSeedEmbeddingModel(t *testing.T) {
	const (
		wsOff     = "018f3b2c-7a10-7c4a-8e11-a00000000004"
		wsNoEmbed = "018f3b2c-7a10-7c4a-8e11-a00000000005"
	)
	exec := func(t *testing.T, owner *pgxpool.Pool, sql string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	usable := []seedHop{{wsHouse, "m1"}}

	t.Run("6.a takes the first usable house hop", func(t *testing.T) {
		owner := newWSWorld(t).owner
		exec(t, owner, `
			INSERT INTO gateway.provider_accounts (id, name, adapter, credential_ref, plan_kind, house, visibility, enabled)
			VALUES ($1::uuid, 'ws-off', 'fake', 'ws_off', 'local', true, 'everyone', false),
			       ($2::uuid, 'ws-no-embed', 'anthropic', 'ws_no_embed', 'metered', true, 'everyone', true)`, wsOff, wsNoEmbed)
		exec(t, owner, `UPDATE gateway.provider_models SET retired = true WHERE account_id = $1::uuid`, wsOther)
		seedRoute(t, owner, "r", "embed", "everyone", true,
			seedHop{wsShared, "m1"}, seedHop{wsOff, "m1"}, seedHop{wsOther, "m-other"}, seedHop{wsNoEmbed, "m1"}, seedHop{wsHouse, "m1"})
		seedOnce(t, owner, "r", true)
		if setting, events := embedSetting(t, owner); setting != wsHouse+"/m1" || events != 1 {
			t.Fatalf("setting = %s, events = %d, want %s/m1 and 1", setting, events, wsHouse)
		}
		var credential string
		if err := owner.QueryRow(context.Background(), `SELECT credential_type FROM audit.pending WHERE action = 'embedding.update'`).Scan(&credential); err != nil || credential != "service" {
			t.Fatalf("audit credential = %q %v, want service", credential, err)
		}
	})
	t.Run("6.b keeps a setting", func(t *testing.T) {
		owner := newWSWorld(t).owner
		seedRoute(t, owner, "r", "embed", "everyone", true, usable...)
		pgtest.SetEmbeddingModel(t, owner, wsOther, "m-other")
		seedOnce(t, owner, "r", false)
		if setting, events := embedSetting(t, owner); setting != wsOther+"/m-other" || events != 0 {
			t.Fatalf("setting = %s, events = %d, want %s/m-other and 0", setting, events, wsOther)
		}
	})
	t.Run("6.c waits for the route", func(t *testing.T) {
		owner := newWSWorld(t).owner
		seedOnce(t, owner, "r", false)
		seedRoute(t, owner, "r", "embed", "everyone", true, usable...)
		seedOnce(t, owner, "r", true)
		if setting, events := embedSetting(t, owner); setting != wsHouse+"/m1" || events != 1 {
			t.Fatalf("setting = %s, events = %d, want %s/m1 and 1", setting, events, wsHouse)
		}
	})
	t.Run("6.e skips a chat route and a private route", func(t *testing.T) {
		owner := newWSWorld(t).owner
		seedRoute(t, owner, "chatty", "chat", "everyone", true, usable...)
		seedRoute(t, owner, "mine", "embed", "private", false, usable...)
		seedOnce(t, owner, "chatty", false)
		seedOnce(t, owner, "mine", false)
		if setting, events := embedSetting(t, owner); setting != "/" || events != 0 {
			t.Fatalf("setting = %s, events = %d, want none and 0", setting, events)
		}
	})
}

// UPM-338 6.d: seeds that run together set once and audit once.
func TestSeedEmbeddingModelOnce(t *testing.T) {
	owner := newWSWorld(t).owner
	seedRoute(t, owner, "r", "embed", "everyone", true, seedHop{wsHouse, "m1"})
	const runs = 8
	changed := make([]bool, runs)
	errs := make([]error, runs)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range runs {
		wg.Go(func() {
			<-start
			changed[i], errs[i] = postgres.SeedEmbeddingModel(context.Background(), owner, "r", gateway.EmbedAdapter)
		})
	}
	close(start)
	wg.Wait()
	winners := 0
	for i := range runs {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if changed[i] {
			winners++
		}
	}
	if setting, events := embedSetting(t, owner); winners != 1 || events != 1 || setting != wsHouse+"/m1" {
		t.Fatalf("winners = %d, events = %d, setting = %s, want 1, 1, %s/m1", winners, events, setting, wsHouse)
	}
}
