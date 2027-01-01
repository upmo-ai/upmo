//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	teaText    = "Ada prefers oolong tea."
	coffeeText = "Ada prefers filter coffee."
)

// sourceRow is the part of a source that a re-ingest may change.
type sourceRow struct {
	Status, Error, Body string
	Revision            int
	UpdatedAt           time.Time
}

func readSource(t *testing.T, owner *pgxpool.Pool, id string) sourceRow {
	t.Helper()
	var s sourceRow
	if err := owner.QueryRow(t.Context(), `
		SELECT status, error, body, revision, updated_at FROM knowledge.sources WHERE id = $1::uuid`, id).Scan(
		&s.Status, &s.Error, &s.Body, &s.Revision, &s.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	return s
}

// reingestEvents lists every source.reingest event of a source, oldest first.
func reingestEvents(t *testing.T, owner *pgxpool.Pool, id string) []string {
	t.Helper()
	rows, err := owner.Query(t.Context(), `
		SELECT concat_ws(' ', outcome, NULLIF(reason, ''), changes #>> '{values,status,from}', changes #>> '{values,status,to}')
		FROM audit.pending WHERE action = 'source.reingest' AND target_id IN ($1, '') ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func failSource(t *testing.T, owner *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := owner.Exec(t.Context(), `
		UPDATE knowledge.sources SET status = 'failed', error = 'fetch failed' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
}

type uploadBytes string

func (b uploadBytes) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(b))), nil
}

// failingConvert refuses every body.
type failingConvert struct{}

func (failingConvert) ToMarkdown(context.Context, string, []byte) (string, error) {
	return "", app.ErrConvert
}

// asyncKinds are the two kinds whose re-ingest runs in a worker.
var asyncKinds = []string{"url", "file"}

// readyAsyncSource stores teaText as a ready url, or a ready file with a blob.
func readyAsyncSource(t *testing.T, store postgres.Store, kind string) (folder, id string) {
	t.Helper()
	ctx := t.Context()
	folder, err := app.CreateFolder(ctx, store, ownerAccess, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	var pending app.PendingResult
	if kind == "url" {
		pending, err = app.IngestURL(ctx, store, ownerAccess, app.URLDraft{FolderID: folder, URL: "https://example.com/guide.txt", Title: "Guide"})
		if err == nil {
			err = app.ProcessURL(ctx, store, store, ownerAccess, staticFetch{ctype: "text/plain", body: []byte(teaText)},
				app.PassThroughText{}, nil, nil, folder, pending.ID, "https://example.com/guide.txt", "Guide")
		}
	} else {
		pending, err = app.IngestFile(ctx, store, ownerAccess, app.FileDraft{FolderID: folder, Title: "Guide", Name: "guide.md", Bytes: []byte(teaText)})
		if err == nil {
			err = store.SetBlobKey(ctx, ownerAccess, pending.ID, pending.ID)
		}
		if err == nil {
			err = app.ProcessFile(ctx, store, store, ownerAccess, app.PassThroughText{}, nil, nil,
				folder, pending.ID, "guide.md", "Guide", []byte(teaText))
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return folder, pending.ID
}

// startReingest re-ingests teaText and returns the worker without running it.
func startReingest(t *testing.T, store postgres.Store, converter app.BodyConverter, folder, id string) func() {
	t.Helper()
	var worker func()
	got, err := app.Reingest(t.Context(), store, ownerAccess, staticFetch{ctype: "text/plain", body: []byte(teaText)},
		converter, nil, nil, uploadBytes(teaText), folder, id, func(fn func()) { worker = fn })
	if err != nil || got != (app.ReingestResult{ID: id, Status: "pending", Async: true}) {
		t.Fatalf("reingest = %+v, %v, want pending", got, err)
	}
	return worker
}

// A url or a file whose text did not change must not stay pending.
func TestReingestUnchangedLeavesPending(t *testing.T) {
	for _, kind := range asyncKinds {
		t.Run(kind, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, kind)
			worker := startReingest(t, store, app.PassThroughText{}, folder, id)
			want := readSource(t, owner, id)
			if want.Status != "pending" || want.Revision != 1 {
				t.Fatalf("source before the worker = %+v, want pending at revision 1", want)
			}
			worker()
			want.Status = "ready"
			if got := readSource(t, owner, id); got != want {
				t.Fatalf("source = %+v, want %+v", got, want)
			}
			if got := reingestEvents(t, owner, id); !reflect.DeepEqual(got, []string{"success ready pending"}) {
				t.Fatalf("events = %q, want the reset alone", got)
			}
		})
	}
}

// Only a re-ingest clears a failure: a plain save of the same text is a no-op.
func TestSaveUnchangedKeepsStatus(t *testing.T) {
	w := newShareWorld(t)
	folder := w.folder(t, "Tea")
	var id, body string
	if err := w.owner.QueryRow(t.Context(), `SELECT id::text, body FROM knowledge.sources`).Scan(&id, &body); err != nil {
		t.Fatal(err)
	}
	failSource(t, w.owner, id)
	want := readSource(t, w.owner, id)
	rec := w.serve("owner", http.MethodPost, "/api/knowledge/folders/"+folder+"/sources",
		`{"source_id":"`+id+`","title":"Tea notes","body":"`+body+`"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"skipped":true`) {
		t.Fatalf("save = %d %s, want 200 skipped", rec.Code, rec.Body.String())
	}
	if got := readSource(t, w.owner, id); got != want || got.Status != "failed" {
		t.Fatalf("source = %+v, want %+v", got, want)
	}
}

// afterCurrent runs hook between the read and the write of one ingest.
type afterCurrent struct {
	app.Store
	hook func()
}

func (s afterCurrent) InTx(ctx context.Context, access app.Access, fn func(app.Tx) error) error {
	return s.Store.InTx(ctx, access, func(tx app.Tx) error { return fn(afterCurrentTx{Tx: tx, hook: s.hook}) })
}

type afterCurrentTx struct {
	app.Tx
	hook func()
}

func (t afterCurrentTx) Current(ctx context.Context, folderID, sourceID string) (app.Current, error) {
	current, err := t.Tx.Current(ctx, folderID, sourceID)
	t.hook()
	return current, err
}

// Resume alone refuses a source that was replaced under the same id and
// revision, and changes nothing on it.
func TestResumeChecksWhatItRead(t *testing.T) {
	for _, status := range []string{"ready", "failed"} {
		t.Run(status, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, "url")
			var want sourceRow
			err := store.InTx(t.Context(), ownerAccess, func(tx app.Tx) error {
				current, err := tx.Current(t.Context(), folder, id)
				if err != nil {
					return err
				}
				if _, err := store.DeleteSource(t.Context(), ownerAccess, folder, id); err != nil {
					return err
				}
				if _, err := app.Ingest(t.Context(), store, ownerAccess, nil, nil, app.Draft{
					FolderID: folder, SourceID: id, Title: "Guide", Body: coffeeText,
				}); err != nil {
					return err
				}
				if status == "failed" {
					failSource(t, owner, id)
				}
				want = readSource(t, owner, id)
				got, err := tx.Resume(t.Context(), folder, current)
				if got != "" {
					t.Errorf("resume = %q, want no status", got)
				}
				return err
			})
			if !errors.Is(err, app.ErrReingest) {
				t.Errorf("resume = %v, want ErrReingest", err)
			}
			if want.Status != status || want.Revision != 1 || want.Body != coffeeText {
				t.Fatalf("replacement = %+v, want %s at revision 1", want, status)
			}
			if got := readSource(t, owner, id); got != want {
				t.Fatalf("source = %+v, want %+v", got, want)
			}
		})
	}
}

// A worker that lost its source to a newer run leaves that run alone.
func TestStaleWorkerLeavesTheNewerRun(t *testing.T) {
	for _, kind := range asyncKinds {
		t.Run(kind, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, kind)
			startReingest(t, store, app.PassThroughText{}, folder, id)
			var want sourceRow
			raced := afterCurrent{Store: store, hook: func() {
				if _, err := app.Ingest(t.Context(), store, ownerAccess, nil, nil, app.Draft{
					FolderID: folder, SourceID: id, Title: "Guide", Body: coffeeText,
				}); err != nil {
					t.Error(err)
				}
				startReingest(t, store, app.PassThroughText{}, folder, id)
				want = readSource(t, owner, id)
			}}
			var err error
			if kind == "url" {
				err = app.ProcessURL(t.Context(), store, raced, ownerAccess, staticFetch{ctype: "text/plain", body: []byte(teaText)},
					app.PassThroughText{}, nil, nil, folder, id, "https://example.com/guide.txt", "Guide")
			} else {
				err = app.ProcessFile(t.Context(), store, raced, ownerAccess, app.PassThroughText{}, nil, nil,
					folder, id, "guide.md", "Guide", []byte(teaText))
			}
			if err != nil {
				t.Fatalf("stale worker = %v, want nil", err)
			}
			if want.Status != "pending" || want.Error != "" || want.Revision != 2 || want.Body != coffeeText {
				t.Fatalf("newer run = %+v, want pending at revision 2", want)
			}
			if got := readSource(t, owner, id); got != want {
				t.Fatalf("source = %+v, want %+v", got, want)
			}
		})
		t.Run(kind+" converter error", func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, kind)
			startReingest(t, store, failingConvert{}, folder, id)()
			if got := readSource(t, owner, id); got.Status != "failed" || got.Error != "conversion failed" || got.Revision != 1 {
				t.Fatalf("source = %+v, want failed with conversion failed at revision 1", got)
			}
		})
	}
}

// A sync re-ingest of the same text clears the failure and records it once.
func TestReingestUnchangedClearsFailure(t *testing.T) {
	owner := up(t)
	pool := pgtest.App(t, owner)
	store := postgres.Store{Pool: pool}
	folder, err := app.CreateFolder(t.Context(), store, ownerAccess, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	notes, err := app.Ingest(t.Context(), store, ownerAccess, nil, nil, app.Draft{FolderID: folder, Title: "Notes", Body: teaText})
	if err != nil {
		t.Fatal(err)
	}
	failSource(t, owner, notes.ID)
	want := readSource(t, owner, notes.ID)
	want.Status, want.Error = "ready", ""

	mux := http.NewServeMux()
	knowledge.Handler{
		Store: store, Pending: store, Sources: store,
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
			return ownerAccess, true
		},
	}.Mount(mux, nil)
	served := audit.Middleware(audit.Routes(), mux, pool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)
	for _, state := range []string{"failed", "ready"} {
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/knowledge/folders/"+folder+"/sources/"+notes.ID+"/reingest", nil))
		if body := `{"chunks":0,"id":"` + notes.ID + `","revision":1,"status":"ready"}` + "\n"; rec.Code != http.StatusOK || rec.Body.String() != body {
			t.Fatalf("%s: reingest = %d %s, want 200 %s", state, rec.Code, rec.Body.String(), body)
		}
		if got := readSource(t, owner, notes.ID); got != want {
			t.Fatalf("%s: source = %+v, want %+v", state, got, want)
		}
		if got := reingestEvents(t, owner, notes.ID); !reflect.DeepEqual(got, []string{"success failed ready"}) {
			t.Fatalf("%s: events = %q, want one from failed to ready", state, got)
		}
	}
}

// The cap is in bytes: 401 letters are too many when they take 801 bytes.
func TestPrefixIsCapped(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	_, id := readyAsyncSource(t, store, "url")
	add := func(seq int, prefix string) error {
		_, err := owner.Exec(t.Context(), `
			INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, context_prefix)
			SELECT id, folder_id, 1, $2, 'tea', $3 FROM knowledge.sources WHERE id = $1::uuid`, id, seq, prefix)
		return err
	}
	longest := strings.Repeat("é", 400)
	var pgErr *pgconn.PgError
	if err := add(1, longest+"a"); !errors.As(err, &pgErr) || pgErr.ConstraintName != "chunks_prefix_check" {
		t.Fatalf("801 bytes = %v, want chunks_prefix_check", err)
	}
	if err := add(2, longest); err != nil {
		t.Fatalf("800 bytes = %v, want stored", err)
	}
	var stored string
	if err := owner.QueryRow(t.Context(), `SELECT context_prefix FROM knowledge.chunks WHERE source_id = $1::uuid AND seq = 2`, id).Scan(&stored); err != nil || stored != longest {
		t.Fatalf("stored prefix = %q, %v, want the 800 bytes", stored, err)
	}
}
