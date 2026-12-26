//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/sandboxdfake"
)

// sandboxRig is a runner task whose worker reaches a fake sandboxd through
// the real client and records the task sandbox in runtime.task_sandboxes.
// Each step scripts one model reply with one tool call and runs one turn.
type sandboxRig struct {
	owner    *pgxpool.Pool
	store    postgres.Store
	task     taskapp.Task
	run      taskapp.Run
	sandboxd *sandboxdfake.Fake
	boxes    *runtime.TaskSandboxes
	worker   postgres.TaskRunWorker
	replies  chan string
	requests chan []byte
	seq      int
}

func newSandboxRig(t *testing.T, status domain.Status, classes []string) *sandboxRig {
	t.Helper()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, status)
	r := &sandboxRig{owner: owner, store: store, task: task, run: run, sandboxd: &sandboxdfake.Fake{}, replies: make(chan string, 1), requests: make(chan []byte, 1)}
	srv := r.sandboxd.Serve(t, sandboxdfake.Key('s'))
	provider, err := runtime.Open(srv.URL, sandboxdfake.Key('s'), true, "")
	if err != nil {
		t.Fatal(err)
	}
	r.boxes = &runtime.TaskSandboxes{Provider: provider, Store: runtime.NewTaskSandboxStore(store.Pool)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.boxes.Wait(ctx)
	})
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		select {
		case reply := <-r.replies:
			r.requests <- body
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, reply)
		default:
			http.Error(w, "unexpected model call", http.StatusBadRequest)
		}
	}))
	t.Cleanup(closeServer)
	r.worker = postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true, classes: classes}, Sandboxes: r.boxes, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 1_000_000}, nil
	}}
	if status != domain.Planning {
		// A task past Planning in this rig had its plan approved by its owner.
		approvePlan(t, r)
	}
	return r
}

// step runs one turn whose model calls tool with args, and returns the
// request body the gateway got.
func (r *sandboxRig) step(t *testing.T, tool, args string) []byte {
	t.Helper()
	body, err := r.stepCtx(t, context.Background(), tool, args)
	if err != nil {
		t.Fatalf("turn %d (%s): %v", r.seq, tool, err)
	}
	return body
}

// stepCtx is step on ctx, returning the turn's error.
func (r *sandboxRig) stepCtx(t *testing.T, ctx context.Context, tool, args string) ([]byte, error) {
	t.Helper()
	return r.turn(t, ctx, toolReply(r.seq+1, tool, args))
}

// toolReply is a model stream line that calls tool with args once.
func toolReply(seq int, tool, args string) string {
	return fmt.Sprintf(`{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"tool_calls":[{"id":"call-%d","name":%q,"arguments":%s}]}}`, seq, tool, args)
}

// start runs step's turn in the background; finish waits for it.
func (r *sandboxRig) start(ctx context.Context, tool, args string) <-chan error {
	r.seq++
	r.replies <- toolReply(r.seq, tool, args)
	job := taskJob(r.task, r.run, r.seq, time.Now())
	done := make(chan error, 1)
	go func() { done <- r.worker.RunTaskTurn(ctx, job) }()
	return done
}

// finish waits for a turn start began and returns its error.
func (r *sandboxRig) finish(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		select {
		case <-r.requests:
		default:
		}
		return err
	case <-time.After(time.Minute):
		t.Fatal("turn never finished")
		return nil
	}
}

// turn runs one turn whose model answers the stream line reply.
func (r *sandboxRig) turn(t *testing.T, ctx context.Context, reply string) ([]byte, error) {
	t.Helper()
	r.seq++
	r.replies <- reply
	err := r.worker.RunTaskTurn(ctx, taskJob(r.task, r.run, r.seq, time.Now()))
	select {
	case body := <-r.requests:
		return body, err
	default:
		t.Fatalf("turn %d never reached the gateway (%v)", r.seq, err)
		return nil, err
	}
}

// toolNames are the tools a gateway request offered, in order.
func toolNames(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tool := range req.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// provision gives taskID a ready sandbox the way OpenTask does, and returns its id.
func (r *sandboxRig) provision(t *testing.T, taskID string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := r.boxes.Provision(ctx, taskID, "", []runtime.Class{runtime.ClassShell}, nil); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		st, held, err := r.boxes.State(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if held && st.Ready {
			return st.SandboxID
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("sandbox never became ready")
	return ""
}

// deadline is a context whose deadline is d away.
func deadline(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// result is the text of the last tool result in the run history.
func (r *sandboxRig) result(t *testing.T) string {
	t.Helper()
	history, err := r.store.LoadHistory(context.Background(), ownerAccess, r.task.ID, r.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == agentloop.RoleTool {
			return history[i].Text
		}
	}
	t.Fatal("no tool result in history")
	return ""
}

// shellStdout is the Stdout of the last shell result.
func (r *sandboxRig) shellStdout(t *testing.T) string {
	t.Helper()
	var out agentloop.SandboxOutput
	if err := json.Unmarshal([]byte(r.result(t)), &out); err != nil {
		t.Fatalf("shell result %q: %v", r.result(t), err)
	}
	return out.Stdout
}

func (r *sandboxRig) rows(t *testing.T) int64 {
	t.Helper()
	return taskInt(t, r.owner, `SELECT count(*) FROM runtime.task_sandboxes WHERE task_id=$1::uuid`, r.task.ID)
}

func (r *sandboxRig) creates() int {
	_, created, _ := r.sandboxd.Seen()
	return len(created)
}

// lastExec is the last command sandboxd ran.
func (r *sandboxRig) lastExec(t *testing.T) sandboxdfake.Exec {
	t.Helper()
	execs := r.sandboxd.Execs()
	if len(execs) == 0 {
		t.Fatal("no exec")
	}
	return execs[len(execs)-1]
}

func TestTaskRunCreatesSandboxOnFirstCall(t *testing.T) {
	r := newSandboxRig(t, domain.Working, []string{"shell", "file"})
	r.sandboxd.Reply = func(args []string) string {
		switch {
		case slices.Equal(args, []string{"sh", "-c", "echo hi"}):
			return "hi\n"
		case slices.Equal(args, []string{"sh", "-c", "big"}):
			return strings.Repeat("x", 40000)
		}
		return ""
	}

	// A turn with no sandbox tool call never reaches sandboxd.
	r.step(t, "task_done", `{"summary":5}`)
	if calls, _, _ := r.sandboxd.Seen(); len(calls) != 0 || r.rows(t) != 0 {
		t.Fatalf("after a stage call: sandboxd calls %v, rows %d", calls, r.rows(t))
	}

	// The first shell call creates the sandbox, waits for ready, then runs.
	r.step(t, "shell", `{"command":"echo hi"}`)
	calls, _, _ := r.sandboxd.Seen()
	want := []string{
		sandboxdfake.PathCreate,
		sandboxdfake.PathWriteFile,
		sandboxdfake.PathExec,
		sandboxdfake.PathExec,
		sandboxdfake.PathReadFile,
		sandboxdfake.PathExec,
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	if got := r.lastExec(t); got.ID != "box-1" || !slices.Equal(got.Args, []string{"sh", "-c", "echo hi"}) || got.Timeout != 120*time.Second {
		t.Fatalf("shell exec = %+v", got)
	}
	if got := r.shellStdout(t); got != "hi\n" {
		t.Fatalf("stdout = %q", got)
	}
	if ready := taskInt(t, r.owner, `SELECT count(*) FROM runtime.task_sandboxes WHERE task_id=$1::uuid AND sandbox_id='box-1' AND ready_at IS NOT NULL`, r.task.ID); ready != 1 {
		t.Fatalf("ready rows = %d, want 1", ready)
	}

	// Later turns reuse it.
	r.step(t, "write_file", `{"path":"notes.txt","content":"kept"}`)
	if got := r.result(t); got != "ok" {
		t.Fatalf("write result = %q", got)
	}
	r.step(t, "read_file", `{"path":"notes.txt"}`)
	if got := r.result(t); got != "kept" {
		t.Fatalf("read result = %q", got)
	}
	r.step(t, "shell", `{"command":"echo hi","timeout_seconds":900}`)
	if got := r.lastExec(t); got.Timeout != 300*time.Second {
		t.Fatalf("capped timeout = %s, want 300s", got.Timeout)
	}
	r.step(t, "shell", `{"command":"big"}`)
	if got, want := r.shellStdout(t), strings.Repeat("x", 32768)+"\n[truncated at 32768 of 40000 bytes]"; got != want {
		t.Fatalf("stdout is %d bytes ending %q", len(got), got[max(0, len(got)-40):])
	}
	if n := r.creates(); n != 1 {
		t.Fatalf("creates = %d, want 1", n)
	}
	if got := taskStatus(t, r.owner, r.task.ID); got != string(domain.Working) {
		t.Fatalf("status = %s, want Working", got)
	}
}

// markerPath is the file provisioning writes in every sandbox.
const markerPath = "/scratch/.upmo-provision"

// noSandboxCalls fails when sandboxd was called or the task holds a sandbox row.
func noSandboxCalls(t *testing.T, r *sandboxRig) {
	t.Helper()
	if calls, _, _ := r.sandboxd.Seen(); len(calls) != 0 || r.rows(t) != 0 {
		t.Fatalf("sandboxd calls %v, rows %d, want none", calls, r.rows(t))
	}
}

func TestTaskRunSandboxToolsByClassAndStage(t *testing.T) {
	// The catalog always offers retrieve_output and find_tool first, then the rest by name.
	base := []string{"retrieve_output", "find_tool", "ask_person", "submit_plan", "task_done"}
	working := []string{"retrieve_output", "find_tool", "ask_person", "await_subtasks", "cancel_subtask", "send_subtask", "spawn_subtask", "submit_plan", "task_done"}
	both := []string{"shell", "file"}
	for _, c := range []struct {
		name    string
		status  domain.Status
		classes []string
		boxes   string
		want    []string
	}{
		{name: "working shell", status: domain.Working, classes: []string{"shell"}, want: []string{"retrieve_output", "find_tool", "ask_person", "await_subtasks", "cancel_subtask", "send_subtask", "shell", "spawn_subtask", "submit_plan", "task_done"}},
		{name: "working file", status: domain.Working, classes: []string{"file"}, want: []string{"retrieve_output", "find_tool", "ask_person", "await_subtasks", "cancel_subtask", "read_file", "send_subtask", "spawn_subtask", "submit_plan", "task_done", "write_file"}},
		{name: "working both", status: domain.Working, classes: both, want: []string{"retrieve_output", "find_tool", "ask_person", "await_subtasks", "cancel_subtask", "read_file", "send_subtask", "shell", "spawn_subtask", "submit_plan", "task_done", "write_file"}},
		{name: "working none", status: domain.Working, want: working},
		{name: "working connector", status: domain.Working, classes: []string{"connector"}, want: working},
		{name: "planning both", status: domain.Planning, classes: both, want: base},
		{name: "verifying both", status: domain.Verifying, classes: both, want: []string{"retrieve_output", "find_tool", "submit_verdict"}},
		{name: "no sandboxes", status: domain.Working, classes: both, boxes: "nil", want: working},
		{name: "no provider", status: domain.Working, classes: both, boxes: "no provider", want: working},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, tool, args := c.status, "task_done", `{"summary":5}`
			if status == domain.Verifying {
				status = domain.Working
			}
			r := newSandboxRig(t, status, c.classes)
			if c.status == domain.Verifying {
				prepareVerifierFixture(t, r.owner, r.store, r.task, true, true)
				tool, args = "submit_verdict", verifierTestPass
			}
			switch c.boxes {
			case "nil":
				r.worker.Sandboxes = nil
			case "no provider":
				r.worker.Sandboxes = &runtime.TaskSandboxes{Store: r.boxes.Store}
			}
			if got := toolNames(t, r.step(t, tool, args)); !slices.Equal(got, c.want) {
				t.Fatalf("tools = %v, want %v", got, c.want)
			}
			noSandboxCalls(t, r)
		})
	}
}

func TestTaskRunRefusesUncatalogedSandboxTool(t *testing.T) {
	for _, c := range []struct {
		name    string
		classes []string
		noBoxes bool
	}{
		{name: "agent without the class"},
		{name: "no sandboxd", classes: []string{"shell", "file"}, noBoxes: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Working, c.classes)
			if c.noBoxes {
				r.worker.Sandboxes = nil
			}
			r.step(t, "shell", `{"command":"echo hi"}`)
			if got := r.result(t); got != "unknown or inactive tool" {
				t.Fatalf("result = %q", got)
			}
			noSandboxCalls(t, r)
		})
	}
}

func TestTaskRunSandboxComesFromTheTask(t *testing.T) {
	r := newSandboxRig(t, domain.Working, []string{"shell"})
	const other = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb01"
	otherBox := r.provision(t, other)
	r.step(t, "shell", fmt.Sprintf(`{"command":"echo hi","sandbox_id":%q,"task_id":%q}`, otherBox, other))
	if got := r.lastExec(t); got.ID != "box-2" || !slices.Equal(got.Args, []string{"sh", "-c", "echo hi"}) {
		t.Fatalf("shell exec = %+v, want echo hi on box-2", got)
	}
	for _, exec := range r.sandboxd.Execs() {
		if exec.ID == otherBox && slices.Contains(exec.Args, "echo hi") {
			t.Fatalf("the model's command ran in the other task's sandbox: %+v", exec)
		}
	}
	if got := taskText(t, r.owner, `SELECT sandbox_id FROM runtime.task_sandboxes WHERE task_id=$1::uuid`, other); got != otherBox {
		t.Fatalf("other task's sandbox = %q, want %q", got, otherBox)
	}
	if got := taskText(t, r.owner, `SELECT sandbox_id FROM runtime.task_sandboxes WHERE task_id=$1::uuid`, r.task.ID); got != "box-2" {
		t.Fatalf("task's sandbox = %q, want box-2", got)
	}
	if _, _, destroyed := r.sandboxd.Seen(); len(destroyed) != 0 {
		t.Fatalf("destroyed %v, want none", destroyed)
	}
}

func TestTaskRunSandboxOutputTaints(t *testing.T) {
	for _, c := range []struct {
		tool, args string
		tainted    bool
	}{
		{tool: "shell", args: `{"command":"echo hi"}`, tainted: true},
		{tool: "read_file", args: fmt.Sprintf(`{"path":%q}`, markerPath), tainted: true},
		{tool: "write_file", args: `{"path":"notes.txt","content":"kept"}`},
	} {
		t.Run(c.tool, func(t *testing.T) {
			r := newSandboxRig(t, domain.Working, []string{"shell", "file"})
			r.step(t, c.tool, c.args)
			if got := taskBool(t, r.owner, `SELECT tainted FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != c.tainted {
				t.Fatalf("tainted = %t, want %t (result %q)", got, c.tainted, r.result(t))
			}
		})
	}
}

func TestTaskRunWaitsForReadyAcrossProcesses(t *testing.T) {
	ctx := context.Background()
	// other is a second process provisioning the task's sandbox on the same database.
	other := func(t *testing.T, r *sandboxRig) {
		t.Helper()
		boxes := &runtime.TaskSandboxes{Provider: r.boxes.Provider, Store: r.boxes.Store}
		t.Cleanup(func() {
			wait, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_ = boxes.Wait(wait)
		})
		if _, err := boxes.Provision(ctx, r.task.ID, "", []runtime.Class{runtime.ClassShell}, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("ready later", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		entered, open := r.sandboxd.Hold(sandboxdfake.PathReadFile)
		other(t, r)
		<-entered
		done := r.start(ctx, "shell", `{"command":"echo hi"}`)
		select {
		case err := <-done:
			close(open)
			t.Fatalf("the turn ended before the sandbox was ready: %v", err)
		case <-time.After(3 * time.Second):
		}
		close(open)
		if err := r.finish(t, done); err != nil {
			t.Fatal(err)
		}
		if got := r.lastExec(t); got.ID != "box-1" || !slices.Equal(got.Args, []string{"sh", "-c", "echo hi"}) {
			t.Fatalf("shell exec = %+v, want echo hi on box-1", got)
		}
		if n := r.creates(); n != 1 {
			t.Fatalf("creates = %d, want 1", n)
		}
	})
	t.Run("still starting", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		_, open := r.sandboxd.Hold(sandboxdfake.PathReadFile)
		defer close(open)
		other(t, r)
		if _, err := r.stepCtx(t, deadline(t, 63*time.Second), "shell", `{"command":"echo hi"}`); err != nil {
			t.Fatal(err)
		}
		if got := r.result(t); got != "the sandbox is still starting; try again shortly" {
			t.Fatalf("result = %q", got)
		}
		if n := r.creates(); n != 1 {
			t.Fatalf("creates = %d, want 1", n)
		}
	})
}

func TestTaskRunPhaseFailureIsErrorResult(t *testing.T) {
	r := newSandboxRig(t, domain.Working, []string{"shell"})
	r.sandboxd.FailOn = "toolchain"
	r.step(t, "shell", `{"command":"echo hi"}`)
	if got := r.result(t); got != "the sandbox could not start" {
		t.Fatalf("result = %q", got)
	}
	if _, _, destroyed := r.sandboxd.Seen(); !slices.Equal(destroyed, []string{"box-1"}) || r.rows(t) != 0 {
		t.Fatalf("destroyed %v, rows %d, want [box-1] and none", destroyed, r.rows(t))
	}
	if got := taskStatus(t, r.owner, r.task.ID); got != string(domain.Working) {
		t.Fatalf("status = %s, want Working", got)
	}
}

func TestTaskRunTakesOverStaleRow(t *testing.T) {
	ctx := context.Background()
	pending := func(t *testing.T, r *sandboxRig, expired bool) {
		t.Helper()
		if err := r.boxes.Store.Claim(ctx, r.task.ID, time.Minute, bytes.Repeat([]byte{0x7e}, 32)); err != nil {
			t.Fatal(err)
		}
		if expired {
			if _, err := r.owner.Exec(ctx, `UPDATE runtime.task_sandboxes SET expires_at = now() - interval '1 minute' WHERE task_id = $1::uuid`, r.task.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("expired", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		pending(t, r, true)
		r.step(t, "shell", `{"command":"echo hi"}`)
		if got := r.lastExec(t); got.ID != "box-1" || !slices.Equal(got.Args, []string{"sh", "-c", "echo hi"}) {
			t.Fatalf("shell exec = %+v, want echo hi on box-1", got)
		}
		if n := r.creates(); n != 1 {
			t.Fatalf("creates = %d, want 1", n)
		}
	})
	t.Run("live", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		pending(t, r, false)
		if _, err := r.stepCtx(t, deadline(t, 63*time.Second), "shell", `{"command":"echo hi"}`); err != nil {
			t.Fatal(err)
		}
		if got := r.result(t); got != "the sandbox is still starting; try again shortly" {
			t.Fatalf("result = %q", got)
		}
		if n := r.creates(); n != 0 || r.rows(t) != 1 {
			t.Fatalf("creates = %d, rows %d, want 0 and the pending row", n, r.rows(t))
		}
	})
}

const replacedNote = "Note: the task sandbox had expired and was replaced with a new one. Files and changes from earlier calls are gone."

func TestTaskRunRecreatesExpiredSandbox(t *testing.T) {
	ctx := context.Background()
	r := newSandboxRig(t, domain.Working, []string{"shell", "file"})
	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET repo = 'org/name' WHERE id = $1::uuid`, r.task.ID); err != nil {
		t.Fatal(err)
	}
	r.step(t, "write_file", `{"path":"notes.txt","content":"kept"}`)
	r.sandboxd.Forget("box-1")

	r.step(t, "read_file", `{"path":"notes.txt"}`)
	if got := r.result(t); !strings.HasPrefix(got, replacedNote+"\n") {
		t.Fatalf("result = %q, want the note first", got)
	}
	if n := r.creates(); n != 2 {
		t.Fatalf("creates = %d, want 2", n)
	}
	calls, _, _ := r.sandboxd.Seen()
	if !slices.Contains(calls, sandboxdfake.PathDestroy) {
		t.Fatalf("calls = %v, want a Destroy of box-1", calls)
	}
	cloned := false
	for _, exec := range r.sandboxd.Execs() {
		cloned = cloned || exec.ID == "box-2" && slices.Contains(exec.Args, "https://github.com/org/name.git")
	}
	if !cloned {
		t.Fatalf("box-2 never cloned the task's repo: %+v", r.sandboxd.Execs())
	}
	if got := taskText(t, r.owner, `SELECT sandbox_id FROM runtime.task_sandboxes WHERE task_id=$1::uuid`, r.task.ID); got != "box-2" {
		t.Fatalf("task's sandbox = %q, want box-2", got)
	}

	r.sandboxd.Forget("box-2")
	r.step(t, "write_file", `{"path":"notes.txt","content":"again"}`)
	if got := r.result(t); got != replacedNote+"\nok" {
		t.Fatalf("write result = %q", got)
	}
	r.step(t, "read_file", `{"path":"notes.txt"}`)
	if got := r.result(t); got != "again" {
		t.Fatalf("read result = %q, want again with no note", got)
	}
	if n := r.creates(); n != 3 {
		t.Fatalf("creates = %d, want 3", n)
	}
}

func TestTaskRunSecondNotFoundIsError(t *testing.T) {
	r := newSandboxRig(t, domain.Working, []string{"file"})
	r.sandboxd.GoneOn = "gone.txt"
	if _, err := r.stepCtx(t, deadline(t, 75*time.Second), "read_file", `{"path":"gone.txt"}`); err != nil {
		t.Fatal(err)
	}
	if got := r.result(t); got != replacedNote+"\nthe sandbox is gone" {
		t.Fatalf("result = %q", got)
	}
	if n := r.creates(); n != 2 {
		t.Fatalf("creates = %d, want 2", n)
	}
}

// liveManager is the manager a worker builds, on a claim the test holds.
func liveManager(t *testing.T, r *sandboxRig) *postgres.TaskSandboxManager {
	t.Helper()
	claim, err := r.store.ClaimRun(context.Background(), ownerAccess, r.task.ID, r.run.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	return &postgres.TaskSandboxManager{
		Boxes: r.boxes, Classes: []runtime.Class{runtime.ClassShell, runtime.ClassFile},
		Live: func(ctx context.Context) error { return r.store.CheckClaim(ctx, ownerAccess, r.task.ID, claim.Token) },
	}
}

func TestTaskRunNoSandboxAfterEnd(t *testing.T) {
	ctx := context.Background()
	t.Run("ready sandbox", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell", "file"})
		box := r.provision(t, r.task.ID)
		m := liveManager(t, r)
		if _, err := taskapp.EndTask(ctx, r.store, nil, ownerAccess, r.task.ID); err != nil {
			t.Fatal(err)
		}
		before, _, _ := r.sandboxd.Seen()
		_, execErr := m.Exec(ctx, box, agentloop.SandboxCommand{Args: []string{"sh", "-c", "echo hi"}})
		_, readErr := m.ReadFile(ctx, box, markerPath)
		writeErr := m.WriteFile(ctx, box, "notes.txt", []byte("x"))
		for name, err := range map[string]error{"exec": execErr, "read": readErr, "write": writeErr} {
			if err == nil || err.Error() != "the task is no longer running" {
				t.Fatalf("%s after End = %v", name, err)
			}
		}
		if after, _, _ := r.sandboxd.Seen(); len(after) != len(before) {
			t.Fatalf("sandboxd calls after End: %v", after[len(before):])
		}
	})
	t.Run("ended while creating", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell", "file"})
		m := liveManager(t, r)
		entered, open := r.sandboxd.Hold(sandboxdfake.PathCreate)
		seat := make(chan error, 1)
		go func() {
			_, err := m.EnsureSeat(ctx, &agentloop.RunState{ObjectID: r.task.ID})
			seat <- err
		}()
		<-entered
		if _, err := taskapp.EndTask(ctx, r.store, nil, ownerAccess, r.task.ID); err != nil {
			t.Fatal(err)
		}
		close(open)
		if err := <-seat; err == nil || err.Error() != "the task is no longer running" {
			t.Fatalf("EnsureSeat across End = %v", err)
		}
		if _, _, destroyed := r.sandboxd.Seen(); !slices.Equal(destroyed, []string{"box-1"}) || r.rows(t) != 0 {
			t.Fatalf("destroyed %v, rows %d, want [box-1] and none", destroyed, r.rows(t))
		}
	})
}

func TestTaskRunNoRecreateAfterEnd(t *testing.T) {
	ctx := context.Background()
	r := newSandboxRig(t, domain.Working, []string{"shell"})
	r.step(t, "shell", `{"command":"echo hi"}`)
	entered, open := r.sandboxd.Hold(sandboxdfake.PathExec)
	done := r.start(ctx, "shell", `{"command":"echo again"}`)
	<-entered
	if _, err := taskapp.EndTask(ctx, r.store, r.boxes, ownerAccess, r.task.ID); err != nil {
		close(open)
		t.Fatal(err)
	}
	close(open)
	_ = r.finish(t, done) // the ended task fences the turn's commit
	if n := r.creates(); n != 1 {
		t.Fatalf("creates = %d, want 1: a sandbox was re-created after End", n)
	}
	if _, _, destroyed := r.sandboxd.Seen(); !slices.Equal(destroyed, []string{"box-1"}) || r.rows(t) != 0 {
		t.Fatalf("destroyed %v, rows %d, want [box-1] and none", destroyed, r.rows(t))
	}
}

func TestTaskRunSandboxTimeLeft(t *testing.T) {
	r := newSandboxRig(t, domain.Working, []string{"shell"})
	r.step(t, "shell", `{"command":"echo hi"}`)
	if _, err := r.stepCtx(t, deadline(t, 100*time.Second), "shell", `{"command":"echo hi","timeout_seconds":300}`); err != nil {
		t.Fatal(err)
	}
	if got := r.lastExec(t).Timeout; got <= 38*time.Second || got > 40*time.Second {
		t.Fatalf("timeout with 100s left = %s, want 40s", got)
	}
	execs := len(r.sandboxd.Execs())
	if _, err := r.stepCtx(t, deadline(t, 65*time.Second), "shell", `{"command":"echo hi"}`); err != nil {
		t.Fatal(err)
	}
	if got := r.result(t); got != "this step is out of time; continue in the next step" {
		t.Fatalf("result = %q", got)
	}
	if got := len(r.sandboxd.Execs()); got != execs {
		t.Fatalf("execs = %d, want %d", got, execs)
	}
}

func TestTaskRunReleasesWhenTheTaskEnds(t *testing.T) {
	ctx := context.Background()
	turn := func(t *testing.T, r *sandboxRig) error {
		t.Helper()
		return r.worker.RunTaskTurn(ctx, taskJob(r.task, r.run, 1, time.Now()))
	}
	for _, c := range []struct {
		name   string
		status domain.Status
		end    func(t *testing.T, r *sandboxRig)
	}{
		{name: "done", status: domain.Done, end: func(t *testing.T, r *sandboxRig) {
			prepareVerifierFixture(t, r.owner, r.store, r.task, true, true)
			r.step(t, "submit_verdict", verifierTestPass)
		}},
		{name: "failed", status: domain.Failed, end: func(t *testing.T, r *sandboxRig) {
			r.worker.Agents = behaviorAgents{canUse: true}
			if err := turn(t, r); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "snooze cap", status: domain.Failed, end: func(t *testing.T, r *sandboxRig) {
			r.worker.ResolveModel = func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{}, errors.New("missing route")
			}
			for n := range taskapp.MaxSnoozes {
				if err := turn(t, r); err == nil || r.rows(t) != 1 {
					t.Fatalf("snooze %d = %v, rows %d, want a snooze and the sandbox kept", n+1, err, r.rows(t))
				}
			}
			if err := turn(t, r); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "lost access", status: domain.Failed, end: func(t *testing.T, r *sandboxRig) {
			if _, err := r.owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
				t.Fatal(err)
			}
			if err := turn(t, r); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "end", status: domain.Working, end: func(t *testing.T, r *sandboxRig) {
			if _, err := taskapp.EndTask(ctx, r.store, r.boxes, ownerAccess, r.task.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Working, []string{"shell"})
			box := r.provision(t, r.task.ID)
			c.end(t, r)
			if got := taskStatus(t, r.owner, r.task.ID); got != string(c.status) {
				t.Fatalf("status = %s, want %s", got, c.status)
			}
			if _, _, destroyed := r.sandboxd.Seen(); !slices.Equal(destroyed, []string{box}) || r.rows(t) != 0 {
				t.Fatalf("destroyed %v, rows %d, want [%s] and none", destroyed, r.rows(t), box)
			}
		})
	}
}

func TestTaskRunKeepsSandboxWhilePaused(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		pause func(t *testing.T, r *sandboxRig)
	}{
		{name: "budget", pause: func(t *testing.T, r *sandboxRig) {
			r.worker.ResolveModel = func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: gateway.PlanMetered, EstimateRate: 1_000_000_000_000_000, ContextWindow: 1_000_000}, nil
			}
			if err := r.worker.RunTaskTurn(ctx, taskJob(r.task, r.run, 1, time.Now())); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "limit", pause: func(t *testing.T, r *sandboxRig) {
			if _, err := r.turn(t, ctx, `{"error":{"failure_class":"limit_reached","message":"blocked"}}`); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Working, []string{"shell"})
			r.provision(t, r.task.ID)
			c.pause(t, r)
			if !taskBool(t, r.owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID) {
				t.Fatal("task not paused")
			}
			if _, _, destroyed := r.sandboxd.Seen(); len(destroyed) != 0 || r.rows(t) != 1 {
				t.Fatalf("destroyed %v, rows %d, want the sandbox kept", destroyed, r.rows(t))
			}
		})
	}
}

func TestOpenTaskStoresRepo(t *testing.T) {
	ctx := context.Background()
	r := newSandboxRig(t, domain.Working, nil)
	opened, err := taskapp.OpenTask(ctx, r.store, r.boxes, ownerAccess, taskapp.Opening{Goal: "Fix the build", Repo: "org/name"})
	if err != nil {
		t.Fatal(err)
	}
	if got := taskText(t, r.owner, `SELECT repo FROM tasks.tasks WHERE id=$1::uuid`, opened.ID); got != "org/name" {
		t.Fatalf("repo = %q, want org/name", got)
	}
	if got := taskText(t, r.owner, `SELECT repo FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != "" {
		t.Fatalf("repo of a task opened without one = %q, want empty", got)
	}
	count := func() int64 {
		t.Helper()
		return taskInt(t, r.owner, `SELECT count(*) FROM tasks.tasks WHERE owner_user_id=$1::uuid`, ownerUser)
	}
	before := count()
	for _, repo := range []string{" org/name", "not a repo"} {
		if _, err := taskapp.ApplyTransition(ctx, r.store, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Bad repo", Repo: repo}); !errors.Is(err, domain.ErrInput) {
			t.Fatalf("open with repo %q = %v, want ErrInput", repo, err)
		}
	}
	if got := count(); got != before {
		t.Fatalf("tasks = %d, want %d: a refused open wrote a row", got, before)
	}
	for _, role := range []string{"upmo_app", "upmo_runner"} {
		asRole(t, r.owner, role, ownerAccess, false, func(tx pgx.Tx) {
			_, err := tx.Exec(ctx, `UPDATE tasks.tasks SET repo = 'other/repo' WHERE id = $1::uuid`, opened.ID)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("%s UPDATE repo = %v, want 42501", role, err)
			}
		})
	}
}

// Sandbox inputs over their caps are refused before any sandboxd call, so
// their arguments cannot grow the run history past its limit, and the turn
// still commits.
func TestTaskRunCapsSandboxInputs(t *testing.T) {
	for _, c := range []struct {
		name, tool, args, want string
	}{
		{
			name: "write_file content",
			tool: "write_file",
			args: fmt.Sprintf(`{"path":"big.txt","content":%q}`, strings.Repeat("a", 65537)),
			want: "content is too large: at most 65536 bytes per write_file call",
		},
		{
			name: "shell command",
			tool: "shell",
			args: fmt.Sprintf(`{"command":%q}`, strings.Repeat("a", 32769)),
			want: "command is too large: at most 32768 bytes",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Working, []string{"shell", "file"})
			r.step(t, c.tool, c.args)
			if got := r.result(t); got != c.want {
				t.Fatalf("result = %q, want %q", got, c.want)
			}
			noSandboxCalls(t, r)
			if got := taskStatus(t, r.owner, r.task.ID); got != string(domain.Working) {
				t.Fatalf("status = %s, want Working", got)
			}
		})
	}
}
