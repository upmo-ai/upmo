package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

func TestChatStreamAllLinksCoolingEmitsTransient(t *testing.T) {
	t.Run("all links cooling sets ClassTransient", func(t *testing.T) {
		gates := NewGates()
		gates.Observe("house", domain.ClassRateLimit, time.Minute)
		sink := &recordingSink{}
		disp := Dispatch{
			Routes:  memRoutes{streamRoute()},
			Secrets: memSecrets{map[string]string{"house": "secret"}},
			Gates:   gates,
			Stream: map[string]StreamChatter{
				"flaky": &scriptStream{reply: "ok"},
				"solid": &scriptStream{reply: "ok"},
			},
		}
		if err := disp.ChatStreamCall(context.Background(), "draft", "", domain.Principal{}, streamInput(), 0, sink); err != nil {
			t.Fatal(err)
		}
		if sink.fail == nil || sink.fail.Class != domain.ClassTransient {
			t.Fatalf("fail = %+v, want ClassTransient", sink.fail)
		}
		if !errors.Is(sink.fail.Err, domain.ErrCooling) {
			t.Fatalf("fail.Err = %v, want domain.ErrCooling", sink.fail.Err)
		}
	})

	t.Run("non-cooling empty-class ending keeps empty class", func(t *testing.T) {
		sink := &recordingSink{}
		disp := Dispatch{
			Routes:  memRoutes{streamRoute()},
			Secrets: memSecrets{map[string]string{"house": "secret"}},
			Stream:  map[string]StreamChatter{},
		}
		if err := disp.ChatStreamCall(context.Background(), "draft", "", domain.Principal{}, streamInput(), 0, sink); err != nil {
			t.Fatal(err)
		}
		if sink.fail == nil || sink.fail.Class != "" {
			t.Fatalf("fail = %+v, want empty class", sink.fail)
		}
	})
}
