//go:build integration

package brainops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	reindexPerson = "018f3b2c-7a10-7c4a-8e11-565000000002"
	reindexFolder = "018f3b2c-7a10-7c4a-8e11-565000000004"
	reindexSource = "018f3b2c-7a10-7c4a-8e11-565000000005"
)

// reindexEmbedder answers call n with vectors on axis n, fails the calls in
// errAt, and runs hook while a call is open.
type reindexEmbedder struct {
	errAt map[int]error
	hook  func(call int)
	calls atomic.Int32
	texts [][]string
}

func (e *reindexEmbedder) Embed(_ context.Context, texts []string) (string, [][]float32, error) {
	call := int(e.calls.Load()) + 1
	e.texts = append(e.texts, slices.Clone(texts))
	if e.hook != nil {
		e.hook(call)
	}
	defer e.calls.Add(1)
	if err := e.errAt[call]; err != nil {
		return "", nil, err
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = reindexAxis(call)
	}
	return "next", vectors, nil
}

func reindexAxis(axis int) []float32 {
	v := make([]float32, 1024)
	v[axis] = 1
	return v
}

func (e *reindexEmbedder) sizes() []int {
	sizes := make([]int, len(e.texts))
	for i, texts := range e.texts {
		sizes[i] = len(texts)
	}
	return sizes
}

// reindexWorld is a migrated database on model "old" with a target account.
func reindexWorld(t *testing.T) (*pgxpool.Pool, string) {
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
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "old")
	reindexExec(t, owner, `INSERT INTO knowledge.folders (id, owner_user_id, visibility, name) VALUES ($1::uuid, $2::uuid, 'private', 'reindex')`, reindexFolder, reindexPerson)
	reindexExec(t, owner, `
		INSERT INTO knowledge.sources (id, folder_id, title, body, sha256, revision, updated_at)
		VALUES ($1::uuid, $2::uuid, 'reindex', 'reindex', decode(repeat('ab', 32), 'hex'), 1, now())`, reindexSource, reindexFolder)
	return owner, target
}

type reindexExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func reindexExec(t *testing.T, db reindexExecer, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

const insertReindexChunk = `
	INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, context_prefix, embedding, embedding_model)
	VALUES ($1::uuid, $2::uuid, 1, $3, $4, 'About tea', $5::halfvec(1024), 'old')`

func addReindexChunk(ctx context.Context, db reindexExecer, seq int) error {
	_, err := db.Exec(ctx, insertReindexChunk, reindexSource, reindexFolder, seq, fmt.Sprintf("chunk %d", seq), reindexVector(reindexAxis(0)))
	return err
}

// seedReindexRows adds chunks, and three facts: one active, one forgotten and
// one without a vector.
func seedReindexRows(t *testing.T, owner *pgxpool.Pool, chunks int) {
	t.Helper()
	for i := range chunks {
		if err := addReindexChunk(t.Context(), owner, i); err != nil {
			t.Fatal(err)
		}
	}
	for i, vector := range []any{reindexVector(reindexAxis(0)), reindexVector(reindexAxis(0)), nil} {
		model := "old"
		if vector == nil {
			model = ""
		}
		reindexExec(t, owner, `
			INSERT INTO memory.facts (user_id, trust, claim, claim_hash, valid_from, invalid_at, last_confirmed_at, embedding, embedding_model, source_kind, source_id, source_seq, created_at)
			VALUES ($1::uuid, 'user', $2, sha256(convert_to($2, 'UTF8')), now(), CASE WHEN $3 THEN now() END, now(), $4::halfvec(1024), $5, 'person', $1::uuid, 0, now())`,
			reindexPerson, fmt.Sprintf("fact %d", i), i == 1, vector, model)
	}
}

func startReindexRun(t *testing.T, owner *pgxpool.Pool, account string, progress time.Time) {
	t.Helper()
	reindexExec(t, owner, `
		INSERT INTO gateway.embedding_reindex (run_id, account_id, model, state, started_by, started_at, progress_at)
		VALUES (uuidv7(), $1::uuid, 'next', 'running', $2::uuid, $3, $3)`, account, reindexPerson, progress)
}

// reindexState is everything a run may change.
type reindexState struct {
	State, Error, Account, Model        string
	Done, Total, OldRows, NewRows, Bare int
	Staged, Events                      int
}

func readReindex(t *testing.T, owner *pgxpool.Pool) reindexState {
	t.Helper()
	var s reindexState
	if err := owner.QueryRow(t.Context(), `
		WITH live AS (
			SELECT embedding_model AS model FROM knowledge.chunks
			UNION ALL SELECT embedding_model FROM memory.facts
		)
		SELECT r.state, r.error, w.embed_account_id::text, w.embed_model, r.done, r.total,
		       (SELECT count(*) FROM live WHERE model = 'old'),
		       (SELECT count(*) FROM live WHERE model = 'next'),
		       (SELECT count(*) FROM live WHERE model = ''),
		       (SELECT count(*) FROM knowledge.chunk_vectors_next) + (SELECT count(*) FROM memory.fact_vectors_next),
		       (SELECT count(*) FROM audit.pending WHERE action = 'embedding.update')
		FROM gateway.embedding_reindex AS r, identity.workspace AS w`).Scan(
		&s.State, &s.Error, &s.Account, &s.Model, &s.Done, &s.Total, &s.OldRows, &s.NewRows, &s.Bare, &s.Staged, &s.Events); err != nil {
		t.Fatal(err)
	}
	return s
}

func wantReindex(t *testing.T, owner *pgxpool.Pool, want reindexState) {
	t.Helper()
	if got := readReindex(t, owner); got != want {
		t.Fatalf("reindex = %+v\nwant      %+v", got, want)
	}
}

func tickReindex(t *testing.T, owner *pgxpool.Pool, embedder *reindexEmbedder) {
	t.Helper()
	if err := RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{Owner: owner, Embedder: embedder}); err != nil {
		t.Fatal(err)
	}
}

func gatewayStatus(call, status int) map[int]error {
	return map[int]error{call: knowledge.EmbedError{Status: status}}
}

// waitReindex polls until ok, for the two sides of a race to overlap.
func waitReindex(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// UPM-565 4.a: until the switch, the setting and every live vector stay.
func TestReindexKeepsOldVectors(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 70)
	startReindexRun(t, owner, target, time.Now())
	tickReindex(t, owner, &reindexEmbedder{errAt: gatewayStatus(2, 400)})
	wantReindex(t, owner, reindexState{
		State: "running", Account: pgtest.EmbedAccount, Model: "old",
		Done: 64, Total: 73, OldRows: 72, Bare: 1, Staged: 64,
	})
	store := knowledge.NewStore(pgtest.App(t, owner), nil)
	hits, err := store.Near(t.Context(), knowledge.Access{UserID: reindexPerson, Allow: "folder:view"}, knowledge.Scope{Folders: []string{reindexFolder}}, "old", reindexAxis(0), 5)
	if err != nil || len(hits) != 5 {
		t.Fatalf("old vector hits = %d %v, want 5", len(hits), err)
	}
}

// UPM-565 5.a: one tick embeds every row, then moves all of them together.
func TestReindexSwitches(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 70)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{
		State: "done", Account: target, Model: "next", Done: 73, Total: 73, NewRows: 73, Events: 1,
	})
	if got := embedder.sizes(); !slices.Equal(got, []int{64, 6, 3}) {
		t.Fatalf("batches = %v, want [64 6 3]", got)
	}
	if embedder.texts[0][0] != knowledge.EmbedText("About tea", "chunk 0") || embedder.texts[0][0] == "chunk 0" {
		t.Fatalf("first text = %q, want the prefix and the body", embedder.texts[0][0])
	}
	var first, second, third int
	if err := owner.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM knowledge.chunks WHERE seq < 64 AND embedding = $1::halfvec(1024)),
		       (SELECT count(*) FROM knowledge.chunks WHERE seq >= 64 AND embedding = $2::halfvec(1024)),
		       (SELECT count(*) FROM memory.facts WHERE embedding = $3::halfvec(1024))`,
		reindexVector(reindexAxis(1)), reindexVector(reindexAxis(2)), reindexVector(reindexAxis(3))).Scan(&first, &second, &third); err != nil {
		t.Fatal(err)
	}
	if first != 64 || second != 6 || third != 3 {
		t.Fatalf("rows with their own new vector = %d %d %d, want 64 6 3", first, second, third)
	}
	var credential string
	var raw []byte
	if err := owner.QueryRow(t.Context(), `SELECT credential_type, changes FROM audit.pending WHERE action = 'embedding.update'`).Scan(&credential, &raw); err != nil {
		t.Fatal(err)
	}
	var changes, want any
	if err := json.Unmarshal(raw, &changes); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"fields":["account_id","model"],"values":{"account_id":{"from":"`+pgtest.EmbedAccount+`","to":"`+target+`"},"model":{"from":"old","to":"next"}}}`), &want); err != nil {
		t.Fatal(err)
	}
	if credential != "service" || fmt.Sprint(changes) != fmt.Sprint(want) {
		t.Fatalf("event = %s %s, want service %v", credential, raw, want)
	}
}

// UPM-565 5.b: a chunk saved after the last batch was read is embedded too.
func TestReindexCoversLateRows(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{}
	embedder.hook = func(call int) {
		if call == 2 {
			if err := addReindexChunk(t.Context(), owner, 1); err != nil {
				t.Error(err)
			}
		}
	}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 5, Total: 5, NewRows: 5, Events: 1})
	if got := embedder.sizes(); !slices.Equal(got, []int{1, 3, 1}) {
		t.Fatalf("batches = %v, want [1 3 1]", got)
	}
}

// UPM-565 5.c: a writer and the switch, each holding its lock first.
func TestReindexSwitchAndWriter(t *testing.T) {
	pgtest.BothOrders(t, map[string]func(*testing.T){
		// The writer is open when the switch tries: nothing changes until it
		// commits, then its row is embedded and the switch goes through.
		"child-first": func(t *testing.T) {
			owner, target := reindexWorld(t)
			seedReindexRows(t, owner, 1)
			startReindexRun(t, owner, target, time.Now())
			writer, err := owner.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback(t.Context()) }()
			if err := addReindexChunk(t.Context(), writer, 1); err != nil {
				t.Fatal(err)
			}
			embedder := &reindexEmbedder{}
			tick := make(chan error, 1)
			go func() {
				tick <- RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{Owner: owner, Embedder: embedder})
			}()
			waitReindex(t, "every visible row is staged", func() bool { return readReindex(t, owner).Staged == 4 })
			select {
			case err := <-tick:
				t.Fatalf("the tick ended with %v while the writer was open", err)
			case <-time.After(300 * time.Millisecond):
			}
			wantReindex(t, owner, reindexState{
				State: "running", Account: pgtest.EmbedAccount, Model: "old", Done: 4, Total: 4, OldRows: 3, Bare: 1, Staged: 4,
			})
			if err := writer.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-tick; err != nil {
				t.Fatal(err)
			}
			wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 5, Total: 5, NewRows: 5, Events: 1})
		},
		// The switch holds the tables: the writer waits, then its old vector
		// is refused. A lock on the setting row holds the switch in place.
		"end-first": func(t *testing.T) {
			owner, target := reindexWorld(t)
			seedReindexRows(t, owner, 1)
			startReindexRun(t, owner, target, time.Now())
			gate, err := owner.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback(t.Context()) }()
			var gatePID int32
			if err := gate.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM identity.workspace WHERE id FOR UPDATE`).Scan(&gatePID); err != nil {
				t.Fatal(err)
			}
			tick := make(chan error, 1)
			go func() {
				tick <- RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{Owner: owner, Embedder: &reindexEmbedder{}})
			}()
			blocked := func(pid int32) func() bool {
				return func() bool {
					ok, err := pgtest.BlockedBy(t.Context(), owner, pid)
					if err != nil {
						t.Fatal(err)
					}
					return ok
				}
			}
			waitReindex(t, "the switch waits on the setting row", blocked(gatePID))
			var switchPID int32
			if err := owner.QueryRow(t.Context(), `SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, gatePID).Scan(&switchPID); err != nil {
				t.Fatal(err)
			}
			write := make(chan error, 1)
			go func() { write <- addReindexChunk(t.Context(), owner, 1) }()
			waitReindex(t, "the writer waits on the switch", blocked(switchPID))
			if err := gate.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-tick; err != nil {
				t.Fatal(err)
			}
			var pgErr *pgconn.PgError
			if err := <-write; !errors.As(err, &pgErr) || pgErr.ConstraintName != "one_embedding_model" {
				t.Fatalf("write = %v, want one_embedding_model", err)
			}
			wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 4, Total: 4, NewRows: 4, Events: 1})
		},
	})
}

// UPM-565 5.b: the switch counts the rows again under its lock, so a row saved
// after the last read stops it.
func TestReindexSwitchCountsUnderTheLock(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	run, found, err := reindexRunning(t.Context(), owner)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if err := switchEmbeddingReindex(t.Context(), EmbeddingReindexDeps{Owner: owner}, run, time.Now()); err != nil {
		t.Fatal(err)
	}
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", OldRows: 3, Bare: 1})
}

// UPM-565: a very long fact is cut, so the provider cannot refuse it forever.
func TestReindexCutsLongFacts(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 0)
	reindexExec(t, owner, `UPDATE memory.facts SET claim = repeat('é', 100000) WHERE claim = 'fact 0'`)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{}
	tickReindex(t, owner, embedder)
	if len(embedder.texts) != 1 || !slices.Contains(embedder.texts[0], strings.Repeat("é", 4000)) {
		t.Fatalf("batches = %v, want one with the first 4000 letters of the long fact", embedder.sizes())
	}
	wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 3, Total: 3, NewRows: 3, Events: 1})
}

// UPM-565: a vector of deleted text never lands on the text that replaced it
// under the same key.
func TestReindexDropsReplacedText(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{hook: func(int) {
		if _, err := owner.Exec(t.Context(), `UPDATE knowledge.chunks SET body = 'other text'`); err != nil {
			t.Error(err)
		}
	}}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", Total: 4, OldRows: 3, Bare: 1})
}

// UPM-565: failing a run never waits on an open deletion.
func TestReindexFailsDuringADeletion(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	tickReindex(t, owner, &reindexEmbedder{errAt: gatewayStatus(2, 400)})
	deletion, err := owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(t.Context()) }()
	reindexExec(t, deletion, `DELETE FROM knowledge.chunks`)
	soon, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := RunEmbeddingReindex(soon, EmbeddingReindexDeps{Owner: owner, Embedder: &reindexEmbedder{errAt: gatewayStatus(1, 403)}}); err != nil {
		t.Fatal(err)
	}
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantReindex(t, owner, reindexState{State: "failed", Error: "The new embedding account can no longer be used.", Account: pgtest.EmbedAccount, Model: "old", Done: 1, Total: 4, OldRows: 2, Bare: 1})
}

// UPM-565 8.a: a batch of an older run is not stored for the run after it.
func TestReindexDropsOldRun(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{}
	embedder.hook = func(int) {
		if _, err := owner.Exec(t.Context(), `UPDATE gateway.embedding_reindex SET run_id = uuidv7()`); err != nil {
			t.Error(err)
		}
	}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", OldRows: 3, Bare: 1})
	if got := embedder.sizes(); !slices.Equal(got, []int{1}) {
		t.Fatalf("batches = %v, want [1]", got)
	}
}

// UPM-565 10.a: a refused account ends the run, tells every settings manager
// and leaves the setting and the vectors alone.
func TestReindexFails(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 70)
	startReindexRun(t, owner, target, time.Now())
	var notices []string
	if err := RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{
		Owner: owner, Embedder: &reindexEmbedder{errAt: gatewayStatus(2, 403)},
		SettingsManagers: func(context.Context) ([]string, error) { return []string{"ada", "lee"}, nil },
		Notify: func(_ context.Context, _ pgx.Tx, user, title string) error {
			notices = append(notices, user+": "+title)
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	wantReindex(t, owner, reindexState{
		State: "failed", Error: "The new embedding account can no longer be used.",
		Account: pgtest.EmbedAccount, Model: "old", Done: 64, Total: 73, OldRows: 72, Bare: 1,
	})
	if want := []string{"ada: Reindex failed. Search still uses the old model.", "lee: Reindex failed. Search still uses the old model."}; !slices.Equal(notices, want) {
		t.Fatalf("notices = %q, want %q", notices, want)
	}
}

// UPM-565 10.b: only 30 minutes of failing batches fail the run. Time with the
// worker off does not count.
func TestReindexStalls(t *testing.T) {
	failed := reindexState{State: "failed", Error: "No text could be embedded for 30 minutes.", Account: pgtest.EmbedAccount, Model: "old", OldRows: 3, Bare: 1}
	running := reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", OldRows: 3, Bare: 1}
	for _, tc := range []struct {
		name  string
		ticks []time.Duration // since the start; every one is refused
		want  reindexState
	}{
		{"refused for 5 minutes", []time.Duration{0, 5 * time.Minute}, running},
		{"refused for 31 minutes", []time.Duration{0, 31 * time.Minute}, failed},
		{"off for 31 minutes, then refused once", []time.Duration{31 * time.Minute}, running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, target := reindexWorld(t)
			seedReindexRows(t, owner, 1)
			start := time.Now()
			startReindexRun(t, owner, target, start)
			for _, after := range tc.ticks {
				if err := RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{
					Owner: owner, Embedder: &reindexEmbedder{errAt: gatewayStatus(1, 400)},
					Now: func() time.Time { return start.Add(after) },
				}); err != nil {
					t.Fatal(err)
				}
			}
			wantReindex(t, owner, tc.want)
			if tc.want.State == "running" {
				tickReindex(t, owner, &reindexEmbedder{})
				wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 4, Total: 4, NewRows: 4, Events: 1})
			}
		})
	}
}

// UPM-565 10.b: a stored batch ends the count of failing time.
func TestReindexStallRestarts(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 70)
	start := time.Now()
	startReindexRun(t, owner, target, start)
	for _, tick := range []struct {
		after time.Duration
		errAt map[int]error
	}{{0, gatewayStatus(1, 400)}, {20 * time.Minute, gatewayStatus(2, 400)}, {40 * time.Minute, gatewayStatus(1, 400)}} {
		if err := RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{
			Owner: owner, Embedder: &reindexEmbedder{errAt: tick.errAt},
			Now: func() time.Time { return start.Add(tick.after) },
		}); err != nil {
			t.Fatal(err)
		}
	}
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", Done: 64, Total: 73, OldRows: 72, Bare: 1, Staged: 64})
}

// UPM-565: a batch never waits on an open deletion, and the rest of it is kept.
func TestReindexSkipsRowsBeingDeleted(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 2)
	startReindexRun(t, owner, target, time.Now())
	deletion, err := owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(t.Context()) }()
	reindexExec(t, deletion, `DELETE FROM knowledge.chunks WHERE seq = 0`)
	embedder := &reindexEmbedder{}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", Done: 1, Total: 5, OldRows: 4, Bare: 1, Staged: 1})
	if got := embedder.sizes(); !slices.Equal(got, []int{2}) {
		t.Fatalf("batches = %v, want [2]", got)
	}
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	tickReindex(t, owner, &reindexEmbedder{})
	wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 4, Total: 4, NewRows: 4, Events: 1})
}

// UPM-565: an account lost after the last batch fails the run at the switch.
func TestReindexSwitchChecksTheAccount(t *testing.T) {
	for name, change := range map[string]string{
		"disabled":      `UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`,
		"private":       `UPDATE gateway.provider_accounts SET house = false, owner_user_id = gen_random_uuid(), visibility = 'private' WHERE id = $1::uuid`,
		"model retired": `INSERT INTO gateway.provider_models (account_id, model, position, retired) VALUES ($1::uuid, 'next', 1, true)`,
	} {
		t.Run(name, func(t *testing.T) {
			owner, target := reindexWorld(t)
			startReindexRun(t, owner, target, time.Now())
			reindexExec(t, owner, change, target)
			tickReindex(t, owner, &reindexEmbedder{})
			wantReindex(t, owner, reindexState{State: "failed", Error: "The new embedding account can no longer be used.", Account: pgtest.EmbedAccount, Model: "old"})
		})
	}
}

// UPM-565: a switch cut off by the job timeout fails the run, so writers are
// not blocked again on every tick.
func TestReindexSwitchTimeout(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	gate, err := owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(t.Context()) }()
	reindexExec(t, gate, `SELECT 1 FROM identity.workspace WHERE id FOR UPDATE`)
	job, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := RunEmbeddingReindex(job, EmbeddingReindexDeps{Owner: owner, Embedder: &reindexEmbedder{}}); err != nil {
		t.Fatal(err)
	}
	wantReindex(t, owner, reindexState{State: "failed", Error: "The switch to the new model took too long.", Account: pgtest.EmbedAccount, Model: "old", Done: 4, Total: 4, OldRows: 3, Bare: 1})
}

// UPM-565 10.c: a new job instance embeds only what is not staged yet.
func TestReindexResumes(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 70)
	startReindexRun(t, owner, target, time.Now())
	tickReindex(t, owner, &reindexEmbedder{errAt: gatewayStatus(2, 400)})
	second := &reindexEmbedder{}
	tickReindex(t, owner, second)
	if got := second.sizes(); !slices.Equal(got, []int{6, 3}) {
		t.Fatalf("batches after the restart = %v, want [6 3]", got)
	}
	wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 73, Total: 73, NewRows: 73, Events: 1})
}

// UPM-565 10.d: a worker without a gateway client fails the run.
func TestReindexNeedsGateway(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	if err := RunEmbeddingReindex(t.Context(), EmbeddingReindexDeps{Owner: owner}); err != nil {
		t.Fatal(err)
	}
	wantReindex(t, owner, reindexState{
		State: "failed", Error: "The worker needs UPMO_GATEWAY_URL and UPMO_GATEWAY_KEY.",
		Account: pgtest.EmbedAccount, Model: "old", OldRows: 3, Bare: 1,
	})
}

// UPM-565 10.e: with nothing to embed the first tick switches.
func TestReindexEmpty(t *testing.T) {
	owner, target := reindexWorld(t)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Events: 1})
	if len(embedder.texts) != 0 {
		t.Fatalf("embed calls = %d, want 0", len(embedder.texts))
	}
}

// stageReindexRows stages every row without the switch, on vector axis 9.
func stageReindexRows(t *testing.T, owner *pgxpool.Pool) {
	t.Helper()
	run, found, err := reindexRunning(t.Context(), owner)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	for {
		items, err := reindexBatch(t.Context(), owner)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 {
			return
		}
		storeReindexItems(t, owner, run.ID, items)
	}
}

func storeReindexItems(t *testing.T, owner *pgxpool.Pool, runID string, items []reindexItem) {
	t.Helper()
	vectors := make([][]float32, len(items))
	for i := range vectors {
		vectors[i] = reindexAxis(9)
	}
	if stored, err := storeReindexBatch(t.Context(), owner, runID, items, vectors, time.Now()); err != nil || !stored {
		t.Fatalf("store = %v %v, want every row staged", stored, err)
	}
}

const changeReindexPrefix = `UPDATE knowledge.chunks SET context_prefix = 'About coffee' WHERE seq = 0`

// The switch alone refuses a vector that was made with another prefix.
func TestReindexSwitchRefusesAStalePrefix(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 2)
	startReindexRun(t, owner, target, time.Now())
	stageReindexRows(t, owner)
	reindexExec(t, owner, changeReindexPrefix)
	run, found, err := reindexRunning(t.Context(), owner)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if err := switchEmbeddingReindex(t.Context(), EmbeddingReindexDeps{Owner: owner}, run, time.Now()); err != nil {
		t.Fatal(err)
	}
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", Done: 5, Total: 5, OldRows: 4, Bare: 1, Staged: 5})
}

// A full tick embeds the changed chunk again, and only that one.
func TestReindexRestagesAStalePrefix(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 2)
	startReindexRun(t, owner, target, time.Now())
	stageReindexRows(t, owner)
	reindexExec(t, owner, changeReindexPrefix)
	embedder := &reindexEmbedder{}
	tickReindex(t, owner, embedder)
	if want := knowledge.EmbedText("About coffee", "chunk 0"); len(embedder.texts) != 1 || !slices.Equal(embedder.texts[0], []string{want}) {
		t.Fatalf("texts = %q, want only %q", embedder.texts, want)
	}
	wantReindex(t, owner, reindexState{State: "done", Account: target, Model: "next", Done: 5, Total: 5, NewRows: 5, Events: 1})
	var fresh, kept bool
	if err := owner.QueryRow(t.Context(), `
		SELECT (SELECT embedding = $1::halfvec(1024) FROM knowledge.chunks WHERE seq = 0),
		       (SELECT embedding = $2::halfvec(1024) FROM knowledge.chunks WHERE seq = 1)`,
		reindexVector(reindexAxis(1)), reindexVector(reindexAxis(9))).Scan(&fresh, &kept); err != nil {
		t.Fatal(err)
	}
	if !fresh || !kept {
		t.Fatalf("vector of the new prefix = %v, kept vector = %v, want both", fresh, kept)
	}
}

// A prefix changed while its batch was embedded: that vector is not staged.
func TestReindexDropsAChangedPrefix(t *testing.T) {
	owner, target := reindexWorld(t)
	seedReindexRows(t, owner, 1)
	startReindexRun(t, owner, target, time.Now())
	embedder := &reindexEmbedder{hook: func(int) {
		if _, err := owner.Exec(t.Context(), changeReindexPrefix); err != nil {
			t.Error(err)
		}
	}}
	tickReindex(t, owner, embedder)
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", Total: 4, OldRows: 3, Bare: 1})
}

// Progress does not count a staged vector that must be made again.
func TestReindexProgressSkipsAStalePrefix(t *testing.T) {
	owner, target := reindexWorld(t)
	for seq := range 2 {
		if err := addReindexChunk(t.Context(), owner, seq); err != nil {
			t.Fatal(err)
		}
	}
	startReindexRun(t, owner, target, time.Now())
	run, found, err := reindexRunning(t.Context(), owner)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	items, err := reindexBatch(t.Context(), owner)
	if err != nil || len(items) != 2 {
		t.Fatalf("batch = %v %v, want both chunks", items, err)
	}
	storeReindexItems(t, owner, run.ID, items[:1])
	reindexExec(t, owner, changeReindexPrefix)
	storeReindexItems(t, owner, run.ID, items[1:])
	wantReindex(t, owner, reindexState{State: "running", Account: pgtest.EmbedAccount, Model: "old", Done: 1, Total: 2, OldRows: 2, Staged: 2})
}

// pauseKey marks a query the pause tracer watches, from its start to its end.
type pauseKey struct{}

// pauseTracer closes hit the first time a query holding sql ends, with an
// error when failed is set and without one otherwise. With hold set, that
// query's caller then waits until release is closed.
type pauseTracer struct {
	sql     string
	failed  bool
	hold    bool
	once    sync.Once
	hit     chan struct{}
	release chan struct{}
	freed   sync.Once
}

// free lets a held query go on; a second call does nothing.
func (p *pauseTracer) free() { p.freed.Do(func() { close(p.release) }) }

func newPauseTracer(sql string, failed, hold bool) *pauseTracer {
	return &pauseTracer{sql: sql, failed: failed, hold: hold, hit: make(chan struct{}), release: make(chan struct{})}
}

func (p *pauseTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, p.sql) {
		return context.WithValue(ctx, pauseKey{}, true)
	}
	return ctx
}

func (p *pauseTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if ctx.Value(pauseKey{}) == nil || (data.Err != nil) != p.failed {
		return
	}
	first := false
	p.once.Do(func() {
		first = true
		close(p.hit)
	})
	if first && p.hold {
		<-p.release
	}
}

// tracedPool is a new pool on cfg with tracer. A failed test frees a held
// query first, so closing the pool does not wait on it.
func tracedPool(t *testing.T, cfg *pgxpool.Config, tracer *pauseTracer) *pgxpool.Pool {
	t.Helper()
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(tracer.free)
	return pool
}

// enrichReindexWorld is a reindex world whose source is indexing with one
// chunk without a prefix: on the old model's vector, or with no model and no
// vector. It returns the run id.
func enrichReindexWorld(t *testing.T, vector bool) (*pgxpool.Pool, string) {
	t.Helper()
	owner, target := reindexWorld(t)
	if vector {
		reindexExec(t, owner, `
			INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, embedding, embedding_model)
			VALUES ($1::uuid, $2::uuid, 1, 0, 'chunk 0', $3::halfvec(1024), 'old')`, reindexSource, reindexFolder, reindexVector(reindexAxis(0)))
	} else {
		pgtest.SetEmbeddingModel(t, owner, "", "")
		reindexExec(t, owner, `
			INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body) VALUES ($1::uuid, $2::uuid, 1, 0, 'chunk 0')`, reindexSource, reindexFolder)
	}
	var run string
	if err := owner.QueryRow(t.Context(), `
		UPDATE knowledge.sources SET status = 'indexing', enrich_run = uuidv7() WHERE id = $1::uuid
		RETURNING enrich_run::text`, reindexSource).Scan(&run); err != nil {
		t.Fatal(err)
	}
	startReindexRun(t, owner, target, time.Now())
	return owner, run
}

// enrichChunkRow is the chunk an enrichment write races the switch on.
type enrichChunkRow struct {
	Prefix, Model string
	Vector        bool
}

// readEnrichChunk reads the chunk, and whether its vector is want.
func readEnrichChunk(t *testing.T, owner *pgxpool.Pool, want []float32) enrichChunkRow {
	t.Helper()
	var row enrichChunkRow
	if err := owner.QueryRow(t.Context(), `
		SELECT context_prefix, embedding_model, COALESCE(embedding = $1::halfvec(1024), false) FROM knowledge.chunks`,
		reindexVector(want)).Scan(&row.Prefix, &row.Model, &row.Vector); err != nil {
		t.Fatal(err)
	}
	return row
}

var enrichAccess = knowledge.Access{UserID: reindexPerson, Allow: "folder:view,folder:edit"}

// enrichWrite runs the write step as upmo_app on pool and sends its answer.
func enrichWrite(pool *pgxpool.Pool, run string, vector []float32, model string) chan string {
	out := make(chan string, 1)
	go func() {
		got, err := knowledge.NewStore(pool, nil).WriteEnrich(context.Background(), enrichAccess, reindexSource, run,
			knowledge.EnrichChunk{Revision: 1, Seq: 0}, "p", vector, model)
		out <- fmt.Sprintf("%s %v", got, err)
	}()
	return out
}

// switchState is the run state and the workspace model.
func switchState(t *testing.T, owner *pgxpool.Pool) string {
	t.Helper()
	var state string
	if err := owner.QueryRow(t.Context(), `
		SELECT r.state || ' ' || w.embed_model FROM gateway.embedding_reindex AS r, identity.workspace AS w`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// waitHit waits until a pause tracer hits.
func waitHit(t *testing.T, what string, p *pauseTracer) {
	t.Helper()
	select {
	case <-p.hit:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting until %s", what)
	}
}

// raceEnrichment races one enrichment write with the switch in both lock
// orders: with a vector on the old model, or a prefix alone from no model.
func raceEnrichment(t *testing.T, vector bool) {
	var written []float32
	model, before := "", "running "
	if vector {
		written, model, before = reindexAxis(50), "old", "running old"
	}
	pgtest.BothOrders(t, map[string]func(*testing.T){
		// The write is open when the switch tries: nothing switches until it
		// commits, then the switch embeds the new prefix and goes through.
		"child-first": func(t *testing.T) {
			owner, run := enrichReindexWorld(t, vector)
			appCfg, err := pgxpool.ParseConfig(pgtest.LoginURL(t, owner, "upmo_app"))
			if err != nil {
				t.Fatal(err)
			}
			pause := newPauseTracer("UPDATE knowledge.chunks", false, true)
			write := enrichWrite(tracedPool(t, appCfg, pause), run, written, model)
			waitHit(t, "the write has updated the chunk", pause)
			refused := newPauseTracer("LOCK TABLE", true, false)
			deps := EmbeddingReindexDeps{Owner: tracedPool(t, owner.Config(), refused), Embedder: &reindexEmbedder{}}
			tick := make(chan error, 1)
			go func() { tick <- RunEmbeddingReindex(t.Context(), deps) }()
			waitHit(t, "the switch is refused its lock", refused)
			if got := switchState(t, owner); got != before {
				t.Fatalf("reindex while the write is open = %q, want %q", got, before)
			}
			pause.free()
			if got := <-write; got != "written <nil>" {
				t.Fatalf("write = %s, want written", got)
			}
			if err := <-tick; err != nil {
				t.Fatal(err)
			}
			texts := deps.Embedder.(*reindexEmbedder).texts
			if want := [][]string{{"chunk 0"}, {knowledge.EmbedText("p", "chunk 0")}}; !slices.EqualFunc(texts, want, slices.Equal) {
				t.Fatalf("texts = %q, want %q", texts, want)
			}
			if got, want := readEnrichChunk(t, owner, reindexAxis(2)), (enrichChunkRow{Prefix: "p", Model: "next", Vector: true}); got != want {
				t.Fatalf("chunk = %+v, want %+v, on the vector of the new prefix", got, want)
			}
			if got := switchState(t, owner); got != "done next" {
				t.Fatalf("reindex = %q, want done next", got)
			}
		},
		// The switch holds the table: the write waits, then finds the model
		// moved and changes nothing.
		"end-first": func(t *testing.T) {
			owner, run := enrichReindexWorld(t, vector)
			locked := newPauseTracer("LOCK TABLE", false, true)
			deps := EmbeddingReindexDeps{Owner: tracedPool(t, owner.Config(), locked), Embedder: &reindexEmbedder{}}
			tick := make(chan error, 1)
			go func() { tick <- RunEmbeddingReindex(t.Context(), deps) }()
			waitHit(t, "the switch holds its lock", locked)
			var switchPID int32
			if err := owner.QueryRow(t.Context(), `
				SELECT pid FROM pg_stat_activity
				WHERE datname = current_database() AND state = 'idle in transaction' AND query LIKE 'LOCK TABLE knowledge.chunks%'`).Scan(&switchPID); err != nil {
				t.Fatal(err)
			}
			write := enrichWrite(pgtest.AppLogin(t, owner), run, written, model)
			waitReindex(t, "the write waits on the switch", func() bool {
				ok, err := pgtest.BlockedBy(t.Context(), owner, switchPID)
				if err != nil {
					t.Fatal(err)
				}
				return ok
			})
			locked.free()
			if err := <-tick; err != nil {
				t.Fatal(err)
			}
			if got := <-write; got != "model_moved <nil>" {
				t.Fatalf("write = %s, want model_moved", got)
			}
			if got, want := readEnrichChunk(t, owner, reindexAxis(1)), (enrichChunkRow{Model: "next", Vector: true}); got != want {
				t.Fatalf("chunk = %+v, want %+v, untouched by the write", got, want)
			}
			if got := switchState(t, owner); got != "done next" {
				t.Fatalf("reindex = %q, want done next", got)
			}
		},
	})
}

// UPM-581 10.f: a vector write races the switch.
func TestReindexSwitchAndEnrichment(t *testing.T) { raceEnrichment(t, true) }

// UPM-581 10.f: a prefix-only write races the switch from no model.
func TestReindexFirstModelAndEnrichment(t *testing.T) { raceEnrichment(t, false) }
