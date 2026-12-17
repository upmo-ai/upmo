package postgres

import (
	"reflect"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/app"
)

func TestAnswerAsk(t *testing.T) {
	history := func() []agentloop.Message {
		return []agentloop.Message{
			{Role: agentloop.RoleUser, Text: "Prepare the invoices"},
			{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "ask-1", Name: "ask_person"}}},
			{Role: agentloop.RoleTool, ToolName: "ask_person", ToolID: "ask-1", Text: app.AskPersonPlaceholder},
			{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "ask-2", Name: "ask_person"}}},
			{Role: agentloop.RoleTool, ToolName: "ask_person", ToolID: "ask-2", Text: app.AskPersonPlaceholder},
		}
	}

	got := answerAsk(history(), "ask-2", "The task owner answered: Use EUR")
	want := history()
	want[4].Text = "The task owner answered: Use EUR"
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matching call = %+v, want %+v", got, want)
	}

	answered := history()
	answered[4].Text = "The task owner answered: old"
	got = answerAsk(answered, "ask-2", "The task owner answered: new")
	if got[4].Text != "The task owner answered: old" || got[2].Text != app.AskPersonPlaceholder {
		t.Fatalf("answered call = %+v", got)
	}

	if got := answerAsk(history(), "", "The task owner answered: Use EUR"); !reflect.DeepEqual(got, history()) {
		t.Fatalf("empty call id = %+v", got)
	}

	other := []agentloop.Message{{Role: agentloop.RoleTool, ToolName: "task_done", ToolID: "ask-2", Text: app.AskPersonPlaceholder}}
	if got := answerAsk(other, "ask-2", "The task owner answered: Use EUR"); got[0].Text != app.AskPersonPlaceholder {
		t.Fatalf("task_done message = %+v", got)
	}
}
