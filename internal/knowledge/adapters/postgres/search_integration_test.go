//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/knowledge"
	"github.com/upmo-ai/upmo/internal/knowledge/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/testutil/httprole"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const relevantBody = "The zebra note."

// crowdedFolders makes a folder of 50 chunks beside one of 50,000 chunks that
// are all nearer to axis 0. Small's one relevant chunk is [1,1,0,...] and its
// other 49 sit on axis 1. The vector index is dropped for the load and built
// again from its own definition.
func crowdedFolders(t *testing.T, owner *pgxpool.Pool) (small, large string) {
	t.Helper()
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	source := func(name string) (folder, id string) {
		folder, err := app.CreateFolder(ctx, store, ownerAccess, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `
			INSERT INTO knowledge.sources (folder_id, title, body, sha256, revision, updated_at)
			VALUES ($1::uuid, $2, 'x', sha256('x'), 1, now()) RETURNING id::text`, folder, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return folder, id
	}
	small, smallSource := source("Small")
	large, largeSource := source("Large")
	var index string
	if err := owner.QueryRow(ctx, `SELECT pg_get_indexdef('knowledge.chunks_embedding_hnsw'::regclass)`).Scan(&index); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, owner, func(tx pgx.Tx) error {
		for _, step := range []struct {
			sql  string
			args []any
		}{
			{`SET LOCAL maintenance_work_mem = '512MB'`, nil},
			// A parallel build keeps the graph in /dev/shm, which is 64 MB in the container.
			{`SET LOCAL max_parallel_maintenance_workers = 0`, nil},
			{`DROP INDEX knowledge.chunks_embedding_hnsw`, nil},
			{`ALTER TABLE knowledge.chunks DISABLE TRIGGER chunks_one_embedding_model`, nil},
			{`INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, embedding, embedding_model)
			  SELECT $1::uuid, $2::uuid, 1, n, CASE n WHEN 7 THEN $3 ELSE 'A plain note.' END,
			         ((CASE n WHEN 7 THEN '[1,1' ELSE '[0,1' END) || repeat(',0', 1022) || ']')::halfvec(1024), 'model-a'
			  FROM generate_series(0, 49) AS n`, []any{smallSource, small, relevantBody}},
			{`INSERT INTO knowledge.chunks (source_id, folder_id, revision, seq, body, embedding, embedding_model)
			  SELECT $1::uuid, $2::uuid, 1, n, 'A crowded note.',
			         ('[1' || repeat(',0', 1 + n % 1000) || ',' || (0.001 * (1 + n / 1000))::text
			               || repeat(',0', 1021 - n % 1000) || ']')::halfvec(1024), 'model-a'
			  FROM generate_series(0, 49999) AS n`, []any{largeSource, large}},
			{index, nil},
			{`ALTER TABLE knowledge.chunks ENABLE TRIGGER chunks_one_embedding_model`, nil},
		} {
			if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `ANALYZE knowledge.chunks`); err != nil {
		t.Fatal(err)
	}
	return small, large
}

// planPool is an upmo_app pool whose sessions report the plan of every query
// they run, so a test reads the plans of the store's own statements.
func planPool(t *testing.T, owner *pgxpool.Pool) (*pgxpool.Pool, *[]string) {
	t.Helper()
	plans := &[]string{}
	cfg := owner.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, notice *pgconn.Notice) { *plans = append(*plans, notice.Message) }
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `
			LOAD 'auto_explain';
			SET auto_explain.log_min_duration = 0;
			SET auto_explain.log_level = notice;
			SET auto_explain.log_analyze = on;
			SET ROLE upmo_app`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, plans
}

// nearestPlan is the plan of the one ranked vector query among plans.
func nearestPlan(t *testing.T, plans []string) string {
	t.Helper()
	var found []string
	for _, plan := range plans {
		if strings.Contains(plan, "WITH nearest") {
			found = append(found, plan)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d vector plans in %q, want 1", len(found), plans)
	}
	return found[0]
}

// UPM-328 2.a, 2.b, 2.c: a small folder answers from its own chunks. A vector
// index scan meets 50,000 nearer neighbors first and gives up.
func TestSmallFolderBesideALargeOne(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	small, _ := crowdedFolders(t, owner)
	// The planner now takes the vector index wherever it can serve the order.
	if _, err := owner.Exec(ctx, `
		DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET enable_sort = off', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	pool, plans := planPool(t, owner)
	store := postgres.Store{Pool: pool}
	embed := &axisEmbed{model: "model-a", axis: 0}
	const index = "chunks_embedding_hnsw"

	// "quokka" is in no chunk, so only the vectors can answer.
	hits, err := app.Search(ctx, store, embed, nil, ownerAccess, small, "quokka")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Body != relevantBody {
		t.Errorf("small folder hits = %+v, want %q first", hits, relevantBody)
	} else if plan := nearestPlan(t, *plans); strings.Contains(plan, index) {
		t.Errorf("the exact scan used the vector index:\n%s", plan)
	}

	*plans = nil
	viewer := app.Access{UserID: otherUser, Allow: "folder:view", SharedView: "{" + small + "}"}
	found, err := app.SearchFolders(ctx, store, embed, nil, viewer, app.SearchRequest{Query: "quokka"})
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Hits) == 0 || found.Hits[0].Body != relevantBody {
		t.Errorf("viewer hits = %+v, want %q first", found.Hits, relevantBody)
	} else if plan := nearestPlan(t, *plans); strings.Contains(plan, index) {
		t.Errorf("the viewer's exact scan used the vector index:\n%s", plan)
	}

	*plans = nil
	found, err = app.SearchFolders(ctx, store, embed, nil, ownerAccess, app.SearchRequest{Query: "zebra"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(found.Hits, func(hit app.Hit) bool { return hit.Body == relevantBody }) {
		t.Errorf("owner hits = %+v, want %q among them", found.Hits, relevantBody)
	}
	if plan := nearestPlan(t, *plans); !strings.Contains(plan, index) {
		t.Errorf("50,050 chunks did not use the vector index:\n%s", plan)
	}
}

// searchWorld is a share world with four folders of the owner, each holding
// the tea note: one for everyone, one for the team, one lent to the viewer and
// the manager, and one private.
func searchWorld(t *testing.T) *shareWorld {
	t.Helper()
	w := newShareWorld(t)
	w.folders = map[string]string{}
	for _, name := range []string{"Public", "Team", "Lent", "Private"} {
		w.folders[name] = w.folder(t, name)
	}
	w.shareAs(t, "Public", `"visibility":"everyone"`)
	w.shareAs(t, "Team", `"visibility":"team","team_id":"`+w.team+`"`)
	w.shareAs(t, "Lent", `"visibility":"private"`,
		`{"subject_type":"person","subject_id":"`+w.ids["viewer"]+`","role":"viewer"}`,
		`{"subject_type":"person","subject_id":"`+w.ids["manager"]+`","role":"editor"}`)
	return w
}

// shareAs writes a folder's share as its owner.
func (w *shareWorld) shareAs(t *testing.T, folder, visibility string, grants ...string) {
	t.Helper()
	members := append([]string{`{"subject_type":"person","subject_id":"` + ownerUser + `","role":"owner"}`}, grants...)
	rec := w.serve("owner", http.MethodPut, "/api/knowledge/folders/"+w.folders[folder]+"/share",
		`{`+visibility+`,"members":[`+strings.Join(members, ",")+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("share %s = %d %s, want 200", folder, rec.Code, rec.Body.String())
	}
}

// foundFolders is the sorted folder names of a cross-folder search answer.
func foundFolders(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var got struct {
		Hits []struct {
			FolderName string `json:"folder_name"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("search = %d %s %v, want 200", rec.Code, rec.Body.String(), err)
	}
	names := []string{}
	for _, hit := range got.Hits {
		names = append(names, hit.FolderName)
	}
	slices.Sort(names)
	return names
}

const searchTea = "/api/knowledge/search?q=oolong"

// UPM-328 1.a: a teammate, a stranger and the owner each search every folder
// they may view, and no other.
func TestSearchAcrossFoldersThreePeople(t *testing.T) {
	w := searchWorld(t)
	for caller, want := range map[string][]string{
		"member":   {"Public", "Team"},
		"stranger": {"Public"},
		"owner":    {"Lent", "Private", "Public", "Team"},
	} {
		if got := foundFolders(t, w.serve(caller, http.MethodGet, searchTea, "")); !slices.Equal(got, want) {
			t.Errorf("%s found folders %v, want %v", caller, got, want)
		}
	}
}

// UPM-328 1.b, 1.c.
func TestSearchAcrossFoldersByRole(t *testing.T) {
	w := searchWorld(t)
	allOK := []httprole.RoleCase{
		{Name: "viewer", Status: http.StatusOK},
		{Name: "member", Status: http.StatusOK},
		{Name: "manager", Status: http.StatusOK},
		{Name: "admin", Status: http.StatusOK},
	}
	lent := "/api/knowledge/folders/" + w.folders["Lent"] + "/search?q=oolong"
	for _, path := range []string{searchTea, lent} {
		httprole.AccessMatrix(t, w.handler, func(role string) *http.Request { return w.request(role, http.MethodGet, path, "") }, allOK)
	}
	for role, want := range map[string]struct {
		folders []string
		lent    int
	}{
		"viewer":  {[]string{"Lent", "Public"}, 1},
		"member":  {[]string{"Public", "Team"}, 0},
		"manager": {[]string{"Lent", "Public"}, 1},
		"admin":   {[]string{"Public"}, 0},
	} {
		if got := foundFolders(t, w.serve(role, http.MethodGet, searchTea, "")); !slices.Equal(got, want.folders) {
			t.Errorf("%s found folders %v, want %v", role, got, want.folders)
		}
		var hits []map[string]any
		rec := w.serve(role, http.MethodGet, lent, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil || len(hits) != want.lent {
			t.Errorf("%s hits in Lent = %s %v, want %d", role, rec.Body.String(), err, want.lent)
		}
	}
}

// UPM-328 1.d.
func TestSearchForgetsARevokedShare(t *testing.T) {
	w := searchWorld(t)
	if got := foundFolders(t, w.serve("member", http.MethodGet, searchTea, "")); !slices.Equal(got, []string{"Public", "Team"}) {
		t.Fatalf("before = %v, want Public and Team", got)
	}
	w.shareAs(t, "Team", `"visibility":"private"`)
	if got := foundFolders(t, w.serve("member", http.MethodGet, searchTea, "")); !slices.Equal(got, []string{"Public"}) {
		t.Fatalf("after = %v, want Public", got)
	}
}

// UPM-328 1.e: a hidden folder and a folder that does not exist read the same.
func TestSearchDoesNotDiscloseAHiddenFolder(t *testing.T) {
	w := searchWorld(t)
	want := `{"hits":[],"message":"No passage in knowledge answers this","unranked":true}` + "\n"
	for name, folder := range map[string]string{"hidden": w.folders["Private"], "missing": "018f3b2c-7a10-7c4a-8e11-999999999999"} {
		rec := w.serve("stranger", http.MethodGet, searchTea+"&folders="+folder, "")
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s folder = %d %s, want 200 %s", name, rec.Code, rec.Body.String(), want)
		}
	}
}

// UPM-328 1.f: a role with no knowledge grant is refused, not a server error.
func TestSearchMapsARefusedRoleToForbidden(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.Runner(t, owner)}
	if _, err := store.Lexical(ctx, ownerAccess, app.Scope{}, "oolong", 5); !errors.Is(err, app.ErrAccess) {
		t.Errorf("runner Lexical = %v, want ErrAccess", err)
	}
	if _, err := store.Near(ctx, ownerAccess, app.Scope{}, "model-a", embeddingAxis(0), 5); !errors.Is(err, app.ErrAccess) {
		t.Errorf("runner Near = %v, want ErrAccess", err)
	}
	mux := http.NewServeMux()
	knowledge.Handler{Finder: store, Access: func(*http.Request) (app.Access, bool) { return ownerAccess, true }}.Mount(mux, nil)
	for _, path := range []string{searchTea, "/api/knowledge/folders/018f3b2c-7a10-7c4a-8e11-999999999999/search?q=oolong"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusForbidden || rec.Body.String() != "{\"error\":\"unauthorized\"}\n" {
			t.Errorf("runner GET %s = %d %s, want 403 unauthorized", path, rec.Code, rec.Body.String())
		}
	}
}

// UPM-328 5.a, 5.b, 5.c: both ends of the date range count.
func TestSearchDatesAreInclusive(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, err := app.CreateFolder(ctx, store, ownerAccess, "Dated")
	if err != nil {
		t.Fatal(err)
	}
	stamps := []string{"2026-12-24T23:59:59.999999Z", "2026-12-25T00:00:00Z", "2026-12-25T23:59:59.999999Z", "2026-12-26T00:00:00Z"}
	for _, stamp := range stamps {
		source, err := app.Ingest(ctx, store, ownerAccess, nil, &axisEmbed{model: "model-a", axis: 0}, app.Draft{
			FolderID: folder, Title: stamp, Body: "Ada prefers oolong tea.",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE knowledge.sources SET updated_at = $2::text::timestamptz WHERE id = $1::uuid`, source.ID, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, from, to string
		want           []string
	}{
		{"one day", "2026-12-25", "2026-12-25", stamps[1:3]},
		{"to an instant", "", "2026-12-25T00:00:00Z", stamps[:2]},
		{"from a day", "2026-12-26", "", stamps[3:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := app.NewSearchRequest("oolong", nil, nil, tc.from, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			lexical, err := store.Lexical(ctx, ownerAccess, req.Scope, req.Query, 50)
			if err != nil {
				t.Fatal(err)
			}
			near, err := store.Near(ctx, ownerAccess, req.Scope, "model-a", embeddingAxis(0), 50)
			if err != nil {
				t.Fatal(err)
			}
			for list, hits := range map[string][]app.Hit{"full text": lexical, "vectors": near} {
				titles := []string{}
				for _, hit := range hits {
					titles = append(titles, hit.Title)
				}
				slices.Sort(titles)
				if !slices.Equal(titles, tc.want) {
					t.Errorf("%s found %v, want %v", list, titles, tc.want)
				}
			}
		})
	}
}

// UPM-328 6.c, and the nil scope beside it, which is every visible folder.
func TestStoreEmptyScopeFindsNothing(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	folder, err := app.CreateFolder(ctx, store, ownerAccess, "Tea")
	if err != nil {
		t.Fatal(err)
	}
	source, err := app.Ingest(ctx, store, ownerAccess, nil, &axisEmbed{model: "model-a", axis: 0}, app.Draft{
		FolderID: folder, Title: "Tea notes", Body: "Ada prefers oolong tea.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE knowledge.sources SET updated_at = '2026-12-25T10:00:00.5Z'`); err != nil {
		t.Fatal(err)
	}
	want := []app.Hit{{
		SourceID: source.ID, Revision: 1, Seq: 0, Title: "Tea notes", FolderID: folder, FolderName: "Tea",
		UpdatedAt: "2026-12-25T10:00:00Z", Body: "Ada prefers oolong tea.", Provenance: app.ProvenanceCurated,
	}}
	for _, tc := range []struct {
		name  string
		scope app.Scope
		want  []app.Hit
	}{
		{"empty", app.Scope{Folders: []string{}}, nil},
		{"nil", app.Scope{}, want},
	} {
		lexical, err := store.Lexical(ctx, ownerAccess, tc.scope, "oolong", 5)
		if err != nil || !reflect.DeepEqual(lexical, tc.want) {
			t.Errorf("%s scope Lexical = %+v %v, want %+v", tc.name, lexical, err, tc.want)
		}
		near, err := store.Near(ctx, ownerAccess, tc.scope, "model-a", embeddingAxis(0), 5)
		if err != nil || !reflect.DeepEqual(near, tc.want) {
			t.Errorf("%s scope Near = %+v %v, want %+v", tc.name, near, err, tc.want)
		}
	}
}
