package app

import (
	"context"
	"time"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// TaskSummary is the part of the read model a list shows. Money is integer micro-USD.
type TaskSummary struct {
	ID    string
	Title string
	// State is the stored status. Server-side callers read it; a person sees Status.
	State  domain.Status
	Status domain.Shown
	// Phase is the stored status while it is a phase, else the last phase.
	Phase          domain.Status
	SpentMicroUSD  int64
	BudgetMicroUSD int64
	UpdatedAt      time.Time
	RunnerOwned    bool
	AgentID        string
	RunState       domain.RunState
	CanControl     bool
	CanEdit        bool
	PauseReason    domain.PauseReason
}

// TaskView is the read model of one task for the person who can see it.
type TaskView struct {
	TaskSummary
	Result   string
	Detail   string
	Subtasks []SubtaskView
	// Events are the task events and chat lines in time order.
	Events []Event
	// Plan is the stored plan, nil without one. Checks holds the latest check
	// of each planned criterion. Findings holds every review finding.
	Plan       *domain.TaskPlan
	PlanDigest string
	Checks     []domain.Check
	Findings   []domain.ReviewFinding
	// WaitingReason is the reason of the pending approval, empty when none waits.
	WaitingReason string
}

// SubtaskView is a direct child of a task.
type SubtaskView struct {
	ID     string
	Title  string
	Status domain.Shown
}

// Event is one line of a task's history: a transition or a chat message.
type Event struct {
	ID      string
	Time    time.Time
	Phase   domain.Status
	Type    string
	Message string
	// FromParent marks a chat line the parent task sent.
	FromParent bool
}

// MessageType is the Type of an Event that holds a chat line.
const MessageType = "message"

// TurnType is the Type of an Event that holds the text of a saved agent turn.
const TurnType = "turn"

// LiveType is the Type of an Event that holds the whole text so far of the
// agent turn in flight. Only a task stream sends it; "" clears it.
const LiveType = "live"

// LiveReader reads the live text of a task's turn in flight under the
// person's own row security. It reports false for no row the person may see.
type LiveReader interface {
	LiveText(ctx context.Context, access Access, taskID string) (string, bool, error)
}
