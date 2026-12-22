package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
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
	Verdicts    []VerdictInput    `json:"verdicts"`
	Resolutions []ResolutionInput `json:"resolutions"`
}

type VerdictInput struct {
	Unit      int            `json:"unit"`
	Criterion int            `json:"criterion"`
	Verdict   domain.Verdict `json:"verdict"`
	Reason    string         `json:"reason"`
	Findings  []FindingInput `json:"findings"`
}

// FindingInput is one reviewer finding on a rule verdict.
type FindingInput struct {
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Evidence string `json:"evidence"`
	Blocking bool   `json:"blocking"`
}

// ResolutionInput says whether one open blocking finding is fixed.
type ResolutionInput struct {
	Seq   int  `json:"seq"`
	Fixed bool `json:"fixed"`
}

// Verdict is an accepted submit_verdict: one check per judged or resolved
// criterion, new findings in plan order, and the resolved finding seqs.
type Verdict struct {
	Checks    []domain.Check
	Findings  []domain.ReviewFinding
	Fixed     []int
	StillOpen []int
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

// AcceptVerdict takes exactly one verdict for each Judge criterion of review
// and one resolution for each Resolve finding. Only a rule verdict may list
// findings: at most domain.FindingsPerCriterion, none on unknown, none
// blocking on pass. Reviewer text is slot-neutralized.
func AcceptVerdict(input SubmitVerdictInput, plan domain.TaskPlan, review Review) (Verdict, error) {
	type pair struct{ unit, criterion int }
	verdicts := make(map[pair]VerdictInput, len(input.Verdicts))
	for _, item := range input.Verdicts {
		key := pair{item.Unit, item.Criterion}
		if _, exists := verdicts[key]; exists {
			return Verdict{}, domain.ErrPlan
		}
		if item.Verdict != domain.VerdictPass && item.Verdict != domain.VerdictFail && item.Verdict != domain.VerdictUnknown {
			return Verdict{}, domain.ErrPlan
		}
		item.Reason = strings.TrimSpace(trustfence.NeutralizeSlot(item.Reason))
		if utf8.RuneCountInString(item.Reason) > domain.CheckExcerptRunes {
			return Verdict{}, domain.ErrPlan
		}
		verdicts[key] = item
	}
	judge := make(map[pair]domain.DueCheck, len(review.Judge))
	for _, due := range review.Judge {
		judge[pair{due.Unit, due.Criterion}] = due
	}
	if len(verdicts) != len(judge) {
		return Verdict{}, domain.ErrPlan
	}
	resolve := make(map[int]domain.ReviewFinding, len(review.Resolve))
	for _, finding := range review.Resolve {
		resolve[finding.Seq] = finding
	}
	fixed := make(map[int]bool, len(input.Resolutions))
	for _, item := range input.Resolutions {
		if _, ok := resolve[item.Seq]; !ok {
			return Verdict{}, domain.ErrPlan
		}
		if _, dup := fixed[item.Seq]; dup {
			return Verdict{}, domain.ErrPlan
		}
		fixed[item.Seq] = item.Fixed
	}
	if len(fixed) != len(resolve) || (len(judge) == 0 && len(resolve) == 0) {
		return Verdict{}, domain.ErrPlan
	}
	var out Verdict
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			key := pair{unit.Unit, criterion.Criterion}
			name := fmt.Sprintf("u%dc%d", unit.Unit, criterion.Criterion)
			if due, ok := judge[key]; ok {
				item, ok := verdicts[key]
				if !ok {
					return Verdict{}, domain.ErrPlan
				}
				findings, err := acceptFindings(item, due.Kind, review.Round)
				if err != nil {
					return Verdict{}, err
				}
				code := 1
				if item.Verdict == domain.VerdictPass {
					code = 0
				}
				out.Checks = append(out.Checks, domain.Check{
					Name: name, Unit: unit.Unit, Criterion: criterion.Criterion,
					Kind: due.Kind, Verdict: item.Verdict, Code: code, Excerpt: item.Reason,
				})
				out.Findings = append(out.Findings, findings...)
				delete(verdicts, key)
				continue
			}
			var open []string
			resolved := false
			for _, finding := range review.Resolve {
				if finding.Unit != unit.Unit || finding.Criterion != criterion.Criterion {
					continue
				}
				resolved = true
				if fixed[finding.Seq] {
					out.Fixed = append(out.Fixed, finding.Seq)
				} else {
					out.StillOpen = append(out.StillOpen, finding.Seq)
					open = append(open, strconv.Itoa(finding.Seq))
				}
			}
			if !resolved {
				continue
			}
			check := domain.Check{Name: name, Unit: unit.Unit, Criterion: criterion.Criterion, Kind: criterion.Kind, Verdict: domain.VerdictPass, Excerpt: "findings fixed"}
			if len(open) > 0 {
				check.Verdict, check.Code, check.Excerpt = domain.VerdictFail, 1, "open findings: "+strings.Join(open, ", ")
			}
			out.Checks = append(out.Checks, check)
		}
	}
	if len(verdicts) != 0 || len(out.Fixed)+len(out.StillOpen) != len(resolve) {
		return Verdict{}, domain.ErrPlan
	}
	slices.Sort(out.Fixed)
	slices.Sort(out.StillOpen)
	return out, nil
}

// acceptFindings checks and neutralizes the findings of one judged verdict.
func acceptFindings(item VerdictInput, kind domain.CheckKind, round int) ([]domain.ReviewFinding, error) {
	if len(item.Findings) == 0 {
		return nil, nil
	}
	if kind != domain.CheckRule || item.Verdict == domain.VerdictUnknown || len(item.Findings) > domain.FindingsPerCriterion {
		return nil, domain.ErrPlan
	}
	out := make([]domain.ReviewFinding, 0, len(item.Findings))
	for _, finding := range item.Findings {
		if finding.Blocking && item.Verdict == domain.VerdictPass {
			return nil, domain.ErrPlan
		}
		title := strings.TrimSpace(trustfence.NeutralizeSlot(finding.Title))
		detail := strings.TrimSpace(trustfence.NeutralizeSlot(finding.Detail))
		evidence := normalizeEvidence(finding.Evidence)
		if n := utf8.RuneCountInString(title); n < 1 || n > domain.UnitTitleRunes {
			return nil, domain.ErrPlan
		}
		if utf8.RuneCountInString(detail) > domain.CheckExcerptRunes || utf8.RuneCountInString(evidence) > domain.CheckExcerptRunes {
			return nil, domain.ErrPlan
		}
		out = append(out, domain.ReviewFinding{
			Unit: item.Unit, Criterion: item.Criterion, Title: title, Detail: detail, Evidence: evidence,
			Blocking: finding.Blocking, State: domain.FindingOpen, Round: max(round, 1),
		})
	}
	return out, nil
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
func StageTools(status domain.Status, flow domain.Flow, locked []domain.Criterion, plan *domain.TaskPlan, classes []string, review *Review) ([]agentloop.ToolDef, map[string]agentloop.ToolHandler) {
	called := false
	guard := func() bool {
		if called {
			return false
		}
		called = true
		return true
	}
	if status == domain.Verifying {
		defs := []agentloop.ToolDef{{Name: "submit_verdict", Description: "submit the verification verdict. A rule verdict may list findings; a blocking finding needs evidence copied exactly from the result, or it is stored as not blocking.", Schema: json.RawMessage(`{"type":"object","properties":{"verdicts":{"type":"array","items":{"type":"object","properties":{"unit":{"type":"integer"},"criterion":{"type":"integer"},"verdict":{"type":"string","enum":["pass","fail","unknown"]},"reason":{"type":"string"},"findings":{"type":"array","maxItems":5,"items":{"type":"object","properties":{"title":{"type":"string","maxLength":200},"detail":{"type":"string","maxLength":4000},"evidence":{"type":"string","maxLength":4000},"blocking":{"type":"boolean"}},"required":["title","evidence","blocking"]}}},"required":["unit","criterion","verdict","reason"]}},"resolutions":{"type":"array","items":{"type":"object","properties":{"seq":{"type":"integer"},"fixed":{"type":"boolean"}},"required":["seq","fixed"]}}},"required":["verdicts"]}`), Category: agentloop.CategoryDirect, Op: agentloop.OpChange}}
		handlers := map[string]agentloop.ToolHandler{
			"submit_verdict": func(_ context.Context, _ *agentloop.RunState, call agentloop.ToolCall) (agentloop.ToolResult, error) {
				if !guard() {
					return agentloop.ToolResult{Output: "only one stage tool call is allowed per turn", IsError: true}, nil
				}
				if plan == nil || review == nil {
					return agentloop.ToolResult{Output: "invalid verdict", IsError: true}, nil
				}
				var input SubmitVerdictInput
				if err := json.Unmarshal(call.Arguments, &input); err != nil {
					return agentloop.ToolResult{Output: "invalid verdict", IsError: true}, nil
				}
				if _, err := AcceptVerdict(input, *plan, *review); err != nil {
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
