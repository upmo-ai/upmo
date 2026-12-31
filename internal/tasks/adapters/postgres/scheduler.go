package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

type DueAutomation struct {
	ID, OwnerID, Kind, Spec, Zone string
	ArmedAt, NextFireAt           *time.Time
}

// Scheduler coordinates durable claims and finalization for due automations.
type Scheduler struct {
	Store  Store
	Gate   app.AutoGate
	Now    func() time.Time
	Logger *slog.Logger
}

// Tick processes due scheduled automations once.
func (s Scheduler) Tick(ctx context.Context) error {
	if s.Store.Runner == nil {
		return errors.New("tasks: no runner database")
	}
	rows, err := s.Store.Runner.Query(ctx, `SELECT id::text, owner_user_id::text, kind, spec, time_zone, armed_at, next_fire_at FROM tasks.automations_due(64)`)
	if err != nil {
		return err
	}
	var due []DueAutomation
	for rows.Next() {
		var item DueAutomation
		if err := rows.Scan(&item.ID, &item.OwnerID, &item.Kind, &item.Spec, &item.Zone, &item.ArmedAt, &item.NextFireAt); err != nil {
			rows.Close()
			return err
		}
		due = append(due, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range due {
		if err := s.ClaimScheduled(ctx, item); err != nil && s.Logger != nil {
			s.Logger.Error("claim scheduled automation", "error", err, "automation", item.ID)
		}
		if err := s.FinalizeScheduled(ctx, item); err != nil && s.Logger != nil {
			s.Logger.Error("finalize scheduled automation", "error", err, "automation", item.ID)
		}
	}
	return nil
}

func (s Scheduler) nowTx(ctx context.Context, tx pgx.Tx) (time.Time, error) {
	if s.Now != nil {
		return s.Now().UTC(), nil
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return time.Time{}, err
	}
	return now.UTC(), nil
}

func (s Scheduler) ClaimScheduled(ctx context.Context, due DueAutomation) error {
	tx, err := s.Store.beginRunner(ctx, app.Access{UserID: due.OwnerID})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockOwnerAdmission(ctx, tx, due.OwnerID); err != nil {
		return err
	}
	var kind, spec, zone, mode string
	var armed, next *time.Time
	var pending bool
	err = tx.QueryRow(ctx, `SELECT kind, spec, time_zone, mode, armed_at, next_fire_at, scheduled_pending FROM tasks.automations WHERE id=$1::uuid AND owner_user_id=$2::uuid FOR UPDATE SKIP LOCKED`, due.ID, due.OwnerID).Scan(&kind, &spec, &zone, &mode, &armed, &next, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	if mode == domain.ModeOff || armed == nil {
		return tx.Commit(ctx)
	}
	schedule, err := domain.ParseSchedule(kind, spec, zone)
	if err != nil {
		return fmt.Errorf("tasks: parse scheduled automation: %w", err)
	}
	now, err := s.nowTx(ctx, tx)
	if err != nil {
		return err
	}
	first := next
	if first == nil {
		value, ok := schedule.FirstDue(*armed)
		if !ok {
			return tx.Commit(ctx)
		}
		first = &value
	}
	if kind == domain.KindOnce {
		key := kind + ":" + first.UTC().Format(time.RFC3339)
		var terminal bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2 AND outcome IN ('opened','skipped','refused'))`, due.ID, key).Scan(&terminal); err != nil {
			return err
		}
		if terminal {
			_, err = tx.Exec(ctx, `UPDATE tasks.automations SET mode='off', scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, due.ID)
			return errOrCommit(ctx, tx, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET next_fire_at=$2, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, due.ID, *first); err != nil {
			return err
		}
		if !first.After(now) {
			if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id,dedup_key,outcome,reason) VALUES ($1::uuid,$2,'pending','scheduled') ON CONFLICT DO NOTHING`, due.ID, key); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, due.ID); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	}

	slot := *first
	claimed := 0
	for !slot.After(now) && claimed < 16 {
		key := kind + ":" + slot.UTC().Format(time.RFC3339)
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id,dedup_key,outcome,reason) VALUES ($1::uuid,$2,'pending','scheduled') ON CONFLICT DO NOTHING`, due.ID, key); err != nil {
			return err
		}
		claimed++
		nextSlot, ok := schedule.NextAfter(slot)
		if !ok {
			return tx.Commit(ctx)
		}
		slot = nextSlot
	}
	nextFire := slot
	if claimed < 16 || slot.After(now) {
		var ok bool
		nextFire, ok = schedule.Next(now)
		if !ok {
			return tx.Commit(ctx)
		}
	}
	_, err = tx.Exec(ctx, `UPDATE tasks.automations SET next_fire_at=$2, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, due.ID, nextFire)
	return errOrCommit(ctx, tx, err)
}

func errOrCommit(ctx context.Context, tx pgx.Tx, err error) error {
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s Scheduler) FinalizeScheduled(ctx context.Context, due DueAutomation) error {
	tx, err := s.Store.beginRunner(ctx, app.Access{UserID: due.OwnerID})
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT dedup_key FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending' AND reason='scheduled' ORDER BY dedup_key`, due.ID)
	if err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			_ = tx.Rollback(ctx)
			return err
		}
		keys = append(keys, key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	var firstErr error
	for _, key := range keys {
		if err := s.finalizeKey(ctx, due, key); err != nil {
			if s.Logger != nil {
				s.Logger.Error("finalize scheduled key", "error", err, "automation", due.ID, "key", key)
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (s Scheduler) finalizeKey(ctx context.Context, due DueAutomation, key string) error {
	_, suffix, ok := strings.Cut(key, ":")
	if !ok {
		return fmt.Errorf("tasks: scheduled key: %q", key)
	}
	at, err := time.Parse(time.RFC3339, suffix)
	if err != nil {
		return fmt.Errorf("tasks: scheduled key: %w", err)
	}
	tx, err := s.Store.beginRunner(ctx, app.Access{UserID: due.OwnerID})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockOwnerAdmission(ctx, tx, due.OwnerID); err != nil {
		return err
	}
	var kind, mode, reason, owner string
	err = tx.QueryRow(ctx, `SELECT kind, mode, reason, owner_user_id::text FROM tasks.automations WHERE id=$1::uuid AND owner_user_id=$2::uuid FOR UPDATE`, due.ID, due.OwnerID).Scan(&kind, &mode, &reason, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	// An edit, a switch-off or a reassign may have ended the claim since it
	// was read; then there is nothing left to finish.
	var claimed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2 AND outcome='pending' AND reason='scheduled')`, due.ID, key).Scan(&claimed); err != nil {
		return err
	}
	if !claimed {
		return tx.Commit(ctx)
	}
	if reason == domain.ReasonOwnerLeft {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonOwnerLeft)
	}
	if reason == domain.ReasonBreaker {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonBreaker)
	}
	if mode != domain.ModeOn {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonDisabled)
	}
	now, err := s.nowTx(ctx, tx)
	if err != nil {
		return err
	}
	if at.After(now) {
		return tx.Commit(ctx)
	}
	if now.Sub(at) >= time.Hour {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonMissed)
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks.tasks WHERE automation_id=$1::uuid AND status NOT IN ('Done','Failed') AND pause_reason IS DISTINCT FROM 'ended')`, due.ID).Scan(&open); err != nil {
		return err
	}
	if open {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonPreviousOpen)
	}
	var active bool
	var allow []string
	err = tx.QueryRow(ctx, `SELECT active, allow FROM identity.runner_access($1::uuid)`, due.OwnerID).Scan(&active, &allow)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonOwnerLeft)
	}
	if err != nil {
		return err
	}
	if !active || !hasPermission(strings.Join(allow, ","), "task:create") || !hasPermission(strings.Join(allow, ","), "task:edit") {
		return s.finishLocked(ctx, tx, due.ID, key, kind, domain.OutcomeSkipped, domain.ReasonOwnerLeft)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	_, _, err = app.FireScheduled(ctx, s.Store, s.Gate, app.Access{UserID: due.OwnerID, Allow: strings.Join(allow, ",")}, due.ID, key)
	var notOpened domain.NotOpened
	switch {
	case err == nil, errors.As(err, &notOpened):
		return nil
	case errors.Is(err, app.ErrAccess):
		if s.Logger != nil {
			s.Logger.Error("scheduled automation access", "error", err, "automation", due.ID)
		}
		return s.finish(ctx, due, key, domain.OutcomeSkipped, domain.ReasonOwnerLeft)
	case errors.Is(err, app.ErrBusy), errors.Is(err, app.ErrRunnerUnavailable):
		return nil
	default:
		return err
	}
}

func (s Scheduler) finishLocked(ctx context.Context, tx pgx.Tx, automationID, key, kind, outcome, reason string) error {
	tag, err := tx.Exec(ctx, `UPDATE tasks.automation_fires SET outcome=$3, reason=$4 WHERE automation_id=$1::uuid AND dedup_key=$2 AND outcome='pending'`, automationID, key, outcome, reason)
	if err != nil {
		return err
	}
	// The claim was already ended: leave the automation, a once included, as it is.
	if tag.RowsAffected() == 0 {
		return tx.Commit(ctx)
	}
	_, err = tx.Exec(ctx, `UPDATE tasks.automations SET mode=CASE WHEN $2='once' THEN 'off' ELSE mode END, scheduled_pending=EXISTS(SELECT 1 FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') WHERE id=$1::uuid`, automationID, kind)
	return errOrCommit(ctx, tx, err)
}

func (s Scheduler) finish(ctx context.Context, due DueAutomation, key, outcome, reason string) error {
	tx, err := s.Store.beginRunner(ctx, app.Access{UserID: due.OwnerID})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockOwnerAdmission(ctx, tx, due.OwnerID); err != nil {
		return err
	}
	var kind string
	if err := tx.QueryRow(ctx, `SELECT kind FROM tasks.automations WHERE id=$1::uuid AND owner_user_id=$2::uuid FOR UPDATE`, due.ID, due.OwnerID).Scan(&kind); errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	} else if err != nil {
		return err
	}
	return s.finishLocked(ctx, tx, due.ID, key, kind, outcome, reason)
}

type SchedulerArgs struct{}

func (SchedulerArgs) Kind() string { return "automation_scheduler" }

type schedulerWorker struct {
	river.WorkerDefaults[SchedulerArgs]
	Scheduler Scheduler
}

func (w *schedulerWorker) Timeout(*river.Job[SchedulerArgs]) time.Duration { return 30 * time.Second }
func (w *schedulerWorker) Work(ctx context.Context, _ *river.Job[SchedulerArgs]) error {
	return w.Scheduler.Tick(ctx)
}

func AddScheduler(workers *river.Workers, scheduler Scheduler) {
	river.AddWorker(workers, &schedulerWorker{Scheduler: scheduler})
}

func SchedulerPeriodic() *river.PeriodicJob {
	return river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) {
		return SchedulerArgs{}, &river.InsertOpts{MaxAttempts: 1}
	}, &river.PeriodicJobOpts{RunOnStart: true})
}
