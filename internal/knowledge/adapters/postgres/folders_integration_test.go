//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/testutil/httprole"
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
// write a view-only person tries, whatever can_edit the list sent. The
// markdown add goes through HTTP as viewer, member, manager and admin: the
// member owns the folder, the others only share view of it.
func TestViewerCannotWriteSourcesOrFolder(t *testing.T) {
	owner := up(t)
	pool := pgtest.App(t, owner)
	store := postgres.Store{Pool: pool}
	ctx := context.Background()
	// There is no system manager role, so Manager is a test-only custom role.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.roles (name, permissions)
		VALUES ('Manager', ARRAY['members:manage', 'folder:view'])`); err != nil {
		t.Fatal(err)
	}
	allow := func(role string) string {
		t.Helper()
		var list string
		if err := owner.QueryRow(ctx, `
			SELECT array_to_string(identity.role_permissions(key, permissions), ',')
			FROM identity.roles WHERE name = $1`, role).Scan(&list); err != nil {
			t.Fatalf("%s allow: %v", role, err)
		}
		return list
	}
	member := app.Access{UserID: ownerUser, Allow: allow("Member")}
	beta, err := app.CreateFolder(ctx, store, member, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	notes, err := app.Ingest(ctx, store, member, nil, nil, app.Draft{
		FolderID: beta, Title: "Notes", Body: "Ada prefers oolong tea.",
	})
	if err != nil {
		t.Fatal(err)
	}
	view := "{" + beta + "}"
	callers := map[string]app.Access{
		"viewer":  {UserID: otherUser, Allow: allow("Viewer"), SharedView: view},
		"member":  member,
		"manager": {UserID: "018f3b2c-7a10-7c4a-8e11-333333333333", Allow: allow("Manager"), SharedView: view},
		"admin":   {UserID: "018f3b2c-7a10-7c4a-8e11-444444444444", Allow: allow("Admin"), SharedView: view},
	}
	mux := http.NewServeMux()
	knowledge.Handler{
		Store: knowledge.NewStore(pool, nil),
		Access: func(r *http.Request) (app.Access, bool) {
			access, ok := callers[r.Header.Get("X-Role")]
			return access, ok
		},
	}.Mount(mux, nil)
	addMarkdown := func(role string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/knowledge/folders/"+beta+"/sources",
			strings.NewReader(`{"title":"More","body":"The kettle holds tea for the team."}`))
		r.Header.Set("X-Role", role)
		return r
	}
	// Row security refuses the insert itself (42501); the route answers 403.
	httprole.AccessMatrix(t, mux, addMarkdown, []httprole.RoleCase{
		{Name: "viewer", Status: http.StatusForbidden},
		{Name: "member", Status: http.StatusCreated},
		{Name: "manager", Status: http.StatusForbidden},
		{Name: "admin", Status: http.StatusForbidden},
	})
	for _, role := range []string{"viewer", "manager", "admin"} {
		httprole.RefusedWrite(t, mux, addMarkdown(role), "unauthorized")
	}

	viewer := callers["viewer"]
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
	// A pending or failed web page must be reset to retry; the edit policy refuses it.
	page, version, err := store.CreatePending(ctx, member, app.Pending{
		FolderID: beta, Title: "Page", Kind: "url", SourceRef: "https://unreachable.invalid/", Provenance: "web",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Reingest(ctx, store, viewer, nil, nil, nil, nil, nil, beta, page, nil); !errors.Is(err, app.ErrGone) {
		t.Fatalf("reingest pending page err = %v, want ErrGone", err)
	}
	// The version still matches, so the refused retry did not touch the row.
	if err := store.MarkFailed(ctx, member, page, version, "fetch failed"); err != nil {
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
	// The member's add is the only new source; no refused write landed.
	if want := []row{{"More", 1, "ready"}, {"Notes", 1, "ready"}, {"Page", 0, "failed"}}; !reflect.DeepEqual(got, want) {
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

// callerKey carries the X-Role of a share world request into the identity
// port, which picks that person's session hash the way brain reads it from
// the request principal.
type callerKey struct{}

// shareWorld is the cast of the folder share tests: joined people with live
// sessions on real roles, one team holding the owner and the member, and the
// knowledge routes wired to identity the way brain wires them.
type shareWorld struct {
	owner   *pgxpool.Pool
	store   postgres.Store
	handler http.Handler
	team    string
	ids     map[string]string
	hashes  map[string][]byte
	folders map[string]string
}

// The share world's callers. "owner" owns the folders; "member" shares a
// team with the owner; the rest are given grants by each test.
var shareCast = map[string]struct{ id, role string }{
	"owner":    {ownerUser, "Member"},
	"member":   {otherUser, "Member"},
	"stranger": {"018f3b2c-7a10-7c4a-8e11-333333333333", "Member"},
	"viewer":   {"018f3b2c-7a10-7c4a-8e11-444444444444", "Viewer"},
	"editor":   {"018f3b2c-7a10-7c4a-8e11-555555555555", "Member"},
	"manager":  {"018f3b2c-7a10-7c4a-8e11-666666666666", "Manager"},
	"admin":    {"018f3b2c-7a10-7c4a-8e11-777777777777", "Admin"},
}

func newShareWorld(t *testing.T) *shareWorld {
	t.Helper()
	owner := up(t)
	pool := pgtest.App(t, owner)
	ctx := context.Background()
	// There is no system manager role, so Manager is a test-only custom role.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.roles (name, permissions)
		VALUES ('Manager', ARRAY['members:manage', 'folder:view', 'folder:edit'])`); err != nil {
		t.Fatal(err)
	}
	// An install keeps one joined workspace owner; it is not in the cast.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT 'boss@example.com', sha256(convert_to('boss@example.com', 'UTF8')), 'k1', 'Boss', role.id, now()
		FROM identity.roles AS role WHERE role.key = 'owner'`); err != nil {
		t.Fatal(err)
	}
	w := &shareWorld{owner: owner, ids: map[string]string{}, hashes: map[string][]byte{}}
	for name, person := range shareCast {
		if _, err := owner.Exec(ctx, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			SELECT $1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $3, role.id, now()
			FROM identity.roles AS role WHERE role.name = $4`,
			person.id, name+"@example.com", strings.ToUpper(name[:1])+name[1:], person.role); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var hash []byte
		if err := owner.QueryRow(ctx, `
			INSERT INTO identity.sessions (user_id, token_hash, created_at, last_seen_at, expires_at)
			VALUES ($1::uuid, decode(md5(random()::text) || md5(random()::text), 'hex'), now(), now(), now() + interval '1 day')
			RETURNING token_hash`, person.id).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		w.ids[name], w.hashes[name] = person.id, hash
	}
	if err := owner.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ('Tea') RETURNING id::text`).Scan(&w.team); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid), ($1::uuid, $3::uuid)`,
		w.team, ownerUser, otherUser); err != nil {
		t.Fatal(err)
	}

	members := identity.Members(pool, nil, "", nil, nil)
	hash := func(ctx context.Context) []byte {
		name, _ := ctx.Value(callerKey{}).(string)
		return w.hashes[name]
	}
	w.store = postgres.Store{Pool: pool}
	w.store.ReplaceFolderGrants = func(ctx context.Context, tx pgx.Tx, folderID, visibility, teamID string, grants []domain.ShareGrant, _ string) error {
		writes := make([]identity.GrantWrite, 0, len(grants))
		for _, grant := range grants {
			writes = append(writes, identity.GrantWrite{SubjectType: grant.SubjectType, SubjectID: grant.SubjectID, Level: grant.Role})
		}
		return members.ReplaceFolderGrantsTx(ctx, hash(ctx), tx, folderID, visibility, teamID, writes)
	}
	mux := http.NewServeMux()
	knowledge.Handler{
		Store:   w.store,
		Finder:  w.store,
		Sources: w.store,
		Shares:  w.store,
		Grants:  worldGrants{members: members, hash: hash},
		StepUp:  func(*http.Request) bool { return true },
		Access: func(r *http.Request) (app.Access, bool) {
			access, err := w.access(r.Context(), r.Header.Get("X-Role"))
			return access, err == nil
		},
	}.Mount(mux, nil)
	w.handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), callerKey{}, r.Header.Get("X-Role"))))
	})
	return w
}

// access is the caller's knowledge access the way brain builds it: the
// folder permissions of the role, the teams, and the folder shares.
func (w *shareWorld) access(ctx context.Context, name string) (app.Access, error) {
	members := identity.Members(w.store.Pool, nil, "", nil, nil)
	id, err := identity.ParseUserID(w.ids[name])
	if err != nil {
		return app.Access{}, err
	}
	allow, err := members.FolderAllow(ctx, id)
	if err != nil {
		return app.Access{}, err
	}
	shares, err := members.ShareAccess(ctx, id, identity.TypeFolder)
	if err != nil {
		return app.Access{}, err
	}
	return app.Access{UserID: w.ids[name], Allow: allow, Teams: shares.Teams, SharedView: shares.SharedView, SharedEdit: shares.SharedEdit}, nil
}

func (w *shareWorld) request(caller, method, path, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r.Header.Set("X-Role", caller)
	return r
}

func (w *shareWorld) serve(caller, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	w.handler.ServeHTTP(rec, w.request(caller, method, path, body))
	return rec
}

// folder creates a folder as the owner with one Markdown source in it.
func (w *shareWorld) folder(t *testing.T, name string) string {
	t.Helper()
	ctx := context.Background()
	owner, err := w.access(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	id, err := app.CreateFolder(ctx, w.store, owner, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Ingest(ctx, w.store, owner, nil, nil, app.Draft{
		FolderID: id, Title: "Tea notes", Body: "Ada prefers oolong tea in the afternoon.",
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// stored reads a folder's visibility and its person and team grants, in the
// order they were made, from the owner pool.
func (w *shareWorld) stored(t *testing.T, folder string) (string, string, []string) {
	t.Helper()
	ctx := context.Background()
	var visibility, team string
	if err := w.owner.QueryRow(ctx, `
		SELECT visibility, COALESCE(visibility_team_id::text, '') FROM knowledge.folders WHERE id = $1::uuid`, folder).Scan(&visibility, &team); err != nil {
		t.Fatal(err)
	}
	rows, err := w.owner.Query(ctx, `
		SELECT COALESCE(user_id::text, team_id::text) || ':' || level
		FROM identity.shares WHERE object_type = 'folder' AND object_id = $1::uuid ORDER BY id`, folder)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return visibility, team, grants
}

// worldGrants is the identity port of a share world, on the caller's session.
type worldGrants struct {
	members identity.MemberService
	hash    func(context.Context) []byte
}

func (g worldGrants) FolderGrants(ctx context.Context, folderID string) ([]app.ShareMember, error) {
	rows, err := g.members.FolderGrants(ctx, g.hash(ctx), folderID)
	if err != nil {
		return nil, err
	}
	out := make([]app.ShareMember, 0, len(rows))
	for _, row := range rows {
		out = append(out, app.ShareMember{SubjectType: row.SubjectType, SubjectID: row.SubjectID, Name: row.Name, Role: row.Level})
	}
	return out, nil
}

func (g worldGrants) Names(ctx context.Context, persons, teams []string) (map[string]string, map[string]string, error) {
	return g.members.NamesOf(ctx, g.hash(ctx), persons, teams)
}

func (g worldGrants) TeamsOf(ctx context.Context, person string) ([]string, error) {
	id, err := identity.ParseUserID(person)
	if err != nil {
		return nil, err
	}
	return g.members.TeamsOf(ctx, id)
}

// TestFolderShareAndTeamSearch pins example 1.a end to end: the owner shares
// a folder with their team, the team member reads the share and finds the
// existing source, a stranger does not, and unsharing takes it away again.
func TestFolderShareAndTeamSearch(t *testing.T) {
	w := newShareWorld(t)
	folder := w.folder(t, "Tea")
	base := "/api/knowledge/folders/" + folder
	search := base + "/search?q=oolong"

	// Before the share the member is a stranger to the folder.
	if rec := w.serve("member", http.MethodGet, base+"/share", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("member GET share before = %d %s, want 404", rec.Code, rec.Body.String())
	}

	put := `{"visibility":"team","team_id":"` + w.team + `","members":[{"subject_type":"person","subject_id":"` + ownerUser + `","role":"owner"}]}`
	want := `{"visibility":"team","team_id":"` + w.team + `","members":[{"subject_type":"person","subject_id":"` + ownerUser + `","name":"Owner","role":"owner"}]}` + "\n"
	rec := w.serve("owner", http.MethodPut, base+"/share", put)
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("owner PUT share = %d %s, want 200 %s", rec.Code, rec.Body.String(), want)
	}
	if visibility, team, grants := w.stored(t, folder); visibility != "team" || team != w.team || len(grants) != 0 {
		t.Fatalf("stored = %s %s %v, want team %s and no grants", visibility, team, grants, w.team)
	}

	// The team member reads the share and finds the source that was there
	// before the share.
	if rec := w.serve("member", http.MethodGet, base+"/share", ""); rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("member GET share = %d %s, want 200 %s", rec.Code, rec.Body.String(), want)
	}
	rec = w.serve("member", http.MethodGet, search, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"body":"Ada prefers oolong tea in the afternoon."`) {
		t.Fatalf("member search = %d %s, want 200 with the tea note", rec.Code, rec.Body.String())
	}

	// A stranger is on no team of the folder: no share, no sources, no hit.
	if rec := w.serve("stranger", http.MethodGet, base+"/share", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("stranger GET share = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := w.serve("stranger", http.MethodGet, base+"/sources", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("stranger GET sources = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := w.serve("stranger", http.MethodGet, search, ""); rec.Code != http.StatusOK || rec.Body.String() != "[]\n" {
		t.Fatalf("stranger search = %d %s, want 200 and no hit", rec.Code, rec.Body.String())
	}

	// Unsharing takes the folder back from the member.
	private := `{"visibility":"private","members":[{"subject_type":"person","subject_id":"` + ownerUser + `","role":"owner"}]}`
	if rec := w.serve("owner", http.MethodPut, base+"/share", private); rec.Code != http.StatusOK {
		t.Fatalf("owner PUT private = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := w.serve("member", http.MethodGet, base+"/sources", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("member GET sources after unshare = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := w.serve("member", http.MethodGet, search, ""); rec.Code != http.StatusOK || rec.Body.String() != "[]\n" {
		t.Fatalf("member search after unshare = %d %s, want 200 and no hit", rec.Code, rec.Body.String())
	}
}

// TestFolderShareEditorRefused pins example 2.a: only the owner may change a
// folder's share. Every other caller holds folder:view and folder:edit (the
// viewer only view) and a grant on the folder, and is refused 403 with
// nothing written; the editor's refusal comes from identity.share_set itself.
func TestFolderShareEditorRefused(t *testing.T) {
	w := newShareWorld(t)
	ctx := context.Background()
	folder := w.folder(t, "Tea")
	base := "/api/knowledge/folders/" + folder

	member := func(name, role string) string {
		return `{"subject_type":"person","subject_id":"` + w.ids[name] + `","role":"` + role + `"}`
	}
	grants := member("viewer", "viewer") + "," + member("editor", "editor") + "," + member("manager", "editor") + "," + member("admin", "editor")
	shared := `{"visibility":"private","members":[` + member("owner", "owner") + "," + grants + `]}`
	if rec := w.serve("owner", http.MethodPut, base+"/share", shared); rec.Code != http.StatusOK {
		t.Fatalf("owner PUT share = %d %s, want 200", rec.Code, rec.Body.String())
	}
	_, _, before := w.stored(t, folder)
	if len(before) != 4 {
		t.Fatalf("grants = %v, want the four grants", before)
	}

	// Widen to everyone and add the stranger: what a non-owner must not do.
	widen := `{"visibility":"everyone","members":[` + member("owner", "owner") + "," + grants + "," + member("stranger", "editor") + `]}`
	build := func(role string) *http.Request {
		caller := role
		if role == "member" {
			caller = "owner"
		}
		return w.request(caller, http.MethodPut, base+"/share", widen)
	}
	for _, role := range []string{"viewer", "manager", "admin"} {
		httprole.RefusedWrite(t, w.handler, build(role), "unauthorized")
	}
	httprole.RefusedWrite(t, w.handler, w.request("editor", http.MethodPut, base+"/share", widen), "unauthorized")
	if visibility, _, after := w.stored(t, folder); visibility != "private" || !reflect.DeepEqual(after, before) {
		t.Fatalf("after refusals = %s %v, want private %v", visibility, after, before)
	}

	// The definer refuses the editor even when the store is called directly,
	// past every check in app.WriteShare.
	editor, err := w.access(ctx, "editor")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(editor.Allow, "folder:edit") || editor.SharedEdit != "{"+folder+"}" {
		t.Fatalf("editor access = %+v, want folder:edit and an edit share", editor)
	}
	direct := []domain.ShareGrant{{SubjectType: domain.SharePerson, SubjectID: w.ids["editor"], Role: domain.ShareEditor}}
	callerCtx := context.WithValue(ctx, callerKey{}, "editor")
	if err := w.store.SaveShare(callerCtx, editor, folder, domain.VisibilityEveryone, "", direct, w.ids["editor"]); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("editor SaveShare = %v, want ErrAccess", err)
	}
	tx, err := w.store.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', '{}', true), set_config('upmo.shared_view', $3, true),
		       set_config('upmo.shared_edit', $3, true)`, editor.UserID, editor.Allow, editor.SharedEdit); err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	_, err = tx.Exec(ctx, `SELECT identity.share_set($1, 'folder', $2::uuid, 'everyone', NULL, '[]'::jsonb)`, w.hashes["editor"], folder)
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("editor share_set = %v, want SQLSTATE 42501", err)
	}
	_ = tx.Rollback(ctx)

	httprole.AccessMatrix(t, w.handler, build, []httprole.RoleCase{
		{Name: "viewer", Status: http.StatusForbidden},
		{Name: "member", Status: http.StatusOK},
		{Name: "manager", Status: http.StatusForbidden},
		{Name: "admin", Status: http.StatusForbidden},
	})
	if visibility, _, after := w.stored(t, folder); visibility != "everyone" || len(after) != 5 {
		t.Fatalf("after the owner = %s %v, want everyone and five grants", visibility, after)
	}
}

// A folder owner's session that expires or ends while share_set waits for
// the folder's grant lock changes nothing and is refused; a live one shares.
func TestShareSetRechecksTheSession(t *testing.T) {
	for _, act := range []string{"expired", "deleted", "live"} {
		t.Run(act, func(t *testing.T) {
			w := newShareWorld(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			folder := w.folder(t, "Tea")
			if visibility, team, grants := w.stored(t, folder); visibility != "private" || team != "" || len(grants) != 0 {
				t.Fatalf("new folder = %s %q %v, want private with no grants", visibility, team, grants)
			}
			owner, err := w.access(ctx, "owner")
			if err != nil {
				t.Fatal(err)
			}
			orNone := func(s string) string {
				if s == "" {
					return "{}"
				}
				return s
			}

			blocker, err := w.owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(ctx) }()
			if _, err := blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::uuid::text, 0))`, folder); err != nil {
				t.Fatal(err)
			}
			var pid int32
			if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}

			tx, err := w.store.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `
				SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true),
				       set_config('upmo.teams', '{}', true), set_config('upmo.shared_view', $3, true),
				       set_config('upmo.shared_edit', $4, true)`, owner.UserID, owner.Allow, orNone(owner.SharedView), orNone(owner.SharedEdit)); err != nil {
				t.Fatal(err)
			}
			grants := `[{"subject_type": "person", "subject_id": "` + otherUser + `", "level": "viewer"}]`
			done := make(chan error, 1)
			go func() {
				_, err := tx.Exec(ctx, `SELECT identity.share_set($1, 'folder', $2::uuid, 'everyone', NULL, $3::jsonb)`, w.hashes["owner"], folder, grants)
				done <- err
			}()
			for {
				select {
				case err := <-done:
					t.Fatalf("share_set did not wait on the grant lock: %v", err)
				default:
				}
				blocked, err := pgtest.BlockedBy(ctx, w.owner, pid)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			switch act {
			case "expired":
				_, err = w.owner.Exec(ctx, `UPDATE identity.sessions SET expires_at = clock_timestamp() WHERE token_hash = $1`, w.hashes["owner"])
			case "deleted":
				_, err = w.owner.Exec(ctx, `DELETE FROM identity.sessions WHERE token_hash = $1`, w.hashes["owner"])
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := blocker.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			err = <-done

			if act == "live" {
				if err != nil {
					t.Fatalf("live share_set: %v", err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if visibility, team, after := w.stored(t, folder); visibility != "everyone" || team != "" || !reflect.DeepEqual(after, []string{otherUser + ":viewer"}) {
					t.Fatalf("after a live share_set = %s %q %v, want everyone [%s:viewer]", visibility, team, after, otherUser)
				}
				return
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.Message != "identity: invalid actor session" {
				t.Fatalf("%s share_set = %v, want SQLSTATE 42501 identity: invalid actor session", act, err)
			}
			_ = tx.Rollback(ctx)
			if visibility, team, after := w.stored(t, folder); visibility != "private" || team != "" || len(after) != 0 {
				t.Fatalf("after a %s share_set = %s %q %v, want private with no grants", act, visibility, team, after)
			}
		})
	}
}
