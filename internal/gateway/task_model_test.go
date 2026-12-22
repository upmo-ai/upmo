package gateway

import (
	"testing"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

func TestPickReviewerLink(t *testing.T) {
	link := func(provider, model string, disabled bool) domain.Link {
		return domain.Link{Account: domain.Account{ID: provider + "-account", Provider: provider, Disabled: disabled}, Model: model}
	}
	for _, tc := range []struct {
		name  string
		links []domain.Link
		want  string
	}{
		{"a disabled link is skipped", []domain.Link{link("openai", "m_two", true), link("openai", "m_three", false)}, "openai/m_three"},
		{"a different provider wins over a different model", []domain.Link{link("openai", "m_worker", false), link("openai", "m_two", false), link("anthropic", "m_three", false)}, "anthropic/m_three"},
		{"a different model on the same provider", []domain.Link{link("openai", "m_worker", false), link("openai", "m_two", false)}, "openai/m_two"},
		{"no link with a different model", []domain.Link{link("openai", "m_worker", false), link("anthropic", "m_worker", false)}, ""},
		{"only a disabled link has a different model", []domain.Link{link("openai", "m_worker", false), link("anthropic", "m_two", true)}, ""},
		{"no links", nil, ""},
	} {
		got, ok := pickReviewerLink(tc.links, "openai", "m_worker")
		gotText := ""
		if ok {
			gotText = got.Account.Provider + "/" + got.Model
		}
		if gotText != tc.want {
			t.Fatalf("%s: pick = %q (ok %v), want %q", tc.name, gotText, ok, tc.want)
		}
	}
}
