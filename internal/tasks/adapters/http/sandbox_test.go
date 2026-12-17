package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/sandboxdfake"
	"github.com/upmo-ai/upmo/internal/testutil/tasksandbox"
)

// fakeSandboxd is sandboxd at its wire, as cmd/sandboxd answers it.
type fakeSandboxd = sandboxdfake.Fake

// provisionCalls is what a sandbox without a repository is provisioned
// with: the marker, the toolchain check, the probe and the marker read back.
var provisionCalls = []string{
	"/upmo.sandboxd.v1.Runtime/Create",
	"/upmo.sandboxd.v1.Runtime/WriteFile",
	"/upmo.sandboxd.v1.Runtime/Exec",
	"/upmo.sandboxd.v1.Runtime/Exec",
	"/upmo.sandboxd.v1.Runtime/ReadFile",
}

func taskBoxes(t *testing.T, f *fakeSandboxd, key string) *runtime.TaskSandboxes {
	t.Helper()
	srv := f.Serve(t, testKey('s'))
	provider, err := runtime.Open(srv.URL, key, true, "")
	if err != nil {
		t.Fatal(err)
	}
	return &runtime.TaskSandboxes{Provider: provider, Store: &tasksandbox.Memory{}}
}

// settle waits for the provisioning Open left running in the background.
func settle(t *testing.T, boxes *runtime.TaskSandboxes) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := boxes.Wait(ctx); err != nil {
		t.Fatalf("provisioning still running: %v", err)
	}
}

func held(t *testing.T, boxes *runtime.TaskSandboxes) (string, bool) {
	t.Helper()
	id, ok, err := boxes.Held(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return id, ok
}

func sandboxHandler(book *fakeBook, boxes app.Sandboxes) http.Handler {
	mux := http.NewServeMux()
	Handler{
		Book:      book,
		List:      book,
		View:      book,
		Sandboxes: boxes,
		Access: func(*http.Request) (app.Access, bool) {
			return app.Access{UserID: taskID, Allow: "task:create,task:edit"}, true
		},
	}.Mount(mux, nil)
	return mux
}

func post(h http.Handler, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

func TestOpenWithRepoCreatesASignedSandboxAndFailDestroysIt(t *testing.T) {
	sd := &fakeSandboxd{}
	boxes := taskBoxes(t, sd, testKey('s'))
	book := &fakeBook{openID: taskID}
	h := sandboxHandler(book, boxes)

	rec := post(h, "/api/tasks", `{"goal":"Fix the build","repo":"org/name","tool_classes":["shell"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("open status = %d body %s", rec.Code, rec.Body.String())
	}
	settle(t, boxes)
	calls, created, _ := sd.Seen()
	wantCalls := []string{
		"/upmo.sandboxd.v1.Runtime/Create",
		"/upmo.sandboxd.v1.Runtime/Exec", // clone
		"/upmo.sandboxd.v1.Runtime/WriteFile",
		"/upmo.sandboxd.v1.Runtime/Exec", // toolchain
		"/upmo.sandboxd.v1.Runtime/Exec", // probe
		"/upmo.sandboxd.v1.Runtime/Exec", // the clone has a commit
		"/upmo.sandboxd.v1.Runtime/ReadFile",
	}
	if !slices.Equal(calls, wantCalls) || len(created) != 1 {
		t.Fatalf("calls = %v", calls)
	}
	if rec, ok := boxes.Progress(taskID); !ok || rec.Phase != runtime.PhaseReady {
		t.Fatalf("progress = %+v %t", rec, ok)
	}
	if created[0]["task_id"] != taskID || created[0]["tier"] != "container" || created[0]["image"] != runtime.SandboxImage {
		t.Fatalf("create body = %v", created[0])
	}
	if id, ok := held(t, boxes); !ok || id != "box-1" {
		t.Fatalf("held = %q %t", id, ok)
	}

	rec = post(h, "/api/tasks/"+taskID, `{"kind":"fail"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("fail status = %d body %s", rec.Code, rec.Body.String())
	}
	_, _, destroys := sd.Seen()
	if !slices.Equal(destroys, []string{"box-1"}) {
		t.Fatalf("destroys = %v", destroys)
	}
	if _, ok := held(t, boxes); ok {
		t.Fatal("still held after the task failed")
	}
}

func TestOpenWithAShellProvisionsWithoutAClone(t *testing.T) {
	sd := &fakeSandboxd{}
	boxes := taskBoxes(t, sd, testKey('s'))
	book := &fakeBook{openID: taskID}
	rec := post(sandboxHandler(book, boxes), "/api/tasks", `{"goal":"Tidy the notes","tool_classes":["shell"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got["status"] != string(domain.Preparing) {
		t.Fatalf("body = %v %v", got, err)
	}
	settle(t, boxes)
	if calls, _, _ := sd.Seen(); !slices.Equal(calls, provisionCalls) {
		t.Fatalf("calls = %v", calls)
	}
	if progress, ok := boxes.Progress(taskID); !ok || progress.Phase != runtime.PhaseReady {
		t.Fatalf("progress = %+v %t", progress, ok)
	}
}

func TestOpenAnswersBeforeASlowCloneFinishes(t *testing.T) {
	sd := &fakeSandboxd{Gate: make(chan struct{}), Entered: make(chan struct{})}
	boxes := taskBoxes(t, sd, testKey('s'))
	book := &fakeBook{openID: taskID}
	h := sandboxHandler(book, boxes)

	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- post(h, "/api/tasks", `{"goal":"Fix the build","repo":"org/name"}`) }()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-answered:
	case <-time.After(5 * time.Second):
		close(sd.Gate)
		t.Fatal("open waited on the clone")
	}
	<-sd.Entered
	// The clone is still running in sandboxd; Open has already answered.
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusCreated || got["status"] != string(domain.Preparing) {
		t.Fatalf("open = %d %v %v", rec.Code, got, err)
	}
	if progress, ok := boxes.Progress(taskID); !ok || progress.Phase != runtime.PhaseClone {
		t.Fatalf("progress while cloning = %+v %t", progress, ok)
	}
	if id, ok := held(t, boxes); !ok || id != "box-1" {
		t.Fatalf("held while cloning = %q %t", id, ok)
	}

	close(sd.Gate)
	settle(t, boxes)
	if progress, ok := boxes.Progress(taskID); !ok || progress.Phase != runtime.PhaseReady {
		t.Fatalf("progress = %+v %t", progress, ok)
	}
	if len(book.inputs) != 1 {
		t.Fatalf("inputs = %v", book.inputs)
	}
}

func TestOpenWhenACloneFailsFailsTheTaskAndDestroysTheSandbox(t *testing.T) {
	sd := &fakeSandboxd{FailOn: "clone"}
	boxes := taskBoxes(t, sd, testKey('s'))
	book := &fakeBook{openID: taskID}
	rec := post(sandboxHandler(book, boxes), "/api/tasks", `{"goal":"Fix the build","repo":"org/name"}`)
	// Open answers before the clone runs, so the failure comes after.
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != taskID || got["status"] != string(domain.Preparing) {
		t.Fatalf("body = %v", got)
	}
	settle(t, boxes)
	if len(book.inputs) != 2 || book.inputs[1].Kind != domain.Fail {
		t.Fatalf("inputs = %v", book.inputs)
	}
	calls, _, destroys := sd.Seen()
	if !slices.Equal(destroys, []string{"box-1"}) || slices.Contains(calls, "/upmo.sandboxd.v1.Runtime/WriteFile") {
		t.Fatalf("calls = %v destroys = %v", calls, destroys)
	}
	if _, ok := held(t, boxes); ok {
		t.Fatal("held after a failed clone")
	}
	if _, ok := boxes.Progress(taskID); ok {
		t.Fatal("progress kept after release")
	}
}

func TestOpenWithARepoItCannotCloneIsRefused(t *testing.T) {
	sd := &fakeSandboxd{}
	book := &fakeBook{openID: taskID}
	rec := post(sandboxHandler(book, taskBoxes(t, sd, testKey('s'))), "/api/tasks", `{"goal":"Fix the build","repo":"--upload-pack=sh"}`)
	if rec.Code != http.StatusBadRequest || book.calls != 0 || !strings.Contains(rec.Body.String(), "owner/name") {
		t.Fatalf("status = %d calls = %d body %s", rec.Code, book.calls, rec.Body.String())
	}
	if calls, _, _ := sd.Seen(); len(calls) != 0 {
		t.Fatalf("sandboxd called: %v", calls)
	}
}

func TestOpenWithoutASandboxNeedDoesNotCallSandboxd(t *testing.T) {
	sd := &fakeSandboxd{}
	book := &fakeBook{openID: taskID}
	h := sandboxHandler(book, taskBoxes(t, sd, testKey('s')))
	rec := post(h, "/api/tasks", `{"goal":"File the receipts","tool_classes":["connector","knowledge"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	if calls, _, _ := sd.Seen(); len(calls) != 0 {
		t.Fatalf("sandboxd called: %v", calls)
	}
}

func TestOpenWithAnUnknownClassIsRefused(t *testing.T) {
	sd := &fakeSandboxd{}
	book := &fakeBook{openID: taskID}
	h := sandboxHandler(book, taskBoxes(t, sd, testKey('s')))
	rec := post(h, "/api/tasks", `{"goal":"File the receipts","tool_classes":["sideways"]}`)
	if rec.Code != http.StatusBadRequest || book.calls != 0 {
		t.Fatalf("status = %d calls = %d", rec.Code, book.calls)
	}
}

func TestOpenNeedingASandboxWithSandboxdUnsetIsRefused(t *testing.T) {
	for name, boxes := range map[string]app.Sandboxes{
		"no sandboxes": nil,
		"no provider":  &runtime.TaskSandboxes{},
	} {
		t.Run(name, func(t *testing.T) {
			book := &fakeBook{openID: taskID}
			rec := post(sandboxHandler(book, boxes), "/api/tasks", `{"goal":"Fix the build","repo":"org/name"}`)
			if rec.Code != http.StatusServiceUnavailable || book.calls != 0 {
				t.Fatalf("status = %d calls = %d body %s", rec.Code, book.calls, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "none is configured") {
				t.Fatalf("body = %s", rec.Body.String())
			}
		})
	}
}

func TestOpenWhenCreateFailsReturnsTheFailedTask(t *testing.T) {
	sd := &fakeSandboxd{Refuse: http.StatusConflict}
	book := &fakeBook{openID: taskID}
	boxes := taskBoxes(t, sd, testKey('s'))
	rec := post(sandboxHandler(book, boxes), "/api/tasks", `{"goal":"Fix the build","repo":"org/name"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != taskID || got["status"] != string(domain.Failed) || got["error"] == "" {
		t.Fatalf("body = %v", got)
	}
	if len(book.inputs) != 2 || book.inputs[1].Kind != domain.Fail {
		t.Fatalf("inputs = %v", book.inputs)
	}
	if _, ok := held(t, boxes); ok {
		t.Fatal("held after a failed create")
	}
}

func TestOpenWithTheWrongServiceKeyFailsTheTask(t *testing.T) {
	sd := &fakeSandboxd{}
	book := &fakeBook{openID: taskID}
	rec := post(sandboxHandler(book, taskBoxes(t, sd, testKey('x'))), "/api/tasks", `{"goal":"Fix the build","repo":"org/name"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	if calls, _, _ := sd.Seen(); len(calls) != 0 {
		t.Fatalf("unsigned call reached sandboxd: %v", calls)
	}
}

var testKey = sandboxdfake.Key
