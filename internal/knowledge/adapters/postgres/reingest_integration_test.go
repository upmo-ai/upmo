//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	waterText  = "Ada prefers sparkling water."
)

// sourceRow is the part of a source that a re-ingest may change.
type sourceRow struct {
	Status, Error, Body string
	Kind, BlobKey       string
	Revision, Chunks    int
	UpdatedAt           time.Time
}

func readSource(t *testing.T, owner interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) sourceRow {
	t.Helper()
	var s sourceRow
	if err := owner.QueryRow(t.Context(), `
		SELECT status, error, body, revision, updated_at, kind, blob_key,
		       (SELECT count(*) FROM knowledge.chunks WHERE source_id = $1::uuid)
		FROM knowledge.sources WHERE id = $1::uuid`, id).Scan(
		&s.Status, &s.Error, &s.Body, &s.Revision, &s.UpdatedAt, &s.Kind, &s.BlobKey, &s.Chunks); err != nil {
		t.Fatal(err)
	}
	return s
}

func sourceVersion(t *testing.T, owner *pgxpool.Pool, id string) string {
	t.Helper()
	var version string
	if err := owner.QueryRow(t.Context(), `SELECT xmin::text FROM knowledge.sources WHERE id = $1::uuid`, id).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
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
				app.PassThroughText{}, nil, nil, folder, pending.ID, pending.Version, "https://example.com/guide.txt", "Guide")
		}
	} else {
		pending, err = app.IngestFile(ctx, store, ownerAccess, app.FileDraft{FolderID: folder, Title: "Guide", Name: "guide.md", Bytes: []byte(teaText)})
		if err == nil {
			pending.Version, err = store.SetBlobKey(ctx, ownerAccess, pending.ID, pending.Version, pending.ID)
		}
		if err == nil {
			err = app.ProcessFile(ctx, store, store, ownerAccess, app.PassThroughText{}, nil, nil,
				folder, pending.ID, pending.Version, "guide.md", "Guide", []byte(teaText))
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
	return reingestText(t, store, converter, nil, folder, id, teaText)
}

func reingestText(t *testing.T, store postgres.Store, converter app.BodyConverter, embed app.Embedder, folder, id, body string) func() {
	t.Helper()
	var worker func()
	got, err := app.Reingest(t.Context(), store, ownerAccess, staticFetch{ctype: "text/plain", body: []byte(body)},
		converter, nil, embed, uploadBytes(body), folder, id, func(fn func()) { worker = fn })
	if err != nil || got != (app.ReingestResult{ID: id, Status: "pending", Async: true}) || worker == nil {
		t.Fatalf("reingest = %+v, %v, want pending with worker", got, err)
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
	for _, tc := range []struct{ name, status, body string }{
		{"ready", "ready", coffeeText},
		{"failed", "failed", coffeeText},
		{"same-text/ready", "ready", teaText},
		{"same-text/failed", "failed", teaText},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
					FolderID: folder, SourceID: id, Title: "Guide", Body: tc.body,
				}); err != nil {
					return err
				}
				if tc.status == "failed" {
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
			if want.Status != tc.status || want.Revision != 1 || want.Body != tc.body || (tc.status == "failed" && want.Error != "fetch failed") {
				t.Fatalf("replacement = %+v, want %s at revision 1", want, tc.status)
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
			version := sourceVersion(t, owner, id)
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
					app.PassThroughText{}, nil, nil, folder, id, version, "https://example.com/guide.txt", "Guide")
			} else {
				err = app.ProcessFile(t.Context(), store, raced, ownerAccess, app.PassThroughText{}, nil, nil,
					folder, id, version, "guide.md", "Guide", []byte(teaText))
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

func sourceHandler(store app.ReingestStore) knowledge.Handler {
	return knowledge.Handler{
		Store: store, Pending: store, Sources: store,
		Access: func(*http.Request) (app.Access, bool) { return ownerAccess, true },
	}
}

func postText(t *testing.T, store postgres.Store, folder, id, body string, revision int) {
	t.Helper()
	mux := http.NewServeMux()
	sourceHandler(store).Mount(mux, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/knowledge/folders/"+folder+"/sources",
		strings.NewReader(`{"source_id":"`+id+`","title":"Guide","body":"`+body+`"}`)))
	var got app.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusCreated ||
		got != (app.Result{ID: id, Revision: revision, Chunks: 1}) || !strings.Contains(rec.Body.String(), `"skipped":false`) {
		t.Fatalf("save = %d %s, want 201, %s at revision %d, skipped false", rec.Code, rec.Body.String(), id, revision)
	}
}

func checkReady(t *testing.T, owner *pgxpool.Pool, id, kind, body string, revision int) sourceRow {
	t.Helper()
	got := readSource(t, owner, id)
	if got.Status != "ready" || got.Error != "" || got.Body != body || got.Revision != revision || got.Kind != kind || got.Chunks != 1 {
		t.Fatalf("source = %+v, want ready %s %q at revision %d with one chunk", got, kind, body, revision)
	}
	return got
}

func checkDeleted(t *testing.T, owner *pgxpool.Pool) {
	t.Helper()
	var sources int
	if err := owner.QueryRow(t.Context(), `SELECT count(*) FROM knowledge.sources`).Scan(&sources); err != nil {
		t.Fatal(err)
	}
	if chunks := countChunks(t, owner)[0]; sources != 0 || chunks != 0 {
		t.Errorf("sources, chunks = %d, %d, want 0, 0", sources, chunks)
	}
}

func sourceAdds(t *testing.T, owner *pgxpool.Pool, id string) int {
	t.Helper()
	var n int
	if err := owner.QueryRow(t.Context(), `SELECT count(*) FROM audit.pending WHERE action = 'source.add' AND target_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSaveWithChosenID(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, err := app.CreateFolder(t.Context(), store, ownerAccess, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	postText(t, store, folder, id, teaText, 1)
	checkReady(t, owner, id, "markdown", teaText, 1)
}

func TestStaleSaveIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name                string
		after, remove, save bool
	}{
		{"deleted-before-read", false, true, false},
		{"deleted-after-read", true, true, false},
		{"replaced-before-read", false, false, true},
		{"replaced-after-read", true, false, true},
		{"readded-after-read", true, true, true},
	} {
		for _, kind := range asyncKinds {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				owner := up(t)
				store := postgres.Store{Pool: pgtest.App(t, owner)}
				folder, id := readyAsyncSource(t, store, kind)
				startReingest(t, store, app.PassThroughText{}, folder, id)
				version := sourceVersion(t, owner, id)
				var want sourceRow
				var adds int
				change := func() {
					if tc.remove {
						if _, err := store.DeleteSource(t.Context(), ownerAccess, folder, id); err != nil {
							t.Fatal(err)
						}
					}
					if tc.save {
						revision, savedKind := 2, kind
						if tc.remove {
							revision, savedKind = 1, "markdown"
						}
						postText(t, store, folder, id, coffeeText, revision)
						want = checkReady(t, owner, id, savedKind, coffeeText, revision)
					}
					adds = sourceAdds(t, owner, id)
				}
				var raced app.Store = store
				if tc.after {
					raced = afterCurrent{Store: store, hook: change}
				} else {
					change()
				}
				// Call the worker directly so we can also check its error.
				prefix := &countingPrefix{}
				var err error
				if kind == "url" {
					err = app.ProcessURL(t.Context(), store, raced, ownerAccess, staticFetch{ctype: "text/plain", body: []byte(waterText)},
						app.PassThroughText{}, prefix, nil, folder, id, version, "https://example.com/guide.txt", "Guide")
				} else {
					err = app.ProcessFile(t.Context(), store, raced, ownerAccess, app.PassThroughText{}, prefix, nil,
						folder, id, version, "guide.md", "Guide", []byte(waterText))
				}
				if err != nil {
					t.Errorf("worker = %v, want nil", err)
				}
				if !tc.after && prefix.calls != 0 {
					t.Errorf("prefix calls = %d, want 0", prefix.calls)
				}
				if got := sourceAdds(t, owner, id); got != adds {
					t.Errorf("source.add events = %d, want %d", got, adds)
				}
				if !tc.save {
					checkDeleted(t, owner)
				} else if got := readSource(t, owner, id); got != want {
					t.Errorf("source = %+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestReingestSaveNeedsASource(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, err := app.CreateFolder(t.Context(), store, ownerAccess, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	err = store.InTx(t.Context(), ownerAccess, func(tx app.Tx) error {
		_, err := tx.Save(t.Context(), app.Draft{FolderID: folder, Title: "Guide", Body: teaText, Reingest: true}, sha256.Sum256([]byte(teaText)), nil)
		return err
	})
	if !errors.Is(err, app.ErrReingest) {
		t.Errorf("save = %v, want ErrReingest", err)
	}
	checkDeleted(t, owner)
}

type afterView struct {
	postgres.Store
	hook func()
}

func (s afterView) ViewSource(ctx context.Context, access app.Access, folder, id string) (app.SourceDetail, error) {
	source, err := s.Store.ViewSource(ctx, access, folder, id)
	s.hook()
	return source, err
}

func TestReingestBodyKeepsNewerText(t *testing.T) {
	for _, path := range []string{"app", "http"} {
		t.Run(path, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, err := app.CreateFolder(t.Context(), store, ownerAccess, "Notes")
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			postText(t, store, folder, id, teaText, 1)
			var want sourceRow
			raced := afterView{Store: store, hook: func() {
				postText(t, store, folder, id, coffeeText, 2)
				want = checkReady(t, owner, id, "markdown", coffeeText, 2)
			}}
			if path == "app" {
				_, err := app.Reingest(t.Context(), raced, ownerAccess, nil, nil, nil, nil, nil, folder, id, nil)
				if !errors.Is(err, app.ErrReingest) {
					t.Errorf("reingest = %v, want ErrReingest", err)
				}
			} else {
				mux := http.NewServeMux()
				sourceHandler(raced).Mount(mux, nil)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/knowledge/folders/"+folder+"/sources/"+id+"/reingest", nil))
				if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":"the knowledge input was refused"}`+"\n" {
					t.Errorf("reingest = %d %s, want 400 refusal", rec.Code, rec.Body.String())
				}
			}
			if got := readSource(t, owner, id); got != want {
				t.Errorf("source = %+v, want %+v", got, want)
			}
		})
	}
}

func TestStaleFailureLeavesTheNewerRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		converter app.BodyConverter
	}{
		{"conversion-error", failingConvert{}},
		{"same-text", app.PassThroughText{}},
	} {
		for _, kind := range asyncKinds {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				owner := up(t)
				store := postgres.Store{Pool: pgtest.App(t, owner)}
				folder, id := readyAsyncSource(t, store, kind)
				old := reingestText(t, store, tc.converter, nil, folder, id, coffeeText)
				postText(t, store, folder, id, coffeeText, 2)
				next := reingestText(t, store, app.PassThroughText{}, nil, folder, id, coffeeText)
				want := readSource(t, owner, id)
				if want.Status != "pending" || want.Error != "" || want.Revision != 2 || want.Body != coffeeText {
					t.Fatalf("new run = %+v, want pending with the new text", want)
				}
				old()
				if got := readSource(t, owner, id); got != want {
					t.Errorf("source = %+v, want %+v", got, want)
				}
				next()
				checkReady(t, owner, id, kind, coffeeText, 2)
			})
		}
	}
}

func TestBlobKeyNeedsItsRun(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, id := readyAsyncSource(t, store, "file")
	startReingest(t, store, app.PassThroughText{}, folder, id)
	old := sourceVersion(t, owner, id)
	postText(t, store, folder, id, coffeeText, 2)
	startReingest(t, store, app.PassThroughText{}, folder, id)
	want := readSource(t, owner, id)
	if _, err := store.SetBlobKey(t.Context(), ownerAccess, id, old, uuid.NewString()); !errors.Is(err, app.ErrGone) {
		t.Errorf("set blob key = %v, want ErrGone", err)
	}
	if got := readSource(t, owner, id); got != want || got.BlobKey != id || got.Status != "pending" {
		t.Errorf("source = %+v, want %+v", got, want)
	}
}

func TestResetNeedsTheViewedRow(t *testing.T) {
	for _, kind := range asyncKinds {
		t.Run("same-version/"+kind, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, kind)
			var want sourceRow
			raced := afterView{Store: store, hook: func() {
				startReingest(t, store, app.PassThroughText{}, folder, id)
				want = readSource(t, owner, id)
			}}
			_, err := app.Reingest(t.Context(), raced, ownerAccess, staticFetch{}, app.PassThroughText{}, nil, nil,
				uploadBytes(teaText), folder, id, func(func()) { t.Fatal("second worker started") })
			if !errors.Is(err, app.ErrReingest) {
				t.Fatalf("second reingest = %v, want ErrReingest", err)
			}
			if got := readSource(t, owner, id); got != want || got.Status != "pending" {
				t.Errorf("source = %+v, want %+v", got, want)
			}
			if got := reingestEvents(t, owner, id); !reflect.DeepEqual(got, []string{"success ready pending"}) {
				t.Errorf("events = %q, want only the first reset", got)
			}
		})
	}
	for _, change := range []string{"replaced", "deleted"} {
		t.Run(change, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, "url")
			viewed, err := store.ViewSource(t.Context(), ownerAccess, folder, id)
			if err != nil {
				t.Fatal(err)
			}
			wantErr := app.ErrReingest
			if change == "replaced" {
				postText(t, store, folder, id, coffeeText, 2)
			}
			var want sourceRow
			if change == "deleted" {
				if _, err := store.DeleteSource(t.Context(), ownerAccess, folder, id); err != nil {
					t.Fatal(err)
				}
				wantErr = app.ErrGone
			} else {
				want = readSource(t, owner, id)
			}
			events := reingestEvents(t, owner, id)
			if _, err := store.ResetPending(t.Context(), ownerAccess, id, viewed.Version); !errors.Is(err, wantErr) {
				t.Errorf("reset = %v, want %v", err, wantErr)
			}
			if got := reingestEvents(t, owner, id); !reflect.DeepEqual(got, events) {
				t.Errorf("events = %q, want %q", got, events)
			}
			if change == "deleted" {
				checkDeleted(t, owner)
			} else if got := readSource(t, owner, id); got != want {
				t.Errorf("source = %+v, want %+v", got, want)
			}
		})
	}
}

func addedSource(t *testing.T, store postgres.Store, kind string, converter app.BodyConverter) (string, string, func(), func()) {
	t.Helper()
	folder, err := app.CreateFolder(t.Context(), store, ownerAccess, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	var worker func()
	h := sourceHandler(store)
	h.Delete = store
	h.Fetcher = staticFetch{ctype: "text/plain", body: []byte(waterText)}
	h.Converter = converter
	h.Blobs = knowledge.Volume{Root: t.TempDir()}
	h.AfterAccept = func(fn func()) { worker = fn }
	mux := http.NewServeMux()
	h.Mount(mux, nil)

	path := "/api/knowledge/folders/" + folder + "/sources/"
	req := httptest.NewRequest(http.MethodPost, path+kind, strings.NewReader(`{"url":"https://example.com/guide.txt"}`))
	if kind == "file" {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		part, err := w.CreateFormFile("file", "guide.md")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(waterText)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(http.MethodPost, path+kind, &body)
		req.Header.Set("Content-Type", w.FormDataContentType())
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusAccepted || len(got) != 2 ||
		got["id"] == "" || got["status"] != "pending" || worker == nil {
		t.Fatalf("add = %d %s, want 202 pending with worker", rec.Code, rec.Body.String())
	}
	return folder, got["id"], worker, func() {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, path+got["id"], nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s, want 204", rec.Code, rec.Body.String())
		}
	}
}

func TestReingestRecoversAnAbandonedRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		converter app.BodyConverter
		body      string
	}{
		{"restart", app.PassThroughText{}, waterText},
		{"old-run-wakes/other-text", app.PassThroughText{}, teaText},
		{"old-run-wakes/conversion-error", failingConvert{}, waterText},
	} {
		for _, kind := range asyncKinds {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				owner := up(t)
				store := postgres.Store{Pool: pgtest.App(t, owner)}
				folder, id, old, _ := addedSource(t, store, kind, tc.converter)
				version := sourceVersion(t, owner, id)
				next := reingestText(t, store, app.PassThroughText{}, nil, folder, id, tc.body)
				want := readSource(t, owner, id)
				if want.Status != "pending" || want.Error != "" || want.Revision != 0 || sourceVersion(t, owner, id) == version {
					t.Fatalf("source = %+v, want a new pending run at revision 0", want)
				}
				if got := reingestEvents(t, owner, id); !reflect.DeepEqual(got, []string{"success pending pending"}) {
					t.Fatalf("events = %q, want one pending to pending reset", got)
				}
				if tc.name != "restart" {
					adds := sourceAdds(t, owner, id)
					old()
					if got := sourceAdds(t, owner, id); got != adds {
						t.Errorf("source.add events = %d, want %d", got, adds)
					}
					if got := reingestEvents(t, owner, id); len(got) != 1 {
						t.Errorf("events = %q, want only the reset", got)
					}
					if got := readSource(t, owner, id); got != want {
						t.Errorf("source = %+v, want %+v", got, want)
					}
				}
				next()
				checkReady(t, owner, id, kind, tc.body, 1)
			})
		}
	}
}

func TestReingestPendingFileWithoutBlob(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, err := app.CreateFolder(t.Context(), store, ownerAccess, "Notes")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := app.IngestFile(t.Context(), store, ownerAccess, app.FileDraft{FolderID: folder, Name: "guide.md", Bytes: []byte(teaText)})
	if err != nil {
		t.Fatal(err)
	}
	want := readSource(t, owner, pending.ID)
	_, err = app.Reingest(t.Context(), store, ownerAccess, nil, app.PassThroughText{}, nil, nil,
		uploadBytes(teaText), folder, pending.ID, func(func()) { t.Fatal("worker started without a blob key") })
	if !errors.Is(err, app.ErrReingest) {
		t.Fatalf("reingest = %v, want ErrReingest", err)
	}
	if got := readSource(t, owner, pending.ID); got != want || got.Status != "pending" || got.BlobKey != "" {
		t.Errorf("source = %+v, want %+v", got, want)
	}
	if got := reingestEvents(t, owner, pending.ID); len(got) != 0 {
		t.Errorf("events = %q, want none", got)
	}
}

func TestAddedSourceFinishes(t *testing.T) {
	for _, kind := range asyncKinds {
		t.Run(kind, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			_, id, worker, _ := addedSource(t, store, kind, app.PassThroughText{})
			worker()
			got := checkReady(t, owner, id, kind, waterText, 1)
			if kind == "file" && got.BlobKey != id {
				t.Errorf("blob key = %q, want %q", got.BlobKey, id)
			}
		})
	}
}

func TestAddedSourceStaysDeleted(t *testing.T) {
	for _, kind := range asyncKinds {
		t.Run(kind, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			_, _, worker, remove := addedSource(t, store, kind, app.PassThroughText{})
			remove()
			worker()
			checkDeleted(t, owner)
		})
	}
}

func TestReingestSavesChangedText(t *testing.T) {
	for _, kind := range asyncKinds {
		t.Run(kind, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, kind)
			reingestText(t, store, app.PassThroughText{}, nil, folder, id, waterText)()
			checkReady(t, owner, id, kind, waterText, 2)
		})
	}
}

func TestReingestCrossesReindex(t *testing.T) {
	owner := up(t)
	pgtest.SetEmbeddingModel(t, owner, pgtest.EmbedAccount, "m1")
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, id := readyAsyncSource(t, store, "url")
	embed := &switchEmbed{t: t, owner: owner}
	adds := sourceAdds(t, owner, id)
	reingestText(t, store, app.PassThroughText{}, embed, folder, id, waterText)()
	checkReady(t, owner, id, "url", waterText, 2)
	if n := sourceAdds(t, owner, id) - adds; n != 1 || embed.calls != 2 {
		t.Errorf("embeds, adds = %d, %d, want 2, 1", embed.calls, n)
	}
	var model string
	if err := owner.QueryRow(t.Context(), `SELECT embedding_model FROM knowledge.chunks`).Scan(&model); err != nil || model != "m2" {
		t.Fatalf("stored model = %q %v, want m2", model, err)
	}
}

func TestStaleSaveWaitsThenChecks(t *testing.T) {
	for _, step := range []string{"save/commit", "save/rollback", "save/delete", "resume", "reset"} {
		t.Run(step, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner)}
			folder, id := readyAsyncSource(t, store, "url")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if step != "reset" {
				startReingest(t, store, app.PassThroughText{}, folder, id)
			}
			viewed, err := store.ViewSource(ctx, ownerAccess, folder, id)
			if err != nil {
				t.Fatal(err)
			}
			var current app.Current
			if err := store.InTx(ctx, ownerAccess, func(tx app.Tx) error {
				current, err = tx.Current(ctx, folder, id)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			writer, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback(t.Context()) }()
			var pid int32
			if err := writer.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			switch step {
			case "save/delete":
				_, err = writer.Exec(ctx, `DELETE FROM knowledge.sources WHERE id = $1::uuid`, id)
			case "resume":
				_, err = writer.Exec(ctx, `UPDATE knowledge.sources SET status = 'pending', updated_at = now() WHERE id = $1::uuid`, id)
			default:
				hash := sha256.Sum256([]byte(coffeeText))
				_, err = writer.Exec(ctx, `UPDATE knowledge.sources SET status = 'ready', body = $2, sha256 = $3,
					revision = 2, updated_at = now() WHERE id = $1::uuid`, id, coffeeText, hash[:])
				if err == nil {
					_, err = writer.Exec(ctx, `UPDATE knowledge.chunks SET body = $2, revision = 2 WHERE source_id = $1::uuid`, id, coffeeText)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			var want sourceRow
			if step != "save/delete" {
				want = readSource(t, writer, id)
			}

			done := make(chan error, 1)
			go func() {
				if step == "reset" {
					_, err := store.ResetPending(ctx, ownerAccess, id, viewed.Version)
					done <- err
					return
				}
				done <- store.InTx(ctx, ownerAccess, func(tx app.Tx) error {
					if step == "resume" {
						_, err := tx.Resume(ctx, folder, current)
						return err
					}
					draft := app.Draft{FolderID: folder, SourceID: id, Version: current.Version, Title: "Guide", Body: waterText, Reingest: true}
					_, err := tx.Save(ctx, draft, sha256.Sum256([]byte(waterText)), []app.Piece{{Body: waterText}})
					return err
				})
			}()
			for {
				blocked, err := pgtest.BlockedBy(ctx, owner, pid)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("step finished before the lock was released: %v", err)
				default:
				}
			}
			if step == "save/rollback" {
				if err := writer.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				checkReady(t, owner, id, "url", waterText, 2)
				return
			}
			if err := writer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, app.ErrReingest) {
				t.Errorf("step = %v, want ErrReingest", err)
			}
			if step == "save/delete" {
				checkDeleted(t, owner)
			} else if got := readSource(t, owner, id); got != want {
				t.Errorf("source = %+v, want %+v", got, want)
			}
			if step == "reset" {
				if got := reingestEvents(t, owner, id); len(got) != 0 {
					t.Errorf("events = %q, want none", got)
				}
			}
		})
	}
}
