package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	RunQueue           = "task_run"
	DefaultTaskWorkers = 4
	MaxSnoozes         = 5
	RunMaxAttempts     = 2
	SnoozeBase         = 30 * time.Second
	SnoozeCap          = 15 * time.Minute
)

// SnoozeDelay returns the backoff delay for the n-th consecutive snooze,
// doubling from SnoozeBase up to SnoozeCap without shift overflow.
func SnoozeDelay(n int) time.Duration {
	if n <= 1 {
		return SnoozeBase
	}
	d := SnoozeBase
	for i := 1; i < n; i++ {
		if d > SnoozeCap/2 {
			return SnoozeCap
		}
		d <<= 1
	}
	if d > SnoozeCap {
		return SnoozeCap
	}
	return d
}

type RunJobArgs struct {
	TaskID string `json:"task_id" river:"unique"`
	RunID  string `json:"run_id" river:"unique"`
	Seq    int    `json:"seq" river:"unique"`
	UserID string `json:"user_id"`
}

func (RunJobArgs) Kind() string { return "task_run" }

func (RunJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: RunQueue, MaxAttempts: RunMaxAttempts, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled}}}
}

type TaskRunner interface {
	RunTaskTurn(context.Context, *river.Job[RunJobArgs]) error
}

type runWorker struct {
	river.WorkerDefaults[RunJobArgs]
	runner TaskRunner
}

func AddRunWorker(workers *river.Workers, runner TaskRunner) {
	river.AddWorker(workers, &runWorker{runner: runner})
}

func (w *runWorker) Timeout(*river.Job[RunJobArgs]) time.Duration { return WorkerTimeout }

func (w *runWorker) Work(ctx context.Context, job *river.Job[RunJobArgs]) error {
	err := w.runner.RunTaskTurn(ctx, job)
	if err == nil {
		return nil
	}
	var snooze *river.JobSnoozeError
	var cancel *river.JobCancelError
	if errors.As(err, &snooze) || errors.As(err, &cancel) {
		return err
	}
	slog.Error("tasks: run turn returned plain error", "task_id", job.Args.TaskID, "run_id", job.Args.RunID, "error", err)
	return river.JobSnooze(SnoozeBase)
}
