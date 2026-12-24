//go:build integration

package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func runE2ECatalog(ctx context.Context, t *testing.T, r *rig) error {
	t.Helper()
	script, err := os.ReadFile("../../e2e/catalog.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.owner.Exec(ctx, string(script))
	return err
}

func e2eCatalogRig(t *testing.T) *rig {
	t.Helper()
	owner := pgtest.New(t)
	migrateWithIdentity(t, owner)
	return &rig{t: t, owner: owner}
}

// e2e/catalog.sql is what e2e/ensure-brain.sh runs before the worker starts.
func TestE2ECatalogPinStopsTheRefresh(t *testing.T) {
	ctx := context.Background()
	r := e2eCatalogRig(t)
	if err := SeedCatalog(ctx, r.owner); err != nil {
		t.Fatal(err)
	}
	if err := runE2ECatalog(ctx, t, r); err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(makeValidModelsDevJSON(200, 12, 1.0))
	}))
	t.Cleanup(srv.Close)

	err := RefreshCatalogIfDue(ctx, CatalogRefreshDeps{Owner: r.owner, URL: srv.URL, Client: srv.Client()})
	if got := hits.Load(); got != 0 {
		t.Fatalf("catalog server hits = %d, want 0", got)
	}
	if err != nil {
		t.Fatalf("RefreshCatalogIfDue: %v", err)
	}
	meta, found, err := postgres.GetCatalogMeta(ctx, r.owner)
	if err != nil || !found || meta.RefreshedAt != nil {
		t.Fatalf("meta = %+v found=%v err=%v, want refreshed_at NULL", meta, found, err)
	}
}

func TestE2ECatalogPinRefusesALiveCatalog(t *testing.T) {
	ctx := context.Background()

	t.Run("live catalog", func(t *testing.T) {
		r := e2eCatalogRig(t)
		if err := SeedCatalog(ctx, r.owner); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, `UPDATE gateway.catalog_meta SET refreshed_at = now() WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		err := runE2ECatalog(ctx, t, r)
		if err == nil || !strings.Contains(err.Error(), "e2e catalog: this stack already fetched the live catalog") {
			t.Fatalf("err = %v, want the live catalog refusal", err)
		}
	})

	t.Run("no row", func(t *testing.T) {
		r := e2eCatalogRig(t)
		err := runE2ECatalog(ctx, t, r)
		if err == nil || !strings.Contains(err.Error(), "e2e catalog: no catalog_meta row") {
			t.Fatalf("err = %v, want the missing row refusal", err)
		}
	})
}
