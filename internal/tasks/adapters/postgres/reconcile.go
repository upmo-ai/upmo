package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
)

// lockedTask is the task row read under its FOR UPDATE lock.
type lockedTask struct {
	budget, held, spent int64
	paused              bool
	claimToken          string
	leaseLive           bool
}

type ledgerClaim struct {
	token      string
	total, old int64
}

// reconcileLocked runs under the caller's task FOR UPDATE lock. It fences an
// expired claim, then raises every other claim's settlement to its gateway
// ledger total, charging and auditing only the positive delta. A ledger
// lookup error is returned so the caller rolls back the fence too. It
// reports whether the task is paused afterwards.
func reconcileLocked(ctx context.Context, tx pgx.Tx, taskID string, task lockedTask) (bool, error) {
	live := task.claimToken
	if live != "" && !task.leaseLive {
		if _, err := tx.Exec(ctx, `
			UPDATE tasks.tasks
			SET claim_token = NULL, lease_until = NULL, reserved = 0, updated_at = now()
			WHERE id = $1::uuid
			  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid`, taskID); err != nil {
			return false, fmt.Errorf("tasks: fence expired claim: %w", err)
		}
		live = ""
	}

	claims, err := unsettledClaims(ctx, tx, taskID)
	if err != nil {
		return false, fmt.Errorf("tasks: read ledger totals: %w", err)
	}

	spent, paused := task.spent, task.paused
	for _, c := range claims {
		if c.token == live {
			continue
		}
		// Each charge starts from the previous one's result: the exact path writes spent as a value.
		spent, paused, err = settleDelta(ctx, tx, taskID, c.token, c.total, c.old, task.budget, task.held, spent, paused, "reconcile")
		if err != nil {
			return false, err
		}
	}
	return paused, nil
}

func unsettledClaims(ctx context.Context, tx pgx.Tx, taskID string) ([]ledgerClaim, error) {
	rows, err := tx.Query(ctx, `
		SELECT t.claim_token::text, t.total_micro_usd, COALESCE(s.amount, 0)
		FROM gateway.task_ledger_totals($1::uuid, NULL) AS t
		LEFT JOIN tasks.settlements AS s
		  ON s.task_id = t.task_id AND s.claim_token = t.claim_token
		WHERE s.task_id IS NULL OR s.amount < t.total_micro_usd
		ORDER BY t.claim_token`, taskID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ledgerClaim, error) {
		var c ledgerClaim
		err := row.Scan(&c.token, &c.total, &c.old)
		return c, err
	})
}

// settleDelta raises the claim's settlement from old to target, then charges
// and audits only target - old. It returns spent and paused afterwards.
func settleDelta(ctx context.Context, tx pgx.Tx, taskID, token string, target, old, budget, held, spent int64, paused bool, mode string) (int64, bool, error) {
	if err := raiseSettlement(ctx, tx, taskID, token, target); err != nil {
		return 0, false, err
	}
	delta := target - old
	if delta <= 0 {
		return spent, paused, nil
	}
	nextSpent, nextPaused, err := applySettlementCharge(ctx, tx, taskID, budget, held, spent, delta, paused, false)
	if err != nil {
		return 0, false, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: audit.TaskSettle, Outcome: audit.Success, TargetID: taskID,
		Changes: audit.Changes{
			Fields: []string{"amount", "claim_token", "mode", "paused", "spent"},
			Values: map[string]audit.Change{
				"amount":      {To: delta},
				"claim_token": {To: token},
				"mode":        {To: mode},
				"paused":      {From: paused, To: nextPaused},
				"spent":       {From: spent, To: nextSpent},
			},
		},
	}); err != nil {
		return 0, false, err
	}
	return nextSpent, nextPaused, nil
}

// raiseSettlement inserts the claim's settlement or raises its amount to
// target. It never lowers an amount.
func raiseSettlement(ctx context.Context, tx pgx.Tx, taskID, token string, target int64) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO tasks.settlements (task_id, claim_token, amount)
		VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (task_id, claim_token) DO UPDATE SET amount = EXCLUDED.amount WHERE tasks.settlements.amount < EXCLUDED.amount`, taskID, token, target)
	if err != nil {
		return fmt.Errorf("tasks: raise settlement: %w", err)
	}
	return nil
}

// ReconcileOwner charges every task of ownerID for gateway ledger spend its
// settlements do not cover yet. Each task runs in its own runner
// transaction; a failed task does not stop the others.
func (s Store) ReconcileOwner(ctx context.Context, ownerID string) error {
	if !uuidOK(ownerID) {
		return app.ErrAccess
	}
	access := app.Access{UserID: ownerID, Allow: "task:edit"}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	// shortcut: rescans all tagged ledger rows per owner every 10 minutes, add a settled watermark when ledger rows per owner pass about 1e6.
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT t.task_id::text
		FROM gateway.task_ledger_totals(NULL, NULL) AS t
		LEFT JOIN tasks.settlements AS s
		  ON s.task_id = t.task_id AND s.claim_token = t.claim_token
		WHERE s.task_id IS NULL OR s.amount < t.total_micro_usd
		ORDER BY 1`)
	var taskIDs []string
	if err == nil {
		taskIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	_ = tx.Rollback(ctx)
	if err != nil {
		return fmt.Errorf("tasks: list reconcile tasks: %w", err)
	}

	ctx = audit.WithRunner(ctx, audit.CredentialService)
	var errs []error
	for _, taskID := range taskIDs {
		if err := s.reconcileTask(ctx, access, taskID); err != nil {
			errs = append(errs, fmt.Errorf("task %s: %w", taskID, err))
		}
	}
	return errors.Join(errs...)
}

func (s Store) reconcileTask(ctx context.Context, access app.Access, taskID string) error {
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var task lockedTask
	err = tx.QueryRow(ctx, `
		SELECT budget, held, spent, paused,
		       COALESCE(claim_token::text, ''), COALESCE(lease_until >= now(), false)
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&task.budget, &task.held, &task.spent, &task.paused, &task.claimToken, &task.leaseLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("tasks: lock reconcile: %w", err)
	}
	if _, err := reconcileLocked(ctx, tx, taskID, task); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReconcileWorker reconciles every person's tasks from the gateway ledger.
type ReconcileWorker struct {
	river.WorkerDefaults[app.ReconcileJobArgs]
	Store Store
}

// AddReconcileWorker registers ReconcileWorker on workers.
func AddReconcileWorker(workers *river.Workers, store Store) {
	river.AddWorker(workers, &ReconcileWorker{Store: store})
}

// Work reconciles each owner in turn, resumes tasks paused on a spend limit
// that is open again, frees the slots of the remaining paused tasks, and
// returns the joined errors so River retries.
func (w ReconcileWorker) Work(ctx context.Context, _ *river.Job[app.ReconcileJobArgs]) error {
	if w.Store.Pool == nil {
		return fmt.Errorf("tasks: no database")
	}
	rows, err := w.Store.Pool.Query(ctx, `SELECT id::text FROM identity.users ORDER BY id`)
	if err != nil {
		return fmt.Errorf("tasks: list reconcile owners: %w", err)
	}
	owners, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("tasks: list reconcile owners: %w", err)
	}
	var errs []error
	for _, owner := range owners {
		if err := w.Store.ReconcileOwner(ctx, owner); err != nil {
			errs = append(errs, fmt.Errorf("owner %s: %w", owner, err))
		}
		// Before the release: a limit-paused run that is still admitted must be
		// resumed on the same run, not ended and replaced.
		if err := w.Store.ResumeLimitPaused(ctx, owner); err != nil {
			errs = append(errs, fmt.Errorf("owner %s: %w", owner, err))
		}
		// A paused task whose claim died with its worker gives its slot back here.
		if err := w.Store.ReleasePaused(ctx, owner); err != nil {
			errs = append(errs, fmt.Errorf("owner %s: %w", owner, err))
		}
	}
	return errors.Join(errs...)
}
