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
	// OnText takes each text delta of a turn as it arrives. Nil takes none.
	OnText func(string)
}

// ModelMeta is the route and pin of a task turn. DefaultRoute says Route is
// the install's default; Stored says RouteID or the account pin is the
// owner's saved default.
type ModelMeta struct {
	Route, PinProvider, PinModel string
	PinAccount, RouteID          string
	DefaultRoute, Stored         bool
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
		PinAccount: m.turns.ModelMeta.PinAccount, RouteID: m.turns.ModelMeta.RouteID,
		DefaultRoute: m.turns.ModelMeta.DefaultRoute, Stored: m.turns.ModelMeta.Stored,
		System: req.System, Tools: tools, Messages: req.Messages,
	}, m.turns.OnText)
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
