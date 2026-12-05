package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
)

// SettleWorker durably settles recorded orphan charges for a runner claim.
type SettleWorker struct {
	river.WorkerDefaults[app.SettleJobArgs]
	Store Store
}

// AddSettleWorker registers SettleWorker on workers.
func AddSettleWorker(workers *river.Workers, store Store) {
	river.AddWorker(workers, &SettleWorker{Store: store})
}

// EnqueueOrphanSettle records an orphan charge and enqueues a task_settle job
// in one upmo_runner transaction.
func (s Store) EnqueueOrphanSettle(ctx context.Context, access app.Access, taskID, token string, cost int64) error {
	if cost <= 0 {
		return nil
	}
	if _, err := uuid.Parse(access.UserID); err != nil {
		return app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return app.ErrTask
	}
	if _, err := uuid.Parse(token); err != nil {
		return app.ErrFenced
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks.orphan_charges (task_id, token, amount)
		VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (task_id, token) DO NOTHING`, taskID, token, cost); err != nil {
		return fmt.Errorf("tasks: record orphan charge: %w", err)
	}
	encoded, err := json.Marshal(app.SettleJobArgs{
		TaskID: taskID,
		UserID: access.UserID,
		Token:  token,
	})
	if err != nil {
		return fmt.Errorf("tasks: encode settle job: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO platform.river_job (args, kind, max_attempts, queue)
		VALUES ($1::jsonb, 'task_settle', 25, $2)`, encoded, app.RunQueue); err != nil {
		return fmt.Errorf("tasks: enqueue settle job: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('platform.river_insert', '{"queue":"task_run"}')`); err != nil {
		return fmt.Errorf("tasks: notify task settle: %w", err)
	}
	return tx.Commit(ctx)
}

// Work reads the recorded orphan charge under owner RLS and settles it once.
func (w SettleWorker) Work(ctx context.Context, job *river.Job[app.SettleJobArgs]) error {
	args := job.Args
	if !uuidOK(args.TaskID) || !uuidOK(args.UserID) || !uuidOK(args.Token) {
		return river.JobCancel(app.ErrTask)
	}
	access := app.Access{UserID: args.UserID, Allow: "task:edit"}
	tx, err := w.Store.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	var amount int64
	err = tx.QueryRow(ctx, `
		SELECT oc.amount
		FROM tasks.orphan_charges AS oc
		JOIN tasks.tasks AS task ON task.id = oc.task_id
		WHERE oc.task_id = $1::uuid AND oc.token = $2::uuid`, args.TaskID, args.Token).Scan(&amount)
	_ = tx.Rollback(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return river.JobCancel(app.ErrGone)
	}
	if err != nil {
		return fmt.Errorf("tasks: read orphan charge: %w", err)
	}

	err = w.Store.SettleOrphan(audit.WithRunner(ctx, audit.CredentialRun), access, args.TaskID, args.Token, amount)
	if err == nil || errors.Is(err, app.ErrAlready) {
		return nil
	}
	if errors.Is(err, app.ErrGone) || errors.Is(err, app.ErrAccess) {
		return river.JobCancel(err)
	}
	return err
}
