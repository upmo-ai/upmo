//go:build integration

package postgres_test

import (
	"context"
	"io/fs"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const runnerFindingInsert = `
	INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking, round)
	VALUES ($1::uuid, $2, 1, 1, 'Gap', '', 'worker detail', true, 1)`

// runnerTask reaches status and marks the task runner-owned.
func runnerTask(t *testing.T, owner *pgxpool.Pool, store postgres.Store, goal string, status domain.Status, runnerOwned bool) string {
	t.Helper()
	task := reach(t, store, goal, status)
	if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET runner_owned = $2 WHERE id = $1::uuid`, task.ID, runnerOwned); err != nil {
		t.Fatal(err)
	}
	return task.ID
}

func runnerExecState(t *testing.T, owner *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var state string
	asRole(t, owner, "upmo_runner", ownerAccess, false, func(tx pgx.Tx) {
		_, err := tx.Exec(context.Background(), sql, args...)
		state = sqlState(err)
		if err != nil && state == "" {
			t.Fatalf("%s: %v", sql, err)
		}
	})
	return state
}

func TestRunnerFindingInsertGuard(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	verifying := runnerTask(t, owner, store, "Verify the books", domain.Verifying, true)
	working := runnerTask(t, owner, store, "Work the books", domain.Working, true)
	personal := runnerTask(t, owner, store, "Owner books", domain.Verifying, false)

	for name, sql := range map[string]string{
		"state":      `INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, state) VALUES ($1::uuid, 1, 1, 1, 'Gap', 'accepted')`,
		"settled_by": `INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, settled_by) VALUES ($1::uuid, 1, 1, 1, 'Gap', '` + ownerUser + `'::uuid)`,
	} {
		if got := runnerExecState(t, owner, sql, verifying); got != "42501" {
			t.Fatalf("runner insert naming %s = %q, want 42501", name, got)
		}
	}
	asRole(t, owner, "upmo_runner", ownerAccess, true, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, runnerFindingInsert, verifying, 1); err != nil {
			t.Fatalf("runner insert on its Verifying task: %v", err)
		}
	})
	if got := taskText(t, owner, `SELECT state || '|' || COALESCE(settled_by::text, 'NULL') FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, verifying); got != "open|NULL" {
		t.Fatalf("runner finding = %q, want open|NULL", got)
	}
	for access, want := range map[*taskapp.Access]int{&ownerAccess: 1, &otherAccess: 0} {
		asRole(t, owner, "upmo_runner", *access, false, func(tx pgx.Tx) {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.review_findings WHERE task_id = $1::uuid`, verifying).Scan(&n); err != nil || n != want {
				t.Fatalf("runner select as %s = %d %v, want %d rows", access.UserID, n, err, want)
			}
		})
	}
	if got := runnerExecState(t, owner, runnerFindingInsert, working, 1); got != "42501" {
		t.Fatalf("runner insert on a Working task = %q, want 42501", got)
	}
	if got := runnerExecState(t, owner, runnerFindingInsert, personal, 1); got != "42501" {
		t.Fatalf("runner insert on a task it does not own = %q, want 42501", got)
	}
	asRole(t, owner, "upmo_runner", otherAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, runnerFindingInsert, verifying, 2); sqlState(err) != "42501" {
			t.Fatalf("runner insert on another owner's task = %v, want 42501", err)
		}
	})
	if _, err := store.Pool.Exec(ctx, runnerFindingInsert, verifying, 3); sqlState(err) != "42501" {
		t.Fatalf("app insert finding = %v, want 42501", err)
	}
}

func TestRunnerFindingUpdateGuard(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	task := runnerTask(t, owner, store, "Verify the books", domain.Verifying, true)
	if _, err := owner.Exec(ctx, `INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, evidence) VALUES ($1::uuid, 1, 1, 1, 'Gap', 'worker detail')`, task); err != nil {
		t.Fatal(err)
	}
	for _, set := range []string{
		"state = 'accepted'",
		"settled_by = '" + ownerUser + "'::uuid",
		"title = 'Renamed'",
		"blocking = false",
		"evidence = 'forged'",
		"round = round",
		"state = 'dismissed'",
	} {
		if got := runnerExecState(t, owner, `UPDATE tasks.review_findings SET `+set+` WHERE task_id = $1::uuid AND seq = 1`, task); got != "42501" {
			t.Fatalf("runner update %s = %q, want 42501", set, got)
		}
	}
	asRole(t, owner, "upmo_runner", ownerAccess, true, func(tx pgx.Tx) {
		tag, err := tx.Exec(ctx, `UPDATE tasks.review_findings SET state = 'fixed' WHERE task_id = $1::uuid AND seq = 1`, task)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("runner fix = %d %v, want 1 row", tag.RowsAffected(), err)
		}
	})
	asRole(t, owner, "upmo_runner", ownerAccess, true, func(tx pgx.Tx) {
		tag, err := tx.Exec(ctx, `UPDATE tasks.review_findings SET state = 'open' WHERE task_id = $1::uuid AND seq = 1`, task)
		if err != nil || tag.RowsAffected() != 0 {
			t.Fatalf("runner reopen = %d %v, want 0 rows", tag.RowsAffected(), err)
		}
	})
	if got := taskText(t, owner, `SELECT state FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, task); got != "fixed" {
		t.Fatalf("finding state = %q, want fixed", got)
	}
	if taskBool(t, owner, `SELECT has_column_privilege('upmo_app', 'tasks.review_findings', 'title', 'UPDATE') OR $1 = ''`, task) {
		t.Fatal("upmo_app may update finding title")
	}
}

const (
	roundOneVerdict = `{"verdicts":[` +
		`{"unit":1,"criterion":1,"verdict":"fail","reason":"source data missing","findings":[{"title":"Source data missing","detail":"no ledger","evidence":"worker detail","blocking":true}]},` +
		`{"unit":1,"criterion":2,"verdict":"fail","reason":"totals differ","findings":[{"title":"Totals differ","evidence":"complete","blocking":true}]},` +
		`{"unit":1,"criterion":3,"verdict":"pass","reason":"checked"}]}`
	roundTwoSystem  = "You are verifying a task result. Judge each listed criterion and each open finding only from the result below. Call submit_verdict once with one verdict per listed criterion and one resolution per open finding: fixed true or false."
	reviewLimitRow  = "review_limit|Verifying|submit_verdict|Review still finds blocking issues after 3 rounds|pending"
	unknownHoldRow  = "unknown|Verifying|submit_verdict|Verification could not decide every criterion|pending"
	findingsQuery   = `SELECT COALESCE(string_agg(seq || ':' || unit || ':' || criterion || ':' || blocking || ':' || state || ':' || round, ',' ORDER BY seq), '') FROM tasks.review_findings WHERE task_id = $1::uuid`
	approvalQuery   = `SELECT string_agg(reason || '|' || from_status || '|' || tool || '|' || action || '|' || state, ',' ORDER BY created_at) FROM tasks.approvals WHERE task_id = $1::uuid`
	lastEventQuery  = `SELECT from_status || '|' || to_status || '|' || input || '|' || actor FROM tasks.task_events WHERE task_id = $1::uuid ORDER BY seq DESC LIMIT 1`
	statusCause     = `SELECT status || ':' || cause FROM tasks.tasks WHERE id = $1::uuid`
	liveRunsQuery   = `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`
	latestBatchRows = `SELECT string_agg(name || ':' || verdict || ':' || code || ':' || excerpt, ',' ORDER BY seq) FROM tasks.checks WHERE task_id = $1::uuid AND batch = (SELECT max(batch) FROM tasks.checks WHERE task_id = $1::uuid)`
)

type reviewFixture struct {
	owner *pgxpool.Pool
	store postgres.Store
	task  taskapp.Task
	run   taskapp.Run
	step  func(tool, args string, cost int64) verifierRequest
}

// reviewToRoundThree runs example 1.f up to its third review: round 1 files
// two blocking findings, round 2 fixes one, and the task is Verifying again.
func reviewToRoundThree(t *testing.T) (reviewFixture, verifierRequest) {
	t.Helper()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	store.Enqueuer = openRun2Enqueuer(t, owner)
	store.RunnerReady = func() bool { return true }
	f := reviewFixture{owner: owner, store: store, task: task, run: run, step: scriptVerifierTurns(t, store, task, run)}
	f.step("submit_plan", verifierTestPlan, 100)
	f.step("task_done", verifierTestResult, 100)
	f.step("submit_verdict", roundOneVerdict, 100)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("round 1 status = %s, want Working", got)
	}
	f.step("task_done", verifierTestResult, 100)
	request := f.step("submit_verdict", `{"verdicts":[],"resolutions":[{"seq":1,"fixed":false},{"seq":2,"fixed":true}]}`, 100)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("round 2 status = %s, want Working", got)
	}
	f.step("task_done", verifierTestResult, 100)
	return f, request
}

// reviewToLimit runs example 1.f to its review_limit hold.
func reviewToLimit(t *testing.T) reviewFixture {
	t.Helper()
	f, _ := reviewToRoundThree(t)
	f.step("submit_verdict", `{"verdicts":[],"resolutions":[{"seq":1,"fixed":false}]}`, 100)
	return f
}

func TestReviewerRoundOneStoresGatedFindings(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	step := scriptVerifierTurns(t, store, task, run)
	step("submit_plan", verifierTestPlan, 100)
	step("task_done", verifierTestResult, 100)
	step("submit_verdict", `{"verdicts":[`+
		`{"unit":1,"criterion":1,"verdict":"fail","reason":"source data missing","findings":[{"title":"Source data missing","detail":"no ledger","evidence":"worker detail","blocking":true}]},`+
		`{"unit":1,"criterion":2,"verdict":"fail","reason":"totals differ","findings":[{"title":"Totals differ","evidence":"not in the result","blocking":true}]},`+
		`{"unit":1,"criterion":3,"verdict":"pass","reason":"checked"}]}`, 100)
	if got := taskText(t, owner, findingsQuery, task.ID); got != "1:1:1:true:open:1,2:1:2:false:open:1" {
		t.Fatalf("findings = %q", got)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %s, want Working", got)
	}
	if got := taskText(t, owner, `SELECT string_agg(name || ':' || verdict, ',' ORDER BY seq) FROM tasks.checks WHERE task_id = $1::uuid AND batch = 1`, task.ID); got != "u1c1:fail,u1c2:fail,u1c3:pass" {
		t.Fatalf("batch 1 = %q", got)
	}
	history, err := store.LoadHistory(ctx, ownerAccess, task.ID, run.ID)
	if err != nil || len(history) == 0 {
		t.Fatalf("history = %+v %v", history, err)
	}
	last := history[len(history)-1].Text
	if !strings.Contains(last, `- finding 1 u1c1: <untrust source="finding">`) || strings.Contains(last, "finding 2") {
		t.Fatalf("rework message = %q", last)
	}
}

func TestReviewerHoldsAtReviewLimit(t *testing.T) {
	f, request := reviewToRoundThree(t)
	prompt := request.Messages[0].Text
	if !strings.Contains(prompt, "Open findings:\n#1 u1c1 ") || !strings.Contains(prompt, "#2 u1c2 ") || strings.Contains(prompt, "u1c3 [rule]") || request.System != roundTwoSystem {
		t.Fatalf("round 2 system %q prompt %q", request.System, prompt)
	}
	if got := taskText(t, f.owner, `SELECT string_agg(seq || ':' || state || ':' || round, ',' ORDER BY seq) FROM tasks.review_findings WHERE task_id = $1::uuid`, f.task.ID); got != "1:open:2,2:fixed:1" {
		t.Fatalf("round 2 findings = %q", got)
	}
	if got := taskText(t, f.owner, `SELECT string_agg(name || ':' || verdict || ':' || code || ':' || excerpt, ',' ORDER BY seq) FROM tasks.checks WHERE task_id = $1::uuid AND batch = 2`, f.task.ID); got != "u1c1:fail:1:open findings: 1,u1c2:pass:0:findings fixed" {
		t.Fatalf("batch 2 = %q", got)
	}
	f.step("submit_verdict", `{"verdicts":[],"resolutions":[{"seq":1,"fixed":false}]}`, 100)
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.NeedsApproval) {
		t.Fatalf("round 3 status = %s, want Needs approval", got)
	}
	if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != reviewLimitRow {
		t.Fatalf("approvals = %q", got)
	}
	if got := taskText(t, f.owner, `SELECT state || ':' || round FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, f.task.ID); got != "open:3" {
		t.Fatalf("finding 1 = %q, want open:3", got)
	}
	if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Verifying|Needs approval|hold|core" {
		t.Fatalf("last event = %q", got)
	}
	if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 0 {
		t.Fatalf("live runs = %d, want 0", got)
	}
	if got := taskInt(t, f.owner, `SELECT failures FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID); got != 2 {
		t.Fatalf("failures = %d, want 2", got)
	}
}

func TestApproveReviewLimitGrantsOneMoreRound(t *testing.T) {
	f := reviewToLimit(t)
	h := approvalServer(f.store, map[string]taskapp.Access{"owner": ownerAccess})
	if code, body := send(h, "owner", http.MethodPost, "/api/approvals/"+approvalID(t, f.owner, f.task.ID)+"/approve"); code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, body)
	}
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Working) {
		t.Fatalf("status = %s, want Working", got)
	}
	if got := taskText(t, f.owner, `SELECT string_agg(state, ',') FROM tasks.approvals WHERE task_id = $1::uuid`, f.task.ID); got != "approved" {
		t.Fatalf("approval = %q", got)
	}
	if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Needs approval|Working|approve|person" {
		t.Fatalf("last event = %q", got)
	}
	if got := taskText(t, f.owner, `SELECT failures || ':' || stalls || ':' || last_gap FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID); got != "0:0:" {
		t.Fatalf("brakes = %q, want 0:0:", got)
	}
	if got := taskText(t, f.owner, `SELECT state || ':' || round FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, f.task.ID); got != "open:3" {
		t.Fatalf("finding 1 = %q, want open:3", got)
	}
	if got := taskInt(t, f.owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, f.task.ID); got != 1 {
		t.Fatalf("admitted runs = %d, want 1", got)
	}
	run := taskapp.Run{ID: taskText(t, f.owner, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, f.task.ID), TaskID: f.task.ID, State: domain.RunAdmitted}
	step := scriptVerifierTurns(t, f.store, f.task, run)
	step("task_done", `{"summary":"complete","detail":"worker detail fixed"}`, 100)
	step("submit_verdict", `{"verdicts":[],"resolutions":[{"seq":1,"fixed":true}]}`, 100)
	if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Done) {
		t.Fatalf("round 4 status = %s, want Done", got)
	}
	if got := taskText(t, f.owner, `SELECT state FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, f.task.ID); got != "fixed" {
		t.Fatalf("finding 1 = %q, want fixed", got)
	}
	if got := taskText(t, f.owner, latestBatchRows, f.task.ID); got != "u1c1:pass:0:findings fixed,u1c2:pass:0:carried from an earlier round,u1c3:pass:0:carried from an earlier round" {
		t.Fatalf("round 4 batch = %q", got)
	}
}

func TestDenyReviewLimitFails(t *testing.T) {
	f := reviewToLimit(t)
	h := approvalServer(f.store, map[string]taskapp.Access{"owner": ownerAccess})
	if code, body := send(h, "owner", http.MethodPost, "/api/approvals/"+approvalID(t, f.owner, f.task.ID)+"/deny"); code != http.StatusOK {
		t.Fatalf("deny = %d %s", code, body)
	}
	if got := taskText(t, f.owner, statusCause, f.task.ID); got != "Failed:review_limit" {
		t.Fatalf("status:cause = %q", got)
	}
	if got := taskText(t, f.owner, `SELECT string_agg(state, ',') FROM tasks.approvals WHERE task_id = $1::uuid`, f.task.ID); got != "denied" {
		t.Fatalf("approval = %q", got)
	}
	if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Needs approval|Failed|deny|person" {
		t.Fatalf("last event = %q", got)
	}
}

func TestReviewerHoldsOnUnknown(t *testing.T) {
	hold := func(t *testing.T, verdict string) (reviewFixture, http.Handler) {
		t.Helper()
		owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		store.Enqueuer = openRun2Enqueuer(t, owner)
		store.RunnerReady = func() bool { return true }
		f := reviewFixture{owner: owner, store: store, task: task, run: run, step: scriptVerifierTurns(t, store, task, run)}
		f.step("submit_plan", verifierTestPlan, 100)
		f.step("task_done", verifierTestResult, 100)
		f.step("submit_verdict", verdict, 100)
		if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %s, want Needs approval", got)
		}
		if got := taskText(t, owner, approvalQuery, task.ID); got != unknownHoldRow {
			t.Fatalf("approvals = %q", got)
		}
		return f, approvalServer(store, map[string]taskapp.Access{"owner": ownerAccess})
	}
	t.Run("unknown verdict then approve", func(t *testing.T) {
		f, h := hold(t, `{"verdicts":[{"unit":1,"criterion":1,"verdict":"unknown","reason":"cannot tell"},{"unit":1,"criterion":2,"verdict":"pass","reason":"ok"},{"unit":1,"criterion":3,"verdict":"pass","reason":"ok"}]}`)
		if code, body := send(h, "owner", http.MethodPost, "/api/approvals/"+approvalID(t, f.owner, f.task.ID)+"/approve"); code != http.StatusOK {
			t.Fatalf("approve = %d %s", code, body)
		}
		if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.Working) {
			t.Fatalf("status = %s, want Working", got)
		}
	})
	t.Run("incomplete verdict then deny", func(t *testing.T) {
		f, h := hold(t, verifierTestPass)
		if code, body := send(h, "owner", http.MethodPost, "/api/approvals/"+approvalID(t, f.owner, f.task.ID)+"/deny"); code != http.StatusOK {
			t.Fatalf("deny = %d %s", code, body)
		}
		if got := taskText(t, f.owner, statusCause, f.task.ID); got != "Failed:unknown" {
			t.Fatalf("status:cause = %q", got)
		}
	})
	t.Run("unknown wins over the review limit", func(t *testing.T) {
		f, _ := reviewToRoundThree(t)
		f.step("submit_verdict", `{"verdicts":[]}`, 100)
		if got := taskStatus(t, f.owner, f.task.ID); got != string(domain.NeedsApproval) {
			t.Fatalf("status = %s, want Needs approval", got)
		}
		if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != unknownHoldRow {
			t.Fatalf("approvals = %q", got)
		}
		if got := taskText(t, f.owner, `SELECT state || ':' || blocking FROM tasks.review_findings WHERE task_id = $1::uuid AND seq = 1`, f.task.ID); got != "open:true" {
			t.Fatalf("finding 1 = %q, want an open blocking finding", got)
		}
	})
}

func TestVerifierSkipsModelWhenNothingDue(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	step := scriptVerifierTurns(t, store, task, run)
	step("submit_plan", verifierTestPlan, 100)
	step("task_done", verifierTestResult, 100)
	step("submit_verdict", `{"verdicts":[{"unit":1,"criterion":1,"verdict":"fail","reason":"source data missing"},{"unit":1,"criterion":2,"verdict":"pass","reason":"ok"},{"unit":1,"criterion":3,"verdict":"pass","reason":"ok"}]}`, 100)
	step("task_done", verifierTestResult, 100)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Verifying) {
		t.Fatalf("status = %s, want Verifying", got)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, state, settled_by)
		VALUES ($1::uuid, 1, 1, 1, 'Accepted gap', 'accepted', $2::uuid)`, task.ID, ownerUser); err != nil {
		t.Fatal(err)
	}
	spent := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID)
	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected model call", http.StatusBadRequest)
	}))
	defer closeServer()
	if err := verifierWorker(store, client).RunTaskTurn(ctx, taskJob(task, run, 5, time.Now())); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("gateway calls = %d, want 0", calls.Load())
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Done) {
		t.Fatalf("status = %s, want Done", got)
	}
	if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != spent {
		t.Fatalf("spent = %d, want %d", got, spent)
	}
}

func TestNewPlanDismissesOpenFindings(t *testing.T) {
	changed := strings.Replace(verifierTestPlan, "Review source data", "Review the source data", 1)
	for name, tc := range map[string]struct {
		plan, status, findings string
	}{
		"changed plan":   {changed, string(domain.NeedsApproval), "1:1:1:true:dismissed:2,2:1:1:false:dismissed:1"},
		"unchanged plan": {verifierTestPlan, string(domain.Working), "1:1:1:true:open:2,2:1:1:false:open:1"},
	} {
		t.Run(name, func(t *testing.T) {
			owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
			step := scriptVerifierTurns(t, store, task, run)
			step("submit_plan", verifierTestPlan, 100)
			step("task_done", verifierTestResult, 100)
			step("submit_verdict", `{"verdicts":[{"unit":1,"criterion":1,"verdict":"fail","reason":"source data missing","findings":[`+
				`{"title":"Source data missing","evidence":"worker detail","blocking":true},{"title":"Style","evidence":"anything","blocking":false}]},`+
				`{"unit":1,"criterion":2,"verdict":"pass","reason":"ok"},{"unit":1,"criterion":3,"verdict":"pass","reason":"ok"}]}`, 100)
			step("task_done", verifierTestResult, 100)
			step("submit_verdict", `{"verdicts":[],"resolutions":[{"seq":1,"fixed":false}]}`, 100)
			if got := taskStatus(t, owner, task.ID); got != string(domain.Planning) {
				t.Fatalf("status after a stalled round = %s, want Planning", got)
			}
			step("submit_plan", tc.plan, 100)
			if got := taskStatus(t, owner, task.ID); got != tc.status {
				t.Fatalf("status = %s, want %s", got, tc.status)
			}
			if got := taskText(t, owner, findingsQuery, task.ID); got != tc.findings {
				t.Fatalf("findings = %q, want %q", got, tc.findings)
			}
		})
	}
}

func TestReviewerRecordsModelAndSameModel(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	plan, digest, err := domain.AcceptPlan(domain.FlowLight, []domain.Unit{{Unit: 1, Title: "Plan", Criteria: []domain.Criterion{
		{Criterion: 1, Text: "Report exists", Kind: domain.CheckExists, Target: "report.csv", Source: domain.SourcePerson},
		{Criterion: 2, Text: "Review source data", Kind: domain.CheckRule},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlan(ctx, ownerAccess, task.ID, plan, digest); err != nil {
		t.Fatal(err)
	}
	step := scriptVerifierTurns(t, store, task, run)
	step("task_done", verifierTestResult, 100)
	step("submit_verdict", `{"verdicts":[{"unit":1,"criterion":2,"verdict":"pass","reason":"reviewed"}]}`, 100)
	if got := taskText(t, owner, `SELECT string_agg(name || ':' || kind || ':' || model || '|' || same_model, ',' ORDER BY seq) FROM tasks.checks WHERE task_id = $1::uuid AND batch = 1`, task.ID); got != "u1c1:exists:|false,u1c2:rule:fake|true" {
		t.Fatalf("check models = %q", got)
	}
}

func TestDownDropsReviewFindingsGuard(t *testing.T) {
	ctx := context.Background()
	raw, err := fs.ReadFile(tasks.Migrations(), "00001_tasks.sql")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "-- +goose Down"
	idx := strings.Index(string(raw), marker)
	if idx < 0 {
		t.Fatalf("missing %q in 00001_tasks.sql", marker)
	}
	owner := up(t)
	if _, err := owner.Exec(ctx, string(raw)[idx+len(marker):]); err != nil {
		t.Fatalf("exec goose Down SQL: %v", err)
	}
	var procs, triggers, policies int
	if err := owner.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'tasks' AND p.proname IN ('follow', 'guard_review_findings')`).Scan(&procs); err != nil {
		t.Fatal(err)
	}
	if procs != 0 {
		t.Fatalf("remaining follow and guard_review_findings functions after Down = %d, want 0", procs)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_policy WHERE polname = 'review_findings_app_accept'`).Scan(&policies); err != nil {
		t.Fatal(err)
	}
	if policies != 0 {
		t.Fatalf("remaining review_findings_app_accept policies after Down = %d, want 0", policies)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = 'review_findings_guard'`).Scan(&triggers); err != nil {
		t.Fatal(err)
	}
	if triggers != 0 {
		t.Fatalf("remaining review_findings_guard triggers after Down = %d, want 0", triggers)
	}
}
