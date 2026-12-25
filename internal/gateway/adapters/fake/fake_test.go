package fake

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// stream runs one stream for a model and returns what it sent, how long the
// gaps between words were at most, and how it ended.
func stream(t *testing.T, a Adapter, model string) (words []string, gap time.Duration, class domain.FailureClass, err error) {
	t.Helper()
	last := time.Now()
	_, class, err = a.ChatStream(context.Background(), app.Attempt{Model: model}, domain.Request{}, func(word string) error {
		now := time.Now()
		gap = max(gap, now.Sub(last))
		last = now
		words = append(words, word)
		return nil
	})
	return words, gap, class, err
}

func TestScriptedOKStreamsTheReplyThenEnds(t *testing.T) {
	words, _, class, err := stream(t, Adapter{Reply: "ok"}, ModelOK)
	if class != domain.ClassOK || err != nil {
		t.Fatalf("fake-ok ended %s, %v", class, err)
	}
	got := strings.Join(words, "")
	if !strings.HasPrefix(got, "fake-ok says: ") || len(words) < 5 {
		t.Fatalf("fake-ok said %q in %d words", got, len(words))
	}
}

func TestScriptedSlowPausesBetweenWords(t *testing.T) {
	words, gap, class, err := stream(t, Adapter{}, ModelSlow)
	if class != domain.ClassOK || err != nil {
		t.Fatalf("fake-slow ended %s, %v", class, err)
	}
	if !strings.HasPrefix(strings.Join(words, ""), "fake-slow says: ") {
		t.Fatalf("fake-slow said %q", strings.Join(words, ""))
	}
	if gap < slowDelay-50*time.Millisecond {
		t.Fatalf("fake-slow words came %s apart, want about %s", gap, slowDelay)
	}
}

func TestScriptedRateLimitFailsBeforeTheFirstWord(t *testing.T) {
	words, _, class, err := stream(t, Adapter{}, ModelFailRateLimit)
	if class != domain.ClassRateLimit || err == nil {
		t.Fatalf("fake-fail-ratelimit ended %s, %v", class, err)
	}
	if len(words) != 0 {
		t.Fatalf("fake-fail-ratelimit sent %q before failing", words)
	}
}

func TestScriptedFailAfterTwoStreamsTwoWordsThenFails(t *testing.T) {
	words, _, class, err := stream(t, Adapter{}, ModelFailAfterTwo)
	if class != domain.ClassTransient || err == nil {
		t.Fatalf("fake-fail-after-2 ended %s, %v", class, err)
	}
	if len(words) != 2 || strings.Join(words, "") != "fake-fail-after-2 says: " {
		t.Fatalf("fake-fail-after-2 sent %q", words)
	}
}

func TestAnyOtherModelKeepsTheAdapterFields(t *testing.T) {
	words, _, class, err := stream(t, Adapter{Reply: "plain reply"}, "gpt-x")
	if class != domain.ClassOK || err != nil || strings.Join(words, "") != "plain reply " {
		t.Fatalf("an unscripted model sent %q, ended %s, %v", words, class, err)
	}
	words, _, class, _ = stream(t, Adapter{Reply: "a b c", StreamFailClass: domain.ClassTransient, StreamFailWords: 1}, "")
	if class != domain.ClassTransient || len(words) != 1 {
		t.Fatalf("the failure fields did not apply: %q, %s", words, class)
	}
}

func TestFakeToolCallsAndErrorToolResult(t *testing.T) {
	a := Adapter{}
	turn0, err := domain.Build(domain.Input{
		Tools:    []domain.Tool{{Name: "search"}},
		Messages: []domain.Message{{Role: domain.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, class, err := a.Chat(context.Background(), app.Attempt{Model: ModelToolCall}, turn0)
	if err != nil || class != domain.ClassOK || len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "search" {
		t.Fatalf("turn0 chat = %+v class=%s err=%v", res, class, err)
	}

	var deltas []app.ToolCallDelta
	sres, class, err := a.ChatStreamTools(context.Background(), app.Attempt{Model: ModelToolCall}, turn0, app.StreamEvents{
		ToolCall: func(d app.ToolCallDelta) error {
			deltas = append(deltas, d)
			return nil
		},
	})
	if err != nil || class != domain.ClassOK || len(sres.ToolCalls) != 1 || len(deltas) != 2 {
		t.Fatalf("turn0 stream = %+v deltas=%+v class=%s err=%v", sres, deltas, class, err)
	}

	turn1 := domain.Request{
		Messages: []domain.Message{
			{Role: domain.RoleUser, Text: "hi"},
			{Role: domain.RoleAssistant, ToolCalls: res.ToolCalls},
			{Role: domain.RoleTool, ToolID: res.ToolCalls[0].ID, ToolName: "search", Text: "not found", IsError: true},
		},
	}
	res1, class, err := a.Chat(context.Background(), app.Attempt{Model: ModelToolCall}, turn1)
	if err != nil || class != domain.ClassOK || res1.Text != "tool_error: not found" {
		t.Fatalf("turn1 chat = %+v class=%s err=%v", res1, class, err)
	}

	configured := Adapter{
		ToolCalls: []domain.ToolCall{{ID: "c1", Name: "ping", Arguments: json.RawMessage(`{"x":1}`)}},
		Usage:     domain.Usage{Arrived: true, Input: 5, Output: 3, Reasoning: 2},
	}
	cres, class, err := configured.Chat(context.Background(), app.Attempt{Model: "custom"}, turn0)
	if err != nil || class != domain.ClassOK || len(cres.ToolCalls) != 1 || cres.Usage.Reasoning != 2 {
		t.Fatalf("configured chat = %+v class=%s err=%v", cres, class, err)
	}
}

func TestFakeHoldScriptsAHoldOnlyWithTheFlag(t *testing.T) {
	attempt := app.Attempt{Model: ModelHold}
	turn0 := domain.Request{Messages: []domain.Message{{Role: domain.RoleUser, Text: "open a task"}}}
	run := func(a Adapter, req domain.Request) ([]string, domain.ChatResult) {
		t.Helper()
		var words []string
		res, class, err := a.ChatStreamTools(context.Background(), attempt, req, app.StreamEvents{
			Text: func(w string) error { words = append(words, w); return nil },
		})
		if class != domain.ClassOK || err != nil {
			t.Fatalf("fake-hold ended %s, %v", class, err)
		}
		return words, res
	}

	words, res := run(Adapter{Reply: "ok"}, turn0)
	if strings.Join(words, "") != "ok " || len(res.ToolCalls) != 0 || res.StopReason != "stop" {
		t.Fatalf("fake-hold without the flag sent %q, calls %+v, stop %q", words, res.ToolCalls, res.StopReason)
	}

	held := Adapter{HoldScript: true}
	words, res = run(held, turn0)
	want := []string{"fake-hold ", "says: ", "checking ", "before ", "I ", "open ", "a ", "task. "}
	if strings.Join(words, "|") != strings.Join(want, "|") {
		t.Fatalf("fake-hold with the flag sent %q, want %q", words, want)
	}
	if len(res.ToolCalls) != 1 || res.StopReason != "tool_calls" {
		t.Fatalf("fake-hold with the flag returned calls %+v, stop %q", res.ToolCalls, res.StopReason)
	}
	call := res.ToolCalls[0]
	if call.ID != "call_hold_1" || call.Name != "open_task" || string(call.Arguments) != `{"goal":"Plan the e2e hold"}` {
		t.Fatalf("fake-hold call = %+v (%s)", call, call.Arguments)
	}

	for _, isError := range []bool{false, true} {
		turn1 := domain.Request{Messages: append(slices.Clone(turn0.Messages),
			domain.Message{Role: domain.RoleAssistant, ToolCalls: res.ToolCalls},
			domain.Message{Role: domain.RoleTool, ToolID: "call_hold_1", ToolName: "open_task", Text: "x", IsError: isError},
		)}
		words, after := run(held, turn1)
		wantText := "tool_result: x "
		if isError {
			wantText = "tool_error: x "
		}
		if strings.Join(words, "") != wantText || len(after.ToolCalls) != 0 || after.StopReason != "stop" {
			t.Fatalf("fake-hold after a tool message (error %v) sent %q, calls %+v", isError, words, after.ToolCalls)
		}
	}

	models, _, err := (Adapter{}).Probe(context.Background(), app.Attempt{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if m.ID == ModelHold {
			t.Fatalf("Probe lists %q", ModelHold)
		}
	}
}

func TestFakeProbeReturnsModels(t *testing.T) {
	models, class, err := (Adapter{}).Probe(context.Background(), app.Attempt{})
	if err != nil || class != domain.ClassOK || len(models) == 0 {
		t.Fatalf("default probe = %+v class=%s err=%v", models, class, err)
	}
	custom := Adapter{Models: []domain.SeenModel{{ID: "custom-1", DisplayName: "Custom 1"}}}
	models, class, err = custom.Probe(context.Background(), app.Attempt{})
	if err != nil || class != domain.ClassOK || len(models) != 1 || models[0].ID != "custom-1" {
		t.Fatalf("custom probe = %+v class=%s err=%v", models, class, err)
	}
}

func TestFakeTaskScriptsEachStageOnlyWithTheFlag(t *testing.T) {
	attempt := app.Attempt{Model: ModelTask}
	tools := func(names ...string) []domain.Tool {
		out := make([]domain.Tool, len(names))
		for i, name := range names {
			out[i] = domain.Tool{Name: name}
		}
		return out
	}
	user := []domain.Message{{Role: domain.RoleUser, Text: "run the task"}}
	run := func(a Adapter, req domain.Request) ([]string, domain.ChatResult) {
		t.Helper()
		var words []string
		res, class, err := a.ChatStreamTools(context.Background(), attempt, req, app.StreamEvents{
			Text: func(w string) error { words = append(words, w); return nil },
		})
		if class != domain.ClassOK || err != nil {
			t.Fatalf("fake-task ended %s, %v", class, err)
		}
		chat, class, err := a.Chat(context.Background(), attempt, req)
		if class != domain.ClassOK || err != nil {
			t.Fatalf("fake-task chat ended %s, %v", class, err)
		}
		if len(chat.ToolCalls) != len(res.ToolCalls) || (len(chat.ToolCalls) == 1 &&
			(chat.ToolCalls[0].Name != res.ToolCalls[0].Name || string(chat.ToolCalls[0].Arguments) != string(res.ToolCalls[0].Arguments))) {
			t.Fatalf("fake-task chat calls %+v differ from the stream's %+v", chat.ToolCalls, res.ToolCalls)
		}
		return words, res
	}
	planning := tools("submit_plan", "task_done", "ask_person")

	// Without the flag the model is the plain adapter.
	words, res := run(Adapter{Reply: "ok"}, domain.Request{Tools: planning, Messages: user})
	if strings.Join(words, "") != "ok " || len(res.ToolCalls) != 0 || res.StopReason != "stop" {
		t.Fatalf("fake-task without the flag sent %q, calls %+v, stop %q", words, res.ToolCalls, res.StopReason)
	}

	held := Adapter{Reply: "ok", HoldScript: true}
	cases := []struct {
		name     string
		req      domain.Request
		id, tool string
		args     string
		text     string
	}{
		{"verifying", domain.Request{Tools: tools("submit_verdict"), Messages: user}, "call_task_verdict", "submit_verdict",
			`{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"Summary checked"},{"unit":1,"criterion":2,"verdict":"pass","reason":"Detail checked"}]}`, ""},
		{"working", domain.Request{Tools: tools("submit_plan", "task_done", "ask_person", "spawn_subtask", "await_subtasks"), Messages: user}, "call_task_done", "task_done",
			`{"summary":"Completed the e2e auto-run task","detail":"Plan approved and work finished."}`, ""},
		{"planning", domain.Request{Tools: planning, Messages: user}, "call_task_plan", "submit_plan",
			`{"has_impact":true,"units":[{"unit":1,"title":"Execute the e2e plan","criteria":[{"criterion":1,"text":"Summary describes the completed work","kind":"rule"},{"criterion":2,"text":"Detail confirms the plan ran","kind":"rule"}]}]}`,
			"I am planning the e2e task. "},
		// After plan approval the history ends with the plan's tool result; the
		// script still calls task_done instead of answering it in text.
		{"working after the plan", domain.Request{Tools: tools("submit_plan", "task_done", "ask_person", "spawn_subtask"), Messages: append(slices.Clone(user),
			domain.Message{Role: domain.RoleTool, ToolID: "call_task_plan", ToolName: "submit_plan", Text: "plan accepted"})}, "call_task_done", "task_done",
			`{"summary":"Completed the e2e auto-run task","detail":"Plan approved and work finished."}`, ""},
	}
	for _, c := range cases {
		words, res := run(held, c.req)
		if strings.Join(words, "") != c.text || res.Text != c.text || len(res.ToolCalls) != 1 || res.StopReason != "tool_calls" {
			t.Fatalf("%s: fake-task sent %q, text %q, calls %+v, stop %q; want text %q", c.name, words, res.Text, res.ToolCalls, res.StopReason, c.text)
		}
		call := res.ToolCalls[0]
		if call.ID != c.id || call.Name != c.tool || string(call.Arguments) != c.args {
			t.Fatalf("%s: fake-task call = %s %s %s, want %s %s %s", c.name, call.ID, call.Name, call.Arguments, c.id, c.tool, c.args)
		}
	}

	// The planning text streams slowly, so a browser check sees it live.
	if got := held.script(ModelTask, domain.Request{Tools: planning, Messages: user}).StreamDelay; got != slowDelay {
		t.Fatalf("fake-task planning delay = %s, want %s", got, slowDelay)
	}

	words, res = run(held, domain.Request{Messages: user})
	if strings.Join(words, "") != "ok " || len(res.ToolCalls) != 0 {
		t.Fatalf("fake-task with no tools sent %q, calls %+v", words, res.ToolCalls)
	}

	for _, a := range []Adapter{{}, {HoldScript: true}} {
		models, _, err := a.Probe(context.Background(), app.Attempt{})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range models {
			if m.ID == ModelHold || m.ID == ModelTask {
				t.Fatalf("Probe (flag %v) lists %q", a.HoldScript, m.ID)
			}
		}
	}
}
