//go:build integration

package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// asAppUser runs fn in one upmo_app transaction with the settings of user:
// allow, and the chat ids it may view and edit as a share.
func asAppUser(t *testing.T, pool *pgxpool.Pool, user, allow, shared string, fn func(tx pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', '{}', true),
		       set_config('upmo.shared_view', $3, true),
		       set_config('upmo.shared_edit', $3, true)`, user, allow, shared); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func seedHold(t *testing.T, owner *pgxpool.Pool, chatID, state string) string {
	t.Helper()
	var id string
	if err := owner.QueryRow(context.Background(), `
		INSERT INTO chat.holds (chat_id, user_id, reason, action, preview, state, decided_at, hold_turn_seq, calls)
		VALUES ($1::uuid, $2::uuid, 'ask', 'start a task that runs on its own (budget 2.00 USD)', 'preview', $3,
		        CASE WHEN $3 = 'pending' THEN NULL ELSE now() END, 1, ARRAY['{}'::jsonb])
		RETURNING id::text`, chatID, ownerUser, state).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestHoldDecidedOnceAppRole(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := quietStore(t, owner)
	opened, err := app.Open(ctx, store, ownerAccess)
	if err != nil {
		t.Fatal(err)
	}
	holdID := seedHold(t, owner, opened.ID, "approved")
	pool := pgtest.App(t, owner)
	err = asAppUser(t, pool, ownerUser, ownerAccess.Allow, "{}", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE chat.holds SET state = 'denied', decided_at = now() WHERE id = $1::uuid`, holdID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "chat: hold") {
		t.Fatalf("second decision as upmo_app = %v, want an error containing %q", err, "chat: hold")
	}
	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM chat.holds WHERE id = $1::uuid`, holdID).Scan(&state); err != nil || state != "approved" {
		t.Fatalf("hold state = %q: %v, want approved", state, err)
	}
}

func TestHoldRowsAuthorOnlyAppRole(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := quietStore(t, owner)
	opened, err := app.Open(ctx, store, ownerAccess)
	if err != nil {
		t.Fatal(err)
	}
	holdID := seedHold(t, owner, opened.ID, "pending")
	pool := pgtest.App(t, owner)
	shared := "{" + opened.ID + "}"
	count := func(user, sharedIDs string) int {
		t.Helper()
		var n int
		if err := asAppUser(t, pool, user, "chat:view,chat:edit", sharedIDs, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM chat.holds WHERE id = $1::uuid`, holdID).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(otherUser, shared); got != 0 {
		t.Fatalf("shared member sees %d holds, want 0", got)
	}
	var affected int64
	if err := asAppUser(t, pool, otherUser, "chat:view,chat:edit", shared, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE chat.holds SET state = 'approved', decided_at = now() WHERE id = $1::uuid`, holdID)
		affected = tag.RowsAffected()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if affected != 0 {
		t.Fatalf("shared member update affected %d rows, want 0", affected)
	}
	if got := count(ownerUser, "{}"); got != 1 {
		t.Fatalf("author sees %d holds, want 1", got)
	}
	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM chat.holds WHERE id = $1::uuid`, holdID).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("hold state = %q: %v, want pending", state, err)
	}
}
