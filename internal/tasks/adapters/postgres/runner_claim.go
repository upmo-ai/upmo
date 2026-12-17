package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

var errBadMsgs = errors.New("tasks: negative message count")

// ClaimState is the task and run state returned by ClaimRun.
type ClaimState struct {
	Token       string
	Status      domain.Status
	Tainted     bool
	PrivateRead bool
	TurnSeq     int
	MsgSeq      int
}

// ClaimRun acquires or takes over an expired runner lease for turn on runID.
func (s Store) ClaimRun(ctx context.Context, access app.Access, taskID, runID string, turn int) (ClaimState, error) {
	if _, err := uuid.Parse(access.UserID); err != nil || !hasPermission(access.Allow, "task:edit") {
		return ClaimState{}, app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return ClaimState{}, app.ErrTask
	}
	if _, err := uuid.Parse(runID); err != nil {
		return ClaimState{}, app.ErrRun
	}
	liveAllow, liveTeams, err := s.liveRunnerAccess(ctx, access.UserID)
	if err != nil {
		return ClaimState{}, err
	}
	if !hasPermission(strings.Join(liveAllow, ","), "task:edit") {
		return ClaimState{}, app.ErrAccess
	}
	access.Allow = strings.Join(liveAllow, ",")
	access.Teams = "{" + strings.Join(liveTeams, ",") + "}"

	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return ClaimState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID, status, claimToken string
	var runnerOwned, paused, awaiting, tainted, privateRead, leaseLive bool
	var budget, held, spent int64
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, runner_owned, status, paused, awaiting, tainted, private_read,
		       COALESCE(claim_token::text, ''), COALESCE(lease_until >= now(), false),
		       budget, held, spent
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(
		&ownerID, &runnerOwned, &status, &paused, &awaiting, &tainted, &privateRead,
		&claimToken, &leaseLive, &budget, &held, &spent,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ClaimState{}, app.ErrGone
	}
	if err != nil {
		return ClaimState{}, fmt.Errorf("tasks: lock claim: %w", err)
	}
	if ownerID != access.UserID {
		return ClaimState{}, app.ErrAccess
	}

	var runState string
	var turnSeq, msgSeq int
	err = tx.QueryRow(ctx, `
		SELECT state, turn_seq, msg_seq
		FROM tasks.runs
		WHERE id = $1::uuid AND task_id = $2::uuid
		FOR UPDATE`, runID, taskID).Scan(&runState, &turnSeq, &msgSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return ClaimState{}, app.ErrNotRunnable
	}
	if err != nil {
		return ClaimState{}, fmt.Errorf("tasks: lock run claim: %w", err)
	}

	// Replay check runs before runnable checks so settled turns always return ErrAlready.
	if turn <= turnSeq {
		return ClaimState{}, app.ErrAlready
	}

	if !runnerOwned ||
		domain.RunState(runState) != domain.RunAdmitted ||
		!isRunnerActiveStatus(domain.Status(status)) ||
		paused || awaiting {
		return ClaimState{}, app.ErrNotRunnable
	}

	var pending bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tasks.approvals
			WHERE task_id = $1::uuid AND state = 'pending'
		)`, taskID).Scan(&pending); err != nil {
		return ClaimState{}, fmt.Errorf("tasks: claim pending approval: %w", err)
	}
	if pending {
		return ClaimState{}, app.ErrNotRunnable
	}

	if claimToken != "" && leaseLive {
		return ClaimState{}, app.ErrBusy
	}

	if turn != turnSeq+1 {
		return ClaimState{}, app.ErrNotRunnable
	}

	// Charge what earlier claims spent at the gateway before a new claim runs.
	nowPaused, err := reconcileLocked(audit.WithRunner(ctx, audit.CredentialRun), tx, taskID, lockedTask{
		budget: budget, held: held, spent: spent, paused: paused, claimToken: claimToken, leaseLive: leaseLive,
	})
	if err != nil {
		return ClaimState{}, err
	}
	if nowPaused {
		if err := tx.Commit(ctx); err != nil {
			return ClaimState{}, err
		}
		return ClaimState{}, app.ErrNotRunnable
	}

	var token string
	err = tx.QueryRow(ctx, `
		UPDATE tasks.tasks
		SET claim_token = uuidv7(),
		    lease_until = now() + ($2::bigint * interval '1 microsecond'),
		    reserved = 0,
		    updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
		RETURNING claim_token::text`, taskID, app.ClaimLease.Microseconds()).Scan(&token)
	if errors.Is(err, pgx.ErrNoRows) {
		return ClaimState{}, app.ErrGone
	}
	if err != nil {
		return ClaimState{}, fmt.Errorf("tasks: take claim: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return ClaimState{}, err
	}
	return ClaimState{
		Token:       token,
		Status:      domain.Status(status),
		Tainted:     tainted,
		PrivateRead: privateRead,
		TurnSeq:     turnSeq,
		MsgSeq:      msgSeq,
	}, nil
}

func (s Store) liveRunnerAccess(ctx context.Context, userID string) ([]string, []string, error) {
	if s.Runner == nil {
		return nil, nil, fmt.Errorf("tasks: no runner database")
	}
	if _, err := uuid.Parse(userID); err != nil {
		return nil, nil, app.ErrAccess
	}
	var active bool
	var allow, teams []string
	err := s.Runner.QueryRow(ctx, `
		SELECT active, allow, teams::text[]
		FROM identity.runner_access($1::uuid)`, userID).Scan(&active, &allow, &teams)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !active {
		return nil, nil, app.ErrAccess
	}
	if err != nil {
		return nil, nil, fmt.Errorf("tasks: read live runner access: %w", err)
	}
	return allow, teams, nil
}

// Reserve holds x micro-USD against a live runner claim, pausing on budget exhaustion.
func (s Store) Reserve(ctx context.Context, access app.Access, taskID, token string, x int64) error {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return app.ErrTask
	}

	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID, claimToken string
	var budget, held, spent, reserved int64
	var paused, leaseLive bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, budget, held, spent, reserved, paused,
		       COALESCE(claim_token::text, ''), COALESCE(lease_until >= now(), false)
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(
		&ownerID, &budget, &held, &spent, &reserved, &paused,
		&claimToken, &leaseLive,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock reserve: %w", err)
	}
	if ownerID != access.UserID {
		return app.ErrAccess
	}
	if _, err := uuid.Parse(token); err != nil || claimToken == "" || claimToken != token || !leaseLive {
		return app.ErrFenced
	}
	if x <= 0 || paused {
		return app.ErrNotRunnable
	}
	if reserved != 0 {
		return app.ErrReserved
	}

	// held <= budget <= 1_000_000_000 and spent >= 0, so (budget - held) - spent stays in int64.
	remaining := (budget - held) - spent
	if remaining < x {
		tag, err := tx.Exec(ctx, `
			UPDATE tasks.tasks
			SET paused = true, updated_at = now()
			WHERE id = $1::uuid
			  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid`, taskID)
		if err != nil {
			return fmt.Errorf("tasks: pause reserve: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return app.ErrGone
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return app.ErrReserve
	}

	tag, err := tx.Exec(ctx, `
		UPDATE tasks.tasks
		SET reserved = $2, updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid`, taskID, x)
	if err != nil {
		return fmt.Errorf("tasks: set reserved: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrGone
	}
	return tx.Commit(ctx)
}

// CheckClaim verifies that token still holds a live runner claim on taskID.
func (s Store) CheckClaim(ctx context.Context, access app.Access, taskID, token string) error {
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

	var ownerID, claimToken string
	var leaseLive bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text,
		       COALESCE(claim_token::text, ''), COALESCE(lease_until >= now(), false)
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&ownerID, &claimToken, &leaseLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: check claim: %w", err)
	}
	if ownerID != access.UserID {
		return app.ErrAccess
	}
	if claimToken == "" || claimToken != token || !leaseLive {
		return app.ErrFenced
	}
	return tx.Commit(ctx)
}

// Release clears the claim and reservation only if claim_token still matches token.
func (s Store) Release(ctx context.Context, access app.Access, taskID, token string) error {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return app.ErrTask
	}
	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID string
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock release: %w", err)
	}
	if ownerID != access.UserID {
		return app.ErrAccess
	}
	if _, err := uuid.Parse(token); err != nil {
		return tx.Commit(ctx)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE tasks.tasks
		SET claim_token = NULL,
		    lease_until = NULL,
		    reserved = 0,
		    updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
		  AND claim_token = $2::uuid`, taskID, token); err != nil {
		return fmt.Errorf("tasks: release claim: %w", err)
	}
	return tx.Commit(ctx)
}

// SettleTx settles a live claim inside the caller's runner transaction.
func (s Store) SettleTx(ctx context.Context, tx pgx.Tx, taskID, runID, token string, actual int64, seqStart, msgs int) error {
	if _, err := uuid.Parse(taskID); err != nil {
		return app.ErrTask
	}
	if _, err := uuid.Parse(runID); err != nil {
		return app.ErrRun
	}
	if _, err := uuid.Parse(token); err != nil {
		return app.ErrFenced
	}
	if actual < 0 {
		return domain.ErrBudget
	}
	if msgs < 0 {
		return errBadMsgs
	}

	var budget, held, spent int64
	var paused bool
	var claimToken string
	err := tx.QueryRow(ctx, `
		SELECT budget, held, spent, paused, COALESCE(claim_token::text, '')
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&budget, &held, &spent, &paused, &claimToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock settle: %w", err)
	}
	if claimToken == "" || claimToken != token {
		return app.ErrFenced
	}

	var msgSeq int
	err = tx.QueryRow(ctx, `
		SELECT msg_seq
		FROM tasks.runs
		WHERE id = $1::uuid AND task_id = $2::uuid
		FOR UPDATE`, runID, taskID).Scan(&msgSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrNotRunnable
	}
	if err != nil {
		return fmt.Errorf("tasks: lock run settle: %w", err)
	}
	if seqStart != msgSeq+1 {
		return app.ErrFenced
	}

	var rowCount, minSeq, maxSeq int
	if err := tx.QueryRow(ctx, `
		SELECT count(*), COALESCE(min(seq), 0), COALESCE(max(seq), 0)
		FROM tasks.turns
		WHERE run_id = $1::uuid AND task_id = $2::uuid AND seq > $3`,
		runID, taskID, msgSeq).Scan(&rowCount, &minSeq, &maxSeq); err != nil {
		return fmt.Errorf("tasks: verify turn rows: %w", err)
	}
	if rowCount != msgs || (msgs > 0 && (minSeq != seqStart || maxSeq != seqStart+msgs-1)) {
		return app.ErrFenced
	}

	if err := insertSettlement(ctx, tx, taskID, token, actual); err != nil {
		return err
	}
	nextSpent, nextPaused, err := applySettlementCharge(ctx, tx, taskID, budget, held, spent, actual, paused, true)
	if err != nil {
		return err
	}

	tag, err := tx.Exec(ctx, `
		UPDATE tasks.runs
		SET turn_seq = turn_seq + 1,
		    msg_seq = msg_seq + $3,
		    snoozes = 0
		WHERE id = $1::uuid AND task_id = $2::uuid`, runID, taskID, msgs)
	if err != nil {
		return fmt.Errorf("tasks: advance turn_seq: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return app.ErrNotRunnable
	}
	return audit.Record(ctx, tx, audit.Event{
		Action: audit.TaskSettle, Outcome: audit.Success, TargetID: taskID,
		Changes: audit.Changes{
			Fields: []string{"amount", "claim_token", "mode", "paused", "spent"},
			Values: map[string]audit.Change{
				"amount":      {To: actual},
				"claim_token": {To: token},
				"mode":        {To: "turn"},
				"paused":      {From: paused, To: nextPaused},
				"spent":       {From: spent, To: nextSpent},
			},
		},
	})
}

// SettleOrphan charges a lost or stopped claim without touching any live
// claim or reservation. A claim with gateway ledger rows settles at their
// total, any other claim at actual. It charges only the rise over an earlier
// settlement and returns app.ErrAlready when there is no rise.
func (s Store) SettleOrphan(ctx context.Context, access app.Access, taskID, token string, actual int64) error {
	if _, err := uuid.Parse(access.UserID); err != nil {
		return app.ErrAccess
	}
	if _, err := uuid.Parse(taskID); err != nil {
		return app.ErrTask
	}
	if _, err := uuid.Parse(token); err != nil {
		return app.ErrFenced
	}
	if actual < 0 {
		return domain.ErrBudget
	}

	tx, err := s.beginRunner(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID string
	var budget, held, spent int64
	var paused bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, budget, held, spent, paused
		FROM tasks.tasks
		WHERE id = $1::uuid
		FOR UPDATE`, taskID).Scan(&ownerID, &budget, &held, &spent, &paused)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("tasks: lock orphan settle: %w", err)
	}
	if ownerID != access.UserID {
		return app.ErrAccess
	}

	// A tagged claim settles at its gateway ledger total; an untagged one at the recorded actual.
	var ledgerTotal int64
	err = tx.QueryRow(ctx, `
		SELECT total_micro_usd FROM gateway.task_ledger_totals($1::uuid, $2::uuid)`, taskID, token).Scan(&ledgerTotal)
	target := actual
	switch {
	case err == nil:
		target = ledgerTotal
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("tasks: read ledger totals: %w", err)
	}

	var old int64
	settled := true
	err = tx.QueryRow(ctx, `
		SELECT amount FROM tasks.settlements
		WHERE task_id = $1::uuid AND claim_token = $2::uuid`, taskID, token).Scan(&old)
	if errors.Is(err, pgx.ErrNoRows) {
		settled = false
	} else if err != nil {
		return fmt.Errorf("tasks: read orphan settlement: %w", err)
	}
	if settled && target <= old {
		return app.ErrAlready
	}

	if _, _, err := settleDelta(ctx, tx, taskID, token, target, old, budget, held, spent, paused, "orphan"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const (
	settleClearExactSQL = `
		UPDATE tasks.tasks
		SET spent = $2,
		    paused = $3,
		    reserved = 0,
		    claim_token = NULL,
		    lease_until = NULL,
		    updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid`

	settleClearSaturateSQL = `
		UPDATE tasks.tasks
		SET spent = CASE WHEN $2::bigint > 9223372036854775807 - spent THEN 9223372036854775807 ELSE spent + $2::bigint END,
		    paused = paused OR (CASE WHEN $2::bigint > 9223372036854775807 - spent THEN 9223372036854775807 ELSE spent + $2::bigint END) >= budget - held,
		    reserved = 0,
		    claim_token = NULL,
		    lease_until = NULL,
		    updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
		RETURNING spent, paused`

	settleOrphanExactSQL = `
		UPDATE tasks.tasks
		SET spent = $2,
		    paused = $3,
		    updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid`

	settleOrphanSaturateSQL = `
		UPDATE tasks.tasks
		SET spent = CASE WHEN $2::bigint > 9223372036854775807 - spent THEN 9223372036854775807 ELSE spent + $2::bigint END,
		    paused = paused OR (CASE WHEN $2::bigint > 9223372036854775807 - spent THEN 9223372036854775807 ELSE spent + $2::bigint END) >= budget - held,
		    updated_at = now()
		WHERE id = $1::uuid
		  AND owner_user_id = NULLIF(current_setting('upmo.user_id', true), '')::uuid
		RETURNING spent, paused`
)

func insertSettlement(ctx context.Context, tx pgx.Tx, taskID, token string, actual int64) error {
	tag, err := tx.Exec(ctx, `
		INSERT INTO tasks.settlements (task_id, claim_token, amount)
		VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (task_id, claim_token) DO NOTHING`, taskID, token, actual)
	if err != nil {
		return fmt.Errorf("tasks: insert settlement: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return app.ErrAlready
	}
	return nil
}

func applySettlementCharge(ctx context.Context, tx pgx.Tx, taskID string, budget, held, spent, actual int64, paused, clearClaim bool) (int64, bool, error) {
	nextSpent, nextPaused, chargeErr := domain.Charge(budget, spent, actual, paused)
	if chargeErr != nil {
		if !errors.Is(chargeErr, domain.ErrExhausted) && !errors.Is(chargeErr, domain.ErrBudget) {
			return 0, false, chargeErr
		}
		query := settleOrphanSaturateSQL
		if clearClaim {
			query = settleClearSaturateSQL
		}
		if err := tx.QueryRow(ctx, query, taskID, actual).Scan(&nextSpent, &nextPaused); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return 0, false, app.ErrGone
			}
			return 0, false, fmt.Errorf("tasks: settle task: %w", err)
		}
		return nextSpent, nextPaused, nil
	}
	nextPaused = nextPaused || nextSpent >= budget-held
	query := settleOrphanExactSQL
	if clearClaim {
		query = settleClearExactSQL
	}
	tag, err := tx.Exec(ctx, query, taskID, nextSpent, nextPaused)
	if err != nil {
		return 0, false, fmt.Errorf("tasks: settle task: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return 0, false, app.ErrGone
	}
	return nextSpent, nextPaused, nil
}

func hasPermission(allow, want string) bool {
	for _, part := range strings.Split(allow, ",") {
		if strings.TrimSpace(part) == want {
			return true
		}
	}
	return false
}
