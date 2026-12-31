//go:build integration

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/tasks"
	httpapi "github.com/upmo-ai/upmo/internal/tasks/adapters/http"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	aliceID     = "018f3b2c-7a10-7c4a-8e11-111111111111"
	bobID       = "018f3b2c-7a10-7c4a-8e11-222222222222"
	managerID   = "018f3b2c-7a10-7c4a-8e11-444444444444"
	usableAgent = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"
	otherAgent  = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"
	// allNames is every automation and task name plus agent:view, and no
	// members:manage, so a refusal test drops exactly one of them.
	allNames = "task:create,task:view,task:edit,task:delete,automation:create,automation:view,automation:edit,automation:delete,agent:view"
)

type automationRig struct {
	t       *testing.T
	owner   *pgxpool.Pool
	store   postgres.Store
	handler http.Handler
	stepUp  atomic.Bool
	// workerDown takes the task worker away, which refuses a run now.
	workerDown atomic.Bool
}

// newAutomationRig serves the real task handler, behind the real audit
// middleware, on a fresh database. The test
// stands in for the session: X-Test-User and X-Test-Allow are the person and
// the allow list the brain would resolve.
func newAutomationRig(t *testing.T) *automationRig {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT people.id, people.email, people.email_hash, 'test', people.name, role.id, now()
		FROM (VALUES
			($1::uuid, 'alice@example.test', decode(repeat('11', 32), 'hex'), 'Alice', 'member'),
			($2::uuid, 'bob@example.test', decode(repeat('22', 32), 'hex'), 'Bob', 'member'),
			($3::uuid, 'manager@example.test', decode(repeat('44', 32), 'hex'), 'Manager', 'admin'),
			('018f3b2c-7a10-7c4a-8e11-333333333333'::uuid, 'install-owner@example.test', decode(repeat('33', 32), 'hex'), 'Install owner', 'owner')
		) AS people(id, email, email_hash, name, role_key)
		JOIN identity.roles AS role ON role.key = people.role_key`, aliceID, bobID, managerID); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, idleRunner{})
	enqueuer, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	rig := &automationRig{t: t, owner: owner, store: postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enqueuer, RunnerReady: func() bool { return true }}}
	access := func(r *http.Request) (app.Access, bool) {
		user := r.Header.Get("X-Test-User")
		if user == "" {
			return app.Access{}, false
		}
		return app.Access{UserID: user, Allow: r.Header.Get("X-Test-Allow")}, true
	}
	handler := httpapi.Handler{
		Book:             rig.store,
		List:             rig.store,
		View:             rig.store,
		Automations:      rig.store,
		Access:           access,
		AutomationAccess: access,
		PersonTimeZone: func(ctx context.Context, userID string) (string, error) {
			return identity.PersonTimeZone(ctx, rig.store.Pool, userID)
		},
		AgentUsable: func(_ context.Context, _ string, agentID string) (domain.PlanApproval, bool, error) {
			return domain.PlanApprovalRisky, agentID == usableAgent, nil
		},
		TaskWorkerRegistered: func() bool { return !rig.workerDown.Load() },
		StepUp:               func(*http.Request) bool { return rig.stepUp.Load() },
		Fresh:                func(*http.Request) bool { return rig.stepUp.Load() },
	}
	mux := http.NewServeMux()
	handler.Mount(mux, nil)
	rig.handler = audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)
	return rig
}

// steppedUp is a fresh sign-in for a direct store call.
func steppedUp() bool { return true }

// idleRunner takes the queued first turn of a fired task and does nothing.
type idleRunner struct{}

func (idleRunner) RunTaskTurn(context.Context, *river.Job[app.RunJobArgs]) error { return nil }

type automationBody struct {
	ID            string        `json:"id"`
	OwnerUserID   string        `json:"owner_user_id"`
	TemplateID    string        `json:"template_id"`
	Name          string        `json:"name"`
	Kind          string        `json:"kind"`
	Spec          string        `json:"spec"`
	TimeZone      string        `json:"time_zone"`
	Notify        string        `json:"notify"`
	Mode          string        `json:"mode"`
	Reason        string        `json:"reason"`
	Failures      int           `json:"failures"`
	ScheduleWords string        `json:"schedule_words"`
	NextRuns      []string      `json:"next_runs"`
	Template      *templateBody `json:"template"`
}

type templateBody struct {
	Goal       string   `json:"goal"`
	AgentID    string   `json:"agent_id"`
	Budget     int64    `json:"budget"`
	Outline    []string `json:"outline"`
	Deliveries []string `json:"deliveries"`
}

// do sends one request as user with allow and returns the status and body.
func (rig *automationRig) do(method, path, user, allow string, body any, headers ...string) (int, []byte) {
	rig.t.Helper()
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			rig.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if user != "" {
		req.Header.Set("X-Test-User", user)
		req.Header.Set("X-Test-Allow", allow)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	rig.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (rig *automationRig) automation(raw []byte) automationBody {
	rig.t.Helper()
	var out automationBody
	if err := json.Unmarshal(raw, &out); err != nil {
		rig.t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

func (rig *automationRig) count(query string, args ...any) int64 {
	rig.t.Helper()
	var n int64
	if err := rig.owner.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		rig.t.Fatal(err)
	}
	return n
}

// rows counts what one person owns across the automation tables, and the
// automation.create events.
func (rig *automationRig) rows(user string) string {
	rig.t.Helper()
	var out string
	if err := rig.owner.QueryRow(context.Background(), `
		SELECT concat_ws('/',
			(SELECT count(*) FROM tasks.templates WHERE owner_user_id = $1::uuid),
			(SELECT count(*) FROM tasks.template_steps s JOIN tasks.templates t ON t.id = s.template_id WHERE t.owner_user_id = $1::uuid),
			(SELECT count(*) FROM tasks.template_deliveries d JOIN tasks.templates t ON t.id = d.template_id WHERE t.owner_user_id = $1::uuid),
			(SELECT count(*) FROM tasks.automations WHERE owner_user_id = $1::uuid),
			(SELECT count(*) FROM audit.pending WHERE action = 'automation.create' AND outcome = 'success'))`, user).Scan(&out); err != nil {
		rig.t.Fatal(err)
	}
	return out
}

func digestBody() map[string]any {
	return map[string]any{
		"name":       "Morning digest",
		"kind":       "cron",
		"spec":       "0 9 * * 1-5",
		"goal":       "Summarize open items",
		"agent_id":   usableAgent,
		"outline":    []string{"Gather", "Write"},
		"deliveries": []string{"digest.md"},
		"budget":     2000000,
	}
}

func with(body map[string]any, key string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range body {
		out[k] = v
	}
	if value == nil {
		delete(out, key)
	} else {
		out[key] = value
	}
	return out
}

func without(names, drop string) string {
	parts := []string{}
	for _, part := range strings.Split(names, ",") {
		if part != drop {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, ",")
}

// text reads one text value as the database owner.
func (rig *automationRig) text(query string, args ...any) string {
	rig.t.Helper()
	var out string
	if err := rig.owner.QueryRow(context.Background(), query, args...).Scan(&out); err != nil {
		rig.t.Fatalf("%s: %v", query, err)
	}
	return out
}

func (rig *automationRig) exec(query string, args ...any) {
	rig.t.Helper()
	if _, err := rig.owner.Exec(context.Background(), query, args...); err != nil {
		rig.t.Fatalf("%s: %v", query, err)
	}
}

// seed runs one statement with the triggers off, for a state no route writes.
func (rig *automationRig) seed(query string, args ...any) string {
	rig.t.Helper()
	ctx := context.Background()
	tx, err := rig.owner.Begin(ctx)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		rig.t.Fatal(err)
	}
	var out string
	if err := tx.QueryRow(ctx, query, args...).Scan(&out); err != nil {
		rig.t.Fatalf("%s: %v", query, err)
	}
	if err := tx.Commit(ctx); err != nil {
		rig.t.Fatal(err)
	}
	return out
}

// create makes one automation for user and returns it.
func (rig *automationRig) create(user string, body map[string]any) automationBody {
	rig.t.Helper()
	status, raw := rig.do(http.MethodPost, "/api/automations", user, allNames, body)
	if status != http.StatusCreated {
		rig.t.Fatalf("create = %d %s", status, raw)
	}
	return rig.automation(raw)
}

// switchOn turns one of user's automations on with a fresh sign-in.
func (rig *automationRig) switchOn(user, id string) {
	rig.t.Helper()
	rig.stepUp.Store(true)
	defer rig.stepUp.Store(false)
	if status, raw := rig.do(http.MethodPost, "/api/automations/"+id+"/mode", user, allNames, map[string]any{"mode": "on"}); status != http.StatusOK {
		rig.t.Fatalf("switch on = %d %s", status, raw)
	}
}

type runBody struct {
	TaskID string `json:"task_id"`
	Reused bool   `json:"reused"`
}

// run fires one automation as user and returns the status, body and raw answer.
func (rig *automationRig) run(user, id, key string, body any) (int, runBody, string) {
	rig.t.Helper()
	headers := []string{}
	if key != "" {
		headers = append(headers, "Idempotency-Key", key)
	}
	status, raw := rig.do(http.MethodPost, "/api/automations/"+id+"/run", user, allNames, body, headers...)
	var out runBody
	if status < 300 {
		if err := json.Unmarshal(raw, &out); err != nil {
			rig.t.Fatalf("decode %s: %v", raw, err)
		}
	}
	return status, out, string(raw)
}

// unrecorded counts the changes the middleware found with no event of their own.
func (rig *automationRig) unrecorded() int64 {
	rig.t.Helper()
	return rig.count(`SELECT count(*) FROM audit.pending WHERE reason = 'unrecorded'`)
}

// Examples 1.a, 1.b, 1.c and 9.a.
func TestAutomationsHTTPCreateAtomicAndDraft(t *testing.T) {
	rig := newAutomationRig(t)

	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, digestBody())
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	got := rig.automation(raw)
	if got.Mode != domain.ModeOff || got.TemplateID == "" || got.OwnerUserID != aliceID || got.TimeZone != "UTC" || got.Notify != domain.NotifyEvery {
		t.Fatalf("created = %+v", got)
	}
	if got.ScheduleWords != "Every weekday at 09:00" || len(got.NextRuns) != 3 {
		t.Fatalf("schedule = %q %v, want Every weekday at 09:00 and 3 runs", got.ScheduleWords, got.NextRuns)
	}
	for _, run := range got.NextRuns {
		at, err := time.Parse(time.RFC3339, run)
		if err != nil || at.UTC().Hour() != 9 || at.Weekday() == time.Saturday || at.Weekday() == time.Sunday {
			t.Fatalf("next run %q = %v %v", run, at, err)
		}
	}
	if got.Template == nil || got.Template.Goal != "Summarize open items" || got.Template.AgentID != usableAgent || got.Template.Budget != 2000000 ||
		strings.Join(got.Template.Outline, ",") != "Gather,Write" || strings.Join(got.Template.Deliveries, ",") != "digest.md" {
		t.Fatalf("created template = %+v", got.Template)
	}
	if rows := rig.rows(aliceID); rows != "1/2/1/1/1" {
		t.Fatalf("rows after create = %s, want 1/2/1/1/1", rows)
	}

	for _, tc := range []struct {
		name string
		body any
	}{
		{"five minute cron", with(digestBody(), "spec", "*/5 * * * *")},
		{"mars zone", with(digestBody(), "time_zone", "Mars/Olympus")},
		{"local zone", with(digestBody(), "time_zone", "Local")},
		{"event kind", with(digestBody(), "kind", "event")},
		{"channel kind", with(digestBody(), "kind", "channel")},
		{"unusable agent", with(digestBody(), "agent_id", otherAgent)},
		{"not json", "{"},
	} {
		if status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, tc.body); status != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", tc.name, status, raw)
		}
	}
	if rows := rig.rows(aliceID); rows != "1/2/1/1/1" {
		t.Fatalf("rows after refused creates = %s, want 1/2/1/1/1", rows)
	}

	// Missing only automation:create, the template and its children insert,
	// then the automation insert is refused and the whole transaction rolls back.
	noCreate := "task:create,task:view,automation:view,agent:view"
	if status, raw := rig.do(http.MethodPost, "/api/automations", bobID, noCreate, digestBody()); status != http.StatusForbidden {
		t.Fatalf("create without automation:create = %d %s, want 403", status, raw)
	}
	_, err := rig.store.CreateAutomation(context.Background(), app.Access{UserID: bobID, Allow: noCreate}, app.CreateAutomationInput{
		Name: "Morning digest", Kind: domain.KindCron, Spec: "0 9 * * 1-5", TimeZone: "UTC", Notify: domain.NotifyEvery,
		Template: domain.Template{Goal: "Summarize open items", AgentID: usableAgent, Outline: []string{"Gather", "Write"}, Deliveries: []string{"digest.md"}, Budget: 2000000},
	})
	if !errors.Is(err, app.ErrAccess) {
		t.Fatalf("store create without automation:create = %v, want %v", err, app.ErrAccess)
	}
	if rows := rig.rows(bobID); rows != "0/0/0/0/1" {
		t.Fatalf("bob rows after refused create = %s, want 0/0/0/0/1 (only alice's event)", rows)
	}

	draftFromTask(t, rig)
}

// draftFromTask is Example 9.a: a finished task prefills a new automation and
// the read writes nothing.
func draftFromTask(t *testing.T, rig *automationRig) {
	rig.exec(`UPDATE identity.users SET time_zone = 'Europe/Berlin' WHERE id = $1::uuid`, aliceID)
	task := func(owner, visibility, status, goal, agent string, budget int64, plan any) string {
		return rig.seed(`
			INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, agent_id, budget, plan, allow)
			VALUES ($1::uuid, $2, $3, $4, NULLIF($5, '')::uuid, $6, $7::jsonb, 'task:create,task:view,task:edit')
			RETURNING id::text`, owner, visibility, goal, status, agent, budget, plan)
	}
	plan := `{"flow":"standard","units":[{"unit":1,"title":"Gather the mail","criteria":[]},{"unit":2,"title":"Write the digest","criteria":[]}]}`
	longGoal := strings.Repeat("é", 120)
	units := make([]map[string]any, 13)
	for i := range units {
		units[i] = map[string]any{"unit": i + 1, "title": fmt.Sprintf("Unit %d", i+1), "criteria": []any{}}
	}
	longPlan, err := json.Marshal(map[string]any{"flow": "standard", "units": units})
	if err != nil {
		t.Fatal(err)
	}
	planned := task(aliceID, "private", "Done", "Summarize the mail", usableAgent, 3000000, plan)
	bare := task(aliceID, "private", "Done", longGoal, "", 0, nil)
	capped := task(aliceID, "private", "Done", "Many units", "", 0, string(longPlan))
	shared := task(bobID, "everyone", "Done", "Shared by Bob", "", 0, nil)
	hidden := task(bobID, "private", "Done", "Bob's own", "", 0, nil)
	working := task(aliceID, "private", "Working", "Still going", "", 0, nil)

	// Every table the route must leave alone.
	written := func() string {
		return rig.text(`SELECT concat_ws('/',
			(SELECT count(*) FROM tasks.tasks), (SELECT count(*) FROM tasks.templates), (SELECT count(*) FROM tasks.template_steps),
			(SELECT count(*) FROM tasks.template_deliveries), (SELECT count(*) FROM tasks.automations), (SELECT count(*) FROM tasks.automation_fires),
			(SELECT count(*) FROM audit.pending), (SELECT count(*) FROM audit.events))`)
	}
	before := written()
	twelve := `"Unit 1","Unit 2","Unit 3","Unit 4","Unit 5","Unit 6","Unit 7","Unit 8","Unit 9","Unit 10","Unit 11","Unit 12"`
	for _, tc := range []struct {
		name, id string
		status   int
		want     string
	}{
		{"planned", planned, http.StatusOK, `{"name":"Summarize the mail","goal":"Summarize the mail","agent_id":"` + usableAgent + `","budget":3000000,"outline":["Gather the mail","Write the digest"],"deliveries":[],"time_zone":"Europe/Berlin"}`},
		{"bare", bare, http.StatusOK, `{"name":"` + strings.Repeat("é", 80) + `","goal":"` + longGoal + `","agent_id":null,"budget":2000000,"outline":[],"deliveries":[],"time_zone":"Europe/Berlin"}`},
		{"13 units", capped, http.StatusOK, `{"name":"Many units","goal":"Many units","agent_id":null,"budget":2000000,"outline":[` + twelve + `],"deliveries":[],"time_zone":"Europe/Berlin"}`},
		{"shared", shared, http.StatusOK, `{"name":"Shared by Bob","goal":"Shared by Bob","agent_id":null,"budget":2000000,"outline":[],"deliveries":[],"time_zone":"Europe/Berlin"}`},
		{"hidden", hidden, http.StatusNotFound, `{"error":"no such task"}`},
		{"working", working, http.StatusConflict, `{"error":"the task cannot take that step"}`},
		{"not a task id", "nope", http.StatusBadRequest, `{"error":"the task input was refused"}`},
	} {
		status, raw := rig.do(http.MethodPost, "/api/tasks/"+tc.id+"/automate", aliceID, allNames, nil)
		if status != tc.status || strings.TrimSpace(string(raw)) != tc.want {
			t.Errorf("automate %s = %d %s, want %d %s", tc.name, status, raw, tc.status, tc.want)
		}
	}
	if after := written(); after != before {
		t.Fatalf("rows after automate = %s, want %s", after, before)
	}
}

// Example 2.a.
func TestAutomationsHTTPOwnTemplateOnly(t *testing.T) {
	rig := newAutomationRig(t)
	ctx := context.Background()
	bobTemplate, err := app.SaveTemplate(ctx, rig.store, app.Access{UserID: bobID, Allow: allNames}, "", domain.Template{Goal: "Bob's work", AgentID: usableAgent, Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	aliceTemplate, err := app.SaveTemplate(ctx, rig.store, app.Access{UserID: aliceID, Allow: allNames}, "", domain.Template{Goal: "Alice's work", AgentID: usableAgent, Outline: []string{"Plan"}, Budget: 50})
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"name": "Reuse", "kind": "cron", "spec": "0 9 * * *", "template_id": bobTemplate}
	if status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, body); status != http.StatusNotFound {
		t.Fatalf("create on bob's template = %d %s, want 404", status, raw)
	}
	missing := with(body, "template_id", "018f3b2c-7a10-7c4a-8e11-999999999999")
	if status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, missing); status != http.StatusNotFound {
		t.Fatalf("create on a missing template = %d %s, want 404", status, raw)
	}
	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, with(body, "template_id", aliceTemplate))
	if status != http.StatusCreated {
		t.Fatalf("create on own template = %d %s", status, raw)
	}
	got := rig.automation(raw)
	if got.TemplateID != aliceTemplate || got.Mode != domain.ModeOff || got.Template == nil || got.Template.Goal != "Alice's work" || got.Template.Budget != 50 || strings.Join(got.Template.Outline, ",") != "Plan" {
		t.Fatalf("created on own template = %+v %+v", got, got.Template)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.templates WHERE owner_user_id = $1::uuid`, aliceID); n != 1 {
		t.Fatalf("alice templates = %d, want 1 (reused)", n)
	}
}

// Example 3.a.
func TestAutomationsHTTPTimeZoneOverride(t *testing.T) {
	rig := newAutomationRig(t)
	if _, err := rig.owner.Exec(context.Background(), `UPDATE identity.users SET time_zone = 'Europe/Berlin' WHERE id = $1::uuid`, aliceID); err != nil {
		t.Fatal(err)
	}
	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, digestBody())
	if status != http.StatusCreated {
		t.Fatalf("alice create = %d %s", status, raw)
	}
	alice := rig.automation(raw)
	if alice.TimeZone != "Europe/Berlin" || len(alice.NextRuns) != 3 {
		t.Fatalf("alice zone = %q runs %v, want Europe/Berlin", alice.TimeZone, alice.NextRuns)
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339, alice.NextRuns[0])
	if err != nil || at.In(berlin).Hour() != 9 {
		t.Fatalf("alice next run %q = %v, want 09:00 Berlin", alice.NextRuns[0], err)
	}
	if _, offset := at.Zone(); offset == 0 {
		t.Fatalf("alice next run %q is not in the Berlin offset", alice.NextRuns[0])
	}
	status, raw = rig.do(http.MethodPost, "/api/automations", bobID, allNames, digestBody())
	if status != http.StatusCreated {
		t.Fatalf("bob create = %d %s", status, raw)
	}
	if bob := rig.automation(raw); bob.TimeZone != "UTC" {
		t.Fatalf("bob zone = %q, want UTC", bob.TimeZone)
	}
	// An explicit zone wins over the person's.
	status, raw = rig.do(http.MethodPost, "/api/automations", aliceID, allNames, with(digestBody(), "time_zone", "Asia/Tokyo"))
	if status != http.StatusCreated || rig.automation(raw).TimeZone != "Asia/Tokyo" {
		t.Fatalf("explicit zone = %d %s", status, raw)
	}
}

// Example 4.b.
func TestAutomationsHTTPAccessRoles(t *testing.T) {
	rig := newAutomationRig(t)
	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, digestBody())
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	id := rig.automation(raw).ID
	path := "/api/automations/" + id
	rename := map[string]any{"name": "Renamed"}
	modeOff, modeOn, toBob := map[string]any{"mode": "off"}, map[string]any{"mode": "on"}, map[string]any{"owner_user_id": bobID}

	for _, tc := range []struct {
		method, path string
		body         any
		needs        []string
	}{
		{http.MethodPost, "/api/automations", digestBody(), []string{"task:create", "task:view", "automation:create", "automation:view"}},
		{http.MethodGet, path, nil, []string{"task:view", "automation:view"}},
		{http.MethodPatch, path, rename, []string{"task:view", "task:edit", "automation:view", "automation:edit"}},
		{http.MethodDelete, path, nil, []string{"task:view", "task:delete", "automation:view", "automation:delete"}},
		{http.MethodPost, path + "/mode", modeOff, []string{"task:view", "task:edit", "automation:view", "automation:edit"}},
		{http.MethodPost, path + "/run", nil, []string{"task:create", "task:view", "task:edit", "automation:view", "automation:edit"}},
		{http.MethodPost, path + "/duplicate", nil, []string{"task:create", "task:view", "automation:create", "automation:view"}},
		{http.MethodGet, path + "/runs", nil, []string{"task:view", "automation:view"}},
		// allNames holds every other name, so only members:manage is missing.
		{http.MethodPost, path + "/reassign", toBob, []string{"members:manage"}},
	} {
		for _, name := range tc.needs {
			if status, raw := rig.do(tc.method, tc.path, aliceID, without(allNames, name), tc.body); status != http.StatusForbidden {
				t.Errorf("%s %s without %s = %d %s, want 403", tc.method, tc.path, name, status, raw)
			}
		}
	}
	if rows := rig.rows(aliceID); rows != "1/2/1/1/1" {
		t.Fatalf("rows after refused calls = %s, want 1/2/1/1/1", rows)
	}

	viewer := "task:view,automation:view,agent:view"
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/automations", digestBody()},
		{http.MethodPatch, path, rename},
		{http.MethodDelete, path, nil},
		{http.MethodPost, path + "/mode", modeOff},
		{http.MethodPost, path + "/run", nil},
		{http.MethodPost, path + "/duplicate", nil},
		{http.MethodPost, path + "/reassign", toBob},
	} {
		if status, raw := rig.do(tc.method, tc.path, aliceID, viewer, tc.body); status != http.StatusForbidden {
			t.Errorf("viewer %s %s = %d %s, want 403", tc.method, tc.path, status, raw)
		}
	}

	// Another member and a manager get 404 on single-item routes.
	manager := allNames + ",members:manage"
	for _, who := range []struct{ user, allow string }{{bobID, allNames}, {managerID, manager}} {
		for _, tc := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, path, nil},
			{http.MethodPatch, path, rename},
			{http.MethodDelete, path, nil},
			// No step-up here: the owner check answers before it, and before the no-op.
			{http.MethodPost, path + "/mode", modeOn},
			{http.MethodPost, path + "/mode", modeOff},
			{http.MethodPost, path + "/run", nil},
			{http.MethodPost, path + "/duplicate", nil},
			{http.MethodGet, path + "/runs", nil},
		} {
			status, raw := rig.do(tc.method, tc.path, who.user, who.allow, tc.body)
			if status != http.StatusNotFound || strings.TrimSpace(string(raw)) != `{"error":"no such automation"}` {
				t.Errorf("%s %s by %s = %d %s, want 404", tc.method, tc.path, who.user, status, raw)
			}
		}
	}
	if got := rig.count(`SELECT count(*) FROM tasks.automations WHERE id = $1::uuid AND name = 'Morning digest'`, id); got != 1 {
		t.Fatalf("alice's automation changed by others")
	}

	// The list: another member sees none of alice's; a manager sees it without the template.
	status, raw = rig.do(http.MethodGet, "/api/automations", bobID, allNames, nil)
	if status != http.StatusOK || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("bob list = %d %s, want []", status, raw)
	}
	status, raw = rig.do(http.MethodGet, "/api/automations", managerID, manager, nil)
	var listed []automationBody
	if status != http.StatusOK || json.Unmarshal(raw, &listed) != nil || len(listed) != 1 || listed[0].ID != id || listed[0].Name != "Morning digest" || listed[0].Template != nil {
		t.Fatalf("manager list = %d %s, want alice's row without its template", status, raw)
	}
	status, raw = rig.do(http.MethodGet, "/api/automations", aliceID, allNames, nil)
	if status != http.StatusOK || json.Unmarshal(raw, &listed) != nil || len(listed) != 1 || listed[0].Template == nil || listed[0].Template.Goal != "Summarize open items" {
		t.Fatalf("alice list = %d %s", status, raw)
	}
	status, raw = rig.do(http.MethodGet, path, aliceID, allNames, nil)
	if status != http.StatusOK || rig.automation(raw).ID != id {
		t.Fatalf("alice read = %d %s", status, raw)
	}

	// A token or an empty allow list is no signed-in person.
	if status, raw := rig.do(http.MethodGet, "/api/automations", aliceID, allNames, nil, "Authorization", "Bearer upmo_x"); status != http.StatusForbidden || !strings.Contains(string(raw), "needs a signed-in person") {
		t.Fatalf("bearer list = %d %s, want 403 needs a signed-in person", status, raw)
	}
	if status, raw := rig.do(http.MethodGet, "/api/automations", aliceID, "", nil); status != http.StatusForbidden {
		t.Fatalf("empty allow list = %d %s, want 403", status, raw)
	}
	if status, raw := rig.do(http.MethodGet, "/api/automations", "", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("no person = %d %s, want 401", status, raw)
	}

	// Delete needs the delete names, not the edit names.
	deleter := "task:view,task:delete,automation:view,automation:delete"
	if status, raw := rig.do(http.MethodDelete, path, aliceID, deleter, nil); status != http.StatusNoContent {
		t.Fatalf("delete without edit names = %d %s, want 204", status, raw)
	}
	if status, raw := rig.do(http.MethodGet, path, aliceID, allNames, nil); status != http.StatusNotFound {
		t.Fatalf("read after delete = %d %s, want 404", status, raw)
	}
}

// Examples 5.a and 5.b, and the omitted-field rule of PATCH.
func TestAutomationsHTTPStepUpModeAndBudget(t *testing.T) {
	rig := newAutomationRig(t)
	ctx := context.Background()
	alice := app.Access{UserID: aliceID, Allow: allNames}
	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, digestBody())
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	first := rig.automation(raw)
	status, raw = rig.do(http.MethodPost, "/api/automations", aliceID, allNames, map[string]any{"name": "Shared", "kind": "cron", "spec": "0 10 * * *", "template_id": first.TemplateID})
	if status != http.StatusCreated {
		t.Fatalf("create shared = %d %s", status, raw)
	}
	second := rig.automation(raw)
	if _, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOn, steppedUp); err != nil {
		t.Fatal(err)
	}
	budget := func() int64 {
		return rig.count(`SELECT budget FROM tasks.templates WHERE id = $1::uuid`, first.TemplateID)
	}
	path := "/api/automations/" + first.ID

	// A1 is off, but A2 shares its template and is on: the raise needs a step-up.
	status, raw = rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"budget": 3000000})
	if status != http.StatusForbidden || !strings.Contains(string(raw), "sign in again") || budget() != 2000000 {
		t.Fatalf("raise without step-up = %d %s budget %d, want 403 sign in again and 2000000", status, raw, budget())
	}
	// A name-only edit needs none and keeps every other saved value.
	status, raw = rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"name": "Evening digest"})
	if status != http.StatusOK {
		t.Fatalf("rename = %d %s", status, raw)
	}
	renamed := rig.automation(raw)
	if renamed.Name != "Evening digest" || renamed.Spec != first.Spec || renamed.Kind != first.Kind || renamed.TimeZone != first.TimeZone || renamed.Notify != first.Notify ||
		renamed.Template == nil || renamed.Template.Goal != "Summarize open items" || renamed.Template.Budget != 2000000 ||
		strings.Join(renamed.Template.Outline, ",") != "Gather,Write" || strings.Join(renamed.Template.Deliveries, ",") != "digest.md" {
		t.Fatalf("rename changed other values = %+v %+v", renamed, renamed.Template)
	}
	// Lowering needs none either.
	if status, raw := rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"budget": 1000000}); status != http.StatusOK || budget() != 1000000 {
		t.Fatalf("lower = %d %s budget %d", status, raw, budget())
	}
	rig.stepUp.Store(true)
	if status, raw := rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"budget": 3000000}); status != http.StatusOK || budget() != 3000000 {
		t.Fatalf("raise with step-up = %d %s budget %d", status, raw, budget())
	}
	rig.stepUp.Store(false)
	// Validation answers before any lock or step-up.
	if status, raw := rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"budget": 0}); status != http.StatusBadRequest {
		t.Fatalf("zero budget = %d %s, want 400", status, raw)
	}
	if status, raw := rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"kind": "event"}); status != http.StatusBadRequest {
		t.Fatalf("event kind = %d %s, want 400", status, raw)
	}
	// With both off, a raise needs no step-up.
	if _, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOff, nil); err != nil {
		t.Fatal(err)
	}
	if status, raw := rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"budget": 4000000}); status != http.StatusOK || budget() != 4000000 {
		t.Fatalf("raise while all off = %d %s budget %d", status, raw, budget())
	}

	switchModes(t, rig)

	// A raise racing a switch-on never commits a raised budget on an on automation without a step-up.
	pgtest.BothOrders(t, map[string]func(*testing.T){
		"child-first": func(t *testing.T) { raceRaiseSwitchOn(t, rig, first, second, true) },
		"end-first":   func(t *testing.T) { raceRaiseSwitchOn(t, rig, first, second, false) },
	})
}

// switchModes is Example 5.a for POST /mode.
func switchModes(t *testing.T, rig *automationRig) {
	item := rig.create(aliceID, digestBody())
	path := "/api/automations/" + item.ID + "/mode"
	mode := func(user, allow string, body any) (int, string) {
		t.Helper()
		status, raw := rig.do(http.MethodPost, path, user, allow, body)
		return status, strings.TrimSpace(string(raw))
	}
	saved := func() string {
		return rig.text(`SELECT mode || '/' || reason FROM tasks.automations WHERE id = $1::uuid`, item.ID)
	}
	events := func() int64 {
		return rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.mode' AND outcome = 'success' AND target_id = $1`, item.ID)
	}
	on, off := map[string]any{"mode": "on"}, map[string]any{"mode": "off"}
	const again, gone = `{"error":"sign in again"}`, `{"error":"no such automation"}`

	for _, who := range []struct{ user, allow string }{{bobID, allNames}, {managerID, allNames + ",members:manage"}} {
		if status, raw := mode(who.user, who.allow, on); status != http.StatusNotFound || raw != gone {
			t.Errorf("on by %s without step-up = %d %s, want 404", who.user, status, raw)
		}
	}
	for _, body := range []any{map[string]any{"mode": "paused"}, map[string]any{}, "{"} {
		if status, raw := mode(aliceID, allNames, body); status != http.StatusBadRequest {
			t.Errorf("mode %v = %d %s, want 400", body, status, raw)
		}
	}
	if status, raw := mode(aliceID, allNames, on); status != http.StatusForbidden || raw != again || saved() != "off/" {
		t.Fatalf("on without step-up = %d %s row %s, want 403 sign in again and off", status, raw, saved())
	}
	if status, raw := mode(aliceID, allNames, off); status != http.StatusOK || events() != 0 {
		t.Fatalf("off to off = %d %s with %d events, want 200 and 0", status, raw, events())
	}

	rig.stepUp.Store(true)
	status, raw := mode(aliceID, allNames, on)
	if status != http.StatusOK || saved() != "on/" || events() != 1 {
		t.Fatalf("on with step-up = %d %s row %s with %d events", status, raw, saved(), events())
	}
	if got := rig.automation([]byte(raw)); got.ID != item.ID || got.Mode != domain.ModeOn || got.ScheduleWords != "Every weekday at 09:00" || len(got.NextRuns) != 3 || got.Template == nil {
		t.Fatalf("switched on = %+v", got)
	}
	if status, raw := mode(aliceID, allNames, on); status != http.StatusOK || events() != 1 {
		t.Fatalf("on to on = %d %s with %d events, want 200 and 1", status, raw, events())
	}
	rig.stepUp.Store(false)
	if status, raw := mode(aliceID, allNames, on); status != http.StatusForbidden || raw != again {
		t.Fatalf("on to on without step-up = %d %s, want 403", status, raw)
	}
	if status, raw := mode(aliceID, allNames, off); status != http.StatusOK || rig.automation([]byte(raw)).Mode != domain.ModeOff || saved() != "off/" || events() != 2 {
		t.Fatalf("off without step-up = %d %s row %s with %d events", status, raw, saved(), events())
	}

	// A restored owner waits for a manager's reassign.
	rig.exec(`UPDATE tasks.automations SET reason = 'owner_left' WHERE id = $1::uuid`, item.ID)
	rig.stepUp.Store(true)
	defer rig.stepUp.Store(false)
	if status, raw := mode(aliceID, allNames, on); status != http.StatusConflict || saved() != "off/owner_left" {
		t.Fatalf("on after owner_left = %d %s row %s, want 409", status, raw, saved())
	}

	// The twenty-first switch-on is over the limit.
	full := rig.create(bobID, digestBody())
	if n := rig.seed(`
		WITH added AS (
			INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, mode, armed_at)
			SELECT $1::uuid, $2::uuid, 'On ' || n, 'cron', '0 9 * * *', 'UTC', 'on', now() FROM generate_series(1, 20) AS n
			RETURNING 1
		) SELECT count(*)::text FROM added`, bobID, full.TemplateID); n != "20" {
		t.Fatalf("seeded on automations = %s", n)
	}
	if status, raw := rig.do(http.MethodPost, "/api/automations/"+full.ID+"/mode", bobID, allNames, on); status != http.StatusConflict || !strings.Contains(string(raw), "too many automations are on") {
		t.Fatalf("on past the limit = %d %s, want 409", status, raw)
	}
	if n := rig.unrecorded(); n != 0 {
		t.Fatalf("unrecorded changes = %d, want 0", n)
	}
}

func raceRaiseSwitchOn(t *testing.T, rig *automationRig, first, second automationBody, switchFirst bool) {
	ctx := context.Background()
	alice := app.Access{UserID: aliceID, Allow: allNames}
	if _, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOff, nil); err != nil {
		t.Fatal(err)
	}
	before := rig.count(`SELECT budget FROM tasks.templates WHERE id = $1::uuid`, first.TemplateID)
	raised := before + 1000000
	tx, err := rig.store.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, aliceID, allNames); err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	if switchFirst {
		// SetAutomationMode's lock: the one automation row.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks.automations WHERE id = $1::uuid AND owner_user_id = $2::uuid FOR UPDATE`, second.ID, aliceID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode = 'on' WHERE id = $1::uuid`, second.ID); err != nil {
			t.Fatal(err)
		}
		go func() {
			status, raw := rig.do(http.MethodPatch, "/api/automations/"+first.ID, aliceID, allNames, map[string]any{"budget": raised})
			if status != http.StatusForbidden {
				done <- errors.New("raise after switch-on: " + http.StatusText(status) + " " + string(raw))
				return
			}
			done <- nil
		}()
	} else {
		// UpdateAutomation's locks: the template, then every automation on it.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks.templates WHERE id = $1::uuid FOR UPDATE`, first.TemplateID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks.automations WHERE template_id = $1::uuid AND owner_user_id = $2::uuid ORDER BY id FOR UPDATE`, first.TemplateID, aliceID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.templates SET budget = $2 WHERE id = $1::uuid`, first.TemplateID, raised); err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOn, steppedUp)
			done <- err
		}()
	}
	waitBlocked(t, rig.owner, pid)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := rig.owner.QueryRow(ctx, `SELECT mode FROM tasks.automations WHERE id = $1::uuid`, second.ID).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	got := rig.count(`SELECT budget FROM tasks.templates WHERE id = $1::uuid`, first.TemplateID)
	switch {
	case switchFirst && (mode != domain.ModeOn || got != before):
		t.Fatalf("switch first: mode %s budget %d, want on and %d", mode, got, before)
	case !switchFirst && (mode != domain.ModeOn || got != raised):
		t.Fatalf("raise first: mode %s budget %d, want on and %d", mode, got, raised)
	}
}

// Example 7.a.
func TestAutomationsHTTPDeleteKeepsTasksAndTemplates(t *testing.T) {
	rig := newAutomationRig(t)
	ctx := context.Background()
	alice := app.Access{UserID: aliceID, Allow: allNames}
	templateID, err := app.SaveTemplate(ctx, rig.store, alice, "", domain.Template{Goal: "File the report", AgentID: usableAgent, Outline: []string{"Gather"}, Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, map[string]any{"name": "Reports", "kind": "cron", "spec": "0 9 * * *", "template_id": templateID})
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	id := rig.automation(raw).ID
	if _, err := rig.store.SetAutomationMode(ctx, alice, id, domain.ModeOn, steppedUp); err != nil {
		t.Fatal(err)
	}
	gate := app.AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
		return domain.PlanApprovalRisky, true, nil
	}}
	taskID, _, err := app.FireManual(ctx, rig.store, gate, alice, id, "manual:K1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A task opened from the template names it; no writer sets that on a
	// fired task, so the row is seeded with the triggers off.
	tx, err := rig.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET template_id = $2::uuid WHERE id = $1::uuid`, taskID, templateID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	task := app.Task{ID: taskID}
	if n := rig.count(`SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND task_id = $2::uuid AND outcome = 'opened'`, id, taskID); n != 1 {
		t.Fatalf("opened fires before delete = %d, want 1", n)
	}

	if status, raw := rig.do(http.MethodDelete, "/api/automations/"+id, aliceID, allNames, nil); status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("delete = %d %q, want 204 and no body", status, raw)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.automations WHERE id = $1::uuid`, id); n != 0 {
		t.Fatalf("automations after delete = %d", n)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, id); n != 0 {
		t.Fatalf("fires after delete = %d", n)
	}
	if status, raw := rig.do(http.MethodGet, "/api/tasks/"+task.ID, aliceID, allNames, nil); status != http.StatusOK {
		t.Fatalf("task after delete = %d %s, want 200", status, raw)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.templates WHERE id = $1::uuid`, templateID); n != 1 {
		t.Fatalf("template after delete = %d, want 1", n)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.template_steps WHERE template_id = $1::uuid`, templateID); n != 1 {
		t.Fatalf("template steps after delete = %d, want 1", n)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.tasks WHERE id = $1::uuid AND template_id = $2::uuid AND automation_id = $3::uuid`, task.ID, templateID, id); n != 1 {
		t.Fatal("task lost its template or automation id")
	}
	if n := rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.delete' AND target_id = $1`, id); n != 1 {
		t.Fatalf("delete audit rows = %d, want 1", n)
	}
	if status, raw := rig.do(http.MethodDelete, "/api/automations/"+id, aliceID, allNames, nil); status != http.StatusNotFound {
		t.Fatalf("second delete = %d %s, want 404", status, raw)
	}
}

// Example 6.a.
func TestAutomationsHTTPReassignCopiesTemplateAndClearsKey(t *testing.T) {
	rig := newAutomationRig(t)
	const (
		disabledID = "018f3b2c-7a10-7c4a-8e11-555555555555"
		unknownID  = "018f3b2c-7a10-7c4a-8e11-777777777777"
		k1         = "018f3b2c-7a10-7c4a-8e11-0000000000a1"
		// A manager with no automation or task name at all.
		manageOnly = "members:manage"
	)
	rig.exec(`
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at, disabled_at)
		SELECT $1::uuid, 'disabled@example.test', decode(repeat('55', 32), 'hex'), 'test', 'Disabled', id, now(), now()
		FROM identity.roles WHERE key = 'member'`, disabledID)
	hook := with(with(digestBody(), "kind", "webhook"), "spec", "inbound")
	copied := func(id string) string {
		return rig.text(`
			SELECT concat_ws('|', t.owner_user_id, t.goal, t.agent_id, t.budget,
				(SELECT string_agg(title, ',' ORDER BY seq) FROM tasks.template_steps WHERE template_id = t.id),
				(SELECT string_agg(target, ',' ORDER BY seq) FROM tasks.template_deliveries WHERE template_id = t.id))
			FROM tasks.templates AS t WHERE t.id = $1::uuid`, id)
	}
	const body = "|Summarize open items|" + usableAgent + "|2000000|Gather,Write|digest.md"

	alice := rig.create(aliceID, hook)
	path := "/api/automations/" + alice.ID
	rig.exec(`UPDATE tasks.automations SET key_hash = sha256('old-secret'::bytea) WHERE id = $1::uuid`, alice.ID)
	rig.switchOn(aliceID, alice.ID)
	status, first, raw := rig.run(aliceID, alice.ID, k1, nil)
	if status != http.StatusCreated || first.TaskID == "" {
		t.Fatalf("alice run = %d %s", status, raw)
	}

	for _, tc := range []struct {
		name, path, allow string
		body              any
		status            int
	}{
		{"no members:manage", path, allNames, map[string]any{"owner_user_id": bobID}, http.StatusForbidden},
		{"disabled person", path, manageOnly, map[string]any{"owner_user_id": disabledID}, http.StatusBadRequest},
		{"unknown person", path, manageOnly, map[string]any{"owner_user_id": unknownID}, http.StatusBadRequest},
		{"not a person id", path, manageOnly, map[string]any{"owner_user_id": "bob"}, http.StatusBadRequest},
		{"no person", path, manageOnly, map[string]any{}, http.StatusBadRequest},
		{"no body", path, manageOnly, nil, http.StatusBadRequest},
		{"missing automation", "/api/automations/" + unknownID, manageOnly, map[string]any{"owner_user_id": bobID}, http.StatusNotFound},
	} {
		if status, raw := rig.do(http.MethodPost, tc.path+"/reassign", managerID, tc.allow, tc.body); status != tc.status {
			t.Errorf("reassign with %s = %d %s, want %d", tc.name, status, raw, tc.status)
		}
	}
	if got := rig.text(`SELECT owner_user_id || '/' || mode || '/' || (key_hash = sha256('old-secret'::bytea)) FROM tasks.automations WHERE id = $1::uuid`, alice.ID); got != aliceID+"/on/true" {
		t.Fatalf("automation after refused reassigns = %s", got)
	}

	status, moved := rig.do(http.MethodPost, path+"/reassign", managerID, manageOnly, map[string]any{"owner_user_id": bobID})
	if status != http.StatusOK {
		t.Fatalf("reassign = %d %s", status, moved)
	}
	got := rig.automation(moved)
	if got.ID != alice.ID || got.OwnerUserID != bobID || got.Mode != domain.ModeOff || got.TemplateID == "" || got.TemplateID == alice.TemplateID {
		t.Fatalf("reassigned = %+v", got)
	}
	// The manager is not the new owner: metadata only.
	if got.Template != nil || strings.Contains(string(moved), "Summarize open items") || strings.Contains(string(moved), "digest.md") {
		t.Fatalf("reassign answered the template to a manager: %s", moved)
	}
	if got := copied(got.TemplateID); got != bobID+body {
		t.Fatalf("copied template = %s", got)
	}
	if got := copied(alice.TemplateID); got != aliceID+body {
		t.Fatalf("alice's template = %s", got)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.automations WHERE id = $1::uuid AND key_hash IS NULL`, alice.ID); n != 1 {
		t.Fatal("the webhook key survived the reassign")
	}
	if status, raw := rig.do(http.MethodGet, path, aliceID, allNames, nil); status != http.StatusNotFound {
		t.Fatalf("alice reads it after = %d %s, want 404", status, raw)
	}
	if status, raw := rig.do(http.MethodGet, path+"/runs", bobID, allNames, nil); status != http.StatusOK || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("bob's runs = %d %s, want []", status, raw)
	}
	// Alice's key opens a new task for Bob, not her old one.
	rig.switchOn(bobID, alice.ID)
	status, second, raw := rig.run(bobID, alice.ID, k1, nil)
	if status != http.StatusCreated || second.Reused || second.TaskID == first.TaskID {
		t.Fatalf("bob run = %d %s, want a new task beside %s", status, raw, first.TaskID)
	}
	if got := rig.text(`SELECT string_agg(owner_user_id::text, ',' ORDER BY id = $1::uuid DESC) FROM tasks.tasks WHERE id IN ($1::uuid, $2::uuid)`, first.TaskID, second.TaskID); got != aliceID+","+bobID {
		t.Fatalf("task owners = %s", got)
	}
	if n := rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.reassign' AND outcome = 'success' AND target_id = $1`, alice.ID); n != 1 {
		t.Fatalf("reassign events = %d, want 1", n)
	}

	// The same owner on owner_left: the reason and the key clear, the template and the history stay.
	same := rig.create(aliceID, hook)
	samePath := "/api/automations/" + same.ID
	rig.exec(`UPDATE tasks.automations SET key_hash = sha256('same-secret'::bytea) WHERE id = $1::uuid`, same.ID)
	rig.switchOn(aliceID, same.ID)
	if status, _, raw := rig.run(aliceID, same.ID, k1, nil); status != http.StatusCreated {
		t.Fatalf("same-owner run = %d %s", status, raw)
	}
	if err := app.OwnerLeft(context.Background(), rig.store, app.Access{UserID: managerID, Allow: manageOnly}, aliceID); err != nil {
		t.Fatal(err)
	}
	if got := rig.text(`SELECT mode || '/' || reason FROM tasks.automations WHERE id = $1::uuid`, same.ID); got != "off/owner_left" {
		t.Fatalf("after owner left = %s", got)
	}
	status, moved = rig.do(http.MethodPost, samePath+"/reassign", managerID, manageOnly, map[string]any{"owner_user_id": aliceID})
	if got := rig.automation(moved); status != http.StatusOK || got.OwnerUserID != aliceID || got.TemplateID != same.TemplateID || got.Mode != domain.ModeOff || got.Reason != "" || got.Template != nil {
		t.Fatalf("same-owner reassign = %d %s", status, moved)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.automations WHERE id = $1::uuid AND key_hash IS NULL`, same.ID); n != 1 {
		t.Fatal("the webhook key survived the same-owner reassign")
	}
	if n := rig.count(`SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND outcome = 'opened'`, same.ID); n != 1 {
		t.Fatalf("fires after same-owner reassign = %d, want 1", n)
	}

	// A manager who takes it over is its owner, and reads the copied template.
	status, moved = rig.do(http.MethodPost, samePath+"/reassign", managerID, allNames+",members:manage", map[string]any{"owner_user_id": managerID})
	if got := rig.automation(moved); status != http.StatusOK || got.OwnerUserID != managerID || got.Template == nil || got.Template.Goal != "Summarize open items" || strings.Join(got.Template.Outline, ",") != "Gather,Write" {
		t.Fatalf("reassign to the manager = %d %s", status, moved)
	}

	reassignBusy(t, rig)
	if n := rig.unrecorded(); n != 0 {
		t.Fatalf("unrecorded changes = %d, want 0", n)
	}
}

// reassignBusy moves the automation to another template while the reassign
// waits for the first one's lock.
func reassignBusy(t *testing.T, rig *automationRig) {
	ctx := context.Background()
	item, other := rig.create(aliceID, digestBody()), rig.create(aliceID, digestBody())
	tx, err := rig.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM tasks.templates WHERE id = $1::uuid FOR UPDATE`, item.TemplateID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		status, raw := rig.do(http.MethodPost, "/api/automations/"+item.ID+"/reassign", managerID, "members:manage", map[string]any{"owner_user_id": bobID})
		done <- fmt.Sprintf("%d %s", status, strings.TrimSpace(string(raw)))
	}()
	waitBlocked(t, rig.owner, pid)
	for _, stmt := range []string{`SET LOCAL session_replication_role = replica`, `UPDATE tasks.automations SET template_id = '` + other.TemplateID + `' WHERE id = '` + item.ID + `'`} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got != `409 {"error":"the automation is busy, try again"}` {
		t.Fatalf("reassign across a template change = %s, want 409", got)
	}
	if got := rig.text(`SELECT owner_user_id::text FROM tasks.automations WHERE id = $1::uuid`, item.ID); got != aliceID {
		t.Fatalf("owner after a busy reassign = %s, want alice", got)
	}
}

// historyRow is one fire as GET /runs answers it.
type historyRow struct {
	DedupKey      string  `json:"dedup_key"`
	FiredAt       string  `json:"fired_at"`
	Outcome       string  `json:"outcome"`
	Reason        string  `json:"reason"`
	TaskID        *string `json:"task_id"`
	TaskStatus    *string `json:"task_status"`
	SpentMicroUSD *int64  `json:"spent_micro_usd"`
	TaskUpdatedAt *string `json:"task_updated_at"`
}

// Examples 8.a and 10.a.
func TestAutomationsHTTPRunNowAndRunsHistory(t *testing.T) {
	rig := newAutomationRig(t)
	const key = "018f3b2c-7a10-7c4a-8e11-0000000000b1"
	fires := func(id string) int64 {
		return rig.count(`SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, id)
	}
	breaker := func(id string) string {
		return rig.text(`SELECT failures || '/' || mode FROM tasks.automations WHERE id = $1::uuid`, id)
	}

	item := rig.create(aliceID, digestBody())
	if status, _, raw := rig.run(aliceID, item.ID, key, nil); status != http.StatusConflict || fires(item.ID) != 0 {
		t.Fatalf("run while off = %d %s with %d fires, want 409 and 0", status, raw, fires(item.ID))
	}
	rig.switchOn(aliceID, item.ID)
	if status, _, raw := rig.run(aliceID, item.ID, "monday", nil); status != http.StatusBadRequest {
		t.Fatalf("run with a bad key = %d %s, want 400", status, raw)
	}
	for _, body := range []string{"{", `{"values":["EMEA"]}`} {
		if status, _, raw := rig.run(aliceID, item.ID, key, body); status != http.StatusBadRequest {
			t.Fatalf("run with body %s = %d %s, want 400", body, status, raw)
		}
	}
	rig.workerDown.Store(true)
	if status, _, raw := rig.run(aliceID, item.ID, key, nil); status != http.StatusServiceUnavailable || breaker(item.ID) != "0/on" {
		t.Fatalf("run with no task worker = %d %s, want 503", status, raw)
	}
	rig.workerDown.Store(false)

	status, opened, raw := rig.run(aliceID, item.ID, key, nil)
	if status != http.StatusCreated || strings.TrimSpace(raw) != `{"task_id":"`+opened.TaskID+`","reused":false}` {
		t.Fatalf("run = %d %s, want 201", status, raw)
	}
	if got := rig.text(`SELECT concat_ws('|', owner_user_id, goal, automation_id, runner_owned) FROM tasks.tasks WHERE id = $1::uuid`, opened.TaskID); got != aliceID+"|Summarize open items|"+item.ID+"|t" {
		t.Fatalf("opened task = %s", got)
	}
	if got := rig.text(`SELECT dedup_key FROM tasks.automation_fires WHERE automation_id = $1::uuid`, item.ID); got != "manual:"+key {
		t.Fatalf("dedup key = %s", got)
	}
	// The same uuid in another spelling is the same key.
	for _, again := range []string{key, strings.ToUpper(key)} {
		status, _, raw := rig.run(aliceID, item.ID, again, nil)
		if status != http.StatusOK || strings.TrimSpace(raw) != `{"task_id":"`+opened.TaskID+`","reused":true}` {
			t.Fatalf("replay with %s = %d %s, want 200", again, status, raw)
		}
	}
	// Without a key every run is new.
	status, unkeyed, raw := rig.run(aliceID, item.ID, "", "{}")
	if status != http.StatusCreated || unkeyed.TaskID == opened.TaskID || fires(item.ID) != 2 {
		t.Fatalf("run without a key = %d %s with %d fires", status, raw, fires(item.ID))
	}
	if n := rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.run' AND outcome = 'success' AND target_id = $1`, item.ID); n != 2 {
		t.Fatalf("run events = %d, want 2", n)
	}

	// Bad slot values are the caller's mistake: no fire, no failure, still on.
	slots := rig.create(aliceID, with(digestBody(), "goal", "Report for {{region}}"))
	rig.switchOn(aliceID, slots.ID)
	for _, body := range []any{nil, map[string]any{"values": map[string]string{"region": ""}}, map[string]any{"values": map[string]string{"other": "EMEA"}}} {
		if status, _, raw := rig.run(aliceID, slots.ID, "", body); status != http.StatusBadRequest {
			t.Fatalf("run with %v = %d %s, want 400", body, status, raw)
		}
	}
	if got := breaker(slots.ID); got != "0/on" || fires(slots.ID) != 0 {
		t.Fatalf("after bad slots = %s with %d fires, want 0/on and 0", got, fires(slots.ID))
	}
	status, filled, raw := rig.run(aliceID, slots.ID, "", map[string]any{"values": map[string]string{"region": "EMEA"}})
	if status != http.StatusCreated {
		t.Fatalf("run with a region = %d %s", status, raw)
	}
	if got := rig.text(`SELECT goal FROM tasks.tasks WHERE id = $1::uuid`, filled.TaskID); got != "Report for EMEA" {
		t.Fatalf("filled goal = %s", got)
	}

	// The hundred-and-first run in a day is refused and kept.
	rig.exec(`
		INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome)
		SELECT $1::uuid, 'seeded:' || n, $2::uuid, 'opened' FROM generate_series(1, 99) AS n`, slots.ID, filled.TaskID)
	if status, _, raw := rig.run(aliceID, slots.ID, key, map[string]any{"values": map[string]string{"region": "APAC"}}); status != http.StatusTooManyRequests {
		t.Fatalf("run past the daily limit = %d %s, want 429", status, raw)
	}
	if got := rig.text(`SELECT outcome || '/' || reason FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = $2`, slots.ID, "manual:"+key); got != "refused/daily_limit" {
		t.Fatalf("refused fire = %s", got)
	}

	runsHistory(t, rig)
	schedulesAndCopies(t, rig)
	if n := rig.unrecorded(); n != 0 {
		t.Fatalf("unrecorded changes = %d, want 0", n)
	}
}

// runsHistory is Example 10.a for GET /runs.
func runsHistory(t *testing.T, rig *automationRig) {
	item := rig.create(aliceID, digestBody())
	path := "/api/automations/" + item.ID + "/runs"
	if status, raw := rig.do(http.MethodGet, path, aliceID, allNames, nil); status != http.StatusOK || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("runs before any = %d %s, want []", status, raw)
	}
	rig.switchOn(aliceID, item.ID)
	status, opened, raw := rig.run(aliceID, item.ID, "", nil)
	if status != http.StatusCreated {
		t.Fatalf("run = %d %s", status, raw)
	}
	// b and c share one instant, so the key breaks the tie.
	rig.exec(`UPDATE tasks.automation_fires SET dedup_key = 'a', fired_at = '2026-01-05T09:00:00Z' WHERE automation_id = $1::uuid`, item.ID)
	rig.exec(`
		INSERT INTO tasks.automation_fires (automation_id, dedup_key, fired_at, outcome, reason) VALUES
			($1::uuid, 'c', '2026-01-05T10:00:00Z', 'refused', 'daily_limit'),
			($1::uuid, 'b', '2026-01-05T10:00:00Z', 'skipped', 'previous_open'),
			($1::uuid, 'd', '2026-01-05T11:00:00Z', 'pending', 'scheduled')`, item.ID)
	read := func(query string) []historyRow {
		t.Helper()
		status, raw := rig.do(http.MethodGet, path+query, aliceID, allNames, nil)
		var rows []historyRow
		if status != http.StatusOK || json.Unmarshal(raw, &rows) != nil {
			t.Fatalf("runs%s = %d %s", query, status, raw)
		}
		return rows
	}
	rows := read("")
	want := []string{"d 2026-01-05T11:00:00Z pending scheduled", "b 2026-01-05T10:00:00Z skipped previous_open", "c 2026-01-05T10:00:00Z refused daily_limit", "a 2026-01-05T09:00:00Z opened "}
	if len(rows) != len(want) {
		t.Fatalf("runs = %+v, want %d rows", rows, len(want))
	}
	for i, row := range rows {
		if got := row.DedupKey + " " + row.FiredAt + " " + row.Outcome + " " + row.Reason; got != want[i] {
			t.Errorf("run %d = %q, want %q", i, got, want[i])
		}
		if i < 3 && (row.TaskID != nil || row.TaskStatus != nil || row.SpentMicroUSD != nil || row.TaskUpdatedAt != nil) {
			t.Errorf("run %s has task fields: %+v", row.DedupKey, row)
		}
	}
	last := rows[3]
	if last.TaskID == nil || *last.TaskID != opened.TaskID || last.TaskStatus == nil || *last.TaskStatus != string(domain.Planning) || last.SpentMicroUSD == nil || *last.SpentMicroUSD != 0 || last.TaskUpdatedAt == nil {
		t.Fatalf("opened run = %+v, want the task %s", last, opened.TaskID)
	}
	if _, err := time.Parse(time.RFC3339, *last.TaskUpdatedAt); err != nil {
		t.Fatal(err)
	}
	if rows := read("?limit=2"); len(rows) != 2 || rows[0].DedupKey != "d" || rows[1].DedupKey != "b" {
		t.Fatalf("two runs = %+v, want d and b", rows)
	}
	if rows := read("?limit=100"); len(rows) != 4 {
		t.Fatalf("a hundred runs = %d rows, want 4", len(rows))
	}
	for _, limit := range []string{"0", "101", "-1", "many"} {
		if status, raw := rig.do(http.MethodGet, path+"?limit="+limit, aliceID, allNames, nil); status != http.StatusBadRequest {
			t.Errorf("runs limit %s = %d %s, want 400", limit, status, raw)
		}
	}
	// The default is fifty.
	rig.exec(`
		INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason)
		SELECT $1::uuid, 'extra:' || n, 'skipped', 'missed' FROM generate_series(1, 60) AS n`, item.ID)
	if rows := read(""); len(rows) != 50 {
		t.Fatalf("default runs = %d, want 50", len(rows))
	}
}

// schedulesAndCopies is Example 10.a for the schedule wording and POST /duplicate.
func schedulesAndCopies(t *testing.T, rig *automationRig) {
	once := rig.create(aliceID, with(with(digestBody(), "kind", "once"), "spec", "2026-01-05T09:00"))
	if once.ScheduleWords != "Once on 2026-01-05 at 09:00 UTC" || once.NextRuns == nil || len(once.NextRuns) != 0 {
		t.Fatalf("exhausted once = %q %v, want its words and []", once.ScheduleWords, once.NextRuns)
	}
	hook := rig.create(aliceID, with(with(digestBody(), "kind", "webhook"), "spec", "inbound"))
	if hook.ScheduleWords != "" || hook.NextRuns == nil || len(hook.NextRuns) != 0 {
		t.Fatalf("webhook = %q %v, want no words and []", hook.ScheduleWords, hook.NextRuns)
	}

	// The source tripped its breaker and holds a key; the copy takes neither.
	rig.seed(`UPDATE tasks.automations SET key_hash = sha256('hook-secret'::bytea), failures = 3, reason = 'breaker', notify = 'report' WHERE id = $1::uuid RETURNING id::text`, hook.ID)
	status, raw := rig.do(http.MethodPost, "/api/automations/"+hook.ID+"/duplicate", aliceID, allNames, nil)
	if status != http.StatusCreated {
		t.Fatalf("duplicate = %d %s", status, raw)
	}
	got := rig.automation(raw)
	if got.ID == hook.ID || got.TemplateID == hook.TemplateID || got.OwnerUserID != aliceID || got.Mode != domain.ModeOff || got.Reason != "" || got.Failures != 0 ||
		got.Name != hook.Name || got.Kind != hook.Kind || got.Spec != hook.Spec || got.TimeZone != hook.TimeZone || got.Notify != domain.NotifyReport {
		t.Fatalf("copy = %+v", got)
	}
	if got.Template == nil || got.Template.Goal != "Summarize open items" || got.Template.AgentID != usableAgent || got.Template.Budget != 2000000 ||
		strings.Join(got.Template.Outline, ",") != "Gather,Write" || strings.Join(got.Template.Deliveries, ",") != "digest.md" {
		t.Fatalf("copied template = %+v", got.Template)
	}
	if n := rig.count(`SELECT count(*) FROM tasks.automations WHERE id = $1::uuid AND key_hash IS NULL`, got.ID); n != 1 {
		t.Fatal("the copy holds the webhook key")
	}
	if n := rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.create' AND outcome = 'success' AND target_id = $1`, got.ID); n != 1 {
		t.Fatalf("copy events = %d, want 1", n)
	}
}

func waitBlocked(t *testing.T, pool *pgxpool.Pool, pid int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		blocked, err := pgtest.BlockedBy(ctx, pool, pid)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("the race did not block")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// blockOn holds the row lock query takes, sends send, runs change once send
// waits on that lock, and returns send's answer.
func blockOn(t *testing.T, rig *automationRig, query, id string, send func() string, change func()) string {
	t.Helper()
	ctx := context.Background()
	tx, err := rig.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int32
	if err := tx.QueryRow(ctx, query, id).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- send() }()
	waitBlocked(t, rig.owner, pid)
	change()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// A sign-in that expires while the request waits for its lock is stale.
func TestAutomationsHTTPStepUpExpiresDuringLockWait(t *testing.T) {
	rig := newAutomationRig(t)
	item := rig.create(aliceID, digestBody())
	path := "/api/automations/" + item.ID
	send := func(method, path string, body any) func() string {
		return func() string {
			status, raw := rig.do(method, path, aliceID, allNames, body)
			return fmt.Sprintf("%d %s", status, strings.TrimSpace(string(raw)))
		}
	}
	expire := func() { rig.stepUp.Store(false) }
	const refused = `403 {"error":"sign in again"}`

	rig.stepUp.Store(true)
	got := blockOn(t, rig, `SELECT pg_backend_pid() FROM tasks.automations WHERE id = $1::uuid FOR UPDATE`, item.ID, send(http.MethodPost, path+"/mode", map[string]any{"mode": "on"}), expire)
	if mode := rig.text(`SELECT mode FROM tasks.automations WHERE id = $1::uuid`, item.ID); got != refused || mode != domain.ModeOff {
		t.Errorf("switch on with a sign-in that expired in the wait = %s mode %s, want %s and off", got, mode, refused)
	}

	rig.switchOn(aliceID, item.ID)
	rig.stepUp.Store(true)
	got = blockOn(t, rig, `SELECT pg_backend_pid() FROM tasks.templates WHERE id = $1::uuid FOR UPDATE`, item.TemplateID, send(http.MethodPatch, path, map[string]any{"budget": 3000000}), expire)
	if budget := rig.count(`SELECT budget FROM tasks.templates WHERE id = $1::uuid`, item.TemplateID); got != refused || budget != 2000000 {
		t.Errorf("raise with a sign-in that expired in the wait = %s budget %d, want %s and 2000000", got, budget, refused)
	}
}

// Whitespace around the saved spec is no new schedule: the pending claim and
// the armed time stay, and nothing is recorded.
func TestAutomationsHTTPEquivalentSpecKeepsTheClaim(t *testing.T) {
	rig := newAutomationRig(t)
	item := rig.create(aliceID, digestBody())
	rig.switchOn(aliceID, item.ID)
	rig.exec(`INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, 'cron:2026-01-05T09:00:00Z', 'pending', 'scheduled')`, item.ID)
	rig.exec(`UPDATE tasks.automations SET scheduled_pending = true WHERE id = $1::uuid`, item.ID)
	state := func() string {
		return rig.text(`
			SELECT concat_ws('|', a.spec, a.mode, a.armed_at, a.scheduled_pending, f.outcome, f.reason)
			FROM tasks.automations AS a JOIN tasks.automation_fires AS f ON f.automation_id = a.id WHERE a.id = $1::uuid`, item.ID)
	}
	before := state()
	status, raw := rig.do(http.MethodPatch, "/api/automations/"+item.ID, aliceID, allNames, map[string]any{"spec": "  0 9 * * 1-5\n"})
	if status != http.StatusOK || rig.automation(raw).Spec != "0 9 * * 1-5" {
		t.Fatalf("equivalent spec = %d %s, want 200 and 0 9 * * 1-5", status, raw)
	}
	if after := state(); after != before {
		t.Errorf("after an equivalent spec = %s, want %s", after, before)
	}
	if n := rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.update' AND target_id = $1`, item.ID); n != 0 {
		t.Errorf("update events = %d, want 0", n)
	}
	if n := rig.unrecorded(); n != 0 {
		t.Errorf("unrecorded changes = %d, want 0", n)
	}
}

// Every spelling uuid.Parse takes names the same row on every automation input.
func TestAutomationsHTTPAcceptsEverySpellingOfAnID(t *testing.T) {
	rig := newAutomationRig(t)
	task := rig.seed(`
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, budget, allow)
		VALUES ($1::uuid, 'private', 'File the report', 'Done', 0, 'task:create,task:view,task:edit')
		RETURNING id::text`, aliceID)
	for _, spelling := range []struct {
		name string
		of   func(string) string
	}{
		{"urn", func(id string) string { return "urn:uuid:" + id }},
		{"uppercase", strings.ToUpper},
	} {
		t.Run(spelling.name, func(t *testing.T) {
			as := spelling.of
			want := func(name string, status, wanted int, raw []byte) {
				t.Helper()
				if status != wanted {
					t.Errorf("%s = %d %s, want %d", name, status, raw, wanted)
				}
			}
			status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, with(digestBody(), "agent_id", as(usableAgent)))
			want("create with the agent", status, http.StatusCreated, raw)
			item := rig.create(aliceID, digestBody())
			status, raw = rig.do(http.MethodPost, "/api/automations", aliceID, allNames, map[string]any{"name": "Shared", "kind": "cron", "spec": "0 10 * * *", "template_id": as(item.TemplateID)})
			want("create with the template", status, http.StatusCreated, raw)

			path := "/api/automations/" + as(item.ID)
			status, raw = rig.do(http.MethodGet, path, aliceID, allNames, nil)
			want("read", status, http.StatusOK, raw)
			status, raw = rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"name": "Renamed"})
			want("edit", status, http.StatusOK, raw)
			// The saved agent in another spelling changes nothing.
			status, raw = rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"agent_id": as(usableAgent)})
			want("edit the agent", status, http.StatusOK, raw)
			if n := rig.count(`SELECT count(*) FROM audit.pending WHERE action = 'automation.update' AND target_id = $1`, item.ID); n != 1 {
				t.Errorf("update events = %d, want 1 for the name", n)
			}
			rig.stepUp.Store(true)
			status, raw = rig.do(http.MethodPost, path+"/mode", aliceID, allNames, map[string]any{"mode": "on"})
			rig.stepUp.Store(false)
			want("switch on", status, http.StatusOK, raw)
			status, raw = rig.do(http.MethodPost, path+"/run", aliceID, allNames, nil)
			want("run", status, http.StatusCreated, raw)
			status, raw = rig.do(http.MethodGet, path+"/runs", aliceID, allNames, nil)
			want("runs", status, http.StatusOK, raw)
			status, raw = rig.do(http.MethodPost, path+"/duplicate", aliceID, allNames, nil)
			want("duplicate", status, http.StatusCreated, raw)
			status, raw = rig.do(http.MethodPost, path+"/reassign", managerID, "members:manage", map[string]any{"owner_user_id": as(bobID)})
			want("reassign", status, http.StatusOK, raw)
			status, raw = rig.do(http.MethodDelete, path, bobID, allNames, nil)
			want("delete", status, http.StatusNoContent, raw)
			status, raw = rig.do(http.MethodPost, "/api/tasks/"+as(task)+"/automate", aliceID, allNames, nil)
			want("draft", status, http.StatusOK, raw)
		})
	}
}

// Postgres text holds no NUL, so it is refused as input before any write.
func TestAutomationsHTTPRefusesNUL(t *testing.T) {
	rig := newAutomationRig(t)
	item := rig.create(aliceID, with(digestBody(), "goal", "Report for {{region}}"))
	rig.switchOn(aliceID, item.ID)
	rows := rig.rows(aliceID)
	for field, value := range map[string]any{"goal": "Sum\x00marize", "outline": []string{"Gather\x00"}, "deliveries": []string{"dig\x00est.md"}} {
		if status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, with(digestBody(), field, value)); status != http.StatusBadRequest {
			t.Errorf("create with a NUL in %s = %d %s, want 400", field, status, raw)
		}
		if status, raw := rig.do(http.MethodPatch, "/api/automations/"+item.ID, aliceID, allNames, map[string]any{field: value}); status != http.StatusBadRequest {
			t.Errorf("edit with a NUL in %s = %d %s, want 400", field, status, raw)
		}
	}
	if got := rig.rows(aliceID); got != rows {
		t.Errorf("rows after refused NULs = %s, want %s", got, rows)
	}
	for range domain.BreakerLimit {
		if status, _, raw := rig.run(aliceID, item.ID, "", map[string]any{"values": map[string]string{"region": "EM\x00EA"}}); status != http.StatusBadRequest {
			t.Errorf("run with a NUL = %d %s, want 400", status, raw)
		}
	}
	if got := rig.text(`SELECT concat_ws('/', failures, mode, (SELECT count(*) FROM tasks.automation_fires WHERE automation_id = a.id)) FROM tasks.automations AS a WHERE id = $1::uuid`, item.ID); got != "0/on/0" {
		t.Errorf("after refused runs = %s, want 0/on/0", got)
	}
}

// An edit that commits between the duplicate's reads never splits the copy
// between the old template and the new lists.
func TestAutomationsHTTPDuplicateReadsOneSnapshot(t *testing.T) {
	rig := newAutomationRig(t)
	ctx := context.Background()
	item := rig.create(aliceID, digestBody())
	tx, err := rig.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The duplicate reads the template, then waits here for the steps.
	if _, err := tx.Exec(ctx, `LOCK TABLE tasks.template_steps IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		status int
		raw    []byte
	}
	done := make(chan answer, 1)
	go func() {
		status, raw := rig.do(http.MethodPost, "/api/automations/"+item.ID+"/duplicate", aliceID, allNames, nil)
		done <- answer{status, raw}
	}()
	waitBlocked(t, rig.owner, pid)
	for _, stmt := range []string{
		`UPDATE tasks.templates SET goal = 'New goal', budget = 1000000 WHERE id = $1::uuid`,
		`UPDATE tasks.template_steps SET title = 'New ' || title WHERE template_id = $1::uuid`,
		`UPDATE tasks.template_deliveries SET target = 'new.md' WHERE template_id = $1::uuid`,
	} {
		if _, err := tx.Exec(ctx, stmt, item.TemplateID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.status != http.StatusCreated {
		t.Fatalf("duplicate = %d %s", got.status, got.raw)
	}
	copied := rig.automation(got.raw).Template
	if text := fmt.Sprintf("%s|%d|%s|%s", copied.Goal, copied.Budget, strings.Join(copied.Outline, ","), strings.Join(copied.Deliveries, ",")); text != "Summarize open items|2000000|Gather,Write|digest.md" {
		t.Fatalf("copy = %s, want Summarize open items|2000000|Gather,Write|digest.md", text)
	}
}
