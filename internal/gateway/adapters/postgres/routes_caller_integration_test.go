//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// TestRouteStoreFailsClosedOnBadTeams: a team id that is not a UUID fails
// setting the caller, and the lookup returns that error instead of reading
// without the settings.
func TestRouteStoreFailsClosedOnBadTeams(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	const user = "018f3b2c-7a10-7c4a-8e11-000000000489"
	bad := []string{"not-a-uuid"}

	a, ok, err := store.PinProvider(ctx, user, bad, "openai", "m1")
	if sqlState(err) != "22P02" || ok || a.ID != "" {
		t.Fatalf("PinProvider = %+v, %v, %v, want 22P02", a, ok, err)
	}
	a, ok, err = store.PinAccount(ctx, user, bad, "018f3b2c-7a10-7c4a-8e11-0000000000aa", "m1")
	if sqlState(err) != "22P02" || ok || a.ID != "" {
		t.Fatalf("PinAccount = %+v, %v, %v, want 22P02", a, ok, err)
	}
	accounts, err := store.ChatAccounts(ctx, user, bad)
	if sqlState(err) != "22P02" || accounts != nil {
		t.Fatalf("ChatAccounts = %+v, %v, want 22P02", accounts, err)
	}
	who := domain.Principal{User: user, TeamIDs: bad}
	if _, err := store.ByNameFor(ctx, "chat", who); sqlState(err) != "22P02" {
		t.Fatalf("ByNameFor err = %v, want 22P02", err)
	}
	if _, err := store.ByIDFor(ctx, "018f3b2c-7a10-7c4a-8e11-0000000000bb", who); sqlState(err) != "22P02" {
		t.Fatalf("ByIDFor err = %v, want 22P02", err)
	}
}
