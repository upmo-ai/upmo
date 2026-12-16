package gateway

import (
	"context"
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/fake"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

func TestAnthropicIsAKnownAdapterWithNoEmbeddings(t *testing.T) {
	table := adapters()
	native, ok := table[domain.AdapterAnthropic]
	if !ok {
		t.Fatal("the anthropic adapter is not in the table")
	}
	p := NewProviders(nil, Keyring{}, nil)
	if !p.Known(domain.AdapterAnthropic) || p.Probes[domain.AdapterAnthropic] == nil {
		t.Error("the provider settings do not know the anthropic adapter")
	}
	// Mount lists an embed adapter only for an adapter that can embed, so an
	// embed route that reaches anthropic finds none and moves on.
	if _, embeds := native.(app.Embedder); embeds {
		t.Error("the anthropic adapter is offered for embeddings")
	}
	for _, key := range []string{domain.AdapterOpenAI, domain.AdapterFake} {
		if _, embeds := table[key].(app.Embedder); !embeds {
			t.Errorf("adapter %q lost its embeddings", key)
		}
	}
}

func TestMountedFakeAdapterHoldsOnlyWithTheOption(t *testing.T) {
	calls := func(cfg mountConfig) []domain.ToolCall {
		t.Helper()
		req := domain.Request{Messages: []domain.Message{{Role: domain.RoleUser, Text: "open a task"}}}
		res, class, err := mountAdapters(cfg)[domain.AdapterFake].Chat(context.Background(), app.Attempt{Model: fake.ModelHold}, req)
		if class != domain.ClassOK || err != nil {
			t.Fatalf("fake-hold ended %s, %v", class, err)
		}
		return res.ToolCalls
	}
	if got := calls(mountConfig{}); len(got) != 0 {
		t.Fatalf("without the option fake-hold called %+v", got)
	}
	var on mountConfig
	WithFakeHoldScript(true)(&on)
	got := calls(on)
	if len(got) != 1 || got[0].ID != "call_hold_1" || got[0].Name != "open_task" || string(got[0].Arguments) != `{"goal":"Plan the e2e hold"}` {
		t.Fatalf("with the option fake-hold called %+v", got)
	}
	if adapters()[domain.AdapterFake].(fake.Adapter).HoldScript {
		t.Fatal("adapters() turned the hold script on")
	}
}

func TestVertexIsAKnownAdapterWithNoEmbeddings(t *testing.T) {
	table := adapters()
	v, ok := table[domain.AdapterVertex]
	if !ok {
		t.Fatal("the vertex adapter is not in the table")
	}
	p := NewProviders(nil, Keyring{}, nil)
	if !p.Known(domain.AdapterVertex) || p.Probes[domain.AdapterVertex] == nil {
		t.Error("the provider settings do not know the vertex adapter")
	}
	if _, ok := v.(app.ToolStreamChatter); !ok {
		t.Error("the vertex adapter does not implement ToolStreamChatter")
	}
	if _, embeds := v.(app.Embedder); embeds {
		t.Error("the vertex adapter is offered for embeddings")
	}
}
