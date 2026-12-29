//go:build integration

package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// tasksRig migrates audit, identity and tasks on a fresh database and returns
// the owner pool and the request pool that runs as upmo_app.
func tasksRig(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	return owner, pgtest.App(t, owner)
}

var taskAccess = app.Access{
	UserID: "018f3b2c-7a10-7c4a-8e11-111111111111",
	Allow:  "task:create,task:view,task:edit,automation:create,automation:view,automation:edit",
}

// openWorkingTask opens a task and walks it to Working, one audited step at a
// time.
func openWorkingTask(t *testing.T, store tasks.Store) app.Task {
	t.Helper()
	ctx := context.Background()
	task, err := store.Transition(ctx, taskAccess, "", domain.Input{Kind: domain.Open, Goal: "File the receipts"})
	if err != nil || task.Status != domain.Preparing {
		t.Fatalf("open = %+v %v", task, err)
	}
	working, err := store.Transition(ctx, taskAccess, task.ID, domain.Input{Kind: domain.Advance})
	if err != nil || working.Status != domain.Working {
		t.Fatalf("advance = %+v %v", working, err)
	}
	return working
}

func TestTaskTransitionsSealOneActionEach(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)
	ctx := context.Background()

	task := openWorkingTask(t, store)

	// Working hands over with the turn sentinel and enters Verifying.
	checked, err := store.Transition(ctx, taskAccess, task.ID, domain.Input{Kind: domain.Advance, Turn: domain.Sentinel})
	if err != nil || checked.Status != domain.Verifying {
		t.Fatalf("advance = %+v %v", checked, err)
	}
	// A chat line keeps the status and records the line, not the text.
	noted, err := store.Transition(ctx, taskAccess, task.ID, domain.Input{Kind: domain.Chat, Body: "the confidential figure"})
	if err != nil {
		t.Fatal(err)
	}
	if noted.ChatID == "" {
		t.Fatal("the chat step stored no line")
	}
	// The pass needs core evidence first, then ends the task.
	if passed, err := store.Record(ctx, taskAccess, task.ID, []domain.Check{{Name: "go test", Code: 0}}, nil); err != nil || !passed {
		t.Fatalf("checks = %t %v", passed, err)
	}
	done, err := store.Transition(ctx, taskAccess, task.ID, domain.Input{Kind: domain.Pass})
	if err != nil || done.Status != domain.Done {
		t.Fatalf("pass = %+v %v", done, err)
	}

	rows := sealed()
	if len(rows) != 5 {
		t.Fatalf("%d events, want open, two advances, chat and pass", len(rows))
	}
	for _, row := range rows {
		// The writers ran with no request scope, so the system fallback acts.
		if row.ActorType != "system" || row.CredentialType != "none" {
			t.Fatalf("%s: actor = %s %s, want the system fallback of a writer with no request", row.Action, row.ActorType, row.CredentialType)
		}
		if row.Outcome != audit.Success || row.Reason != "" {
			t.Fatalf("%s: outcome %s reason %q", row.Action, row.Outcome, row.Reason)
		}
	}
	if rows[0].Action != audit.TaskCreate || rows[0].TargetID != task.ID {
		t.Fatalf("first event = %s target %s, want the created task %s", rows[0].Action, rows[0].TargetID, task.ID)
	}
	if hasAnyValue(rows[0]) {
		t.Fatalf("create changes = %s, want field names only", changesJSON(t, rows[0]))
	}
	if rows[1].Action != audit.TaskUpdate {
		t.Fatalf("second event = %s, want task.update", rows[1].Action)
	}
	if from, to := statusEdge(t, rows[1]); from != string(domain.Preparing) || to != string(domain.Working) {
		t.Fatalf("update status = %s -> %s", from, to)
	}
	if rows[2].Action != audit.TaskUpdate {
		t.Fatalf("third event = %s, want the second task.update", rows[2].Action)
	}
	if from, to := statusEdge(t, rows[2]); from != string(domain.Working) || to != string(domain.Verifying) {
		t.Fatalf("update status = %s -> %s", from, to)
	}
	if rows[3].Action != audit.TaskChat || rows[3].TargetType != "line" || rows[3].TargetID != noted.ChatID {
		t.Fatalf("chat event = %s %s %s, want the stored line %s", rows[3].Action, rows[3].TargetType, rows[3].TargetID, noted.ChatID)
	}
	if containsSecret(rows[3], "the confidential figure") {
		t.Fatalf("chat changes hold the line text: %s", changesJSON(t, rows[3]))
	}
	if rows[4].Action != audit.TaskStatusChange {
		t.Fatalf("fifth event = %s, want task.status_change", rows[4].Action)
	}
	if from, to := statusEdge(t, rows[4]); from != string(domain.Verifying) || to != string(domain.Done) {
		t.Fatalf("status change = %s -> %s", from, to)
	}
}

func TestTaskFailSealsTheStatusChange(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)
	ctx := context.Background()

	task := openWorkingTask(t, store)
	sealed()

	failed, err := store.Transition(ctx, taskAccess, task.ID, domain.Input{Kind: domain.Fail})
	if err != nil || failed.Status != domain.Failed {
		t.Fatalf("fail = %+v %v", failed, err)
	}

	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.TaskStatusChange || rows[0].TargetID != task.ID {
		t.Fatalf("events = %v, want one task.status_change for %s", actions(rows), task.ID)
	}
	if from, to := statusEdge(t, rows[0]); from != string(domain.Working) || to != string(domain.Failed) {
		t.Fatalf("status = %s -> %s, want working to failed", from, to)
	}
}

func TestTaskRunSealsTheSystemAdmission(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)
	ctx := context.Background()

	task := openWorkingTask(t, store)
	sealed()
	run, err := store.Admit(ctx, taskAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	rows := sealed()
	if len(rows) != 1 {
		t.Fatalf("%d events, want the one admission", len(rows))
	}
	row := rows[0]
	if row.Action != audit.TaskRun || row.TargetType != "run" || row.TargetID != run.ID {
		t.Fatalf("event = %s %s %s, want the admitted run %s", row.Action, row.TargetType, row.TargetID, run.ID)
	}
	// A run admission comes from the queue, so its writer seeds the system
	// actor with the run credential when no request scope exists.
	if row.ActorType != "system" || row.CredentialType != "run" {
		t.Fatalf("actor = %s %s, want system run", row.ActorType, row.CredentialType)
	}
	state := changeOf(t, row, "state")
	if state.To == "" || state.To == state.From {
		t.Fatalf("state = %v -> %v, want the admitted edge", state.From, state.To)
	}
}

func TestTaskShareSealsGrantsAndVisibility(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)
	ctx := context.Background()

	task := openWorkingTask(t, store)
	sealed()

	before := []domain.ShareGrant{{SubjectType: domain.SharePerson, SubjectID: "018f3b2c-7a10-7c4a-8e11-222222222222", Role: domain.ShareViewer}}
	after := []domain.ShareGrant{{SubjectType: domain.SharePerson, SubjectID: "018f3b2c-7a10-7c4a-8e11-222222222222", Role: domain.ShareEditor}}
	if err := store.SaveVisibility(ctx, taskAccess, task.ID, domain.VisibilityTeam, "018f3b2c-7a10-7c4a-8e11-333333333333", before, after); err != nil {
		t.Fatal(err)
	}

	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.TaskShare {
		t.Fatalf("events = %v, want one task.share", actions(rows))
	}
	row := rows[0]
	if row.TargetID != task.ID {
		t.Fatalf("target = %s, want the shared task %s", row.TargetID, task.ID)
	}
	grants := changeOf(t, row, "grants")
	beforeList, ok := grants.From.([]any)
	if !ok || len(beforeList) != 1 {
		t.Fatalf("grants from = %v, want the one prior grant", grants.From)
	}
	afterList, ok := grants.To.([]any)
	if !ok || len(afterList) != 1 {
		t.Fatalf("grants to = %v, want the one new grant", grants.To)
	}
	entry, _ := afterList[0].(map[string]any)
	if entry["subject_type"] != domain.SharePerson || entry["level"] != domain.ShareEditor {
		t.Fatalf("grant = %v, want subject type and level", entry)
	}
	if _, hasID := entry["subject_id"]; !hasID {
		t.Fatalf("grant = %v, want the subject id", entry)
	}
	visibility := changeOf(t, row, "visibility")
	if visibility.From != domain.VisibilityPrivate || visibility.To != domain.VisibilityTeam {
		t.Fatalf("visibility = %v -> %v", visibility.From, visibility.To)
	}
}

type idleTaskRunner struct{}

func (idleTaskRunner) RunTaskTurn(context.Context, *river.Job[app.RunJobArgs]) error { return nil }

func TestAutomationFireSealsTheSystemCreate(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	ctx := context.Background()
	if err := jobs.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	// Fire rechecks the owner's live role, and an install needs a joined owner.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT people.id, people.email, people.email_hash, 'test', people.name, role.id, now()
		FROM (VALUES
			($1::uuid, 'fire-owner@example.test', decode(repeat('11', 32), 'hex'), 'Fire Owner', 'member'),
			('018f3b2c-7a10-7c4a-8e11-333333333333'::uuid, 'install-owner@example.test', decode(repeat('33', 32), 'hex'), 'Install Owner', 'owner')
		) AS people(id, email, email_hash, name, role_key)
		JOIN identity.roles AS role ON role.key = people.role_key`, taskAccess.UserID); err != nil {
		t.Fatal(err)
	}
	workers := river.NewWorkers()
	app.AddRunWorker(workers, idleTaskRunner{})
	enqueuer, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), enqueuer)
	store.RunnerReady = func() bool { return true }

	templateID, err := app.SaveTemplate(ctx, store, taskAccess, "", domain.Template{
		Goal:    "File the {{kind}}",
		AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa",
		Budget:  40,
	})
	if err != nil {
		t.Fatal(err)
	}
	automationID, err := app.SaveAutomation(ctx, store, taskAccess, domain.NewAutomation{TemplateID: templateID, Name: "Morning digest", Kind: domain.KindCron, Spec: "0 9 * * 1", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, taskAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	sealed()

	gate := app.AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
		return domain.PlanApprovalRisky, true, nil
	}}
	opened, reused, err := app.Fire(ctx, store, gate, taskAccess, automationID, "monday", map[string]string{"kind": "receipts"}, "")
	if err != nil || reused || opened == "" {
		t.Fatalf("fire = %s reused %t %v", opened, reused, err)
	}

	rows := sealed()
	if len(rows) != 2 || rows[0].Action != audit.TaskRun || rows[1].Action != audit.TaskCreate || rows[0].TargetID == "" || rows[1].TargetID != opened {
		t.Fatalf("events = %v, want the fired task's task.run and task.create", actions(rows))
	}
	// The automation fired on its own schedule, so the system acted, with the
	// run credential of the fire.
	for _, row := range rows {
		if row.ActorType != "system" || row.CredentialType != "run" {
			t.Fatalf("actor = %s %s, want system run", row.ActorType, row.CredentialType)
		}
	}

	// The same dedup key opens nothing new, so it seals nothing either.
	again, reused, err := app.Fire(ctx, store, gate, taskAccess, automationID, "monday", map[string]string{"kind": "other"}, "")
	if err != nil || !reused || again != opened {
		t.Fatalf("refire = %s reused %t %v", again, reused, err)
	}
	if rows := sealed(); len(rows) != 0 {
		t.Fatalf("the reused fire sealed %v", actions(rows))
	}
}

func TestRunnerAuditAllowsScheduledFireEventsOnly(t *testing.T) {
	owner, _ := tasksRig(t)
	ctx := audit.WithRunner(context.Background(), audit.CredentialRun)
	runner := pgtest.Runner(t, owner)
	tx, err := runner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.TaskCreate, Outcome: audit.Success, TargetID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"}); err != nil {
		t.Fatalf("runner task.create audit = %v", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.TaskRun, Outcome: audit.Success, TargetID: "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb", Changes: audit.Changes{Values: map[string]audit.Change{"state": {To: "admitted"}}}}); err != nil {
		t.Fatalf("runner admitted audit = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	denied, err := runner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = denied.Rollback(ctx) }()
	err = audit.Record(ctx, denied, audit.Event{Action: audit.TaskUpdate, Outcome: audit.Success, TargetID: "018f3b2c-7a10-7c4a-8e11-cccccccccccc"})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("runner task.update audit = %v, want 42501", err)
	}
}

func TestTaskRoutesSealTheirOwnEvents(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)

	mux := http.NewServeMux()
	tasks.Handler{
		StepUp: func(*http.Request) bool { return true },
		Book:   store,
		List:   store,
		View:   store,
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: taskAccess.UserID, CredentialType: "session"})
			return taskAccess, true
		},
	}.Mount(mux, nil)
	served := serveWithAudit(t, mux, appPool)

	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"File the receipts"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("open = %d %s", rec.Code, rec.Body.String())
	}
	var opened struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &opened); err != nil || opened.ID == "" {
		t.Fatalf("open body = %s err %v", rec.Body.String(), err)
	}

	rec = httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/"+opened.ID, strings.NewReader(`{"kind":"advance"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("advance = %d %s", rec.Code, rec.Body.String())
	}

	rows := sealed()
	if len(rows) != 2 || rows[0].Action != audit.TaskCreate || rows[1].Action != audit.TaskUpdate {
		t.Fatalf("events = %v, want the create and the advance's task.update", actions(rows))
	}
	for _, row := range rows {
		// The store sealed the event in its own transaction, so the middleware
		// had nothing to fall back on: the reason is empty, not unrecorded.
		if row.Reason != "" {
			t.Fatalf("%s: reason = %q, want the store's own event, not the unrecorded fallback", row.Action, row.Reason)
		}
		if row.ActorType != "user" || row.ActorID != taskAccess.UserID || row.CredentialType != "session" {
			t.Fatalf("%s: actor = %s %s %s", row.Action, row.ActorType, row.ActorID, row.CredentialType)
		}
	}
	if rows[0].TargetID != opened.ID || rows[1].TargetID != opened.ID {
		t.Fatalf("targets = %s %s, want the one task %s", rows[0].TargetID, rows[1].TargetID, opened.ID)
	}
}

// shareGrants joins identity's member service to the tasks share port, the
// way brain wires it, so the WriteShare test replaces real grants.
type shareGrants struct {
	members identity.MemberService
	// hash is the live session token hash of the person sharing, as brain
	// reads it from the request principal.
	hash []byte
}

// liveSession adds a live session for user and returns its token hash.
func liveSession(t *testing.T, owner *pgxpool.Pool, user string) []byte {
	t.Helper()
	var hash []byte
	if err := owner.QueryRow(context.Background(), `
		INSERT INTO identity.sessions (user_id, token_hash, created_at, last_seen_at, expires_at)
		VALUES ($1, decode(md5(random()::text) || md5(random()::text), 'hex'), now(), now(), now() + interval '1 day')
		RETURNING token_hash`, user).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	return hash
}

func (g shareGrants) TaskGrants(ctx context.Context, taskID string) ([]app.ShareMember, error) {
	rows, err := g.members.TaskGrants(ctx, g.hash, taskID)
	if err != nil {
		return nil, err
	}
	out := make([]app.ShareMember, 0, len(rows))
	for _, row := range rows {
		out = append(out, app.ShareMember{
			SubjectType: row.SubjectType,
			SubjectID:   row.SubjectID,
			Name:        row.Name,
			Role:        row.Level,
		})
	}
	return out, nil
}

func (g shareGrants) ReplaceTaskGrants(ctx context.Context, taskID string, grants []domain.ShareGrant, _ string) error {
	writes := make([]identity.GrantWrite, 0, len(grants))
	for _, grant := range grants {
		writes = append(writes, identity.GrantWrite{
			SubjectType: grant.SubjectType,
			SubjectID:   grant.SubjectID,
			Level:       grant.Role,
		})
	}
	return g.members.ReplaceTaskGrants(ctx, g.hash, taskID, writes)
}

func (g shareGrants) replaceTaskGrantsTx(ctx context.Context, tx pgx.Tx, taskID string, grants []domain.ShareGrant, _ string) error {
	writes := make([]identity.GrantWrite, 0, len(grants))
	for _, grant := range grants {
		writes = append(writes, identity.GrantWrite{
			SubjectType: grant.SubjectType,
			SubjectID:   grant.SubjectID,
			Level:       grant.Role,
		})
	}
	return g.members.ReplaceTaskGrantsTx(ctx, g.hash, tx, taskID, writes)
}

func taskShareStore(t *testing.T, appPool, owner *pgxpool.Pool, grants shareGrants) tasks.Store {
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)
	store.ReplaceTaskGrants = grants.replaceTaskGrantsTx
	return store
}

func (g shareGrants) Names(ctx context.Context, persons, teams []string) (map[string]string, map[string]string, error) {
	return g.members.NamesOf(ctx, g.hash, persons, teams)
}

func (g shareGrants) TeamsOf(ctx context.Context, person string) ([]string, error) {
	id, err := identity.ParseUserID(person)
	if err != nil {
		return nil, err
	}
	return g.members.TeamsOf(ctx, id)
}

func TestTaskShareWriteSealsTheGrantsBeforeAndAfter(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	ctx := context.Background()

	ada := insertPerson(t, owner, "ada@example.com")
	sam := insertPerson(t, owner, "sam@example.com")
	grants := shareGrants{members: identity.Members(appPool, nil, "", nil, nil), hash: liveSession(t, owner, ada)}
	store := taskShareStore(t, appPool, owner, grants)
	ownerAccess := app.Access{UserID: ada, Allow: "task:create,task:view,task:edit"}

	task, err := store.Transition(ctx, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Close the books"})
	if err != nil || task.Status != domain.Preparing {
		t.Fatalf("open = %+v %v", task, err)
	}
	sealed()

	ownerEntry := domain.ShareGrant{SubjectType: domain.SharePerson, SubjectID: ada, Role: domain.ShareOwner}
	// The first write grants Sam a viewer: the share stood empty before it.
	if _, err := app.WriteShare(ctx, store, grants, ownerAccess, task.ID, domain.ShareUpdate{
		Visibility: domain.VisibilityPrivate,
		Grants:     []domain.ShareGrant{ownerEntry, {SubjectType: domain.SharePerson, SubjectID: sam, Role: domain.ShareViewer}},
	}); err != nil {
		t.Fatal(err)
	}
	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.TaskShare {
		t.Fatalf("events = %v, want one task.share", actions(rows))
	}
	if rows[0].TargetID != task.ID {
		t.Fatalf("target = %s, want the shared task %s", rows[0].TargetID, task.ID)
	}
	if edge := changeOf(t, rows[0], "grants"); len(edge.From.([]any)) != 0 || len(edge.To.([]any)) != 1 {
		t.Fatalf("grants = %v -> %v, want none before and the viewer after", edge.From, edge.To)
	}

	// The second write raises Sam to editor, so the event holds the viewer it
	// replaced and the editor it replaced it with.
	if _, err := app.WriteShare(ctx, store, grants, ownerAccess, task.ID, domain.ShareUpdate{
		Visibility: domain.VisibilityPrivate,
		Grants:     []domain.ShareGrant{ownerEntry, {SubjectType: domain.SharePerson, SubjectID: sam, Role: domain.ShareEditor}},
	}); err != nil {
		t.Fatal(err)
	}
	rows = sealed()
	if len(rows) != 1 || rows[0].Action != audit.TaskShare {
		t.Fatalf("events = %v, want the second task.share", actions(rows))
	}
	edge := changeOf(t, rows[0], "grants")
	before, ok := edge.From.([]any)
	if !ok || len(before) != 1 {
		t.Fatalf("grants from = %v, want the viewer it replaced", edge.From)
	}
	entry, _ := before[0].(map[string]any)
	if entry["level"] != domain.ShareViewer || entry["subject_id"] != sam {
		t.Fatalf("grant before = %v, want Sam's viewer", entry)
	}
	after, ok := edge.To.([]any)
	if !ok || len(after) != 1 {
		t.Fatalf("grants to = %v, want the editor it stands at now", edge.To)
	}
	entry, _ = after[0].(map[string]any)
	if entry["level"] != domain.ShareEditor || entry["subject_id"] != sam {
		t.Fatalf("grant after = %v, want Sam's editor", entry)
	}
}

func TestTaskShareWriteRollsBackWhenAuditInsertFails(t *testing.T) {
	owner, appPool := tasksRig(t)
	ctx := context.Background()

	ada := insertPerson(t, owner, "ada@example.com")
	sam := insertPerson(t, owner, "sam@example.com")
	grants := shareGrants{members: identity.Members(appPool, nil, "", nil, nil), hash: liveSession(t, owner, ada)}
	store := taskShareStore(t, appPool, owner, grants)
	ownerAccess := app.Access{UserID: ada, Allow: "task:create,task:view,task:edit"}

	task, err := store.Transition(ctx, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Close the books"})
	if err != nil || task.Status != domain.Preparing {
		t.Fatalf("open = %+v %v", task, err)
	}
	ownerEntry := domain.ShareGrant{SubjectType: domain.SharePerson, SubjectID: ada, Role: domain.ShareOwner}
	if _, err := app.WriteShare(ctx, store, grants, ownerAccess, task.ID, domain.ShareUpdate{
		Visibility: domain.VisibilityPrivate,
		Grants:     []domain.ShareGrant{ownerEntry, {SubjectType: domain.SharePerson, SubjectID: sam, Role: domain.ShareViewer}},
	}); err != nil {
		t.Fatal(err)
	}
	var visibility string
	if err := owner.QueryRow(ctx, `SELECT visibility FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&visibility); err != nil {
		t.Fatal(err)
	}
	if visibility != domain.VisibilityPrivate {
		t.Fatalf("visibility = %q, want private after the first write", visibility)
	}

	if _, err := owner.Exec(ctx, `REVOKE INSERT ON audit.pending FROM upmo_app`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := owner.Exec(context.Background(), `GRANT INSERT ON audit.pending TO upmo_app`); err != nil {
			t.Errorf("restore audit.pending insert: %v", err)
		}
	})

	if _, err := app.WriteShare(ctx, store, grants, ownerAccess, task.ID, domain.ShareUpdate{
		Visibility: domain.VisibilityEveryone,
		Grants:     []domain.ShareGrant{ownerEntry, {SubjectType: domain.SharePerson, SubjectID: sam, Role: domain.ShareEditor}},
	}); err == nil {
		t.Fatal("the share write succeeded without audit.insert")
	}
	if err := owner.QueryRow(ctx, `SELECT visibility FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&visibility); err != nil {
		t.Fatal(err)
	}
	if visibility != domain.VisibilityPrivate {
		t.Fatalf("visibility = %q, want private unchanged", visibility)
	}
	rows, err := owner.Query(ctx, `
		SELECT share.level FROM identity.shares AS share
		WHERE share.object_type = 'task' AND share.object_id = $1::uuid
		  AND share.user_id = $2::uuid`, task.ID, sam)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("Sam's grant vanished")
	}
	var level string
	if err := rows.Scan(&level); err != nil {
		t.Fatal(err)
	}
	if level != domain.ShareViewer {
		t.Fatalf("Sam's level = %q, want viewer unchanged", level)
	}
}

func TestTaskShareWriteRollsBackGrantsWhenVisibilityFails(t *testing.T) {
	owner, appPool := tasksRig(t)
	ctx := context.Background()

	ada := insertPerson(t, owner, "ada@example.com")
	sam := insertPerson(t, owner, "sam@example.com")
	grants := shareGrants{members: identity.Members(appPool, nil, "", nil, nil), hash: liveSession(t, owner, ada)}
	store := taskShareStore(t, appPool, owner, grants)
	ownerAccess := app.Access{UserID: ada, Allow: "task:create,task:view,task:edit"}

	task, err := store.Transition(ctx, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Close the books"})
	if err != nil || task.Status != domain.Preparing {
		t.Fatalf("open = %+v %v", task, err)
	}
	ownerEntry := domain.ShareGrant{SubjectType: domain.SharePerson, SubjectID: ada, Role: domain.ShareOwner}
	if _, err := app.WriteShare(ctx, store, grants, ownerAccess, task.ID, domain.ShareUpdate{
		Visibility: domain.VisibilityPrivate,
		Grants:     []domain.ShareGrant{ownerEntry, {SubjectType: domain.SharePerson, SubjectID: sam, Role: domain.ShareViewer}},
	}); err != nil {
		t.Fatal(err)
	}

	// team visibility without a team id violates tasks_visibility_check after
	// the grants would have been replaced.
	if err := store.SaveShare(ctx, ownerAccess, task.ID, domain.VisibilityTeam, "", []domain.ShareGrant{
		ownerEntry, {SubjectType: domain.SharePerson, SubjectID: sam, Role: domain.ShareEditor},
	}, ada); err == nil {
		t.Fatal("team visibility without a team id should fail")
	}
	var visibility string
	if err := owner.QueryRow(ctx, `SELECT visibility FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&visibility); err != nil {
		t.Fatal(err)
	}
	if visibility != domain.VisibilityPrivate {
		t.Fatalf("visibility = %q, want private unchanged", visibility)
	}
	var level string
	if err := owner.QueryRow(ctx, `
		SELECT share.level FROM identity.shares AS share
		WHERE share.object_type = 'task' AND share.object_id = $1::uuid
		  AND share.user_id = $2::uuid`, task.ID, sam).Scan(&level); err != nil {
		t.Fatal(err)
	}
	if level != domain.ShareViewer {
		t.Fatalf("Sam's level = %q, want viewer unchanged", level)
	}
}

func insertPerson(t *testing.T, owner *pgxpool.Pool, email string) string {
	t.Helper()
	var id string
	err := owner.QueryRow(context.Background(), `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1, sha256(convert_to($1, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		RETURNING id::text`, email, email).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApprovalDecisionsSealApproveAndDeny(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)
	ctx := context.Background()

	working := openWorkingTask(t, store)
	sealed()
	asked, err := store.Request(ctx, taskAccess, working.ID, domain.Ask{
		Tool:   "mail.send",
		Reason: "ask",
		Action: "Send the April invoice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows := sealed(); len(rows) != 0 {
		t.Fatalf("the ask sealed %v, want nothing: the ask is the run's own step", actions(rows))
	}

	decided, err := store.Decide(ctx, taskAccess, asked.ID, domain.Approve)
	if err != nil || decided.State != domain.ApprovalApproved {
		t.Fatalf("approve = %+v %v", decided, err)
	}
	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.ApprovalApprove {
		t.Fatalf("events = %v, want one approval.approve", actions(rows))
	}
	state := changeOf(t, rows[0], "state")
	if state.From != string(domain.ApprovalPending) || state.To != string(domain.ApprovalApproved) {
		t.Fatalf("state = %v -> %v", state.From, state.To)
	}
	if containsSecret(rows[0], "Send the April invoice") {
		t.Fatalf("approve changes hold the ask text: %s", changesJSON(t, rows[0]))
	}

	asked, err = store.Request(ctx, taskAccess, working.ID, domain.Ask{Tool: "mail.send", Reason: "ask", Action: "Send it again"})
	if err != nil {
		t.Fatal(err)
	}
	sealed()
	denied, err := store.Decide(ctx, taskAccess, asked.ID, domain.Deny)
	if err != nil || denied.State != domain.ApprovalDenied {
		t.Fatalf("deny = %+v %v", denied, err)
	}
	rows = sealed()
	if len(rows) != 1 || rows[0].Action != audit.ApprovalDeny {
		t.Fatalf("events = %v, want one approval.deny", actions(rows))
	}
	state = changeOf(t, rows[0], "state")
	if state.To != string(domain.ApprovalDenied) {
		t.Fatalf("state = %v -> %v, want the denial", state.From, state.To)
	}
}

func TestTaskEditorOpenSealsItsSensitiveEvent(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)

	task := openWorkingTask(t, store)
	sealed()

	editor := &stubEditorSandboxes{url: "http://127.0.0.1:9999"}
	mux := http.NewServeMux()
	tasks.Handler{
		StepUp:       func(*http.Request) bool { return true },
		View:         store,
		PublicURL:    "http://localhost:5173",
		Editor:       editor,
		EditorSigner: stubEditorSigner{},
		Audit:        appPool,
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: taskAccess.UserID, CredentialType: "session"})
			return taskAccess, true
		},
	}.Mount(mux, nil)
	served := serveWithAudit(t, mux, appPool)

	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/"+task.ID+"/editor", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("editor = %d %s", rec.Code, rec.Body.String())
	}

	rows := sealed()
	if len(rows) != 1 {
		t.Fatalf("%d events, want the one editor open", len(rows))
	}
	row := rows[0]
	if row.Action != audit.TaskEditorOpen || row.TargetID != task.ID {
		t.Fatalf("event = %s target %s, want the editor open of %s", row.Action, row.TargetID, task.ID)
	}
	// The adapter recorded the event, so the middleware left no fallback.
	if row.Reason != "" {
		t.Fatalf("reason = %q, want the handler's own event", row.Reason)
	}
	if row.ActorType != "user" || row.ActorID != taskAccess.UserID || row.CredentialType != "session" {
		t.Fatalf("actor = %s %s %s", row.ActorType, row.ActorID, row.CredentialType)
	}
	if hasAnyValue(row) {
		t.Fatalf("changes = %s, want no values", changesJSON(t, row))
	}
}

func TestTaskRouteRefusalRecordsDenied(t *testing.T) {
	owner, appPool := tasksRig(t)
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), nil)

	stranger := app.Access{UserID: "018f3b2c-7a10-7c4a-8e11-444444444444"}
	mux := http.NewServeMux()
	tasks.Handler{
		StepUp: func(*http.Request) bool { return true },
		Book:   store,
		List:   store,
		View:   store,
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: stranger.UserID, CredentialType: "session"})
			// Signed in, but no task permission: the handler refuses.
			return stranger, true
		},
	}.Mount(mux, nil)
	served := serveWithAudit(t, mux, appPool)

	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"a goal nobody may set"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a person without task permission = %d %s, want 403", rec.Code, rec.Body.String())
	}

	rows := sealed()
	if len(rows) != 1 || rows[0].Action != audit.TaskCreate {
		t.Fatalf("events = %v, want one denied task.create", actions(rows))
	}
	if rows[0].Outcome != audit.Denied {
		t.Fatalf("outcome = %s, want denied", rows[0].Outcome)
	}
	if rows[0].ActorType != "user" || rows[0].ActorID != stranger.UserID {
		t.Fatalf("actor = %s %s, want the refused person", rows[0].ActorType, rows[0].ActorID)
	}
	if containsSecret(rows[0], "a goal nobody may set") {
		t.Fatalf("denied event holds the refused goal: %s", changesJSON(t, rows[0]))
	}
}

// stubEditorSandboxes and stubEditorSigner stand in for the sandbox sidecar
// and the token signer, which the editor open needs to succeed.
type stubEditorSandboxes struct{ url string }

func (s *stubEditorSandboxes) StartEditor(context.Context, string, string) (runtime.Endpoint, error) {
	return runtime.Endpoint{URL: s.url}, nil
}

type stubEditorSigner struct{}

func (stubEditorSigner) Sign(string, string, string, time.Time) (string, error) { return "signed", nil }

// serveWithAudit mounts the audit middleware around a mux the way brain does:
// the middleware outside the cross-origin guard, the guard around the mux.
func serveWithAudit(t *testing.T, mux *http.ServeMux, app *pgxpool.Pool) http.Handler {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return audit.Middleware(audit.Routes(), mux, app, "brain", nil, log)(httpserver.Protect(mux))
}

type auditTaskRunner struct{}

func (auditTaskRunner) RunTaskTurn(context.Context, *river.Job[app.RunJobArgs]) error {
	return nil
}

func TestAutoRunAuditPersistsSafeFields(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, auditTaskRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	sealed := newSealer(t, owner)
	store := tasks.NewStore(appPool, pgtest.Runner(t, owner), riverClient)
	// OpenAuto rechecks the caller's live access, so the caller must be a joined member.
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, 'auto@example.test', sha256(convert_to('auto@example.test', 'UTF8')), 'k1', 'Auto',
		        (SELECT id FROM identity.roles WHERE key = 'owner'), now())`, taskAccess.UserID); err != nil {
		t.Fatal(err)
	}

	const (
		agentID    = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa88"
		openKey    = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb88"
		openDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	res, err := store.OpenAuto(ctx, taskAccess, tasks.AutoOpenInput{
		Goal:       "Audit auto-run create",
		AgentID:    agentID,
		Budget:     domain.DefaultBudget,
		OpenKey:    openKey,
		OpenDigest: openDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := sealed()
	var raw string
	var found bool
	for _, row := range rows {
		if row.Action == audit.TaskCreate && row.TargetID == res.Task.ID {
			raw = changesJSON(t, row)
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("missing task.create audit event in %v", actions(rows))
	}
	var changes struct {
		Fields []string `json:"fields"`
		Values map[string]struct {
			To any `json:"to"`
		} `json:"values"`
	}
	if err := json.Unmarshal([]byte(raw), &changes); err != nil {
		t.Fatalf("unmarshal changes %s: %v", raw, err)
	}
	if got := changes.Values["runner_owned"].To; got != true {
		t.Fatalf("task.create changes runner_owned = %#v (%s), want true", got, raw)
	}
	if got := changes.Values["agent_id"].To; got != agentID {
		t.Fatalf("task.create changes agent_id = %#v (%s), want %s", got, raw, agentID)
	}
}
