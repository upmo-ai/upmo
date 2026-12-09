package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/platform/writeguard"
	"github.com/upmo-ai/upmo/internal/tasks"
)

// AllowanceChecker reports whether the person allowed toolName for chatID.
type AllowanceChecker interface {
	HasAllowance(ctx context.Context, access Access, chatID, toolName string) (bool, error)
}

// The refusals of start_task, shared by its policy and its handler.
var (
	errUnknownContext = errors.New("refuse auto-run from an unknown context")
	errTaintedContext = errors.New("refuse auto-run from a tainted context")
	errNoAgent        = errors.New("this reply has no agent; open the task with open_task instead, or ask the person to pick an agent")
)

// startBudgetUSD is the budget every start_task opens with, in dollars.
var (
	startBudgetUSD  = fmt.Sprintf("%.2f", float64(tasks.DefaultBudget)/1e6)
	startTaskAction = "start a task that runs on its own (budget " + startBudgetUSD + " USD)"
)

// CanAllowForChat reports whether "Allow for this chat" can cover a call.
// Delete tools, create_automation, start_task and tainted chats never qualify.
func CanAllowForChat(toolName string, op agentloop.ToolOp, tainted bool) bool {
	name := strings.TrimSpace(toolName)
	return !tainted && op == agentloop.OpChange && name != "" && name != "create_automation" && name != "start_task"
}

// ChatWritePolicy is the chat's write policy: a call runs without a hold only
// when the person allowed its tool for this chat and nothing tainted it. Claim
// preloads the person's allowances into Allowed for the round, so a tool call
// costs no transaction; Allowances is asked only when Allowed is nil.
type ChatWritePolicy struct {
	ChatID string
	Run    *agentloop.RunState
	// AgentName is the reply's agent as the person sees it in a preview.
	AgentName  string
	Allowed    map[string]bool
	Allowances AllowanceChecker
	Access     func() (Access, error)
}

// Decide answers allow or ask for one call.
func (p ChatWritePolicy) Decide(ctx context.Context, _ string, toolName string, op agentloop.ToolOp, args json.RawMessage) (agentloop.PolicyDecision, error) {
	switch strings.TrimSpace(toolName) {
	case "start_task":
		return p.decideStartTask(args), nil
	case "open_task":
		// A bad goal is refused here, so it is never held and never allowed.
		if _, err := taskGoal(args); err != nil {
			return agentloop.PolicyDecision{Verdict: "block", Reason: err.Error()}, nil
		}
	}
	ask := agentloop.PolicyDecision{Verdict: string(writeguard.Ask)}
	allow := agentloop.PolicyDecision{Verdict: string(writeguard.Allow)}
	if !CanAllowForChat(toolName, op, p.Run != nil && p.Run.Exposure.Tainted) {
		return ask, nil
	}
	name := strings.TrimSpace(toolName)
	if p.Allowed != nil {
		if p.Allowed[name] {
			return allow, nil
		}
		return ask, nil
	}
	if p.Allowances == nil || p.Access == nil {
		return ask, nil
	}
	access, err := p.Access()
	if err != nil {
		return agentloop.PolicyDecision{}, err
	}
	ok, err := p.Allowances.HasAllowance(ctx, access, p.ChatID, name)
	if err != nil {
		return agentloop.PolicyDecision{}, err
	}
	if !ok {
		return ask, nil
	}
	return allow, nil
}

// decideStartTask always asks: the person approves every start_task call on
// a fixed preview that quotes the agent and the goal on one line each.
func (p ChatWritePolicy) decideStartTask(args json.RawMessage) agentloop.PolicyDecision {
	switch {
	case p.Run == nil:
		return agentloop.PolicyDecision{Verdict: "block", Reason: errUnknownContext.Error()}
	case p.Run.Exposure.Tainted:
		return agentloop.PolicyDecision{Verdict: "block", Reason: errTaintedContext.Error()}
	case strings.TrimSpace(p.Run.AgentID) == "":
		return agentloop.PolicyDecision{Verdict: "block", Reason: errNoAgent.Error()}
	}
	goal, err := taskGoal(args)
	if err != nil {
		return agentloop.PolicyDecision{Verdict: "block", Reason: err.Error()}
	}
	preview := "Start a task that runs on its own after approval.\nAgent: " + strconv.Quote(trustfence.NeutralizeSlot(p.AgentName)) +
		"\nBudget: " + startBudgetUSD + " USD\nGoal: " + strconv.Quote(goal)
	if utf8.RuneCountInString(preview) > agentloop.MaxPreviewRunes {
		return agentloop.PolicyDecision{Verdict: "block", Reason: "goal is too long to show for approval"}
	}
	return agentloop.PolicyDecision{Verdict: string(writeguard.Ask), Action: startTaskAction, Preview: preview}
}
