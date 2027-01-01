//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestNewAutomationIsOff(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Morning digest", domain.KindCron)
	var mode, name string
	var armed *string
	if err := owner.QueryRow(context.Background(), `
		SELECT mode, name, armed_at::text FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&mode, &name, &armed); err != nil {
		t.Fatal(err)
	}
	if mode != domain.ModeOff || armed != nil || name != "Morning digest" {
		t.Fatalf("automation = mode:%q armed:%v name:%q", mode, armed, name)
	}
}

func TestAppCannotWriteSchedulerColumns(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Scheduler columns", domain.KindCron)
	pool := pgtest.App(t, owner)
	for _, stmt := range []string{
		`UPDATE tasks.automations SET next_fire_at = now() WHERE id = $1::uuid`,
		`UPDATE tasks.automations SET armed_at = now() WHERE id = $1::uuid`,
		`UPDATE tasks.automations SET failures = 1 WHERE id = $1::uuid`,
		`UPDATE tasks.automations SET key_hash = decode(repeat('00', 32), 'hex') WHERE id = $1::uuid`,
		`SELECT key_hash FROM tasks.automations WHERE id = $1::uuid`,
		`INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, mode) SELECT owner_user_id, template_id, 'Mode insert', kind, spec, time_zone, 'off' FROM tasks.automations WHERE id = $1::uuid`,
		`INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, failures) SELECT owner_user_id, template_id, 'Failures insert', kind, spec, time_zone, 0 FROM tasks.automations WHERE id = $1::uuid`,
	} {
		schemaAppRefused(t, pool, stmt, id)
	}
}

func TestTwentyOnPerOwner(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ids := make([]string, domain.MaxOn+1)
	for i := range ids {
		ids[i] = saveSchemaAutomation(t, store, "Scheduled task", domain.KindCron)
	}
	for _, id := range ids[:domain.MaxOn] {
		if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, ids[domain.MaxOn], domain.ModeOn); !errors.Is(err, domain.ErrOnLimit) {
		t.Fatalf("twenty-first switch on = %v, want %v", err, domain.ErrOnLimit)
	}
	var mode string
	if err := owner.QueryRow(context.Background(), `SELECT mode FROM tasks.automations WHERE id = $1::uuid`, ids[domain.MaxOn]).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != domain.ModeOff {
		t.Fatalf("twenty-first mode = %q, want off", mode)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, ids[0], domain.ModeOff); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, ids[domain.MaxOn], domain.ModeOn); err != nil {
		t.Fatalf("switch on after one off = %v", err)
	}
}

func TestOnLimitRace(t *testing.T) {
	pgtest.BothOrders(t, map[string]func(*testing.T){
		"child-first": func(t *testing.T) { raceOnLimit(t, 0) },
		"end-first":   func(t *testing.T) { raceOnLimit(t, 1) },
	})
}

func TestOnLimitCannotBeBypassed(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Owner guard", domain.KindCron)
	// No WHERE: a WHERE on id applies the select policy, which hides the row
	// before the trigger can refuse the switch-on.
	for _, tc := range []struct {
		name, allow string
		pool        *pgxpool.Pool
	}{
		{"app without the view names", "task:edit,automation:edit", store.Pool},
		{"table owner with an empty allow", "", owner},
	} {
		func() {
			tx, err := tc.pool.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, tc.allow); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET mode = 'on'`); sqlState(err) != "42501" || !strings.Contains(err.Error(), "tasks: automation owner") {
				t.Errorf("%s: switch on = %v, want 42501 tasks: automation owner", tc.name, err)
			}
		}()
	}
	var mode string
	if err := owner.QueryRow(context.Background(), `SELECT mode FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != domain.ModeOff {
		t.Fatalf("mode after refused updates = %q, want off", mode)
	}
	for n := 0; n < domain.MaxOn; n++ {
		otherID := saveSchemaAutomationFor(t, store, app.Access{UserID: otherUser, Allow: ownerAccess.Allow}, fmt.Sprintf("Other %d", n), domain.KindCron)
		if err := app.SetMode(context.Background(), store, app.Access{UserID: otherUser, Allow: ownerAccess.Allow}, otherID, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	if err := app.Reassign(context.Background(), store, app.Access{UserID: adminUser, Allow: "members:manage"}, id, otherUser); err != nil {
		t.Fatal(err)
	}
	var reassignedOwner string
	var armed *string
	if err := owner.QueryRow(context.Background(), `SELECT owner_user_id::text, mode, armed_at::text FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&reassignedOwner, &mode, &armed); err != nil {
		t.Fatal(err)
	}
	if reassignedOwner != otherUser || mode != domain.ModeOff || armed != nil {
		t.Fatalf("reassigned = owner:%s mode:%s armed:%v", reassignedOwner, mode, armed)
	}
	var on int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.automations WHERE owner_user_id = $1::uuid AND mode = 'on'`, otherUser).Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != domain.MaxOn {
		t.Fatalf("other owner on after reassign = %d, want %d", on, domain.MaxOn)
	}
	leftID := saveSchemaAutomation(t, store, "Left owner", domain.KindCron)
	if err := app.OwnerLeft(context.Background(), store, ownerAccess, ownerUser); err != nil {
		t.Fatal(err)
	}
	tx, err := owner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, ownerAccess.Allow); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET mode = 'on', reason = '' WHERE id = $1::uuid`, leftID); sqlState(err) != "23514" || !strings.Contains(err.Error(), "automations_live_check") {
		t.Fatalf("owner-left switch on = %v, want 23514 automations_live_check", err)
	}
	var leftMode, leftReason string
	if err := owner.QueryRow(context.Background(), `SELECT mode, reason FROM tasks.automations WHERE id = $1::uuid`, leftID).Scan(&leftMode, &leftReason); err != nil {
		t.Fatal(err)
	}
	if leftMode != domain.ModeOff || leftReason != domain.ReasonOwnerLeft {
		t.Fatalf("owner-left row = mode:%q reason:%q", leftMode, leftReason)
	}
}

func TestManagerCannotSwitchOn(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Manager guard", domain.KindCron)
	// The manager holds every name, so only the owner check can refuse the switch-on.
	manager := app.Access{UserID: adminUser, Allow: ownerAccess.Allow + ",members:manage"}
	if err := app.SetMode(context.Background(), store, manager, id, domain.ModeOn); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("manager switch on = %v, want %v", err, app.ErrAccess)
	}
	if err := app.SetMode(context.Background(), store, manager, id, domain.ModeOff); err != nil {
		t.Fatalf("manager switch off = %v", err)
	}
}

func TestAutomationNeedsBothPermissions(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	ctx := context.Background()
	id := saveSchemaAutomation(t, store, "Both permissions", domain.KindEvent)
	if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	const view = "task:view,automation:view"
	const edit = view + ",task:edit,automation:edit"
	const full = edit + ",task:create,automation:create"
	without := func(name string) string {
		var kept []string
		for _, part := range strings.Split(full, ",") {
			if part != name {
				kept = append(kept, part)
			}
		}
		return strings.Join(kept, ",")
	}
	// A caller the update policy refuses finds no row to lock, so the store
	// answers ErrGone. A refused insert answers ErrAccess.
	for _, tc := range []struct {
		name               string
		access             app.Access
		rows               int
		save, setOff, fire error
	}{
		{"viewer", app.Access{UserID: ownerUser, Allow: view}, 1, app.ErrAccess, app.ErrGone, app.ErrGone},
		{"member", app.Access{UserID: ownerUser, Allow: full}, 1, nil, nil, nil},
		{"admin", app.Access{UserID: adminUser, Allow: full + ",members:manage"}, 1, nil, nil, app.ErrGone},
		{"stranger", app.Access{UserID: otherUser, Allow: full}, 0, nil, app.ErrGone, app.ErrGone},
		{"no task:view", app.Access{UserID: ownerUser, Allow: without("task:view")}, 0, app.ErrAccess, app.ErrGone, app.ErrGone},
		{"no automation:view", app.Access{UserID: ownerUser, Allow: without("automation:view")}, 0, app.ErrAccess, app.ErrGone, app.ErrGone},
		{"no task:edit", app.Access{UserID: ownerUser, Allow: without("task:edit")}, 1, nil, app.ErrGone, app.ErrGone},
		{"no automation:edit", app.Access{UserID: ownerUser, Allow: without("automation:edit")}, 1, nil, app.ErrGone, app.ErrGone},
		{"no task:create", app.Access{UserID: ownerUser, Allow: without("task:create")}, 1, app.ErrAccess, nil, app.ErrAccess},
		{"no automation:create", app.Access{UserID: ownerUser, Allow: without("automation:create")}, 1, app.ErrAccess, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asRole(t, owner, "upmo_app", tc.access, false, func(tx pgx.Tx) {
				var rows int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&rows); err != nil || rows != tc.rows {
					t.Fatalf("select = %d rows, %v; want %d", rows, err, tc.rows)
				}
			})

			// The caller's own template, so only the automation insert can refuse.
			var templateID string
			if err := owner.QueryRow(ctx, `
				INSERT INTO tasks.templates (owner_user_id, goal, agent_id, budget)
				VALUES ($1::uuid, 'File the report', '018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa', 40)
				RETURNING id::text`, tc.access.UserID).Scan(&templateID); err != nil {
				t.Fatal(err)
			}
			_, err := app.SaveAutomation(ctx, store, tc.access, domain.NewAutomation{TemplateID: templateID, Name: "Pair", Kind: domain.KindEvent, Spec: "daily", TimeZone: "UTC"})
			saved := countRows(t, owner, `SELECT count(*) FROM tasks.automations WHERE template_id = $1::uuid`, templateID)
			if tc.name == "no task:view" {
				// The template read needs task:view, so the save stops before the insert.
				if !errors.Is(err, app.ErrGone) || saved != 0 {
					t.Fatalf("save = %v with %d rows, want %v and none", err, saved, app.ErrGone)
				}
			} else if !errors.Is(err, tc.save) || (saved == 1) != (tc.save == nil) {
				t.Fatalf("save = %v with %d rows, want %v", err, saved, tc.save)
			}

			taskID, _, err := app.Fire(ctx, store, gate, tc.access, id, "pair "+tc.name, nil, "")
			fires := countRows(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE dedup_key = $1`, "pair "+tc.name)
			if !errors.Is(err, tc.fire) || (taskID != "") != (tc.fire == nil) || (fires == 1) != (tc.fire == nil) {
				t.Fatalf("fire = %q %v with %d rows, want %v", taskID, err, fires, tc.fire)
			}

			if err := app.SetMode(ctx, store, tc.access, id, domain.ModeOff); !errors.Is(err, tc.setOff) {
				t.Fatalf("switch off = %v, want %v", err, tc.setOff)
			}
			want := domain.ModeOn
			if tc.setOff == nil {
				want = domain.ModeOff
			}
			if failures, mode, _ := automationState(t, owner, id); mode != want || failures != 0 {
				t.Fatalf("after switch off = mode:%s failures:%d, want %s and 0", mode, failures, want)
			}
			if tc.setOff == nil {
				if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestFireInsertAndUsesNeedTheAutomationNames(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	id := saveSchemaAutomation(t, store, "Names", domain.KindEvent)
	noEdit := app.Access{UserID: ownerUser, Allow: "task:create,task:view,task:edit,automation:create,automation:view"}
	// Fire stops earlier at its row lock, so only a raw insert reaches this policy.
	asRole(t, owner, "upmo_app", noEdit, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, 'raw', 'skipped', 'previous_open')`, id); sqlState(err) != "42501" {
			t.Fatalf("raw fire without automation:edit = %v, want 42501", err)
		}
	})
	agent := []string{"018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"}
	if uses, err := store.AutomationUses(ctx, ownerAccess, agent); err != nil || len(uses) != 1 || uses[0] != "File the report" {
		t.Fatalf("uses = %q %v, want the owner's one goal", uses, err)
	}
	noView := app.Access{UserID: ownerUser, Allow: "task:create,task:view,task:edit,automation:create,automation:edit"}
	if uses, err := store.AutomationUses(ctx, noView, agent); err != nil || len(uses) != 0 {
		t.Fatalf("uses without automation:view = %q %v, want none", uses, err)
	}
}

func TestDailyFireLimit(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	id := saveSchemaAutomation(t, store, "Daily limit", domain.KindEvent)
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < domain.MaxFiresPerDay; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, fmt.Sprintf("key-%d", n), nil, ""); err != nil {
			t.Fatalf("fire %d = %v", n, err)
		}
	}
	_, reused, err := app.Fire(context.Background(), store, gate, ownerAccess, id, "refused", nil, "")
	var notOpened domain.NotOpened
	if reused || !errors.As(err, &notOpened) || notOpened.Outcome != domain.OutcomeRefused || notOpened.Reason != domain.ReasonDailyLimit {
		t.Fatalf("limit fire = reused:%t err:%v", reused, err)
	}
	var refused, failures, tasks int
	if err := owner.QueryRow(context.Background(), `SELECT count(*), max(failures) FROM tasks.automation_fires AS fire JOIN tasks.automations AS automation ON automation.id = fire.automation_id WHERE fire.automation_id = $1::uuid AND fire.dedup_key = 'refused'`, id).Scan(&refused, &failures); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, id).Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if refused != 1 || tasks != domain.MaxFiresPerDay || failures != 0 {
		t.Fatalf("refused fire = rows:%d tasks:%d failures:%d", refused, tasks, failures)
	}
	_, reused, err = app.Fire(context.Background(), store, gate, ownerAccess, id, "refused", nil, "")
	if !reused || !errors.As(err, &notOpened) || notOpened.Reason != domain.ReasonDailyLimit {
		t.Fatalf("dedup refused fire = reused:%t err:%v", reused, err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = 'refused'`, id).Scan(&refused); err != nil {
		t.Fatal(err)
	}
	if refused != 1 {
		t.Fatalf("refused rows after dedup = %d, want 1", refused)
	}
}

func TestAutomationOpensAccessIsolation(t *testing.T) {
	ctx := t.Context()
	owner, store, _, id := schedulerAutomation(t, "0 9 * * *")
	seedOpenedFire(t, owner, store, id, "first")
	for _, user := range []string{ownerUser, otherUser} {
		if user == otherUser {
			if err := app.Reassign(ctx, store, adminAccess, id, user); err != nil {
				t.Fatal(err)
			}
		}
		for _, role := range []string{"upmo_app", "upmo_runner"} {
			for _, who := range []string{ownerUser, otherUser, adminUser} {
				allow := ownerAccess.Allow
				if role == "upmo_runner" {
					allow = "task:create,task:edit"
				}
				for _, names := range []string{allow, allow + ",members:manage"} {
					asRole(t, owner, role, app.Access{UserID: who, Allow: names}, false, func(tx pgx.Tx) {
						var got int
						if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.automation_opens WHERE automation_id=$1::uuid`, id).Scan(&got); err != nil {
							t.Fatal(err)
						}
						if (who == user && got != 1) || (who != user && got != 0) {
							t.Fatalf("%s %s with %s sees %d rows for owner %s", role, who, names, got, user)
						}
					})
				}
			}
			for _, stmt := range []string{
				`INSERT INTO tasks.automation_opens (automation_id, opened_at) VALUES ($1::uuid, now())`,
				`UPDATE tasks.automation_opens SET opened_at=now() WHERE automation_id=$1::uuid`,
				`DELETE FROM tasks.automation_opens WHERE automation_id=$1::uuid`,
			} {
				asRole(t, owner, role, app.Access{UserID: user, Allow: ownerAccess.Allow}, false, func(tx pgx.Tx) {
					if _, err := tx.Exec(ctx, `SET LOCAL upmo.automation_opens = 'on'`); err != nil {
						t.Fatal(err)
					}
					if _, err := tx.Exec(ctx, stmt, id); sqlState(err) != "42501" {
						t.Fatalf("%s %s = %v, want 42501", role, stmt, err)
					}
				})
			}
		}
	}
}

func TestDailyCountMapsAccessRefusal(t *testing.T) {
	owner, store, _, id := schedulerAutomation(t, "0 9 * * *")
	if _, err := owner.Exec(t.Context(), `REVOKE SELECT ON tasks.automation_opens FROM upmo_app`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := owner.Exec(context.Background(), `GRANT SELECT ON tasks.automation_opens TO upmo_app`); err != nil {
			t.Error(err)
		}
	})
	before := webhookCounts(t, owner, id)
	in := app.FireInput{AutomationID: id, AgentID: schemaAgent, Dedup: "denied"}
	startFire(t, store, ownerAccess, in).refused(t, owner, id, before)
	assertOpenCount(t, owner, id, 0)
}

func TestAutomationOpenTriggerIgnoresForgedTimestamp(t *testing.T) {
	ctx := t.Context()
	owner, store, _, id := schedulerAutomation(t, "0 9 * * *")
	task := seedDailyFires(t, owner, store, id, 100)
	assertOpenCount(t, owner, id, 100)
	asRole(t, owner, "upmo_app", ownerAccess, true, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT set_config('upmo.automation_open_at', (now() + interval '25 hours')::text, true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome)
			VALUES ($1::uuid, 'forged', $2::uuid, 'opened')`, id, task); err != nil {
			t.Fatal(err)
		}
	})
	assertOpenCount(t, owner, id, 101)
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automation_opens WHERE automation_id=$1::uuid AND opened_at BETWEEN now() - interval '24 hours' AND now()`, id); got != 101 {
		t.Fatalf("live opens after forged timestamp = %d, want 101", got)
	}
}

func TestAutomationOpenLedgerMigrationRoundTrip(t *testing.T) {
	ctx := t.Context()
	owner := up(t)
	if err := migrate.Down(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	var clean bool
	if err := owner.QueryRow(ctx, `SELECT to_regclass('tasks.automation_opens') IS NULL AND to_regprocedure('tasks.record_automation_open()') IS NULL`).Scan(&clean); err != nil || !clean {
		t.Fatalf("ledger removed by Down = %t, %v", clean, err)
	}
	if err := migrate.Up(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	var restored bool
	if err := owner.QueryRow(ctx, `
		SELECT relrowsecurity AND relforcerowsecurity
		  AND (SELECT count(*) FROM pg_policies WHERE schemaname='tasks' AND tablename='automation_opens'
		       AND policyname IN ('automation_opens_owner', 'automation_opens_select')) = 2
		  AND EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='tasks.automation_fires'::regclass
		       AND tgname='automation_fires_record_open' AND tgenabled='O'
		       AND tgfoid='tasks.record_automation_open()'::regprocedure)
		FROM pg_class WHERE oid='tasks.automation_opens'::regclass`).Scan(&restored); err != nil || !restored {
		t.Fatalf("ledger, forced RLS, policies and trigger after Up = %t, %v", restored, err)
	}
}

func TestDailyFireLimitExpiresAfterTwentyFourHours(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	id := saveSchemaAutomation(t, store, "Expired fire", domain.KindEvent)
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < domain.MaxFiresPerDay; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, fmt.Sprintf("old-%d", n), nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("exact cutoff", func(t *testing.T) {
		ctx := t.Context()
		at := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			UPDATE tasks.automation_opens SET opened_at = $2::timestamptz - interval '24 hours' +
				CASE WHEN id = (SELECT id FROM tasks.automation_opens WHERE automation_id=$1::uuid ORDER BY id LIMIT 1)
				     THEN interval '0' ELSE interval '1 microsecond' END
			WHERE automation_id=$1::uuid`, id, at); err != nil {
			t.Fatal(err)
		}
		if got, err := postgres.CountAutomationOpens(ctx, tx, id, at); err != nil || got != 99 {
			t.Fatalf("count at exact cutoff = %d, %v, want 99", got, err)
		}
	})
	ageOldestOpen(t, owner, id, "23 hours")
	_, reused, err := app.Fire(t.Context(), store, gate, ownerAccess, id, "early", nil, "")
	dailyRefusal(t, reused, err)
	ageOldestOpen(t, owner, id, "24 hours")
	if opened, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, "new", nil, ""); err != nil || opened == "" {
		t.Fatalf("fire after expiry = %q %v", opened, err)
	}
	assertOpenCount(t, owner, id, 100)
}

func TestDailyLimitRace(t *testing.T) {
	pgtest.BothOrders(t, map[string]func(*testing.T){
		"child-first": func(t *testing.T) { raceDailyLimit(t, "race-one") },
		"end-first":   func(t *testing.T) { raceDailyLimit(t, "race-two") },
	})
}

func TestAutomationDefinersUnderPlainOwner(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	limitIDs := make([]string, domain.MaxOn+1)
	for n := range limitIDs {
		limitIDs[n] = saveSchemaAutomation(t, store, fmt.Sprintf("Plain limit %d", n), domain.KindCron)
	}
	dailyID := saveSchemaAutomation(t, store, "Plain daily", domain.KindEvent)
	breakerID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{
		TemplateID: saveAutomationTemplate(t, store, "File the {{kind}}", 40),
		Name:       "Plain breaker",
		Kind:       domain.KindEvent,
		Spec:       "0 9 * * *",
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	sweepID := saveSchemaAutomation(t, store, "Plain sweep", domain.KindEvent)
	dueID := saveSchemaAutomation(t, store, "Plain due", domain.KindCron)
	// The app role has no grant on fired_at, so the table owner back-dates the rows.
	for _, row := range []struct{ key, age string }{{"kept", "89 days"}, {"expired", "91 days"}} {
		if _, err := owner.Exec(context.Background(), `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason, fired_at) VALUES ($1::uuid, $2, 'skipped', 'previous_open', now() - $3::interval)`, sweepID, row.key, row.age); err != nil {
			t.Fatal(err)
		}
	}
	_, plainOwner := tableOwner(t, owner,
		[]string{"tasks.automations", "tasks.automation_fires", "tasks.automation_opens"},
		[]string{"tasks.arm_automation()", "tasks.count_automation_fire(uuid, boolean)", "tasks.automations_due(integer)", "tasks.record_automation_open()"}, true)
	for _, id := range limitIDs[:domain.MaxOn] {
		if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, limitIDs[domain.MaxOn], domain.ModeOn); !errors.Is(err, domain.ErrOnLimit) {
		t.Fatalf("plain owner twenty-first switch on = %v, want %v", err, domain.ErrOnLimit)
	}
	for _, id := range limitIDs[:domain.MaxOn] {
		if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOff); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, dailyID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < domain.MaxFiresPerDay; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, dailyID, fmt.Sprintf("plain-%d", n), nil, ""); err != nil {
			t.Fatalf("plain fire %d = %v", n, err)
		}
	}
	if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, dailyID, "plain-refused", nil, ""); err == nil {
		t.Fatal("plain daily limit opened a task")
	} else {
		var notOpened domain.NotOpened
		if !errors.As(err, &notOpened) || notOpened.Outcome != domain.OutcomeRefused || notOpened.Reason != domain.ReasonDailyLimit {
			t.Fatalf("plain daily refusal = %v", err)
		}
	}
	assertOpenCount(t, owner, dailyID, 100)
	if err := app.SetMode(context.Background(), store, ownerAccess, breakerID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < domain.BreakerLimit; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, breakerID, fmt.Sprintf("miss-%d", n), nil, ""); !errors.Is(err, domain.ErrSlot) {
			t.Fatalf("plain breaker miss %d = %v", n, err)
		}
	}
	if failures, mode, reason := automationState(t, owner, breakerID); failures != domain.BreakerLimit || mode != domain.ModeOff || reason != domain.ReasonBreaker {
		t.Fatalf("plain breaker = failures:%d mode:%q reason:%q", failures, mode, reason)
	}
	if deleted, err := postgres.FireSweep(context.Background(), plainOwner); err != nil || deleted != 1 {
		t.Fatalf("plain owner fire sweep = %d, %v", deleted, err)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, sweepID); got != 1 {
		t.Fatalf("plain owner sweep rows = %d, want 1", got)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, dueID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	runner := pgtest.Runner(t, owner)
	tx, err := runner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := tx.QueryRow(context.Background(), `SELECT id::text FROM tasks.automations_due(1)`).Scan(&got); err != nil || got != dueID {
		t.Fatalf("plain owner due = %q, %v; want %q", got, err, dueID)
	}
	if _, err := pgtest.App(t, owner).Exec(context.Background(), `SELECT * FROM tasks.automations_due(1)`); sqlState(err) != "42501" {
		t.Fatalf("plain owner app due = %v, want 42501", err)
	}
}

func TestFireOutcomeShape(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Outcome shape", domain.KindEvent)
	ctx := context.Background()
	asRole(t, owner, "upmo_app", ownerAccess, true, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, 'skipped', 'skipped', 'previous_open')`, id); err != nil {
			t.Fatal(err)
		}
	})
	var outcome, reason string
	if err := owner.QueryRow(ctx, `SELECT outcome, reason FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = 'skipped'`, id).Scan(&outcome, &reason); err != nil || outcome != domain.OutcomeSkipped || reason != "previous_open" {
		t.Fatalf("stored skipped fire = outcome:%q reason:%q err:%v", outcome, reason, err)
	}
	for _, stmt := range []string{
		`INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome) VALUES ($1::uuid, 'empty-reason', 'skipped')`,
		`INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome) VALUES ($1::uuid, 'no-task', 'opened')`,
		`INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome, reason) VALUES ($1::uuid, 'has-task', $1::uuid, 'skipped', 'previous_open')`,
	} {
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, stmt, id); sqlState(err) != "23514" {
				t.Fatalf("outcome shape %q = %v, want 23514", stmt, err)
			}
		})
	}
}

func TestFireSweepKeepsNinetyDays(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Sweep fires", domain.KindEvent)
	ctx := context.Background()
	for _, row := range []struct {
		key string
		age string
	}{
		{"kept", "89 days"},
		{"expired", "91 days"},
	} {
		if _, err := owner.Exec(ctx, `
			INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason, fired_at)
			VALUES ($1::uuid, $2, 'skipped', 'previous_open', now() - $3::interval)`, id, row.key, row.age); err != nil {
			t.Fatal(err)
		}
	}
	if deleted, err := postgres.FireSweep(ctx, owner); err != nil || deleted != 1 {
		t.Fatalf("FireSweep = %d, %v, want 1, nil", deleted, err)
	}
	var keys []string
	rows, err := owner.Query(ctx, `SELECT dedup_key FROM tasks.automation_fires WHERE automation_id = $1::uuid ORDER BY dedup_key`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] != "kept" {
		t.Fatalf("fires after sweep = %v, want [kept]", keys)
	}
}

func TestArmClearsNextFire(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Arm state", domain.KindCron)
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	runner := pgtest.Runner(t, owner)
	tx, err := runner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at = now() WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	var firstArmed string
	if err := owner.QueryRow(context.Background(), `SELECT armed_at::text FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&firstArmed); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOff); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	var armed, next *string
	if err := owner.QueryRow(context.Background(), `SELECT armed_at::text, next_fire_at::text FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&armed, &next); err != nil {
		t.Fatal(err)
	}
	if armed == nil || next != nil || *armed == firstArmed {
		t.Fatalf("armed=%v (first %s) next=%v", armed, firstArmed, next)
	}
	for _, change := range []string{`spec = 'weekly'`, `time_zone = 'Europe/Berlin'`, `kind = 'webhook'`} {
		if _, err := owner.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at = now() WHERE id = $1::uuid`, id); err != nil {
			t.Fatal(err)
		}
		// Only the owner holding both edit names may change the schedule.
		var rearmed bool
		asRole(t, owner, "upmo_app", ownerAccess, true, func(tx pgx.Tx) {
			if err := tx.QueryRow(context.Background(), `
				WITH before AS (SELECT armed_at FROM tasks.automations WHERE id = $1::uuid)
				UPDATE tasks.automations AS a SET `+change+` FROM before
				WHERE a.id = $1::uuid
				RETURNING a.armed_at > before.armed_at AND a.next_fire_at IS NULL AND a.mode = 'on'`, id).Scan(&rearmed); err != nil {
				t.Fatal(err)
			}
		})
		if !rearmed {
			t.Fatalf("%s while on did not re-arm and clear next fire", change)
		}
	}
}

func TestFireStoresTaskAllow(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	id := saveSchemaAutomation(t, store, "Allow filter", domain.KindEvent)
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	taskID, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, "allow", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var allow string
	if err := owner.QueryRow(context.Background(), `SELECT allow FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&allow); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(allow, "automation:") || allow != "task:create,task:view,task:edit" {
		t.Fatalf("task allow = %q", allow)
	}
}

func TestAutomationsDue(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	dueID := saveSchemaAutomation(t, store, "Due", domain.KindCron)
	nullID := saveSchemaAutomation(t, store, "Null due", domain.KindCron)
	futureID := saveSchemaAutomation(t, store, "Future", domain.KindCron)
	offID := saveSchemaAutomation(t, store, "Off due", domain.KindCron)
	webhookID := saveSchemaAutomation(t, store, "Webhook due", domain.KindWebhook)
	for _, id := range []string{dueID, nullID, futureID} {
		if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
	}
	runner := pgtest.Runner(t, owner)
	tx, err := runner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at = now() - interval '1 minute' WHERE id = $1::uuid`, dueID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at = now() + interval '1 minute' WHERE id = $1::uuid`, futureID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, webhookID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	rows, err := runner.Query(context.Background(), `SELECT id::text FROM tasks.automations_due(10)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != nullID || ids[1] != dueID {
		t.Fatalf("due automations = %v, want [%s %s]", ids, nullID, dueID)
	}
	if _, err := pgtest.App(t, owner).Exec(context.Background(), `SELECT * FROM tasks.automations_due(1)`); sqlState(err) != "42501" {
		t.Fatalf("app automations_due = %v, want 42501", err)
	}
	otherID := saveSchemaAutomationFor(t, store, app.Access{UserID: otherUser, Allow: ownerAccess.Allow}, "Other runner", domain.KindCron)
	otherTx, err := runner.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherTx.Rollback(context.Background()) }()
	// A run carries its owner's live permissions: an admin's run must not reach others.
	if _, err := otherTx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, ownerAccess.Allow+",members:manage"); err != nil {
		t.Fatal(err)
	}
	var seen int
	if err := otherTx.QueryRow(context.Background(), `SELECT count(id) FROM tasks.automations WHERE owner_user_id = $1::uuid`, otherUser).Scan(&seen); err != nil || seen != 0 {
		t.Fatalf("runner sees %d rows of another owner, %v; want 0", seen, err)
	}
	tag, err := otherTx.Exec(context.Background(), `UPDATE tasks.automations SET next_fire_at = now() WHERE id = $1::uuid`, otherID)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatalf("runner update of another owner's row = %d, want 0", tag.RowsAffected())
	}
	_ = offID
}

func TestAutomationColumnChecks(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	templateID := saveAutomationTemplate(t, store, "File the report", 40)
	for _, in := range []struct {
		name, kind, zone, key, constraint string
	}{
		{"", "cron", "UTC", "NULL", "automations_name_check"},
		{strings.Repeat("n", domain.NameRunes+1), "cron", "UTC", "NULL", "automations_name_check"},
		{"Bad zone", "cron", "", "NULL", "automations_zone_check"},
		{"Long zone", "cron", strings.Repeat("z", domain.ZoneRunes+1), "NULL", "automations_zone_check"},
		{"Webhook key", "webhook", "UTC", "decode(repeat('00', 31), 'hex')", "automations_key_check"},
		{"Cron key", "cron", "UTC", "decode(repeat('00', 32), 'hex')", "automations_key_check"},
	} {
		stmt := fmt.Sprintf(`INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, key_hash) VALUES ($1::uuid, $2::uuid, '%s', '%s', 'daily', '%s', %s)`, in.name, in.kind, in.zone, in.key)
		if _, err := owner.Exec(context.Background(), stmt, ownerUser, templateID); sqlState(err) != "23514" || !strings.Contains(err.Error(), in.constraint) {
			t.Fatalf("column check %q = %v, want 23514 %s", in.name, err, in.constraint)
		}
	}
	var notify string
	if err := owner.QueryRow(context.Background(), `SELECT notify FROM tasks.automations WHERE id = $1::uuid`, saveSchemaAutomation(t, store, "Notify", domain.KindWebhook)).Scan(&notify); err != nil {
		t.Fatal(err)
	}
	if notify != "every" {
		t.Fatalf("default notify = %q", notify)
	}
	if _, err := owner.Exec(context.Background(), `INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, notify) VALUES ($1::uuid, $2::uuid, 'Bad notify', 'cron', 'daily', 'UTC', 'none')`, ownerUser, templateID); sqlState(err) != "23514" || !strings.Contains(err.Error(), "automations_notify_check") {
		t.Fatalf("notify check = %v, want 23514 automations_notify_check", err)
	}
	var keySize int
	if err := owner.QueryRow(context.Background(), `
		INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, key_hash)
		VALUES ($1::uuid, $2::uuid, 'Webhook key', 'webhook', 'daily', 'UTC', decode(repeat('00', 32), 'hex'))
		RETURNING octet_length(key_hash)`, ownerUser, templateID).Scan(&keySize); err != nil || keySize != 32 {
		t.Fatalf("webhook key size = %d, %v, want 32, nil", keySize, err)
	}
	for _, stmt := range []struct {
		query, constraint string
	}{
		{`INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, mode) VALUES ($1::uuid, $2::uuid, 'Unarmed', 'cron', 'daily', 'UTC', 'on')`, "automations_armed_check"},
		{`INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone, next_fire_at) VALUES ($1::uuid, $2::uuid, 'Off next', 'cron', 'daily', 'UTC', now())`, "automations_armed_check"},
	} {
		tx, err := owner.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(context.Background(), `ALTER TABLE tasks.automations DISABLE TRIGGER automations_arm`); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatal(err)
		}
		if _, err := tx.Exec(context.Background(), stmt.query, ownerUser, templateID); sqlState(err) != "23514" || !strings.Contains(err.Error(), stmt.constraint) {
			_ = tx.Rollback(context.Background())
			t.Fatalf("armed check = %v, want 23514 %s", err, stmt.constraint)
		}
		if err := tx.Rollback(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestManagerFireDoesNotTripBreaker(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	id := saveSchemaAutomation(t, store, "Manager fire", domain.KindEvent)
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	manager := app.Access{UserID: adminUser, Allow: "members:manage"}
	for n := 0; n < domain.BreakerLimit; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, manager, id, fmt.Sprintf("manager-%d", n), nil, ""); !errors.Is(err, app.ErrGone) {
			t.Fatalf("manager fire %d = %v, want %v", n, err, app.ErrGone)
		}
	}
	failures, mode, _ := automationState(t, owner, id)
	if failures != 0 || mode != domain.ModeOn {
		t.Fatalf("manager fire state = failures:%d mode:%s", failures, mode)
	}
	// An automation that is off is as gone to a manager as one that is on.
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOff); err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Fire(context.Background(), store, gate, manager, id, "manager-off", nil, ""); !errors.Is(err, app.ErrGone) {
		t.Fatalf("manager fire while off = %v, want %v", err, app.ErrGone)
	}
}

func raceOnLimit(t *testing.T, first int) {
	t.Helper()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	for n := 0; n < domain.MaxOn-1; n++ {
		id := saveSchemaAutomation(t, store, fmt.Sprintf("Existing %d", n), domain.KindCron)
		if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
	}
	ids := []string{
		saveSchemaAutomation(t, store, "Race one", domain.KindCron),
		saveSchemaAutomation(t, store, "Race two", domain.KindCron),
	}
	firstID, secondID := ids[first], ids[1-first]
	tx, err := store.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, ownerAccess.Allow); err != nil {
		t.Fatal(err)
	}
	var mode, reason string
	if err := tx.QueryRow(context.Background(), `SELECT mode, reason FROM tasks.automations WHERE id = $1::uuid FOR UPDATE`, firstID).Scan(&mode, &reason); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE tasks.automations SET mode = $2 WHERE id = $1::uuid`, firstID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	pid := automationPID(t, tx)
	done := make(chan error, 1)
	go func() { done <- app.SetMode(context.Background(), store, ownerAccess, secondID, domain.ModeOn) }()
	waitAutomationBlocked(t, store.Pool, pid)
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, domain.ErrOnLimit) {
		t.Fatalf("second switch on = %v, want %v", err, domain.ErrOnLimit)
	}
	var on int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.automations WHERE owner_user_id = $1::uuid AND mode = 'on'`, ownerUser).Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != domain.MaxOn {
		t.Fatalf("on after race = %d, want %d", on, domain.MaxOn)
	}
}

func raceDailyLimit(t *testing.T, firstKey string) {
	t.Helper()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	id := saveSchemaAutomation(t, store, "Daily race", domain.KindEvent)
	if err := app.SetMode(context.Background(), store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < domain.MaxFiresPerDay-1; n++ {
		if _, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, fmt.Sprintf("seed-%d", n), nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	secondKey := "race-one"
	if firstKey == secondKey {
		secondKey = "race-two"
	}
	tx, err := store.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, ownerAccess.Allow); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := tx.QueryRow(context.Background(), `SELECT mode FROM tasks.automations WHERE id = $1::uuid FOR UPDATE`, id).Scan(&mode); err != nil || mode != domain.ModeOn {
		t.Fatalf("lock daily fire = mode:%q err:%v", mode, err)
	}
	pid := automationPID(t, tx)
	done := make(chan error, 1)
	go func() {
		_, _, err := app.Fire(context.Background(), store, gate, ownerAccess, id, secondKey, nil, "")
		done <- err
	}()
	waitAutomationBlocked(t, store.Pool, pid)
	rawOpenAutomationFire(t, tx, id, firstKey)
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	var notOpened domain.NotOpened
	if err := <-done; !errors.As(err, &notOpened) || notOpened.Outcome != domain.OutcomeRefused || notOpened.Reason != domain.ReasonDailyLimit {
		t.Fatalf("second fire = %v, want refused daily limit", err)
	}
	var openedRows, refusedRows int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key IN ('race-one', 'race-two') AND outcome = 'opened'`, id).Scan(&openedRows); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key IN ('race-one', 'race-two') AND outcome = 'refused'`, id).Scan(&refusedRows); err != nil {
		t.Fatal(err)
	}
	if openedRows != 1 || refusedRows != 1 {
		t.Fatalf("race fire rows = opened:%d refused:%d, want 1:1", openedRows, refusedRows)
	}
}

func automationPID(t *testing.T, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

func waitAutomationBlocked(t *testing.T, pool *pgxpool.Pool, pid int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		blocked, err := pgtest.BlockedBy(ctx, pool, pid)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("automation race did not block")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func rawOpenAutomationFire(t *testing.T, tx pgx.Tx, automationID, key string) {
	t.Helper()
	ctx := context.Background()
	var opened int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid AND outcome = 'opened' AND fired_at > now() - interval '24 hours'`, automationID).Scan(&opened); err != nil || opened != domain.MaxFiresPerDay-1 {
		t.Fatalf("opened fires before raw fire = %d, %v", opened, err)
	}
	var goal, agentID, kind string
	var budget int64
	if err := tx.QueryRow(ctx, `
		SELECT template.goal, template.budget, template.agent_id::text, automation.kind
		FROM tasks.automation_template($1::uuid) AS template
		JOIN tasks.automations AS automation ON automation.id = $1::uuid`, automationID).Scan(&goal, &budget, &agentID, &kind); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, automation_id, budget, runner_owned, agent_id, plan_approval, tainted)
		VALUES ($1::uuid, 'private', $2, 'Planning', 'task:create,task:view,task:edit', $3::uuid, $4, true, $5::uuid, 'risky', $6)
		RETURNING id::text`, ownerUser, goal, automationID, budget, agentID, kind != domain.KindCron).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor) VALUES ($1::uuid, 1, '', 'Planning', 'open', 'person')`, taskID); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := tx.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, taskID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome) VALUES ($1::uuid, $2, $3::uuid, 'opened')`, automationID, key, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT tasks.count_automation_fire($1::uuid, false)`, automationID); err != nil {
		t.Fatal(err)
	}
}

func saveSchemaAutomation(t *testing.T, store postgres.Store, name, kind string) string {
	t.Helper()
	return saveSchemaAutomationFor(t, store, ownerAccess, name, kind)
}

// saveSchemaAutomationFor saves an automation and its own template as access.
func saveSchemaAutomationFor(t *testing.T, store postgres.Store, access app.Access, name, kind string) string {
	t.Helper()
	spec := "0 9 * * *"
	if kind == domain.KindOnce {
		spec = "2026-12-30T09:00:00Z"
	}
	templateID, err := app.SaveTemplate(context.Background(), store, access, "", domain.Template{
		Goal:    "File the report",
		AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa",
		Budget:  40,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := app.SaveAutomation(context.Background(), store, access, domain.NewAutomation{
		TemplateID: templateID,
		Name:       name,
		Kind:       kind,
		Spec:       spec,
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func schemaAppRefused(t *testing.T, pool *pgxpool.Pool, stmt, id string) {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, ownerAccess.Allow); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), stmt, id); sqlState(err) != "42501" {
		t.Fatalf("%s = %v, want 42501", stmt, err)
	}
}

func TestAutomationRunnerPolicies(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	cronID := saveSchemaAutomation(t, store, "Runner cron", domain.KindCron)
	onceID := saveSchemaAutomation(t, store, "Runner once", domain.KindOnce)
	otherAccess := app.Access{UserID: otherUser, Allow: ownerAccess.Allow}
	otherTemplate, err := app.SaveTemplate(ctx, store, otherAccess, "", domain.Template{Goal: "Other", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := app.SaveAutomation(ctx, store, otherAccess, domain.NewAutomation{Name: "Runner other", TemplateID: otherTemplate, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, cronID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, onceID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, otherAccess, otherID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automations SET next_fire_at=now()-interval '1 minute' WHERE id=$1::uuid`, cronID); err != nil {
		t.Fatal(err)
	}
	if _, err := pgtest.App(t, owner).Exec(ctx, `SELECT * FROM tasks.automations_due(1)`); sqlState(err) != "42501" {
		t.Fatalf("app automations_due = %v, want 42501", err)
	}
	ownerTask, err := app.ApplyTransition(ctx, store, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Owner run"})
	if err != nil {
		t.Fatal(err)
	}
	otherTask, err := app.ApplyTransition(ctx, store, otherAccess, "", domain.Input{Kind: domain.Open, Goal: "Other run"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET visibility = 'everyone' WHERE id = $1::uuid`, otherTask.ID); err != nil {
		t.Fatal(err)
	}
	var ownerRun, otherRun string
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, ownerTask.ID).Scan(&ownerRun); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, otherTask.ID).Scan(&otherRun); err != nil {
		t.Fatal(err)
	}
	for _, runID := range []string{ownerRun, otherRun} {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	sharedAccess := ownerAccess
	sharedAccess.SharedView = "{" + otherTask.ID + "}"
	sharedAccess.SharedEdit = "{" + otherTask.ID + "}"
	asRole(t, owner, "upmo_runner", sharedAccess, true, func(tx pgx.Tx) {
		var due int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.automations_due(1)`).Scan(&due); err != nil || due != 1 {
			t.Fatalf("runner due = %d %v, want one without recursion", due, err)
		}
		var seenRuns, seenEvents int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE id=$1::uuid`, otherRun).Scan(&seenRuns); err != nil || seenRuns != 0 {
			t.Fatalf("runner sees other run = %d %v", seenRuns, err)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.run_events WHERE run_id=$1::uuid`, otherRun).Scan(&seenEvents); err != nil || seenEvents != 0 {
			t.Fatalf("runner sees other run events = %d %v", seenEvents, err)
		}
		if tag, err := tx.Exec(ctx, `UPDATE tasks.runs SET turn_seq = turn_seq + 1 WHERE id=$1::uuid`, otherRun); err != nil || tag.RowsAffected() != 0 {
			t.Fatalf("runner updates other run = %d %v", tag.RowsAffected(), err)
		}
		var taskID string
		err := tx.QueryRow(ctx, `
			INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, automation_id, budget, runner_owned, agent_id, plan_approval, tainted)
			VALUES ($1::uuid, 'private', 'Once runner task', 'Planning', $2, $3::uuid, 40, true, $4::uuid, 'risky', false)
			RETURNING id::text`, ownerUser, ownerAccess.Allow, onceID, "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa").Scan(&taskID)
		if err != nil || taskID == "" {
			t.Fatalf("runner inserts once task = %q %v", taskID, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor) VALUES ($1::uuid, 1, '', 'Planning', 'open', 'person')`, taskID); err != nil {
			t.Fatalf("runner inserts once task event = %v", err)
		}
		var runID string
		if err := tx.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, taskID).Scan(&runID); err != nil {
			t.Fatalf("runner inserts once run = %v", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID); err != nil {
			t.Fatalf("runner inserts once run event = %v", err)
		}
	})
	asRole(t, owner, "upmo_runner", ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, 'other-runner', 'pending', 'scheduled')`, otherID); sqlState(err) != "42501" {
			t.Fatalf("runner inserts other fire = %v, want 42501", err)
		}
	})
	asRole(t, owner, "upmo_runner", sharedAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued')`, otherTask.ID); sqlState(err) != "42501" {
			t.Fatalf("runner inserts shared other-owner run = %v, want 42501", err)
		}
	})
	asRole(t, owner, "upmo_runner", sharedAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 2, 'queued', 'running', 'claim')`, otherRun); sqlState(err) != "42501" {
			t.Fatalf("runner inserts shared other-owner run event = %v, want 42501", err)
		}
	})
}

func TestAutomationSchedulerDownDropsObjects(t *testing.T) {
	ctx := context.Background()
	raw, err := fs.ReadFile(tasks.Migrations(), "00001_tasks.sql")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "-- +goose Down"
	idx := strings.Index(string(raw), marker)
	if idx < 0 {
		t.Fatalf("missing %q", marker)
	}
	owner := up(t)
	if _, err := owner.Exec(ctx, string(raw)[idx+len(marker):]); err != nil {
		t.Fatalf("exec tasks Down SQL: %v", err)
	}
	var procs, triggers, policies int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='tasks' AND p.proname='automations_due'`).Scan(&procs); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname='automations_arm'`).Scan(&triggers); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE schemaname='tasks' AND policyname IN ('automations_owner_due', 'automations_runner_select', 'automations_runner_update', 'automations_runner_own', 'automation_fires_runner_select', 'automation_fires_runner_insert', 'automation_fires_runner_update', 'automation_fires_runner_own', 'runs_runner_owner_only', 'run_events_runner_owner_only', 'run_events_runner')`).Scan(&policies); err != nil {
		t.Fatal(err)
	}
	if procs != 0 || triggers != 0 || policies != 0 {
		t.Fatalf("scheduler objects after Down = procs:%d triggers:%d policies:%d", procs, triggers, policies)
	}
	var routeProcs, routeTriggers, routePolicies int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='tasks' AND p.proname IN ('reassign_automation', 'cancel_pending_fires', 'arm_automation', 'own_template')`).Scan(&routeProcs); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('tasks_own_template', 'tasks_own_template_update')`).Scan(&routeTriggers); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE schemaname='tasks' AND policyname IN ('automations_delete', 'automations_owner_cancel', 'automation_fires_owner_cancel', 'automations_owner_reassign', 'templates_owner_reassign', 'template_steps_owner_reassign', 'template_deliveries_owner_reassign', 'automation_fires_owner_reassign')`).Scan(&routePolicies); err != nil {
		t.Fatal(err)
	}
	if routeProcs != 0 || routeTriggers != 0 || routePolicies != 0 {
		t.Fatalf("automation route objects after Down = procs:%d triggers:%d policies:%d", routeProcs, routeTriggers, routePolicies)
	}
	if err := migrate.Up(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatalf("reapply tasks migrations: %v", err)
	}
}

// steppedUp is a fresh sign-in for a direct store call.
func steppedUp() bool { return true }

const schemaAgent = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"

// Example 4.b, database side: only the owner holding both edit names changes
// what an automation does, and only a manager's reassign clears owner_left.
func TestManagerCannotEditOtherOwnerFields(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Owner fields", domain.KindCron)
	before := automationFields(t, owner, id)

	// The manager holds every other name, so only the owner guard refuses.
	manager := app.Access{UserID: adminUser, Allow: ownerAccess.Allow + ",task:delete,automation:delete,members:manage"}
	for _, change := range []string{
		`name = 'Renamed'`,
		`notify = 'report'`,
		`kind = 'webhook'`,
		`spec = '0 10 * * *'`,
		`time_zone = 'Europe/Berlin'`,
		`owner_user_id = '` + adminUser + `'::uuid`,
		`reason = 'breaker'`,
		`mode = 'on'`,
		`key_hash = decode(repeat('00', 32), 'hex')`,
	} {
		asRole(t, owner, "upmo_app", manager, false, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET `+change+` WHERE id = $1::uuid`, id); sqlState(err) != "42501" {
				t.Errorf("manager sets %s = %v, want 42501", change, err)
			}
		})
	}
	if got := automationFields(t, owner, id); got != before {
		t.Fatalf("automation after refused manager edits = %s, want %s", got, before)
	}

	// A manager on its own automation still needs automation:edit.
	managerOwn := saveSchemaAutomationFor(t, store, app.Access{UserID: adminUser, Allow: ownerAccess.Allow}, "Manager own", domain.KindCron)
	noEdit := app.Access{UserID: adminUser, Allow: "task:create,task:view,task:edit,task:delete,automation:create,automation:view,automation:delete,members:manage"}
	for _, change := range []string{`name = 'Renamed'`, `spec = '0 10 * * *'`} {
		asRole(t, owner, "upmo_app", noEdit, false, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET `+change+` WHERE id = $1::uuid`, managerOwn); sqlState(err) != "42501" {
				t.Errorf("manager without automation:edit sets %s = %v, want 42501", change, err)
			}
		})
	}

	// The owner may still edit its own fields.
	asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET name = 'Owner rename', notify = 'report' WHERE id = $1::uuid`, id); err != nil {
			t.Errorf("owner edit = %v", err)
		}
	})

	// A restored owner cannot clear owner_left and then switch on.
	left := saveSchemaAutomation(t, store, "Restored owner", domain.KindCron)
	if err := app.OwnerLeft(ctx, store, ownerAccess, ownerUser); err != nil {
		t.Fatal(err)
	}
	asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET reason = '' WHERE id = $1::uuid`, left); sqlState(err) != "42501" {
			t.Errorf("restored owner clears owner_left = %v, want 42501", err)
		}
	})
	asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode = 'on' WHERE id = $1::uuid`, left); sqlState(err) != "23514" {
			t.Errorf("restored owner switch on = %v, want 23514", err)
		}
	})
	if _, mode, reason := automationState(t, owner, left); mode != domain.ModeOff || reason != domain.ReasonOwnerLeft {
		t.Fatalf("restored owner row = %s %q, want off owner_left", mode, reason)
	}

	// tasks.cancel_pending_fires needs the owner and all four names.
	cancelID := saveSchemaAutomationFor(t, store, app.Access{UserID: otherUser, Allow: ownerAccess.Allow}, "Cancel guard", domain.KindCron)
	setScheduledPending(t, owner, cancelID, "cron:2026-01-05T09:00:00Z", nil)
	full := []string{"task:view", "automation:view", "task:edit", "automation:edit"}
	for _, missing := range full {
		allow := []string{"task:create", "automation:create", "task:delete", "automation:delete"}
		for _, name := range full {
			if name != missing {
				allow = append(allow, name)
			}
		}
		asRole(t, owner, "upmo_app", app.Access{UserID: otherUser, Allow: strings.Join(allow, ",")}, false, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, 'rescheduled')`, cancelID); sqlState(err) != "42501" {
				t.Errorf("cancel without %s = %v, want 42501", missing, err)
			}
		})
	}
	asRole(t, owner, "upmo_app", app.Access{UserID: ownerUser, Allow: strings.Join(full, ",") + ",members:manage"}, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, 'disabled')`, cancelID); sqlState(err) != "42501" {
			t.Errorf("cancel by another owner = %v, want 42501", err)
		}
	})
	asRole(t, owner, "upmo_app", app.Access{UserID: otherUser, Allow: strings.Join(full, ",")}, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, 'breaker')`, cancelID); err == nil || !strings.Contains(err.Error(), "tasks: cancel reason") {
			t.Errorf("cancel with a foreign reason = %v, want tasks: cancel reason", err)
		}
	})
	asRole(t, owner, "upmo_runner", app.Access{UserID: otherUser, Allow: strings.Join(full, ",")}, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, 'disabled')`, cancelID); sqlState(err) != "42501" {
			t.Errorf("runner cancel = %v, want 42501", err)
		}
	})
	// upmo_app never writes a fire outcome directly.
	asRole(t, owner, "upmo_app", app.Access{UserID: otherUser, Allow: strings.Join(full, ",")}, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automation_fires SET outcome = 'skipped', reason = 'disabled' WHERE automation_id = $1::uuid`, cancelID); sqlState(err) != "42501" {
			t.Errorf("app fire update = %v, want 42501", err)
		}
	})
	if got := fireState(t, owner, cancelID, "cron:2026-01-05T09:00:00Z"); got != "pending/scheduled" {
		t.Fatalf("fire after refused cancels = %s, want pending/scheduled", got)
	}
	asRole(t, owner, "upmo_app", app.Access{UserID: otherUser, Allow: strings.Join(full, ",")}, true, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT tasks.cancel_pending_fires($1::uuid, 'disabled')`, cancelID); err != nil {
			t.Fatalf("owner cancel = %v", err)
		}
	})
	if got := fireState(t, owner, cancelID, "cron:2026-01-05T09:00:00Z"); got != "skipped/disabled" {
		t.Fatalf("fire after owner cancel = %s, want skipped/disabled", got)
	}
	if taskBool(t, owner, `SELECT scheduled_pending FROM tasks.automations WHERE id = $1::uuid`, cancelID) {
		t.Fatal("scheduled_pending after owner cancel = true")
	}
}

// Example 6.a, database side, under a table owner that is neither a superuser
// nor BYPASSRLS, so FORCE ROW LEVEL SECURITY binds the definers.
func TestReassignDefinerEnforcesForcedRLSAndActiveTarget(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	plainAutomationOwner(t, owner, "tasks_reassign_owner")
	const (
		disabledUser = "018f3b2c-7a10-7c4a-8e11-555555555555"
		invitedUser  = "018f3b2c-7a10-7c4a-8e11-666666666666"
		unknownUser  = "018f3b2c-7a10-7c4a-8e11-777777777777"
	)
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at, disabled_at)
		SELECT people.id, people.email, people.email_hash, 'test', people.name, role.id, people.joined, people.disabled
		FROM (VALUES
			($1::uuid, 'disabled@example.test', decode(repeat('55', 32), 'hex'), 'Disabled', now(), now()),
			($2::uuid, 'invited@example.test', decode(repeat('66', 32), 'hex'), 'Invited', NULL::timestamptz, NULL::timestamptz)
		) AS people(id, email, email_hash, name, joined, disabled)
		JOIN identity.roles AS role ON role.key = 'member'`, disabledUser, invitedUser); err != nil {
		t.Fatal(err)
	}
	manager := app.Access{UserID: adminUser, Allow: "members:manage"}

	// Alice's switched-on webhook with a key, a two-step template and one opened fire.
	templateID, err := app.SaveTemplate(ctx, store, ownerAccess, "", domain.Template{Goal: "File the report", AgentID: schemaAgent, Outline: []string{"Gather", "Write"}, Deliveries: []string{"digest.md"}, Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	id, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{TemplateID: templateID, Name: "Hooked", Kind: domain.KindWebhook, Spec: "hook", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automations SET key_hash = sha256('old-secret'::bytea) WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	firstTask := seedOpenedFire(t, owner, store, id, "K1")

	// The definer refuses a caller without members:manage, holding every other name.
	asRole(t, owner, "upmo_app", app.Access{UserID: adminUser, Allow: ownerAccess.Allow + ",task:delete,automation:delete"}, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT tasks.reassign_automation($1::uuid, $2::uuid)`, id, otherUser); sqlState(err) != "42501" {
			t.Errorf("reassign without members:manage = %v, want 42501", err)
		}
	})
	asRole(t, owner, "upmo_runner", manager, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `SELECT tasks.reassign_automation($1::uuid, $2::uuid)`, id, otherUser); sqlState(err) != "42501" {
			t.Errorf("runner reassign = %v, want 42501", err)
		}
	})
	for _, target := range []string{disabledUser, invitedUser, unknownUser} {
		if err := app.Reassign(ctx, store, manager, id, target); !errors.Is(err, app.ErrInactiveOwner) {
			t.Errorf("reassign to %s = %v, want %v", target, err, app.ErrInactiveOwner)
		}
	}
	if got := taskText(t, owner, `SELECT owner_user_id::text || '/' || mode FROM tasks.automations WHERE id = $1::uuid`, id); got != ownerUser+"/on" {
		t.Fatalf("automation after refused reassigns = %s", got)
	}

	if err := app.Reassign(ctx, store, manager, id, otherUser); err != nil {
		t.Fatal(err)
	}
	var newOwner, newTemplate, mode, reason string
	var keyNull, armedNull, pending bool
	var failures int
	if err := owner.QueryRow(ctx, `SELECT owner_user_id::text, template_id::text, mode, reason, key_hash IS NULL, armed_at IS NULL, scheduled_pending, failures FROM tasks.automations WHERE id = $1::uuid`, id).Scan(&newOwner, &newTemplate, &mode, &reason, &keyNull, &armedNull, &pending, &failures); err != nil {
		t.Fatal(err)
	}
	if newOwner != otherUser || newTemplate == templateID || mode != domain.ModeOff || reason != "" || !keyNull || !armedNull || pending || failures != 0 {
		t.Fatalf("reassigned = owner:%s template:%s mode:%s reason:%q key null:%t armed null:%t pending:%t failures:%d", newOwner, newTemplate, mode, reason, keyNull, armedNull, pending, failures)
	}
	if got := templateCopy(t, owner, newTemplate); got != otherUser+"|File the report|"+schemaAgent+"|40|Gather,Write|digest.md" {
		t.Fatalf("copied template = %s", got)
	}
	if got := templateCopy(t, owner, templateID); got != ownerUser+"|File the report|"+schemaAgent+"|40|Gather,Write|digest.md" {
		t.Fatalf("original template = %s", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, id); got != 0 {
		t.Fatalf("fires after reassign = %d, want 0", got)
	}
	if got := taskText(t, owner, `SELECT owner_user_id::text FROM tasks.tasks WHERE id = $1::uuid`, firstTask); got != ownerUser {
		t.Fatalf("old fired task owner = %s, want %s", got, ownerUser)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'automation.reassign' AND target_id = $1`, id); got != 1 {
		t.Fatalf("reassign audit rows = %d, want 1", got)
	}

	// Same owner on owner_left: the reason and the key clear, the template and the history stay.
	sameTemplate, err := app.SaveTemplate(ctx, store, ownerAccess, "", domain.Template{Goal: "File the report", AgentID: schemaAgent, Budget: 40})
	if err != nil {
		t.Fatal(err)
	}
	same, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{TemplateID: sameTemplate, Name: "Same owner", Kind: domain.KindWebhook, Spec: "hook", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automations SET key_hash = sha256('same-secret'::bytea) WHERE id = $1::uuid`, same); err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, same, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	seedOpenedFire(t, owner, store, same, "kept")
	if _, err := owner.Exec(ctx, `INSERT INTO tasks.automation_fires (automation_id, dedup_key, outcome, reason) VALUES ($1::uuid, 'claimed', 'pending', 'scheduled')`, same); err != nil {
		t.Fatal(err)
	}
	if err := app.OwnerLeft(ctx, store, ownerAccess, ownerUser); err != nil {
		t.Fatal(err)
	}
	if err := app.Reassign(ctx, store, manager, same, ownerUser); err != nil {
		t.Fatal(err)
	}
	if got := taskText(t, owner, `SELECT owner_user_id::text || '|' || template_id::text || '|' || mode || '|' || reason || '|' || (key_hash IS NULL)::text FROM tasks.automations WHERE id = $1::uuid`, same); got != ownerUser+"|"+sameTemplate+"|off||true" {
		t.Fatalf("same-owner reassign = %s", got)
	}
	if got := fireState(t, owner, same, "kept"); got != "opened/" {
		t.Fatalf("kept fire = %s, want opened/", got)
	}
	if got := fireState(t, owner, same, "claimed"); got != "skipped/disabled" {
		t.Fatalf("claimed fire = %s, want skipped/disabled", got)
	}

	// Disabling the target conflicts with the reassign's FOR SHARE: either
	// order leaves no automation reassigned to a person disabled first.
	pgtest.BothOrders(t, map[string]func(*testing.T){
		"child-first": func(t *testing.T) { raceReassignDisable(t, owner, store, true) },
		"end-first":   func(t *testing.T) { raceReassignDisable(t, owner, store, false) },
	})
	// An edit and a reassign both lock the template first, so neither order deadlocks.
	pgtest.BothOrders(t, map[string]func(*testing.T){
		"child-first": func(t *testing.T) { raceReassignEdit(t, owner, store, true) },
		"end-first":   func(t *testing.T) { raceReassignEdit(t, owner, store, false) },
	})
}

// raceReassignDisable races identity.member_disable's FOR NO KEY UPDATE on the
// target person against the reassign's FOR SHARE.
func raceReassignDisable(t *testing.T, owner *pgxpool.Pool, store postgres.Store, disableFirst bool) {
	ctx := context.Background()
	target := "018f3b2c-7a10-7c4a-8e11-88888888888" + map[bool]string{true: "1", false: "2"}[disableFirst]
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT $1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'test', 'Target', role.id, now()
		FROM identity.roles AS role WHERE role.key = 'member'`, target, target+"@example.test"); err != nil {
		t.Fatal(err)
	}
	id := saveSchemaAutomation(t, store, "Disable race", domain.KindCron)
	manager := app.Access{UserID: adminUser, Allow: "members:manage"}
	if disableFirst {
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM identity.users WHERE id = $1::uuid FOR NO KEY UPDATE`, target); err != nil {
			t.Fatal(err)
		}
		pid := automationPID(t, tx)
		done := make(chan error, 1)
		go func() { done <- app.Reassign(ctx, store, manager, id, target) }()
		waitAutomationBlocked(t, owner, pid)
		if _, err := tx.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, target); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, app.ErrInactiveOwner) {
			t.Fatalf("reassign after disable = %v, want %v", err, app.ErrInactiveOwner)
		}
		if got := taskText(t, owner, `SELECT owner_user_id::text FROM tasks.automations WHERE id = $1::uuid`, id); got != ownerUser {
			t.Fatalf("owner after refused reassign = %s, want %s", got, ownerUser)
		}
		return
	}
	tx := appTx(t, store.Pool, manager)
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT tasks.reassign_automation($1::uuid, $2::uuid)`, id, target); err != nil {
		t.Fatal(err)
	}
	pid := automationPID(t, tx)
	done := make(chan error, 1)
	go func() {
		_, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, target)
		done <- err
	}()
	waitAutomationBlocked(t, owner, pid)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The reassign committed while the person was active; the disable came after it.
	if got := taskText(t, owner, `SELECT owner_user_id::text || '/' || mode FROM tasks.automations WHERE id = $1::uuid`, id); got != target+"/off" {
		t.Fatalf("automation after reassign then disable = %s", got)
	}
}

// raceReassignEdit races an edit's template-first locks against the reassign.
func raceReassignEdit(t *testing.T, owner *pgxpool.Pool, store postgres.Store, editFirst bool) {
	ctx := context.Background()
	id := saveSchemaAutomation(t, store, "Edit race", domain.KindCron)
	manager := app.Access{UserID: adminUser, Allow: "members:manage"}
	templateID := taskText(t, owner, `SELECT template_id::text FROM tasks.automations WHERE id = $1::uuid`, id)
	if editFirst {
		// The edit's lock order: the template, then every automation on it.
		tx := appTx(t, store.Pool, ownerAccess)
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks.templates WHERE id = $1::uuid FOR UPDATE`, templateID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks.automations WHERE template_id = $1::uuid AND owner_user_id = $2::uuid ORDER BY id FOR UPDATE`, templateID, ownerUser); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.templates SET budget = 41 WHERE id = $1::uuid`, templateID); err != nil {
			t.Fatal(err)
		}
		pid := automationPID(t, tx)
		done := make(chan error, 1)
		go func() { done <- app.Reassign(ctx, store, manager, id, otherUser) }()
		waitAutomationBlocked(t, owner, pid)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("reassign after edit = %v", err)
		}
		newTemplate := taskText(t, owner, `SELECT template_id::text FROM tasks.automations WHERE id = $1::uuid`, id)
		if got := taskInt(t, owner, `SELECT budget FROM tasks.templates WHERE id = $1::uuid`, newTemplate); got != 41 {
			t.Fatalf("copied budget = %d, want the committed edit 41", got)
		}
		return
	}
	tx := appTx(t, store.Pool, manager)
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT tasks.reassign_automation($1::uuid, $2::uuid)`, id, otherUser); err != nil {
		t.Fatal(err)
	}
	pid := automationPID(t, tx)
	budget := int64(41)
	done := make(chan error, 1)
	go func() {
		_, err := store.UpdateAutomation(ctx, ownerAccess, id, app.UpdateAutomationInput{Budget: &budget}, steppedUp)
		done <- err
	}()
	waitAutomationBlocked(t, owner, pid)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, app.ErrGone) {
		t.Fatalf("edit after reassign = %v, want %v", err, app.ErrGone)
	}
	if got := taskInt(t, owner, `SELECT budget FROM tasks.templates WHERE id = $1::uuid`, templateID); got != 40 {
		t.Fatalf("old template budget after refused edit = %d, want 40", got)
	}
}

// Example 8.a, database side: an edit, a switch-off and a reassign each end
// the scheduler's pending claim, and a late finalize opens nothing.
func TestPendingClaimsCanceledOnEditAndReassign(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	scheduler := postgres.Scheduler{Store: store, Gate: gate}
	stale := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	staleKey := "cron:" + stale.Format(time.RFC3339)
	claimed := func(name string) string {
		t.Helper()
		id := saveSchemaAutomation(t, store, name, domain.KindCron)
		if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
		next := time.Now().UTC().Add(time.Hour)
		setScheduledPending(t, owner, id, staleKey, &next)
		return id
	}
	pendingOf := func(id string) bool {
		t.Helper()
		return taskBool(t, owner, `SELECT scheduled_pending FROM tasks.automations WHERE id = $1::uuid`, id)
	}
	opened := func(id string) int64 {
		t.Helper()
		return taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, id)
	}

	// A new schedule ends the claim and stays on.
	rescheduled := claimed("Rescheduled")
	spec := "0 10 * * *"
	if _, err := store.UpdateAutomation(ctx, ownerAccess, rescheduled, app.UpdateAutomationInput{Spec: &spec}, nil); err != nil {
		t.Fatal(err)
	}
	if got := fireState(t, owner, rescheduled, staleKey); got != "skipped/rescheduled" || pendingOf(rescheduled) {
		t.Fatalf("rescheduled claim = %s pending:%t, want skipped/rescheduled and false", got, pendingOf(rescheduled))
	}
	if _, mode, _ := automationState(t, owner, rescheduled); mode != domain.ModeOn {
		t.Fatalf("rescheduled mode = %s, want on", mode)
	}

	// cron to once: the stale cron claim's finalize must not switch the once off.
	toOnce := claimed("To once")
	once, target := domain.KindOnce, time.Now().UTC().Add(48*time.Hour).Truncate(time.Minute).Format(time.RFC3339)
	if _, err := store.UpdateAutomation(ctx, ownerAccess, toOnce, app.UpdateAutomationInput{Kind: &once, Spec: &target}, nil); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.FinalizeKeyForTest(ctx, postgres.DueAutomation{ID: toOnce, OwnerID: ownerUser}, staleKey); err != nil {
		t.Fatal(err)
	}
	if _, mode, _ := automationState(t, owner, toOnce); mode != domain.ModeOn || opened(toOnce) != 0 {
		t.Fatalf("once after stale finalize = %s with %d tasks, want on and 0", mode, opened(toOnce))
	}
	if got := fireState(t, owner, toOnce, staleKey); got != "skipped/rescheduled" {
		t.Fatalf("stale claim after finalize = %s, want skipped/rescheduled", got)
	}

	// cron to webhook and back: the claim ends, and leaving webhook drops the key.
	hook := claimed("To webhook")
	webhook, hookSpec := domain.KindWebhook, "hook"
	if _, err := store.UpdateAutomation(ctx, ownerAccess, hook, app.UpdateAutomationInput{Kind: &webhook, Spec: &hookSpec}, nil); err != nil {
		t.Fatal(err)
	}
	if got := fireState(t, owner, hook, staleKey); got != "skipped/rescheduled" || pendingOf(hook) {
		t.Fatalf("webhook claim = %s pending:%t", got, pendingOf(hook))
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automations SET key_hash = sha256('hook-secret'::bytea) WHERE id = $1::uuid`, hook); err != nil {
		t.Fatal(err)
	}
	cron, cronSpec := domain.KindCron, "0 9 * * *"
	if _, err := store.UpdateAutomation(ctx, ownerAccess, hook, app.UpdateAutomationInput{Kind: &cron, Spec: &cronSpec}, nil); err != nil {
		t.Fatal(err)
	}
	if taskBool(t, owner, `SELECT key_hash IS NOT NULL FROM tasks.automations WHERE id = $1::uuid`, hook) {
		t.Fatal("key_hash kept after webhook to cron")
	}

	// Switching off ends the claim; switching on again does not revive it.
	off := claimed("Switched off")
	if _, err := store.SetAutomationMode(ctx, ownerAccess, off, domain.ModeOff, nil); err != nil {
		t.Fatal(err)
	}
	if got := fireState(t, owner, off, staleKey); got != "skipped/disabled" || pendingOf(off) {
		t.Fatalf("switched-off claim = %s pending:%t", got, pendingOf(off))
	}
	if _, err := store.SetAutomationMode(ctx, ownerAccess, off, domain.ModeOn, steppedUp); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.FinalizeKeyForTest(ctx, postgres.DueAutomation{ID: off, OwnerID: ownerUser}, staleKey); err != nil {
		t.Fatal(err)
	}
	if got := fireState(t, owner, off, staleKey); got != "skipped/disabled" || pendingOf(off) || opened(off) != 0 {
		t.Fatalf("re-enabled claim = %s pending:%t tasks:%d", got, pendingOf(off), opened(off))
	}

	// A reassign drops the claim with the history; a late finalize opens nothing.
	moved := claimed("Moved")
	if err := app.Reassign(ctx, store, app.Access{UserID: adminUser, Allow: "members:manage"}, moved, otherUser); err != nil {
		t.Fatal(err)
	}
	if pendingOf(moved) || taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, moved) != 0 {
		t.Fatal("reassign kept the pending claim")
	}
	for _, who := range []string{ownerUser, otherUser} {
		if err := scheduler.FinalizeScheduled(ctx, postgres.DueAutomation{ID: moved, OwnerID: who}); err != nil {
			t.Fatal(err)
		}
	}
	if opened(moved) != 0 {
		t.Fatalf("late finalize after reassign opened %d tasks", opened(moved))
	}

	// A runner fire whose claim is gone or settled is a no-op.
	gone := claimed("Claim gone")
	if _, err := owner.Exec(ctx, `DELETE FROM tasks.automation_fires WHERE automation_id = $1::uuid`, gone); err != nil {
		t.Fatal(err)
	}
	settled := claimed("Claim settled")
	if _, err := owner.Exec(ctx, `UPDATE tasks.automation_fires SET outcome = 'skipped', reason = 'rescheduled' WHERE automation_id = $1::uuid`, settled); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{gone, settled} {
		_, _, err := store.Fire(ctx, ownerAccess, app.FireInput{AutomationID: id, Dedup: staleKey, AgentID: schemaAgent, Runner: true})
		var notOpened domain.NotOpened
		if !errors.As(err, &notOpened) || notOpened != (domain.NotOpened{Outcome: domain.OutcomeSkipped, Reason: domain.ReasonDisabled}) {
			t.Fatalf("runner fire without a pending claim = %v, want skipped disabled", err)
		}
		if opened(id) != 0 {
			t.Fatalf("runner fire without a pending claim opened %d tasks", opened(id))
		}
	}
}

// A bad slot on a manual run is the caller's mistake: it never counts toward
// the breaker, and only a manual run records automation.run.
func TestFireManualBadSlotDoesNotTrip(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Report for {{region}}", 40)
	id, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{TemplateID: templateID, Name: "Regional", Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	for n, values := range []map[string]string{nil, {"region": ""}, {"region": "  "}} {
		if _, _, err := app.FireManual(ctx, store, gate, ownerAccess, id, fmt.Sprintf("manual:%d", n), values); !errors.Is(err, domain.ErrSlot) {
			t.Fatalf("manual fire %d = %v, want %v", n, err, domain.ErrSlot)
		}
	}
	if failures, mode, _ := automationState(t, owner, id); failures != 0 || mode != domain.ModeOn {
		t.Fatalf("after bad manual slots = failures:%d mode:%s, want 0 on", failures, mode)
	}
	taskID, reused, err := app.FireManual(ctx, store, gate, ownerAccess, id, "manual:ok", map[string]string{"region": "EMEA"})
	if err != nil || reused {
		t.Fatalf("manual fire = %s %t %v", taskID, reused, err)
	}
	if got := taskText(t, owner, `SELECT goal FROM tasks.tasks WHERE id = $1::uuid`, taskID); got != "Report for EMEA" {
		t.Fatalf("manual goal = %q", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'automation.run' AND target_id = $1`, id); got != 1 {
		t.Fatalf("automation.run rows after a manual run = %d, want 1", got)
	}
	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, id, "event:ok", map[string]string{"region": "APAC"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'automation.run' AND target_id = $1`, id); got != 1 {
		t.Fatalf("automation.run rows after a plain fire = %d, want 1", got)
	}
	// The plain fire keeps its breaker contract.
	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, id, "event:bad", nil, ""); !errors.Is(err, domain.ErrSlot) {
		t.Fatalf("plain bad slot = %v", err)
	}
	if failures, _, _ := automationState(t, owner, id); failures != 1 {
		t.Fatalf("plain bad slot failures = %d, want 1", failures)
	}
}

// plainAutomationOwner hands the automation tables and definers to a role
// that is neither a superuser nor BYPASSRLS, so FORCE binds them.
func plainAutomationOwner(t *testing.T, owner *pgxpool.Pool, role string) {
	t.Helper()
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			_, _ = owner.Exec(context.Background(), stmt)
		}
	})
	for _, stmt := range []string{
		`ALTER TABLE tasks.automations OWNER TO ` + role,
		`ALTER TABLE tasks.automation_fires OWNER TO ` + role,
		`ALTER TABLE tasks.templates OWNER TO ` + role,
		`ALTER TABLE tasks.template_steps OWNER TO ` + role,
		`ALTER TABLE tasks.template_deliveries OWNER TO ` + role,
		`ALTER FUNCTION tasks.reassign_automation(uuid, uuid) OWNER TO ` + role,
		`ALTER FUNCTION tasks.cancel_pending_fires(uuid, text) OWNER TO ` + role,
		`GRANT USAGE ON SCHEMA tasks, identity TO ` + role,
		`GRANT SELECT, UPDATE ON identity.users TO ` + role,
	} {
		if _, err := owner.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func appTx(t *testing.T, pool *pgxpool.Pool, access app.Access) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, access.UserID, access.Allow); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatal(err)
	}
	return tx
}

// seedOpenedFire opens a task for the automation's owner and records it as an opened fire.
func seedOpenedFire(t *testing.T, owner *pgxpool.Pool, store postgres.Store, automationID, key string) string {
	t.Helper()
	task, err := app.ApplyTransition(context.Background(), store, ownerAccess, "", domain.Input{Kind: domain.Open, Goal: "Fired " + key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(context.Background(), `INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome) VALUES ($1::uuid, $2, $3::uuid, 'opened')`, automationID, key, task.ID); err != nil {
		t.Fatal(err)
	}
	return task.ID
}

func fireState(t *testing.T, owner *pgxpool.Pool, automationID, key string) string {
	t.Helper()
	var state string
	if err := owner.QueryRow(context.Background(), `SELECT outcome || '/' || reason FROM tasks.automation_fires WHERE automation_id = $1::uuid AND dedup_key = $2`, automationID, key).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func automationFields(t *testing.T, owner *pgxpool.Pool, id string) string {
	t.Helper()
	return taskText(t, owner, `SELECT concat_ws('|', owner_user_id, template_id, name, kind, spec, time_zone, notify, mode, reason, key_hash IS NULL) FROM tasks.automations WHERE id = $1::uuid`, id)
}

// templateCopy is a template as owner|goal|agent|budget|steps|deliveries.
func templateCopy(t *testing.T, owner *pgxpool.Pool, id string) string {
	t.Helper()
	return taskText(t, owner, `
		SELECT concat_ws('|', template.owner_user_id, template.goal, template.agent_id, template.budget,
			(SELECT string_agg(title, ',' ORDER BY seq) FROM tasks.template_steps WHERE template_id = template.id),
			(SELECT string_agg(target, ',' ORDER BY seq) FROM tasks.template_deliveries WHERE template_id = template.id))
		FROM tasks.templates AS template WHERE template.id = $1::uuid`, id)
}

// owner_left outlives the failure threshold, and the field guard holds, when
// the definer runs as the real table owner on a session that never set
// upmo.automation_reassign.
func TestOwnerLeftSurvivesTheBreakerUnderTheDefinerOwner(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	id := saveSchemaAutomation(t, store, "Left at the threshold", domain.KindCron)
	if err := app.OwnerLeft(ctx, store, ownerAccess, ownerUser); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automations SET failures = 2 WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	_, plainOwner := tableOwner(t, owner,
		[]string{"tasks.automations", "tasks.automation_fires"},
		[]string{"tasks.arm_automation()", "tasks.count_automation_fire(uuid, boolean)"}, true)

	// The guard itself, as the table owner and with the setting unset.
	for _, tc := range []struct {
		name, change string
		access       app.Access
	}{
		{"restored owner clears owner_left", `reason = ''`, ownerAccess},
		{"restored owner trades owner_left for breaker", `reason = 'breaker'`, ownerAccess},
		{"manager renames", `name = 'Renamed'`, app.Access{UserID: adminUser, Allow: ownerAccess.Allow + ",members:manage"}},
	} {
		tx := appTx(t, plainOwner, tc.access)
		var unset bool
		if err := tx.QueryRow(ctx, `SELECT current_setting('upmo.automation_reassign', true) IS NULL`).Scan(&unset); err != nil || !unset {
			t.Fatalf("upmo.automation_reassign unset = %t %v, want true", unset, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET `+tc.change+` WHERE id = $1::uuid`, id); sqlState(err) != "42501" {
			t.Errorf("%s as the table owner = %v, want 42501", tc.name, err)
		}
		_ = tx.Rollback(ctx)
	}

	tx := appTx(t, store.Pool, ownerAccess)
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT tasks.count_automation_fire($1::uuid, true)`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if failures, mode, reason := automationState(t, owner, id); failures != domain.BreakerLimit || mode != domain.ModeOff || reason != domain.ReasonOwnerLeft {
		t.Errorf("third failure after owner_left = %d %s %q, want 3 off owner_left", failures, mode, reason)
	}
	if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); !errors.Is(err, domain.ErrMode) {
		t.Errorf("restored owner switch on = %v, want %v", err, domain.ErrMode)
	}
}

// members:manage opens the update policy, so the trigger alone keeps a manager
// without an edit name from switching on its own automation.
func TestSwitchOnNeedsBothEditNames(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	full := ownerAccess.Allow + ",task:delete,automation:delete,members:manage"
	id := saveSchemaAutomationFor(t, store, app.Access{UserID: adminUser, Allow: full}, "Manager own", domain.KindCron)
	for _, missing := range []string{"task:edit", "automation:edit"} {
		kept := []string{}
		for _, name := range strings.Split(full, ",") {
			if name != missing {
				kept = append(kept, name)
			}
		}
		access := app.Access{UserID: adminUser, Allow: strings.Join(kept, ",")}
		if len(kept) != len(strings.Split(full, ","))-1 {
			t.Fatalf("%s is not in %s", missing, full)
		}
		asRole(t, owner, "upmo_app", access, false, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode = 'on' WHERE id = $1::uuid`, id); sqlState(err) != "42501" {
				t.Errorf("switch on without %s = %v, want 42501", missing, err)
			}
		})
	}
	asRole(t, owner, "upmo_app", app.Access{UserID: adminUser, Allow: full}, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `UPDATE tasks.automations SET mode = 'on' WHERE id = $1::uuid`, id); err != nil {
			t.Errorf("switch on with every name = %v", err)
		}
	})
}

// The scheduler checks the claim, commits, and only then fires. A change that
// lands in between ends the claim: the runner opens nothing and reports no error.
func TestRunnerFireAfterTheClaimEnded(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	key := "cron:" + time.Now().UTC().Add(-time.Minute).Truncate(time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name  string
		end   func(id string) error
		fires string
	}{
		{"switch off", func(id string) error {
			_, err := store.SetAutomationMode(ctx, ownerAccess, id, domain.ModeOff, nil)
			return err
		}, "skipped/disabled"},
		{"reassign", func(id string) error {
			return app.Reassign(ctx, store, app.Access{UserID: adminUser, Allow: "members:manage"}, id, otherUser)
		}, ""},
		{"delete", func(id string) error {
			return store.DeleteAutomation(ctx, app.Access{UserID: ownerUser, Allow: ownerAccess.Allow + ",task:delete,automation:delete"}, id)
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := saveSchemaAutomation(t, store, "Raced", domain.KindCron)
			if err := app.SetMode(ctx, store, ownerAccess, id, domain.ModeOn); err != nil {
				t.Fatal(err)
			}
			next := time.Now().UTC().Add(time.Hour)
			setScheduledPending(t, owner, id, key, &next)
			// The gate runs after finalizeKey commits and before Store.Fire locks.
			ended := 0
			raced := app.AutoGate{Registered: gate.Registered, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
				ended++
				return domain.PlanApprovalAlways, true, tc.end(id)
			}}
			if err := (postgres.Scheduler{Store: store, Gate: raced}).FinalizeKeyForTest(ctx, postgres.DueAutomation{ID: id, OwnerID: ownerUser}, key); err != nil {
				t.Errorf("finalize = %v, want nil", err)
			}
			if ended != 1 {
				t.Fatalf("the change ran %d times, want 1", ended)
			}
			if got := taskText(t, owner, `SELECT coalesce(string_agg(outcome || '/' || reason, ','), '') FROM tasks.automation_fires WHERE automation_id = $1::uuid`, id); got != tc.fires {
				t.Errorf("fires = %q, want %q", got, tc.fires)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, id); got != 0 {
				t.Errorf("tasks = %d, want 0", got)
			}
		})
	}
}
