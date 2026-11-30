package app

import (
	"context"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	RunQueue           = "task_run"
	DefaultTaskWorkers = 4
	MaxSnoozes         = 5
	RunMaxAttempts     = 2
)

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
	return w.runner.RunTaskTurn(ctx, job)
}
