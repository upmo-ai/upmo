//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

var liveNames = []string{"task:create", "task:view", "task:edit", "automation:view", "automation:edit"}

func setWebhookRole(t *testing.T, owner *pgxpool.Pool, names []string) {
	t.Helper()
	if _, err := owner.Exec(t.Context(), `
		WITH custom AS (
			INSERT INTO identity.roles (name, permissions) VALUES ('Webhook role', $2::text[]) RETURNING id
		)
		UPDATE identity.users SET role_id = (SELECT id FROM custom) WHERE id = $1::uuid`, ownerUser, names); err != nil {
		t.Fatal(err)
	}
}

const (
	lockPerson = `SELECT id FROM identity.users WHERE id = $1::uuid FOR NO KEY UPDATE`
	lockRole   = `SELECT id FROM identity.roles WHERE id = (SELECT role_id FROM identity.users WHERE id = $1::uuid) FOR NO KEY UPDATE`
	lockAuto   = `SELECT id FROM tasks.automations WHERE id = $1::uuid FOR UPDATE`
)

func TestLockLiveAccess(t *testing.T) {
	owner := up(t)
	ctx := t.Context()
	const query = `SELECT identity.lock_live_access($1::text[])`
	check := func(name string, access app.Access, perms []string, want bool) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			asRole(t, owner, "upmo_app", access, false, func(tx pgx.Tx) {
				var live bool
				if err := tx.QueryRow(ctx, query, perms).Scan(&live); err != nil || live != want {
					t.Fatalf("lock_live_access = %t, %v, want %t, nil", live, err, want)
				}
				if want {
					for _, probe := range []string{lockPerson, lockRole} {
						if _, err := owner.Exec(ctx, probe+" NOWAIT", ownerUser); sqlState(err) != "55P03" {
							t.Fatalf("%s NOWAIT = %v, want 55P03", probe, err)
						}
					}
				}
			})
		})
	}
	for _, role := range []string{"member", "admin", "owner"} {
		setOwnerRole(t, owner, role)
		check(role, app.Access{UserID: ownerUser}, liveNames, true)
	}
	check("null names", ownerAccess, nil, false)
	check("empty names", ownerAccess, []string{}, false)
	check("unknown name", ownerAccess, []string{"task:unknown"}, false)
	check("unknown person", app.Access{UserID: uuid.NewString(), Allow: ownerAccess.Allow}, liveNames, false)
	check("no session", app.Access{}, liveNames, false)
	setOwnerRole(t, owner, "viewer")
	check("viewer", ownerAccess, liveNames, false)
	setWebhookRole(t, owner, []string{"members:manage"})
	check("manager only", ownerAccess, liveNames, false)
	setOwnerRole(t, owner, "member")
	setOwnerDisabled(t, owner, true)
	check("disabled", ownerAccess, liveNames, false)
	setOwnerDisabled(t, owner, false)
	if _, err := owner.Exec(ctx, `UPDATE identity.users SET joined_at = NULL WHERE id = $1::uuid`, ownerUser); err != nil {
		t.Fatal(err)
	}
	check("invited", ownerAccess, liveNames, false)
	asRole(t, owner, "upmo_runner", ownerAccess, false, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, query, liveNames); sqlState(err) != "42501" {
			t.Fatalf("runner lock_live_access = %v, want 42501", err)
		}
	})
}

func webhookFire(t *testing.T) (*pgxpool.Pool, postgres.Store, app.FireInput) {
	t.Helper()
	owner, store, _, id := schedulerAutomationKind(t, domain.KindWebhook, "webhook")
	return owner, store, app.FireInput{AutomationID: id, AgentID: schemaAgent, Dedup: "first", Webhook: true}
}

func webhookCounts(t *testing.T, owner *pgxpool.Pool, id string) string {
	t.Helper()
	return taskText(t, owner, `
		SELECT concat_ws('|', (SELECT count(*) FROM tasks.tasks), (SELECT count(*) FROM tasks.runs),
			(SELECT count(*) FROM audit.pending), (SELECT count(*) FROM tasks.automation_fires), failures)
		FROM tasks.automations WHERE id = $1::uuid`, id)
}

type fireResult struct {
	id     string
	reused bool
	err    error
	done   chan struct{}
}

func startFire(t *testing.T, store postgres.Store, access app.Access, in app.FireInput) *fireResult {
	t.Helper()
	r := &fireResult{done: make(chan struct{})}
	ctx := t.Context()
	go func() {
		defer close(r.done)
		r.id, r.reused, r.err = store.Fire(ctx, access, in)
	}()
	return r
}

func (r *fireResult) opened(t *testing.T, first string) string {
	t.Helper()
	<-r.done
	if r.err != nil || r.id == "" || r.reused != (first != "") || (first != "" && r.id != first) {
		t.Fatalf("Fire = %q, %t, %v, want success with prior task %q", r.id, r.reused, r.err, first)
	}
	return r.id
}

func (r *fireResult) refused(t *testing.T, owner *pgxpool.Pool, id, before string) {
	t.Helper()
	<-r.done
	if r.id != "" || r.reused || !errors.Is(r.err, app.ErrAccess) {
		t.Errorf("Fire = %q, %t, %v, want empty, false, ErrAccess", r.id, r.reused, r.err)
	}
	if after := webhookCounts(t, owner, id); after != before {
		t.Errorf("tasks|runs|audit|fires|failures = %s, want %s", after, before)
	}
}

func holdWebhookRow(t *testing.T, owner *pgxpool.Pool, query, id string) pgx.Tx {
	t.Helper()
	ctx := t.Context()
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if tag, err := tx.Exec(ctx, query, id); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("hold row = %v, %v, want one row", tag, err)
	}
	return tx
}

func TestWebhookFireRevocationRace(t *testing.T) {
	for name, revoke := range map[string]string{
		"disable": `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`,
		"demote":  `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = 'viewer') WHERE id = $1::uuid`,
		"edit":    `UPDATE identity.roles SET permissions = array_remove(permissions, 'automation:edit') WHERE id = (SELECT role_id FROM identity.users WHERE id = $1::uuid)`,
	} {
		for _, path := range []string{"new", "replay"} {
			t.Run(name+"/"+path, func(t *testing.T) {
				pgtest.BothOrders(t, map[string]func(*testing.T){
					"child-first": func(t *testing.T) { runWebhookRace(t, name, revoke, path, true) },
					"end-first":   func(t *testing.T) { runWebhookRace(t, name, revoke, path, false) },
				})
			})
		}
	}
}

func runWebhookRace(t *testing.T, name, revoke, path string, fireFirst bool) {
	ctx := t.Context()
	owner, store, in := webhookFire(t)
	setWebhookRole(t, owner, liveNames)
	var first string
	if path == "replay" {
		first = startFire(t, store, ownerAccess, in).opened(t, "")
	}
	before := webhookCounts(t, owner, in.AutomationID)
	if !fireFirst {
		tx := holdWebhookRow(t, owner, revoke, ownerUser)
		fire := startFire(t, store, ownerAccess, in)
		if !blockedOrDone(t, owner, automationPID(t, tx), fire.done) {
			t.Fatal("fire returned before revocation committed")
		}
		if name == "edit" {
			if _, err := owner.Exec(ctx, lockPerson+" NOWAIT", ownerUser); sqlState(err) != "55P03" {
				t.Fatalf("person lock while waiting for role = %v, want 55P03", err)
			}
		}
		if _, err := owner.Exec(ctx, lockAuto+" NOWAIT", in.AutomationID); err != nil {
			t.Fatalf("automation locked before live access: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		fire.refused(t, owner, in.AutomationID, before)
		return
	}

	// Pause Fire at the automation row, after both identity locks.
	tx := holdWebhookRow(t, owner, lockAuto, in.AutomationID)
	pid := automationPID(t, tx)
	fire := startFire(t, store, ownerAccess, in)
	waitAutomationBlocked(t, owner, pid)
	var firePID int32
	if err := owner.QueryRow(ctx, `
		SELECT pid FROM pg_stat_activity WHERE datname = current_database()
		AND $1::int = ANY(pg_blocking_pids(pid))`, pid).Scan(&firePID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var revokeErr error
	go func() {
		defer close(done)
		_, revokeErr = owner.Exec(ctx, revoke, ownerUser)
	}()
	waited := blockedOrDone(t, owner, firePID, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if !waited || revokeErr != nil {
		t.Fatalf("revocation waited for fire = %t, %v, want true, nil", waited, revokeErr)
	}
	fire.opened(t, first)
	if got := fireState(t, owner, in.AutomationID, in.Dedup); got != "opened/" {
		t.Fatalf("fire = %q, want opened/", got)
	}
	if path == "replay" && webhookCounts(t, owner, in.AutomationID) != before {
		t.Fatal("replay wrote new rows")
	}
	before = webhookCounts(t, owner, in.AutomationID)
	startFire(t, store, ownerAccess, in).refused(t, owner, in.AutomationID, before)
}

func TestWebhookFireNeedsTheFiveNames(t *testing.T) {
	for _, missing := range append([]string{"viewer", "disabled"}, liveNames...) {
		t.Run(missing, func(t *testing.T) {
			owner, store, in := webhookFire(t)
			startFire(t, store, ownerAccess, in).opened(t, "")
			switch missing {
			case "viewer":
				setOwnerRole(t, owner, "viewer")
			case "disabled":
				setOwnerDisabled(t, owner, true)
			default:
				var names []string
				for _, name := range liveNames {
					if name != missing {
						names = append(names, name)
					}
				}
				setWebhookRole(t, owner, names)
			}
			before := webhookCounts(t, owner, in.AutomationID)
			for _, key := range []string{"first", "new"} {
				in.Dedup = key
				startFire(t, store, ownerAccess, in).refused(t, owner, in.AutomationID, before)
			}
		})
	}
}

func TestWebhookFireKeepsAccessAcrossARoleSwitch(t *testing.T) {
	owner, store, in := webhookFire(t)
	tx := holdWebhookRow(t, owner, `
		UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = 'admin')
		WHERE id = $1::uuid`, ownerUser)
	fire := startFire(t, store, ownerAccess, in)
	if !blockedOrDone(t, owner, automationPID(t, tx), fire.done) {
		t.Fatal("fire returned before the role switch committed")
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	fire.opened(t, "")
}

func TestManualFireTakesNoIdentityLock(t *testing.T) {
	for _, path := range []string{"manual", "generic", "scheduled", "webhook"} {
		t.Run(path, func(t *testing.T) {
			owner, store, _, id := schedulerAutomation(t, "0 9 * * *")
			in := app.FireInput{AutomationID: id, AgentID: schemaAgent, Dedup: path}
			switch path {
			case "manual":
				in.Manual, in.NoTripOnSlot = true, true
			case "scheduled":
				in.Runner = true
				setScheduledPending(t, owner, id, path, nil)
			case "webhook":
				in.Webhook = true
			}
			ctx := t.Context()
			tx := holdWebhookRow(t, owner, lockPerson, ownerUser)
			if _, err := tx.Exec(ctx, lockRole, ownerUser); err != nil {
				t.Fatal(err)
			}
			fire := startFire(t, store, ownerAccess, in)
			waited := blockedOrDone(t, owner, automationPID(t, tx), fire.done)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if waited != in.Webhook {
				t.Errorf("waited for identity = %t, want %t", waited, in.Webhook)
			}
			first := fire.opened(t, "")
			if in.Manual {
				setOwnerDisabled(t, owner, true)
				startFire(t, store, ownerAccess, in).opened(t, first)
			}
		})
	}
}

func TestWebhookFireUsesCanonicalOwnerLock(t *testing.T) {
	owner, store, in := webhookFire(t)
	tx, pid := holdAdmissionLock(t, owner, ownerUser)
	access := ownerAccess
	access.UserID = strings.ToUpper(ownerUser)
	fire := startFire(t, store, access, in)
	if !blockedOrDone(t, owner, pid, fire.done) {
		t.Fatal("uppercase owner did not wait for canonical admission")
	}
	// The run trigger takes the same key. A wait there would be too late.
	for query, id := range map[string]string{lockPerson: ownerUser, lockRole: ownerUser, lockAuto: in.AutomationID} {
		if _, err := owner.Exec(t.Context(), query+" NOWAIT", id); err != nil {
			t.Errorf("%s locked before canonical admission: %v", query, err)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	fire.opened(t, "")
}

func TestWebhookRunnerAccessRefusalMapsToErrAccess(t *testing.T) {
	owner, store, in := webhookFire(t)
	in.Runner = true
	before := webhookCounts(t, owner, in.AutomationID)
	startFire(t, store, ownerAccess, in).refused(t, owner, in.AutomationID, before)
}
