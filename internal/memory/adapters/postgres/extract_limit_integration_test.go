//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/upmo-ai/upmo/internal/memory/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/memory/app"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestExtractLimitsRecentSource(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	src := canned(5, "Ada prefers tea every morning")
	createdAt := src.At.Add(-app.ExtractWindow / 2)
	for seq := 0; seq < app.ExtractLimit; seq++ {
		if _, err := owner.Exec(ctx, `
			INSERT INTO memory.extracts (user_id, source_kind, source_id, source_seq, created_at)
			VALUES ($1, 'chat', $2, $3, $4)`,
			person, sourceID, seq, createdAt); err != nil {
			t.Fatal(err)
		}
	}

	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	prop := &scriptPropose{bodies: []string{`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false}]`}}
	rep, err := app.Extract(ctx, store, prop, &scriptEmbed{model: "model-a"}, src)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Limited || prop.calls != 0 {
		t.Fatalf("report=%+v proposer calls=%d", rep, prop.calls)
	}

	var facts, extracts int
	if err := owner.QueryRow(ctx,
		`SELECT count(*) FROM memory.facts WHERE user_id = $1`, person,
	).Scan(&facts); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM memory.extracts
		WHERE user_id = $1 AND source_kind = 'chat' AND source_id = $2`,
		person, sourceID).Scan(&extracts); err != nil {
		t.Fatal(err)
	}
	if facts != 0 || extracts != app.ExtractLimit {
		t.Fatalf("facts=%d extracts=%d", facts, extracts)
	}
}

func TestExtractAllowsSourceOutsideLimitWindow(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	src := canned(15, "Ada prefers tea every morning")
	createdAt := src.At.Add(-2 * app.ExtractWindow)
	for seq := 10; seq < 10+app.ExtractLimit; seq++ {
		if _, err := owner.Exec(ctx, `
			INSERT INTO memory.extracts (user_id, source_kind, source_id, source_seq, created_at)
			VALUES ($1, 'chat', $2, $3, $4)`,
			person, sourceID, seq, createdAt); err != nil {
			t.Fatal(err)
		}
	}

	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	prop := &scriptPropose{bodies: []string{`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false}]`}}
	rep, err := app.Extract(ctx, store, prop, &scriptEmbed{model: "model-a"}, src)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Limited || prop.calls != 1 || rep.Inserted != 1 {
		t.Fatalf("report=%+v proposer calls=%d", rep, prop.calls)
	}
}

// UPM-338 5.f: with no workspace model the job pays for no propose call and
// records nothing, so the same source is read once a model is set.
func TestExtractWaitsForAWorkspaceModel(t *testing.T) {
	owner := up(t)
	pgtest.SetEmbeddingModel(t, owner, "", "")
	ctx := context.Background()
	store := postgres.Facts{Pool: pgtest.App(t, owner)}
	src := canned(5, "Ada prefers tea every morning")
	prop := &scriptPropose{bodies: []string{`[{"claim":"Ada prefers tea","changes_behavior":true,"subject":"me","mention":"Ada","attribute":"drink","many":false}]`}}
	counts := func() (facts, extracts int) {
		t.Helper()
		if err := owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM memory.facts), (SELECT count(*) FROM memory.extracts)`).Scan(&facts, &extracts); err != nil {
			t.Fatal(err)
		}
		return facts, extracts
	}
	if _, err := app.Extract(ctx, store, prop, &scriptEmbed{model: "model-a"}, src); err != nil {
		t.Fatal(err)
	}
	if facts, extracts := counts(); prop.calls != 0 || facts != 0 || extracts != 0 {
		t.Fatalf("propose calls = %d, facts = %d, extracts = %d, want 0 0 0", prop.calls, facts, extracts)
	}
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "model-a")
	if _, err := app.Extract(ctx, store, prop, &scriptEmbed{model: "model-a"}, src); err != nil {
		t.Fatal(err)
	}
	if facts, extracts := counts(); prop.calls != 1 || facts != 1 || extracts != 1 {
		t.Fatalf("with a model: propose calls = %d, facts = %d, extracts = %d, want 1 1 1", prop.calls, facts, extracts)
	}
}
