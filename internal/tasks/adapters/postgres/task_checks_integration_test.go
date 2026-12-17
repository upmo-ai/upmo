//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// existsArgs is the core exists check for target.
func existsArgs(target string) []string {
	return []string{"sh", "-c", `test -e "./$1"`, "exists", target}
}

// coreRig is a Verifying task with a result and a light plan of criteria.
func coreRig(t *testing.T, classes []string, criteria ...domain.Criterion) *sandboxRig {
	t.Helper()
	r := newSandboxRig(t, domain.Working, classes)
	plan, digest, err := domain.AcceptPlan(domain.FlowLight, []domain.Unit{{Unit: 1, Title: "Plan", Criteria: criteria}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	savePlan(t, r, plan, digest)
	return r
}

// savePlan stores plan as is, then moves the task to Verifying with a result.
func savePlan(t *testing.T, r *sandboxRig, plan domain.TaskPlan, digest string) {
	t.Helper()
	if err := r.store.SavePlan(context.Background(), ownerAccess, r.task.ID, plan, digest); err != nil {
		t.Fatal(err)
	}
	prepareVerifierFixture(t, r.owner, r.store, r.task, false, true)
}

// quietTurn runs one turn that must not reach the gateway: the rig's
// gateway fails any call it was not scripted for.
func (r *sandboxRig) quietTurn(t *testing.T, ctx context.Context) {
	t.Helper()
	r.seq++
	if err := r.worker.RunTaskTurn(ctx, taskJob(r.task, r.run, r.seq, time.Now())); err != nil {
		t.Fatalf("turn %d: %v", r.seq, err)
	}
	select {
	case body := <-r.requests:
		t.Fatalf("turn %d called the model: %s", r.seq, body)
	default:
	}
}

// checkRows are the task's checks as batch:seq:name:kind:verdict:code:excerpt.
func (r *sandboxRig) checkRows(t *testing.T) []string {
	t.Helper()
	rows, err := r.owner.Query(context.Background(), `SELECT batch, seq, name, kind, verdict, code, excerpt FROM tasks.checks WHERE task_id=$1::uuid ORDER BY batch, seq`, r.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var batch, seq, code int
		var name, kind, verdict, excerpt string
		if err := rows.Scan(&batch, &seq, &name, &kind, &verdict, &code, &excerpt); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%d:%d:%s:%s:%s:%d:%s", batch, seq, name, kind, verdict, code, excerpt))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantRows(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("checks = %q, want %q", got, want)
	}
}

func wantStatus(t *testing.T, r *sandboxRig, want domain.Status) {
	t.Helper()
	if got := taskStatus(t, r.owner, r.task.ID); got != string(want) {
		t.Fatalf("status = %s, want %s", got, want)
	}
}

func TestCommitRefusesCommandPlanWithoutCanRun(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	arguments := json.RawMessage(`{"units":[{"title":"Plan","criteria":[{"text":"Rule holds","kind":"rule"},{"text":"Checks pass","kind":"command","target":"make check"}]}]}`)
	commit := agentloop.TurnCommit{
		RunID: run.ID, ObjectID: task.ID, UserID: ownerUser, SeqStart: claim.MsgSeq + 1, Status: agentloop.TurnContinue,
		Messages: []agentloop.Message{
			{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "call-1", Name: "submit_plan", Arguments: arguments}}},
			{Role: agentloop.RoleTool, ToolID: "call-1", ToolName: "submit_plan", Text: "plan accepted"},
		},
	}
	turnStore := postgres.TaskTurnStore{Store: store, Scope: agentloop.AccessScope{UserID: ownerUser, Allow: ownerAccess.Allow, ObjectID: task.ID}, ClaimToken: claim.Token}
	if _, err := turnStore.CommitSettledRunnerTurn(ctx, commit); !errors.Is(err, domain.ErrPlan) {
		t.Fatalf("commit without CanRun = %v, want ErrPlan", err)
	}
	if got := taskText(t, owner, `SELECT plan_digest FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != "" {
		t.Fatalf("plan_digest = %q, want none saved", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.turns WHERE task_id=$1::uuid`, task.ID); got != 0 {
		t.Fatalf("turn rows = %d, want 0", got)
	}
	turnStore.CanRun = true
	if _, err := turnStore.CommitSettledRunnerTurn(ctx, commit); err != nil {
		t.Fatalf("commit with CanRun = %v", err)
	}
	if got := taskText(t, owner, `SELECT plan->'units'->0->'criteria'->1->>'source' FROM tasks.tasks WHERE id=$1::uuid`, task.ID); got != "model" {
		t.Fatalf("saved command criterion source = %q, want model", got)
	}
}

func TestCoreChecksRunExistsFirst(t *testing.T) {
	exists := domain.Criterion{Text: "Report exists", Kind: domain.CheckExists, Target: "report.csv"}
	for _, c := range []struct{ repo, dir string }{{"", "/scratch"}, {"org/name", "/scratch/repo"}} {
		t.Run(c.dir, func(t *testing.T) {
			ctx := context.Background()
			r := coreRig(t, []string{"shell"}, exists)
			r.provision(t, r.task.ID)
			if c.repo != "" {
				if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET repo=$2 WHERE id=$1::uuid`, r.task.ID, c.repo); err != nil {
					t.Fatal(err)
				}
			}
			before := len(r.sandboxd.Execs())
			r.quietTurn(t, ctx)
			execs := r.sandboxd.Execs()[before:]
			if len(execs) != 1 || execs[0].ID != "box-1" || !slices.Equal(execs[0].Args, existsArgs("report.csv")) || execs[0].Dir != c.dir || execs[0].Timeout != 120*time.Second {
				t.Fatalf("check execs = %+v, want the exists check in %s", execs, c.dir)
			}
			wantRows(t, r.checkRows(t), "1:1:u1c1:exists:pass:0:exit 0")
			wantStatus(t, r, domain.Done)
		})
	}
}

func TestVerifierNoModelCallForCoreOnlyPlan(t *testing.T) {
	ctx := context.Background()
	r := coreRig(t, []string{"shell"}, domain.Criterion{Text: "Report exists", Kind: domain.CheckExists, Target: "report.csv"})
	seq := taskInt(t, r.owner, `SELECT turn_seq FROM tasks.runs WHERE id=$1::uuid`, r.run.ID)
	spent := taskInt(t, r.owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID)
	r.quietTurn(t, ctx)
	wantStatus(t, r, domain.Done)
	if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.turns WHERE task_id=$1::uuid`, r.task.ID); got != 0 {
		t.Fatalf("turn rows = %d, want 0", got)
	}
	if got := taskInt(t, r.owner, `SELECT turn_seq FROM tasks.runs WHERE id=$1::uuid`, r.run.ID); got != seq+1 {
		t.Fatalf("turn_seq = %d, want %d", got, seq+1)
	}
	if got := taskInt(t, r.owner, `SELECT spent FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != spent {
		t.Fatalf("spent = %d, want %d", got, spent)
	}
	if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.settlements WHERE task_id=$1::uuid AND amount=0`, r.task.ID); got != 1 {
		t.Fatalf("zero settlements = %d, want 1", got)
	}
}

func TestVerifierPromptListsOnlyRuleAndCitation(t *testing.T) {
	r := coreRig(t, []string{"shell"},
		domain.Criterion{Text: "Review source data", Kind: domain.CheckRule},
		domain.Criterion{Text: "Cite the source", Kind: domain.CheckCitation, Target: "source.pdf"},
		domain.Criterion{Text: "Report exists", Kind: domain.CheckExists, Target: "report.csv"},
	)
	body := r.step(t, "submit_verdict", `{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"reviewed"},{"unit":1,"criterion":2,"verdict":"pass","reason":"cited"}]}`)
	var req struct {
		System   string              `json:"system"`
		Messages []agentloop.Message `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	prompt := "Prepare a report\nu1c1 [rule] Review source data\nu1c2 [citation] Cite the source (target: source.pdf)\nResult:\n" +
		`<untrust source="task-result">{"summary":"complete","detail":"worker detail"}</untrust>`
	if want := []agentloop.Message{{Role: agentloop.RoleUser, Text: prompt}}; !reflect.DeepEqual(req.Messages, want) {
		t.Fatalf("messages = %+v, want %+v", req.Messages, want)
	}
	if want := "You are verifying a task result. Judge each criterion only from the result below. Call submit_verdict once with one verdict per criterion: pass, fail or unknown, and a short reason."; req.System != want {
		t.Fatalf("system = %q", req.System)
	}
	wantRows(t, r.checkRows(t), "1:1:u1c1:rule:pass:0:reviewed", "1:2:u1c2:citation:pass:0:cited", "1:3:u1c3:exists:pass:0:exit 0")
	wantStatus(t, r, domain.Done)
}

func TestTemplateAndPersonExistsCheckedByCore(t *testing.T) {
	ctx := context.Background()
	stored := func(t *testing.T, source domain.CriterionSource, edit func(*domain.Criterion)) *sandboxRig {
		t.Helper()
		r := newSandboxRig(t, domain.Working, []string{"shell"})
		plan, digest, err := domain.AcceptPlan(domain.FlowLight, []domain.Unit{{Unit: 1, Title: "Plan", Criteria: []domain.Criterion{{
			Criterion: 1, Text: "Report exists", Kind: domain.CheckExists, Source: source, Target: "report.csv",
		}}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		edit(&plan.Units[0].Criteria[0])
		savePlan(t, r, plan, digest)
		return r
	}
	t.Run("person with whitespace", func(t *testing.T) {
		r := stored(t, domain.SourcePerson, func(c *domain.Criterion) {
			c.Text = " \t\n\v\f\r\u0085\u00a0Report exists\u00a0\u0085\r\f\v\n\t "
			c.Target = " \t\n\v\f\r\u0085\u00a0report.csv\u00a0\u0085\r\f\v\n\t "
		})
		r.quietTurn(t, ctx)
		if got := r.lastExec(t); !slices.Equal(got.Args, existsArgs("report.csv")) {
			t.Fatalf("exists exec = %+v", got)
		}
		wantStatus(t, r, domain.Done)
	})
	t.Run("template fails", func(t *testing.T) {
		r := stored(t, domain.SourceTemplate, func(*domain.Criterion) {})
		r.sandboxd.FailOn = "report.csv"
		r.quietTurn(t, ctx)
		wantRows(t, r.checkRows(t), "1:1:u1c1:exists:fail:128:exit 128\nstderr: fatal: no network")
		wantStatus(t, r, domain.Working)
	})
	t.Run("stored invalid target", func(t *testing.T) {
		r := stored(t, domain.SourcePerson, func(c *domain.Criterion) { c.Target = "../x" })
		r.quietTurn(t, ctx)
		noSandboxCalls(t, r)
		wantRows(t, r.checkRows(t), "1:1:u1c1:exists:unknown:1:the target is not a valid workspace path")
		wantStatus(t, r, domain.Failed)
		if got := taskText(t, r.owner, `SELECT cause FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != domain.CauseUnknown {
			t.Fatalf("cause = %q, want %q", got, domain.CauseUnknown)
		}
	})
}
