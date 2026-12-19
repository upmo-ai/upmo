package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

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

type SubmitVerdictInput struct {
	Verdicts []VerdictInput `json:"verdicts"`
}

type VerdictInput struct {
	Unit      int            `json:"unit"`
	Criterion int            `json:"criterion"`
	Verdict   domain.Verdict `json:"verdict"`
	Reason    string         `json:"reason"`
}

// AcceptSubmitPlan validates a model plan. canRun reports that the task can
// run exists and command checks (the agent has shell and sandboxd is Ready);
// without it a model may plan only rule and citation criteria.
func AcceptSubmitPlan(input SubmitPlanInput, flow domain.Flow, locked []domain.Criterion, canRun bool) (domain.TaskPlan, string, error) {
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
			if criterion.Source == domain.SourceModel && !ModelJudged(criterion.Kind) && !canRun {
				return domain.TaskPlan{}, "", domain.ErrPlan
			}
		}
	}
	return domain.AcceptPlan(flow, input.Units, locked)
}

func AcceptTaskDone(input TaskDoneInput) (domain.Result, error) {
	return domain.AcceptResult(trustfence.NeutralizeSlot(input.Summary), trustfence.NeutralizeSlot(input.Detail))
}

// ModelJudged reports whether the verifier model judges a criterion kind:
// rule and citation. Core runs exists and command criteria in the sandbox.
func ModelJudged(kind domain.CheckKind) bool {
	return kind == domain.CheckRule || kind == domain.CheckCitation
}

// AcceptVerdict takes one verdict for each rule and citation criterion of
// plan. A verdict for any other pair, exists and command included, refuses
// the whole verdict.
func AcceptVerdict(input SubmitVerdictInput, plan domain.TaskPlan) ([]domain.Check, error) {
	type pair struct{ unit, criterion int }
	verdicts := make(map[pair]VerdictInput, len(input.Verdicts))
	for _, item := range input.Verdicts {
		key := pair{item.Unit, item.Criterion}
		if _, exists := verdicts[key]; exists {
			return nil, domain.ErrPlan
		}
		if item.Verdict != domain.VerdictPass && item.Verdict != domain.VerdictFail && item.Verdict != domain.VerdictUnknown {
			return nil, domain.ErrPlan
		}
		item.Reason = strings.TrimSpace(trustfence.NeutralizeSlot(item.Reason))
		if utf8.RuneCountInString(item.Reason) > domain.CheckExcerptRunes {
			return nil, domain.ErrPlan
		}
		verdicts[key] = item
	}
	checks := make([]domain.Check, 0, len(input.Verdicts))
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			if !ModelJudged(criterion.Kind) {
				continue
			}
			item, ok := verdicts[pair{unit.Unit, criterion.Criterion}]
			if !ok {
				return nil, domain.ErrPlan
			}
			code := 1
			if item.Verdict == domain.VerdictPass {
				code = 0
			}
			checks = append(checks, domain.Check{
				Name: fmt.Sprintf("u%dc%d", unit.Unit, criterion.Criterion), Unit: unit.Unit, Criterion: criterion.Criterion,
				Kind: criterion.Kind, Verdict: item.Verdict, Code: code, Excerpt: item.Reason,
			})
			delete(verdicts, pair{unit.Unit, criterion.Criterion})
		}
	}
	if len(checks) == 0 || len(verdicts) != 0 {
		return nil, domain.ErrPlan
	}
	return checks, nil
}

// Sandbox tool definitions a Working turn gets from the agent's classes:
// "shell" gives shell, "file" gives read_file and write_file. The executor
// runs them in the task sandbox, so they have no direct handler.
var (
	shellTool = agentloop.ToolDef{Name: "shell", Description: "run a shell command in the task sandbox; returns Stdout, Stderr and ExitCode", Schema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","maxLength":32768},"dir":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":300}},"required":["command"]}`), Category: agentloop.CategorySandbox, Op: agentloop.OpChange}
	fileTools = []agentloop.ToolDef{
		{Name: "read_file", Description: "read a file in the task sandbox", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`), Category: agentloop.CategorySandbox, Op: agentloop.OpRead},
		{Name: "write_file", Description: "write a file in the task sandbox", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string","maxLength":65536}},"required":["path","content"]}`), Category: agentloop.CategorySandbox, Op: agentloop.OpChange},
	}
)

// StageTools returns the tools of a turn in status. Only a Working turn
// gets sandbox tools, from classes; planning and verifying ignore them.
func StageTools(status domain.Status, flow domain.Flow, locked []domain.Criterion, plan *domain.TaskPlan, classes []string) ([]agentloop.ToolDef, map[string]agentloop.ToolHandler) {
	called := false
	guard := func() bool {
		if called {
			return false
		}
		called = true
		return true
	}
	if status == domain.Verifying {
		defs := []agentloop.ToolDef{{Name: "submit_verdict", Description: "submit the verification verdict", Schema: json.RawMessage(`{"type":"object","properties":{"verdicts":{"type":"array","items":{"type":"object","properties":{"unit":{"type":"integer"},"criterion":{"type":"integer"},"verdict":{"type":"string","enum":["pass","fail","unknown"]},"reason":{"type":"string"}},"required":["unit","criterion","verdict","reason"]}}},"required":["verdicts"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}}
		handlers := map[string]agentloop.ToolHandler{
			"submit_verdict": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
				if !guard() {
					return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
				}
				if plan == nil {
					return agentloop.ToolResult{Output: "invalid verdict", IsError: true}, nil
				}
				var input SubmitVerdictInput
				if err := json.Unmarshal(call.Arguments, &input); err != nil {
					return agentloop.ToolResult{Output: "invalid verdict", IsError: true}, nil
				}
				if _, err := AcceptVerdict(input, *plan); err != nil {
					return agentloop.ToolResult{Output: "invalid verdict", IsError: true}, nil
				}
				return agentloop.ToolResult{Output: "verdict recorded"}, nil
			},
		}
		return defs, handlers
	}
	defs := []agentloop.ToolDef{
		{Name: "submit_plan", Description: "submit the task plan", Schema: json.RawMessage(`{"type":"object","properties":{"units":{"type":"array"},"has_impact":{"type":"boolean"}},"required":["units"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange},
		{Name: "task_done", Description: "submit the completed task result", Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"},"detail":{"type":"string"}},"required":["summary"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange},
		askPersonTool,
	}
	if status == domain.Working {
		defs = append(defs, spawnSubtaskTool, awaitSubtasksTool, sendSubtaskTool, cancelSubtaskTool)
		if slices.Contains(classes, "shell") {
			defs = append(defs, shellTool)
		}
		if slices.Contains(classes, "file") {
			defs = append(defs, fileTools...)
		}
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
			if _, _, err := AcceptSubmitPlan(input, flow, locked, slices.Contains(classes, "shell")); err != nil {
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
		"ask_person": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
			if status != domain.Planning && status != domain.Working {
				return agentloop.ToolResult{Output: "ask_person is only available while planning or working", IsError: true}, nil
			}
			if _, ok := AskPersonQuestion(call.Arguments); !ok {
				return agentloop.ToolResult{Output: "invalid question", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: AskPersonPlaceholder}, nil
		},
		"spawn_subtask": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
			if status != domain.Working {
				return agentloop.ToolResult{Output: "spawn_subtask is only available while working", IsError: true}, nil
			}
			if _, _, ok := SpawnSubtaskInput(call.Arguments); !ok {
				return agentloop.ToolResult{Output: "invalid subtask", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: SpawnSubtaskPlaceholder}, nil
		},
		"await_subtasks": func(_ context.Context, _ *agentloop.RunState, _ agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
			if status != domain.Working {
				return agentloop.ToolResult{Output: "await_subtasks is only available while working", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: AwaitSubtasksPlaceholder}, nil
		},
		"send_subtask": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
			if status != domain.Working {
				return agentloop.ToolResult{Output: "send_subtask is only available while working", IsError: true}, nil
			}
			if _, _, ok := SendSubtaskInput(call.Arguments); !ok {
				return agentloop.ToolResult{Output: "invalid input", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: SendSubtaskPlaceholder}, nil
		},
		"cancel_subtask": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
			if !guard() {
				return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
			}
			if status != domain.Working {
				return agentloop.ToolResult{Output: "cancel_subtask is only available while working", IsError: true}, nil
			}
			if _, _, ok := CancelSubtaskInput(call.Arguments); !ok {
				return agentloop.ToolResult{Output: "invalid input", IsError: true}, nil
			}
			return agentloop.ToolResult{Output: CancelSubtaskPlaceholder}, nil
		},
	}
	return defs, handlers
}

// SpawnSubtaskPlaceholder is the spawn_subtask result until the turn commits;
// the commit replaces it with the started or refused text.
const SpawnSubtaskPlaceholder = "starting the subtask"

// AwaitSubtasksPlaceholder is the await_subtasks result while subtasks run.
// The run after the wake swaps it for their outcomes.
const AwaitSubtasksPlaceholder = "waiting for subtasks"

var (
	spawnSubtaskTool  = agentloop.ToolDef{Name: "spawn_subtask", Description: "start a subtask that works on its own goal with part of this task's budget", Schema: json.RawMessage(`{"type":"object","properties":{"goal":{"type":"string","maxLength":200},"budget":{"type":"integer","minimum":1,"maximum":1000000000}},"required":["goal","budget"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}
	awaitSubtasksTool = agentloop.ToolDef{Name: "await_subtasks", Description: "wait until every subtask has finished, then get their outcomes", Schema: json.RawMessage(`{"type":"object","properties":{}}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}
)

// SendSubtaskPlaceholder is the send_subtask result until the turn commits;
// the commit replaces it with the sent or refused text.
const SendSubtaskPlaceholder = "sending the message"

// CancelSubtaskPlaceholder is the cancel_subtask result until the turn
// commits; the commit replaces it with the canceled or refused text.
const CancelSubtaskPlaceholder = "canceling the subtask"

var (
	sendSubtaskTool   = agentloop.ToolDef{Name: "send_subtask", Description: "send a message to one of this task's open subtasks; it reads it at its next step", Schema: json.RawMessage(`{"type":"object","properties":{"subtask_id":{"type":"string","format":"uuid"},"message":{"type":"string","maxLength":4000}},"required":["subtask_id","message"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}
	cancelSubtaskTool = agentloop.ToolDef{Name: "cancel_subtask", Description: "cancel one of this task's open subtasks with a short reason", Schema: json.RawMessage(`{"type":"object","properties":{"subtask_id":{"type":"string","format":"uuid"},"reason":{"type":"string","maxLength":200}},"required":["subtask_id","reason"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}
)

// SendSubtaskInput reads a send_subtask call: a canonical subtask id and a
// message of 1 to domain.ChatRunes runes after slot neutralizing.
func SendSubtaskInput(arguments json.RawMessage) (childID, message string, ok bool) {
	return subtaskTextInput(arguments, "message", domain.ChatRunes)
}

// CancelSubtaskInput reads a cancel_subtask call: a canonical subtask id and
// a reason of 1 to domain.CancelReasonRunes runes after slot neutralizing.
func CancelSubtaskInput(arguments json.RawMessage) (childID, reason string, ok bool) {
	return subtaskTextInput(arguments, "reason", domain.CancelReasonRunes)
}

func subtaskTextInput(arguments json.RawMessage, key string, maxRunes int) (string, string, bool) {
	var input map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &input); err != nil {
		return "", "", false
	}
	var id, raw string
	if err := json.Unmarshal(input["subtask_id"], &id); err != nil {
		return "", "", false
	}
	if err := json.Unmarshal(input[key], &raw); err != nil {
		return "", "", false
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return "", "", false
	}
	text := strings.TrimSpace(trustfence.NeutralizeSlot(raw))
	if n := utf8.RuneCountInString(text); n < 1 || n > maxRunes {
		return "", "", false
	}
	return id, text, true
}

// SpawnSubtaskInput reads a spawn_subtask call: a goal Step accepts for a
// new task after slot neutralizing, and an integer budget of 1 to
// domain.TemplateBudgetMax (tasks_budget_check).
func SpawnSubtaskInput(arguments json.RawMessage) (string, int64, bool) {
	var input struct {
		Goal   *string `json:"goal"`
		Budget *int64  `json:"budget"`
	}
	if err := json.Unmarshal(arguments, &input); err != nil || input.Goal == nil || input.Budget == nil {
		return "", 0, false
	}
	if *input.Budget < 1 || *input.Budget > domain.TemplateBudgetMax {
		return "", 0, false
	}
	_, effect, err := domain.Step("", domain.Input{Kind: domain.Open, Goal: trustfence.NeutralizeSlot(*input.Goal), To: domain.Planning})
	if err != nil {
		return "", 0, false
	}
	return effect.Goal, *input.Budget, true
}

// AskPersonPlaceholder is the ask_person result until the owner decides.
// The next run swaps it for the answer.
const AskPersonPlaceholder = "waiting for the task owner's answer"

var askPersonTool = agentloop.ToolDef{Name: "ask_person", Description: "ask the task owner one question and wait for the answer", Schema: json.RawMessage(`{"type":"object","properties":{"question":{"type":"string","maxLength":4000}},"required":["question"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}

// AskPersonQuestion reads the trimmed question of an ask_person call: a
// JSON string of 1 to domain.ChatRunes runes.
func AskPersonQuestion(arguments json.RawMessage) (string, bool) {
	var input struct {
		Question *string `json:"question"`
	}
	if err := json.Unmarshal(arguments, &input); err != nil || input.Question == nil {
		return "", false
	}
	question := strings.TrimSpace(*input.Question)
	if question == "" || utf8.RuneCountInString(question) > domain.ChatRunes {
		return "", false
	}
	return question, true
}
