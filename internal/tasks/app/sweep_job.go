package app

import "github.com/riverqueue/river"

// SweepJobArgs is the River payload for admitting an owner's queued runs.
type SweepJobArgs struct {
	UserID string `json:"user_id"`
}

// Kind is the River job kind.
func (SweepJobArgs) Kind() string { return "task_sweep" }

// InsertOpts configures queue and retry settings for task_sweep jobs.
func (SweepJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: RunQueue, MaxAttempts: 25}
}
