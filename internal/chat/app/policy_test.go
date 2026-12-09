package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
)

type fakeAllowances bool

func (f fakeAllowances) HasAllowance(context.Context, Access, string, string) (bool, error) {
	return bool(f), nil
}

func TestChatWritePolicyAndCanAllowForChat(t *testing.T) {
	ops := map[string]agentloop.ToolOp{"read": agentloop.OpRead, "change": agentloop.OpChange, "delete": agentloop.OpDelete}
	for opName, op := range ops {
		for _, tool := range []string{"change_tool", "create_automation", " "} {
			for _, tainted := range []bool{false, true} {
				for _, private := range []bool{false, true} {
					for _, allowed := range []bool{false, true} {
						run := &agentloop.RunState{Exposure: agentloop.ExposureState{Tainted: tainted, PrivateRead: private}}
						p := ChatWritePolicy{Run: run, Allowances: fakeAllowances(allowed),
							Access: func() (Access, error) { return Access{}, nil }}
						got, err := p.Decide(context.Background(), "u", tool, op, nil)
						if err != nil {
							t.Fatal(err)
						}
						want := "ask"
						if allowed && op == agentloop.OpChange && tool == "change_tool" && !tainted {
							want = "allow"
						}
						if got.Verdict != want {
							t.Errorf("op=%s tool=%q tainted=%v private=%v allowed=%v: %s, want %s", opName, tool, tainted, private, allowed, got.Verdict, want)
						}
					}
				}
			}
		}
	}
	if CanAllowForChat("change_tool", agentloop.OpChange, true) || CanAllowForChat("change_tool", agentloop.OpDelete, false) {
		t.Fatal("tainted chats and delete tools never qualify")
	}
}

func TestChatWritePolicyStartTask(t *testing.T) {
	for _, name := range []string{"start_task", " start_task "} {
		if CanAllowForChat(name, agentloop.OpChange, false) {
			t.Fatalf("CanAllowForChat(%q) = true, want false", name)
		}
	}
	block := func(reason string) agentloop.PolicyDecision {
		return agentloop.PolicyDecision{Verdict: "block", Reason: reason}
	}
	agentRun := &agentloop.RunState{AgentID: "a1"}
	goal := json.RawMessage(`{"goal":"Summarize the mail"}`)
	wantPreview := "Start a task that runs on its own after approval.\nAgent: \"Mail helper\"\nBudget: 2.00 USD\nGoal: \"Summarize the mail\""
	ask := agentloop.PolicyDecision{Verdict: "ask", Action: "start a task that runs on its own (budget 2.00 USD)", Preview: wantPreview}
	cases := []struct {
		name string
		p    ChatWritePolicy
		tool string
		args json.RawMessage
		want agentloop.PolicyDecision
	}{
		{"unknown context", ChatWritePolicy{AgentName: "Mail helper"}, "start_task", goal, block("refuse auto-run from an unknown context")},
		{"tainted", ChatWritePolicy{Run: &agentloop.RunState{AgentID: "a1", Exposure: agentloop.ExposureState{Tainted: true}}}, "start_task", goal, block("refuse auto-run from a tainted context")},
		{"no agent", ChatWritePolicy{Run: &agentloop.RunState{AgentID: " "}}, "start_task", goal, block("this reply has no agent; open the task with open_task instead, or ask the person to pick an agent")},
		{"bad goal", ChatWritePolicy{Run: agentRun}, "start_task", json.RawMessage(`{"goal":"a","Goal":"b"}`), block("invalid arguments")},
		{"too long to show", ChatWritePolicy{Run: agentRun}, "start_task", json.RawMessage(`{"goal":"` + strings.Repeat("\u0080", 200) + `"}`), block("goal is too long to show for approval")},
		{"allowed still asks", ChatWritePolicy{Run: agentRun, AgentName: "Mail helper", Allowed: map[string]bool{"start_task": true}}, " start_task ", goal, ask},
		{"allowance still asks", ChatWritePolicy{Run: agentRun, AgentName: "Mail helper", Allowances: fakeAllowances(true), Access: func() (Access, error) { return Access{}, nil }}, "start_task", goal, ask},
		{"open_task bad goal with allowance", ChatWritePolicy{Run: agentRun, Allowed: map[string]bool{"open_task": true}}, "open_task", json.RawMessage(`{"goal":"a","Goal":"b"}`), block("invalid arguments")},
		{"open_task long goal", ChatWritePolicy{Run: agentRun}, "open_task", json.RawMessage(`{"goal":"` + strings.Repeat("x", 201) + `"}`), block("goal must be between 1 and 200 characters")},
		{"open_task allowed", ChatWritePolicy{Run: agentRun, Allowed: map[string]bool{"open_task": true}}, "open_task", goal, agentloop.PolicyDecision{Verdict: "allow"}},
		{"open_task asks", ChatWritePolicy{Run: agentRun, Allowed: map[string]bool{}}, "open_task", goal, agentloop.PolicyDecision{Verdict: "ask"}},
	}
	for _, tc := range cases {
		got, err := tc.p.Decide(context.Background(), "u", tc.tool, agentloop.OpChange, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: Decide = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
