package app

import (
	"time"

	"github.com/riverqueue/river"
)

// ReconcileJobArgs is the River payload for charging task spend from the
// gateway ledger that no settlement covers yet.
type ReconcileJobArgs struct{}

// Kind is the River job kind.
func (ReconcileJobArgs) Kind() string { return "task_reconcile" }

// InsertOpts configures queue and retry settings for task_reconcile jobs.
func (ReconcileJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: RunQueue, MaxAttempts: 3}
}

// ReconcilePeriodic runs the task ledger reconcile every ten minutes, including at startup.
func ReconcilePeriodic() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(10*time.Minute),
		func() (river.JobArgs, *river.InsertOpts) { return ReconcileJobArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
