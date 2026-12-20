//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// shared gives otherUser view of folder, and edit too when edit is set.
func shared(folder string, edit bool) app.Access {
	access := app.Access{UserID: otherUser, Allow: "folder:view,folder:edit", SharedView: "{" + folder + "}"}
	if edit {
		access.SharedEdit = "{" + folder + "}"
	}
	return access
}

// TestListFoldersCountsAndEdit pins the folder list columns under row
// security: visible source count, the latest of folder and source times
// (never null), and can_edit from identity.may('edit', ...).
func TestListFoldersCountsAndEdit(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	alpha, err := app.CreateFolder(ctx, store, ownerAccess, "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := app.CreateFolder(ctx, store, ownerAccess, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"One", "Two"} {
		if _, err := app.Ingest(ctx, store, ownerAccess, nil, nil, app.Draft{
			FolderID: beta, Title: title, Body: "Ada prefers oolong tea.",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `
		UPDATE knowledge.sources
		SET updated_at = CASE title WHEN 'One' THEN '2030-01-01T10:00:00Z'::timestamptz ELSE '2030-01-02T11:30:00Z'::timestamptz END
		WHERE folder_id = $1::uuid`, beta); err != nil {
		t.Fatal(err)
	}
	const legacy = "00000000-0000-4000-8000-000000000001"
	if _, err := owner.Exec(ctx, `
		INSERT INTO knowledge.folders (id, owner_user_id, visibility, name)
		VALUES ($1::uuid, $2::uuid, 'private', 'Legacy')`, legacy, ownerUser); err != nil {
		t.Fatal(err)
	}
	var alphaTime time.Time
	if err := owner.QueryRow(ctx, `SELECT uuid_extract_timestamp($1::uuid)`, alpha).Scan(&alphaTime); err != nil {
		t.Fatal(err)
	}
	betaAs := func(edit bool) app.Folder {
		return app.Folder{ID: beta, Name: "Beta", SourceCount: 2, UpdatedAt: "2030-01-02T11:30:00Z", CanEdit: edit}
	}
	cases := []struct {
		name   string
		access app.Access
		want   []app.Folder
	}{
		{"owner", ownerAccess, []app.Folder{
			{ID: alpha, Name: "Alpha", SourceCount: 0, UpdatedAt: alphaTime.UTC().Format(time.RFC3339), CanEdit: true},
			betaAs(true),
			{ID: legacy, Name: "Legacy", SourceCount: 0, UpdatedAt: "1970-01-01T00:00:00Z", CanEdit: true},
		}},
		{"viewer", shared(beta, false), []app.Folder{betaAs(false)}},
		{"editor", shared(beta, true), []app.Folder{betaAs(true)}},
		{"stranger", otherAccess, []app.Folder{}},
	}
	for _, c := range cases {
		got, err := store.ListFolders(ctx, c.access)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: folders = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestCreateFolderNeedsCreate pins that a person with folder:view but not
// folder:create gets ErrAccess (403) from the row security refusal, and no folder.
func TestCreateFolderNeedsCreate(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	viewOnly := app.Access{UserID: otherUser, Allow: "folder:view"}
	id, err := app.CreateFolder(ctx, store, viewOnly, "Gamma")
	if !errors.Is(err, app.ErrAccess) || id != "" {
		t.Fatalf("create folder = %q, %v, want ErrAccess and no id", id, err)
	}
	var count int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM knowledge.folders`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("folders = %d, want 0", count)
	}
}

// TestViewerCannotWriteSourcesOrFolder pins that the server refuses every
// write a view-only person tries, whatever can_edit the list sent.
func TestViewerCannotWriteSourcesOrFolder(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	beta, err := app.CreateFolder(ctx, store, ownerAccess, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	notes, err := app.Ingest(ctx, store, ownerAccess, nil, nil, app.Draft{
		FolderID: beta, Title: "Notes", Body: "Ada prefers oolong tea.",
	})
	if err != nil {
		t.Fatal(err)
	}
	viewer := shared(beta, false)

	_, err = app.Ingest(ctx, store, viewer, nil, nil, app.Draft{
		FolderID: beta, Title: "More", Body: "The kettle holds tea for the team.",
	})
	// Row security refuses the insert itself; the store answers ErrAccess (403).
	if !errors.Is(err, app.ErrAccess) {
		t.Fatalf("add markdown err = %v, want ErrAccess", err)
	}
	// A web page add inserts only the source row, so sources_insert alone refuses it.
	_, err = app.IngestURL(ctx, store, viewer, app.URLDraft{FolderID: beta, URL: "https://unreachable.invalid/"})
	if !errors.Is(err, app.ErrAccess) {
		t.Fatalf("add web page err = %v, want ErrAccess", err)
	}
	// A file add shares the pending insert with the web page.
	_, err = app.IngestFile(ctx, store, viewer, app.FileDraft{
		FolderID: beta, Title: "Guide", Name: "guide.md", Bytes: []byte("Ada prefers oolong tea."),
	})
	if !errors.Is(err, app.ErrAccess) {
		t.Fatalf("add file err = %v, want ErrAccess", err)
	}
	// An unchanged Markdown body matches its hash, but the viewer may not
	// edit the folder, so the reingest is refused before the hash check.
	redo, err := app.Reingest(ctx, store, viewer, nil, nil, nil, nil, nil, beta, notes.ID, nil)
	if !errors.Is(err, app.ErrAccess) || redo != (app.ReingestResult{}) {
		t.Fatalf("reingest = %+v, %v, want ErrAccess and no result", redo, err)
	}
	// A failed web page must reset to pending to retry; the edit policy refuses it.
	page, err := store.CreatePending(ctx, ownerAccess, app.Pending{
		FolderID: beta, Title: "Page", Kind: "url", SourceRef: "https://unreachable.invalid/", Provenance: "web",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFailed(ctx, ownerAccess, page, "fetch failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Reingest(ctx, store, viewer, nil, nil, nil, nil, nil, beta, page, nil); !errors.Is(err, app.ErrGone) {
		t.Fatalf("reingest page err = %v, want ErrGone", err)
	}
	if err := app.DeleteSource(ctx, store, nil, viewer, beta, notes.ID); !errors.Is(err, app.ErrGone) {
		t.Fatalf("delete source err = %v, want ErrGone", err)
	}
	if err := app.RenameFolder(ctx, store, viewer, beta, "Gamma"); !errors.Is(err, app.ErrGone) {
		t.Fatalf("rename err = %v, want ErrGone", err)
	}
	if err := app.DeleteFolder(ctx, store, nil, viewer, beta); !errors.Is(err, app.ErrGone) {
		t.Fatalf("delete folder err = %v, want ErrGone", err)
	}

	var name string
	if err := owner.QueryRow(ctx, `SELECT name FROM knowledge.folders WHERE id = $1::uuid`, beta).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "Beta" {
		t.Fatalf("folder name = %q", name)
	}
	rows, err := owner.Query(ctx, `
		SELECT title, revision, status FROM knowledge.sources
		WHERE folder_id = $1::uuid ORDER BY title`, beta)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		title    string
		revision int
		status   string
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.title, &r.revision, &r.status); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []row{{"Notes", 1, "ready"}, {"Page", 0, "failed"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sources = %+v, want %+v", got, want)
	}
}

// TestEditorReingestUnchangedIsSkipped pins that a person who may edit
// still gets the unchanged reingest as a no-op at the same revision.
func TestEditorReingestUnchangedIsSkipped(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	beta, err := app.CreateFolder(ctx, store, ownerAccess, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	notes, err := app.Ingest(ctx, store, ownerAccess, nil, nil, app.Draft{
		FolderID: beta, Title: "Notes", Body: "Ada prefers oolong tea.",
	})
	if err != nil {
		t.Fatal(err)
	}
	redo, err := app.Reingest(ctx, store, shared(beta, true), nil, nil, nil, nil, nil, beta, notes.ID, nil)
	if err != nil || redo != (app.ReingestResult{ID: notes.ID, Status: "ready", Revision: 1}) {
		t.Fatalf("reingest = %+v, %v, want a no-op at revision 1", redo, err)
	}
}
