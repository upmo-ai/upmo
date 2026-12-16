package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/runtime"
)

const (
	// sandboxWait bounds how long one call waits for the task sandbox to be ready.
	sandboxWait = 2 * time.Minute
	// sandboxPoll is how often a waiting call reads the task sandbox row.
	sandboxPoll = 2 * time.Second
	// turnReserve is the turn time every wait and command leaves for the commit.
	turnReserve = 60 * time.Second
	// shellDefault and shellMax bound a shell command; under shellMin left refuses it.
	shellDefault = 120 * time.Second
	shellMax     = 300 * time.Second
	shellMin     = 10 * time.Second
	// sandboxOutputCap caps stdout, stderr and a read file in one result.
	sandboxOutputCap = 32768
)

var (
	errSandboxStarting = errors.New("the sandbox is still starting; try again shortly")
	errSandboxStart    = errors.New("the sandbox could not start")
	errNotRunning      = errors.New("the task is no longer running")
	errSandboxGone     = errors.New("the sandbox is gone")
	errOutOfTime       = errors.New("this step is out of time; continue in the next step")
)

// sandboxReplacedNote leads the result of a call that ran on a re-created sandbox.
const sandboxReplacedNote = "Note: the task sandbox had expired and was replaced with a new one. Files and changes from earlier calls are gone."

// TaskSandboxManager runs a task turn's sandbox tools in the task's own
// sandbox. It creates the sandbox on the first call that needs it, waits
// until any process has marked it ready, and acts only while Live reports
// the turn's claim intact. A sandbox sandboxd no longer has is re-created
// once and the call retried on it. The worker builds one per turn.
type TaskSandboxManager struct {
	Boxes *runtime.TaskSandboxes
	// Repo is the repository the task was opened with, cloned into a new sandbox.
	Repo string
	// Classes are the agent's shell and file classes.
	Classes []runtime.Class
	// Live reports an error once the turn's claim is gone or the task ended.
	Live func(context.Context) error
	// Wait bounds the wait for a ready sandbox; zero is two minutes.
	Wait time.Duration

	task      string
	recreated bool
	replaced  string
}

var (
	_ agentloop.SandboxManager  = (*TaskSandboxManager)(nil)
	_ agentloop.SandboxReplacer = (*TaskSandboxManager)(nil)
)

// EnsureSeat returns the task's ready sandbox, creating it when the task
// holds none. The task is the run's object, never a tool argument.
func (m *TaskSandboxManager) EnsureSeat(ctx context.Context, run *agentloop.RunState) (string, error) {
	if run == nil {
		return "", errSandboxStart
	}
	m.task = run.ObjectID
	if err := m.live(ctx); err != nil {
		return "", err
	}
	return m.seat(ctx)
}

// seat polls the task sandbox row until it is ready, provisioning it once
// when it is missing and dropping it once when its creator is gone.
func (m *TaskSandboxManager) seat(ctx context.Context) (string, error) {
	if !m.Boxes.Ready() {
		return "", errSandboxStart
	}
	wait := m.Wait
	if wait <= 0 {
		wait = sandboxWait
	}
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Add(-turnReserve).Before(deadline) {
		deadline = d.Add(-turnReserve)
	}
	tried, created, dropped := false, false, false
	for {
		st, held, err := m.Boxes.State(ctx, m.task)
		if err != nil {
			return "", errSandboxStart
		}
		switch {
		case held && st.Ready:
			if created {
				// An End may have committed between the first check and the claim.
				if err := m.live(ctx); err != nil {
					_ = m.Boxes.Release(context.WithoutCancel(ctx), m.task)
					return "", err
				}
			}
			return st.SandboxID, nil
		case held && st.Stale && !dropped:
			dropped = true
			if err := m.Boxes.DropStale(ctx, m.task); err != nil {
				return "", errSandboxStart
			}
			continue
		case !held && tried:
			// Its phases failed and released it, or a Release came.
			return "", errSandboxStart
		case !held:
			tried = true
			needed, err := m.Boxes.Provision(ctx, m.task, m.Repo, m.Classes, m.releaseOnFailure)
			switch {
			case errors.Is(err, runtime.ErrAlreadyHeld):
			case err != nil || !needed:
				return "", errSandboxStart
			default:
				created = true
				continue
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			return "", errSandboxStarting
		}
		select {
		case <-ctx.Done():
			return "", errSandboxStarting
		case <-time.After(min(left, sandboxPoll)):
		}
	}
}

// releaseOnFailure is the done of a sandbox this manager provisioned: a
// failed phase releases it, so the row never stays pending after a failure.
func (m *TaskSandboxManager) releaseOnFailure(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	return m.Boxes.Release(ctx, m.task)
}

// recreate replaces a sandbox sandboxd no longer has: once per manager,
// and only while the turn's claim is live. It returns the new seat.
func (m *TaskSandboxManager) recreate(ctx context.Context) (string, error) {
	if m.recreated {
		return "", errSandboxGone
	}
	m.recreated = true
	if err := m.live(ctx); err != nil {
		return "", err
	}
	if err := m.Boxes.Release(ctx, m.task); err != nil {
		return "", errSandboxStart
	}
	seat, err := m.seat(ctx)
	if err != nil {
		return "", err
	}
	m.replaced = seat
	return seat, nil
}

// Replaced reports, once, the seat a call moved to and the note for its result.
func (m *TaskSandboxManager) Replaced() (string, string) {
	seat := m.replaced
	m.replaced = ""
	if seat == "" {
		return "", ""
	}
	return seat, sandboxReplacedNote
}

// Exec runs a command in the sandbox, ending at least turnReserve before
// the turn's deadline, with stdout and stderr each capped.
func (m *TaskSandboxManager) Exec(ctx context.Context, seatID string, cmd agentloop.SandboxCommand) (agentloop.SandboxOutput, error) {
	if err := m.live(ctx); err != nil {
		return agentloop.SandboxOutput{}, err
	}
	if !m.Boxes.Ready() {
		return agentloop.SandboxOutput{}, errSandboxStart
	}
	timeout := cmd.Timeout
	if timeout <= 0 {
		timeout = shellDefault
	}
	timeout = min(timeout, shellMax)
	if d, ok := ctx.Deadline(); ok {
		left := time.Until(d) - turnReserve
		if left < shellMin {
			return agentloop.SandboxOutput{}, errOutOfTime
		}
		timeout = min(timeout, left)
	}
	var stdout, stderr capture
	exit, err := m.Boxes.Provider.Exec(ctx, seatID, runtime.Command{Args: cmd.Args, Dir: cmd.Dir, Timeout: timeout}, func(o runtime.Output) error {
		if o.Stream == "stderr" {
			stderr.add(o.Data)
		} else {
			stdout.add(o.Data)
		}
		return nil
	})
	if errors.Is(err, runtime.ErrNotFound) {
		seat, err := m.recreate(ctx)
		if err != nil {
			return agentloop.SandboxOutput{}, err
		}
		return m.Exec(ctx, seat, cmd)
	}
	if err != nil {
		return agentloop.SandboxOutput{}, err
	}
	return agentloop.SandboxOutput{Stdout: stdout.text(), Stderr: stderr.text(), ExitCode: exit.Code}, nil
}

// ReadFile reads a file in the sandbox, capped.
func (m *TaskSandboxManager) ReadFile(ctx context.Context, seatID, path string) ([]byte, error) {
	if err := m.live(ctx); err != nil {
		return nil, err
	}
	if !m.Boxes.Ready() {
		return nil, errSandboxStart
	}
	data, err := m.Boxes.Provider.ReadFile(ctx, seatID, path)
	if errors.Is(err, runtime.ErrNotFound) {
		seat, err := m.recreate(ctx)
		if err != nil {
			return nil, err
		}
		return m.ReadFile(ctx, seat, path)
	}
	if err != nil {
		return nil, err
	}
	var c capture
	c.add(data)
	return []byte(c.text()), nil
}

// WriteFile writes a file in the sandbox.
func (m *TaskSandboxManager) WriteFile(ctx context.Context, seatID, path string, data []byte) error {
	if err := m.live(ctx); err != nil {
		return err
	}
	if !m.Boxes.Ready() {
		return errSandboxStart
	}
	err := m.Boxes.Provider.WriteFile(ctx, seatID, path, data)
	if errors.Is(err, runtime.ErrNotFound) {
		seat, err := m.recreate(ctx)
		if err != nil {
			return err
		}
		return m.WriteFile(ctx, seat, path, data)
	}
	return err
}

// sandboxClasses are the shell and file classes behind a turn's sandbox
// tools, so a sandbox created for the turn needs one even with no repo.
func sandboxClasses(tools []agentloop.ToolDef) []runtime.Class {
	var classes []runtime.Class
	for _, tool := range tools {
		switch tool.Name {
		case "shell":
			classes = append(classes, runtime.ClassShell)
		case "read_file":
			classes = append(classes, runtime.ClassFile)
		}
	}
	return classes
}

// live fails closed: no Live check, or a failed one, is a task no longer running.
func (m *TaskSandboxManager) live(ctx context.Context) error {
	if m.Live == nil || m.Live(ctx) != nil {
		return errNotRunning
	}
	return nil
}

// capture keeps the first sandboxOutputCap bytes of a stream, one more to
// find a rune boundary, and counts the rest.
type capture struct {
	buf   []byte
	total int
}

func (c *capture) add(data []byte) {
	c.total += len(data)
	if room := sandboxOutputCap + 1 - len(c.buf); room > 0 {
		c.buf = append(c.buf, data[:min(room, len(data))]...)
	}
}

// text is the stream, cut on a rune boundary with a marker when it was capped.
func (c *capture) text() string {
	if c.total <= sandboxOutputCap {
		return string(c.buf)
	}
	cut := sandboxOutputCap
	for cut > 0 && !utf8.RuneStart(c.buf[cut]) {
		cut--
	}
	return string(c.buf[:cut]) + fmt.Sprintf("\n[truncated at %d of %d bytes]", sandboxOutputCap, c.total)
}
