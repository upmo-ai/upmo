package postgres

import (
	"context"
	"errors"
	"strings"

	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/tasks/app"
)

// SweepWorker drains queued runs for one task owner under live runner access.
type SweepWorker struct {
	river.WorkerDefaults[app.SweepJobArgs]
	Store Store
}

// AddSweepWorker registers SweepWorker on workers.
func AddSweepWorker(workers *river.Workers, store Store) {
	river.AddWorker(workers, &SweepWorker{Store: store})
}

// Work checks live runner access and admits queued runs oldest first for the owner.
func (w SweepWorker) Work(ctx context.Context, job *river.Job[app.SweepJobArgs]) error {
	userID := job.Args.UserID
	if !uuidOK(userID) {
		return river.JobCancel(app.ErrAccess)
	}
	if w.Store.Enqueuer == nil {
		return app.ErrRunnerUnavailable
	}
	allow, teams, err := w.Store.liveRunnerAccess(ctx, userID)
	if errors.Is(err, app.ErrAccess) {
		return nil
	}
	if err != nil {
		return err
	}
	joined := stringsJoin(allow)
	if !hasPermission(joined, "task:edit") {
		return nil
	}
	_, err = app.Sweep(ctx, w.Store, app.Access{
		UserID: userID,
		Allow:  joined,
		Teams:  "{" + strings.Join(teams, ",") + "}",
	})
	return err
}
