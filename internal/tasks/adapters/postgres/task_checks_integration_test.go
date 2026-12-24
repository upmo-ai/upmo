//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/sandboxdfake"
)

// existsArgs is the core exists check for target.
func existsArgs(target string) []string {
	return []string{"sh", "-c", `test -e "./$1"`, "exists", target}
}

// digestScript is the workspace digest a command check runs before and after.
const digestScript = `find . -path ./.git -prune -o -printf '%p %s %T@\n' | LC_ALL=C sort | sha256sum`

func digestArgs() []string { return []string{"sh", "-c", digestScript} }

// replyDigests answers the n-th workspace digest with outs[n], the last one
// after that; every other command prints nothing.
func replyDigests(r *sandboxRig, outs ...string) {
	n := 0
	r.sandboxd.Reply = func(args []string) string {
		if !slices.Equal(args, digestArgs()) {
			return ""
		}
		out := outs[min(n, len(outs)-1)]
		n++
		return out
	}
}

var (
	makeCheck  = domain.Criterion{Text: "Checks pass", Kind: domain.CheckCommand, Target: "make check"}
	reportFile = domain.Criterion{Text: "Report exists", Kind: domain.CheckExists, Target: "report.csv"}
)

// storedRig is a Verifying task whose one exists criterion from source is
// stored with SavePlan after edit, bypassing AcceptPlan.
func storedRig(t *testing.T, classes []string, source domain.CriterionSource, edit func(*domain.Criterion)) *sandboxRig {
	t.Helper()
	r := newSandboxRig(t, domain.Working, classes)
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

// brakeRow is the task's stalls:failures:replanned:last_gap.
func brakeRow(t *testing.T, r *sandboxRig) string {
	t.Helper()
	return taskText(t, r.owner, `SELECT stalls || ':' || failures || ':' || replanned || ':' || last_gap FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID)
}

// wantHeld fails unless the task is Failed with cause unknown.
func wantHeld(t *testing.T, r *sandboxRig) {
	t.Helper()
	if got := taskText(t, r.owner, `SELECT status || ':' || cause FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != "Failed:"+domain.CauseUnknown {
		t.Fatalf("status:cause = %q, want Failed:%s", got, domain.CauseUnknown)
	}
}

// lastHistory is the text of the last message in the run history.
func (r *sandboxRig) lastHistory(t *testing.T) string {
	t.Helper()
	history, err := r.store.LoadHistory(context.Background(), ownerAccess, r.task.ID, r.run.ID)
	if err != nil || len(history) == 0 {
		t.Fatalf("history = %+v, %v", history, err)
	}
	return history[len(history)-1].Text
}

// checkExecs are the commands after the first skip, without the provisioning ones.
func (r *sandboxRig) checkExecs(skip int) []sandboxdfake.Exec {
	return r.sandboxd.Execs()[skip:]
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

func TestPlanCommandCriterionNeedsShell(t *testing.T) {
	const plan = `{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"},{"criterion":2,"text":"Checks pass","kind":"command","target":"make check"}]}]}`
	for _, c := range []struct {
		name    string
		classes []string
		noBoxes bool
		saved   bool
	}{
		{name: "shell", classes: []string{"shell"}, saved: true},
		{name: "file", classes: []string{"file"}},
		{name: "no sandboxd", classes: []string{"shell"}, noBoxes: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSandboxRig(t, domain.Planning, c.classes)
			if c.noBoxes {
				r.worker.Sandboxes = nil
			}
			r.step(t, "submit_plan", plan)
			noSandboxCalls(t, r)
			if !c.saved {
				if got := r.result(t); got != "invalid plan" {
					t.Fatalf("result = %q, want invalid plan", got)
				}
				if got := taskText(t, r.owner, `SELECT plan_digest FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != "" {
					t.Fatalf("plan_digest = %q, want none", got)
				}
				wantStatus(t, r, domain.Planning)
				return
			}
			if got := taskText(t, r.owner, `SELECT plan->'units'->0->'criteria'->1->>'kind' || ':' || (plan->'units'->0->'criteria'->1->>'source') FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != "command:model" {
				t.Fatalf("saved u1c2 = %q, want command:model", got)
			}
			// A shell agent's plan always waits for a person, whatever the preference.
			wantStatus(t, r, domain.NeedsApproval)
			if got := planApprovals(t, r); got != "1:1" {
				t.Fatalf("pending plan approvals:all approvals = %s, want 1:1", got)
			}
		})
	}
}

func TestCoreChecksRunExistsFirst(t *testing.T) {
	for _, c := range []struct{ repo, dir string }{{"", "/scratch"}, {"org/name", "/scratch/repo"}} {
		t.Run(c.dir, func(t *testing.T) {
			ctx := context.Background()
			r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
			r.provision(t, r.task.ID)
			replyDigests(r, "aaa  -")
			if c.repo != "" {
				if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET repo=$2 WHERE id=$1::uuid`, r.task.ID, c.repo); err != nil {
					t.Fatal(err)
				}
			}
			before := len(r.sandboxd.Execs())
			r.quietTurn(t, ctx)
			want := []sandboxdfake.Exec{
				{ID: "box-1", Args: existsArgs("report.csv"), Dir: c.dir, Timeout: 120 * time.Second},
				{ID: "box-1", Args: digestArgs(), Dir: c.dir, Timeout: 30 * time.Second},
				{ID: "box-1", Args: []string{"sh", "-c", "make check"}, Dir: c.dir, Timeout: 120 * time.Second},
				{ID: "box-1", Args: digestArgs(), Dir: c.dir, Timeout: 30 * time.Second},
			}
			if got := r.checkExecs(before); !reflect.DeepEqual(got, want) {
				t.Fatalf("check execs = %+v, want %+v", got, want)
			}
			wantRows(t, r.checkRows(t), "1:1:u1c1:command:pass:0:exit 0", "1:2:u1c2:exists:pass:0:exit 0")
			wantStatus(t, r, domain.Done)
		})
	}
}

func TestCoreChecksFail(t *testing.T) {
	ctx := context.Background()
	t.Run("exists", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
		replyDigests(r, "aaa  -")
		r.sandboxd.FailOn = "report.csv"
		r.quietTurn(t, ctx)
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:pass:0:exit 0", "1:2:u1c2:exists:fail:128:exit 128\nstderr: fatal: no network")
		wantStatus(t, r, domain.Working)
		if got := taskInt(t, r.owner, `SELECT failures FROM tasks.tasks WHERE id=$1::uuid`, r.task.ID); got != 1 {
			t.Fatalf("failures = %d, want 1", got)
		}
		if got := r.lastHistory(t); !strings.Contains(got, "u1c2 fail") {
			t.Fatalf("last history = %q, want u1c2 fail", got)
		}
	})
	t.Run("command", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
		replyDigests(r, "aaa  -")
		r.sandboxd.FailOn = "make check"
		r.quietTurn(t, ctx)
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:fail:128:exit 128\nstderr: fatal: no network", "1:2:u1c2:exists:pass:0:exit 0")
		wantStatus(t, r, domain.Working)
	})
}

func TestModelVerdictForCoreCriterionRefused(t *testing.T) {
	r := coreRig(t, []string{"shell"}, domain.Criterion{Text: "Review source data", Kind: domain.CheckRule}, reportFile)
	r.step(t, "submit_verdict", `{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"reviewed"},{"unit":1,"criterion":2,"verdict":"pass","reason":"it is there"}]}`)
	if got := taskText(t, r.owner, `SELECT body FROM tasks.turns WHERE task_id=$1::uuid AND role='tool' AND tool_name='submit_verdict' ORDER BY seq DESC LIMIT 1`, r.task.ID); got != "invalid verdict" {
		t.Fatalf("verdict result = %q, want invalid verdict", got)
	}
	wantRows(t, r.checkRows(t), "1:1:u1c1:rule:unknown:1:no valid verdict", "1:2:u1c2:exists:pass:0:exit 0")
	wantStatus(t, r, domain.NeedsApproval)
}

func TestCoreChecksWithoutSandboxHold(t *testing.T) {
	for _, c := range []struct {
		name    string
		classes []string
		noBoxes bool
	}{
		{name: "file agent", classes: []string{"file"}},
		{name: "no sandboxd", classes: []string{"shell"}, noBoxes: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := storedRig(t, c.classes, domain.SourcePerson, func(*domain.Criterion) {})
			if c.noBoxes {
				r.worker.Sandboxes = nil
			}
			brake := brakeRow(t, r)
			r.quietTurn(t, context.Background())
			noSandboxCalls(t, r)
			wantRows(t, r.checkRows(t), "1:1:u1c1:exists:unknown:1:no sandbox to run this check")
			wantHeld(t, r)
			if got := brakeRow(t, r); got != brake {
				t.Fatalf("brake = %q, want %q", got, brake)
			}
		})
	}
}

func TestCoreChecksOutOfTime(t *testing.T) {
	t.Run("too late", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
		r.provision(t, r.task.ID)
		before := len(r.sandboxd.Execs())
		r.quietTurn(t, deadline(t, 4*time.Minute+5*time.Second))
		if got := r.checkExecs(before); len(got) != 0 {
			t.Fatalf("check execs = %+v, want none", got)
		}
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:unknown:1:out of time", "1:2:u1c2:exists:unknown:1:out of time")
		wantHeld(t, r)
	})
	t.Run("capped", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
		r.provision(t, r.task.ID)
		replyDigests(r, "aaa  -")
		before := len(r.sandboxd.Execs())
		r.quietTurn(t, deadline(t, 4*time.Minute+40*time.Second))
		execs := r.checkExecs(before)
		if len(execs) != 4 || !slices.Equal(execs[0].Args, existsArgs("report.csv")) || execs[0].Timeout > 40*time.Second || execs[0].Timeout <= 30*time.Second {
			t.Fatalf("check execs = %+v, want the exists check first with a timeout in (30s, 40s]", execs)
		}
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:pass:0:exit 0", "1:2:u1c2:exists:pass:0:exit 0")
	})
}

func TestCoreChecksClaimLost(t *testing.T) {
	ctx := context.Background()
	r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
	r.provision(t, r.task.ID)
	replyDigests(r, "aaa  -")
	before := len(r.sandboxd.Execs())
	entered, open := r.sandboxd.Hold(sandboxdfake.PathExec)
	r.seq++
	done := make(chan error, 1)
	go func() { done <- r.worker.RunTaskTurn(ctx, taskJob(r.task, r.run, r.seq, time.Now())) }()
	<-entered
	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() - interval '1 minute' WHERE id=$1::uuid`, r.task.ID); err != nil {
		close(open)
		t.Fatal(err)
	}
	close(open)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("turn never finished")
	}
	if got := r.checkExecs(before); len(got) != 1 || !slices.Equal(got[0].Args, existsArgs("report.csv")) {
		t.Fatalf("check execs = %+v, want only the exists check", got)
	}
	wantRows(t, r.checkRows(t), "1:1:u1c1:command:unknown:1:the task is no longer running", "1:2:u1c2:exists:pass:0:exit 0")
	wantHeld(t, r)
}

func TestCoreChecksReplacedSandboxReworks(t *testing.T) {
	r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
	r.provision(t, r.task.ID)
	replyDigests(r, "aaa  -")
	r.sandboxd.Forget("box-1")
	brake := brakeRow(t, r)
	before := len(r.sandboxd.Execs())
	r.quietTurn(t, context.Background())
	var ran []string
	for _, exec := range r.checkExecs(before) {
		if slices.Equal(exec.Args, existsArgs("report.csv")) {
			ran = append(ran, exec.ID)
		}
		if slices.Contains(exec.Args, "make check") || slices.Equal(exec.Args, digestArgs()) {
			t.Fatalf("the command check ran after the sandbox was replaced: %+v", exec)
		}
	}
	// The fake records only the Exec it answered, so box-1's not_found is not listed.
	if !slices.Equal(ran, []string{"box-2"}) || r.creates() != 2 {
		t.Fatalf("exists ran on %v with %d creates, want box-2 and 2", ran, r.creates())
	}
	if calls, _, _ := r.sandboxd.Seen(); !slices.Contains(calls, sandboxdfake.PathDestroy) {
		t.Fatalf("calls = %v, want a Destroy of box-1", calls)
	}
	wantRows(t, r.checkRows(t),
		"1:1:u1c1:command:unknown:1:the sandbox was replaced; earlier work is gone",
		"1:2:u1c2:exists:unknown:1:the sandbox was replaced; earlier work is gone")
	wantStatus(t, r, domain.Working)
	if got := brakeRow(t, r); got != brake {
		t.Fatalf("brake = %q, want %q unchanged", got, brake)
	}
	if got, want := r.lastHistory(t), "The task sandbox was replaced during verification. Files and changes from earlier steps are gone. Redo the work, then call task_done again."; got != want {
		t.Fatalf("last history = %q, want %q", got, want)
	}
}

func TestCoreCheckWorkspaceGuard(t *testing.T) {
	ctx := context.Background()
	t.Run("changed", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck)
		replyDigests(r, "aaa  -", "bbb  -")
		r.quietTurn(t, ctx)
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:unknown:1:the check changed the workspace")
		wantHeld(t, r)
	})
	t.Run("same", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck)
		replyDigests(r, "aaa  -", "aaa  -")
		r.quietTurn(t, ctx)
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:pass:0:exit 0")
		wantStatus(t, r, domain.Done)
	})
	t.Run("digest fails", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck)
		replyDigests(r, "aaa  -")
		r.sandboxd.FailOn = digestScript
		r.quietTurn(t, ctx)
		wantRows(t, r.checkRows(t), "1:1:u1c1:command:unknown:1:the workspace could not be compared")
		wantHeld(t, r)
	})
	t.Run("digest command", func(t *testing.T) {
		r := coreRig(t, []string{"shell"}, makeCheck)
		r.provision(t, r.task.ID)
		replyDigests(r, "aaa  -")
		before := len(r.sandboxd.Execs())
		r.quietTurn(t, ctx)
		execs := r.checkExecs(before)
		if len(execs) != 3 {
			t.Fatalf("check execs = %+v, want digest, command, digest", execs)
		}
		for _, exec := range []sandboxdfake.Exec{execs[0], execs[2]} {
			if want := (sandboxdfake.Exec{ID: "box-1", Args: []string{"sh", "-c", "find . -path ./.git -prune -o -printf '%p %s %T@\\n' | LC_ALL=C sort | sha256sum"}, Dir: "/scratch", Timeout: 30 * time.Second}); !reflect.DeepEqual(exec, want) {
				t.Fatalf("digest exec = %+v, want %+v", exec, want)
			}
		}
	})
}

func TestCoreChecksSandboxStartFails(t *testing.T) {
	r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
	r.sandboxd.FailOn = "toolchain"
	r.quietTurn(t, context.Background())
	for _, exec := range r.sandboxd.Execs() {
		if slices.Equal(exec.Args, existsArgs("report.csv")) || slices.Equal(exec.Args, digestArgs()) || slices.Contains(exec.Args, "make check") {
			t.Fatalf("a check ran on a sandbox that could not start: %+v", exec)
		}
	}
	wantRows(t, r.checkRows(t), "1:1:u1c1:command:unknown:1:the sandbox could not start", "1:2:u1c2:exists:unknown:1:the sandbox could not start")
	wantHeld(t, r)
	if n := r.rows(t); n != 0 {
		t.Fatalf("sandbox rows = %d, want none", n)
	}
}

func TestVerifierNoModelCallForCoreOnlyPlan(t *testing.T) {
	ctx := context.Background()
	r := coreRig(t, []string{"shell"}, makeCheck, reportFile)
	replyDigests(r, "aaa  -")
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
		makeCheck,
	)
	replyDigests(r, "aaa  -")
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
	wantRows(t, r.checkRows(t), "1:1:u1c1:rule:pass:0:reviewed", "1:2:u1c2:citation:pass:0:cited", "1:3:u1c3:command:pass:0:exit 0")
	wantStatus(t, r, domain.Done)
}

func TestTemplateAndPersonExistsCheckedByCore(t *testing.T) {
	ctx := context.Background()
	stored := func(t *testing.T, source domain.CriterionSource, edit func(*domain.Criterion)) *sandboxRig {
		t.Helper()
		return storedRig(t, []string{"shell"}, source, edit)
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
