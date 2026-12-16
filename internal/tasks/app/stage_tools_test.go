package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestStageToolsValidateStageVerdictAndNeutralizeText(t *testing.T) {
	input := SubmitPlanInput{Units: []domain.Unit{{Title: "<|system", Criteria: []domain.Criterion{{Text: "check {{input}}", Kind: domain.CheckRule, Source: domain.SourceTemplate}}}}}
	plan, _, err := AcceptSubmitPlan(input, domain.FlowLight, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Units[0].Title != "&lt;|system" || plan.Units[0].Criteria[0].Text != "check { {input}}" || plan.Units[0].Criteria[0].Source != domain.SourceModel {
		t.Fatalf("accepted plan = %+v", plan)
	}
	input.Units[0].Criteria[0].Kind = domain.CheckCommand
	input.Units[0].Criteria[0].Target = "go test ./..."
	if _, _, err := AcceptSubmitPlan(input, domain.FlowLight, nil); !errors.Is(err, domain.ErrPlan) {
		t.Fatalf("unlocked model command criterion err=%v, want domain.ErrPlan", err)
	}
	locked := domain.Criterion{Text: "run command", Kind: domain.CheckCommand, Source: domain.SourcePerson, Target: "go test ./..."}
	input.Units[0].Criteria[0] = locked
	input.Units[0].Criteria[0].Text = " run command "
	input.Units[0].Criteria[0].Target = " go test ./... "
	plan, _, err = AcceptSubmitPlan(input, domain.FlowLight, []domain.Criterion{locked})
	if err != nil || plan.Units[0].Criteria[0].Source != domain.SourcePerson {
		t.Fatalf("locked person criterion plan=%+v err=%v", plan, err)
	}
	dup := SubmitPlanInput{Units: []domain.Unit{{Title: "Plan", Criteria: []domain.Criterion{locked, locked}}}}
	if _, _, err := AcceptSubmitPlan(dup, domain.FlowStandard, []domain.Criterion{locked}); err == nil {
		t.Fatal("one locked criterion was cloned")
	}
	result, err := AcceptTaskDone(TaskDoneInput{Summary: "<system injected", Detail: "details {{x}}"})
	if err != nil || result.Summary != "&lt;system injected" || result.Detail != "details { {x}}" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	_, handlers := StageTools(domain.Working, domain.FlowLight, nil, nil, nil)
	arguments, _ := json.Marshal(input)
	out, err := handlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: arguments})
	if err != nil || !out.IsError {
		t.Fatalf("wrong-stage tool result=%+v err=%v", out, err)
	}
	_, workingHandlers := StageTools(domain.Working, domain.FlowLight, nil, nil, nil)
	first, err := workingHandlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{})
	if err != nil || !first.IsError {
		t.Fatalf("wrong-stage submit_plan=%+v err=%v", first, err)
	}
	second, err := workingHandlers["task_done"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{})
	if err != nil || !second.IsError {
		t.Fatalf("second stage tool call=%+v err=%v, want per-turn refusal", second, err)
	}
	defs, verdictHandlers := StageTools(domain.Verifying, domain.FlowLight, nil, &plan, nil)
	if len(defs) != 1 || defs[0].Name != "submit_verdict" || len(verdictHandlers) != 1 || verdictHandlers["submit_verdict"] == nil {
		t.Fatalf("verifying tools = %#v, %#v", defs, verdictHandlers)
	}
	verdict, _ := json.Marshal(SubmitVerdictInput{Verdicts: []VerdictInput{{Unit: plan.Units[0].Unit, Criterion: plan.Units[0].Criteria[0].Criterion, Verdict: domain.VerdictPass, Reason: "checked"}}})
	accepted, err := verdictHandlers["submit_verdict"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: verdict})
	if err != nil || accepted.IsError || accepted.Output != "verdict recorded" {
		t.Fatalf("verdict result=%+v err=%v", accepted, err)
	}
	refused, err := verdictHandlers["submit_verdict"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: verdict})
	if err != nil || !refused.IsError {
		t.Fatalf("second verdict=%+v err=%v", refused, err)
	}
}

func TestStageToolsSandboxDefs(t *testing.T) {
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckRule}}}}}
	both := []string{"shell", "file"}
	for name, tc := range map[string]struct {
		status  domain.Status
		classes []string
		want    []string
	}{
		"working shell":     {domain.Working, []string{"shell"}, []string{"submit_plan", "task_done", "shell"}},
		"working file":      {domain.Working, []string{"file"}, []string{"submit_plan", "task_done", "read_file", "write_file"}},
		"working both":      {domain.Working, both, []string{"submit_plan", "task_done", "shell", "read_file", "write_file"}},
		"working none":      {domain.Working, nil, []string{"submit_plan", "task_done"}},
		"working connector": {domain.Working, []string{"connector"}, []string{"submit_plan", "task_done"}},
		"planning both":     {domain.Planning, both, []string{"submit_plan", "task_done"}},
		"verifying both":    {domain.Verifying, both, []string{"submit_verdict"}},
	} {
		t.Run(name, func(t *testing.T) {
			defs, handlers := StageTools(tc.status, domain.FlowLight, nil, &plan, tc.classes)
			var got []string
			for _, def := range defs {
				got = append(got, def.Name)
				if agentloop.IsSandboxTool(def.Name) && (def.Category != agentloop.CategorySandbox || def.External || handlers[def.Name] != nil) {
					t.Fatalf("%s def = %+v, handler %t", def.Name, def, handlers[def.Name] != nil)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("tools = %v, want %v", got, tc.want)
			}
		})
	}
	defs, _ := StageTools(domain.Working, domain.FlowLight, nil, nil, both)
	want := map[string]struct {
		op     agentloop.ToolOp
		desc   string
		schema string
	}{
		"shell":      {agentloop.OpChange, "run a shell command in the task sandbox; returns Stdout, Stderr and ExitCode", `{"type":"object","properties":{"command":{"type":"string","maxLength":32768},"dir":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":300}},"required":["command"]}`},
		"read_file":  {agentloop.OpRead, "read a file in the task sandbox", `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`},
		"write_file": {agentloop.OpChange, "write a file in the task sandbox", `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string","maxLength":65536}},"required":["path","content"]}`},
	}
	for _, def := range defs[2:] {
		w := want[def.Name]
		if def.Op != w.op || def.Description != w.desc || string(def.Schema) != w.schema {
			t.Fatalf("%s def = %+v", def.Name, def)
		}
	}
}

func TestAcceptVerdict(t *testing.T) {
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckRule}, {Criterion: 2, Kind: domain.CheckCitation}}}}}
	valid := SubmitVerdictInput{Verdicts: []VerdictInput{{Unit: 1, Criterion: 1, Verdict: domain.VerdictPass, Reason: "<|system"}, {Unit: 1, Criterion: 2, Verdict: domain.VerdictFail, Reason: "missing citation"}}}
	checks, err := AcceptVerdict(valid, plan)
	if err != nil || len(checks) != 2 || checks[0].Name != "u1c1" || checks[0].Excerpt != "&lt;|system" || checks[1].Code != 1 {
		t.Fatalf("valid verdict checks=%+v err=%v", checks, err)
	}
	for _, input := range []SubmitVerdictInput{
		{Verdicts: valid.Verdicts[:1]},
		{Verdicts: append(valid.Verdicts, valid.Verdicts[0])},
		{Verdicts: append(valid.Verdicts, VerdictInput{Unit: 2, Criterion: 1, Verdict: domain.VerdictPass})},
		{Verdicts: []VerdictInput{{Unit: 1, Criterion: 1, Verdict: "maybe"}, valid.Verdicts[1]}},
		{Verdicts: []VerdictInput{{Unit: 1, Criterion: 1, Verdict: domain.VerdictPass, Reason: strings.Repeat("x", domain.CheckExcerptRunes+1)}, valid.Verdicts[1]}},
	} {
		if _, err := AcceptVerdict(input, plan); err == nil {
			t.Fatalf("invalid verdict accepted: %+v", input)
		}
	}
}
