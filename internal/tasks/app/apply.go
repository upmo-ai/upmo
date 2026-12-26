// Package app is the single writer for a task transition.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	// ErrProposalGone means the proposal an open names is not the person's live proposal.
	ErrProposalGone = errors.New("tasks: the proposal is gone")
)

// AutoOpenInput holds the normalized inputs for opening a runner-owned task.
// PlanApproval is the agent's preference; OpenAutoChecked sets it from the gate.
type AutoOpenInput struct {
	Goal         string
	AgentID      string
	Budget       int64
	OpenKey      string
	OpenDigest   string
	PlanApproval domain.PlanApproval
	// ProposalID is the proposal notice the open dismisses; "" is none.
	ProposalID string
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

// AutoGate is the readiness check every auto open passes before it opens:
// a registered task worker and an agent the person may use. AgentUsable
// also returns the agent's plan approval preference.
type AutoGate struct {
	Registered  func() bool
	AgentUsable func(ctx context.Context, userID, agentID string) (domain.PlanApproval, bool, error)
}

// Check fails closed: a missing hook or a failed lookup is ErrRunnerUnavailable.
// It returns the agent's plan approval preference.
func (g AutoGate) Check(ctx context.Context, userID, agentID string) (domain.PlanApproval, error) {
	if g.Registered == nil || !g.Registered() || g.AgentUsable == nil {
		return "", ErrRunnerUnavailable
	}
	pref, usable, err := g.AgentUsable(ctx, userID, agentID)
	if err != nil {
		return "", ErrRunnerUnavailable
	}
	if !usable {
		return "", ErrAgentUnusable
	}
	return pref, nil
}

// AutoOpenDigest is the digest of an auto open's payload that an open key
// is bound to. Its bytes must not change: stored open_digest rows replay by it.
func AutoOpenDigest(goal, agentID string, budget int64) (string, error) {
	return ProposalOpenDigest(goal, agentID, budget, "")
}

// ProposalOpenDigest is AutoOpenDigest with the proposal the open dismisses.
// An empty proposalID is left out, so its bytes equal AutoOpenDigest's.
func ProposalOpenDigest(goal, agentID string, budget int64, proposalID string) (string, error) {
	payload := struct {
		AutoRun    bool   `json:"auto_run"`
		Goal       string `json:"goal"`
		AgentID    string `json:"agent_id"`
		Budget     int64  `json:"budget"`
		ProposalID string `json:"proposal_id,omitempty"`
	}{
		AutoRun:    true,
		Goal:       goal,
		AgentID:    agentID,
		Budget:     budget,
		ProposalID: proposalID,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// ReplayAutoOpen finds the task an open key already opened. The bool is
// false on a miss; the same key with another digest is ErrIdempotencyConflict.
func ReplayAutoOpen(ctx context.Context, o AutoOpener, a Access, openKey, digest string) (AutoOpenResult, bool, error) {
	if o == nil {
		return AutoOpenResult{}, false, ErrRunnerUnavailable
	}
	found, existing, task, err := o.LookupOpenKey(ctx, a, openKey)
	if err != nil {
		return AutoOpenResult{}, false, err
	}
	if !found {
		return AutoOpenResult{}, false, nil
	}
	if existing != digest {
		return AutoOpenResult{}, false, ErrIdempotencyConflict
	}
	return AutoOpenResult{Task: task, Replayed: true}, true, nil
}

// OpenAutoChecked opens a runner-owned task after the gate passes.
func OpenAutoChecked(ctx context.Context, o AutoOpener, g AutoGate, a Access, in AutoOpenInput) (AutoOpenResult, error) {
	if o == nil {
		return AutoOpenResult{}, ErrRunnerUnavailable
	}
	pref, err := g.Check(ctx, a.UserID, in.AgentID)
	if err != nil {
		return AutoOpenResult{}, err
	}
	in.PlanApproval = pref
	return o.OpenAuto(ctx, a, in)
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

// EndTask validates the caller and ends a runner-owned task, then releases
// the sandbox it holds, as StepTask does for Done and Failed. A failed
// release does not undo the end: runtime logs it and sandboxd reclaims the
// sandbox at its TTL.
func EndTask(ctx context.Context, book EndBook, boxes Sandboxes, access Access, taskID string) (TaskView, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return TaskView{}, ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return TaskView{}, ErrTask
	}
	view, err := book.EndTask(ctx, access, taskID)
	if err != nil {
		return view, err
	}
	if boxes != nil {
		_ = boxes.Release(context.WithoutCancel(ctx), taskID)
	}
	return view, nil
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
