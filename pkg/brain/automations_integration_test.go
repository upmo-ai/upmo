//go:build integration

package brain

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

const automationRunKey = "018f3b2c-7a10-7c4a-8e11-0000000000c1"

type automationWire struct {
	ID          string   `json:"id"`
	OwnerUserID string   `json:"owner_user_id"`
	TemplateID  string   `json:"template_id"`
	Name        string   `json:"name"`
	Mode        string   `json:"mode"`
	NextRuns    []string `json:"next_runs"`
	Template    *struct {
		Goal   string `json:"goal"`
		Budget int64  `json:"budget"`
	} `json:"template"`
}

// signIn starts a real session for a person and returns its cookie.
func (e *startTaskEnv) signIn(t *testing.T, userID string) *http.Cookie {
	t.Helper()
	uid, err := identity.ParseUserID(userID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(e.owner, identity.IdleTimeout, identity.MaxAge).Start(e.ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
}

// as sends one request with a cookie, or none, and any extra headers.
func (e *startTaskEnv) as(cookie *http.Cookie, method, path, body string, headers ...string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.brain.Handler().ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func decodeAutomationWire[T any](t *testing.T, raw string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return out
}

// sharedAgent adds an agent everyone may use.
func (e *startTaskEnv) sharedAgent(t *testing.T) string {
	t.Helper()
	agent, err := agents.CreateAgent(e.ctx, agents.NewStore(e.brain.deps.App), nil, agents.Access{UserID: startTaskAuthor, Allow: "agent:create,agent:view,agent:edit,settings:manage"}, agents.AgentFields{
		Name: "Everyone helper", Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityEveryone,
	})
	if err != nil {
		t.Fatal(err)
	}
	return agent.ID
}

func automationWireBody(agentID string) string {
	return `{"name":"Morning digest","kind":"cron","spec":"0 9 * * 1-5","goal":"Summarize open items","agent_id":"` + agentID + `","outline":["Gather","Write"],"deliveries":["digest.md"],"budget":2000000}`
}

// Example 4.a: brain.New, real session cookies and the allow list the real
// roles resolve to.
func TestAutomationsThroughBrainHandler(t *testing.T) {
	e := newStartTaskEnv(t, "Unused")
	agent := e.sharedAgent(t)
	miaID, noaID := e.person(t, "Mia", "member"), e.person(t, "Noa", "member")
	mia, noa := e.signIn(t, miaID), e.signIn(t, noaID)
	viewer, manager := e.signIn(t, e.person(t, "Vera", "viewer")), e.signIn(t, e.person(t, "Max", "admin"))
	want := func(label string, cookie *http.Cookie, method, path, body string, status int, headers ...string) string {
		t.Helper()
		code, raw := e.as(cookie, method, path, body, headers...)
		if code != status {
			t.Fatalf("%s = %d %s, want %d", label, code, raw, status)
		}
		return raw
	}

	// The member's whole lifecycle.
	made := decodeAutomationWire[automationWire](t, want("create", mia, http.MethodPost, "/api/automations", automationWireBody(agent), http.StatusCreated))
	if made.OwnerUserID != miaID || made.Mode != "off" || len(made.NextRuns) != 3 || made.Template == nil || made.Template.Goal != "Summarize open items" {
		t.Fatalf("created = %+v", made)
	}
	path := "/api/automations/" + made.ID
	if got := decodeAutomationWire[[]automationWire](t, want("list", mia, http.MethodGet, "/api/automations", "", http.StatusOK)); len(got) != 1 || got[0].ID != made.ID || got[0].Template == nil {
		t.Fatalf("member list = %+v", got)
	}
	if got := decodeAutomationWire[automationWire](t, want("read", mia, http.MethodGet, path, "", http.StatusOK)); got.ID != made.ID {
		t.Fatalf("read = %+v", got)
	}
	if got := decodeAutomationWire[automationWire](t, want("edit", mia, http.MethodPatch, path, `{"name":"Evening digest"}`, http.StatusOK)); got.Name != "Evening digest" || got.Template.Budget != 2000000 {
		t.Fatalf("edited = %+v", got)
	}
	if got := decodeAutomationWire[automationWire](t, want("switch on", mia, http.MethodPost, path+"/mode", `{"mode":"on"}`, http.StatusOK)); got.Mode != "on" {
		t.Fatalf("switched on = %+v", got)
	}
	type runWire struct {
		TaskID string `json:"task_id"`
		Reused bool   `json:"reused"`
	}
	run := decodeAutomationWire[runWire](t, want("run", mia, http.MethodPost, path+"/run", "", http.StatusCreated, "Idempotency-Key", automationRunKey))
	if run.TaskID == "" || run.Reused {
		t.Fatalf("run = %+v", run)
	}
	if got := e.text(t, `SELECT owner_user_id::text || '|' || goal FROM tasks.tasks WHERE id = $1::uuid`, run.TaskID); got != miaID+"|Summarize open items" {
		t.Fatalf("task = %s", got)
	}
	runs := decodeAutomationWire[[]map[string]any](t, want("runs", mia, http.MethodGet, path+"/runs", "", http.StatusOK))
	if len(runs) != 1 || runs[0]["outcome"] != "opened" || runs[0]["task_id"] != run.TaskID || runs[0]["dedup_key"] != "manual:"+automationRunKey {
		t.Fatalf("runs = %v", runs)
	}
	twin := decodeAutomationWire[automationWire](t, want("duplicate", mia, http.MethodPost, path+"/duplicate", "", http.StatusCreated))
	if twin.ID == made.ID || twin.TemplateID == made.TemplateID || twin.Mode != "off" || twin.Name != "Evening digest" {
		t.Fatalf("copy = %+v", twin)
	}
	if got := want("delete", mia, http.MethodDelete, "/api/automations/"+twin.ID, "", http.StatusNoContent); got != "" {
		t.Fatalf("delete body = %s", got)
	}
	want("read after delete", mia, http.MethodGet, "/api/automations/"+twin.ID, "", http.StatusNotFound)

	toNoa := `{"owner_user_id":"` + noaID + `"}`
	items := []struct{ method, path, body string }{
		{http.MethodPatch, path, `{"name":"Taken"}`},
		{http.MethodDelete, path, ""},
		{http.MethodPost, path + "/mode", `{"mode":"off"}`},
		{http.MethodPost, path + "/run", ""},
		{http.MethodPost, path + "/duplicate", ""},
	}
	// A viewer writes nothing.
	want("viewer create", viewer, http.MethodPost, "/api/automations", automationWireBody(agent), http.StatusForbidden)
	want("viewer reassign", viewer, http.MethodPost, path+"/reassign", toNoa, http.StatusForbidden)
	for _, item := range items {
		want("viewer "+item.method+" "+item.path, viewer, item.method, item.path, item.body, http.StatusForbidden)
	}
	if got := want("viewer list", viewer, http.MethodGet, "/api/automations", "", http.StatusOK); got != "[]" {
		t.Fatalf("viewer list = %s, want []", got)
	}
	// A member cannot reassign, not even their own.
	want("member reassign", mia, http.MethodPost, path+"/reassign", toNoa, http.StatusForbidden)

	// A manager lists it as metadata only and gets 404 on the owner's routes.
	listed := want("manager list", manager, http.MethodGet, "/api/automations", "", http.StatusOK)
	if got := decodeAutomationWire[[]automationWire](t, listed); len(got) != 1 || got[0].ID != made.ID || got[0].OwnerUserID != miaID || got[0].Template != nil || strings.Contains(listed, "Summarize open items") {
		t.Fatalf("manager list = %s", listed)
	}
	want("manager read", manager, http.MethodGet, path, "", http.StatusNotFound)
	want("manager runs", manager, http.MethodGet, path+"/runs", "", http.StatusNotFound)
	for _, item := range items {
		want("manager "+item.method+" "+item.path, manager, item.method, item.path, item.body, http.StatusNotFound)
	}
	moved := want("manager reassign", manager, http.MethodPost, path+"/reassign", toNoa, http.StatusOK)
	if got := decodeAutomationWire[automationWire](t, moved); got.OwnerUserID != noaID || got.Mode != "off" || got.TemplateID == made.TemplateID || got.Template != nil || strings.Contains(moved, "Summarize open items") {
		t.Fatalf("reassigned = %s", moved)
	}
	want("old owner read", mia, http.MethodGet, path, "", http.StatusNotFound)
	if got := decodeAutomationWire[automationWire](t, want("new owner read", noa, http.MethodGet, path, "", http.StatusOK)); got.Template == nil || got.Template.Goal != "Summarize open items" {
		t.Fatalf("new owner read = %+v", got)
	}
	if got := want("new owner runs", noa, http.MethodGet, path+"/runs", "", http.StatusOK); got != "[]" {
		t.Fatalf("new owner runs = %s, want []", got)
	}

	// The draft reads a task through the task shares, not only the owner's row.
	done := seedDone(t, e, miaID, "Shared result")
	want("unshared draft", noa, http.MethodPost, "/api/tasks/"+done+"/automate", "", http.StatusNotFound)
	if _, err := e.owner.Exec(e.ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('task', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, done, noaID, miaID); err != nil {
		t.Fatal(err)
	}
	if got := want("shared draft", noa, http.MethodPost, "/api/tasks/"+done+"/automate", "", http.StatusOK); got != `{"name":"Shared result","goal":"Shared result","agent_id":null,"budget":2000000,"outline":[],"deliveries":[],"time_zone":"UTC"}` {
		t.Fatalf("shared draft = %s", got)
	}

	// Only a signed-in person: a token alone is no session, and one beside a session is refused.
	const bearer = "Bearer upmo_x"
	want("bearer only", nil, http.MethodGet, "/api/automations", "", http.StatusUnauthorized, "Authorization", bearer)
	if got := want("session and bearer", noa, http.MethodGet, "/api/automations", "", http.StatusForbidden, "Authorization", bearer); got != `{"error":"needs a signed-in person"}` {
		t.Fatalf("session and bearer = %s", got)
	}
}

// seedDone adds a private Done task with the triggers off.
func seedDone(t *testing.T, e *startTaskEnv, ownerID, goal string) string {
	t.Helper()
	tx, err := e.owner.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if _, err := tx.Exec(e.ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := tx.QueryRow(e.ctx, `
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow)
		VALUES ($1::uuid, 'private', $2, 'Done', 'task:create,task:view,task:edit')
		RETURNING id::text`, ownerID, goal).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

// Example 11.a: the sealed events of every automation route.
func TestAutomationsAuditEvents(t *testing.T) {
	e := newStartTaskEnv(t, "Unused")
	agent := e.sharedAgent(t)
	miaID, noaID, maxID := e.person(t, "Mia", "member"), e.person(t, "Noa", "member"), e.person(t, "Max", "admin")
	// Lia holds every name but automation:create.
	liaID := e.person(t, "Lia", e.role(t, "No new automations", "automation:create"))
	mia, noa, manager, lia := e.signIn(t, miaID), e.signIn(t, noaID), e.signIn(t, maxID), e.signIn(t, liaID)

	// sealed returns the events the requests since its last call left. The task
	// runner writes beside them with no request id, and those are left out.
	var read int64
	sealed := func() []string {
		t.Helper()
		if _, err := audit.SealOnce(e.ctx, e.owner, io.Discard); err != nil {
			t.Fatal(err)
		}
		rows, err := e.owner.Query(e.ctx, `
			SELECT position, concat_ws('|', action, outcome, reason, actor_type, actor_id, credential_type, target_type, target_id,
			       (SELECT COALESCE(string_agg(field, ',' ORDER BY at), '') FROM jsonb_array_elements_text(changes->'fields') WITH ORDINALITY AS f(field, at)),
			       changes->'values')
			FROM audit.events WHERE position > $1 AND request_id IS NOT NULL ORDER BY position`, read)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var line string
			if err := rows.Scan(&read, &line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	step := func(label string, cookie *http.Cookie, method, path, body string, status int, headers []string, want func(raw string) []string) string {
		t.Helper()
		code, raw := e.as(cookie, method, path, body, headers...)
		if code != status {
			t.Fatalf("%s = %d %s, want %d", label, code, raw, status)
		}
		expected := []string{}
		if want != nil {
			expected = want(raw)
		}
		if got := sealed(); !slices.Equal(got, expected) {
			t.Fatalf("%s sealed\n%s\nwant\n%s", label, strings.Join(got, "\n"), strings.Join(expected, "\n"))
		}
		return raw
	}
	// event is one success of a person with a session.
	event := func(action, actor, targetType, target, changes string) string {
		return action + "|success||user|" + actor + "|session|" + targetType + "|" + target + "|" + changes
	}
	sealed()

	var made automationWire
	step("create", mia, http.MethodPost, "/api/automations", automationWireBody(agent), http.StatusCreated, nil, func(raw string) []string {
		made = decodeAutomationWire[automationWire](t, raw)
		return []string{event("automation.create", miaID, "automation", made.ID,
			`kind,mode,name,notify,spec,template_id,time_zone|{"kind": {"to": "cron", "from": null}, "mode": {"to": "off", "from": null}, "notify": {"to": "every", "from": null}, "template_id": {"to": "`+made.TemplateID+`", "from": null}}`)}
	})
	path := "/api/automations/" + made.ID

	step("failed create", lia, http.MethodPost, "/api/automations", automationWireBody(agent), http.StatusForbidden, nil, func(string) []string {
		return []string{"automation.create|denied||user|" + liaID + "|session|automation|||{}"}
	})
	if got := e.text(t, `SELECT concat_ws('/', (SELECT count(*) FROM tasks.templates WHERE owner_user_id = $1::uuid), (SELECT count(*) FROM tasks.automations WHERE owner_user_id = $1::uuid))`, liaID); got != "0/0" {
		t.Fatalf("rows after the failed create = %s, want 0/0", got)
	}

	step("update", mia, http.MethodPatch, path, `{"name":"Evening digest","budget":1000000}`, http.StatusOK, nil, func(string) []string {
		return []string{event("automation.update", miaID, "automation", made.ID, `budget,name|{"budget": {"to": 1000000, "from": 2000000}}`)}
	})
	step("same update", mia, http.MethodPatch, path, `{"name":"Evening digest"}`, http.StatusOK, nil, nil)
	step("off to off", mia, http.MethodPost, path+"/mode", `{"mode":"off"}`, http.StatusOK, nil, nil)
	step("switch on", mia, http.MethodPost, path+"/mode", `{"mode":"on"}`, http.StatusOK, nil, func(string) []string {
		return []string{event("automation.mode", miaID, "automation", made.ID, `mode|{"mode": {"to": "on", "from": "off"}}`)}
	})
	step("on to on", mia, http.MethodPost, path+"/mode", `{"mode":"on"}`, http.StatusOK, nil, nil)

	key := []string{"Idempotency-Key", automationRunKey}
	var task string
	step("run", mia, http.MethodPost, path+"/run", "", http.StatusCreated, key, func(raw string) []string {
		task = decodeAutomationWire[map[string]any](t, raw)["task_id"].(string)
		runID := e.text(t, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid ORDER BY created_at, id LIMIT 1`, task)
		return []string{
			event("task.run", miaID, "run", runID, `state|{"state": {"to": "admitted", "from": ""}}`),
			event("task.create", miaID, "task", task, `agent_id,runner_owned|{"agent_id": {"to": "`+agent+`", "from": null}, "runner_owned": {"to": true, "from": null}}`),
			event("automation.run", miaID, "automation", made.ID, `task_id|{"task_id": {"to": "`+task+`", "from": null}}`),
		}
	})
	step("run replay", mia, http.MethodPost, path+"/run", "", http.StatusOK, key, nil)

	if _, err := e.owner.Exec(e.ctx, `
		INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome)
		SELECT $1::uuid, 'seeded:' || n, $2::uuid, 'opened' FROM generate_series(1, 99) AS n`, made.ID, task); err != nil {
		t.Fatal(err)
	}
	step("run past the limit", mia, http.MethodPost, path+"/run", "", http.StatusTooManyRequests, nil, func(string) []string {
		return []string{"automation.run|denied||user|" + miaID + "|session|automation|||{}"}
	})
	if got := e.text(t, `SELECT string_agg(reason, ',') FROM tasks.automation_fires WHERE automation_id = $1::uuid AND outcome = 'refused'`, made.ID); got != "daily_limit" {
		t.Fatalf("refused fires = %s, want one daily_limit", got)
	}

	step("duplicate", mia, http.MethodPost, path+"/duplicate", "", http.StatusCreated, nil, func(raw string) []string {
		twin := decodeAutomationWire[automationWire](t, raw)
		return []string{event("automation.create", miaID, "automation", twin.ID,
			`kind,mode,name,notify,spec,template_id,time_zone|{"kind": {"to": "cron", "from": null}, "mode": {"to": "off", "from": null}, "notify": {"to": "every", "from": null}, "template_id": {"to": "`+twin.TemplateID+`", "from": null}}`)}
	})
	step("reassign", manager, http.MethodPost, path+"/reassign", `{"owner_user_id":"`+noaID+`"}`, http.StatusOK, nil, func(string) []string {
		return []string{event("automation.reassign", maxID, "automation", made.ID,
			`mode,owner_user_id,template_id|{"mode": {"to": "off", "from": null}, "owner_user_id": {"to": "`+noaID+`", "from": "`+miaID+`"}}`)}
	})
	step("delete", noa, http.MethodDelete, path, "", http.StatusNoContent, nil, func(string) []string {
		return []string{event("automation.delete", noaID, "automation", made.ID, `|{}`)}
	})
}
