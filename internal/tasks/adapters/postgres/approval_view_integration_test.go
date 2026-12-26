//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	viewTeam       = "018f3b2c-7a10-7c4a-8e11-aaaaaaaa0238"
	questionAction = "Which currency should the invoices use?"
	questionText   = questionAction + "\nThe supplier quotes EUR and USD."
)

// scanAs runs one query as upmo_app with access's settings and scans its row.
func scanAs(t *testing.T, pool *pgxpool.Pool, access app.Access, query string, args []any, dest ...any) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	or := func(s string) string {
		if s == "" {
			return "{}"
		}
		return s
	}
	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true), set_config('upmo.teams', $3, true),
		       set_config('upmo.shared_view', $4, true), set_config('upmo.shared_edit', $5, true)`,
		access.UserID, access.Allow, or(access.Teams), or(access.SharedView), or(access.SharedEdit)); err != nil {
		t.Fatal(err)
	}
	return tx.QueryRow(ctx, query, args...).Scan(dest...)
}

func setVisibility(t *testing.T, owner *pgxpool.Pool, taskID, visibility string) {
	t.Helper()
	if _, err := owner.Exec(context.Background(), `
		UPDATE tasks.tasks
		SET visibility = $2::text, visibility_team_id = CASE WHEN $2::text = 'team' THEN $3::uuid END
		WHERE id = $1::uuid`, taskID, visibility, viewTeam); err != nil {
		t.Fatal(err)
	}
}

// askQuestion holds a Working task on a question with its full text as the preview.
func askQuestion(t *testing.T, store postgres.Store, owner *pgxpool.Pool, goal string) (app.Task, app.Approval) {
	t.Helper()
	task := reach(t, store, goal, domain.Working)
	approval, err := app.RequestApproval(context.Background(), store, ownerAccess, task.ID, "ask_person", domain.ReasonQuestion, questionAction)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `
		UPDATE tasks.approvals
		SET preview = $2, calls = ARRAY['{"call_id":"call-q","tool_name":"ask_person","arguments":{"question":"marker-7f3a"}}'::jsonb]
		WHERE id = $1::uuid`, approval.ID, questionText); err != nil {
		t.Fatal(err)
	}
	return task, approval
}

type viewerCase struct {
	name, visibility string
	access           app.Access
}

func viewersOf(taskID string) []viewerCase {
	shared := "{" + taskID + "}"
	return []viewerCase{
		{"viewer by share", "private", app.Access{UserID: otherUser, Allow: "task:view", SharedView: shared}},
		{"viewer by team", "team", app.Access{UserID: otherUser, Allow: "task:view", Teams: "{" + viewTeam + "}"}},
		{"viewer by everyone", "everyone", app.Access{UserID: otherUser, Allow: "task:view"}},
	}
}

func editorOf(taskID string) app.Access {
	shared := "{" + taskID + "}"
	return app.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared}
}

func TestApprovalRowsStayWithOwnerAndEditor(t *testing.T) {
	owner := up(t)
	pool := pgtest.App(t, owner)
	store := postgres.Store{Pool: pool}
	ctx := context.Background()
	task := reach(t, store, "File the receipts", domain.Working)
	request(t, store, task.ID)

	rows := func(v viewerCase) int {
		t.Helper()
		setVisibility(t, owner, task.ID, v.visibility)
		var tasks, rows int
		if err := scanAs(t, pool, v.access, `SELECT (SELECT count(*) FROM tasks.tasks WHERE id = $1::uuid), (SELECT count(*) FROM tasks.approvals)`,
			[]any{task.ID}, &tasks, &rows); err != nil {
			t.Fatalf("%s: %v", v.name, err)
		}
		// The task itself is readable, so a 0 is the approval's own rule.
		if tasks != 1 {
			t.Fatalf("%s reads %d tasks, want 1", v.name, tasks)
		}
		return rows
	}
	for _, v := range viewersOf(task.ID) {
		if got := rows(v); got != 0 {
			t.Errorf("%s reads %d approvals, want 0", v.name, got)
		}
	}
	for _, v := range []viewerCase{
		{"owner", "private", ownerAccess},
		{"owner with only task:view", "private", app.Access{UserID: ownerUser, Allow: "task:view"}},
		{"editor", "private", editorOf(task.ID)},
	} {
		if got := rows(v); got != 1 {
			t.Errorf("%s reads %d approvals, want 1", v.name, got)
		}
	}
	setVisibility(t, owner, task.ID, "private")

	// The owner's list still works with task:view only.
	listed, err := app.ListApprovals(ctx, store, app.Access{UserID: ownerUser, Allow: "task:view"})
	if err != nil || len(listed) != 1 {
		t.Fatalf("owner list with task:view = %d %v, want 1", len(listed), err)
	}
	// The resume guard still reads the editor's pending row.
	if _, err := app.ApplyTransition(ctx, store, editorOf(task.ID), task.ID, domain.Input{Kind: domain.Resume}); !errors.Is(err, domain.ErrPending) {
		t.Fatalf("editor resume = %v, want ErrPending", err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
		t.Fatalf("task is %s after the editor's resume", got)
	}
}

func TestWaitingReason(t *testing.T) {
	owner := up(t)
	pool := pgtest.App(t, owner)
	store := postgres.Store{Pool: pool}
	ctx := context.Background()
	task, _ := askQuestion(t, store, owner, "Confirm the invoice currency")
	decided, decidedApproval := askQuestion(t, store, owner, "Confirm the ledger currency")
	if _, err := app.DecideApproval(ctx, store, ownerAccess, decidedApproval.ID, domain.Approve, "Use EUR"); err != nil {
		t.Fatal(err)
	}

	reasonAs := func(t *testing.T, v viewerCase, taskID string) string {
		t.Helper()
		setVisibility(t, owner, task.ID, v.visibility)
		var got *string
		var probe string
		if err := scanAs(t, pool, v.access, `SELECT tasks.waiting_reason($1::uuid), COALESCE(current_setting('upmo.approval_probe', true), '')`,
			[]any{taskID}, &got, &probe); err != nil {
			t.Fatalf("%s: %v", v.name, err)
		}
		if probe != "" {
			t.Errorf("%s: probe after the call = %q, want empty", v.name, probe)
		}
		if got == nil {
			return "NULL"
		}
		return *got
	}
	check := func(t *testing.T) {
		t.Helper()
		for _, v := range append(viewersOf(task.ID), viewerCase{"editor", "private", editorOf(task.ID)}, viewerCase{"owner", "private", ownerAccess}) {
			if got := reasonAs(t, v, task.ID); got != "question" {
				t.Errorf("%s: waiting_reason = %s, want question", v.name, got)
			}
		}
		if got := reasonAs(t, viewerCase{"stranger", "private", otherAccess}, task.ID); got != "NULL" {
			t.Errorf("stranger: waiting_reason = %s, want NULL", got)
		}
		if got := reasonAs(t, viewerCase{"owner", "private", ownerAccess}, decided.ID); got != "NULL" {
			t.Errorf("decided: waiting_reason = %s, want NULL", got)
		}
		setVisibility(t, owner, task.ID, "private")
	}
	t.Run("superuser owner", check)

	// The same answers when the tables and the function belong to a role that
	// is neither superuser nor BYPASSRLS, so FORCE row security applies to it.
	const role = "tasks_reason_owner"
	if _, err := owner.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			_, _ = owner.Exec(context.Background(), stmt)
		}
	})
	for _, stmt := range []string{
		`ALTER TABLE tasks.tasks OWNER TO ` + role,
		`ALTER TABLE tasks.approvals OWNER TO ` + role,
		`ALTER FUNCTION tasks.waiting_reason(uuid) OWNER TO ` + role,
		`GRANT USAGE ON SCHEMA tasks, identity TO ` + role,
		`GRANT EXECUTE ON FUNCTION identity.may(text, text, uuid, text, uuid, uuid) TO ` + role,
	} {
		if _, err := owner.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Run("owner without bypass", check)

	// Only upmo_app may call it.
	var reason *string
	err := pgtest.Runner(t, owner).QueryRow(ctx, `SELECT tasks.waiting_reason($1::uuid)`, task.ID).Scan(&reason)
	if code := pgErrCode(err); code != "42501" {
		t.Fatalf("upmo_runner call = %v, want 42501", err)
	}
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []string{`CREATE ROLE tasks_reason_public NOLOGIN`, `GRANT USAGE ON SCHEMA tasks TO tasks_reason_public`, `SET LOCAL ROLE tasks_reason_public`} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	err = tx.QueryRow(ctx, `SELECT tasks.waiting_reason($1::uuid)`, task.ID).Scan(&reason)
	if code := pgErrCode(err); code != "42501" {
		t.Fatalf("PUBLIC call = %v, want 42501", err)
	}
}

func pgErrCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestTaskViewWaitingReason(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	task, approval := askQuestion(t, store, owner, "Confirm the invoice currency")
	never := reach(t, store, "File the receipts", domain.Working)
	people := map[string]app.Access{"owner": ownerAccess, "stranger": otherAccess, "editor": editorOf(task.ID)}
	for _, v := range viewersOf(task.ID) {
		people[v.name] = v.access
	}
	h := approvalServer(store, people)
	reasonOf := func(who, taskID string) string {
		t.Helper()
		code, body := send(h, who, http.MethodGet, "/api/tasks/"+taskID)
		if code != http.StatusOK {
			t.Fatalf("%s get = %d %s", who, code, body)
		}
		for _, secret := range []string{"Which currency", "supplier quotes", "marker-7f3a"} {
			if strings.Contains(string(body), secret) {
				t.Fatalf("%s get carries %q: %s", who, secret, body)
			}
		}
		keys := decode[map[string]json.RawMessage](t, body)
		raw, ok := keys["waiting_reason"]
		if !ok {
			t.Fatalf("%s get has no waiting_reason: %s", who, body)
		}
		return string(raw)
	}

	for _, v := range viewersOf(task.ID) {
		setVisibility(t, owner, task.ID, v.visibility)
		if got := reasonOf(v.name, task.ID); got != `"question"` {
			t.Errorf("%s waiting_reason = %s, want \"question\"", v.name, got)
		}
	}
	setVisibility(t, owner, task.ID, "private")
	for _, who := range []string{"editor", "owner"} {
		if got := reasonOf(who, task.ID); got != `"question"` {
			t.Errorf("%s waiting_reason = %s, want \"question\"", who, got)
		}
	}
	if code, body := send(h, "stranger", http.MethodGet, "/api/tasks/"+task.ID); code != http.StatusNotFound || strings.TrimSpace(string(body)) != `{"error":"no such task"}` {
		t.Fatalf("stranger get = %d %s", code, body)
	}
	if got := reasonOf("owner", never.ID); got != "null" {
		t.Fatalf("never held waiting_reason = %s, want null", got)
	}
	if _, err := app.DecideApproval(ctx, store, ownerAccess, approval.ID, domain.Approve, "Use EUR"); err != nil {
		t.Fatal(err)
	}
	if got := reasonOf("owner", task.ID); got != "null" {
		t.Fatalf("waiting_reason after approve = %s, want null", got)
	}
}

// approvalCallJSON is the wire shape of one held call.
type approvalCallJSON struct {
	CallID          string `json:"call_id"`
	ToolName        string `json:"tool_name"`
	Op              string `json:"op"`
	Action          string `json:"action"`
	Preview         string `json:"preview"`
	UntrustedOrigin bool   `json:"untrusted_origin"`
}

// heldCalls stores two held calls with every stored field; marker sits in each field the JSON must leave out.
const heldCalls = `ARRAY[
	'{"call_id":"call-1","tool_name":"mail.send","op":"change","target":"marker-target","arguments":{"to":"marker-args"},"args_digest":"marker-digest","action":"Send the March invoice to Sam","preview":"to: sam@example.test","untrusted_origin":false,"novel_sinks":["marker-sink"],"agent_id":"marker-agent"}'::jsonb,
	'{"call_id":"call-2","tool_name":"ledger.write","op":"change","arguments":{"memo":"marker-args"},"action":"Record the March invoice","preview":"amount: 120.00 EUR","untrusted_origin":true}'::jsonb]`

var heldWant = []approvalCallJSON{
	{CallID: "call-1", ToolName: "mail.send", Op: "change", Action: "Send the March invoice to Sam", Preview: "to: sam@example.test", UntrustedOrigin: false},
	{CallID: "call-2", ToolName: "ledger.write", Op: "change", Action: "Record the March invoice", Preview: "amount: 120.00 EUR", UntrustedOrigin: true},
}

// holdCalls gives a pending ask two held calls and a preview, as the batch hold stores them.
func holdCalls(t *testing.T, owner *pgxpool.Pool, approvalID string) {
	t.Helper()
	if _, err := owner.Exec(context.Background(), `
		UPDATE tasks.approvals SET preview = 'to: sam@example.test', untrusted_origin = true, calls = `+heldCalls+`
		WHERE id = $1::uuid`, approvalID); err != nil {
		t.Fatal(err)
	}
}

// callKeys is the key count of every call in a JSON array of approvals or one approval.
func callKeys(t *testing.T, raw json.RawMessage) []int {
	t.Helper()
	var item struct {
		Calls []map[string]json.RawMessage `json:"calls"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	out := []int{}
	for _, call := range item.Calls {
		out = append(out, len(call))
	}
	return out
}

func TestApprovalCallsInJSON(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	task := reach(t, store, "File the receipts", domain.Working)
	ask := request(t, store, task.ID)
	holdCalls(t, owner, ask.ID)
	_, question := askQuestion(t, store, owner, "Confirm the invoice currency")
	h := approvalServer(store, map[string]app.Access{"owner": ownerAccess})

	code, body := send(h, "owner", http.MethodGet, "/api/approvals")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, body)
	}
	if strings.Contains(string(body), "marker") {
		t.Fatalf("list carries a stored field it must leave out: %s", body)
	}
	listed := map[string]approvalJSON{}
	raws := decode[[]json.RawMessage](t, body)
	for _, raw := range raws {
		item := decode[approvalJSON](t, raw)
		listed[item.ID] = item
		if item.ID == ask.ID {
			if got := callKeys(t, raw); !reflect.DeepEqual(got, []int{6, 6}) {
				t.Fatalf("call keys = %v, want [6 6]", got)
			}
		}
	}
	if got := listed[ask.ID].Calls; !reflect.DeepEqual(got, heldWant) {
		t.Fatalf("ask calls = %+v, want %+v", got, heldWant)
	}
	if got := listed[question.ID].Calls; got == nil || len(got) != 0 {
		t.Fatalf("question calls = %#v, want []", got)
	}

	code, raw := sendBody(h, "owner", "/api/approvals/"+ask.ID+"/approve", ``)
	if code != http.StatusOK {
		t.Fatalf("approve = %d %s", code, raw)
	}
	if strings.Contains(raw, "marker") {
		t.Fatalf("approve carries a stored field it must leave out: %s", raw)
	}
	if got := decode[approvalJSON](t, []byte(raw)); got.State != "approved" || !reflect.DeepEqual(got.Calls, heldWant) {
		t.Fatalf("approve = %+v, want approved with %+v", got, heldWant)
	}
}

func TestOnlyTheOwnerGetsTheContentOfADecision(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	held := func(goal string) (app.Task, app.Approval) {
		t.Helper()
		task := reach(t, store, goal, domain.Working)
		approval := request(t, store, task.ID)
		if _, err := owner.Exec(context.Background(), `
			UPDATE tasks.approvals SET preview = 'to: sam@example.test', calls = ARRAY[$2::jsonb]
			WHERE id = $1::uuid`, approval.ID,
			`{"call_id":"call-1","tool_name":"mail.send","op":"change","action":"Send the March invoice to Sam","preview":"to: sam@example.test","untrusted_origin":false}`); err != nil {
			t.Fatal(err)
		}
		return task, approval
	}
	approved, approvedApproval := held("Approve by the editor")
	denied, deniedApproval := held("Deny by the editor")
	mine, mineApproval := held("Approve by the owner")
	shared := "{" + approved.ID + "," + denied.ID + "}"
	editor := app.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared}
	h := approvalServer(store, map[string]app.Access{"owner": ownerAccess, "editor": editor})

	for _, tc := range []struct {
		approval, task, title, verb, state string
	}{
		{approvedApproval.ID, approved.ID, "Approve by the editor", "approve", "approved"},
		{deniedApproval.ID, denied.ID, "Deny by the editor", "deny", "denied"},
	} {
		code, body := sendBody(h, "editor", "/api/approvals/"+tc.approval+"/"+tc.verb, ``)
		if code != http.StatusOK {
			t.Fatalf("editor %s = %d %s", tc.verb, code, body)
		}
		got := decode[approvalJSON](t, []byte(body))
		want := approvalJSON{ID: tc.approval, TaskID: tc.task, Title: tc.title, Reason: "ask", State: tc.state, Calls: []approvalCallJSON{}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("editor %s = %+v, want %+v", tc.verb, got, want)
		}
		if strings.Contains(body, "sam@example.test") || strings.Contains(body, askAction) {
			t.Fatalf("editor %s carries the content: %s", tc.verb, body)
		}
	}
	code, body := sendBody(h, "owner", "/api/approvals/"+mineApproval.ID+"/approve", ``)
	if code != http.StatusOK {
		t.Fatalf("owner approve = %d %s", code, body)
	}
	want := approvalJSON{
		ID: mineApproval.ID, TaskID: mine.ID, Title: "Approve by the owner", Action: askAction, Reason: "ask", State: "approved",
		Preview: "to: sam@example.test", Calls: []approvalCallJSON{heldWant[0]},
	}
	if got := decode[approvalJSON](t, []byte(body)); !reflect.DeepEqual(got, want) {
		t.Fatalf("owner approve = %+v, want %+v", got, want)
	}
}
