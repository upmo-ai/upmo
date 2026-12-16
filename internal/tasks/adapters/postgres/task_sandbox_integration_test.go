//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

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
	return r
}

// step runs one turn whose model calls tool with args, and returns the
// request body the gateway got.
func (r *sandboxRig) step(t *testing.T, tool, args string) []byte {
	t.Helper()
	r.seq++
	r.replies <- fmt.Sprintf(`{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"tool_calls":[{"id":"call-%d","name":%q,"arguments":%s}]}}`, r.seq, tool, args)
	if err := r.worker.RunTaskTurn(context.Background(), taskJob(r.task, r.run, r.seq, time.Now())); err != nil {
		t.Fatalf("turn %d (%s): %v", r.seq, tool, err)
	}
	select {
	case body := <-r.requests:
		return body
	default:
		t.Fatalf("turn %d (%s) never reached the gateway", r.seq, tool)
		return nil
	}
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
