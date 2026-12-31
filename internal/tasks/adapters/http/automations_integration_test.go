//go:build integration

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
}

// newAutomationRig serves the real task handler on a fresh database. The test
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
		StepUp: func(*http.Request) bool { return rig.stepUp.Load() },
	}
	mux := http.NewServeMux()
	handler.Mount(mux, nil)
	rig.handler = mux
	return rig
}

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

// Examples 1.a, 1.b and 1.c.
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

// Example 4.b for the list, create, read, edit and delete routes.
func TestAutomationsHTTPAccessRoles(t *testing.T) {
	rig := newAutomationRig(t)
	status, raw := rig.do(http.MethodPost, "/api/automations", aliceID, allNames, digestBody())
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	id := rig.automation(raw).ID
	path := "/api/automations/" + id
	rename := map[string]any{"name": "Renamed"}

	for _, tc := range []struct {
		method, path string
		body         any
		needs        []string
	}{
		{http.MethodPost, "/api/automations", digestBody(), []string{"task:create", "task:view", "automation:create", "automation:view"}},
		{http.MethodGet, path, nil, []string{"task:view", "automation:view"}},
		{http.MethodPatch, path, rename, []string{"task:view", "task:edit", "automation:view", "automation:edit"}},
		{http.MethodDelete, path, nil, []string{"task:view", "task:delete", "automation:view", "automation:delete"}},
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
	} {
		if status, raw := rig.do(tc.method, tc.path, aliceID, viewer, tc.body); status != http.StatusForbidden {
			t.Errorf("viewer %s %s = %d %s, want 403", tc.method, tc.path, status, raw)
		}
	}

	// Another member and a manager get 404 on single-item routes.
	manager := allNames + ",members:manage"
	for _, who := range []struct{ user, allow string }{{bobID, allNames}, {managerID, manager}} {
		for _, tc := range []struct {
			method string
			body   any
		}{{http.MethodGet, nil}, {http.MethodPatch, rename}, {http.MethodDelete, nil}} {
			if status, raw := rig.do(tc.method, path, who.user, who.allow, tc.body); status != http.StatusNotFound {
				t.Errorf("%s by %s = %d %s, want 404", tc.method, who.user, status, raw)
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

// Example 5.b, and the omitted-field rule of PATCH.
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
	if _, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOn, true); err != nil {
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
	if _, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOff, false); err != nil {
		t.Fatal(err)
	}
	if status, raw := rig.do(http.MethodPatch, path, aliceID, allNames, map[string]any{"budget": 4000000}); status != http.StatusOK || budget() != 4000000 {
		t.Fatalf("raise while all off = %d %s budget %d", status, raw, budget())
	}

	// A raise racing a switch-on never commits a raised budget on an on automation without a step-up.
	pgtest.BothOrders(t, map[string]func(*testing.T){
		"child-first": func(t *testing.T) { raceRaiseSwitchOn(t, rig, first, second, true) },
		"end-first":   func(t *testing.T) { raceRaiseSwitchOn(t, rig, first, second, false) },
	})
}

func raceRaiseSwitchOn(t *testing.T, rig *automationRig, first, second automationBody, switchFirst bool) {
	ctx := context.Background()
	alice := app.Access{UserID: aliceID, Allow: allNames}
	if _, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOff, false); err != nil {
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
			_, err := rig.store.SetAutomationMode(ctx, alice, second.ID, domain.ModeOn, true)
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
	if _, err := rig.store.SetAutomationMode(ctx, alice, id, domain.ModeOn, true); err != nil {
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
