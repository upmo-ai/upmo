//go:build integration

package brain

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/identity"
)

const proposalGoneBody = "{\"error\":\"the proposal is gone\"}\n"

// notice adds one live notice of kind for userID and returns its id.
func (e *startTaskEnv) notice(t *testing.T, userID, kind, title string) string {
	t.Helper()
	return e.text(t, `
		INSERT INTO notices.notifications (user_id, kind, title)
		VALUES ($1::uuid, $2, $3)
		RETURNING id::text`, userID, kind, title)
}

func (e *startTaskEnv) live(t *testing.T, noticeID string) bool {
	t.Helper()
	return e.text(t, `SELECT (dismissed_at IS NULL)::text FROM notices.notifications WHERE id = $1::uuid`, noticeID) == "true"
}

func (e *startTaskEnv) openAs(cookie *http.Cookie, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
	req.AddCookie(cookie)
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	e.brain.Handler().ServeHTTP(rec, req)
	return rec
}

func proposalBody(goal, agentID, proposalID string, budget int64) string {
	body := map[string]any{"goal": goal, "auto_run": true, "agent_id": agentID}
	if proposalID != "" {
		body["proposal_id"] = proposalID
	}
	if budget > 0 {
		body["budget"] = budget
	}
	raw, _ := json.Marshal(body)
	return string(raw)
}

func (e *startTaskEnv) audited(t *testing.T, action, target string) string {
	t.Helper()
	return e.text(t, `SELECT ((SELECT count(*) FROM audit.pending WHERE action = $1 AND target_id = $2) +
	                         (SELECT count(*) FROM audit.events WHERE action = $1 AND target_id = $2))::text`, action, target)
}

// 1.a and 6.a: Ann opens with her proposal; above the default budget she
// must sign in again first.
func TestOpenFromProposal(t *testing.T) {
	e := newStartTaskEnv(t, "unused")
	proposal := e.notice(t, startTaskAuthor, "proposal", "Archive the October statements")

	// 6.a: 2.01 USD without a fresh passkey answers 403 and leaves the proposal.
	if _, err := e.owner.Exec(e.ctx, `UPDATE identity.sessions SET signed_in_at = now() - interval '1 day' WHERE user_id = $1::uuid`, startTaskAuthor); err != nil {
		t.Fatal(err)
	}
	rec := e.openAs(e.cookie, uuid.NewString(), proposalBody("Archive them", e.agentA, proposal, 2010000))
	if rec.Code != http.StatusForbidden || rec.Body.String() != signInAgainBody {
		t.Fatalf("stale open = %d %q, want 403 %q", rec.Code, rec.Body.String(), signInAgainBody)
	}
	if !e.live(t, proposal) || e.count(t, `SELECT count(*) FROM tasks.tasks`) != "0" {
		t.Fatalf("after 403: proposal live %v, tasks %s, want true 0", e.live(t, proposal), e.count(t, `SELECT count(*) FROM tasks.tasks`))
	}
	if _, err := e.owner.Exec(e.ctx, `UPDATE identity.sessions SET signed_in_at = now() WHERE user_id = $1::uuid`, startTaskAuthor); err != nil {
		t.Fatal(err)
	}

	// 1.a: 201, Ann owns the task, the proposal is dismissed, both audited.
	rec = e.openAs(e.cookie, uuid.NewString(), proposalBody("Archive the October statements, edited", e.agentA, proposal, 0))
	if rec.Code != http.StatusCreated {
		t.Fatalf("open = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var opened struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Title != "Archive the October statements, edited" {
		t.Fatalf("title = %q", opened.Title)
	}
	if owner := e.text(t, `SELECT owner_user_id::text FROM tasks.tasks WHERE id = $1::uuid`, opened.ID); owner != startTaskAuthor {
		t.Fatalf("owner = %s, want %s", owner, startTaskAuthor)
	}
	if e.live(t, proposal) {
		t.Fatal("proposal still live after the open")
	}
	if got := e.audited(t, "task.create", opened.ID); got != "1" {
		t.Fatalf("task.create audit rows = %s, want 1", got)
	}
	if got := e.audited(t, "notification.dismiss", proposal); got != "1" {
		t.Fatalf("notification.dismiss audit rows = %s, want 1", got)
	}
}

// 1.b: the enqueue fails after the dismiss: no task, the proposal stays live.
func TestOpenFromProposalRollsBack(t *testing.T) {
	e := newStartTaskEnv(t, "unused")
	proposal := e.notice(t, startTaskAuthor, "proposal", "Archive the October statements")
	for _, stmt := range []string{
		`CREATE FUNCTION public.refuse_task_run() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'enqueue refused';
		END $$`,
		`CREATE TRIGGER refuse_task_run BEFORE INSERT ON platform.river_job FOR EACH ROW WHEN (NEW.kind = 'task_run') EXECUTE FUNCTION public.refuse_task_run()`,
	} {
		if _, err := e.owner.Exec(e.ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	rec := e.openAs(e.cookie, uuid.NewString(), proposalBody("Archive them", e.agentA, proposal, 0))
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "{\"error\":\"task runner unavailable\"}\n" {
		t.Fatalf("open = %d %q, want 503 task runner unavailable", rec.Code, rec.Body.String())
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks = %s, want 0", got)
	}
	if !e.live(t, proposal) {
		t.Fatal("proposal dismissed by a rolled-back open")
	}
	if got := e.audited(t, "notification.dismiss", proposal); got != "0" {
		t.Fatalf("notification.dismiss audit rows = %s, want 0", got)
	}
}

// 2.a, 2.b and 5.b: one proposal starts one task.
func TestOpenFromProposalOnce(t *testing.T) {
	e := newStartTaskEnv(t, "unused")

	// 2.a: two keys at once: one 201, one 409, one task.
	proposal := e.notice(t, startTaskAuthor, "proposal", "Archive the October statements")
	body := proposalBody("Archive them", e.agentA, proposal, 0)
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 2)
	for i := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i] = e.openAs(e.cookie, uuid.NewString(), body)
		}()
	}
	wg.Wait()
	codes := map[int]string{recs[0].Code: recs[0].Body.String(), recs[1].Code: recs[1].Body.String()}
	if len(codes) != 2 || codes[http.StatusConflict] != proposalGoneBody {
		t.Fatalf("two opens = %d %q and %d %q, want one 201 and one 409 %q", recs[0].Code, recs[0].Body.String(), recs[1].Code, recs[1].Body.String(), proposalGoneBody)
	}
	if _, ok := codes[http.StatusCreated]; !ok {
		t.Fatalf("two opens = %d and %d, want one 201", recs[0].Code, recs[1].Code)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks WHERE goal = 'Archive them'`); got != "1" {
		t.Fatalf("tasks = %s, want 1", got)
	}

	// 2.b: the same key twice: 201, then 200 with the same task, one dismissal.
	second := e.notice(t, startTaskAuthor, "proposal", "File the receipts")
	key := uuid.NewString()
	body = proposalBody("File them", e.agentA, second, 0)
	first := e.openAs(e.cookie, key, body)
	again := e.openAs(e.cookie, key, body)
	if first.Code != http.StatusCreated || again.Code != http.StatusOK {
		t.Fatalf("same key = %d then %d %s, want 201 then 200", first.Code, again.Code, again.Body.String())
	}
	var a, b struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(first.Body.Bytes(), &a)
	_ = json.Unmarshal(again.Body.Bytes(), &b)
	if a.ID == "" || a.ID != b.ID {
		t.Fatalf("replay task = %q, want %q", b.ID, a.ID)
	}
	if got := e.audited(t, "notification.dismiss", second); got != "1" {
		t.Fatalf("notification.dismiss audit rows = %s, want 1", got)
	}

	// 5.b: key K opened without a proposal, then sent again with one: 409 and the proposal stays.
	third := e.notice(t, startTaskAuthor, "proposal", "Sort the invoices")
	key = uuid.NewString()
	if rec := e.openAs(e.cookie, key, proposalBody("Sort them", e.agentA, "", 0)); rec.Code != http.StatusCreated {
		t.Fatalf("open without proposal = %d %s, want 201", rec.Code, rec.Body.String())
	}
	rec := e.openAs(e.cookie, key, proposalBody("Sort them", e.agentA, third, 0))
	if rec.Code != http.StatusConflict || rec.Body.String() != "{\"error\":\"idempotency key reused\"}\n" {
		t.Fatalf("reused key with proposal = %d %q, want 409 idempotency key reused", rec.Code, rec.Body.String())
	}
	if !e.live(t, third) {
		t.Fatal("proposal dismissed by a refused replay")
	}
}

// 3.a and 3.b: only her own proposal, and only a notice of kind proposal.
func TestOpenFromProposalOwn(t *testing.T) {
	e := newStartTaskEnv(t, "unused")
	proposal := e.notice(t, startTaskAuthor, "proposal", "Archive the October statements")

	// 3.a: Ben sends Ann's proposal id.
	ben := e.person(t, "Ben", "owner")
	benAgent, err := agents.CreateAgent(e.ctx, agents.NewStore(e.brain.deps.App), nil, agents.Access{UserID: ben, Allow: "agent:create,agent:view,agent:edit"}, agents.AgentFields{
		Name: "Ben helper", Enabled: true, DefaultRoute: "test", PlanApproval: "risky", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	uid, err := identity.ParseUserID(ben)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(e.brain.deps.App, identity.IdleTimeout, identity.MaxAge).Start(e.ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	benCookie := &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	rec := e.openAs(benCookie, uuid.NewString(), proposalBody("Take it", benAgent.ID, proposal, 0))
	if rec.Code != http.StatusConflict || rec.Body.String() != proposalGoneBody {
		t.Fatalf("Ben's open = %d %q, want 409 %q", rec.Code, rec.Body.String(), proposalGoneBody)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks = %s, want 0", got)
	}
	if !e.live(t, proposal) {
		t.Fatal("Ben dismissed Ann's proposal")
	}

	// 3.b: Ann sends the id of a finished notice.
	finished := e.notice(t, startTaskAuthor, "finished", "Done with the mail")
	rec = e.openAs(e.cookie, uuid.NewString(), proposalBody("Take it", e.agentA, finished, 0))
	if rec.Code != http.StatusConflict || rec.Body.String() != proposalGoneBody {
		t.Fatalf("open from a finished notice = %d %q, want 409 %q", rec.Code, rec.Body.String(), proposalGoneBody)
	}
	if got := e.count(t, `SELECT count(*) FROM tasks.tasks`); got != "0" {
		t.Fatalf("tasks = %s, want 0", got)
	}
	if !e.live(t, finished) {
		t.Fatal("the finished notice was dismissed")
	}
}
