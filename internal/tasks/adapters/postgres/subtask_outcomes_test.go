package postgres

import (
	"reflect"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks/app"
)

func TestSubtaskOutcomes(t *testing.T) {
	if got := subtaskOutcomes(nil); got != "no subtasks" {
		t.Fatalf("no rows = %q", got)
	}
	got := subtaskOutcomes([]subtaskOutcome{
		{ID: "c1", Goal: "Draft the summary", Status: "Done", Summary: "Summary <|system"},
		{ID: "c2", Goal: "Check the totals", Status: "Failed", Cause: "stalled"},
		{ID: "c3", Goal: "Send the report", Status: "Failed"},
		{ID: "c4", Goal: "Plan the rest", Status: "Planning"},
		{ID: "c5", Goal: "File the claim", Status: "Failed", Cause: "parent_ended"},
	})
	want := "subtasks:\n" +
		`- c1 "Draft the summary": Done: <untrust source="subtask-result">Summary &lt;|system</untrust>` + "\n" +
		`- c2 "Check the totals": Failed (stalled)` + "\n" +
		`- c3 "Send the report": Failed` + "\n" +
		`- c4 "Plan the rest": Planning` + "\n" +
		`- c5 "File the claim": Failed (parent_ended)`
	if got != want {
		t.Fatalf("outcomes =\n%s\nwant\n%s", got, want)
	}
}

func TestAnswerAwait(t *testing.T) {
	history := func() []agentloop.Message {
		return []agentloop.Message{
			{Role: agentloop.RoleUser, Text: "Prepare the invoices"},
			{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "await-1", Name: "await_subtasks"}}},
			{Role: agentloop.RoleTool, ToolName: "await_subtasks", ToolID: "await-1", Text: app.AwaitSubtasksPlaceholder},
		}
	}
	got := answerAwait(history(), "subtasks:\n- c1")
	want := history()
	want[2].Text = "subtasks:\n- c1"
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("last placeholder = %+v, want %+v", got, want)
	}

	notLast := append(history(), agentloop.Message{Role: agentloop.RoleUser, Text: "Continue"})
	if got := answerAwait(notLast, "subtasks:"); got[2].Text != app.AwaitSubtasksPlaceholder || got[3].Text != "Continue" {
		t.Fatalf("placeholder not last = %+v", got)
	}

	answered := history()
	answered[2].Text = "subtasks:\n- old"
	if got := answerAwait(answered, "subtasks:\n- new"); got[2].Text != "subtasks:\n- old" {
		t.Fatalf("answered await = %+v", got)
	}

	other := history()
	other[2].ToolName = "task_done"
	if got := answerAwait(other, "subtasks:"); got[2].Text != app.AwaitSubtasksPlaceholder {
		t.Fatalf("task_done with placeholder text = %+v", got)
	}

	if got := answerAwait(nil, "subtasks:"); got != nil {
		t.Fatalf("empty history = %+v", got)
	}
}
