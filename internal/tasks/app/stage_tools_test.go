package app

import (
	"encoding/json"
	"errors"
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
	_, handlers := StageTools(domain.Working, domain.FlowLight, nil)
	arguments, _ := json.Marshal(input)
	out, err := handlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: arguments})
	if err != nil || !out.IsError {
		t.Fatalf("wrong-stage tool result=%+v err=%v", out, err)
	}
	_, workingHandlers := StageTools(domain.Working, domain.FlowLight, nil)
	first, err := workingHandlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{})
	if err != nil || !first.IsError {
		t.Fatalf("wrong-stage submit_plan=%+v err=%v", first, err)
	}
	second, err := workingHandlers["task_done"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{})
	if err != nil || !second.IsError {
		t.Fatalf("second stage tool call=%+v err=%v, want per-turn refusal", second, err)
	}
}
