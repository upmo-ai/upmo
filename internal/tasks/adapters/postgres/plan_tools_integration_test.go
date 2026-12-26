//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// seedApproval stores one approval on the rig's task, decided unless pending.
func seedApproval(t *testing.T, r *sandboxRig, tool, reason, state string) {
	t.Helper()
	if _, err := r.owner.Exec(context.Background(), `
		INSERT INTO tasks.approvals (task_id, user_id, tool, reason, action, from_status, state, decided_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'Plan', 'Planning', $5, CASE WHEN $5 = 'pending' THEN NULL ELSE now() END)`,
		r.task.ID, ownerUser, tool, reason, state); err != nil {
		t.Fatal(err)
	}
}

// approvePlan is the approved plan a person gave the rig's task.
func approvePlan(t *testing.T, r *sandboxRig) { seedApproval(t, r, "submit_plan", "plan", "approved") }

// dropApprovals removes every approval of the rig's task.
func dropApprovals(t *testing.T, r *sandboxRig) {
	t.Helper()
	if _, err := r.owner.Exec(context.Background(), `DELETE FROM tasks.approvals WHERE task_id = $1::uuid`, r.task.ID); err != nil {
		t.Fatal(err)
	}
}

func TestImpactToolsNeedApprovedPlan(t *testing.T) {
	ctx := context.Background()
	working := []string{"retrieve_output", "find_tool", "ask_person", "await_subtasks", "cancel_subtask", "send_subtask", "spawn_subtask", "submit_plan", "task_done"}
	withShell := []string{"retrieve_output", "find_tool", "ask_person", "await_subtasks", "cancel_subtask", "send_subtask", "shell", "spawn_subtask", "submit_plan", "task_done"}

	for _, c := range []struct {
		name    string
		classes []string
		tool    string
		args    string
	}{
		{name: "6.a shell added after a plan skipped approval", classes: []string{"shell"}, tool: "shell", args: `{"command":"echo hi"}`},
		{name: "6.e file added after a plan skipped approval", classes: []string{"file"}, tool: "write_file", args: `{"path":"notes.txt","content":"x"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Planning, nil)
			r.step(t, "submit_plan", floorPlan)
			wantStatus(t, r, domain.Working)
			r.worker.Agents = behaviorAgents{enabled: true, classes: c.classes}
			if got := toolNames(t, r.step(t, c.tool, c.args)); !slices.Equal(got, working) {
				t.Fatalf("tools = %v, want %v", got, working)
			}
			if got := r.result(t); got != "unknown or inactive tool" {
				t.Fatalf("%s result = %q, want unknown or inactive tool", c.tool, got)
			}
			noSandboxCalls(t, r)
		})
	}

	t.Run("6.b approved plan offers shell", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		dropApprovals(t, r)
		approvePlan(t, r)
		if got := toolNames(t, r.step(t, "task_done", `{"summary":5}`)); !slices.Equal(got, withShell) {
			t.Fatalf("tools = %v, want %v", got, withShell)
		}
	})

	for _, c := range []struct{ name, tool, reason, state string }{
		{name: "6.c denied plan", tool: "submit_plan", reason: "plan", state: "denied"},
		{name: "6.c closed plan", tool: "submit_plan", reason: "plan", state: "closed"},
		{name: "6.c approved question", tool: "ask_person", reason: "question", state: "approved"},
		{name: "6.c approved tool ask", tool: "shell", reason: "ask", state: "approved"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Working, []string{"shell"})
			dropApprovals(t, r)
			seedApproval(t, r, c.tool, c.reason, c.state)
			if got := toolNames(t, r.step(t, "task_done", `{"summary":5}`)); !slices.Equal(got, working) {
				t.Fatalf("tools = %v, want %v", got, working)
			}
			noSandboxCalls(t, r)
		})
	}

	t.Run("6.c pending plan", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		dropApprovals(t, r)
		seedApproval(t, r, "submit_plan", "plan", "pending")
		r.quietTurn(t, ctx)
		noSandboxCalls(t, r)
		wantStatus(t, r, domain.Working)
	})

	t.Run("6.d verifying without an approved plan runs no check", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
		dropApprovals(t, r)
		replyDigests(r, "aaa  -")
		r.quietTurn(t, ctx)
		noSandboxCalls(t, r)
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:unknown:1:no sandbox to run this check", "1:2:u1c2:exists:unknown:1:no sandbox to run this check")
		wantHeld(t, r)
	})

	t.Run("6.f approved-plan read fails", func(t *testing.T) {
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		dropApprovals(t, r)
		approvePlan(t, r)
		if _, err := r.owner.Exec(ctx, `REVOKE SELECT ON tasks.approvals FROM upmo_app`); err != nil {
			t.Fatal(err)
		}
		r.seq++
		r.replies <- toolReply(r.seq, "shell", `{"command":"echo hi"}`)
		err := r.worker.RunTaskTurn(ctx, taskJob(r.task, r.run, r.seq, time.Now()))
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) {
			t.Fatalf("turn = %v, want a snooze", err)
		}
		select {
		case body := <-r.requests:
			t.Fatalf("turn called the model: %s", body)
		default:
		}
		<-r.replies
		noSandboxCalls(t, r)
		wantStatus(t, r, domain.Working)
	})
}
