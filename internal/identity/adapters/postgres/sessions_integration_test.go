//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/identity/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestSessions(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	pool := pgtest.App(t, owner)
	ada := user(t, ctx, owner, "ada@example.com")
	lee := user(t, ctx, owner, "lee@example.com")
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	svc := identity.Sessions(pool, domain.IdleTimeout, domain.MaxAge)
	svc.Now = func() time.Time { return now }
	// The worker starts sessions, on the owner pool.
	minted := svc
	minted.Store = postgres.Sessions{Pool: owner}

	adaText, adaSession, err := minted.Start(ctx, ada, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	leeText, _, err := minted.Start(ctx, lee, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	var hash []byte
	// token_hash is revoked from upmo_app, so the probe reads it as owner.
	if err := owner.QueryRow(ctx, `SELECT token_hash FROM identity.sessions WHERE id = $1`, adaSession.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if len(hash) != 32 {
		t.Fatalf("hash length = %d", len(hash))
	}
	var asToken domain.Token
	copy(asToken[:], hash)
	if _, err := svc.Lookup(ctx, domain.EncodeToken(asToken)); err != app.ErrNotFound {
		t.Fatalf("stored hash opened a session: %v", err)
	}
	got, err := svc.Lookup(ctx, adaText)
	if err != nil || got.UserID != ada {
		t.Fatalf("lookup = %+v %v", got, err)
	}
	if got, err := svc.Lookup(ctx, leeText); err != nil || got.UserID == ada {
		t.Fatalf("lee token resolved as ada: %+v %v", got, err)
	}

	if err := svc.End(ctx, adaSession.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Lookup(ctx, adaText); err != app.ErrNotFound {
		t.Fatalf("signed-out session: %v", err)
	}
	if _, err := svc.Lookup(ctx, leeText); err != nil {
		t.Fatalf("sign-out ended the other session: %v", err)
	}
	if err := svc.EndSessions(ctx, lee); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Lookup(ctx, leeText); err != app.ErrNotFound {
		t.Fatalf("EndSessions left a session: %v", err)
	}

	text, _, err := minted.Start(ctx, ada, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1`, ada); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM identity.sessions WHERE user_id = $1`, ada).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("disabled person still has %d sessions", left)
	}
	if _, err := svc.Lookup(ctx, text); err != app.ErrNotFound {
		t.Fatalf("disabled person resolved: %v", err)
	}

	if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = NULL WHERE id = $1`, ada); err != nil {
		t.Fatal(err)
	}
	if _, _, err := minted.Start(ctx, ada, "passkey", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1`, ada); err != nil {
		t.Fatal(err)
	}
	token := mustToken(t)
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.sessions (user_id, token_hash, created_at, last_seen_at, expires_at)
		VALUES ($1, $2, $3, $3, $4)`, ada, domain.Hash(token), now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Lookup(ctx, domain.EncodeToken(token)); err != app.ErrNotFound {
		t.Fatalf("disabled filter: %v", err)
	}

	if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = NULL WHERE id = $1`, ada); err != nil {
		t.Fatal(err)
	}
	old := mustToken(t)
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.sessions (user_id, token_hash, created_at, last_seen_at, expires_at)
		VALUES ($1, $2, $3, $3, $4)`, ada, domain.Hash(old), now.Add(-48*time.Hour), now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := minted.Start(ctx, ada, "passkey", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Lookup(ctx, domain.EncodeToken(old)); err != app.ErrNotFound {
		t.Fatalf("ended session survived a new start: %v", err)
	}
}

// Invariant 8: a password step-up that waits on the person's row lock while
// the session is deleted refreshes nothing, says not signed in, and records
// no step-up.
func TestRefreshFailsWhenSessionDeletedDuringLock(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	ada := user(t, ctx, owner, "ada@example.com")
	_, session, err := identity.Sessions(owner, domain.IdleTimeout, domain.MaxAge).Start(ctx, ada, "password", "")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT 1 FROM identity.users WHERE id = $1 FOR UPDATE`, ada); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- postgres.Sessions{Pool: owner}.Refresh(ctx, session.ID, "password", time.Now())
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := owner.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FOR NO KEY UPDATE%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh never waited on the person's row")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := lock.Exec(ctx, `DELETE FROM identity.sessions WHERE id = $1`, session.ID); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, app.ErrNotSignedIn) {
		t.Fatalf("refresh of a deleted session = %v, want %v", err, app.ErrNotSignedIn)
	}
	var stepUps int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'auth.step_up'`).Scan(&stepUps); err != nil {
		t.Fatal(err)
	}
	if stepUps != 0 {
		t.Fatalf("auth.step_up rows = %d, want 0", stepUps)
	}
}

func user(t *testing.T, ctx context.Context, pool *pgxpool.Pool, email string) domain.UserID {
	t.Helper()
	var id string
	err := pool.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', 'Ada', (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		RETURNING id::text`, email).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := domain.ParseUserID(id)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func mustToken(t *testing.T) domain.Token {
	t.Helper()
	token, _, err := domain.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	return token
}
