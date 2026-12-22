package app

import (
	"context"
	"errors"
	"strconv"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// ErrNoFinding is a finding this person cannot see, or one that does not exist.
var ErrNoFinding = errors.New("tasks: no such finding")

// ErrFindingSettled is an accept of a finding that is no longer open.
var ErrFindingSettled = errors.New("tasks: finding settled")

// FindingBook settles review findings. AcceptFinding accepts one open finding
// as the task owner and, when it clears a review_limit hold, wakes the task
// for verification, in one transaction.
type FindingBook interface {
	AcceptFinding(ctx context.Context, access Access, taskID string, seq int) (domain.ReviewFinding, error)
}

// AcceptFinding checks the caller and the path values, then accepts one finding.
func AcceptFinding(ctx context.Context, book FindingBook, access Access, taskID, seq string) (domain.ReviewFinding, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return domain.ReviewFinding{}, ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return domain.ReviewFinding{}, ErrTask
	}
	n, err := strconv.ParseInt(seq, 10, 32)
	if err != nil || n < 1 {
		return domain.ReviewFinding{}, ErrNoFinding
	}
	if book == nil {
		return domain.ReviewFinding{}, ErrGone
	}
	return book.AcceptFinding(ctx, access, taskID, int(n))
}
