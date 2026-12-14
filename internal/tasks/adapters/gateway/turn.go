package gateway

import (
	"context"

	"github.com/upmo-ai/upmo/internal/kernel"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
)

// Turns binds task identity and resolved routing data to each model turn.
type Turns struct {
	Client    Client
	TaskID    string
	AgentID   string
	TeamID    string
	ModelMeta ModelMeta
	LastCost  *int64
	// ClaimToken is the live runner claim, sent so the ledger row names it.
	ClaimToken string
}

type ModelMeta struct {
	Route, PinProvider, PinModel string
	ContextWindow                int
}

func (t Turns) Bind() agentloop.ModelClient { return turnModel{turns: t} }

type turnModel struct{ turns Turns }

func (m turnModel) Complete(ctx context.Context, req agentloop.PromptRequest) (agentloop.PromptResponse, error) {
	tools := make([]agentloop.ToolDef, len(req.Tools))
	copy(tools, req.Tools)
	done, err := m.turns.Client.Complete(ctx, Request{
		TaskID: m.turns.TaskID, ClaimToken: m.turns.ClaimToken, RunID: req.RunID, AgentID: m.turns.AgentID,
		UserID: req.UserID, TeamID: m.turns.TeamID, Route: m.turns.ModelMeta.Route,
		PinProvider: m.turns.ModelMeta.PinProvider, PinModel: m.turns.ModelMeta.PinModel,
		System: req.System, Tools: tools, Messages: req.Messages,
	})
	if err != nil {
		return agentloop.PromptResponse{}, err
	}
	if m.turns.LastCost != nil && done.CostMicroUSD != nil {
		*m.turns.LastCost = *done.CostMicroUSD
	}
	return agentloop.PromptResponse{
		Text: done.Text, ToolCalls: done.ToolCalls, StopReason: done.StopReason,
		Model: done.Model, Usage: kernel.TokenUsage{InputTokens: int64(done.InputTokens), OutputTokens: int64(done.OutputTokens), CacheReadTokens: int64(done.CacheRead), CacheWriteTokens: int64(done.CacheWrite), ReasoningTokens: int64(done.Reasoning)},
		CostMicroUSD: done.CostMicroUSD, ContextWindow: done.ContextWindow,
	}, nil
}
