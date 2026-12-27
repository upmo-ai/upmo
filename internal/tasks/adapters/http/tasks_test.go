package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestOpenCreatesAPreparingTask(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/tasks", `{"goal":" File the receipts "}`, true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != "task-1" || got["status"] != string(domain.Preparing) || got["goal"] != "File the receipts" {
		t.Fatalf("task = %#v", got)
	}
	if book.input.Kind != domain.Open || book.input.Goal != " File the receipts " {
		t.Fatalf("input = %#v", book.input)
	}
}

func TestStepAdvances(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/tasks/"+taskID, `{"kind":"advance"}`, true)
	if rec.Code != http.StatusOK || book.taskID != taskID || book.input.Kind != domain.Advance {
		t.Fatalf("status %d id %q kind %q body %s", rec.Code, book.taskID, book.input.Kind, rec.Body.String())
	}
}

func TestBearerIsRefused(t *testing.T) {
	book := &fakeBook{}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"File the receipts"}`))
	req.Header.Set("Authorization", "Bearer upmo_pat_secret")
	rec := httptest.NewRecorder()
	handler(book, true).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || book.calls != 0 {
		t.Fatalf("status %d calls %d", rec.Code, book.calls)
	}
}

func TestEmptyAllowDoesNotCallTheWriter(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/tasks", `{"goal":"File the receipts"}`, false)
	if rec.Code != http.StatusUnauthorized || book.calls != 0 {
		t.Fatalf("status %d calls %d", rec.Code, book.calls)
	}
}

func TestMissingTaskIsNotFound(t *testing.T) {
	book := &fakeBook{err: app.ErrGone}
	rec := call(t, book, http.MethodPost, "/api/tasks/"+taskID, `{"kind":"fail"}`, true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestUnknownKindIsRefused(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/tasks/"+taskID, `{"kind":"sideways"}`, true)
	if rec.Code != http.StatusBadRequest || book.calls != 0 {
		t.Fatalf("status %d calls %d", rec.Code, book.calls)
	}
}

func TestListReturnsTasks(t *testing.T) {
	book := &fakeBook{listed: []app.TaskSummary{{
		ID: taskID, Title: "File the receipts", State: domain.Verifying, Status: domain.ShownWorking, Phase: domain.Verifying,
		SpentMicroUSD: 120_000, BudgetMicroUSD: 500_000, UpdatedAt: time.Date(2026, 11, 7, 9, 30, 0, 0, time.UTC),
		RunnerOwned: true, PauseReason: domain.PauseBudget,
	}}}
	rec := call(t, book, http.MethodGet, "/api/tasks", "", true)
	if rec.Code != http.StatusOK || book.lists != 1 {
		t.Fatalf("status %d lists %d body %s", rec.Code, book.lists, rec.Body.String())
	}
	var got []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"id": taskID, "title": "File the receipts", "status": "Working", "phase": "Verifying",
		"spent_micro_usd": float64(120_000), "budget_micro_usd": float64(500_000), "updated_at": "2026-11-07T09:30:00Z",
		"runner_owned": true, "agent_id": nil, "run_state": nil, "can_control": false, "can_edit": false,
		"pause_reason": "budget",
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("tasks = %#v", got)
	}
}

func TestListBearerIsRefused(t *testing.T) {
	book := &fakeBook{}
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer upmo_pat_secret")
	rec := httptest.NewRecorder()
	handler(book, true).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || book.lists != 0 {
		t.Fatalf("status %d lists %d", rec.Code, book.lists)
	}
}

func TestListEmptyAllowDoesNotCallTheLister(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodGet, "/api/tasks", "", false)
	if rec.Code != http.StatusUnauthorized || book.lists != 0 {
		t.Fatalf("status %d lists %d", rec.Code, book.lists)
	}
}

const taskID = "6f1c2a3b-4d5e-4f60-8a7b-9c0d1e2f3a4b"

func TestGetReturnsATask(t *testing.T) {
	at := time.Date(2026, 11, 7, 9, 30, 0, 0, time.UTC)
	book := &fakeBook{viewed: app.TaskView{
		TaskSummary: app.TaskSummary{
			ID: taskID, Title: "File the receipts", State: domain.NeedsApproval, Status: domain.ShownNeedsApproval, Phase: domain.Working,
			SpentMicroUSD: 120_000, BudgetMicroUSD: 500_000, UpdatedAt: at,
		},
		Result:        "All filed",
		Detail:        "parent_canceled",
		Subtasks:      []app.SubtaskView{{ID: "sub-1", Title: "Sort the mail", Status: domain.ShownDone}},
		Events:        []app.Event{{ID: "ev-1", Time: at, Phase: domain.Working, Type: "pause", Message: "Waiting for approval"}},
		Checks:        []domain.Check{{Unit: 1, Criterion: 2, Batch: 3, Name: "u1c2", Kind: domain.CheckRule, Verdict: domain.VerdictPass, Excerpt: "ok", Model: "m", Stale: true}},
		WaitingReason: "ask",
	}}
	rec := call(t, book, http.MethodGet, "/api/tasks/"+taskID, "", true)
	if rec.Code != http.StatusOK || book.views != 1 {
		t.Fatalf("status %d views %d body %s", rec.Code, book.views, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"id": taskID, "title": "File the receipts", "status": "Needs approval", "phase": "Working",
		"spent_micro_usd": float64(120_000), "budget_micro_usd": float64(500_000), "updated_at": "2026-11-07T09:30:00Z",
		"runner_owned": false, "agent_id": nil, "run_state": nil, "can_control": false, "can_edit": false,
		"pause_reason": nil, "result": "All filed", "detail": "parent_canceled",
		"subtasks": []any{map[string]any{"id": "sub-1", "title": "Sort the mail", "status": "Done"}},
		"events": []any{map[string]any{
			"id": "ev-1", "time": "2026-11-07T09:30:00Z", "phase": "Working", "type": "pause", "message": "Waiting for approval",
		}},
		"plan": nil, "plan_digest": "", "findings": []any{}, "waiting_reason": "ask",
		"checks": []any{map[string]any{
			"unit": float64(1), "criterion": float64(2), "batch": float64(3), "name": "u1c2", "kind": "rule", "verdict": "pass",
			"code": float64(0), "excerpt": "ok", "model": "m", "same_model": false, "stale": true,
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("task = %#v", got)
	}
}

func TestGetMarksParentLines(t *testing.T) {
	at := time.Date(2026, 11, 7, 9, 30, 0, 0, time.UTC)
	book := &fakeBook{viewed: app.TaskView{
		TaskSummary: app.TaskSummary{ID: taskID, Title: "Draft the summary", State: domain.Working, Status: domain.ShownWorking, Phase: domain.Working, UpdatedAt: at},
		Events: []app.Event{
			{ID: "ev-1", Time: at, Phase: domain.Working, Type: app.MessageType, Message: "Use the October ledger", FromParent: true},
			{ID: "ev-2", Time: at, Phase: domain.Working, Type: app.MessageType, Message: "Thanks"},
		},
	}}
	rec := call(t, book, http.MethodGet, "/api/tasks/"+taskID, "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{
		{"id": "ev-1", "time": "2026-11-07T09:30:00Z", "phase": "Working", "type": "message", "message": "Use the October ledger", "from_parent": true},
		{"id": "ev-2", "time": "2026-11-07T09:30:00Z", "phase": "Working", "type": "message", "message": "Thanks"},
	}
	if !reflect.DeepEqual(got.Events, want) {
		t.Fatalf("events = %#v", got.Events)
	}
}

func TestGetMissingIsNotFound(t *testing.T) {
	book := &fakeBook{err: app.ErrGone}
	rec := call(t, book, http.MethodGet, "/api/tasks/"+taskID, "", true)
	if rec.Code != http.StatusNotFound || book.views != 1 {
		t.Fatalf("status %d views %d", rec.Code, book.views)
	}
}

func TestGetEmptyAllowDoesNotCallTheViewer(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodGet, "/api/tasks/"+taskID, "", false)
	if rec.Code != http.StatusUnauthorized || book.views != 0 {
		t.Fatalf("status %d views %d", rec.Code, book.views)
	}
}

func TestProgressReturnsPhase(t *testing.T) {
	book := &fakeBook{}
	progress := fakeProgress{taskID: {Phase: "toolchain", Events: 3}}
	rec := callProgress(t, book, progress, "/api/tasks/"+taskID+"/progress", true)
	if rec.Code != http.StatusOK || book.finds != 1 || book.views != 0 {
		t.Fatalf("status %d finds %d body %s", rec.Code, book.finds, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["phase"] != "toolchain" || got["events"] != float64(3) {
		t.Fatalf("body = %#v", got)
	}
}

func TestProgressMissingIsNotFound(t *testing.T) {
	book := &fakeBook{}
	rec := callProgress(t, book, fakeProgress{}, "/api/tasks/"+taskID+"/progress", true)
	if rec.Code != http.StatusNotFound || book.finds != 1 || book.views != 0 {
		t.Fatalf("status %d finds %d", rec.Code, book.finds)
	}
}

func TestEditorReturnsURLTokenAndExpiry(t *testing.T) {
	book := &fakeBook{viewed: app.TaskView{TaskSummary: app.TaskSummary{ID: taskID, Title: "File the receipts", State: domain.Working}}}
	editor := &fakeEditorSandboxes{url: "http://127.0.0.1:30001"}
	now := time.Unix(1_700_000_000, 0)
	rec := callEditor(t, book, editor, fakeEditorSigner{token: "signed"}, now)
	if rec.Code != http.StatusOK || book.finds != 1 || book.views != 0 || editor.calls != 1 {
		t.Fatalf("status %d finds %d calls %d body %s", rec.Code, book.finds, editor.calls, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	wantExp := now.UTC().Add(runtime.TokenTTL).Format(time.RFC3339)
	if got["url"] != "http://127.0.0.1:30001" || got["token"] != "signed" || got["expires_at"] != wantExp {
		t.Fatalf("body = %#v", got)
	}
}

func TestEditorNoSandboxIsConflict(t *testing.T) {
	book := &fakeBook{}
	editor := &fakeEditorSandboxes{err: app.ErrNoTaskSandbox}
	rec := callEditor(t, book, editor, fakeEditorSigner{token: "x"}, time.Now())
	if rec.Code != http.StatusConflict || book.finds != 1 || book.views != 0 {
		t.Fatalf("status %d finds %d", rec.Code, book.finds)
	}
}

func TestProgressGoneTaskIsNotFound(t *testing.T) {
	book := &fakeBook{err: app.ErrGone}
	rec := callProgress(t, book, fakeProgress{taskID: {Phase: "clone", Events: 1}}, "/api/tasks/"+taskID+"/progress", true)
	if rec.Code != http.StatusNotFound || book.finds != 1 || book.views != 0 {
		t.Fatalf("status %d finds %d", rec.Code, book.finds)
	}
}

func handler(book *fakeBook, allow bool) http.Handler {
	return handlerWithProgress(book, nil, allow)
}

type fakeEditorSandboxes struct {
	url   string
	err   error
	calls int
}

func (f *fakeEditorSandboxes) StartEditor(context.Context, string, string) (runtime.Endpoint, error) {
	f.calls++
	if f.err != nil {
		return runtime.Endpoint{}, f.err
	}
	return runtime.Endpoint{URL: f.url}, nil
}

type fakeEditorSigner struct {
	token string
}

func (f fakeEditorSigner) Sign(string, string, string, time.Time) (string, error) {
	return f.token, nil
}

func callEditor(t *testing.T, book *fakeBook, editor app.EditorSandboxes, signer app.EditorSigner, now time.Time) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	Handler{
		StepUp:       func(*http.Request) bool { return true },
		Book:         book,
		Ledger:       book,
		List:         book,
		View:         book,
		PublicURL:    "http://localhost:5173",
		Editor:       editor,
		EditorSigner: signer,
		Now:          func() time.Time { return now },
		Access: func(*http.Request) (app.Access, bool) {
			return app.Access{UserID: "11111111-1111-1111-1111-111111111111", Allow: "task:view"}, true
		},
	}.Mount(mux, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/editor", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func handlerWithProgress(book *fakeBook, progress app.Progresses, allow bool) http.Handler {
	mux := http.NewServeMux()
	Handler{
		StepUp:   func(*http.Request) bool { return true },
		Book:     book,
		Ledger:   book,
		List:     book,
		View:     book,
		Progress: progress,
		Access: func(*http.Request) (app.Access, bool) {
			if !allow {
				return app.Access{}, false
			}
			return app.Access{UserID: "6f1c2a3b-4d5e-4f60-8a7b-9c0d1e2f3a4b", Allow: "task:create,task:edit"}, true
		},
	}.Mount(mux, nil)
	return mux
}

func callProgress(t *testing.T, book *fakeBook, progress app.Progresses, path string, allow bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	handlerWithProgress(book, progress, allow).ServeHTTP(rec, req)
	return rec
}

func call(t *testing.T, book *fakeBook, method, path, body string, allow bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler(book, allow).ServeHTTP(rec, req)
	return rec
}

type fakeBook struct {
	calls  int
	lists  int
	views  int
	finds  int
	viewed app.TaskView
	taskID string
	input  domain.Input
	inputs []domain.Input
	err    error
	listed []app.TaskSummary
	// openID is the id Open returns; empty means task-1.
	openID string
	funded []fundCall
	spends int
	taints int
}

type fundCall struct {
	id  string
	add int64
}

type fakeProgress map[string]runtime.Record

func (f fakeProgress) Progress(taskID string) (runtime.Record, bool) {
	rec, ok := f[taskID]
	return rec, ok
}

func (f *fakeBook) Transition(_ context.Context, _ app.Access, taskID string, input domain.Input) (app.Task, error) {
	f.calls++
	f.taskID = taskID
	f.input = input
	f.inputs = append(f.inputs, input)
	if f.err != nil {
		return app.Task{}, f.err
	}
	goal := strings.TrimSpace(input.Goal)
	if goal == "" {
		goal = "File the receipts"
	}
	id := taskID
	if id == "" {
		id = f.openID
	}
	if id == "" {
		id = "task-1"
	}
	status := domain.Preparing
	if input.Kind == domain.Fail {
		status = domain.Failed
	}
	return app.Task{ID: id, Status: status, Goal: goal}, nil
}

func (f *fakeBook) List(context.Context, app.Access) ([]app.TaskSummary, error) {
	f.lists++
	if f.err != nil {
		return nil, f.err
	}
	return append([]app.TaskSummary(nil), f.listed...), nil
}

func (f *fakeBook) View(_ context.Context, _ app.Access, taskID string) (app.TaskView, error) {
	f.views++
	if f.err != nil {
		return app.TaskView{}, f.err
	}
	if f.viewed.ID != "" {
		return f.viewed, nil
	}
	return app.TaskView{TaskSummary: app.TaskSummary{ID: taskID, Title: "File the receipts", State: domain.Preparing, Status: domain.ShownWorking, Phase: domain.Preparing}}, nil
}

func (f *fakeBook) Find(_ context.Context, _ app.Access, taskID string) (app.Task, error) {
	f.finds++
	if f.err != nil {
		return app.Task{}, f.err
	}
	if f.viewed.ID != "" {
		return app.Task{ID: f.viewed.ID, Goal: f.viewed.Title, Status: f.viewed.State}, nil
	}
	return app.Task{ID: taskID, Goal: "File the receipts", Status: domain.Preparing}, nil
}

func (f *fakeBook) Record(context.Context, app.Access, string, []domain.Check, map[int]string) (bool, error) {
	return false, nil
}

func (f *fakeBook) Fund(_ context.Context, _ app.Access, taskID string, add int64) error {
	f.funded = append(f.funded, fundCall{id: taskID, add: add})
	if f.viewed.ID == "" {
		f.viewed = app.TaskView{TaskSummary: app.TaskSummary{
			ID: taskID, Title: "File the receipts", State: domain.Preparing, Status: domain.ShownWorking, Phase: domain.Preparing,
			BudgetMicroUSD: domain.DefaultBudget,
		}}
	}
	f.viewed.BudgetMicroUSD += add
	return nil
}

func (f *fakeBook) Spend(context.Context, app.Access, string, int64) error {
	f.spends++
	return nil
}

func (f *fakeBook) Taint(context.Context, app.Access, string) error {
	f.taints++
	return nil
}

func TestStepFundsATask(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/tasks/"+taskID, `{"kind":"fund","add":500000}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	if len(book.funded) != 1 || book.funded[0].id != taskID || book.funded[0].add != 500_000 {
		t.Fatalf("funds = %+v", book.funded)
	}
	if !strings.Contains(rec.Body.String(), `"budget_micro_usd":2500000`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestStepFundReadsAddAndIgnoresALeftoverAmount(t *testing.T) {
	book := &fakeBook{}
	rec := call(t, book, http.MethodPost, "/api/tasks/"+taskID, `{"kind":"fund","add":500000,"amount":2500000}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	if len(book.funded) != 1 || book.funded[0].add != 500_000 {
		t.Fatalf("funds = %+v", book.funded)
	}
}

func TestStepFundRefusesZeroNullAndOmittedAdd(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "zero", body: `{"kind":"fund","add":0}`},
		{name: "negative", body: `{"kind":"fund","add":-1}`},
		{name: "null", body: `{"kind":"fund","add":null}`},
		{name: "omitted", body: `{"kind":"fund"}`},
		{name: "over the cap", body: `{"kind":"fund","add":1000000001}`},
		{name: "old amount field", body: `{"kind":"fund","amount":2500000}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			book := &fakeBook{}
			rec := call(t, book, http.MethodPost, "/api/tasks/"+taskID, test.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
			}
			if strings.TrimSpace(rec.Body.String()) != `{"error":"the task input was refused"}` {
				t.Fatalf("body = %s", rec.Body.String())
			}
			if len(book.funded) != 0 {
				t.Fatalf("fund calls = %d", len(book.funded))
			}
		})
	}
}

type fakeAutoOpener struct {
	calls  int
	inputs []app.AutoOpenInput
	lookup func(context.Context, app.Access, string) (bool, string, app.TaskView, error)
}

func (f *fakeAutoOpener) LookupOpenKey(ctx context.Context, access app.Access, key string) (bool, string, app.TaskView, error) {
	if f.lookup != nil {
		return f.lookup(ctx, access, key)
	}
	return false, "", app.TaskView{}, nil
}

func (f *fakeAutoOpener) OpenAuto(_ context.Context, _ app.Access, in app.AutoOpenInput) (app.AutoOpenResult, error) {
	f.calls++
	f.inputs = append(f.inputs, in)
	return app.AutoOpenResult{
		Task: app.TaskView{
			TaskSummary: app.TaskSummary{
				ID:             taskID,
				Title:          in.Goal,
				State:          domain.Planning,
				Status:         domain.ShownWorking,
				Phase:          domain.Planning,
				BudgetMicroUSD: in.Budget,
				UpdatedAt:      time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
				RunnerOwned:    true,
				AgentID:        in.AgentID,
				RunState:       domain.RunAdmitted,
				CanControl:     true,
			},
		},
	}, nil
}

func TestAutoRunOpenInputValidation(t *testing.T) {
	const validAgent = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"
	const validKey = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"

	newHandlerWith := func(stepUp bool, lookup func(context.Context, app.Access, string) (bool, string, app.TaskView, error)) (*fakeBook, *fakeAutoOpener, http.Handler) {
		book := &fakeBook{}
		auto := &fakeAutoOpener{lookup: lookup}
		allowedAgents := map[string]bool{validAgent: true}
		usable := func(_ context.Context, _, agentID string) (domain.PlanApproval, bool, error) {
			return domain.PlanApprovalRisky, allowedAgents[agentID], nil
		}
		mux := http.NewServeMux()
		Handler{
			Book:                 book,
			AutoOpen:             auto,
			List:                 book,
			View:                 book,
			StepUp:               func(*http.Request) bool { return stepUp },
			TaskWorkerRegistered: func() bool { return true },
			AgentUsable:          usable,
			Access: func(*http.Request) (app.Access, bool) {
				return app.Access{UserID: "6f1c2a3b-4d5e-4f60-8a7b-9c0d1e2f3a4b", Allow: "task:create,task:view,task:edit"}, true
			},
		}.Mount(mux, nil)
		return book, auto, mux
	}
	newHandler := func() (*fakeBook, *fakeAutoOpener, http.Handler) {
		return newHandlerWith(true, nil)
	}

	post := func(h http.Handler, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	badCases := []struct {
		name string
		body string
		key  string
		want string
	}{
		{name: "auto_run string true", body: `{"goal":"Run","auto_run":"true","agent_id":"` + validAgent + `"}`, key: validKey, want: "auto_run must be a boolean"},
		{name: "auto_run int 1", body: `{"goal":"Run","auto_run":1,"agent_id":"` + validAgent + `"}`, key: validKey, want: "auto_run must be a boolean"},
		{name: "agent_id missing", body: `{"goal":"Run","auto_run":true}`, key: validKey, want: "auto_run needs agent_id"},
		{name: "agent_id null", body: `{"goal":"Run","auto_run":true,"agent_id":null}`, key: validKey, want: "auto_run needs agent_id"},
		{name: "agent_id empty", body: `{"goal":"Run","auto_run":true,"agent_id":""}`, key: validKey, want: "auto_run needs agent_id"},
		{name: "agent_id malformed", body: `{"goal":"Run","auto_run":true,"agent_id":"x"}`, key: validKey, want: "agent_id must be a uuid"},
		{name: "idempotency key missing", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `"}`, key: "", want: "auto_run needs an Idempotency-Key"},
		{name: "idempotency key malformed", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `"}`, key: "x", want: "Idempotency-Key must be a uuid"},
		{name: "budget zero", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","budget":0}`, key: validKey, want: "budget out of range"},
		{name: "budget negative", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","budget":-1}`, key: validKey, want: "budget out of range"},
		{name: "budget float", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","budget":1.5}`, key: validKey, want: "budget out of range"},
		{name: "budget above max", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","budget":1000000001}`, key: validKey, want: "budget out of range"},
		{name: "budget string", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","budget":"100"}`, key: validKey, want: "budget out of range"},
		{name: "repo set with auto_run", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","repo":"upmo-ai/upmo"}`, key: validKey, want: "auto_run cannot use a sandbox yet"},
		{name: "malformed repo with auto_run", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","repo":"not a valid repo"}`, key: validKey, want: "auto_run cannot use a sandbox yet"},
		{name: "insecure repo url with auto_run", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","repo":"http://example.test/repo"}`, key: validKey, want: "auto_run cannot use a sandbox yet"},
		{name: "nul in manual goal", body: `{"goal":"Run\u0000task"}`, key: "", want: "the task input was refused"},
		{name: "nul in auto_run goal", body: `{"goal":"Run\u0000task","auto_run":true,"agent_id":"` + validAgent + `"}`, key: validKey, want: "the task input was refused"},
		{name: "agent not usable", body: `{"goal":"Run","auto_run":true,"agent_id":"018f3b2c-7a10-7c4a-8e11-cccccccccccc"}`, key: validKey, want: "agent not usable"},
		{name: "tool_classes shell with auto_run", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","tool_classes":["shell"]}`, key: validKey, want: "auto_run cannot use a sandbox yet"},
		{name: "tool_classes file with auto_run", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","tool_classes":["file"]}`, key: validKey, want: "auto_run cannot use a sandbox yet"},
		{name: "agent_id on manual absent", body: `{"goal":"Run","agent_id":"` + validAgent + `"}`, key: "", want: "agent_id needs auto_run"},
		{name: "agent_id on manual false", body: `{"goal":"Run","auto_run":false,"agent_id":"` + validAgent + `"}`, key: "", want: "agent_id needs auto_run"},
		{name: "budget on manual absent", body: `{"goal":"Run","budget":1000}`, key: "", want: "budget needs auto_run"},
		{name: "budget on manual false", body: `{"goal":"Run","auto_run":false,"budget":1000}`, key: "", want: "budget needs auto_run"},
		{name: "proposal_id malformed", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","proposal_id":"x"}`, key: validKey, want: "proposal_id must be a uuid"},
		{name: "proposal_id number", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","proposal_id":5}`, key: validKey, want: "proposal_id must be a uuid"},
		{name: "proposal_id empty", body: `{"goal":"Run","auto_run":true,"agent_id":"` + validAgent + `","proposal_id":""}`, key: validKey, want: "proposal_id must be a uuid"},
		{name: "proposal_id on manual", body: `{"goal":"Run","proposal_id":"018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"}`, key: "", want: "proposal_id needs auto_run"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			book, auto, h := newHandler()
			rec := post(h, tc.body, tc.key)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body %s, want 400", rec.Code, rec.Body.String())
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["error"] != tc.want {
				t.Fatalf("error = %q, want %q", got["error"], tc.want)
			}
			if book.calls != 0 || auto.calls != 0 {
				t.Fatalf("writer called: book=%d auto=%d", book.calls, auto.calls)
			}
		})
	}

	// A proposal id is passed on in canonical form and binds the digest; none leaves both as before.
	t.Run("proposal_id canonical and in the digest", func(t *testing.T) {
		_, auto, h := newHandler()
		rec := post(h, `{"goal":"Archive","auto_run":true,"agent_id":"`+validAgent+`","proposal_id":"018F3B2C-7A10-7C4A-8E11-BBBBBBBBBBBB"}`, validKey)
		if rec.Code != http.StatusCreated {
			t.Fatalf("open with proposal = %d %s, want 201", rec.Code, rec.Body.String())
		}
		got := auto.inputs[len(auto.inputs)-1]
		want, _ := app.ProposalOpenDigest("Archive", validAgent, domain.DefaultBudget, "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb")
		if got.ProposalID != "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb" || got.OpenDigest != want {
			t.Fatalf("input = %q %q, want canonical id and digest %q", got.ProposalID, got.OpenDigest, want)
		}
		rec = post(h, `{"goal":"Archive","auto_run":true,"agent_id":"`+validAgent+`","proposal_id":null}`, validKey)
		if rec.Code != http.StatusCreated {
			t.Fatalf("open with null proposal = %d %s, want 201", rec.Code, rec.Body.String())
		}
		got = auto.inputs[len(auto.inputs)-1]
		plain, _ := app.AutoOpenDigest("Archive", validAgent, domain.DefaultBudget)
		if got.ProposalID != "" || got.OpenDigest != plain {
			t.Fatalf("input = %q %q, want no id and digest %q", got.ProposalID, got.OpenDigest, plain)
		}
		// Validated before step-up: above the default budget a bad id is 400, not 403.
		_, _, noStep := newHandlerWith(false, nil)
		rec = post(noStep, `{"goal":"Archive","auto_run":true,"agent_id":"`+validAgent+`","budget":3000000,"proposal_id":"x"}`, validKey)
		if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != `{"error":"proposal_id must be a uuid"}` {
			t.Fatalf("bad proposal_id without step-up = %d %s, want 400", rec.Code, rec.Body.String())
		}
	})

	// Null budget defaults to 2_000_000; min (1) and max (1_000_000_000) and non-sandbox tool classes succeed.
	t.Run("budget null uses default and bounds accepted", func(t *testing.T) {
		_, auto, h := newHandler()
		for _, tc := range []struct {
			body       string
			wantBudget int64
		}{
			{body: `{"goal":"Default budget","auto_run":true,"agent_id":"` + validAgent + `","budget":null}`, wantBudget: domain.DefaultBudget},
			{body: `{"goal":"Min budget","auto_run":true,"agent_id":"` + validAgent + `","budget":1,"tool_classes":["connector","web"]}`, wantBudget: 1},
			{body: `{"goal":"Max budget","auto_run":true,"agent_id":"` + validAgent + `","budget":1000000000}`, wantBudget: domain.TemplateBudgetMax},
		} {
			rec := post(h, tc.body, validKey)
			if rec.Code != http.StatusCreated {
				t.Fatalf("body %s -> %d %s", tc.body, rec.Code, rec.Body.String())
			}
			last := auto.inputs[len(auto.inputs)-1]
			if last.Budget != tc.wantBudget {
				t.Fatalf("effective budget = %d, want %d", last.Budget, tc.wantBudget)
			}
		}
	})

	// Manual open with absent/null/false auto_run (and null agent_id/budget, ignored Idempotency-Key) keeps exact manual JSON.
	t.Run("manual response unchanged", func(t *testing.T) {
		for _, body := range []string{
			`{"goal":"Manual task"}`,
			`{"goal":"Manual task","auto_run":false,"agent_id":null,"budget":null}`,
			`{"goal":"Manual task","auto_run":null,"agent_id":null,"budget":null}`,
		} {
			book, auto, h := newHandler()
			rec := post(h, body, "not-a-uuid")
			if rec.Code != http.StatusCreated {
				t.Fatalf("manual %s -> %d %s", body, rec.Code, rec.Body.String())
			}
			if auto.calls != 0 || book.calls != 1 {
				t.Fatalf("calls auto=%d book=%d, want 0/1", auto.calls, book.calls)
			}
			var got map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"id": "task-1", "status": "Preparing", "goal": "Manual task"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("manual JSON = %#v, want %#v", got, want)
			}
		}
	})

	t.Run("step-up required only above default budget on fresh open", func(t *testing.T) {
		aboveBody := `{"goal":"Big budget","auto_run":true,"agent_id":"` + validAgent + `","budget":3000000}`
		atDefaultBody := `{"goal":"Default budget","auto_run":true,"agent_id":"` + validAgent + `","budget":2000000}`

		// Above default without step-up -> 403 and writer not called.
		_, autoNoStep, hNoStep := newHandlerWith(false, nil)
		rec403 := post(hNoStep, aboveBody, validKey)
		if rec403.Code != http.StatusForbidden || strings.TrimSpace(rec403.Body.String()) != `{"error":"sign in again"}` {
			t.Fatalf("above default without step-up = %d %s, want 403 sign in again", rec403.Code, rec403.Body.String())
		}
		if autoNoStep.calls != 0 {
			t.Fatalf("OpenAuto calls = %d, want 0", autoNoStep.calls)
		}

		// Input errors answer before step-up: a repo or an unknown tool class above default gets 400, not 403.
		for _, body := range []string{
			`{"goal":"Big repo","auto_run":true,"agent_id":"` + validAgent + `","budget":3000000,"repo":"upmo-ai/upmo"}`,
			`{"goal":"Big repo","auto_run":true,"agent_id":"` + validAgent + `","budget":3000000,"repo":"upmo-ai/upmo","tool_classes":["bogus"]}`,
		} {
			rec := post(hNoStep, body, validKey)
			if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != `{"error":"auto_run cannot use a sandbox yet"}` {
				t.Fatalf("%s without step-up = %d %s, want 400 sandbox", body, rec.Code, rec.Body.String())
			}
		}

		// At default without step-up -> 201.
		recDefault := post(hNoStep, atDefaultBody, validKey)
		if recDefault.Code != http.StatusCreated {
			t.Fatalf("at default without step-up = %d %s, want 201", recDefault.Code, recDefault.Body.String())
		}

		// Replay of above-default open without step-up -> 200 without calling OpenAuto.
		// The literal bytes of the stored digest format: a format change fails this replay.
		sum := sha256.Sum256([]byte(`{"auto_run":true,"goal":"Big budget","agent_id":"` + validAgent + `","budget":3000000}`))
		digest := hex.EncodeToString(sum[:])
		_, autoReplay, hReplay := newHandlerWith(false, func(context.Context, app.Access, string) (bool, string, app.TaskView, error) {
			return true, digest, app.TaskView{TaskSummary: app.TaskSummary{
				ID: taskID, Title: "Big budget", State: domain.Planning, Status: domain.ShownWorking,
				Phase: domain.Planning, BudgetMicroUSD: 3_000_000, RunnerOwned: true, AgentID: validAgent,
				RunState: domain.RunAdmitted, CanControl: true,
			}}, nil
		})
		recReplay := post(hReplay, aboveBody, validKey)
		if recReplay.Code != http.StatusOK || autoReplay.calls != 0 {
			t.Fatalf("replay above default without step-up = %d calls=%d body=%s", recReplay.Code, autoReplay.calls, recReplay.Body.String())
		}
	})
}

type fakeFindings struct {
	calls   int
	taskID  string
	seq     int
	finding domain.ReviewFinding
}

func (f *fakeFindings) AcceptFinding(_ context.Context, _ app.Access, taskID string, seq int) (domain.ReviewFinding, error) {
	f.calls++
	f.taskID, f.seq = taskID, seq
	return f.finding, nil
}

func TestAcceptFindingRoute(t *testing.T) {
	const person = "018f3b2c-7a10-7c4a-8e11-111111111111"
	digest := strings.Repeat("a", 64)
	accept := func(findings app.FindingBook, body string) (int, string) {
		t.Helper()
		book := &fakeBook{}
		mux := http.NewServeMux()
		Handler{
			StepUp:   func(*http.Request) bool { return true },
			Book:     book,
			List:     book,
			View:     book,
			Findings: findings,
			Access: func(*http.Request) (app.Access, bool) {
				return app.Access{UserID: person, Allow: "task:view,task:edit"}, true
			},
		}.Mount(mux, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/findings/1/accept", strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}

	if code, body := accept(nil, ""); code != http.StatusInternalServerError || body != `{"error":"task"}` {
		t.Fatalf("accept with no finding book = %d %s, want 500 task", code, body)
	}

	findings := &fakeFindings{finding: domain.ReviewFinding{
		Seq: 1, Unit: 1, Criterion: 1, Title: "Source data missing", Detail: "no ledger", Evidence: "worker detail",
		Blocking: true, State: domain.FindingAccepted, Round: 3, SettledBy: person, PlanDigest: digest,
	}}
	want := `{"seq":1,"unit":1,"criterion":1,"title":"Source data missing","detail":"no ledger","evidence":"worker detail","blocking":true,"state":"accepted","round":3,"settled_by":"` + person + `","plan_digest":"` + digest + `"}`
	if code, body := accept(findings, "{not-json"); code != http.StatusOK || body != want {
		t.Fatalf("accept with a non-JSON body = %d %s, want 200 %s", code, body, want)
	}
	if findings.calls != 1 || findings.taskID != taskID || findings.seq != 1 {
		t.Fatalf("book calls %d task %q seq %d, want 1 call for %s seq 1", findings.calls, findings.taskID, findings.seq, taskID)
	}
}
