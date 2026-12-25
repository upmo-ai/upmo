package app

import (
	"context"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
)

// imageModel loads the bytes of a prompt's images just before the model call.
type imageModel struct {
	inner  agentloop.ModelClient
	access func(context.Context) (Access, error)
	load   func(ctx context.Context, access Access, ids []string) (map[string][]byte, error)
}

func (m imageModel) Complete(ctx context.Context, req agentloop.PromptRequest) (agentloop.PromptResponse, error) {
	return m.inner.Complete(ctx, req)
}
