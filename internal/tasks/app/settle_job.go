package app

import "github.com/riverqueue/river"

// SettleJobArgs is the River payload for durably settling an orphaned runner claim.
type SettleJobArgs struct {
	TaskID string `json:"task_id"`
	UserID string `json:"user_id"`
	Token  string `json:"token"`
}

// Kind is the River job kind.
func (SettleJobArgs) Kind() string { return "task_settle" }

// InsertOpts configures queue and retry settings for task_settle jobs.
func (SettleJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: RunQueue, MaxAttempts: 25}
}
