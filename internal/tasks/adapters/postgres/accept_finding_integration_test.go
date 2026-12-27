//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestTaskViewReturnsVerificationState(t *testing.T) {
	ctx := context.Background()
	f := reviewToLimit(t)
	digest := taskText(t, f.owner, `SELECT plan_digest FROM tasks.tasks WHERE id = $1`, f.task.ID)
	shared := "{" + f.task.ID + "}"
	people := map[string]taskapp.Access{"owner": ownerAccess, "stranger": otherAccess, "viewer": {UserID: otherUser, Allow: "task:view", SharedView: shared}}
	h := approvalServer(f.store, people)
	const checks = `[{"unit":1,"criterion":1,"batch":3,"name":"u1c1","kind":"rule","verdict":"fail","code":1,"excerpt":"open findings: 1","model":"fake","same_model":true,"stale":false},` +
		`{"unit":1,"criterion":2,"batch":2,"name":"u1c2","kind":"rule","verdict":"pass","code":0,"excerpt":"findings fixed","model":"fake","same_model":true,"stale":false},` +
		`{"unit":1,"criterion":3,"batch":1,"name":"u1c3","kind":"rule","verdict":"pass","code":0,"excerpt":"checked","model":"fake","same_model":true,"stale":false}]`
	findings := `[{"seq":1,"unit":1,"criterion":1,"title":"Source data missing","detail":"no ledger","evidence":"worker detail","blocking":true,"state":"open","round":3,"settled_by":null,"plan_digest":"` + digest + `"},` +
		`{"seq":2,"unit":1,"criterion":2,"title":"Totals differ","detail":"","evidence":"complete","blocking":true,"state":"fixed","round":1,"settled_by":null,"plan_digest":"` + digest + `"}]`
	// verification answers the verification state of one GET, each key as compact JSON.
	verification := func(as, id string) (int, map[string]string) {
		t.Helper()
		code, body := send(h, as, http.MethodGet, "/api/tasks/"+id)
		var task map[string]json.RawMessage
		if err := json.Unmarshal(body, &task); err != nil {
			t.Fatalf("get as %s = %d %s", as, code, body)
		}
		out := map[string]string{}
		for _, key := range []string{"plan", "plan_digest", "checks", "findings"} {
			if len(task[key]) == 0 {
				out[key] = "missing"
				continue
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, task[key]); err != nil {
				t.Fatalf("%s = %s: %v", key, task[key], err)
			}
			out[key] = compact.String()
		}
		return code, out
	}

	code, got := verification("owner", f.task.ID)
	if code != http.StatusOK {
		t.Fatalf("owner get = %d %v, want 200", code, got)
	}
	var stored, plan domain.TaskPlan
	if err := json.Unmarshal([]byte(taskText(t, f.owner, `SELECT plan::text FROM tasks.tasks WHERE id = $1`, f.task.ID)), &stored); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got["plan"]), &plan); err != nil || !reflect.DeepEqual(plan, stored) {
		t.Fatalf("plan = %s, want the stored plan", got["plan"])
	}
	if stored.Flow != domain.FlowLight || len(stored.Units) != 1 || len(stored.Units[0].Criteria) != 3 {
		t.Fatalf("stored plan = %+v, want one unit of a light flow with three criteria", stored)
	}
	criteria := stored.Units[0].Criteria
	for i, text := range []string{"Review source data", "Check totals", "Check sources"} {
		if criteria[i].Text != text || criteria[i].Kind != domain.CheckRule || criteria[i].Source != domain.SourceModel {
			t.Fatalf("criterion %d = %+v, want the model's rule %q", i+1, criteria[i], text)
		}
	}
	for key, want := range map[string]string{"plan_digest": `"` + digest + `"`, "checks": checks, "findings": findings} {
		if got[key] != want {
			t.Fatalf("%s = %s, want %s", key, got[key], want)
		}
	}

	code, viewed := verification("viewer", f.task.ID)
	if code != http.StatusOK || viewed["plan"] != got["plan"] || viewed["plan_digest"] != got["plan_digest"] || viewed["checks"] != checks || viewed["findings"] != findings {
		t.Fatalf("viewer get = %d %v, want the owner's plan, checks and findings", code, viewed)
	}
	if code, body := send(h, "stranger", http.MethodGet, "/api/tasks/"+f.task.ID); code != http.StatusNotFound || strings.TrimSpace(string(body)) != `{"error":"no such task"}` {
		t.Fatalf("stranger get = %d %s", code, body)
	}

	manual := reach(t, f.store, "Manual books", domain.Working)
	if code, plain := verification("owner", manual.ID); code != http.StatusOK || plain["plan"] != "null" || plain["plan_digest"] != `""` || plain["checks"] != "[]" || plain["findings"] != "[]" {
		t.Fatalf("manual task = %d %v, want no plan, checks or findings", code, plain)
	}
	planless := reach(t, f.store, "Planless books", domain.Verifying)
	if passed, err := f.store.Record(ctx, ownerAccess, planless.ID, []domain.Check{{Name: "go test", Code: 0}}, nil); err != nil || !passed {
		t.Fatalf("plan-less record = %t %v", passed, err)
	}
	if code, plain := verification("owner", planless.ID); code != http.StatusOK || plain["plan"] != "null" || plain["checks"] != "[]" {
		t.Fatalf("plan-less task = %d %v, want no plan and no checks", code, plain)
	}
}

// TestTaskViewMarksStaleChecks runs examples 1.a to 1.e: a check counts only
// for the current criterion and the current result.
func TestTaskViewMarksStaleChecks(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	store.Enqueuer = openRun2Enqueuer(t, owner)
	store.RunnerReady = func() bool { return true }
	step := scriptVerifierTurns(t, store, task, run)
	h := approvalServer(store, map[string]taskapp.Access{"owner": ownerAccess})
	// checks answers each latest check as unit, criterion, batch, verdict and stale.
	checks := func() string {
		t.Helper()
		code, body := send(h, "owner", http.MethodGet, "/api/tasks/"+task.ID)
		var view struct {
			Checks []map[string]any `json:"checks"`
		}
		if err := json.Unmarshal(body, &view); err != nil || code != http.StatusOK {
			t.Fatalf("get = %d %s", code, body)
		}
		var out []string
		for _, check := range view.Checks {
			out = append(out, fmt.Sprintf("u%vc%v:%v:%v:%v", check["unit"], check["criterion"], check["batch"], check["verdict"], check["stale"]))
		}
		return strings.Join(out, ",")
	}

	step("submit_plan", verifierTestPlan, 100)
	step("task_done", verifierTestResult, 100)
	step("submit_verdict", roundOneVerdict, 100)
	// 1.a: the checks of this plan and this result.
	if got := checks(); got != "u1c1:1:fail:false,u1c2:1:fail:false,u1c3:1:pass:false" {
		t.Errorf("1.a checks = %s", got)
	}
	step("task_done", `{"summary":"complete","detail":"worker detail, second pass"}`, 100)
	// 1.c: a new result that is not verified yet.
	if got := checks(); got != "u1c1:1:fail:true,u1c2:1:fail:true,u1c3:1:pass:true" {
		t.Errorf("1.c checks = %s", got)
	}
	step("submit_verdict", `{"verdicts":[],"resolutions":[{"seq":1,"fixed":false},{"seq":2,"fixed":true}]}`, 100)
	// 1.e: u1c3 is carried onto the new result.
	if got := checks(); got != "u1c1:2:fail:false,u1c2:2:pass:false,u1c3:2:pass:false" {
		t.Errorf("1.e checks = %s", got)
	}
	// 1.b and 1.d: a replaced plan rewords u1c1, keeps u1c2 and drops u1c3.
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET plan = $2::jsonb WHERE id = $1::uuid`, task.ID,
		`{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review the ledger","kind":"rule","source":"model"},{"criterion":2,"text":"Check totals","kind":"rule","source":"model"}]}]}`); err != nil {
		t.Fatal(err)
	}
	if got := checks(); got != "u1c1:2:fail:true,u1c2:2:pass:false,u1c3:2:pass:true" {
		t.Errorf("1.b 1.d checks = %s", got)
	}
}

func TestAppFindingAcceptGuard(t *testing.T) {
	ctx := context.Background()
	f := reviewToLimit(t)
	const where = ` WHERE task_id = $1::uuid AND seq = 1`
	const accept = `UPDATE tasks.review_findings SET state = 'accepted', settled_by = $2::uuid` + where
	// appUpdate runs one statement as upmo_app in a transaction that rolls back.
	appUpdate := func(access taskapp.Access, sql string, args ...any) (string, int64) {
		t.Helper()
		var state string
		var rows int64
		asRole(t, f.owner, "upmo_app", access, false, func(tx pgx.Tx) {
			tag, err := tx.Exec(ctx, sql, args...)
			state = sqlState(err)
			if err == nil {
				rows = tag.RowsAffected()
			}
		})
		return state, rows
	}
	for _, set := range []string{
		`state = 'accepted', settled_by = '` + otherUser + `'::uuid`,
		`title = 'Renamed'`,
		`blocking = false`,
		`evidence = 'forged'`,
		`round = 4`,
		`plan_digest = ''`,
		`state = 'fixed'`,
		`state = 'dismissed'`,
		`settled_by = '` + ownerUser + `'::uuid`,
	} {
		if state, _ := appUpdate(ownerAccess, `UPDATE tasks.review_findings SET `+set+where, f.task.ID); state != "42501" {
			t.Fatalf("app update %s = %q, want 42501", set, state)
		}
	}
	asRole(t, f.owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title) VALUES ($1::uuid, 9, 1, 1, 'Forged')`, f.task.ID); sqlState(err) != "42501" {
			t.Fatalf("app insert = %v, want 42501", err)
		}
	})
	shared := "{" + f.task.ID + "}"
	editor := taskapp.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared}
	if state, rows := appUpdate(editor, accept, f.task.ID, otherUser); state != "" || rows != 0 {
		t.Fatalf("editor accept = %q %d rows, want no error and 0 rows", state, rows)
	}
	asRole(t, f.owner, "upmo_app", ownerAccess, true, func(tx pgx.Tx) {
		tag, err := tx.Exec(ctx, accept, f.task.ID, ownerUser)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("owner accept = %d %v, want 1 row", tag.RowsAffected(), err)
		}
	})
	if got := taskText(t, f.owner, `SELECT state || '|' || settled_by::text FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, f.task.ID); got != "accepted|"+ownerUser {
		t.Fatalf("finding 1 = %q, want accepted by the owner", got)
	}
	if state, rows := appUpdate(ownerAccess, `UPDATE tasks.review_findings SET state = 'open', settled_by = NULL`+where, f.task.ID); state != "" || rows != 0 {
		t.Fatalf("owner reopen = %q %d rows, want no error and 0 rows", state, rows)
	}
	if got := taskText(t, f.owner, `SELECT state FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, f.task.ID); got != "accepted" {
		t.Fatalf("finding 1 after the reopen = %q, want accepted", got)
	}
	verifying, _ := reviewToRoundThree(t)
	if state, rows := appUpdate(ownerAccess, accept, verifying.task.ID, ownerUser); state != "" || rows != 0 {
		t.Fatalf("accept on a Verifying task = %q %d rows, want no error and 0 rows", state, rows)
	}
	for _, tc := range []struct {
		column string
		want   bool
	}{{"state", true}, {"settled_by", true}, {"title", false}, {"blocking", false}, {"round", false}, {"plan_digest", false}} {
		if got := taskBool(t, f.owner, `SELECT has_column_privilege('upmo_app', 'tasks.review_findings', '`+tc.column+`', 'UPDATE') OR $1 = ''`, f.task.ID); got != tc.want {
			t.Fatalf("upmo_app UPDATE on %s = %t, want %t", tc.column, got, tc.want)
		}
	}
}

func TestFollowRefusesAcceptWhileHeld(t *testing.T) {
	f := reviewToLimit(t)
	ctx := context.Background()
	const verify = `UPDATE tasks.tasks SET status = 'Verifying' WHERE id = $1::uuid`
	const closeApproval = `UPDATE tasks.approvals SET state = 'closed', decided_at = now() WHERE task_id = $1::uuid`
	acceptEvent := func(from, to string) string {
		return `INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		SELECT $1::uuid, COALESCE(MAX(seq), 0) + 1, '` + from + `', '` + to + `', 'accept', 'person' FROM tasks.task_events WHERE task_id = $1::uuid`
	}
	// attempt runs statements in one owner-pool transaction and returns its first error.
	attempt := func(statements ...string) error {
		t.Helper()
		tx, err := f.owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, statement := range statements {
			if _, err := tx.Exec(ctx, statement, f.task.ID); err != nil {
				return err
			}
		}
		return nil
	}
	for _, tc := range []struct {
		name       string
		statements []string
	}{
		{"a pending approval holds the accept", []string{acceptEvent("Needs approval", "Verifying"), verify}},
		{"an open blocking finding holds the accept", []string{acceptEvent("Needs approval", "Verifying"), closeApproval, verify}},
	} {
		err := attempt(tc.statements...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Message != "tasks: approval" {
			t.Fatalf("%s: status update = %v, want tasks: approval", tc.name, err)
		}
	}
	if err := attempt(acceptEvent("Working", "Verifying")); sqlState(err) != "23514" {
		t.Fatalf("accept event Working -> Verifying = %v, want SQLSTATE 23514", err)
	}
	if got := taskText(t, f.owner, statusCause, f.task.ID); got != "Needs approval:" {
		t.Fatalf("status:cause = %q, want Needs approval:", got)
	}
	if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != reviewLimitRow {
		t.Fatalf("approvals = %q, want %q", got, reviewLimitRow)
	}
}

func TestFindingPlanDigestIsCopiedAndFixed(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	planned := runnerTask(t, owner, store, "Planned books", domain.Verifying, true)
	planless := runnerTask(t, owner, store, "Planless books", domain.Verifying, true)
	plan, digest, err := domain.AcceptPlan(domain.FlowStandard, []domain.Unit{{Title: "One", Criteria: []domain.Criterion{
		{Text: "First file", Kind: domain.CheckCommand, Target: "one"},
		{Text: "Second file", Kind: domain.CheckCommand, Target: "two"},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlan(ctx, ownerAccess, planned, plan, digest); err != nil {
		t.Fatal(err)
	}
	asRole(t, owner, "upmo_runner", ownerAccess, true, func(tx pgx.Tx) {
		for _, task := range []string{planned, planless} {
			if _, err := tx.Exec(ctx, runnerFindingInsert, task, 1); err != nil {
				t.Fatalf("runner insert on %s: %v", task, err)
			}
		}
	})
	const findingDigest = `SELECT plan_digest FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`
	if got := taskText(t, owner, findingDigest, planned); got != digest {
		t.Fatalf("runner finding on a planned task = %q, want the plan digest %q", got, digest)
	}
	if got := taskText(t, owner, findingDigest, planless); got != "" {
		t.Fatalf("runner finding on a plan-less task = %q, want an empty digest", got)
	}
	zeros := strings.Repeat("0", 64)
	if _, err := owner.Exec(ctx, `INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, plan_digest) VALUES ($1::uuid, 2, 1, 1, 'Gap', $2)`, planned, zeros); err != nil {
		t.Fatal(err)
	}
	if got := taskText(t, owner, `SELECT plan_digest FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 2`, planned); got != digest {
		t.Fatalf("superuser finding = %q, want the plan digest %q", got, digest)
	}
	const rewrite = `UPDATE tasks.review_findings SET plan_digest = $2 WHERE task_id = $1::uuid AND seq = 1`
	if _, err := owner.Exec(ctx, rewrite, planned, zeros); sqlState(err) != "42501" {
		t.Fatalf("superuser rewrite = %v, want 42501", err)
	}
	role, _ := tableOwner(t, owner, []string{"tasks.tasks", "tasks.review_findings"}, nil, false)
	asRole(t, owner, role, ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, rewrite, planned, zeros); sqlState(err) != "42501" {
			t.Fatalf("table owner rewrite = %v, want 42501", err)
		}
	})
	if got := taskText(t, owner, findingDigest, planned); got != digest {
		t.Fatalf("finding digest after the refusals = %q, want %q", got, digest)
	}
}

func TestAcceptedFindingCountsOnlyForItsPlan(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	task := reach(t, store, "Check the books", domain.Verifying)
	plan, digest, err := domain.AcceptPlan(domain.FlowStandard, []domain.Unit{
		{Title: "One", Criteria: []domain.Criterion{
			{Text: "First file", Kind: domain.CheckCommand, Target: "one"},
			{Text: "Second file", Kind: domain.CheckCommand, Target: "two"},
		}},
		{Title: "Two", Criteria: []domain.Criterion{
			{Text: "Third file", Kind: domain.CheckCommand, Target: "three"},
			{Text: "Fourth file", Kind: domain.CheckCommand, Target: "four"},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlan(ctx, ownerAccess, task.ID, plan, digest); err != nil {
		t.Fatal(err)
	}
	record := func(pair [2]int) bool {
		t.Helper()
		passed, err := store.Record(ctx, ownerAccess, task.ID, []domain.Check{plannedCheck(pair[0], pair[1], 0, domain.VerdictPass, "")}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return passed
	}
	others := [][2]int{{1, 1}, {1, 2}, {2, 1}}
	for _, pair := range others {
		if record(pair) {
			t.Fatalf("record %v passed with criterion (2,2) unproven", pair)
		}
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title)
		VALUES ($1::uuid, 1, 2, 2, 'Fourth file is open')`, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		UPDATE tasks.review_findings SET state = 'accepted', settled_by = $2::uuid
		WHERE task_id = $1::uuid AND seq = 1`, task.ID, ownerUser); err != nil {
		t.Fatal(err)
	}
	if !record([2]int{1, 1}) {
		t.Fatal("the accepted finding did not waive criterion (2,2) under its own plan")
	}

	// A new plan changes one criterion text, so its digest differs from the finding's.
	plan.Units[1].Criteria[1].Text = "Fourth file v2"
	next, nextDigest, err := domain.AcceptPlan(domain.FlowStandard, plan.Units, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlan(ctx, ownerAccess, task.ID, next, nextDigest); err != nil {
		t.Fatal(err)
	}
	for _, pair := range others {
		if record(pair) {
			t.Fatalf("record %v passed under the new plan with the acceptance filed under the old one", pair)
		}
	}
	expectEvidence(t, owner, task.ID)
	if !record([2]int{2, 2}) {
		t.Fatal("a passing check for criterion (2,2) did not pass the new plan")
	}
	if got := taskText(t, owner, `SELECT plan_digest FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, task.ID); got != digest {
		t.Fatalf("finding digest = %q, want its first plan's %q", got, digest)
	}
}

const (
	acceptAudits  = `SELECT count(*) FROM audit.pending WHERE action = 'task.finding_accept' AND target_id = $1`
	acceptEvents  = `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND input = 'accept'`
	findingState  = `SELECT state FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`
	approvalStates = `SELECT string_agg(state, ',') FROM tasks.approvals WHERE task_id = $1::uuid`
)

func acceptPath(taskID string, seq any) string {
	return fmt.Sprintf("/api/tasks/%s/findings/%v/accept", taskID, seq)
}

// findingServer is approvalServer with a step-up answer of stepUp.
func findingServer(store postgres.Store, people map[string]taskapp.Access, stepUp bool) http.Handler {
	mux := http.NewServeMux()
	tasks.Handler{
		StepUp: func(*http.Request) bool { return stepUp },
		Book:   store, List: store, View: store, Approvals: store, Findings: store,
		Access: func(r *http.Request) (taskapp.Access, bool) {
			access, ok := people[r.Header.Get("X-As")]
			return access, ok
		},
	}.Mount(mux, nil)
	return mux
}

// postText is one POST as "<code> <body>".
func postText(h http.Handler, as, path string) string {
	code, body := send(h, as, http.MethodPost, path)
	return fmt.Sprintf("%d %s", code, strings.TrimSpace(string(body)))
}

// acceptedBody is the 200 body of accepting finding 1 of reviewToLimit.
func acceptedBody(digest string) string {
	return `{"seq":1,"unit":1,"criterion":1,"title":"Source data missing","detail":"no ledger","evidence":"worker detail","blocking":true,"state":"accepted","round":3,"settled_by":"` + ownerUser + `","plan_digest":"` + digest + `"}`
}

// admittedRun is the task's one admitted run.
func admittedRun(t *testing.T, f reviewFixture) taskapp.Run {
	t.Helper()
	return taskapp.Run{ID: taskText(t, f.owner, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, f.task.ID), TaskID: f.task.ID, State: domain.RunAdmitted}
}

// cancelStore is the fixture store without its enqueuer, whose worker bundle
// has no proposal scout for Cancel to enqueue.
func cancelStore(f reviewFixture) postgres.Store {
	store := f.store
	store.Enqueuer = nil
	return store
}

type viewedFinding struct {
	State      string  `json:"state"`
	SettledBy  *string `json:"settled_by"`
	PlanDigest string  `json:"plan_digest"`
}

type viewedTask struct {
	PlanDigest string          `json:"plan_digest"`
	Findings   []viewedFinding `json:"findings"`
	Events     []struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Phase   string `json:"phase"`
	} `json:"events"`
}

func viewTask(t *testing.T, h http.Handler, taskID string) viewedTask {
	t.Helper()
	code, body := send(h, "owner", http.MethodGet, "/api/tasks/"+taskID)
	if code != http.StatusOK {
		t.Fatalf("owner get = %d %s", code, body)
	}
	return decode[viewedTask](t, body)
}

func TestAcceptLastBlockingFindingWakesVerifier(t *testing.T) {
	ctx := context.Background()
	f := reviewToLimit(t)
	digest := taskText(t, f.owner, `SELECT plan_digest FROM tasks.tasks WHERE id = $1`, f.task.ID)
	approval := approvalID(t, f.owner, f.task.ID)
	spent := taskInt(t, f.owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID)
	h := approvalServer(f.store, map[string]taskapp.Access{"owner": ownerAccess})

	if got := postText(h, "owner", acceptPath(f.task.ID, 1)); got != "200 "+acceptedBody(digest) {
		t.Fatalf("accept = %s, want 200 %s", got, acceptedBody(digest))
	}
	if got := taskText(t, f.owner, `SELECT status || '|' || passes || '|' || failures FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID); got != "Verifying|false|2" {
		t.Fatalf("status|passes|failures = %q, want Verifying|false|2", got)
	}
	if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != "review_limit|Verifying|submit_verdict|Review still finds blocking issues after 3 rounds|closed" {
		t.Fatalf("approvals = %q, want the review_limit hold closed", got)
	}
	if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Needs approval|Verifying|accept|person" {
		t.Fatalf("last event = %q", got)
	}
	if got := taskInt(t, f.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, f.task.ID); got != 1 {
		t.Fatalf("admitted runs = %d, want 1", got)
	}
	if got := taskInt(t, f.owner, acceptAudits, f.task.ID); got != 1 {
		t.Fatalf("accept audit rows = %d, want 1", got)
	}
	if got := taskText(t, f.owner, `SELECT (changes #>> '{values,state,to}') || '|' || (changes #>> '{values,status,to}') FROM audit.pending WHERE action = 'task.finding_accept' AND target_id = $1`, f.task.ID); got != "accepted|Verifying" {
		t.Fatalf("accept audit values = %q, want accepted|Verifying", got)
	}
	view := viewTask(t, h, f.task.ID)
	if got := view.Findings[0]; got.State != "accepted" || got.SettledBy == nil || *got.SettledBy != ownerUser {
		t.Fatalf("finding 1 = %+v, want accepted by the owner", got)
	}
	if last := view.Events[len(view.Events)-1]; last.Type != "accept" || last.Message != "Findings accepted" || last.Phase != string(domain.Verifying) {
		t.Fatalf("last event = %+v, want accept, Findings accepted, Verifying", last)
	}

	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected model call", http.StatusBadRequest)
	}))
	defer closeServer()
	if err := verifierWorker(f.store, client).RunTaskTurn(ctx, taskJob(f.task, admittedRun(t, f), 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("gateway calls = %d, want 0", calls.Load())
	}
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Done) {
		t.Fatalf("status = %s, want Done", got)
	}
	if got := taskInt(t, f.owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID); got != spent {
		t.Fatalf("spent = %d, want %d", got, spent)
	}
	if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Verifying|Done|pass|core" {
		t.Fatalf("last event = %q, want Verifying|Done|pass|core", got)
	}
	if got := postText(h, "owner", "/api/approvals/"+approval+"/approve"); got != `409 {"error":"the task is no longer waiting"}` {
		t.Fatalf("approve the closed hold = %s", got)
	}
}

func TestAdvisoryAcceptKeepsReviewHold(t *testing.T) {
	ctx := context.Background()
	f := reviewToLimit(t)
	if _, err := f.owner.Exec(ctx, `
		INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking)
		VALUES ($1::uuid, 3, 1, 3, 'Style', '', 'anything', false)`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	people := map[string]taskapp.Access{"owner": ownerAccess}
	down := f.store
	down.RunnerReady = func() bool { return false }
	h := approvalServer(down, people)

	if got := postText(h, "owner", acceptPath(f.task.ID, 3)); !strings.HasPrefix(got, "200 ") || !strings.Contains(got, `"blocking":false,"state":"accepted"`) {
		t.Fatalf("advisory accept = %s, want 200 accepted", got)
	}
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.NeedsApproval) {
		t.Fatalf("status = %s, want Needs approval", got)
	}
	if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != reviewLimitRow {
		t.Fatalf("approvals = %q, want %q", got, reviewLimitRow)
	}
	if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 0 {
		t.Fatalf("live runs = %d, want 0", got)
	}
	if got := taskText(t, f.owner, findingsQuery, f.task.ID); got != "1:1:1:true:open:3,2:1:2:true:fixed:1,3:1:3:false:accepted:1" {
		t.Fatalf("findings = %q", got)
	}

	if got := postText(h, "owner", acceptPath(f.task.ID, 1)); got != `503 {"error":"task runner unavailable"}` {
		t.Fatalf("last blocking accept with the runner down = %s", got)
	}
	if got := taskText(t, f.owner, findingState, f.task.ID); got != "open" {
		t.Fatalf("finding 1 = %q, want open", got)
	}
	if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != reviewLimitRow {
		t.Fatalf("approvals after the 503 = %q, want %q", got, reviewLimitRow)
	}
	if got := taskInt(t, f.owner, acceptAudits+` AND changes #>> '{values,seq,to}' = '1'`, f.task.ID); got != 0 {
		t.Fatalf("seq 1 accept audit rows = %d, want 0", got)
	}

	if got := postText(approvalServer(f.store, people), "owner", acceptPath(f.task.ID, 1)); !strings.HasPrefix(got, "200 ") {
		t.Fatalf("last blocking accept with the runner up = %s", got)
	}
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Verifying) {
		t.Fatalf("status = %s, want Verifying", got)
	}
}

func TestAcceptFindingOnlyOwner(t *testing.T) {
	ctx := context.Background()
	f := reviewToLimit(t)
	shared := "{" + f.task.ID + "}"
	people := map[string]taskapp.Access{
		"owner":    ownerAccess,
		"editor":   {UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared},
		"viewer":   {UserID: otherUser, Allow: "task:view", SharedView: shared},
		"stranger": otherAccess,
		"narrow":   {UserID: ownerUser, Allow: "task:view"},
	}
	h := findingServer(f.store, people, true)
	held := func(label string) {
		t.Helper()
		if got := taskText(t, f.owner, findingState, f.task.ID); got != "open" {
			t.Fatalf("%s: finding 1 = %q, want open", label, got)
		}
		if got := taskText(t, f.owner, approvalStates, f.task.ID); got != "pending" {
			t.Fatalf("%s: approval = %q, want pending", label, got)
		}
		if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("%s: status = %s, want Needs approval", label, got)
		}
	}
	for _, tc := range []struct {
		who, want string
		err       error
	}{
		{"editor", `403 {"error":"only the owner decides this task"}`, taskapp.ErrApprovalOwner},
		{"viewer", `403 {"error":"unauthorized"}`, taskapp.ErrAccess},
		{"stranger", `404 {"error":"no such finding"}`, taskapp.ErrNoFinding},
	} {
		if _, err := taskapp.AcceptFinding(ctx, f.store, people[tc.who], f.task.ID, "1"); !errors.Is(err, tc.err) {
			t.Fatalf("%s app accept = %v, want %v", tc.who, err, tc.err)
		}
		if got := postText(h, tc.who, acceptPath(f.task.ID, 1)); got != tc.want {
			t.Fatalf("%s accept = %s, want %s", tc.who, got, tc.want)
		}
		held(tc.who)
	}
	if got := postText(findingServer(f.store, people, false), "owner", acceptPath(f.task.ID, 1)); got != `403 {"error":"sign in again"}` {
		t.Fatalf("owner accept without step-up = %s", got)
	}
	held("owner without step-up")
	if got := postText(h, "narrow", acceptPath(f.task.ID, 1)); got != `403 {"error":"unauthorized"}` {
		t.Fatalf("owner accept without task:edit = %s", got)
	}
	held("owner without task:edit")
	req := httptest.NewRequest(http.MethodPost, acceptPath(f.task.ID, 1), nil)
	req.Header.Set("X-As", "owner")
	req.Header.Set("Authorization", "Bearer x")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := fmt.Sprintf("%d %s", rec.Code, strings.TrimSpace(rec.Body.String())); got != `403 {"error":"needs a signed-in person"}` {
		t.Fatalf("owner accept with a bearer token = %s", got)
	}
	held("owner with a bearer token")
	for _, seq := range []string{"abc", "0", "-1", "2147483648", "99"} {
		if got := postText(h, "owner", acceptPath(f.task.ID, seq)); got != `404 {"error":"no such finding"}` {
			t.Fatalf("owner accept of seq %s = %s", seq, got)
		}
	}
	if got := postText(h, "owner", acceptPath("nope", 1)); got != `400 {"error":"the task input was refused"}` {
		t.Fatalf("owner accept on task nope = %s", got)
	}
	held("owner with bad path values")
	if got := taskInt(t, f.owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.finding_accept' AND $1 <> ''`, f.task.ID); got != 0 {
		t.Fatalf("accept audit rows = %d, want 0", got)
	}
}

func TestAcceptFindingStatusRules(t *testing.T) {
	ctx := context.Background()
	people := map[string]taskapp.Access{"owner": ownerAccess}

	t.Run("Working", func(t *testing.T) {
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		step := scriptVerifierTurns(t, store, task, run)
		step("submit_plan", verifierTestPlan, 100)
		step("task_done", verifierTestResult, 100)
		step("submit_verdict", `{"verdicts":[`+
			`{"unit":1,"criterion":1,"verdict":"fail","reason":"source data missing","findings":[{"title":"Source data missing","detail":"no ledger","evidence":"worker detail","blocking":true}]},`+
			`{"unit":1,"criterion":2,"verdict":"fail","reason":"totals differ","findings":[{"title":"Totals differ","evidence":"not in the result","blocking":true}]},`+
			`{"unit":1,"criterion":3,"verdict":"pass","reason":"checked"}]}`, 100)
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %s, want Working", got)
		}
		h := approvalServer(store, people)
		if got := postText(h, "owner", acceptPath(task.ID, 1)); !strings.HasPrefix(got, "200 ") || !strings.Contains(got, `"state":"accepted"`) {
			t.Fatalf("accept in Working = %s, want 200 accepted", got)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %s, want Working", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.approvals WHERE task_id = $1::uuid`, task.ID); got != 0 {
			t.Fatalf("approvals = %d, want 0", got)
		}
		if got := taskInt(t, owner, liveRunsQuery, task.ID); got != 1 {
			t.Fatalf("live runs = %d, want 1", got)
		}
		if got := postText(h, "owner", acceptPath(task.ID, 1)); got != `409 {"error":"the finding is already settled"}` {
			t.Fatalf("second accept = %s", got)
		}
	})

	t.Run("Verifying", func(t *testing.T) {
		f, _ := reviewToRoundThree(t)
		if got := postText(approvalServer(f.store, people), "owner", acceptPath(f.task.ID, 1)); got != `409 {"error":"the task is busy, try again"}` {
			t.Fatalf("accept in Verifying = %s", got)
		}
		if got := taskText(t, f.owner, findingState, f.task.ID); got != "open" {
			t.Fatalf("finding 1 = %q, want open", got)
		}
	})

	t.Run("Settled and Failed", func(t *testing.T) {
		f := reviewToLimit(t)
		h := approvalServer(f.store, people)
		if got := postText(h, "owner", acceptPath(f.task.ID, 2)); got != `409 {"error":"the finding is already settled"}` {
			t.Fatalf("accept of a fixed finding = %s", got)
		}
		if _, err := cancelStore(f).Cancel(ctx, ownerAccess, f.task.ID); err != nil {
			t.Fatal(err)
		}
		if got := postText(h, "owner", acceptPath(f.task.ID, 1)); got != `409 {"error":"the task cannot take that step"}` {
			t.Fatalf("accept on a Failed task = %s", got)
		}
		if got := taskText(t, f.owner, findingState, f.task.ID); got != "open" {
			t.Fatalf("finding 1 = %q, want open", got)
		}
	})

	t.Run("Planning", func(t *testing.T) {
		owner, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		if _, err := owner.Exec(ctx, `
			INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking)
			VALUES ($1::uuid, 1, 1, 1, 'Source data missing', 'no ledger', 'worker detail', true)`, task.ID); err != nil {
			t.Fatal(err)
		}
		// The accept body is never read, so a body that is not JSON still accepts.
		req := httptest.NewRequest(http.MethodPost, acceptPath(task.ID, 1), strings.NewReader("{not-json"))
		req.Header.Set("X-As", "owner")
		rec := httptest.NewRecorder()
		approvalServer(store, people).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"accepted"`) {
			t.Fatalf("accept in Planning with a non-JSON body = %d %s, want 200 accepted", rec.Code, rec.Body.String())
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
			t.Fatalf("status = %s, want Planning", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.approvals WHERE task_id = $1::uuid`, task.ID); got != 0 {
			t.Fatalf("approvals = %d, want 0", got)
		}
	})

	t.Run("Preparing", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := runnerTask(t, owner, store, "Prepare the books", domain.Preparing, true)
		h := approvalServer(store, people)
		if got := postText(h, "owner", acceptPath(task, 1)); got != `404 {"error":"no such finding"}` {
			t.Fatalf("accept in Preparing with no finding = %s", got)
		}
		if _, err := owner.Exec(ctx, `
			INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking)
			VALUES ($1::uuid, 1, 1, 1, 'Source data missing', 'no ledger', 'worker detail', true)`, task); err != nil {
			t.Fatal(err)
		}
		if got := postText(h, "owner", acceptPath(task, 1)); got != `409 {"error":"the task is busy, try again"}` {
			t.Fatalf("accept in Preparing = %s", got)
		}
		if got := taskText(t, owner, findingState, task); got != "open" {
			t.Fatalf("finding 1 = %q, want open", got)
		}
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `UPDATE tasks.review_findings SET state = 'accepted', settled_by = $2::uuid WHERE task_id = $1::uuid AND seq = 1`, task, ownerUser)
			if err != nil || tag.RowsAffected() != 0 {
				t.Fatalf("app accept in Preparing = %d rows %v, want no error and 0 rows", tag.RowsAffected(), err)
			}
		})
	})

	t.Run("Done", func(t *testing.T) {
		f := reviewToLimit(t)
		h := approvalServer(f.store, people)
		if got := postText(h, "owner", acceptPath(f.task.ID, 1)); !strings.HasPrefix(got, "200 ") {
			t.Fatalf("waking accept = %s", got)
		}
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unexpected model call", http.StatusBadRequest)
		}))
		defer closeServer()
		if err := verifierWorker(f.store, client).RunTaskTurn(ctx, taskJob(f.task, admittedRun(t, f), 1, time.Now())); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Done) {
			t.Fatalf("status = %s, want Done", got)
		}
		if _, err := f.owner.Exec(ctx, `
			INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking)
			VALUES ($1::uuid, 3, 1, 3, 'Sources thin', '', 'complete', true)`, f.task.ID); err != nil {
			t.Fatal(err)
		}
		if got := postText(h, "owner", acceptPath(f.task.ID, 3)); got != `409 {"error":"the task cannot take that step"}` {
			t.Fatalf("accept on a Done task = %s", got)
		}
		if got := taskText(t, f.owner, `SELECT state FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 3`, f.task.ID); got != "open" {
			t.Fatalf("finding 3 = %q, want open", got)
		}
	})
}

func TestAcceptFindingRaces(t *testing.T) {
	ctx := context.Background()
	people := map[string]taskapp.Access{"owner": ownerAccess}

	t.Run("accept then cancel", func(t *testing.T) {
		f := reviewToLimit(t)
		h := approvalServer(f.store, people)
		if got := postText(h, "owner", acceptPath(f.task.ID, 1)); !strings.HasPrefix(got, "200 ") {
			t.Fatalf("accept = %s", got)
		}
		if got := postText(h, "owner", acceptPath(f.task.ID, 1)); got != `409 {"error":"the task is busy, try again"}` {
			t.Fatalf("second accept after the wake = %s", got)
		}
		if _, err := cancelStore(f).Cancel(ctx, ownerAccess, f.task.ID); err != nil {
			t.Fatal(err)
		}
		if got := taskText(t, f.owner, statusCause, f.task.ID); got != "Failed:" {
			t.Fatalf("status:cause = %q, want Failed:", got)
		}
		if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 0 {
			t.Fatalf("live runs = %d, want 0", got)
		}
		if got := taskText(t, f.owner, approvalStates, f.task.ID); got != "closed" {
			t.Fatalf("approval = %q, want closed", got)
		}
		if got := taskText(t, f.owner, findingState, f.task.ID); got != "accepted" {
			t.Fatalf("finding 1 = %q, want accepted", got)
		}
	})

	t.Run("two last accepts wake once", func(t *testing.T) {
		f := reviewToLimit(t)
		if _, err := f.owner.Exec(ctx, `
			INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking)
			VALUES ($1::uuid, 3, 1, 3, 'Sources thin', '', 'complete', true)`, f.task.ID); err != nil {
			t.Fatal(err)
		}
		h := approvalServer(f.store, people)
		start := make(chan struct{})
		got := make([]string, 2)
		var wg sync.WaitGroup
		for i, seq := range []int{1, 3} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got[i] = postText(h, "owner", acceptPath(f.task.ID, seq))
			}()
		}
		close(start)
		wg.Wait()
		for i, reply := range got {
			if !strings.HasPrefix(reply, "200 ") {
				t.Fatalf("accept %d = %s, want 200", i, reply)
			}
		}
		if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Verifying) {
			t.Fatalf("status = %s, want Verifying", got)
		}
		if got := taskInt(t, f.owner, acceptEvents, f.task.ID); got != 1 {
			t.Fatalf("accept events = %d, want 1", got)
		}
		if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 1 {
			t.Fatalf("live runs = %d, want 1", got)
		}
		if got := taskText(t, f.owner, approvalStates, f.task.ID); got != "closed" {
			t.Fatalf("approval = %q, want closed", got)
		}
	})
}

func TestStaleAcceptanceIsJudgedAgain(t *testing.T) {
	ctx := context.Background()
	f := reviewToLimit(t)
	digest := taskText(t, f.owner, `SELECT plan_digest FROM tasks.tasks WHERE id = $1`, f.task.ID)
	h := approvalServer(f.store, map[string]taskapp.Access{"owner": ownerAccess})
	if got := postText(h, "owner", acceptPath(f.task.ID, 1)); got != "200 "+acceptedBody(digest) {
		t.Fatalf("accept = %s", got)
	}
	next := strings.Repeat("a", 64)
	if _, err := f.owner.Exec(ctx, `UPDATE tasks.tasks SET plan_digest = $2 WHERE id = $1::uuid`, f.task.ID, next); err != nil {
		t.Fatal(err)
	}
	step := scriptVerifierTurns(t, f.store, f.task, admittedRun(t, f))
	request := step("submit_verdict", `{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"ok"}]}`, 100)
	if len(request.Messages) == 0 {
		t.Fatal("the verifier sent no prompt")
	}
	prompt := request.Messages[0].Text
	if !strings.Contains(prompt, "\nu1c1 [rule] Review source data") || strings.Contains(prompt, "u1c2 [rule]") || strings.Contains(prompt, "u1c3 [rule]") {
		t.Fatalf("verifier prompt = %q, want only u1c1 judged again", prompt)
	}
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Done) {
		t.Fatalf("status = %s, want Done", got)
	}
	view := viewTask(t, h, f.task.ID)
	if view.PlanDigest != next || view.Findings[0].PlanDigest != digest {
		t.Fatalf("plan_digest = %q, finding 1 plan_digest = %q, want %q and %q", view.PlanDigest, view.Findings[0].PlanDigest, next, digest)
	}
}
