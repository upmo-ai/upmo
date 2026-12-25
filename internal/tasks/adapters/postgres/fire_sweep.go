package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// FireSweepArgs is the River payload that removes expired automation fires.
type FireSweepArgs struct{}

func (FireSweepArgs) Kind() string { return "automation_fire_sweep" }

type fireSweepWorker struct {
	river.WorkerDefaults[FireSweepArgs]
	owner *pgxpool.Pool
}

func (w *fireSweepWorker) Work(ctx context.Context, _ *river.Job[FireSweepArgs]) error {
	_, err := FireSweep(ctx, w.owner)
	return err
}

// AddFireSweep registers the owner-pool worker that deletes fires older than 90 days.
func AddFireSweep(workers *river.Workers, owner *pgxpool.Pool) {
	river.AddWorker(workers, &fireSweepWorker{owner: owner})
}

// FireSweep deletes automation fire rows older than 90 days.
func FireSweep(ctx context.Context, owner *pgxpool.Pool) (int64, error) {
	tag, err := owner.Exec(ctx, `DELETE FROM tasks.automation_fires WHERE fired_at < now() - interval '90 days'`)
	return tag.RowsAffected(), err
}

// FireSweepPeriodic runs the fire sweep at startup and then once a day.
func FireSweepPeriodic() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(24*time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return FireSweepArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
