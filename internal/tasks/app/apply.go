// Package app is the single writer for a task transition.
package app

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

var (
	// ErrAccess is a missing person or an empty allow list.
	ErrAccess = errors.New("tasks: access")
	// ErrTask is a task id that is not a UUID.
	ErrTask = errors.New("tasks: task")
	// ErrGone is a task this person cannot see.
	ErrGone = errors.New("tasks: no such task")
	// ErrRunnerOwned is a manual transition refused on a runner-owned task.
	ErrRunnerOwned = errors.New("tasks: runner owned")
	// ErrEnqueueHook means the runner turn store has no next-turn hook.
	ErrEnqueueHook = errors.New("tasks: enqueue hook required")
	// ErrRunnerUnavailable means auto_run cannot start because no task runner is ready or enqueue failed.
	ErrRunnerUnavailable = errors.New("tasks: runner unavailable")
	// ErrIdempotencyConflict means an Idempotency-Key was reused with a different payload.
	ErrIdempotencyConflict = errors.New("tasks: idempotency key reused")
	// ErrAgentUnusable means the requested agent does not exist, is disabled, or cannot be used by the caller.
	ErrAgentUnusable = errors.New("tasks: agent not usable")
	// ErrApprovalOwner means only the owner may decide an approval on a runner-owned task.
	ErrApprovalOwner = errors.New("tasks: only the owner decides this task")
)

// AutoOpenInput holds the normalized inputs for opening a runner-owned task.
type AutoOpenInput struct {
	Goal       string
	AgentID    string
	Budget     int64
	OpenKey    string
	OpenDigest string
}

// AutoOpenResult is the full task view returned by OpenAuto and whether it was an idempotent replay.
type AutoOpenResult struct {
	Task     TaskView
	Replayed bool
}

// AutoOpener opens a runner-owned task atomically with its first run and job.
type AutoOpener interface {
	LookupOpenKey(ctx context.Context, access Access, openKey string) (found bool, digest string, task TaskView, err error)
	OpenAuto(ctx context.Context, access Access, in AutoOpenInput) (AutoOpenResult, error)
}

// Access is the person and the allow list for this transaction.
// The database still decides what those permissions can see.
// Teams, SharedView and SharedEdit are uuid array literals; empty is "{}".
type Access struct {
	UserID     string
	Allow      string
	Teams      string
	SharedView string
	SharedEdit string
}

// Task is the status after a transition. ChatID is the id of the chat line a
// Chat transition stored, and empty for any other transition.
type Task struct {
	ID     string
	Status domain.Status
	Goal   string
	ChatID string
}

// Book applies transitions and records checks under a row lock.
type Book interface {
	Transition(ctx context.Context, access Access, taskID string, input domain.Input) (Task, error)
	Record(ctx context.Context, access Access, taskID string, checks []domain.Check, inputs map[int]string) (bool, error)
}

type WakeBook interface {
	Wake(ctx context.Context, access Access, taskID string) (TaskView, error)
}

// EndBook ends a runner-owned task for its owner.
type EndBook interface {
	EndTask(ctx context.Context, access Access, taskID string) (TaskView, error)
}

func WakeTask(ctx context.Context, book WakeBook, access Access, taskID string) (TaskView, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return TaskView{}, ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return TaskView{}, ErrTask
	}
	return book.Wake(ctx, access, taskID)
}

// EndTask validates the caller and ends a runner-owned task.
func EndTask(ctx context.Context, book EndBook, access Access, taskID string) (TaskView, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return TaskView{}, ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return TaskView{}, ErrTask
	}
	return book.EndTask(ctx, access, taskID)
}

// ApplyTransition validates the caller and delegates one transition.
func ApplyTransition(ctx context.Context, book Book, access Access, taskID string, input domain.Input) (Task, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return Task{}, ErrAccess
	}
	if taskID == "" {
		if input.Kind != domain.Open {
			return Task{}, domain.ErrInput
		}
	} else {
		if _, err := uuid.Parse(taskID); err != nil {
			return Task{}, ErrTask
		}
		if input.Kind == domain.Open {
			return Task{}, domain.ErrInput
		}
	}
	return book.Transition(ctx, access, taskID, input)
}

// RecordChecks validates the caller and records one batch of checks.
func RecordChecks(ctx context.Context, book Book, access Access, taskID string, checks []domain.Check, inputs map[int]string) (bool, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return false, ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return false, ErrTask
	}
	if len(checks) == 0 {
		return false, domain.ErrEvidence
	}
	return book.Record(ctx, access, taskID, checks, inputs)
}
