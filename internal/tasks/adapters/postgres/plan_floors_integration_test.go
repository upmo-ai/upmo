//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const floorPlan = `{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}]}]}`

// planApprovals is pending:all plan approvals of the task.
func planApprovals(t *testing.T, r *sandboxRig) string {
	t.Helper()
	return taskText(t, r.owner, `SELECT count(*) FILTER (WHERE state = 'pending' AND reason = 'plan' AND tool = 'submit_plan') || ':' || count(*) FROM tasks.approvals WHERE task_id = $1::uuid`, r.task.ID)
}

func TestPlanFloors(t *testing.T) {
	ctx := context.Background()
	impactPlan := strings.Replace(floorPlan, `{"units"`, `{"has_impact":true,"units"`, 1)
	for _, c := range []struct {
		name    string
		pref    string
		classes []string
		noBoxes bool
		budget  int64
		tainted bool
		plan    string
		want    domain.Status
	}{
		{name: "3.a never shell", pref: "never", classes: []string{"shell"}, want: domain.NeedsApproval},
		{name: "3.b never file", pref: "never", classes: []string{"file"}, want: domain.NeedsApproval},
		{name: "3.c never knowledge", pref: "never", classes: []string{"knowledge"}, want: domain.Working},
		{name: "3.d never shell sandboxd not ready", pref: "never", classes: []string{"shell"}, noBoxes: true, want: domain.NeedsApproval},
		{name: "3.e never has_impact no classes", pref: "never", plan: impactPlan, want: domain.NeedsApproval},
		{name: "4.a never budget 2_000_000", pref: "never", budget: domain.DefaultBudget, want: domain.Working},
		{name: "4.a never budget 2_000_001", pref: "never", budget: domain.DefaultBudget + 1, want: domain.NeedsApproval},
		{name: "4.b never tainted row", pref: "never", tainted: true, want: domain.NeedsApproval},
		{name: "5.a risky no floor", pref: "risky", want: domain.Working},
		{name: "5.b always no floor", pref: "always", want: domain.NeedsApproval},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Planning, c.classes)
			if c.noBoxes {
				r.worker.Sandboxes = nil
			}
			budget := c.budget
			if budget == 0 {
				budget = domain.DefaultBudget
			}
			if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET plan_approval = $2, budget = $3, tainted = $4 WHERE id = $1::uuid`, r.task.ID, c.pref, budget, c.tainted); err != nil {
				t.Fatal(err)
			}
			plan := c.plan
			if plan == "" {
				plan = floorPlan
			}
			r.step(t, "submit_plan", plan)
			if got := taskText(t, r.owner, `SELECT (plan_digest <> '')::text FROM tasks.tasks WHERE id = $1::uuid`, r.task.ID); got != "true" {
				t.Fatalf("plan saved = %s, want true", got)
			}
			wantStatus(t, r, c.want)
			want := "0:0"
			if c.want == domain.NeedsApproval {
				want = "1:1"
			}
			if got := planApprovals(t, r); got != want {
				t.Fatalf("pending plan approvals:all approvals = %s, want %s", got, want)
			}
		})
	}

	// The planning turn's commit decides the floors from the row at commit time.
	for _, c := range []struct {
		name    string
		exposed bool
		spent   bool
	}{
		{name: "4.d never untainted row, tainted planning turn", exposed: true},
		{name: "4.e never budget spent when the plan is committed", spent: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Planning, nil)
			claim, err := r.store.ClaimRun(ctx, ownerAccess, r.task.ID, r.run.ID, 1)
			if err != nil {
				t.Fatal(err)
			}
			if c.spent {
				if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET spent = budget - held WHERE id = $1::uuid`, r.task.ID); err != nil {
					t.Fatal(err)
				}
			}
			commit := agentloop.TurnCommit{
				RunID: r.run.ID, ObjectID: r.task.ID, UserID: ownerUser, SeqStart: claim.MsgSeq + 1, Status: agentloop.TurnContinue,
				Exposure: agentloop.ExposureState{Tainted: c.exposed},
				Messages: []agentloop.Message{
					{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "call-1", Name: "submit_plan", Arguments: json.RawMessage(floorPlan)}}},
					{Role: agentloop.RoleTool, ToolID: "call-1", ToolName: "submit_plan", Text: "plan accepted"},
				},
			}
			turnStore := postgres.TaskTurnStore{Store: r.store, Scope: agentloop.AccessScope{UserID: ownerUser, Allow: ownerAccess.Allow, ObjectID: r.task.ID}, ClaimToken: claim.Token}
			if _, err := turnStore.CommitSettledRunnerTurn(ctx, commit); err != nil {
				t.Fatal(err)
			}
			wantStatus(t, r, domain.NeedsApproval)
			if got := planApprovals(t, r); got != "1:1" {
				t.Fatalf("pending plan approvals:all approvals = %s, want 1:1", got)
			}
		})
	}
}

// A clean first plan under risky starts work without a person and the run reaches Done.
func TestPlanRiskyFirstPlanRunsToDone(t *testing.T) {
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET plan_approval = 'risky' WHERE id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	step := scriptVerifierTurns(t, store, task, run)
	step("submit_plan", verifierTestPlan, 100)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status after plan = %s, want Working", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.approvals WHERE task_id = $1::uuid`, task.ID); got != 0 {
		t.Fatalf("approvals = %d, want 0", got)
	}
	step("task_done", verifierTestResult, 100)
	step("submit_verdict", verifierVerdict(0), 100)
	if got := taskStatus(t, owner, task.ID); got != string(domain.Done) {
		t.Fatalf("status = %s, want Done", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.approvals WHERE task_id = $1::uuid`, task.ID); got != 0 {
		t.Fatalf("approvals at Done = %d, want 0", got)
	}
}
