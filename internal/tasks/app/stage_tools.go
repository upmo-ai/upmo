package app

import (
	"context"
	"encoding/json"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

type SubmitPlanInput struct {
	Flow  domain.Flow   `json:"flow"`
	Units []domain.Unit `json:"units"`
}

type TaskDoneInput struct {
	Summary string `json:"summary"`
	Detail  string `json:"detail"`
}

func AcceptSubmitPlan(input SubmitPlanInput, locked []domain.Criterion) (domain.TaskPlan, string, error) {
	for i := range input.Units {
		input.Units[i].Title = trustfence.NeutralizeSlot(input.Units[i].Title)
		for j := range input.Units[i].Criteria {
			criterion := &input.Units[i].Criteria[j]
			criterion.Text = trustfence.NeutralizeSlot(criterion.Text)
			criterion.Target = trustfence.NeutralizeSlot(criterion.Target)
			criterion.Digest = ""
			criterion.Source = domain.SourceModel
			lockedMatch := false
			for _, want := range locked {
				if criterion.Text == want.Text && criterion.Kind == want.Kind && criterion.Target == want.Target && (want.Source == domain.SourceTemplate || want.Source == domain.SourcePerson) {
					criterion.Source = want.Source
					lockedMatch = true
					break
				}
			}
			if !lockedMatch && criterion.Kind != domain.CheckRule && criterion.Kind != domain.CheckCitation {
				return domain.TaskPlan{}, "", domain.ErrPlan
			}
		}
	}
	return domain.AcceptPlan(input.Flow, input.Units, locked)
}

func AcceptTaskDone(input TaskDoneInput) (domain.Result, error) {
	return domain.AcceptResult(trustfence.NeutralizeSlot(input.Summary), trustfence.NeutralizeSlot(input.Detail))
}

func StageTools(status domain.Status, locked []domain.Criterion) ([]agentloop.ToolDef, map[string]agentloop.ToolHandler) {
	defs := []agentloop.ToolDef{
		{Name: "submit_plan", Description: "submit the task plan", Schema: json.RawMessage(`{"type":"object","properties":{"flow":{"type":"string"},"units":{"type":"array"}},"required":["units"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange},
		{Name: "task_done", Description: "submit the completed task result", Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"},"detail":{"type":"string"}},"required":["summary"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange},
	}
	handlers := map[string]agentloop.ToolHandler{
		"submit_plan": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if status != domain.Planning {
				return agentloop.ToolResult{Output: "submit_plan is only available while planning", IsError: true}, nil
			}
			var input SubmitPlanInput
			if err := json.Unmarshal(call.Arguments, &input); err != nil {
				return agentloop.ToolResult{Output: "invalid plan", IsError: true}, nil
			}
			if _, _, err := AcceptSubmitPlan(input, locked); err != nil {
				return agentloop.ToolResult{Output: "invalid plan", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: "plan accepted"}, nil
		},
		"task_done": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if status != domain.Working {
				return agentloop.ToolResult{Output: "task_done is only available while working", IsError: true}, nil
			}
			var input TaskDoneInput
			if err := json.Unmarshal(call.Arguments, &input); err != nil {
				return agentloop.ToolResult{Output: "invalid result", IsError: true}, nil
			}
			if _, err := AcceptTaskDone(input); err != nil {
				return agentloop.ToolResult{Output: "invalid result", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: "task completed"}, nil
		},
	}
	return defs, handlers
}
