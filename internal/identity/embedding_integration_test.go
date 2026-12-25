//go:build integration

package identity_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// UPM-338 1.a: the embedding account and model are set together or not at all.
func TestWorkspaceEmbedPair(t *testing.T) {
	owner, ctx := upOwner(t)
	for _, stmt := range []string{
		`UPDATE identity.workspace SET embed_model = 'm1' WHERE id`,
		`UPDATE identity.workspace SET embed_account_id = '` + pgtest.EmbedAccount + `' WHERE id`,
	} {
		var pgErr *pgconn.PgError
		if _, err := owner.Exec(ctx, stmt); !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "workspace_embed_pair_check" {
			t.Fatalf("%s = %v, want 23514 workspace_embed_pair_check", stmt, err)
		}
	}
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "m1")
	var account, model string
	if err := owner.QueryRow(ctx, `SELECT COALESCE(account_id::text, ''), model FROM identity.embedding_model()`).Scan(&account, &model); err != nil ||
		account != pgtest.EmbedAccount || model != "m1" {
		t.Fatalf("embedding_model() = %q %q %v, want %s m1", account, model, err, pgtest.EmbedAccount)
	}
	pgtest.SetEmbeddingModel(t, owner, "", "")
	if err := owner.QueryRow(ctx, `SELECT COALESCE(account_id::text, ''), model FROM identity.embedding_model()`).Scan(&account, &model); err != nil ||
		account != "" || model != "" {
		t.Fatalf("cleared embedding_model() = %q %q %v, want empty", account, model, err)
	}
}

// UPM-338 2.a: no serving role writes the setting, not even with
// settings:manage. upmo_app and upmo_gateway read it through the definer.
func TestWorkspaceEmbedIsOwnerOnly(t *testing.T) {
	owner, ctx := upOwner(t)
	person := seedOwner(t, owner, ctx, "ada@example.com")
	app := pgtest.AppLogin(t, owner)
	for _, stmt := range []string{
		`UPDATE identity.workspace SET embed_model = 'x' WHERE id`,
		`UPDATE identity.workspace SET embed_account_id = '` + pgtest.EmbedAccount + `', embed_model = 'x' WHERE id`,
	} {
		tx, err := app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', 'settings:manage', true)`, person); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, stmt)
		_ = tx.Rollback(ctx)
		assertDenied(t, stmt+" as upmo_app with settings:manage", err)
	}
	for _, role := range []string{"upmo_app", "upmo_runner", "upmo_gateway"} {
		for _, column := range []string{"embed_account_id", "embed_model"} {
			var update bool
			if err := owner.QueryRow(ctx, `SELECT has_column_privilege($1, 'identity.workspace', $2, 'UPDATE')`, role, column).Scan(&update); err != nil || update {
				t.Fatalf("%s UPDATE on identity.workspace.%s = %t %v, want false", role, column, update, err)
			}
		}
	}
	const fn = `identity.embedding_model()`
	var appExec, gatewayExec, runnerExec, publicExec, definer bool
	if err := owner.QueryRow(ctx, `
		SELECT has_function_privilege('upmo_app', $1, 'EXECUTE'),
		       has_function_privilege('upmo_gateway', $1, 'EXECUTE'),
		       has_function_privilege('upmo_runner', $1, 'EXECUTE'),
		       has_function_privilege('public', $1, 'EXECUTE'),
		       (SELECT prosecdef FROM pg_proc WHERE oid = $1::regprocedure)`, fn).
		Scan(&appExec, &gatewayExec, &runnerExec, &publicExec, &definer); err != nil ||
		!appExec || !gatewayExec || runnerExec || publicExec || !definer {
		t.Fatalf("%s: upmo_app=%t upmo_gateway=%t upmo_runner=%t public=%t definer=%t %v, want true true false false true",
			fn, appExec, gatewayExec, runnerExec, publicExec, definer, err)
	}
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "m1")
	var model string
	if err := pgtest.Login(t, owner, "upmo_gateway").QueryRow(ctx, `SELECT model FROM identity.embedding_model()`).Scan(&model); err != nil || model != "m1" {
		t.Fatalf("embedding_model() as upmo_gateway = %q %v, want m1", model, err)
	}
}
