//go:build integration

package memory_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/memory"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestPersonalUserID(t *testing.T) {
	owner, _ := up(t)
	ctx := context.Background()
	var cols string
	err := owner.QueryRow(ctx, `
		SELECT string_agg(column_name, ',' ORDER BY column_name)
		FROM information_schema.columns
		WHERE table_schema = 'memory' AND table_name = 'facts'`).Scan(&cols)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cols, "user_id") {
		t.Fatal("facts have no user_id")
	}
	for _, banned := range []string{"workspace_id", "owner_user_id", "visibility", "pending"} {
		if strings.Contains(cols, banned) {
			t.Fatalf("facts include %s", banned)
		}
	}
}

// UPM-565 7.a: a person erase cascades to the reindex staging row.
func TestReindexStagingCascades(t *testing.T) {
	owner, _ := up(t)
	ctx := context.Background()
	if _, err := owner.Exec(ctx, insertEmbedded, personA, bytes32("ab"), "Ada prefers tea", half(), "model-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO memory.fact_vectors_next (fact_id, embedding)
		SELECT id, embedding FROM memory.facts WHERE user_id = $1::uuid`, personA); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `SELECT set_config('upmo.user_id', $1, false), memory.erase($1::uuid, NULL)`, personA); err != nil {
		t.Fatal(err)
	}
	var staged int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM memory.fact_vectors_next`).Scan(&staged); err != nil || staged != 0 {
		t.Fatalf("staged facts = %d %v, want 0", staged, err)
	}
}

func TestProtectIsNotUsed(t *testing.T) {
	owner, app := up(t)
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `SELECT identity.protect('memory.facts')`); err == nil {
		t.Fatal("identity.protect accepted a fact table")
	}
	var policies int
	if err := app.QueryRow(ctx, `
		SELECT count(*) FROM pg_policies
		WHERE schemaname = 'memory' AND policyname LIKE 'may_%'`).Scan(&policies); err != nil {
		t.Fatal(err)
	}
	if policies != 0 {
		t.Fatalf("work-object policies on memory: %d", policies)
	}
}

func TestActiveClaimHashIsUniquePerPerson(t *testing.T) {
	owner, _ := up(t)
	ctx := context.Background()
	hash := bytes32("ab")
	other := bytes32("cd")
	if _, err := owner.Exec(ctx, insertFact, personA, hash, "ada prefers tea"); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, insertFact, personA, hash, "ada prefers tea"); err == nil {
		t.Fatal("duplicate active claim_hash was accepted")
	}
	if _, err := owner.Exec(ctx, insertFact, personB, hash, "lee prefers tea"); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, insertFact, personA, other, "ada prefers coffee"); err != nil {
		t.Fatal(err)
	}
}

func TestForgetIsATombstone(t *testing.T) {
	owner, app := up(t)
	ctx := context.Background()
	hash := bytes32("ab")
	var id string
	if err := owner.QueryRow(ctx, insertFact+` RETURNING id`, personA, hash, "ada prefers tea").Scan(&id); err != nil {
		t.Fatal(err)
	}
	withPerson(t, app, personA, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE memory.facts SET invalid_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	})
	if err := attempt(t, app, personA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM memory.facts WHERE id = $1`, id)
		return err
	}); err == nil {
		t.Fatal("forget deleted the row")
	}
	var claim string
	var gone bool
	if err := owner.QueryRow(ctx, `SELECT claim, invalid_at IS NOT NULL FROM memory.facts WHERE id = $1`, id).Scan(&claim, &gone); err != nil {
		t.Fatal(err)
	}
	if claim != "ada prefers tea" || !gone {
		t.Fatalf("tombstone = %q gone=%v", claim, gone)
	}
	if _, err := owner.Exec(ctx, insertFact, personA, hash, "ada prefers tea"); err != nil {
		t.Fatal("a forgotten hash blocked a later active row")
	}
}

// UPM-338 5.b: every person's facts take the workspace model m1 only.
func TestMixedEmbeddingModelRejected(t *testing.T) {
	owner, _ := up(t)
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "m1")
	ctx := context.Background()
	vec := half()
	mixed := func(label string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "mixed embedding_model") {
			t.Fatalf("%s = %v, want mixed embedding_model", label, err)
		}
	}
	if _, err := owner.Exec(ctx, insertEmbedded, personA, bytes32("ab"), "one", vec, "m1"); err != nil {
		t.Fatal(err)
	}
	_, err := owner.Exec(ctx, insertEmbedded, personA, bytes32("cd"), "two", vec, "m2")
	mixed("person A with m2", err)
	_, err = owner.Exec(ctx, insertEmbedded, personB, bytes32("ef"), "three", vec, "m2")
	mixed("person B with m2", err)
	if _, err := owner.Exec(ctx, insertEmbedded, personB, bytes32("ef"), "three", vec, "m1"); err != nil {
		t.Fatal(err)
	}
	pgtest.SetEmbeddingModel(t, owner, "", "")
	_, err = owner.Exec(ctx, insertEmbedded, personB, bytes32("gh"), "four", vec, "m1")
	mixed("person B with m1 and no workspace model", err)
	var facts, vectors int
	if err := owner.QueryRow(ctx, `SELECT count(*), count(embedding) FROM memory.facts`).Scan(&facts, &vectors); err != nil || facts != 2 || vectors != 2 {
		t.Fatalf("facts=%d vectors=%d %v, want 2 2", facts, vectors, err)
	}
	var pinTable bool
	if err := owner.QueryRow(ctx, `SELECT to_regclass('memory.embed_models') IS NOT NULL`).Scan(&pinTable); err != nil || pinTable {
		t.Fatalf("memory.embed_models exists = %t %v, want false", pinTable, err)
	}
}

func TestRowSecurityIsTheSignedInPerson(t *testing.T) {
	_, app := up(t)
	ctx := context.Background()
	withPerson(t, app, personA, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, insertFact, personA, bytes32("ab"), "ada prefers tea"); err != nil {
			t.Fatal(err)
		}
	})
	if err := attempt(t, app, personA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, insertFact, personB, bytes32("cd"), "lee prefers coffee")
		return err
	}); err == nil {
		t.Fatal("wrote another person's fact")
	}
	withPerson(t, app, personB, func(tx pgx.Tx) {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM memory.facts`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("saw %d facts belonging to someone else", n)
		}
	})
}

func TestClaimTextIsImmutable(t *testing.T) {
	owner, app := up(t)
	ctx := context.Background()
	var id string
	if err := owner.QueryRow(ctx, insertFact+` RETURNING id`, personA, bytes32("ab"), "ada prefers tea").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := attempt(t, app, personA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE memory.facts SET claim = 'rewritten' WHERE id = $1`, id)
		return err
	}); err == nil {
		t.Fatal("claim text was updated in place")
	}
	withPerson(t, app, personA, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE memory.facts SET last_confirmed_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	})
}

const (
	personA = "018f3b2c-7a10-7c4a-8e11-111111111111"
	personB = "018f3b2c-7a10-7c4a-8e11-222222222222"
)

const insertFact = `
	INSERT INTO memory.facts (
	  user_id, trust, claim, claim_hash, valid_from, last_confirmed_at,
	  source_kind, source_id, source_seq, created_at
	) VALUES (
	  $1, 'user', $3, $2, now(), now(),
	  'person', '018f3b2c-7a10-7c4a-8e11-333333333333', 0, now()
	)`

const insertEmbedded = `
	INSERT INTO memory.facts (
	  user_id, trust, claim, claim_hash, valid_from, last_confirmed_at,
	  embedding, embedding_model, source_kind, source_id, source_seq, created_at
	) VALUES (
	  $1, 'tool', $3, $2, now(), now(),
	  $4::halfvec(1024), $5, 'person', '018f3b2c-7a10-7c4a-8e11-333333333333', 1, now()
	)`

func up(t *testing.T) (owner, app *pgxpool.Pool) {
	t.Helper()
	owner = pgtest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, memory.Schema, memory.Migrations()); err != nil {
		t.Fatal(err)
	}
	// The facts below use model-a, the workspace model.
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "model-a")
	return owner, pgtest.App(t, owner)
}

func withPerson(t *testing.T, pool *pgxpool.Pool, user string, fn func(pgx.Tx)) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, user); err != nil {
		t.Fatal(err)
	}
	fn(tx)
	if t.Failed() {
		return
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func attempt(t *testing.T, pool *pgxpool.Pool, user string, fn func(pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, user); err != nil {
		t.Fatal(err)
	}
	return fn(tx)
}

func bytes32(b string) []byte {
	out := make([]byte, 32)
	for i := range out {
		out[i] = b[0]
	}
	return out
}

func half() string {
	parts := make([]string, 1024)
	for i := range parts {
		parts[i] = "0"
	}
	parts[0] = "1"
	return "[" + strings.Join(parts, ",") + "]"
}

func TestMemoryLessonsRemovedAndFactsHasNoLessonColumn(t *testing.T) {
	owner, _ := up(t)
	ctx := context.Background()
	var lessonsReg *string
	if err := owner.QueryRow(ctx, `SELECT to_regclass('memory.lessons')::text`).Scan(&lessonsReg); err != nil {
		t.Fatal(err)
	}
	if lessonsReg != nil {
		t.Fatalf("memory.lessons still exists: %q", *lessonsReg)
	}
	var factsHaveLesson bool
	if err := owner.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM information_schema.columns
		  WHERE table_schema = 'memory' AND table_name = 'facts'
		    AND column_name = 'lesson'
		)`).Scan(&factsHaveLesson); err != nil {
		t.Fatal(err)
	}
	if factsHaveLesson {
		t.Fatal("memory.facts unexpectedly has a lesson column")
	}
}
