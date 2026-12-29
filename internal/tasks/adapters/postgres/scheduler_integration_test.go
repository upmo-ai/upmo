//go:build integration

package postgres_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func schedulerAutomation(t *testing.T, spec string) (*pgxpool.Pool, postgres.Store, app.AutoGate, string) {
	return schedulerAutomationKind(t, domain.KindCron, spec)
}

func schedulerAutomationKind(t *testing.T, kind, spec string) (*pgxpool.Pool, postgres.Store, app.AutoGate, string) {
	t.Helper()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Scheduled work", 40)
	id, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{
		Name: "Scheduled work", TemplateID: templateID, Kind: kind, Spec: spec, TimeZone: "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	return owner, store, gate, id
}

func setScheduledPending(t *testing.T, owner *pgxpool.Pool, id, key string, next *time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, $2, 'pending', 'scheduled')`, id, key); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automations SET next_fire_at=$2, scheduled_pending=true WHERE id=$1::uuid`, id, next); err != nil {
		t.Fatal(err)
	}
}

func setScheduledDue(t *testing.T, store postgres.Store, id string, due time.Time) {
	t.Helper()
	tx, err := store.Runner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at = $2 WHERE id = $1::uuid`, id, due); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func tickScheduler(t *testing.T, store postgres.Store, gate app.AutoGate, now time.Time) {
	t.Helper()
	if err := (postgres.Scheduler{Store: store, Gate: gate, Now: func() time.Time { return now }}).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulerTwoBrainsFireOnce(t *testing.T) {
	owner, store, gate, id := schedulerAutomation(t, "0 * * * *")
	now := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
	setScheduledDue(t, store, id, now)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- (postgres.Scheduler{Store: store, Gate: gate, Now: func() time.Time { return now }}).Tick(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var fires, tasks int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = 'cron:2026-01-02T09:00:00Z' AND outcome = 'opened'`, id).Scan(&fires); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, id).Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if fires != 1 || tasks != 1 {
		t.Fatalf("two brains = fires:%d tasks:%d, want 1:1", fires, tasks)
	}
}

func TestSchedulerSkipsOldSlotsAndFiresRecentSlot(t *testing.T) {
	owner, store, gate, id := schedulerAutomation(t, "0 * * * *")
	now := time.Date(2026, time.January, 2, 11, 30, 0, 0, time.UTC)
	setScheduledDue(t, store, id, time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC))
	tickScheduler(t, store, gate, now)
	for _, want := range []struct{ key, outcome, reason string }{
		{"cron:2026-01-02T09:00:00Z", "skipped", "missed"},
		{"cron:2026-01-02T10:00:00Z", "skipped", "missed"},
		{"cron:2026-01-02T11:00:00Z", "opened", ""},
	} {
		var outcome, reason string
		if err := owner.QueryRow(context.Background(), `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = $2`, id, want.key).Scan(&outcome, &reason); err != nil || outcome != want.outcome || reason != want.reason {
			t.Fatalf("%s = outcome:%q reason:%q err:%v; want %q/%q", want.key, outcome, reason, err, want.outcome, want.reason)
		}
	}
	var nextFire time.Time
	if err := owner.QueryRow(context.Background(), `SELECT next_fire_at FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&nextFire); err != nil {
		t.Fatal(err)
	}
	wantNext := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	if !nextFire.Equal(wantNext) {
		t.Fatalf("next_fire_at = %s, want %s", nextFire, wantNext)
	}
}

func TestSchedulerSkipsPreviousOpen(t *testing.T) {
	owner, store, gate, id := schedulerAutomation(t, "0 * * * *")
	now := time.Date(2026, time.January, 2, 9, 5, 0, 0, time.UTC)
	setScheduledDue(t, store, id, now.Add(-5*time.Minute))
	if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, "existing", nil, ""); err != nil {
		t.Fatal(err)
	}
	tickScheduler(t, store, gate, now)
	var outcome, reason string
	var taskID *string
	if err := owner.QueryRow(context.Background(), `SELECT outcome, reason, task_id::text FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = 'cron:2026-01-02T09:00:00Z'`, id).Scan(&outcome, &reason, &taskID); err != nil || outcome != "skipped" || reason != "previous_open" || taskID != nil {
		t.Fatalf("previous open = outcome:%q reason:%q taskID:%v err:%v", outcome, reason, taskID, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, id); got != 1 {
		t.Fatalf("tasks after previous_open skip = %d, want 1", got)
	}
}

func TestSchedulerOnceTerminalOutcomeTurnsOff(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	owner, store, gate, id := schedulerAutomationKind(t, domain.KindOnce, now.Format(time.RFC3339))
	for n := 0; n < domain.MaxFiresPerDay; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, "cap-"+time.Unix(int64(n), 0).UTC().Format("150405"), nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET paused=true, pause_reason='ended' WHERE automation_id=$1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	tickScheduler(t, store, gate, now)
	var outcome, reason, mode string
	var next *time.Time
	if err := owner.QueryRow(context.Background(), `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2`, id, "once:"+now.Format(time.RFC3339)).Scan(&outcome, &reason); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT mode, next_fire_at FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&mode, &next); err != nil {
		t.Fatal(err)
	}
	if outcome != domain.OutcomeRefused || reason != domain.ReasonDailyLimit || mode != domain.ModeOff || next != nil {
		t.Fatalf("once cap = %s/%s mode=%s next=%v", outcome, reason, mode, next)
	}
	t.Run("opened once turns off", func(t *testing.T) {
		owner, store, gate, id := schedulerAutomationKind(t, domain.KindOnce, now.Format(time.RFC3339))
		tickScheduler(t, store, gate, now)
		var outcome, mode string
		var next *time.Time
		if err := owner.QueryRow(context.Background(), `SELECT outcome FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2`, id, "once:"+now.Format(time.RFC3339)).Scan(&outcome); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(context.Background(), `SELECT mode, next_fire_at FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&mode, &next); err != nil {
			t.Fatal(err)
		}
		if outcome != domain.OutcomeOpened || mode != domain.ModeOff || next != nil {
			t.Fatalf("once opened = outcome:%s mode:%s next:%v", outcome, mode, next)
		}
	})
}

func TestSchedulerReplaysPendingClaim(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	owner, store, gate, id := schedulerAutomation(t, "0 * * * *")
	due := now.Add(-time.Minute)
	next := now.Add(time.Hour)
	setScheduledPending(t, owner, id, "cron:"+due.Format(time.RFC3339), &next)
	tickScheduler(t, store, gate, now)
	var opened, pending int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE outcome='opened'), count(*) FILTER (WHERE outcome='pending') FROM tasks.automation_fires WHERE automation_id=$1::uuid`, id).Scan(&opened, &pending); err != nil {
		t.Fatal(err)
	}
	if opened != 1 || pending != 0 {
		t.Fatalf("replayed claim = opened:%d pending:%d, want 1:0", opened, pending)
	}
}

func TestSchedulerTerminalAndRetryStates(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t.Run("rearmed finished once turns off without another claim", func(t *testing.T) {
		owner, store, gate, id := schedulerAutomationKind(t, domain.KindOnce, now.Format(time.RFC3339))
		key := "once:" + now.Format(time.RFC3339)
		if _, err := owner.Exec(context.Background(), `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, $2, 'skipped', 'missed')`, id, key); err != nil {
			t.Fatal(err)
		}
		tickScheduler(t, store, gate, now)
		var mode string
		var pending int
		if err := owner.QueryRow(context.Background(), `SELECT mode, (SELECT count(*) FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='pending') FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&mode, &pending); err != nil {
			t.Fatal(err)
		}
		if mode != domain.ModeOff || pending != 0 {
			t.Fatalf("rearmed once = mode:%s pending:%d", mode, pending)
		}
	})
	t.Run("ended task does not block", func(t *testing.T) {
		owner, store, gate, id := schedulerAutomation(t, "0 * * * *")
		due := now.Add(-time.Minute)
		setScheduledDue(t, store, id, due)
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, "ended", nil, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(context.Background(), `UPDATE tasks.tasks SET paused=true, pause_reason='ended' WHERE automation_id=$1::uuid`, id); err != nil {
			t.Fatal(err)
		}
		tickScheduler(t, store, gate, now)
		var outcome string
		if err := owner.QueryRow(context.Background(), `SELECT outcome FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2`, id, "cron:"+due.Format(time.RFC3339)).Scan(&outcome); err != nil || outcome != domain.OutcomeOpened {
			t.Fatalf("ended task fire = %q %v, want opened", outcome, err)
		}
	})
	t.Run("failed fire is terminal", func(t *testing.T) {
		owner, store, _, id := schedulerAutomation(t, "0 * * * *")
		due := now.Add(-time.Minute)
		setScheduledDue(t, store, id, due)
		badGate := app.AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
			return "", false, nil
		}}
		tickScheduler(t, store, badGate, now)
		var outcome, reason string
		if err := owner.QueryRow(context.Background(), `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2`, id, "cron:"+due.Format(time.RFC3339)).Scan(&outcome, &reason); err != nil || outcome != domain.OutcomeSkipped || reason != "fire_failed" {
			t.Fatalf("failed fire = %s/%s %v", outcome, reason, err)
		}
	})
	t.Run("runner unavailable remains pending", func(t *testing.T) {
		owner, store, gate, id := schedulerAutomation(t, "0 * * * *")
		due := now.Add(-time.Minute)
		setScheduledDue(t, store, id, due)
		store.Enqueuer = nil
		tickScheduler(t, store, gate, now)
		var outcome, reason string
		var failures int
		if err := owner.QueryRow(context.Background(), `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2`, id, "cron:"+due.Format(time.RFC3339)).Scan(&outcome, &reason); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(context.Background(), `SELECT failures FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&failures); err != nil {
			t.Fatal(err)
		}
		if outcome != domain.OutcomePending || reason != "scheduled" || failures != 0 {
			t.Fatalf("runner unavailable = %s/%s failures:%d", outcome, reason, failures)
		}
	})
}

func TestSchedulerCapPreservesUnclaimedSlots(t *testing.T) {
	owner, store, gate, id := schedulerAutomation(t, "*/15 * * * *")
	now := time.Date(2026, time.January, 2, 14, 5, 0, 0, time.UTC)
	setScheduledDue(t, store, id, time.Date(2026, time.January, 2, 9, 15, 0, 0, time.UTC))
	tickScheduler(t, store, gate, now)
	var next time.Time
	if err := owner.QueryRow(context.Background(), `SELECT next_fire_at FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&next); err != nil {
		t.Fatal(err)
	}
	wantNext := time.Date(2026, time.January, 2, 13, 15, 0, 0, time.UTC)
	if !next.Equal(wantNext) {
		t.Fatalf("next after cap = %s, want %s", next, wantNext)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='skipped' AND reason='missed'`, id); got != 16 {
		t.Fatalf("first cap missed slots = %d, want 16", got)
	}
	tickScheduler(t, store, gate, now)
	var recent, missed int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE outcome <> 'pending'), count(*) FILTER (WHERE outcome='skipped' AND reason='missed') FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key >= 'cron:2026-01-02T13:15:00Z'`, id).Scan(&recent, &missed); err != nil {
		t.Fatal(err)
	}
	if recent != 4 || missed != 0 {
		t.Fatalf("second cap slots = finalized:%d missed:%d, want 4:0", recent, missed)
	}
}

func TestSchedulerFinalizeDoesNotAdvanceCron(t *testing.T) {
	owner, store, gate, id := schedulerAutomation(t, "*/15 * * * *")
	first := time.Date(2026, time.January, 2, 8, 45, 0, 0, time.UTC)
	next := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
	setScheduledPending(t, owner, id, "cron:"+first.Format(time.RFC3339), &next)
	now := next.Add(2 * time.Second)
	scheduler := postgres.Scheduler{Store: store, Gate: gate, Now: func() time.Time { return now }}
	if err := scheduler.FinalizeScheduled(context.Background(), postgres.DueAutomation{ID: id, OwnerID: ownerUser}); err != nil {
		t.Fatal(err)
	}
	var got time.Time
	if err := owner.QueryRow(context.Background(), `SELECT next_fire_at FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(next) {
		t.Fatalf("next after finalizing pending = %s, want %s", got, next)
	}
	tickScheduler(t, store, gate, now)
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key='cron:2026-01-02T09:00:00Z'`, id); got != 1 {
		t.Fatalf("09:00 claim rows = %d, want 1", got)
	}
}

func TestSchedulerOwnerAccessFailureContinues(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	owner, store, gate, cronID := schedulerAutomation(t, "0 * * * *")
	templateID := saveAutomationTemplate(t, store, "Scheduled once", 40)
	onceID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Scheduled once", TemplateID: templateID, Kind: domain.KindOnce, Spec: now.Format(time.RFC3339), TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, onceID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	key := "cron:" + now.Add(-time.Minute).Format(time.RFC3339)
	setScheduledPending(t, owner, cronID, key, nil)
	setScheduledPending(t, owner, onceID, "once:"+now.Format(time.RFC3339), nil)
	otherAccess := app.Access{UserID: otherUser, Allow: ownerAccess.Allow}
	templateID, err = app.SaveTemplate(context.Background(), store, otherAccess, "", domain.Template{Goal: "Other owner", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := app.SaveAutomation(context.Background(), store, otherAccess, domain.NewAutomation{Name: "Other owner", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 * * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, otherAccess, otherID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at=$2 WHERE id=$1::uuid`, otherID, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `UPDATE identity.users SET disabled_at=now() WHERE id=$1::uuid`, ownerUser); err != nil {
		t.Fatal(err)
	}
	tickScheduler(t, store, gate, now)
	for _, id := range []string{cronID, onceID} {
		var outcome, reason string
		if err := owner.QueryRow(context.Background(), `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome <> 'pending'`, id).Scan(&outcome, &reason); err != nil || outcome != domain.OutcomeSkipped || reason != domain.ReasonOwnerLeft {
			t.Fatalf("owner-left %s = %s/%s %v", id, outcome, reason, err)
		}
	}
	var mode string
	if err := owner.QueryRow(context.Background(), `SELECT mode FROM tasks.automations WHERE id=$1::uuid`, onceID).Scan(&mode); err != nil || mode != domain.ModeOff {
		t.Fatalf("owner-left once mode = %q %v", mode, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id=$1::uuid AND outcome='opened'`, otherID); got != 1 {
		t.Fatalf("other owner opened fires = %d, want 1", got)
	}
}

func TestSchedulerRunnerAccessErrorKeepsPending(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	owner, store, gate, id := schedulerAutomationKind(t, domain.KindOnce, now.Format(time.RFC3339))
	if _, err := owner.Exec(context.Background(), `REVOKE EXECUTE ON FUNCTION identity.runner_access(uuid) FROM upmo_runner`); err != nil {
		t.Fatal(err)
	}
	tickScheduler(t, store, gate, now)
	var outcome, reason, mode string
	if err := owner.QueryRow(context.Background(), `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id=$1::uuid AND dedup_key=$2`, id, "once:"+now.Format(time.RFC3339)).Scan(&outcome, &reason); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT mode FROM tasks.automations WHERE id=$1::uuid`, id).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if outcome != domain.OutcomePending || reason != "scheduled" || mode != domain.ModeOn {
		t.Fatalf("transient runner_access error = %s/%s mode=%s, want pending/scheduled mode=on", outcome, reason, mode)
	}
}

