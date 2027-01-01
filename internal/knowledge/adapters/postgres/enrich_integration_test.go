//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// readySource adds one Markdown source as the owner and returns its id.
func readySource(t *testing.T, store postgres.Store, folder, title, body string) string {
	t.Helper()
	result, err := app.Ingest(t.Context(), store, ownerAccess, nil, nil, app.Draft{FolderID: folder, Title: title, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return result.ID
}

// startRun makes a source indexing with a new run, as owner SQL, and returns the run id.
func startRun(t *testing.T, owner *pgxpool.Pool, id string) string {
	t.Helper()
	var run string
	if err := owner.QueryRow(t.Context(), `
		UPDATE knowledge.sources SET status = 'indexing', enrich_run = uuidv7()
		WHERE id = $1::uuid RETURNING enrich_run::text`, id).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// TestRunNeedsIndexing pins example 3.c: a source has a run id exactly while
// it is indexing.
func TestRunNeedsIndexing(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	folder, err := app.CreateFolder(ctx, store, ownerAccess, "Tea")
	if err != nil {
		t.Fatal(err)
	}
	for name, stmt := range map[string]string{
		"indexing without a run": `UPDATE knowledge.sources SET status = 'indexing' WHERE id = $1::uuid`,
		"ready with a run":       `UPDATE knowledge.sources SET enrich_run = uuidv7() WHERE id = $1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			id := readySource(t, store, folder, name, "Ada prefers oolong tea.")
			_, err := owner.Exec(ctx, stmt, id)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "sources_run_check" {
				t.Fatalf("err = %v, want 23514 on sources_run_check", err)
			}
		})
	}
}

// runRow is what an ending may change on a source, with its row version.
type runRow struct {
	Status, Run, Version string
	UpdatedAt            time.Time
}

func runRows(t *testing.T, owner *pgxpool.Pool, ids ...string) map[string]runRow {
	t.Helper()
	rows := map[string]runRow{}
	for _, id := range ids {
		var row runRow
		if err := owner.QueryRow(t.Context(), `
			SELECT status, COALESCE(enrich_run::text, ''), xmin::text, updated_at
			FROM knowledge.sources WHERE id = $1::uuid`, id).Scan(&row.Status, &row.Run, &row.Version, &row.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		rows[id] = row
	}
	return rows
}

// TestFinishEnrichmentIsNarrow pins example 5.a: the ending changes only the
// named source, only while that run is live, and only to ready.
func TestFinishEnrichmentIsNarrow(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	folder, err := app.CreateFolder(ctx, store, ownerAccess, "Tea")
	if err != nil {
		t.Fatal(err)
	}
	x := readySource(t, store, folder, "X", "Ada prefers oolong tea.")
	y := readySource(t, store, folder, "Y", "Ada prefers green tea.")
	pending := readySource(t, store, folder, "Pending", "Ada prefers black tea.")
	failed := readySource(t, store, folder, "Failed", "Ada prefers white tea.")
	rx, ry := startRun(t, owner, x), startRun(t, owner, y)
	if _, err := owner.Exec(ctx, `UPDATE knowledge.sources SET status = 'pending' WHERE id = $1::uuid`, pending); err != nil {
		t.Fatal(err)
	}
	failSource(t, owner, failed)
	before := runRows(t, owner, x, y, pending, failed)
	for _, step := range []struct{ name, source, run string }{
		{"another run", x, ry},
		{"a new run", x, "018f3b2c-7a10-7c4a-8e11-999999999999"},
		{"pending", pending, rx},
		{"failed", failed, rx},
	} {
		if err := store.FinishEnrichment(ctx, step.source, step.run); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := runRows(t, owner, x, y, pending, failed); !maps.Equal(got, before) {
			t.Fatalf("%s: rows = %+v, want unchanged %+v", step.name, got, before)
		}
	}
	if err := store.FinishEnrichment(ctx, x, rx); err != nil {
		t.Fatal(err)
	}
	got := runRows(t, owner, x, y, pending, failed)
	if row := got[x]; row.Status != "ready" || row.Run != "" || !row.UpdatedAt.Equal(before[x].UpdatedAt) {
		t.Fatalf("X = %+v, want ready, no run, updated_at %v", row, before[x].UpdatedAt)
	}
	for _, id := range []string{y, pending, failed} {
		if got[id] != before[id] {
			t.Fatalf("%s = %+v, want unchanged %+v", id, got[id], before[id])
		}
	}
	if before[y].Status != "indexing" || before[y].Run != ry {
		t.Fatalf("Y = %+v, want indexing with run %s", before[y], ry)
	}
}

// enrichWorld is a share world with one private folder of the owner, a view
// share for the viewer and an edit share for the manager.
func enrichWorld(t *testing.T) (*shareWorld, string) {
	t.Helper()
	w := newShareWorld(t)
	w.folders = map[string]string{"Tea": w.folder(t, "Tea")}
	w.shareAs(t, "Tea", `"visibility":"private"`,
		`{"subject_type":"person","subject_id":"`+w.ids["viewer"]+`","role":"viewer"}`,
		`{"subject_type":"person","subject_id":"`+w.ids["manager"]+`","role":"editor"}`)
	return w, w.folders["Tea"]
}

// indexing adds a source as the owner and starts its run.
func (w *shareWorld) indexing(t *testing.T, folder, title, body string) (string, string) {
	t.Helper()
	id := readySource(t, w.store, folder, title, body)
	return id, startRun(t, w.owner, id)
}

func (w *shareWorld) person(t *testing.T, name string) app.Access {
	t.Helper()
	access, err := w.access(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

const strangerRun = "018f3b2c-7a10-7c4a-8e11-999999999999"

// TestEnrichCheckResults pins example 6.e: what the check answers for each
// person, run, status and route.
func TestEnrichCheckResults(t *testing.T) {
	w, folder := enrichWorld(t)
	ctx := context.Background()
	yes, no := true, false
	for _, c := range []struct {
		name, person    string
		otherRun, ready bool
		route           *bool
		readChunk       bool
		want            app.EnrichCheck
		chunk           bool
		calls           int
	}{
		{"owner", "owner", false, false, &yes, true, app.EnrichCheck{Live: true, MayEdit: true, Route: true}, true, 1},
		{"viewer", "viewer", false, false, &yes, true, app.EnrichCheck{Live: true}, false, 0},
		{"member", "member", false, false, &yes, true, app.EnrichCheck{}, false, 0},
		{"another run", "owner", true, false, &yes, true, app.EnrichCheck{}, false, 0},
		{"ready", "owner", false, true, &yes, true, app.EnrichCheck{}, false, 0},
		{"no shared route", "owner", false, false, &no, true, app.EnrichCheck{Live: true, MayEdit: true}, false, 1},
		{"nil route", "owner", false, false, nil, true, app.EnrichCheck{Live: true, MayEdit: true}, false, 0},
		{"no chunk asked", "owner", false, false, &yes, false, app.EnrichCheck{Live: true, MayEdit: true, Route: true}, false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := "Ada prefers oolong tea."
			id, run := w.indexing(t, folder, c.name, body)
			if c.otherRun {
				run = strangerRun
			}
			if c.ready {
				if err := w.store.FinishEnrichment(ctx, id, run); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			store := w.store
			if c.route != nil {
				store.SharedRoute = func(_ context.Context, _ pgx.Tx, name string) (bool, error) {
					calls++
					if name != app.DistillRoute {
						t.Errorf("route name = %q, want %q", name, app.DistillRoute)
					}
					return *c.route, nil
				}
			}
			got, err := store.CheckEnrich(ctx, w.person(t, c.person), id, run, 0, c.readChunk)
			if err != nil {
				t.Fatal(err)
			}
			want := c.want
			if c.chunk {
				want.Chunk = &app.EnrichChunk{Revision: 1, Seq: 0, Title: c.name, HeadingPath: "", Body: body}
			}
			if !reflect.DeepEqual(got, want) || calls != c.calls {
				t.Fatalf("check = %+v chunk %+v, %d route calls, want %+v chunk %+v, %d", got, got.Chunk, calls, want, want.Chunk, c.calls)
			}
		})
	}
}

// TestEnrichCheckNeverReadsAnotherRun pins example 6.f: a source deleted and
// added again with the same id and revision between the two reads is not the
// run that was checked, so its text is never returned.
func TestEnrichCheckNeverReadsAnotherRun(t *testing.T) {
	w, folder := enrichWorld(t)
	ctx := context.Background()
	id, run := w.indexing(t, folder, "Swap", "old text")
	store := w.store
	store.SharedRoute = func(ctx context.Context, _ pgx.Tx, _ string) (bool, error) {
		tx, err := w.owner.Begin(ctx)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, stmt := range []string{
			`DELETE FROM knowledge.sources WHERE id = $1::uuid`,
			`INSERT INTO knowledge.sources (id, folder_id, title, body, sha256, revision, updated_at, status, enrich_run)
			 VALUES ($1::uuid, $2::uuid, 'Swap', 'new text', sha256(convert_to('new text', 'UTF8')), 1, now(), 'indexing', uuidv7())`,
			`INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body) VALUES ($1::uuid, $2::uuid, 1, 0, 'new text')`,
		} {
			args := []any{id}
			if stmt[:6] == "INSERT" {
				args = append(args, folder)
			}
			if _, err := tx.Exec(ctx, stmt, args...); err != nil {
				return false, err
			}
		}
		return true, tx.Commit(ctx)
	}
	got, err := store.CheckEnrich(ctx, w.person(t, "owner"), id, run, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := (app.EnrichCheck{Live: true, MayEdit: true, Route: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("check = %+v chunk %+v, want %+v and no chunk", got, got.Chunk, want)
	}
}

// TestEnrichCapRead pins example 18.b: the chunk read picks the lowest empty
// prefix and never a seq at or above the cap.
func TestEnrichCapRead(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: pgtest.App(t, owner), SharedRoute: gateway.SharedChatRoute}
	folder, err := app.CreateFolder(ctx, store, ownerAccess, "Tea")
	if err != nil {
		t.Fatal(err)
	}
	id := readySource(t, store, folder, "Long", "Ada prefers oolong tea.")
	if _, err := owner.Exec(ctx, `DELETE FROM knowledge.chunks WHERE source_id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, context_prefix)
		SELECT $1::uuid, $2::uuid, 1, n, 'chunk ' || n, CASE WHEN n < 1999 THEN 'p' ELSE '' END
		FROM generate_series(0, 2000) AS n`, id, folder); err != nil {
		t.Fatal(err)
	}
	run := startRun(t, owner, id)
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ($1, 'chat', true)`, app.DistillRoute); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		from int
		want app.EnrichCheck
	}{
		{"empty-prefix", 0, app.EnrichCheck{Live: true, MayEdit: true, Route: true,
			Chunk: &app.EnrichChunk{Revision: 1, Seq: 1999, Title: "Long", HeadingPath: "", Body: "chunk 1999"}}},
		{"cap", app.EnrichCap, app.EnrichCheck{Live: true, MayEdit: true, Route: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := store.CheckEnrich(ctx, ownerAccess, id, run, c.from, true)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("check = %+v chunk %+v, want %+v chunk %+v", got, got.Chunk, c.want, c.want.Chunk)
			}
		})
	}
}

// axisText is embeddingAxis(i) as Postgres writes a halfvec.
func axisText(i int) string {
	parts := make([]string, len(embeddingAxis(i)))
	for n := range parts {
		parts[n] = "0"
	}
	parts[i] = "1"
	return "[" + strings.Join(parts, ",") + "]"
}

// chunkPrefix reads the prefix of chunk seq 0 at revision 1 as the owner.
func chunkPrefix(t *testing.T, owner *pgxpool.Pool, id string) string {
	t.Helper()
	var prefix string
	if err := owner.QueryRow(t.Context(), `
		SELECT context_prefix FROM knowledge.chunks WHERE source_id = $1::uuid AND revision = 1 AND seq = 0`, id).Scan(&prefix); err != nil {
		t.Fatal(err)
	}
	return prefix
}

var firstChunk = app.EnrichChunk{Revision: 1, Seq: 0}

// TestEnrichWriteNeedsEdit pins example 6.a: only a person who may edit the
// source writes a prefix, in the store step and in the chunk policy.
func TestEnrichWriteNeedsEdit(t *testing.T) {
	t.Run("step", func(t *testing.T) {
		w, folder := enrichWorld(t)
		for i, c := range []struct {
			person string
			want   app.EnrichWrite
		}{
			{"viewer", app.EnrichRunGone},
			{"member", app.EnrichRunGone},
			{"manager", app.EnrichWritten},
			{"admin", app.EnrichRunGone},
			{"owner", app.EnrichWritten},
		} {
			id, run := w.indexing(t, folder, c.person, "Ada prefers oolong tea.")
			got, err := w.store.WriteEnrich(t.Context(), w.person(t, c.person), id, run, firstChunk, "p", embeddingAxis(i), "model-a")
			if err != nil || got != c.want {
				t.Fatalf("%s: write = %q, %v, want %q", c.person, got, err, c.want)
			}
			want := ""
			if c.want == app.EnrichWritten {
				want = "p"
			}
			if prefix := chunkPrefix(t, w.owner, id); prefix != want {
				t.Fatalf("%s: prefix = %q, want %q", c.person, prefix, want)
			}
		}
	})
	t.Run("policy", func(t *testing.T) {
		w, _ := enrichWorld(t)
		for person, want := range map[string]int64{"viewer": 0, "manager": 1} {
			access := w.person(t, person)
			tx, err := w.store.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			or := func(s string) string {
				if s == "" {
					return "{}"
				}
				return s
			}
			if _, err := tx.Exec(t.Context(), `
				SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true),
				       set_config('upmo.teams', $3, true), set_config('upmo.shared_view', $4, true),
				       set_config('upmo.shared_edit', $5, true)`,
				access.UserID, access.Allow, or(access.Teams), or(access.SharedView), or(access.SharedEdit)); err != nil {
				t.Fatal(err)
			}
			tag, err := tx.Exec(t.Context(), `UPDATE knowledge.chunks SET context_prefix = 'x'`)
			_ = tx.Rollback(t.Context())
			if err != nil || tag.RowsAffected() != want {
				t.Fatalf("%s: update = %v, %v, want %d rows", person, tag, err, want)
			}
		}
	})
}

// TestEnrichWriteChecksWhatItRead pins example 6.b: the write checks the run
// and the empty prefix again, after the check read the chunk.
func TestEnrichWriteChecksWhatItRead(t *testing.T) {
	w, folder := enrichWorld(t)
	ctx := context.Background()
	store := w.store
	store.SharedRoute = func(context.Context, pgx.Tx, string) (bool, error) { return true, nil }
	owner := w.person(t, "owner")
	for _, c := range []struct {
		name, change string
		want         app.EnrichWrite
		prefix       string
	}{
		{"run replaced", `UPDATE knowledge.sources SET enrich_run = uuidv7() WHERE id = $1::uuid`, app.EnrichRunGone, ""},
		{"ready", `UPDATE knowledge.sources SET status = 'ready', enrich_run = NULL WHERE id = $1::uuid`, app.EnrichRunGone, ""},
		{"prefix there", `UPDATE knowledge.chunks SET context_prefix = 'x' WHERE source_id = $1::uuid`, app.EnrichPrefixThere, "x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id, run := w.indexing(t, folder, c.name, "Ada prefers oolong tea.")
			check, err := store.CheckEnrich(ctx, owner, id, run, 0, true)
			if err != nil || check.Chunk == nil {
				t.Fatalf("check = %+v, %v, want a chunk", check, err)
			}
			if _, err := w.owner.Exec(ctx, c.change, id); err != nil {
				t.Fatal(err)
			}
			got, err := store.WriteEnrich(ctx, owner, id, run, *check.Chunk, "p", embeddingAxis(0), "model-a")
			if err != nil || got != c.want {
				t.Fatalf("write = %q, %v, want %q", got, err, c.want)
			}
			if prefix := chunkPrefix(t, w.owner, id); prefix != c.prefix {
				t.Fatalf("prefix = %q, want %q", prefix, c.prefix)
			}
		})
	}
}

// enrichRows is what a prefix write must leave alone, with what it writes.
type enrichRows struct {
	Prefix, Vector, Model, Body, Heading string
	Revision                             int
	SourceBody, Status, Run, Version     string
	SourceRevision                       int
	UpdatedAt                            time.Time
}

func readEnrichRows(t *testing.T, owner *pgxpool.Pool, id string) enrichRows {
	t.Helper()
	var r enrichRows
	if err := owner.QueryRow(t.Context(), `
		SELECT chunk.context_prefix, COALESCE(chunk.embedding::text, ''), chunk.embedding_model, chunk.body, chunk.heading_path, chunk.revision,
		       source.body, source.status, COALESCE(source.enrich_run::text, ''), source.xmin::text, source.revision, source.updated_at
		FROM knowledge.chunks AS chunk JOIN knowledge.sources AS source ON source.id = chunk.source_id
		WHERE chunk.source_id = $1::uuid AND chunk.seq = 0`, id).Scan(
		&r.Prefix, &r.Vector, &r.Model, &r.Body, &r.Heading, &r.Revision,
		&r.SourceBody, &r.Status, &r.Run, &r.Version, &r.SourceRevision, &r.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestEnrichWriteChangesOneChunk pins example 6.g: the write stores prefix,
// vector and model of one chunk and changes nothing else, the source's row
// version included; only the matching ending changes that version.
func TestEnrichWriteChangesOneChunk(t *testing.T) {
	w, folder := enrichWorld(t)
	ctx := context.Background()
	id, run := w.indexing(t, folder, "One", "Ada prefers oolong tea.")
	before := readEnrichRows(t, w.owner, id)
	got, err := w.store.WriteEnrich(ctx, w.person(t, "owner"), id, run, firstChunk, "p", embeddingAxis(3), "model-a")
	if err != nil || got != app.EnrichWritten {
		t.Fatalf("write = %q, %v, want written", got, err)
	}
	want := before
	want.Prefix, want.Vector, want.Model = "p", axisText(3), "model-a"
	after := readEnrichRows(t, w.owner, id)
	if after != want {
		t.Fatalf("rows = %+v, want %+v", after, want)
	}
	if err := w.store.FinishEnrichment(ctx, id, strangerRun); err != nil {
		t.Fatal(err)
	}
	if v := readEnrichRows(t, w.owner, id).Version; v != before.Version {
		t.Fatalf("version after another run's ending = %s, want %s", v, before.Version)
	}
	if err := w.store.FinishEnrichment(ctx, id, run); err != nil {
		t.Fatal(err)
	}
	if v := readEnrichRows(t, w.owner, id).Version; v == before.Version {
		t.Fatalf("version after the ending = %s, want a new one", v)
	}
}
