//go:build integration

package postgres_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/chat/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

var (
	savedRoute = domain.PersonalDefault{RouteID: "018f3b2c-7a10-7c4a-8e11-000000000021"}
	savedModel = domain.PersonalDefault{AccountID: "018f3b2c-7a10-7c4a-8e11-000000000011", ModelID: "own-1"}
)

func defaultsStore(t *testing.T) (*pgxpool.Pool, postgres.Store) {
	t.Helper()
	owner := up(t)
	seedChatUser(t, owner, ownerUser, "Owner", "owner", nil)
	seedChatUser(t, owner, otherUser, "Other", "member", nil)
	return owner, postgres.Store{Pool: pgtest.App(t, owner)}
}

// defaultEvents lists the chat default events as action and target id,
// oldest first.
func defaultEvents(t *testing.T, owner *pgxpool.Pool) []string {
	t.Helper()
	rows, err := owner.Query(context.Background(), `
		SELECT action || ' ' || target_type || '/' || target_id FROM audit.pending
		WHERE action LIKE 'chat.default%' ORDER BY occurred_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func readDefault(t *testing.T, store postgres.Store, user string) *domain.PersonalDefault {
	t.Helper()
	access := ownerAccess
	if user == otherUser {
		access = otherAccess
	}
	got, _, err := store.PersonalDefaults(context.Background(), access)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestChatDefaultStoreKeepsOneChoicePerPerson: each person reads only their
// own choice, a save replaces it whole, and only a change records an event:
// the same save again and a clear with nothing saved record none.
func TestChatDefaultStoreKeepsOneChoicePerPerson(t *testing.T) {
	owner, store := defaultsStore(t)
	ctx := context.Background()
	if got := readDefault(t, store, ownerUser); got != nil {
		t.Fatalf("nothing saved reads %+v", got)
	}
	for _, step := range []func() error{
		func() error { return store.SetChatDefault(ctx, ownerAccess, "chat", savedRoute) },
		func() error { return store.SetChatDefault(ctx, ownerAccess, "chat", savedRoute) },
		func() error { return store.SetChatDefault(ctx, otherAccess, "chat", savedModel) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if got := readDefault(t, store, ownerUser); got == nil || *got != savedRoute {
		t.Fatalf("owner reads %+v, want %+v", got, savedRoute)
	}
	if got := readDefault(t, store, otherUser); got == nil || *got != savedModel {
		t.Fatalf("other reads %+v, want %+v", got, savedModel)
	}
	if err := store.SetChatDefault(ctx, ownerAccess, "chat", savedModel); err != nil {
		t.Fatal(err)
	}
	var routeID *string
	if err := owner.QueryRow(ctx, `SELECT route_id::text FROM chat.defaults WHERE user_id = $1::uuid`, ownerUser).Scan(&routeID); err != nil || routeID != nil {
		t.Fatalf("route id after the model replaced it = %v, %v", routeID, err)
	}
	if err := store.ClearChatDefault(ctx, ownerAccess, "chat"); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearChatDefault(ctx, ownerAccess, "chat"); err != nil {
		t.Fatal(err)
	}
	if got := readDefault(t, store, ownerUser); got != nil {
		t.Fatalf("owner after the clear reads %+v", got)
	}
	if got := readDefault(t, store, otherUser); got == nil || *got != savedModel {
		t.Fatalf("other after the owner's clear reads %+v", got)
	}
	want := []string{
		"chat.default_set chat_default/" + ownerUser,
		"chat.default_set chat_default/" + otherUser,
		"chat.default_set chat_default/" + ownerUser,
		"chat.default_clear chat_default/" + ownerUser,
	}
	if got := defaultEvents(t, owner); !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// TestChatDefaultStoreSerializesRaces: eight identical saves at once leave
// one row and one event; a save and a clear at once end in the state of
// whichever committed last.
func TestChatDefaultStoreSerializesRaces(t *testing.T) {
	owner, store := defaultsStore(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = store.SetChatDefault(ctx, ownerAccess, "chat", savedRoute)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var rows int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM chat.defaults`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows = %d, %v", rows, err)
	}
	if got := defaultEvents(t, owner); !slices.Equal(got, []string{"chat.default_set chat_default/" + ownerUser}) {
		t.Fatalf("events of identical saves = %q", got)
	}

	var setErr, clearErr error
	wg.Add(2)
	go func() { defer wg.Done(); setErr = store.SetChatDefault(ctx, ownerAccess, "chat", savedModel) }()
	go func() { defer wg.Done(); clearErr = store.ClearChatDefault(ctx, ownerAccess, "chat") }()
	wg.Wait()
	if setErr != nil || clearErr != nil {
		t.Fatalf("save = %v, clear = %v", setErr, clearErr)
	}
	events := defaultEvents(t, owner)[1:]
	got := readDefault(t, store, ownerUser)
	switch {
	case slices.Equal(events, []string{"chat.default_set chat_default/" + ownerUser, "chat.default_clear chat_default/" + ownerUser}) && got == nil:
	case slices.Equal(events, []string{"chat.default_clear chat_default/" + ownerUser, "chat.default_set chat_default/" + ownerUser}) && got != nil && *got == savedModel:
	default:
		t.Fatalf("save and clear left %+v with events %q", got, events)
	}
}
