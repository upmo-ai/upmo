package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/audit"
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

	rows, err := tx.Query(ctx, `
		SELECT t.claim_token::text, t.total_micro_usd, COALESCE(s.amount, 0)
		FROM gateway.task_ledger_totals($1::uuid, NULL) AS t
		LEFT JOIN tasks.settlements AS s
		  ON s.task_id = t.task_id AND s.claim_token = t.claim_token
		WHERE s.task_id IS NULL OR s.amount < t.total_micro_usd
		ORDER BY t.claim_token`, taskID)
	if err != nil {
		return false, fmt.Errorf("tasks: read ledger totals: %w", err)
	}
	claims, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ledgerClaim, error) {
		var c ledgerClaim
		err := row.Scan(&c.token, &c.total, &c.old)
		return c, err
	})
	if err != nil {
		return false, fmt.Errorf("tasks: read ledger totals: %w", err)
	}

	spent, paused := task.spent, task.paused
	for _, c := range claims {
		if c.token == live {
			continue
		}
		if err := raiseSettlement(ctx, tx, taskID, c.token, c.total); err != nil {
			return false, err
		}
		delta := c.total - c.old
		if delta <= 0 {
			continue
		}
		// Each charge starts from the previous one's result: the exact path writes spent as a value.
		nextSpent, nextPaused, err := applySettlementCharge(ctx, tx, taskID, task.budget, task.held, spent, delta, paused, false)
		if err != nil {
			return false, err
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action: audit.TaskSettle, Outcome: audit.Success, TargetID: taskID,
			Changes: audit.Changes{
				Fields: []string{"amount", "claim_token", "mode", "paused", "spent"},
				Values: map[string]audit.Change{
					"amount":      {To: delta},
					"claim_token": {To: c.token},
					"mode":        {To: "reconcile"},
					"paused":      {From: paused, To: nextPaused},
					"spent":       {From: spent, To: nextSpent},
				},
			},
		}); err != nil {
			return false, err
		}
		spent, paused = nextSpent, nextPaused
	}
	return paused, nil
}

// raiseSettlement inserts the claim's settlement or raises its amount to
// target. It never lowers an amount.
func raiseSettlement(ctx context.Context, tx pgx.Tx, taskID, token string, target int64) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO tasks.settlements (task_id, claim_token, amount)
		VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (task_id, claim_token) DO UPDATE
		  SET amount = EXCLUDED.amount
		  WHERE tasks.settlements.amount < EXCLUDED.amount`, taskID, token, target)
	if err != nil {
		return fmt.Errorf("tasks: raise settlement: %w", err)
	}
	return nil
}
