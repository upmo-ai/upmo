package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
	allow, teams, err := w.Store.liveRunnerAccess(ctx, userID)
	if errors.Is(err, app.ErrAccess) {
		return w.failQueuedLostAccess(ctx, userID)
	}
	if err != nil {
		return err
	}
	joined := stringsJoin(allow)
	if !hasPermission(joined, "task:edit") {
		return w.failQueuedLostAccess(ctx, userID)
	}
	// Paused tasks give their slots back before the queue is admitted; a failed
	// release is returned at the end so River retries, and the queue still moves.
	releaseErr := w.Store.ReleasePaused(ctx, userID)
	if w.Store.Enqueuer == nil || w.Store.RunnerReady == nil || !w.Store.RunnerReady() {
		return errors.Join(app.ErrRunnerUnavailable, releaseErr)
	}
	access := app.Access{
		UserID: userID,
		Allow:  joined,
		Teams:  "{" + strings.Join(teams, ",") + "}",
	}
	// Wake awaiting parents whose last subtask finished, then admit their runs.
	if _, err := w.Store.WakeParents(ctx, access); err != nil {
		return errors.Join(err, releaseErr)
	}
	_, err = app.Sweep(ctx, w.Store, access)
	return errors.Join(err, releaseErr)
}

type queuedRunnerTask struct {
	TaskID string
	RunID  string
}

func (s Store) listQueuedRunnerTasks(ctx context.Context, userID string) ([]queuedRunnerTask, error) {
	tx, err := s.beginRunner(ctx, app.Access{UserID: userID})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockOwnerAdmission(ctx, tx, userID); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT item.task_id, item.run_id
		FROM (
			SELECT task.id::text AS task_id, run.id::text AS run_id, run.created_at AS at
			FROM tasks.runs AS run
			JOIN tasks.tasks AS task ON task.id = run.task_id
			WHERE task.owner_user_id = $1::uuid
			  AND task.runner_owned
			  AND NOT task.paused
			  AND task.status IN ('Planning', 'Working', 'Verifying')
			  AND run.state = 'queued'
			UNION ALL
			-- An awaiting parent holds no run; it fails on lost access like a queued task.
			SELECT task.id::text, '', task.updated_at
			FROM tasks.tasks AS task
			WHERE task.owner_user_id = $1::uuid
			  AND task.runner_owned
			  AND NOT task.paused
			  AND task.status = 'Working'
			  AND task.awaiting
			UNION ALL
			-- A paused task fails on lost access whatever its reason, with or without a run.
			SELECT task.id::text, '', task.updated_at
			FROM tasks.tasks AS task
			WHERE task.owner_user_id = $1::uuid
			  AND task.runner_owned
			  AND task.paused
			  AND task.status IN ('Planning', 'Working', 'Verifying')
		) AS item
		ORDER BY item.run_id = '', item.at, item.run_id, item.task_id`, userID)
	if err != nil {
		return nil, fmt.Errorf("tasks: list queued runner tasks: %w", err)
	}
	defer rows.Close()

	var out []queuedRunnerTask
	for rows.Next() {
		var item queuedRunnerTask
		if err := rows.Scan(&item.TaskID, &item.RunID); err != nil {
			return nil, fmt.Errorf("tasks: scan queued runner task: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tasks: iterate queued runner tasks: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (w SweepWorker) failQueuedLostAccess(ctx context.Context, userID string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	items, err := w.Store.listQueuedRunnerTasks(cleanup, userID)
	if err != nil {
		return river.JobSnooze(app.SnoozeBase)
	}
	busy := false
	for _, item := range items {
		outcome, err := w.Store.FailLostAccess(cleanup, userID, item.TaskID, item.RunID, "")
		if err != nil {
			if errors.Is(err, app.ErrAccess) {
				continue
			}
			return river.JobSnooze(app.SnoozeBase)
		}
		if outcome == LostIntact {
			return river.JobSnooze(app.SnoozeBase)
		}
		busy = busy || outcome == LostBusy
	}
	// A task under a live lease fails on a later run of the job, once the claim is gone.
	if busy {
		return river.JobSnooze(app.SnoozeBase)
	}
	return nil
}
