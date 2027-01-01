//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/tasks"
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
		{"cap", 2000, app.EnrichCheck{Live: true, MayEdit: true, Route: true}},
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

const (
	// answerA is the accepted answer of the distill route, and prefixA its stored prefix.
	answerA = `{"context":"Tea rules for the Berlin office.","statements":[{"type":"requirement","text":"Order tea before Friday."}]}`
	prefixA = "Tea rules for the Berlin office.\nrequirement: Order tea before Friday."
)

// gatewayReply is one answer of the stand-in gateway.
type gatewayReply struct {
	status int
	body   string
}

func chatReply(answer string) gatewayReply {
	raw, _ := json.Marshal(map[string]string{"text": answer})
	return gatewayReply{http.StatusOK, string(raw)}
}

// scoutStub takes the scout job that every save queues.
type scoutStub struct {
	river.WorkerDefaults[tasks.ScoutJobArgs]
}

func (scoutStub) Work(context.Context, *river.Job[tasks.ScoutJobArgs]) error { return nil }

// enrichRig runs the enrichment job on a real River client. The real
// knowledge gateway client talks to a stand-in gateway.
type enrichRig struct {
	slice   time.Duration
	noModel bool
	chat    func(n int, prompt string) gatewayReply // nil answers A; n counts from 1
	embed   func(n int) gatewayReply                // nil answers a vector

	owner  *pgxpool.Pool
	store  postgres.Store
	folder string

	mu             sync.Mutex
	prompts, texts []string
	log            bytes.Buffer
}

// Write keeps the worker's log lines.
func (r *enrichRig) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.log.Write(p)
}

func (r *enrichRig) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	var in struct {
		Route, System, Prompt string
		Inputs                []string
	}
	err := json.NewDecoder(req.Body).Decode(&in)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out gatewayReply
	switch {
	case err != nil:
		out = gatewayReply{http.StatusTeapot, err.Error()}
	case strings.HasSuffix(req.URL.Path, "/Embed"):
		r.texts = append(r.texts, in.Inputs...)
		out = gatewayReply{http.StatusOK, `{"model":"model-a","vectors":[` + axisText(5) + `]}`}
		if r.embed != nil {
			out = r.embed(len(r.texts))
		}
	default:
		r.prompts = append(r.prompts, in.Prompt)
		out = chatReply(answerA)
		if in.Route != app.DistillRoute || !strings.HasPrefix(in.System, "You write search context for one passage of a document.") {
			out = gatewayReply{http.StatusTeapot, "wrong route or system text"}
		} else if r.chat != nil {
			out = r.chat(len(r.prompts), in.Prompt)
		}
	}
	if out.status == http.StatusTemporaryRedirect {
		w.Header().Set("Location", req.URL.Path)
	}
	w.WriteHeader(out.status)
	_, _ = w.Write([]byte(out.body))
}

func (r *enrichRig) start(t *testing.T) *enrichRig {
	t.Helper()
	r.open(t)()
	return r
}

// open returns the worker start so tests can inspect or retire queued jobs first.
func (r *enrichRig) open(t *testing.T) func() {
	t.Helper()
	r.owner = up(t)
	if err := brainops.MigrateAll(t.Context(), r.owner); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO gateway.routes (name, capability, installed) VALUES ($1, 'chat', true)`, app.DistillRoute)
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	key := svcsig.KeyPrefix + svcsig.AudienceGateway + "_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	client, err := knowledge.OpenEmbedder(server.URL, key, true, "")
	if err != nil {
		t.Fatal(err)
	}
	pool := pgtest.App(t, r.owner)
	r.store = postgres.Store{Pool: pool, SharedRoute: gateway.SharedChatRoute}
	deps := app.EnrichDeps{
		Store:  &r.store, // its enqueuer opens below, with this worker
		Model:  client,
		Access: func(context.Context, string) (app.Access, bool, error) { return ownerAccess, true, nil },
		Slice:  r.slice,
		Log:    slog.New(slog.NewJSONHandler(r, nil)),
	}
	if r.noModel {
		deps.Model = nil
	}
	workers := river.NewWorkers()
	river.AddWorker(workers, scoutStub{})
	app.AddEnrichWorker(workers, deps)
	work, err := jobs.Open(pool, jobs.WithWorkers(workers), jobs.WithQueue(app.EnrichQueue, app.EnrichWorkers))
	if err != nil {
		t.Fatal(err)
	}
	r.store.Enqueuer = work
	if r.folder, err = app.CreateFolder(t.Context(), r.store, ownerAccess, "Tea"); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := work.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = work.Stop(ctx)
		})
	}
}

func (r *enrichRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.owner.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (r *enrichRig) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.owner.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// calls are the chat and embed calls so far.
func (r *enrichRig) calls() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.prompts), len(r.texts)
}

// warned fails unless the worker logged exactly these early endings, each
// with the ids of the run and no source text.
func (r *enrichRig) warned(t *testing.T, id, run string, want ...string) {
	t.Helper()
	r.mu.Lock()
	log := r.log.String()
	r.mu.Unlock()
	var got []string
	for line := range strings.Lines(log) {
		var e struct {
			Level, Msg, Reason string
			SourceID           string `json:"source_id"`
			RunID              string `json:"run_id"`
			Seq, Attempt       int
			Status             int
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e.Level != "WARN" || e.Msg != "knowledge enrichment ended early" || e.SourceID != id || e.RunID != run {
			t.Errorf("log line = %s, want the early ending of source %s run %s", line, id, run)
		}
		got = append(got, fmt.Sprintf("%s seq %d attempt %d status %d", e.Reason, e.Seq, e.Attempt, e.Status))
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("endings = %q, want %q", got, want)
	}
	for _, secret := range []string{"part0", "part1", "Guide", "Berlin"} {
		if strings.Contains(log, secret) {
			t.Errorf("log holds %q:\n%s", secret, log)
		}
	}
}

// enrichJob is one knowledge_enrich row.
type enrichJob struct {
	User, Source, Run string
	FromSeq, Attempt  int
	State             string
}

func (r *enrichRig) jobs(t *testing.T) []enrichJob {
	t.Helper()
	rows, err := r.owner.Query(t.Context(), `
		SELECT args->>'user_id', args->>'source_id', args->>'run_id', (args->>'from_seq')::int, attempt, state::text
		FROM platform.river_job WHERE kind = 'knowledge_enrich' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[enrichJob])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// tried waits until the newest job has ended its nth attempt.
func (r *enrichRig) tried(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		got := r.jobs(t)
		if len(got) > 0 {
			if job := got[len(got)-1]; job.Attempt == n && job.State != "running" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs = %+v, want attempt %d to end", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// hurry runs a job that waits for its next attempt now.
func (r *enrichRig) hurry(t *testing.T) {
	t.Helper()
	r.exec(t, `
		UPDATE platform.river_job SET state = 'available', scheduled_at = now()
		WHERE kind = 'knowledge_enrich' AND state IN ('available', 'retryable') AND scheduled_at > now()`)
}

// settled waits until every enrichment job is completed, without the wait
// between attempts, and returns the jobs.
func (r *enrichRig) settled(t *testing.T) []enrichJob {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := r.jobs(t)
		left := len(got) == 0
		for _, job := range got {
			left = left || job.State != "completed"
		}
		if !left {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs = %+v, want all completed", got)
		}
		r.hurry(t)
		time.Sleep(20 * time.Millisecond)
	}
}

// prefixes are the stored prefixes in order of seq.
func (r *enrichRig) prefixes(t *testing.T, id string) []string {
	t.Helper()
	rows, err := r.owner.Query(t.Context(), `SELECT context_prefix FROM knowledge.chunks WHERE source_id = $1::uuid ORDER BY seq`, id)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// ended fails unless the source is ready with no run and holds these prefixes.
func (r *enrichRig) ended(t *testing.T, id string, prefixes ...string) {
	t.Helper()
	if row := runRows(t, r.owner, id)[id]; row.Status != "ready" || row.Run != "" {
		t.Errorf("source = %s run %q, want ready with no run", row.Status, row.Run)
	}
	if got := r.prefixes(t, id); !reflect.DeepEqual(got, prefixes) {
		t.Errorf("prefixes = %q, want %q", got, prefixes)
	}
}

// sections is a body of n chunks, each on its own heading.
func sections(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "# Part %d\n%s\n", i, longSection(fmt.Sprintf("part%d", i), 1700))
	}
	return b.String()
}

// add saves a new source as the owner and returns its id.
func (r *enrichRig) add(t *testing.T, body string, chunks int) string {
	t.Helper()
	got, err := app.Ingest(t.Context(), r.store, ownerAccess, nil, nil, app.Draft{FolderID: r.folder, Title: "Guide", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "indexing" || got.Chunks != chunks {
		t.Fatalf("save = %+v, want indexing with %d chunks", got, chunks)
	}
	return got.ID
}

// UPM-330 1.c.
func TestSaveWithoutGatewayStaysReady(t *testing.T) {
	r := (&enrichRig{}).start(t)
	store := r.store
	store.SharedRoute = nil
	got, err := app.Ingest(t.Context(), store, ownerAccess, nil, nil, app.Draft{FolderID: r.folder, Title: "Guide", Body: "Ada prefers oolong tea."})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "ready" || runRows(t, r.owner, got.ID)[got.ID].Status != "ready" {
		t.Errorf("save = %+v, want ready", got)
	}
	if enrich, scout := len(r.jobs(t)), r.count(t, `SELECT count(*) FROM platform.river_job WHERE kind = 'tasks_proposal_scout'`); enrich != 0 || scout != 1 {
		t.Errorf("enrich, scout jobs = %d, %d, want 0, 1", enrich, scout)
	}
}

// UPM-330 3.b.
func TestSaveRollsBackWithItsJob(t *testing.T) {
	r := (&enrichRig{}).start(t)
	r.refuseJobs(t, 0)
	_, err := app.Ingest(t.Context(), r.store, ownerAccess, nil, nil, app.Draft{FolderID: r.folder, Title: "Guide", Body: "Ada prefers oolong tea."})
	if err == nil || !strings.Contains(err.Error(), "no enrichment today") {
		t.Errorf("save = %v, want the refused insert", err)
	}
	if sources, queued := r.count(t, `SELECT count(*) FROM knowledge.sources`), r.count(t, `SELECT count(*) FROM platform.river_job WHERE kind IN ('knowledge_enrich', 'tasks_proposal_scout')`); sources != 0 || queued != 0 {
		t.Errorf("sources, jobs = %d, %d, want 0, 0", sources, queued)
	}
}

// refuseJobs makes the database refuse every enrichment job from that seq on.
func (r *enrichRig) refuseJobs(t *testing.T, fromSeq int) {
	t.Helper()
	r.exec(t, `
		CREATE FUNCTION public.refuse_enrich() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'no enrichment today'; END $$`)
	r.exec(t, fmt.Sprintf(`
		CREATE TRIGGER refuse_enrich BEFORE INSERT ON platform.river_job FOR EACH ROW
		WHEN (NEW.kind = 'knowledge_enrich' AND (NEW.args->>'from_seq')::int >= %d)
		EXECUTE FUNCTION public.refuse_enrich()`, fromSeq))
}

// UPM-330 4.d.
func TestEnrichEndsWithoutAGateway(t *testing.T) {
	r := (&enrichRig{slice: time.Minute, noModel: true}).start(t)
	id := r.add(t, "Ada prefers oolong tea.", 1)
	got := r.settled(t)
	if len(got) != 1 || got[0].Attempt != 1 {
		t.Fatalf("jobs = %+v, want one in one attempt", got)
	}
	r.ended(t, id, "")
	r.warned(t, id, got[0].Run, "gateway seq 0 attempt 1 status 0")
}

// UPM-330 8.c.
func TestEnrichUnstoredSkipIsBounded(t *testing.T) {
	t.Run("next slice", func(t *testing.T) {
		r := (&enrichRig{slice: time.Minute, chat: func(int, string) gatewayReply { return chatReply("{") }}).start(t)
		r.refuseJobs(t, 1)
		id := r.add(t, sections(2), 2)
		for try := 1; try <= 4; try++ {
			r.tried(t, try)
			if status := runRows(t, r.owner, id)[id].Status; status != "indexing" {
				t.Fatalf("after try %d the source is %s, want indexing", try, status)
			}
			r.hurry(t)
		}
		got := r.settled(t)
		if chats, _ := r.calls(); len(got) != 1 || got[0].Attempt != 5 || chats != 10 {
			t.Errorf("jobs = %+v with %d chats, want one job, 5 attempts, 10 chats", got, chats)
		}
		r.ended(t, id, "", "")
		r.warned(t, id, got[0].Run, "tries seq 0 attempt 5 status 0")
	})
	t.Run("ending", func(t *testing.T) {
		r := (&enrichRig{slice: time.Minute, chat: func(int, string) gatewayReply { return chatReply("{") }}).start(t)
		r.exec(t, `CREATE SEQUENCE public.endings`)
		r.exec(t, `
			CREATE FUNCTION public.refuse_first_ending() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
			  IF nextval('public.endings') = 1 THEN RAISE EXCEPTION 'no ending yet'; END IF;
			  RETURN NEW;
			END $$`)
		r.exec(t, `
			CREATE TRIGGER refuse_first_ending BEFORE UPDATE ON knowledge.sources FOR EACH ROW
			WHEN (OLD.status = 'indexing' AND NEW.status = 'ready') EXECUTE FUNCTION public.refuse_first_ending()`)
		id := r.add(t, "Ada prefers oolong tea.", 1)
		r.tried(t, 1)
		if status := runRows(t, r.owner, id)[id].Status; status != "indexing" {
			t.Fatalf("after the refused ending the source is %s, want indexing", status)
		}
		got := r.settled(t)
		if chats, _ := r.calls(); len(got) != 1 || got[0].Attempt != 2 || chats != 4 {
			t.Errorf("jobs = %+v with %d chats, want one job, 2 attempts, 4 chats", got, chats)
		}
		r.ended(t, id, "")
		r.warned(t, id, got[0].Run)
	})
}

// UPM-330 15.a.
func TestEnrichGivesUp(t *testing.T) {
	first := ""
	r := (&enrichRig{slice: time.Minute, chat: func(_ int, prompt string) gatewayReply {
		if first == "" {
			first = prompt
		}
		if prompt == first {
			return chatReply(answerA)
		}
		return gatewayReply{http.StatusTooManyRequests, `{"error":"limit"}`}
	}}).start(t)
	id := r.add(t, sections(2), 2)
	got := r.settled(t)
	if chats, embeds := r.calls(); len(got) != 1 || got[0].Attempt != 5 || chats != 6 || embeds != 1 {
		t.Errorf("jobs = %+v with %d chats and %d embeds, want one job, 5 attempts, 6 chats, 1 embed", got, chats, embeds)
	}
	r.ended(t, id, prefixA, "")
	r.warned(t, id, got[0].Run, "tries seq 1 attempt 5 status 429")
}

// UPM-330 15.b.
func TestEnrichPermanentRefusal(t *testing.T) {
	refuse := func(status int) func(int, string) gatewayReply {
		return func(int, string) gatewayReply { return gatewayReply{status, `{"error":"no"}`} }
	}
	for _, tc := range []struct {
		name                    string
		chat                    func(int, string) gatewayReply
		embed                   func(int) gatewayReply
		attempts, chats, embeds int
		prefix, warn            string
	}{
		{"403", refuse(403), nil, 1, 1, 0, "", "refused seq 0 attempt 1 status 403"},
		{"307", refuse(307), nil, 1, 1, 0, "", "refused seq 0 attempt 1 status 307"},
		{"not the gateway's JSON", func(n int, _ string) gatewayReply {
			if n == 1 {
				return gatewayReply{http.StatusOK, "{"}
			}
			return chatReply(answerA)
		}, nil, 2, 2, 1, prefixA, ""},
		{"second embed", nil, func(n int) gatewayReply {
			return gatewayReply{map[int]int{1: 500, 2: 403}[n], `{"error":"no"}`}
		}, 1, 1, 2, "", "refused seq 0 attempt 1 status 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := (&enrichRig{slice: time.Minute, chat: tc.chat, embed: tc.embed}).start(t)
			id := r.add(t, "Ada prefers oolong tea.", 1)
			got := r.settled(t)
			if chats, embeds := r.calls(); len(got) != 1 || got[0].Attempt != tc.attempts || chats != tc.chats || embeds != tc.embeds {
				t.Errorf("jobs = %+v with %d chats and %d embeds, want one job, %d attempts, %d chats, %d embeds",
					got, chats, embeds, tc.attempts, tc.chats, tc.embeds)
			}
			r.ended(t, id, tc.prefix)
			var want []string
			if tc.warn != "" {
				want = []string{tc.warn}
			}
			r.warned(t, id, got[0].Run, want...)
		})
	}
}

// UPM-330 15.c.
func TestEnrichSlices(t *testing.T) {
	r := (&enrichRig{slice: 0}).start(t)
	id := r.add(t, sections(3), 3)
	got := r.settled(t)
	if len(got) != 3 || got[0].Run == "" {
		t.Fatalf("jobs = %+v, want 3 of one run", got)
	}
	for seq, job := range got {
		if want := (enrichJob{ownerUser, id, got[0].Run, seq, 1, "completed"}); job != want {
			t.Errorf("job %d = %+v, want %+v", seq, job, want)
		}
	}
	r.ended(t, id, prefixA, prefixA, prefixA)
	r.warned(t, id, got[0].Run)
}

type recordedJobs []river.JobArgs

func (q *recordedJobs) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, _ *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	*q = append(*q, args)
	return &rivertype.JobInsertResult{}, nil
}

// UPM-330 6.c.
func TestReingestStartsByRole(t *testing.T) {
	w, folder := enrichWorld(t)
	id := readySource(t, w.store, folder, "Guide", teaText)
	var queued recordedJobs
	store := w.store
	store.Enqueuer = &queued
	store.SharedRoute = func(context.Context, pgx.Tx, string) (bool, error) { return true, nil }
	h := sourceHandler(store)
	h.Access = func(req *http.Request) (app.Access, bool) { return w.person(t, req.Header.Get("X-Role")), true }
	mux := http.NewServeMux()
	h.Mount(mux, nil)
	for _, tc := range []struct {
		who  string
		code int
	}{{"viewer", 403}, {"member", 404}, {"manager", 200}, {"admin", 404}} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, w.request(tc.who, http.MethodPost, "/api/knowledge/folders/"+folder+"/sources/"+id+"/reingest", ""))
		if rec.Code != tc.code || (tc.code == 200 && rec.Body.String() != reingestBody(id, "indexing")) {
			t.Errorf("%s: reingest = %d %s, want %d", tc.who, rec.Code, rec.Body, tc.code)
		}
	}
	row := runRows(t, w.owner, id)[id]
	want := recordedJobs{app.EnrichJobArgs{UserID: w.ids["manager"], SourceID: id, RunID: row.Run}}
	if row.Status != "indexing" || row.Run == "" || !reflect.DeepEqual(queued, want) {
		t.Errorf("source %+v jobs %+v, want indexing and %+v", row, queued, want)
	}
}

// UPM-330 9.a.
func TestEnrichHoldsNoLockDuringACall(t *testing.T) {
	r := &enrichRig{}
	lock := func() {
		tx, err := r.owner.Begin(t.Context())
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = tx.Rollback(t.Context()) }()
		if _, err := tx.Exec(t.Context(), `LOCK TABLE knowledge.sources, knowledge.chunks IN ACCESS EXCLUSIVE MODE NOWAIT`); err != nil {
			t.Error(err)
		}
	}
	r.chat = func(int, string) gatewayReply {
		lock()
		return chatReply(answerA)
	}
	r.embed = func(int) gatewayReply {
		lock()
		return gatewayReply{200, `{"model":"model-a","vectors":[` + axisText(5) + `]}`}
	}
	r.start(t)
	id := r.add(t, teaText, 1)
	r.settled(t)
	r.ended(t, id, prefixA)
	if chats, embeds := r.calls(); chats != 1 || embeds != 1 {
		t.Errorf("chats, embeds = %d, %d, want one each", chats, embeds)
	}
}

func reingestBody(id, status string) string {
	switch status {
	case "pending":
		return `{"id":"` + id + `","status":"pending"}` + "\n"
	case "refused":
		return `{"error":"the knowledge input was refused"}` + "\n"
	default:
		return `{"chunks":0,"id":"` + id + `","revision":1,"status":"` + status + `"}` + "\n"
	}
}

// reingest posts through the audit middleware and leaves any URL worker to the caller.
func (r *enrichRig) reingest(store app.ReingestStore, id string) (*httptest.ResponseRecorder, func()) {
	var worker func()
	h := sourceHandler(store)
	h.Access = func(req *http.Request) (app.Access, bool) {
		audit.WithActor(req.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
		return ownerAccess, true
	}
	h.Fetcher = staticFetch{ctype: "text/plain", body: []byte(teaText)}
	h.Converter = app.PassThroughText{}
	h.AfterAccept = func(fn func()) { worker = fn }
	mux := http.NewServeMux()
	h.Mount(mux, nil)
	served := audit.Middleware(audit.Routes(), mux, r.store.Pool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)
	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/knowledge/folders/"+r.folder+"/sources/"+id+"/reingest", nil))
	return rec, worker
}

func wantReingest(t *testing.T, rec *httptest.ResponseRecorder, id string, code int, status string) {
	t.Helper()
	if body := reingestBody(id, status); rec.Code != code || rec.Body.String() != body {
		t.Fatalf("reingest = %d %s, want %d %s", rec.Code, rec.Body, code, body)
	}
}

func (r *enrichRig) ready(t *testing.T, kind string) string {
	t.Helper()
	store := r.store
	store.SharedRoute = nil
	if kind == "url" {
		folder, id := readyAsyncSource(t, store, kind)
		r.folder = folder
		return id
	}
	return readySource(t, store, r.folder, "Guide", teaText)
}

// UPM-330 16.b.
func TestReingestQueuesMissingPrefixes(t *testing.T) {
	for _, status := range []string{"indexing", "ready"} {
		t.Run(status, func(t *testing.T) {
			r := &enrichRig{}
			r.open(t)
			id := r.ready(t, "markdown")
			if status == "ready" {
				r.exec(t, `UPDATE knowledge.chunks SET context_prefix = $2 WHERE source_id = $1::uuid`, id, prefixA)
			}
			before := runRows(t, r.owner, id)[id]
			rec, _ := r.reingest(r.store, id)
			wantReingest(t, rec, id, 200, status)
			row := runRows(t, r.owner, id)[id]
			if row.Status != status || row.UpdatedAt != before.UpdatedAt {
				t.Errorf("source = %+v, want %s at %s", row, status, before.UpdatedAt)
			}
			events, jobs := reingestEvents(t, r.owner, id), r.jobs(t)
			if status == "ready" {
				if row.Run != "" || len(jobs) != 0 || len(events) != 0 {
					t.Errorf("run %q, jobs %+v, events %v, want none", row.Run, jobs, events)
				}
			} else if row.Run == "" || len(jobs) != 1 || jobs[0].Run != row.Run || !reflect.DeepEqual(events, []string{"success ready indexing"}) {
				t.Errorf("run %q, jobs %+v, events %v, want one job and one ready to indexing event", row.Run, jobs, events)
			}
		})
	}
}

// UPM-330 18.a.
func TestEnrichCap(t *testing.T) {
	r := &enrichRig{}
	r.open(t)
	id := r.ready(t, "markdown")
	r.exec(t, `UPDATE knowledge.chunks SET context_prefix = 'p' WHERE source_id = $1::uuid`, id)
	r.exec(t, `INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, context_prefix)
		SELECT $1::uuid, $2::uuid, 1, n, 'chunk ' || n, CASE WHEN n < 2000 THEN 'p' ELSE '' END
		FROM generate_series(1, 2000) AS n`, id, r.folder)
	rec, _ := r.reingest(r.store, id)
	wantReingest(t, rec, id, 200, "ready")
	if row, jobs := runRows(t, r.owner, id)[id], r.jobs(t); row.Status != "ready" || row.Run != "" || len(jobs) != 0 {
		t.Errorf("source %+v jobs %+v, want ready without a run or job", row, jobs)
	}
}

// UPM-330 16.c and 16.g.
func TestReingestReplacesTheRun(t *testing.T) {
	for _, kind := range []string{"markdown", "url", "route gone"} {
		t.Run(kind, func(t *testing.T) {
			hit, release := make(chan struct{}), make(chan struct{})
			r := (&enrichRig{chat: func(n int, _ string) gatewayReply {
				if n == 1 {
					close(hit)
					<-release
					return chatReply(`{"context":"Old.","statements":[]}`)
				}
				return chatReply(answerA)
			}}).start(t)
			free := sync.OnceFunc(func() { close(release) })
			defer free()
			var id string
			if kind == "url" {
				r.folder, id = readyAsyncSource(t, r.store, kind)
			} else {
				id = r.add(t, teaText, 1)
			}
			select {
			case <-hit:
			case <-time.After(10 * time.Second):
				t.Fatal("first chat did not start")
			}
			old := runRows(t, r.owner, id)[id]
			code, status := 200, "indexing"
			switch kind {
			case "url":
				code, status = 202, "pending"
			case "route gone":
				r.exec(t, `DELETE FROM gateway.routes WHERE name = 'knowledge-distill'`)
				status = "ready"
			}
			rec, worker := r.reingest(r.store, id)
			wantReingest(t, rec, id, code, status)
			if kind == "url" {
				if row := runRows(t, r.owner, id)[id]; row.Status != "pending" || row.Run != "" || worker == nil {
					t.Fatalf("source %+v, want pending without a run and a URL worker", row)
				}
				worker()
			}
			if got := reingestEvents(t, r.owner, id); !reflect.DeepEqual(got, []string{"success indexing " + status}) {
				t.Errorf("events = %v, want one from indexing to %s", got, status)
			}
			row, jobs := runRows(t, r.owner, id)[id], r.jobs(t)
			if old.Run == "" || len(jobs) == 0 || jobs[0].Run != old.Run {
				t.Fatalf("first run %q, jobs %+v", old.Run, jobs)
			}
			want, prefix := 2, prefixA
			if kind == "route gone" {
				want, prefix = 1, ""
				if len(jobs) != 1 || row.Status != "ready" || row.Run != "" {
					t.Errorf("source %+v, jobs %+v, want ready without a new job", row, jobs)
				}
			} else if row.Status != "indexing" || row.Run == "" || row.Run == old.Run || len(jobs) != 2 || jobs[1].Run != row.Run {
				t.Errorf("source %+v, jobs %+v, want indexing on a second run", row, jobs)
			}
			free()
			r.settled(t)
			r.ended(t, id, prefix)
			if chats, embeds := r.calls(); chats != want || embeds != want-1 {
				t.Errorf("chats, embeds = %d, %d, want %d, %d", chats, embeds, want, want-1)
			}
		})
	}
}

// UPM-330 16.d and 16.h.
func TestReingestRefusesAStaleRun(t *testing.T) {
	for _, kind := range []string{"markdown", "url"} {
		for _, change := range []string{"start", "end"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				r := &enrichRig{}
				r.open(t)
				id := r.ready(t, kind)
				var before runRow
				var jobs []enrichJob
				if change == "end" {
					startRun(t, r.owner, id)
				}
				raced := afterView{Store: r.store, hook: func() {
					if change == "start" {
						rec, worker := r.reingest(r.store, id)
						if kind == "url" {
							wantReingest(t, rec, id, 202, "pending")
							worker()
						} else {
							wantReingest(t, rec, id, 200, "indexing")
						}
					} else {
						run := runRows(t, r.owner, id)[id].Run
						if err := r.store.FinishEnrichment(t.Context(), id, run); err != nil {
							t.Fatal(err)
						}
					}
					before, jobs = runRows(t, r.owner, id)[id], r.jobs(t)
					if change == "start" && (before.Run == "" || len(jobs) != 1 || jobs[0].Run != before.Run) {
						t.Fatalf("hook left %+v, jobs %+v, want a new run and job", before, jobs)
					}
					if change == "end" && (before.Status != "ready" || before.Run != "") {
						t.Fatalf("hook left %+v, want ready without a run", before)
					}
				}}
				rec, worker := r.reingest(raced, id)
				wantReingest(t, rec, id, 400, "refused")
				if got := runRows(t, r.owner, id)[id]; got != before || worker != nil || !reflect.DeepEqual(r.jobs(t), jobs) {
					t.Errorf("source %+v, jobs %+v, want %+v, %+v with no worker", got, r.jobs(t), before, jobs)
				}
			})
		}
	}
}

// UPM-330 16.i.
func TestReingestWaitsForAChunkWrite(t *testing.T) {
	for _, kind := range []string{"markdown", "url"} {
		t.Run(kind, func(t *testing.T) {
			r := &enrichRig{}
			r.open(t)
			id := r.ready(t, kind)
			old := startRun(t, r.owner, id)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := r.owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(t.Context()) }()
			var pid int32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM knowledge.sources WHERE id = $1::uuid FOR SHARE`, id).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec, _ := r.reingest(r.store, id)
				done <- rec
			}()
			for {
				blocked, err := pgtest.BlockedBy(ctx, r.owner, pid)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case rec := <-done:
					t.Fatalf("reingest finished before the lock was released: %d %s", rec.Code, rec.Body)
				default:
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			rec := <-done
			row := runRows(t, r.owner, id)[id]
			if kind == "url" {
				wantReingest(t, rec, id, 202, "pending")
				if row.Status != "pending" || row.Run != "" {
					t.Errorf("source %+v, want pending with no run", row)
				}
			} else {
				wantReingest(t, rec, id, 200, "indexing")
				if row.Status != "indexing" || row.Run == "" || row.Run == old {
					t.Errorf("source %+v, want a new run after %s", row, old)
				}
			}
		})
	}
}

// UPM-330 16.f.
func TestReingestRecoversALostJob(t *testing.T) {
	for _, state := range []string{"deleted", "discarded", "canceled"} {
		t.Run(state, func(t *testing.T) {
			r := &enrichRig{slice: app.EnrichSlice}
			start := r.open(t)
			id := r.add(t, sections(2), 2)
			old := runRows(t, r.owner, id)[id].Run
			switch state {
			case "deleted":
				r.exec(t, `DELETE FROM platform.river_job WHERE kind = 'knowledge_enrich'`)
			case "canceled":
				// River spells the cancellation state differently from the project's US English.
				r.exec(t, `UPDATE platform.river_job SET finalized_at = now(), state = (
					SELECT s FROM unnest(enum_range(NULL::platform.river_job_state)) AS s WHERE s::text LIKE 'cancel%'
				) WHERE kind = 'knowledge_enrich'`)
			case "discarded":
				r.exec(t, `UPDATE platform.river_job SET state = $1, finalized_at = now() WHERE kind = 'knowledge_enrich'`, state)
			}
			before := r.jobs(t)
			rec, _ := r.reingest(r.store, id)
			wantReingest(t, rec, id, 200, "indexing")
			row, jobs := runRows(t, r.owner, id)[id], r.jobs(t)
			if row.Run == "" || row.Run == old || len(jobs) != len(before)+1 || jobs[len(before)].Run != row.Run {
				t.Fatalf("source %+v, jobs %+v, want a new run and job after %s", row, jobs, old)
			}
			start()
			r.tried(t, 1)
			if got := r.jobs(t); got[len(got)-1].State != "completed" {
				t.Errorf("jobs %+v, want completed", got)
			}
			r.ended(t, id, prefixA, prefixA)
		})
	}
}
