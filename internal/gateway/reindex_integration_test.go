//go:build integration

package gateway_test

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/memory"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const reindexAccount = "018f3b2c-7a10-7c4a-8e11-565000000001"

func reindexPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	owner := pgtest.New(t)
	ctx := t.Context()
	for _, schema := range []struct {
		name string
		fs   fs.FS
	}{
		{identity.Schema, identity.Migrations()},
		{gateway.Schema, gateway.Migrations()},
		{knowledge.Schema, knowledge.Migrations()},
		{memory.Schema, memory.Migrations()},
	} {
		if err := migrate.Up(ctx, owner, schema.name, schema.fs); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO gateway.provider_accounts (id, name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ($1::uuid, 'reindex', 'fake', 'reindex_key', 'local', true, 'everyone')`, reindexAccount); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'next', 1)`, reindexAccount); err != nil {
		t.Fatal(err)
	}
	return owner
}

func startReindex(t *testing.T, owner *pgxpool.Pool, allow, account, model string) error {
	t.Helper()
	app := pgtest.AppLogin(t, owner)
	tx, err := app.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `SELECT set_config('upmo.user_id', '018f3b2c-7a10-7c4a-8e11-565000000002', true), set_config('upmo.allow', $1, true)`, allow); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(t.Context(), `SELECT gateway.start_embedding_reindex($1::uuid, $2)`, account, model)
	if err != nil {
		return err
	}
	return tx.Commit(t.Context())
}

func reindexConstraint(err error, want string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == want
}

// UPM-565 1.a: SQL, rather than a handler, guards reindex starts.
func TestStartReindexNeedsSettingsManage(t *testing.T) {
	owner := reindexPool(t)
	err := startReindex(t, owner, "settings:view", reindexAccount, "next")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("start = %v, want 42501", err)
	}
}

// UPM-565 1.b: a running row is immutable and only one concurrent start wins.
func TestStartReindexOnce(t *testing.T) {
	owner := reindexPool(t)
	if err := startReindex(t, owner, "settings:manage", reindexAccount, "next"); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := owner.QueryRow(t.Context(), `SELECT run_id::text FROM gateway.embedding_reindex WHERE id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	err := startReindex(t, owner, "settings:manage", reindexAccount, "next")
	if !reindexConstraint(err, "embedding_reindex_running") {
		t.Fatalf("second start = %v, want embedding_reindex_running", err)
	}
	var gotRunID, state string
	if err := owner.QueryRow(t.Context(), `SELECT run_id::text, state FROM gateway.embedding_reindex WHERE id`).Scan(&gotRunID, &state); err != nil {
		t.Fatal(err)
	}
	if gotRunID != runID || state != "running" {
		t.Fatalf("row = %q %q, want %q running", gotRunID, state, runID)
	}
}

// UPM-565 2.a: only enabled house or everyone accounts with a live target model work.
func TestStartReindexAccount(t *testing.T) {
	owner := reindexPool(t)
	cases := []struct {
		name, stmt, account, model string
	}{
		{"missing", "", "018f3b2c-7a10-7c4a-8e11-565000000099", "next"},
		{"blank model", "", reindexAccount, " "},
		{"private", `UPDATE gateway.provider_accounts SET house = false, owner_user_id = '018f3b2c-7a10-7c4a-8e11-565000000009'::uuid, visibility = 'private' WHERE id = '` + reindexAccount + `'`, reindexAccount, "next"},
		{"team", `UPDATE gateway.provider_accounts SET visibility = 'team', team_ids = ARRAY['018f3b2c-7a10-7c4a-8e11-565000000009'::uuid] WHERE id = '` + reindexAccount + `'`, reindexAccount, "next"},
		{"disabled", `UPDATE gateway.provider_accounts SET enabled = false WHERE id = '` + reindexAccount + `'`, reindexAccount, "next"},
		{"retired", `UPDATE gateway.provider_models SET retired = true WHERE account_id = '` + reindexAccount + `' AND model = 'next'`, reindexAccount, "next"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stmt != "" {
				if _, err := owner.Exec(t.Context(), tc.stmt); err != nil {
					t.Fatal(err)
				}
			}
			err := startReindex(t, owner, "settings:manage", tc.account, tc.model)
			if !reindexConstraint(err, "embedding_reindex_account") {
				t.Fatalf("start = %v, want embedding_reindex_account", err)
			}
		})
	}
}
