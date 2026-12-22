package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestStageToolsValidateStageVerdictAndNeutralizeText(t *testing.T) {
	input := SubmitPlanInput{Units: []domain.Unit{{Title: "<|system", Criteria: []domain.Criterion{{Text: "check {{input}}", Kind: domain.CheckRule, Source: domain.SourceTemplate}}}}}
	plan, _, err := AcceptSubmitPlan(input, domain.FlowLight, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Units[0].Title != "&lt;|system" || plan.Units[0].Criteria[0].Text != "check { {input}}" || plan.Units[0].Criteria[0].Source != domain.SourceModel {
		t.Fatalf("accepted plan = %+v", plan)
	}
	input.Units[0].Criteria[0].Kind = domain.CheckCommand
	input.Units[0].Criteria[0].Target = "go test ./..."
	if _, _, err := AcceptSubmitPlan(input, domain.FlowLight, nil, false); !errors.Is(err, domain.ErrPlan) {
		t.Fatalf("unlocked model command criterion err=%v, want domain.ErrPlan", err)
	}
	locked := domain.Criterion{Text: "run command", Kind: domain.CheckCommand, Source: domain.SourcePerson, Target: "go test ./..."}
	input.Units[0].Criteria[0] = locked
	input.Units[0].Criteria[0].Text = " run command "
	input.Units[0].Criteria[0].Target = " go test ./... "
	lockedPlan, _, err := AcceptSubmitPlan(input, domain.FlowLight, []domain.Criterion{locked}, false)
	if err != nil || lockedPlan.Units[0].Criteria[0].Source != domain.SourcePerson {
		t.Fatalf("locked person criterion plan=%+v err=%v", lockedPlan, err)
	}
	dup := SubmitPlanInput{Units: []domain.Unit{{Title: "Plan", Criteria: []domain.Criterion{locked, locked}}}}
	if _, _, err := AcceptSubmitPlan(dup, domain.FlowStandard, []domain.Criterion{locked}, false); err == nil {
		t.Fatal("one locked criterion was cloned")
	}
	result, err := AcceptTaskDone(TaskDoneInput{Summary: "<system injected", Detail: "details {{x}}"})
	if err != nil || result.Summary != "&lt;system injected" || result.Detail != "details { {x}}" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	_, handlers := StageTools(domain.Working, domain.FlowLight, nil, nil, nil, nil)
	arguments, _ := json.Marshal(input)
	out, err := handlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: arguments})
	if err != nil || !out.IsError {
		t.Fatalf("wrong-stage tool result=%+v err=%v", out, err)
	}
	_, workingHandlers := StageTools(domain.Working, domain.FlowLight, nil, nil, nil, nil)
	first, err := workingHandlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{})
	if err != nil || !first.IsError {
		t.Fatalf("wrong-stage submit_plan=%+v err=%v", first, err)
	}
	second, err := workingHandlers["task_done"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{})
	if err != nil || !second.IsError {
		t.Fatalf("second stage tool call=%+v err=%v, want per-turn refusal", second, err)
	}
	review := ReviewScope(plan, nil, nil, nil)
	defs, verdictHandlers := StageTools(domain.Verifying, domain.FlowLight, nil, &plan, nil, &review)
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
		"working shell":     {domain.Working, []string{"shell"}, []string{"submit_plan", "task_done", "ask_person", "spawn_subtask", "await_subtasks", "send_subtask", "cancel_subtask", "shell"}},
		"working file":      {domain.Working, []string{"file"}, []string{"submit_plan", "task_done", "ask_person", "spawn_subtask", "await_subtasks", "send_subtask", "cancel_subtask", "read_file", "write_file"}},
		"working both":      {domain.Working, both, []string{"submit_plan", "task_done", "ask_person", "spawn_subtask", "await_subtasks", "send_subtask", "cancel_subtask", "shell", "read_file", "write_file"}},
		"working none":      {domain.Working, nil, []string{"submit_plan", "task_done", "ask_person", "spawn_subtask", "await_subtasks", "send_subtask", "cancel_subtask"}},
		"working connector": {domain.Working, []string{"connector"}, []string{"submit_plan", "task_done", "ask_person", "spawn_subtask", "await_subtasks", "send_subtask", "cancel_subtask"}},
		"planning both":     {domain.Planning, both, []string{"submit_plan", "task_done", "ask_person"}},
		"verifying both":    {domain.Verifying, both, []string{"submit_verdict"}},
	} {
		t.Run(name, func(t *testing.T) {
			defs, handlers := StageTools(tc.status, domain.FlowLight, nil, &plan, tc.classes, nil)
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
	defs, _ := StageTools(domain.Working, domain.FlowLight, nil, nil, both, nil)
	want := map[string]struct {
		op     agentloop.ToolOp
		desc   string
		schema string
	}{
		"shell":      {agentloop.OpChange, "run a shell command in the task sandbox; returns Stdout, Stderr and ExitCode", `{"type":"object","properties":{"command":{"type":"string","maxLength":32768},"dir":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":300}},"required":["command"]}`},
		"read_file":  {agentloop.OpRead, "read a file in the task sandbox", `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`},
		"write_file": {agentloop.OpChange, "write a file in the task sandbox", `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string","maxLength":65536}},"required":["path","content"]}`},
	}
	for _, def := range defs[7:] {
		w := want[def.Name]
		if def.Op != w.op || def.Description != w.desc || string(def.Schema) != w.schema {
			t.Fatalf("%s def = %+v", def.Name, def)
		}
	}
}

func TestAcceptVerdict(t *testing.T) {
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckRule}, {Criterion: 2, Kind: domain.CheckCitation}}}}}
	valid := SubmitVerdictInput{Verdicts: []VerdictInput{{Unit: 1, Criterion: 1, Verdict: domain.VerdictPass, Reason: "<|system"}, {Unit: 1, Criterion: 2, Verdict: domain.VerdictFail, Reason: "missing citation"}}}
	review := ReviewScope(plan, nil, nil, nil)
	accepted, err := AcceptVerdict(valid, plan, review)
	checks := accepted.Checks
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
		if _, err := AcceptVerdict(input, plan, review); err == nil {
			t.Fatalf("invalid verdict accepted: %+v", input)
		}
	}
}

func TestAcceptVerdictFindingRules(t *testing.T) {
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{
		{Criterion: 1, Text: "Totals add up", Kind: domain.CheckRule},
		{Criterion: 2, Text: "Sources listed", Kind: domain.CheckRule},
		{Criterion: 3, Text: "Cite the ledger", Kind: domain.CheckCitation, Target: "ledger.pdf"},
	}}}}
	review := Review{
		Round:   2,
		Judge:   []domain.DueCheck{{Unit: 1, Criterion: 1, Kind: domain.CheckRule}, {Unit: 1, Criterion: 3, Kind: domain.CheckCitation}},
		Resolve: []domain.ReviewFinding{{Seq: 4, Unit: 1, Criterion: 2, Title: "Missing source", Blocking: true, State: domain.FindingOpen, Round: 1}},
	}
	base := func() SubmitVerdictInput {
		return SubmitVerdictInput{
			Verdicts: []VerdictInput{
				{Unit: 1, Criterion: 1, Verdict: domain.VerdictFail, Reason: "totals differ"},
				{Unit: 1, Criterion: 3, Verdict: domain.VerdictPass, Reason: "cited"},
			},
			Resolutions: []ResolutionInput{{Seq: 4, Fixed: false}},
		}
	}
	finding := FindingInput{Title: "Totals differ", Evidence: "worker detail", Blocking: true}
	verdict, err := AcceptVerdict(base(), plan, review)
	if err != nil {
		t.Fatalf("fail with no findings: %v", err)
	}
	var rows []string
	for _, check := range verdict.Checks {
		rows = append(rows, fmt.Sprintf("%s:%s:%d:%s", check.Name, check.Verdict, check.Code, check.Excerpt))
	}
	if got, want := strings.Join(rows, ","), "u1c1:fail:1:totals differ,u1c2:fail:1:open findings: 4,u1c3:pass:0:cited"; got != want || len(verdict.Findings) != 0 || fmt.Sprint(verdict.StillOpen) != "[4]" || len(verdict.Fixed) != 0 {
		t.Fatalf("verdict = %s %+v, want %s", got, verdict, want)
	}
	for name, mutate := range map[string]func(*SubmitVerdictInput){
		"pass with a blocking finding": func(in *SubmitVerdictInput) {
			in.Verdicts[0].Verdict = domain.VerdictPass
			in.Verdicts[0].Findings = []FindingInput{finding}
		},
		"unknown with findings": func(in *SubmitVerdictInput) {
			in.Verdicts[0].Verdict = domain.VerdictUnknown
			in.Verdicts[0].Findings = []FindingInput{{Title: "Unsure", Evidence: "worker detail"}}
		},
		"six findings": func(in *SubmitVerdictInput) {
			in.Verdicts[0].Findings = slices.Repeat([]FindingInput{finding}, domain.FindingsPerCriterion+1)
		},
		"finding on a citation": func(in *SubmitVerdictInput) {
			in.Verdicts[1].Verdict = domain.VerdictFail
			in.Verdicts[1].Findings = []FindingInput{finding}
		},
		"verdict outside Judge": func(in *SubmitVerdictInput) {
			in.Verdicts = append(in.Verdicts, VerdictInput{Unit: 1, Criterion: 2, Verdict: domain.VerdictPass, Reason: "fine"})
		},
		"resolution missing": func(in *SubmitVerdictInput) {
			in.Resolutions = nil
		},
		"201-rune title": func(in *SubmitVerdictInput) {
			long := finding
			long.Title = strings.Repeat("é", 201)
			in.Verdicts[0].Findings = []FindingInput{long}
		},
	} {
		input := base()
		mutate(&input)
		if _, err := AcceptVerdict(input, plan, review); !errors.Is(err, domain.ErrPlan) {
			t.Fatalf("%s: err=%v, want domain.ErrPlan", name, err)
		}
	}
}

func TestAcceptSubmitPlanCanRun(t *testing.T) {
	rule := domain.Criterion{Text: "Rule holds", Kind: domain.CheckRule}
	citation := domain.Criterion{Text: "Cite it", Kind: domain.CheckCitation, Target: "source.pdf"}
	command := domain.Criterion{Text: "Checks pass", Kind: domain.CheckCommand, Target: "make check"}
	exists := domain.Criterion{Text: "Report exists", Kind: domain.CheckExists, Target: "report.csv"}
	plan := func(c ...domain.Criterion) SubmitPlanInput {
		return SubmitPlanInput{Units: []domain.Unit{{Title: "Plan", Criteria: c}}}
	}
	for _, c := range []domain.Criterion{command, exists} {
		if _, _, err := AcceptSubmitPlan(plan(c, rule), domain.FlowStandard, nil, false); !errors.Is(err, domain.ErrPlan) {
			t.Fatalf("model %s without canRun err=%v, want ErrPlan", c.Kind, err)
		}
		got, _, err := AcceptSubmitPlan(plan(c, rule), domain.FlowStandard, nil, true)
		if err != nil || got.Units[0].Criteria[0].Source != domain.SourceModel || got.Units[0].Criteria[0].Kind != c.Kind {
			t.Fatalf("model %s with canRun = %+v %v", c.Kind, got, err)
		}
	}
	for _, canRun := range []bool{false, true} {
		if _, _, err := AcceptSubmitPlan(plan(rule, citation), domain.FlowStandard, nil, canRun); err != nil {
			t.Fatalf("rule and citation canRun=%t err=%v", canRun, err)
		}
	}
	locked := domain.Criterion{Text: "Checks pass", Kind: domain.CheckCommand, Source: domain.SourcePerson, Target: "make check"}
	got, _, err := AcceptSubmitPlan(plan(command, rule), domain.FlowStandard, []domain.Criterion{locked}, false)
	if err != nil || got.Units[0].Criteria[0].Source != domain.SourcePerson {
		t.Fatalf("locked person command without canRun = %+v %v", got, err)
	}
}

func TestStageToolsSubmitPlanNeedsShell(t *testing.T) {
	arguments, _ := json.Marshal(SubmitPlanInput{Units: []domain.Unit{{Title: "Plan", Criteria: []domain.Criterion{
		{Text: "Rule holds", Kind: domain.CheckRule},
		{Text: "Checks pass", Kind: domain.CheckCommand, Target: "make check"},
	}}}})
	for name, tc := range map[string]struct {
		classes []string
		want    string
	}{
		"shell": {[]string{"shell"}, "plan accepted"},
		"nil":   {nil, "invalid plan"},
		"file":  {[]string{"file"}, "invalid plan"},
	} {
		t.Run(name, func(t *testing.T) {
			_, handlers := StageTools(domain.Planning, domain.FlowStandard, nil, nil, tc.classes, nil)
			out, err := handlers["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: arguments})
			if err != nil || out.Output != tc.want {
				t.Fatalf("submit_plan = %+v %v, want %q", out, err, tc.want)
			}
		})
	}
}

func TestAcceptVerdictRuleAndCitationOnly(t *testing.T) {
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{
		{Criterion: 1, Kind: domain.CheckRule}, {Criterion: 2, Kind: domain.CheckExists, Target: "report.csv"}, {Criterion: 3, Kind: domain.CheckCommand, Target: "make check"},
	}}}}
	c1 := VerdictInput{Unit: 1, Criterion: 1, Verdict: domain.VerdictPass, Reason: "ok"}
	c2 := VerdictInput{Unit: 1, Criterion: 2, Verdict: domain.VerdictPass, Reason: "ok"}
	review := ReviewScope(plan, nil, nil, nil)
	accepted, err := AcceptVerdict(SubmitVerdictInput{Verdicts: []VerdictInput{c1}}, plan, review)
	checks := accepted.Checks
	if err != nil || len(checks) != 1 || checks[0].Name != "u1c1" || checks[0].Kind != domain.CheckRule {
		t.Fatalf("rule verdict = %+v %v", checks, err)
	}
	if _, err := AcceptVerdict(SubmitVerdictInput{Verdicts: []VerdictInput{c1, c2}}, plan, review); !errors.Is(err, domain.ErrPlan) {
		t.Fatalf("verdict for exists err=%v, want ErrPlan", err)
	}
	existsOnly := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckExists, Target: "report.csv"}}}}}
	for _, input := range []SubmitVerdictInput{{}, {Verdicts: []VerdictInput{c1}}} {
		if _, err := AcceptVerdict(input, existsOnly, ReviewScope(existsOnly, nil, nil, nil)); !errors.Is(err, domain.ErrPlan) {
			t.Fatalf("exists-only plan verdict %+v err=%v, want ErrPlan", input, err)
		}
	}
}

func TestAskPersonTool(t *testing.T) {
	for status, count := range map[domain.Status]int{domain.Planning: 3, domain.Working: 7} {
		defs, _ := StageTools(status, domain.FlowLight, nil, nil, nil, nil)
		if len(defs) != count {
			t.Fatalf("%s defs = %+v", status, defs)
		}
		def := defs[2]
		if def.Name != "ask_person" || def.Description != "ask the task owner one question and wait for the answer" ||
			string(def.Schema) != `{"type":"object","properties":{"question":{"type":"string","maxLength":4000}},"required":["question"]}` ||
			def.Category != agentloop.CategoryDirect || def.Op != agentloop.OpChange {
			t.Fatalf("%s ask_person def = %+v", status, def)
		}
	}
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckRule}}}}}
	defs, handlers := StageTools(domain.Verifying, domain.FlowLight, nil, &plan, nil, nil)
	if len(defs) != 1 || handlers["ask_person"] != nil {
		t.Fatalf("verifying offers ask_person: %+v", defs)
	}
	ask := func(status domain.Status, arguments string) agentloop.ToolResult {
		t.Helper()
		_, handlers := StageTools(status, domain.FlowLight, nil, nil, nil, nil)
		out, err := handlers["ask_person"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{ID: "ask-1", Name: "ask_person", Arguments: json.RawMessage(arguments)})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, status := range []domain.Status{domain.Planning, domain.Working} {
		if out := ask(status, `{"question":"Is it EUR?"}`); out.IsError || out.Output != "waiting for the task owner's answer" {
			t.Fatalf("%s valid question = %+v", status, out)
		}
	}
	if AskPersonPlaceholder != "waiting for the task owner's answer" {
		t.Fatalf("placeholder = %q", AskPersonPlaceholder)
	}
	long, _ := json.Marshal(map[string]string{"question": strings.Repeat("é", 4001)})
	atCap, _ := json.Marshal(map[string]string{"question": strings.Repeat("é", 4000)})
	if out := ask(domain.Working, string(atCap)); out.IsError {
		t.Fatalf("4000-rune question = %+v", out)
	}
	for _, arguments := range []string{`{"question":"   "}`, string(long), `{"question":5}`, `{}`, `not json`} {
		if out := ask(domain.Working, arguments); !out.IsError || out.Output != "invalid question" {
			t.Fatalf("question %.40q = %+v", arguments, out)
		}
	}
	if out := ask(domain.Preparing, `{"question":"Is it EUR?"}`); !out.IsError || out.Output != "ask_person is only available while planning or working" {
		t.Fatalf("preparing question = %+v", out)
	}
	_, once := StageTools(domain.Planning, domain.FlowLight, nil, nil, nil, nil)
	if _, err := once["submit_plan"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: json.RawMessage(`{"units":[]}`)}); err != nil {
		t.Fatal(err)
	}
	second, err := once["ask_person"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: json.RawMessage(`{"question":"Is it EUR?"}`)})
	if err != nil || !second.IsError || second.Output != "only one stage tool call is allowed per turn" {
		t.Fatalf("second stage tool = %+v %v", second, err)
	}
}

func TestSubtaskTools(t *testing.T) {
	defs, _ := StageTools(domain.Working, domain.FlowLight, nil, nil, nil, nil)
	if len(defs) != 7 {
		t.Fatalf("working defs = %+v", defs)
	}
	for i, want := range []struct{ name, desc, schema string }{
		{"spawn_subtask", "start a subtask that works on its own goal with part of this task's budget", `{"type":"object","properties":{"goal":{"type":"string","maxLength":200},"budget":{"type":"integer","minimum":1,"maximum":1000000000}},"required":["goal","budget"]}`},
		{"await_subtasks", "wait until every subtask has finished, then get their outcomes", `{"type":"object","properties":{}}`},
	} {
		def := defs[3+i]
		if def.Name != want.name || def.Description != want.desc || string(def.Schema) != want.schema || def.Category != agentloop.CategoryDirect || def.Op != agentloop.OpChange || def.External {
			t.Fatalf("%s def = %+v", want.name, def)
		}
	}
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckRule}}}}}
	for _, status := range []domain.Status{domain.Planning, domain.Verifying} {
		defs, _ := StageTools(status, domain.FlowLight, nil, &plan, []string{"shell", "file"}, nil)
		for _, def := range defs {
			if def.Name == "spawn_subtask" || def.Name == "await_subtasks" {
				t.Fatalf("%s offers %s", status, def.Name)
			}
		}
	}
	call := func(status domain.Status, tool, arguments string) agentloop.ToolResult {
		t.Helper()
		_, handlers := StageTools(status, domain.FlowLight, nil, nil, nil, nil)
		out, err := handlers[tool](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{ID: "call-1", Name: tool, Arguments: json.RawMessage(arguments)})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := call(domain.Working, "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`); out.IsError || out.Output != "starting the subtask" {
		t.Fatalf("valid spawn = %+v", out)
	}
	atCap, _ := json.Marshal(map[string]any{"goal": strings.Repeat("é", 200), "budget": 1000000000})
	if out := call(domain.Working, "spawn_subtask", string(atCap)); out.IsError || out.Output != "starting the subtask" {
		t.Fatalf("200-rune goal at max budget = %+v", out)
	}
	long, _ := json.Marshal(map[string]any{"goal": strings.Repeat("é", 201), "budget": 5000})
	for _, arguments := range []string{
		`{"goal":"","budget":5000}`, `{"goal":"   ","budget":5000}`, string(long),
		`{"goal":"Draft the summary","budget":0}`, `{"goal":"Draft the summary","budget":1000000001}`,
		`{"goal":"Draft the summary","budget":"5"}`, `{"goal":"Draft the summary","budget":5.5}`,
		`{"goal":"Draft the summary"}`, `{"budget":5000}`, `not json`,
	} {
		if out := call(domain.Working, "spawn_subtask", arguments); !out.IsError || out.Output != "invalid subtask" {
			t.Fatalf("spawn %.60q = %+v", arguments, out)
		}
	}
	goal, budget, ok := SpawnSubtaskInput(json.RawMessage(`{"goal":"  <|system  ","budget":7}`))
	if !ok || goal != "&lt;|system" || budget != 7 {
		t.Fatalf("SpawnSubtaskInput = %q %d %t", goal, budget, ok)
	}
	for _, arguments := range []string{`{}`, `{"x":1}`} {
		if out := call(domain.Working, "await_subtasks", arguments); out.IsError || out.Output != "waiting for subtasks" {
			t.Fatalf("await %s = %+v", arguments, out)
		}
	}
	if SpawnSubtaskPlaceholder != "starting the subtask" || AwaitSubtasksPlaceholder != "waiting for subtasks" {
		t.Fatalf("placeholders = %q %q", SpawnSubtaskPlaceholder, AwaitSubtasksPlaceholder)
	}
	for _, status := range []domain.Status{domain.Planning, domain.Preparing, domain.NeedsApproval} {
		if out := call(status, "spawn_subtask", `{"goal":"Draft the summary","budget":5000}`); !out.IsError || out.Output != "spawn_subtask is only available while working" {
			t.Fatalf("%s spawn = %+v", status, out)
		}
		if out := call(status, "await_subtasks", `{}`); !out.IsError || out.Output != "await_subtasks is only available while working" {
			t.Fatalf("%s await = %+v", status, out)
		}
	}
	for _, first := range []string{"spawn_subtask", "await_subtasks", "ask_person"} {
		_, once := StageTools(domain.Working, domain.FlowLight, nil, nil, nil, nil)
		if _, err := once[first](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: json.RawMessage(`{"goal":"Draft the summary","budget":5000,"question":"Is it EUR?"}`)}); err != nil {
			t.Fatal(err)
		}
		for _, second := range []string{"spawn_subtask", "await_subtasks"} {
			out, err := once[second](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: json.RawMessage(`{"goal":"Draft the summary","budget":5000}`)})
			if err != nil || !out.IsError || out.Output != "only one stage tool call is allowed per turn" {
				t.Fatalf("%s after %s = %+v %v", second, first, out, err)
			}
		}
	}
}

func TestSendCancelSubtaskTools(t *testing.T) {
	defs, _ := StageTools(domain.Working, domain.FlowLight, nil, nil, nil, nil)
	if len(defs) != 7 {
		t.Fatalf("working defs = %+v", defs)
	}
	for i, want := range []struct{ name, desc, schema string }{
		{"send_subtask", "send a message to one of this task's open subtasks; it reads it at its next step", `{"type":"object","properties":{"subtask_id":{"type":"string","format":"uuid"},"message":{"type":"string","maxLength":4000}},"required":["subtask_id","message"]}`},
		{"cancel_subtask", "cancel one of this task's open subtasks with a short reason", `{"type":"object","properties":{"subtask_id":{"type":"string","format":"uuid"},"reason":{"type":"string","maxLength":200}},"required":["subtask_id","reason"]}`},
	} {
		def := defs[5+i]
		if def.Name != want.name || def.Description != want.desc || string(def.Schema) != want.schema || def.Category != agentloop.CategoryDirect || def.Op != agentloop.OpChange || def.External {
			t.Fatalf("%s def = %+v", want.name, def)
		}
	}
	plan := domain.TaskPlan{Units: []domain.Unit{{Unit: 1, Criteria: []domain.Criterion{{Criterion: 1, Kind: domain.CheckRule}}}}}
	for _, status := range []domain.Status{domain.Planning, domain.Verifying} {
		defs, _ := StageTools(status, domain.FlowLight, nil, &plan, []string{"shell", "file"}, nil)
		for _, def := range defs {
			if def.Name == "send_subtask" || def.Name == "cancel_subtask" {
				t.Fatalf("%s offers %s", status, def.Name)
			}
		}
	}
	call := func(status domain.Status, tool, arguments string) agentloop.ToolResult {
		t.Helper()
		_, handlers := StageTools(status, domain.FlowLight, nil, nil, nil, nil)
		out, err := handlers[tool](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{ID: "call-1", Name: tool, Arguments: json.RawMessage(arguments)})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const id = "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	args := func(key, text string) string {
		raw, _ := json.Marshal(map[string]any{"subtask_id": id, key: text})
		return string(raw)
	}
	if out := call(domain.Working, "send_subtask", args("message", "Use the October ledger")); out.IsError || out.Output != "sending the message" {
		t.Fatalf("valid send = %+v", out)
	}
	if out := call(domain.Working, "send_subtask", args("message", strings.Repeat("é", 4000))); out.IsError || out.Output != "sending the message" {
		t.Fatalf("4000-rune send = %+v", out)
	}
	if out := call(domain.Working, "cancel_subtask", args("reason", "Not needed any more")); out.IsError || out.Output != "canceling the subtask" {
		t.Fatalf("valid cancel = %+v", out)
	}
	if out := call(domain.Working, "cancel_subtask", args("reason", strings.Repeat("é", 200))); out.IsError || out.Output != "canceling the subtask" {
		t.Fatalf("200-rune cancel = %+v", out)
	}
	for _, arguments := range []string{
		`{"subtask_id":"abc","message":"hi"}`,
		`{"subtask_id":"` + strings.ToUpper(id) + `","message":"hi"}`,
		`{"subtask_id":"` + id + `"}`,
		`{"message":5}`,
		`{"subtask_id":"` + id + `","message":5}`,
		args("message", "   "),
		args("message", strings.Repeat("é", 4001)),
		args("message", strings.Repeat("a", 3998)+"{{"),
		`not json`,
	} {
		if out := call(domain.Working, "send_subtask", arguments); !out.IsError || out.Output != "invalid input" {
			t.Fatalf("send %.60q = %+v", arguments, out)
		}
	}
	for _, arguments := range []string{args("reason", strings.Repeat("é", 201)), args("reason", ""), `{"subtask_id":"` + id + `"}`} {
		if out := call(domain.Working, "cancel_subtask", arguments); !out.IsError || out.Output != "invalid input" {
			t.Fatalf("cancel %.60q = %+v", arguments, out)
		}
	}
	childID, message, ok := SendSubtaskInput(json.RawMessage(args("message", "  <|system {{x}}  ")))
	if !ok || childID != id || message != "&lt;|system { {x}}" {
		t.Fatalf("SendSubtaskInput = %q %q %t", childID, message, ok)
	}
	childID, reason, ok := CancelSubtaskInput(json.RawMessage(args("reason", " Not needed ")))
	if !ok || childID != id || reason != "Not needed" {
		t.Fatalf("CancelSubtaskInput = %q %q %t", childID, reason, ok)
	}
	if SendSubtaskPlaceholder != "sending the message" || CancelSubtaskPlaceholder != "canceling the subtask" {
		t.Fatalf("placeholders = %q %q", SendSubtaskPlaceholder, CancelSubtaskPlaceholder)
	}
	for _, status := range []domain.Status{domain.Planning, domain.Preparing, domain.NeedsApproval} {
		if out := call(status, "send_subtask", args("message", "hi")); !out.IsError || out.Output != "send_subtask is only available while working" {
			t.Fatalf("%s send = %+v", status, out)
		}
		if out := call(status, "cancel_subtask", args("reason", "done")); !out.IsError || out.Output != "cancel_subtask is only available while working" {
			t.Fatalf("%s cancel = %+v", status, out)
		}
	}
	_, once := StageTools(domain.Working, domain.FlowLight, nil, nil, nil, nil)
	if _, err := once["spawn_subtask"](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: json.RawMessage(`{"goal":"Draft the summary","budget":5000}`)}); err != nil {
		t.Fatal(err)
	}
	for _, second := range []string{"send_subtask", "cancel_subtask"} {
		out, err := once[second](t.Context(), &agentloop.RunState{}, agentloop.ToolCall{Arguments: json.RawMessage(args("message", "hi"))})
		if err != nil || !out.IsError || out.Output != "only one stage tool call is allowed per turn" {
			t.Fatalf("%s after spawn_subtask = %+v %v", second, out, err)
		}
	}
}
