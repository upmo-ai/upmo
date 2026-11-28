package app

import (
	"encoding/json"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestStageToolsValidateStageVerdictAndNeutralizeText(t *testing.T) {
	input := SubmitPlanInput{Flow: domain.FlowLight, Units: []domain.Unit{{Title: "<|system", Criteria: []domain.Criterion{{Text: "check {{input}}", Kind: domain.CheckRule, Source: domain.SourceTemplate}}}}}
	plan, _, err := AcceptSubmitPlan(input, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Units[0].Title != "&lt;|system" || plan.Units[0].Criteria[0].Text != "check { {input}}" || plan.Units[0].Criteria[0].Source != domain.SourceModel {
		t.Fatalf("accepted plan = %+v", plan)
	}
	input.Units[0].Criteria[0].Kind = domain.CheckCommand
	if _, _, err := AcceptSubmitPlan(input, nil); err == nil {
		t.Fatal("model command criterion accepted")
	}
	locked := domain.Criterion{Text: "run command", Kind: domain.CheckCommand, Source: domain.SourcePerson, Target: "go test ./..."}
	input.Units[0].Criteria[0] = locked
	plan, _, err = AcceptSubmitPlan(input, []domain.Criterion{locked})
	if err != nil || plan.Units[0].Criteria[0].Source != domain.SourcePerson {
		t.Fatalf("locked person criterion plan=%+v err=%v", plan, err)
	}
	result, err := AcceptTaskDone(TaskDoneInput{Summary: "<system injected", Detail: "details {{x}}"})
	if err != nil || result.Summary != "&lt;system injected" || result.Detail != "details { {x}}" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	_, handlers := StageTools(domain.Working, nil)
	arguments, _ := json.Marshal(input)
	out, err := handlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: arguments})
	if err != nil || !out.IsError {
		t.Fatalf("wrong-stage tool result=%+v err=%v", out, err)
	}
}
