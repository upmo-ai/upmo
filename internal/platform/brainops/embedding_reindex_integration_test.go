//go:build integration

package brainops

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

type reindexEmbedder struct{ model string }

func (e reindexEmbedder) Embed(context.Context, []string) (string, [][]float32, error) {
	return e.model, nil, nil
}

func reindexOwner(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	owner := pgtest.New(t)
	if err := MigrateAll(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	var target string
	if err := owner.QueryRow(t.Context(), `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ('next', 'fake', 'next', 'local', true, 'everyone') RETURNING id::text`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(t.Context(), `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'next', 1)`, target); err != nil {
		t.Fatal(err)
	}
	return owner, target
}

func insertReindexRun(t *testing.T, owner *pgxpool.Pool, account string, progress time.Time) {
	t.Helper()
	if _, err := owner.Exec(t.Context(), `
		INSERT INTO gateway.embedding_reindex (run_id, account_id, model, state, started_by, started_at, progress_at)
		VALUES (uuidv7(), $1::uuid, 'next', 'running', '018f3b2c-7a10-7c4a-8e11-565000000002'::uuid, $2, $2)`, account, progress); err != nil {
		t.Fatal(err)
	}
}

// UPM-565 10.e: the first empty tick switches the setting without an embed.
func TestReindexEmpty(t *testing.T) {
	owner, target := reindexOwner(t)
	insertReindexRun(t, owner, target, time.Now().UTC())
	if err := RunEmbeddingReindex(context.Background(), EmbeddingReindexDeps{Owner: owner, Embedder: reindexEmbedder{model: "next"}}); err != nil {
		t.Fatal(err)
	}
	var state, model string
	if err := owner.QueryRow(t.Context(), `SELECT state, model FROM gateway.embedding_reindex WHERE id`).Scan(&state, &model); err != nil || state != "done" || model != "next" {
		t.Fatalf("reindex = %q %q %v, want done next", state, model, err)
	}
}

// UPM-565 10.d: a running reindex fails closed when this worker has no
// signed gateway client.
func TestReindexNeedsGateway(t *testing.T) {
	owner, target := reindexOwner(t)
	insertReindexRun(t, owner, target, time.Now().UTC())
	if err := RunEmbeddingReindex(context.Background(), EmbeddingReindexDeps{Owner: owner}); err != nil {
		t.Fatal(err)
	}
	var state, message string
	if err := owner.QueryRow(t.Context(), `SELECT state, error FROM gateway.embedding_reindex WHERE id`).Scan(&state, &message); err != nil || state != "failed" || message != "The worker needs UPMO_GATEWAY_URL and UPMO_GATEWAY_KEY." {
		t.Fatalf("reindex = %q %q %v", state, message, err)
	}
}

// UPM-565 10.b: a stalled run fails without including provider text.
func TestReindexStalls(t *testing.T) {
	owner, target := reindexOwner(t)
	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	insertReindexRun(t, owner, target, now.Add(-31*time.Minute))
	if err := RunEmbeddingReindex(context.Background(), EmbeddingReindexDeps{Owner: owner, Embedder: reindexEmbedder{model: "next"}, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	var state, message string
	if err := owner.QueryRow(t.Context(), `SELECT state, error FROM gateway.embedding_reindex WHERE id`).Scan(&state, &message); err != nil || state != "failed" || message != "No text could be embedded for 30 minutes." {
		t.Fatalf("reindex = %q %q %v", state, message, err)
	}
}
