package app

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

type SubmitPlanInput struct {
	Units     []domain.Unit `json:"units"`
	HasImpact bool          `json:"has_impact"`
}

type TaskDoneInput struct {
	Summary string `json:"summary"`
	Detail  string `json:"detail"`
}

func AcceptSubmitPlan(input SubmitPlanInput, flow domain.Flow, locked []domain.Criterion) (domain.TaskPlan, string, error) {
	used := make([]bool, len(locked))
	for i := range input.Units {
		input.Units[i].Title = trustfence.NeutralizeSlot(input.Units[i].Title)
		for j := range input.Units[i].Criteria {
			criterion := &input.Units[i].Criteria[j]
			criterion.Text = strings.TrimSpace(trustfence.NeutralizeSlot(criterion.Text))
			criterion.Target = strings.TrimSpace(trustfence.NeutralizeSlot(criterion.Target))
			criterion.Digest = ""
			criterion.Source = domain.SourceModel
			for n, want := range locked {
				if criterion.Text == strings.TrimSpace(want.Text) && criterion.Kind == want.Kind && criterion.Target == strings.TrimSpace(want.Target) && (want.Source == domain.SourceTemplate || want.Source == domain.SourcePerson) {
					if used[n] {
						return domain.TaskPlan{}, "", domain.ErrPlan
					}
					used[n] = true
					criterion.Source = want.Source
					break
				}
			}
			if criterion.Source == domain.SourceModel && criterion.Kind != domain.CheckRule && criterion.Kind != domain.CheckCitation {
				return domain.TaskPlan{}, "", domain.ErrPlan
			}
		}
	}
	return domain.AcceptPlan(flow, input.Units, locked)
}

func AcceptTaskDone(input TaskDoneInput) (domain.Result, error) {
	return domain.AcceptResult(trustfence.NeutralizeSlot(input.Summary), trustfence.NeutralizeSlot(input.Detail))
}

func StageTools(status domain.Status, flow domain.Flow, locked []domain.Criterion) ([]agentloop.ToolDef, map[string]agentloop.ToolHandler) {
	defs := []agentloop.ToolDef{
		{Name: "submit_plan", Description: "submit the task plan", Schema: json.RawMessage(`{"type":"object","properties":{"units":{"type":"array"},"has_impact":{"type":"boolean"}},"required":["units"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange},
		{Name: "task_done", Description: "submit the completed task result", Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"},"detail":{"type":"string"}},"required":["summary"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange},
	}
	called := false
	guard := func() bool {
		if called {
			return false
		}
		called = true
		return true
	}
	handlers := map[string]agentloop.ToolHandler{
		"submit_plan": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
			if status != domain.Planning {
				return agentloop.ToolResult{Output: "submit_plan is only available while planning", IsError: true}, nil
			}
			var input SubmitPlanInput
			if err := json.Unmarshal(call.Arguments, &input); err != nil {
				return agentloop.ToolResult{Output: "invalid plan", IsError: true}, nil
			}
			if _, _, err := AcceptSubmitPlan(input, flow, locked); err != nil {
				return agentloop.ToolResult{Output: "invalid plan", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: "plan accepted"}, nil
		},
		"task_done": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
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
