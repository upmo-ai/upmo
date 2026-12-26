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
	var ids []string
	for _, message := range req.Messages {
		for _, image := range message.Images {
			ids = append(ids, image.ID)
		}
	}
	if len(ids) == 0 {
		return m.inner.Complete(ctx, req)
	}
	access, err := m.access(ctx)
	if err != nil {
		return agentloop.PromptResponse{}, err
	}
	loaded, err := m.load(ctx, access, ids)
	if err != nil {
		return agentloop.PromptResponse{}, err
	}
	copyReq := req
	copyReq.Messages = append([]agentloop.Message(nil), req.Messages...)
	for i := range copyReq.Messages {
		if len(copyReq.Messages[i].Images) == 0 {
			continue
		}
		copyReq.Messages[i].Images = append([]agentloop.Image(nil), req.Messages[i].Images...)
		for j := range copyReq.Messages[i].Images {
			data, ok := loaded[copyReq.Messages[i].Images[j].ID]
			if !ok {
				return agentloop.PromptResponse{}, ErrGone
			}
			copyReq.Messages[i].Images[j].Data = data
		}
	}
	return m.inner.Complete(ctx, copyReq)
}
