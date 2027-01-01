//go:build integration

package audit_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// knowledgeRig migrates audit, identity and knowledge on a fresh database and
// returns the owner pool and the request pool that runs as upmo_app.
func knowledgeRig(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, knowledge.Schema, knowledge.Migrations()); err != nil {
		t.Fatal(err)
	}
	return owner, pgtest.App(t, owner)
}

var knowledgeAccess = app.Access{
	UserID: "018f3b2c-7a10-7c4a-8e11-111111111111",
	Allow:  "folder:create,folder:view,folder:edit,folder:delete",
}

func TestKnowledgeFolderActionsSealTheirWrites(t *testing.T) {
	owner, appPool := knowledgeRig(t)
	sealed := newSealer(t, owner)
	store := knowledge.NewStore(appPool, nil)
	ctx := context.Background()

	id, err := store.CreateFolder(ctx, knowledgeAccess, "the hidden folder")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RenameFolder(ctx, knowledgeAccess, id, "the renamed folder"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteFolder(ctx, knowledgeAccess, id); err != nil {
		t.Fatal(err)
	}

	rows := sealed()
	if len(rows) != 3 {
		t.Fatalf("%d events, want create, rename and delete", len(rows))
	}
	if rows[0].Action != audit.FolderCreate || rows[0].TargetID != id {
		t.Fatalf("first event = %s target %s, want the created folder %s", rows[0].Action, rows[0].TargetID, id)
	}
	if hasAnyValue(rows[0]) {
		t.Fatalf("create changes = %s, want no values", changesJSON(t, rows[0]))
	}
	if rows[1].Action != audit.FolderUpdate || rows[1].TargetID != id {
		t.Fatalf("second event = %s target %s, want the renamed folder", rows[1].Action, rows[1].TargetID)
	}
	// A folder name is content: the event says a name changed, and no more.
	if strings.Join(rows[1].Changes.Fields, ",") != "name" || hasAnyValue(rows[1]) {
		t.Fatalf("rename changes = %s, want the field name alone", changesJSON(t, rows[1]))
	}
	if containsSecret(rows[1], "the renamed folder") {
		t.Fatalf("rename changes hold the folder name: %s", changesJSON(t, rows[1]))
	}
	if rows[2].Action != audit.FolderDelete || rows[2].TargetID != id {
		t.Fatalf("third event = %s target %s, want the deleted folder", rows[2].Action, rows[2].TargetID)
	}
}

func TestKnowledgeSourceActionsSealTheirWrites(t *testing.T) {
	owner, appPool := knowledgeRig(t)
	sealed := newSealer(t, owner)
	store := knowledge.NewStore(appPool, nil)
	ctx := context.Background()

	folder, err := store.CreateFolder(ctx, knowledgeAccess, "receipts")
	if err != nil {
		t.Fatal(err)
	}
	sealed()

	// A URL source waits on its fetch as a pending row.
	pending, _, err := store.CreatePending(ctx, knowledgeAccess, app.Pending{
		FolderID:   folder,
		Title:      "A pending page",
		Kind:       "url",
		Provenance: "curated",
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.SourceAdd {
		t.Fatalf("events = %v, want one source.add", actions(rows))
	}
	if rows[0].TargetID != pending {
		t.Fatalf("target = %s, want the pending source %s", rows[0].TargetID, pending)
	}
	if got := changeOf(t, rows[0], "kind"); got.To != "url" {
		t.Fatalf("kind = %v, want url", got.To)
	}

	// A direct markdown draft publishes a source in one transaction.
	hash := sha256.Sum256([]byte("the confidential manual"))
	var saved app.Result
	if err := store.InTx(ctx, knowledgeAccess, func(tx app.Tx) error {
		result, err := tx.Save(ctx, app.Draft{FolderID: folder, Title: "Manual", Body: "the confidential manual", Kind: "markdown"}, hash, nil)
		saved = result
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rows = sealed()
	if len(rows) != 1 || rows[0].Action != audit.SourceAdd {
		t.Fatalf("events = %v, want the published source's source.add", actions(rows))
	}
	if rows[0].TargetID != saved.ID {
		t.Fatalf("target = %s, want the saved source %s", rows[0].TargetID, saved.ID)
	}
	if got := changeOf(t, rows[0], "kind"); got.To != "markdown" {
		t.Fatalf("kind = %v, want markdown", got.To)
	}
	if got := changeOf(t, rows[0], "revision"); got.To != float64(1) {
		t.Fatalf("revision = %v, want the first revision", got.To)
	}
	if containsSecret(rows[0], "the confidential manual") {
		t.Fatalf("source.add changes hold the body: %s", changesJSON(t, rows[0]))
	}

	// A reingest resets a ready source; its event carries the status edge.
	var version string
	if err := owner.QueryRow(ctx, `SELECT xmin::text FROM knowledge.sources WHERE id = $1::uuid`, saved.ID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResetPending(ctx, knowledgeAccess, saved.ID, version); err != nil {
		t.Fatal(err)
	}
	rows = sealed()
	if len(rows) != 1 || rows[0].Action != audit.SourceReingest {
		t.Fatalf("events = %v, want one source.reingest", actions(rows))
	}
	if from, to := reingestEdge(t, rows[0]); from != "ready" || to != "pending" {
		t.Fatalf("status = %s -> %s, want the reset", from, to)
	}

	if _, err := store.DeleteSource(ctx, knowledgeAccess, folder, pending); err != nil {
		t.Fatal(err)
	}
	rows = sealed()
	if len(rows) != 1 || rows[0].Action != audit.SourceDelete {
		t.Fatalf("events = %v, want one source.delete", actions(rows))
	}
	if rows[0].TargetID != pending {
		t.Fatalf("target = %s, want the deleted source %s", rows[0].TargetID, pending)
	}
}

func TestKnowledgeRouteSealsWithThePersonActor(t *testing.T) {
	owner, appPool := knowledgeRig(t)
	sealed := newSealer(t, owner)
	store := knowledge.NewStore(appPool, nil)

	mux := http.NewServeMux()
	knowledge.Handler{
		Store: store,
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: knowledgeAccess.UserID, CredentialType: "session"})
			return knowledgeAccess, true
		},
	}.Mount(mux, nil)
	served := serveWithAudit(t, mux, appPool)

	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/knowledge/folders", strings.NewReader(`{"name":"the hidden folder"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}

	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.FolderCreate {
		t.Fatalf("events = %v, want one folder.create", actions(rows))
	}
	row := rows[0]
	// The adapter recorded the event, so the middleware left no fallback.
	if row.Reason != "" {
		t.Fatalf("reason = %q, want the handler's own event", row.Reason)
	}
	if row.ActorType != "user" || row.ActorID != knowledgeAccess.UserID || row.CredentialType != "session" {
		t.Fatalf("actor = %s %s %s", row.ActorType, row.ActorID, row.CredentialType)
	}
	if containsSecret(row, "the hidden folder") {
		t.Fatalf("event holds the folder name: %s", changesJSON(t, row))
	}
}

func TestKnowledgeRouteRefusalRecordsDenied(t *testing.T) {
	owner, appPool := knowledgeRig(t)
	sealed := newSealer(t, owner)
	store := knowledge.NewStore(appPool, nil)

	stranger := app.Access{UserID: "018f3b2c-7a10-7c4a-8e11-444444444444"}
	mux := http.NewServeMux()
	knowledge.Handler{
		Store: store,
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: stranger.UserID, CredentialType: "session"})
			// Signed in, but no folder permission: the handler refuses.
			return stranger, true
		},
	}.Mount(mux, nil)
	served := serveWithAudit(t, mux, appPool)

	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/knowledge/folders", strings.NewReader(`{"name":"no such folder"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a person without folder permission = %d %s, want 403", rec.Code, rec.Body.String())
	}

	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.FolderCreate {
		t.Fatalf("events = %v, want one denied folder.create", actions(rows))
	}
	if rows[0].Outcome != audit.Denied || rows[0].ActorID != stranger.UserID {
		t.Fatalf("event = %s %s %s, want the refused person denied", rows[0].Action, rows[0].Outcome, rows[0].ActorID)
	}
	if containsSecret(rows[0], "no such folder") {
		t.Fatalf("denied event holds the refused name: %s", changesJSON(t, rows[0]))
	}
}

// reingestEdge reads the status a reingest reset.
func reingestEdge(t *testing.T, row audit.Row) (string, string) {
	t.Helper()
	change := changeOf(t, row, "status")
	from, _ := change.From.(string)
	to, _ := change.To.(string)
	return from, to
}

const (
	shareTeammate = "018f3b2c-7a10-7c4a-8e11-222222222222"
	shareEditor   = "018f3b2c-7a10-7c4a-8e11-555555555555"
)

// shareRig seeds the folder owner, a teammate and an editor as joined
// people with live sessions, and the owner's team, and returns a knowledge
// store whose share writes go through identity on the session of grantedBy.
func shareRig(t *testing.T, owner, appPool *pgxpool.Pool) (knowledge.Store, string) {
	t.Helper()
	ctx := context.Background()
	// An install keeps one joined workspace owner.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT 'boss@example.com', sha256(convert_to('boss@example.com', 'UTF8')), 'k1', 'Boss', role.id, now()
		FROM identity.roles AS role WHERE role.key = 'owner'`); err != nil {
		t.Fatal(err)
	}
	sessions := map[string][]byte{}
	for _, id := range []string{knowledgeAccess.UserID, shareTeammate, shareEditor} {
		if _, err := owner.Exec(ctx, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			SELECT $1::uuid, $1::text || '@example.com', sha256(convert_to($1::text, 'UTF8')), 'k1', 'Person', role.id, now()
			FROM identity.roles AS role WHERE role.key = 'member'`, id); err != nil {
			t.Fatal(err)
		}
		var hash []byte
		if err := owner.QueryRow(ctx, `
			INSERT INTO identity.sessions (user_id, token_hash, created_at, last_seen_at, expires_at)
			VALUES ($1::uuid, decode(md5(random()::text) || md5(random()::text), 'hex'), now(), now(), now() + interval '1 day')
			RETURNING token_hash`, id).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		sessions[id] = hash
	}
	var team string
	if err := owner.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ('Tea') RETURNING id::text`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid), ($1::uuid, $3::uuid)`,
		team, knowledgeAccess.UserID, shareTeammate); err != nil {
		t.Fatal(err)
	}
	members := identity.Members(appPool, nil, "", nil, nil)
	store := knowledge.NewStore(appPool, nil)
	store.ReplaceFolderGrants = func(ctx context.Context, tx pgx.Tx, folderID, visibility, teamID string, grants []knowledge.ShareGrant, grantedBy string) error {
		writes := make([]identity.GrantWrite, 0, len(grants))
		for _, grant := range grants {
			writes = append(writes, identity.GrantWrite{SubjectType: grant.SubjectType, SubjectID: grant.SubjectID, Level: grant.Role})
		}
		return members.ReplaceFolderGrantsTx(ctx, sessions[grantedBy], tx, folderID, visibility, teamID, writes)
	}
	return store, team
}

// TestFolderShareAudit pins the audit half of example 1.a: the owner's share
// seals one folder.share on the folder with the grants and the visibility it
// changed, and a refused share seals none.
func TestFolderShareAudit(t *testing.T) {
	owner, appPool := knowledgeRig(t)
	sealed := newSealer(t, owner)
	store, team := shareRig(t, owner, appPool)
	ctx := context.Background()

	folder, err := store.CreateFolder(ctx, knowledgeAccess, "the hidden folder")
	if err != nil {
		t.Fatal(err)
	}
	sealed()

	grants := []knowledge.ShareGrant{{SubjectType: "person", SubjectID: shareEditor, Role: "editor"}}
	if err := store.SaveShare(ctx, knowledgeAccess, folder, "team", team, grants, knowledgeAccess.UserID); err != nil {
		t.Fatal(err)
	}
	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.FolderShare || rows[0].TargetID != folder || rows[0].Outcome != audit.Success {
		t.Fatalf("events = %v, want one folder.share on %s", actions(rows), folder)
	}
	if got := strings.Join(rows[0].Changes.Fields, ","); got != "grants,visibility" {
		t.Fatalf("fields = %s, want grants,visibility", got)
	}
	grantsChange, err := json.Marshal(changeOf(t, rows[0], "grants"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"from":[],"to":[{"level":"editor","subject_id":"` + shareEditor + `","subject_type":"person"}]}`; string(grantsChange) != want {
		t.Fatalf("grants change = %s, want %s", grantsChange, want)
	}
	if got := changeOf(t, rows[0], "visibility"); got.From != "private" || got.To != "team" {
		t.Fatalf("visibility = %v -> %v, want private -> team", got.From, got.To)
	}
	if containsSecret(rows[0], "the hidden folder") {
		t.Fatalf("folder.share holds the folder name: %s", changesJSON(t, rows[0]))
	}

	// The editor's widening is refused inside the transaction: nothing seals.
	editor := app.Access{UserID: shareEditor, Allow: "folder:view,folder:edit", SharedView: "{" + folder + "}", SharedEdit: "{" + folder + "}"}
	if err := store.SaveShare(ctx, editor, folder, "everyone", "", nil, shareEditor); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("editor SaveShare = %v, want ErrAccess", err)
	}
	if rows := sealed(); len(rows) != 0 {
		t.Fatalf("events after the refusal = %v, want none", actions(rows))
	}
}

// TestSharedFolderSourceAudit pins example 3.a: once a folder is shared, a
// source the editor adds to it seals source.add on that source.
func TestSharedFolderSourceAudit(t *testing.T) {
	owner, appPool := knowledgeRig(t)
	sealed := newSealer(t, owner)
	store, _ := shareRig(t, owner, appPool)
	ctx := context.Background()

	folder, err := store.CreateFolder(ctx, knowledgeAccess, "receipts")
	if err != nil {
		t.Fatal(err)
	}
	grants := []knowledge.ShareGrant{{SubjectType: "person", SubjectID: shareEditor, Role: "editor"}}
	if err := store.SaveShare(ctx, knowledgeAccess, folder, "private", "", grants, knowledgeAccess.UserID); err != nil {
		t.Fatal(err)
	}
	if rows := sealed(); len(rows) != 2 || rows[1].Action != audit.FolderShare {
		t.Fatalf("events = %v, want folder.create and folder.share", actions(rows))
	}

	editor := app.Access{UserID: shareEditor, Allow: "folder:view,folder:edit", SharedView: "{" + folder + "}", SharedEdit: "{" + folder + "}"}
	hash := sha256.Sum256([]byte("the shared manual"))
	var saved app.Result
	if err := store.InTx(ctx, editor, func(tx app.Tx) error {
		result, err := tx.Save(ctx, app.Draft{FolderID: folder, Title: "Manual", Body: "the shared manual", Kind: "markdown"}, hash, nil)
		saved = result
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.SourceAdd || rows[0].TargetID != saved.ID {
		t.Fatalf("events = %v, want one source.add on %s", actions(rows), saved.ID)
	}
	if got := changeOf(t, rows[0], "kind"); got.To != "markdown" {
		t.Fatalf("kind = %v, want markdown", got.To)
	}
	if containsSecret(rows[0], "the shared manual") {
		t.Fatalf("source.add holds the body: %s", changesJSON(t, rows[0]))
	}
}
