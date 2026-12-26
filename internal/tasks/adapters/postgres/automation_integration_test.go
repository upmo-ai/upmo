//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestFireOpensOneTaskPerKey(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `
		CREATE TABLE tasks.budget_touch_upm402 (task_id uuid NOT NULL);
		CREATE FUNCTION tasks.note_budget_upm402()
		RETURNS trigger
		LANGUAGE plpgsql
		SECURITY DEFINER
		SET search_path = pg_catalog
		AS $body$
		BEGIN
		  INSERT INTO tasks.budget_touch_upm402 (task_id) VALUES (NEW.id);
		  RETURN NEW;
		END;
		$body$;
		CREATE TRIGGER tasks_note_budget_upm402
		  BEFORE UPDATE OF budget ON tasks.tasks
		  FOR EACH ROW
		  EXECUTE FUNCTION tasks.note_budget_upm402()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `
			DROP TRIGGER IF EXISTS tasks_note_budget_upm402 ON tasks.tasks;
			DROP FUNCTION IF EXISTS tasks.note_budget_upm402();
			DROP TABLE IF EXISTS tasks.budget_touch_upm402`)
	})
	templateID := saveAutomationTemplate(t, store, "File the {{kind}}", 40)
	automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{TemplateID: templateID, Name: "Morning digest", Kind: domain.KindCron, Spec: " 0 9 * * 1 ", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}

	var kind, spec string
	if err := owner.QueryRow(ctx, `SELECT kind, spec FROM tasks.automations WHERE id = $1`, automationID).Scan(&kind, &spec); err != nil {
		t.Fatal(err)
	}
	if kind != domain.KindCron || spec != "0 9 * * 1" {
		t.Fatalf("trigger = %s %q", kind, spec)
	}
	if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}

	first, reused, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "monday", map[string]string{"kind": "{{no}}"}, "")
	if err != nil || reused {
		t.Fatalf("first = %s reused %v err %v", first, reused, err)
	}
	again, reused, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "monday", map[string]string{"kind": "other"}, "")
	if err != nil || !reused || again != first {
		t.Fatalf("again = %s reused %v err %v", again, reused, err)
	}

	var goal string
	var budget int64
	var automation string
	var children, runs int
	if err := owner.QueryRow(ctx, `
		SELECT goal, budget, automation_id::text,
		       (SELECT count(*) FROM tasks.tasks AS child WHERE child.parent_id = task.id),
		       (SELECT count(*) FROM tasks.runs WHERE task_id = task.id)
		FROM tasks.tasks AS task
		WHERE id = $1`, first).Scan(&goal, &budget, &automation, &children, &runs); err != nil {
		t.Fatal(err)
	}
	if goal != "File the { {no}}" || budget != 40 || automation != automationID || children != 0 || runs != 1 {
		t.Fatalf("task goal %q budget %d automation %s children %d runs %d", goal, budget, automation, children, runs)
	}
	var touches int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.budget_touch_upm402 WHERE task_id = $1::uuid`, first).Scan(&touches); err != nil {
		t.Fatal(err)
	}
	if touches != 0 {
		t.Fatalf("budget updates = %d, want 0", touches)
	}
	var opened int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1`, automationID).Scan(&opened); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Fatalf("opened = %d", opened)
	}
	if jobs := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, first); jobs != 1 {
		t.Fatalf("task_run jobs = %d, want 1", jobs)
	}

	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "later", map[string]string{"kind": "receipts"}, first); !errors.Is(err, domain.ErrSelf) {
		t.Fatalf("self error = %v", err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1`, automationID).Scan(&opened); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Fatalf("opened after self = %d", opened)
	}
	if _, _, err := app.Fire(ctx, store, gate, otherAccess, automationID, "else", map[string]string{"kind": "receipts"}, ""); !errors.Is(err, app.ErrGone) {
		t.Fatalf("other person error = %v", err)
	}
	failures, _, _ := automationState(t, owner, automationID)
	if failures != 0 {
		t.Fatalf("failures after self = %d", failures)
	}
}

func TestBreakerAndOwnerLeave(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	ctx := context.Background()
	templateID := saveAutomationTemplate(t, store, "File the {{kind}}", 40)
	automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{TemplateID: templateID, Name: "Receipt filed", Kind: domain.KindEvent, Spec: "receipts.filed", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "miss", nil, ""); !errors.Is(err, domain.ErrSlot) {
			t.Fatalf("miss %d error = %v", i, err)
		}
	}
	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "ok", map[string]string{"kind": "receipts"}, ""); err != nil {
		t.Fatal(err)
	}
	failures, mode, reason := automationState(t, owner, automationID)
	if failures != 0 || mode != domain.ModeOn || reason != "" {
		t.Fatalf("after success = %d %s %q", failures, mode, reason)
	}

	for i := 0; i < 2; i++ {
		if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "again", nil, ""); !errors.Is(err, domain.ErrSlot) {
			t.Fatalf("again %d error = %v", i, err)
		}
	}
	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "third", nil, ""); !errors.Is(err, domain.ErrSlot) {
		t.Fatalf("third error = %v", err)
	}
	failures, mode, reason = automationState(t, owner, automationID)
	if failures != domain.BreakerLimit || mode != domain.ModeOff || reason != domain.ReasonBreaker {
		t.Fatalf("breaker = %d %s %q", failures, mode, reason)
	}
	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "fourth", map[string]string{"kind": "receipts"}, ""); !errors.Is(err, domain.ErrMode) {
		t.Fatalf("off error = %v", err)
	}

	if err := app.OwnerLeft(ctx, store, ownerAccess, ownerUser); err != nil {
		t.Fatal(err)
	}
	_, mode, reason = automationState(t, owner, automationID)
	if mode != domain.ModeOff || reason != domain.ReasonOwnerLeft {
		t.Fatalf("left = %s %q", mode, reason)
	}
	if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); !errors.Is(err, domain.ErrMode) {
		t.Fatalf("turn on after leaving error = %v", err)
	}

	admin := app.Access{UserID: ownerUser, Allow: "members:manage,task:view,task:edit"}
	if err := app.Reassign(ctx, store, ownerAccess, automationID, otherUser); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("reassign without admin error = %v", err)
	}
	tx, err := store.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', 'task:view,task:edit,automation:view,automation:edit', true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	tag, err := tx.Exec(ctx, `UPDATE tasks.automations SET owner_user_id = $2::uuid WHERE id = $1::uuid`, automationID, otherUser)
	if err == nil {
		t.Fatalf("direct reassign rows = %d", tag.RowsAffected())
	}
	if !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("direct reassign error = %v", err)
	}

	if err := app.Reassign(ctx, store, admin, automationID, otherUser); err != nil {
		t.Fatal(err)
	}
	_, mode, reason = automationState(t, owner, automationID)
	var ownerID string
	if err := owner.QueryRow(ctx, `SELECT owner_user_id::text FROM tasks.automations WHERE id = $1`, automationID).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if ownerID != otherUser || mode != domain.ModeOff || reason != "" {
		t.Fatalf("reassigned owner %s mode %s reason %q", ownerID, mode, reason)
	}

	next := app.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit,automation:create,automation:view,automation:edit"}
	if err := app.SetMode(ctx, store, next, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	opened, _, err := app.Fire(ctx, store, gate, next, automationID, "handed", map[string]string{"kind": "receipts"}, "")
	if err != nil || opened == "" {
		t.Fatalf("handed fire = %s %v", opened, err)
	}
}

func saveAutomationTemplate(t *testing.T, store postgres.Store, goal string, budget int64) string {
	t.Helper()
	id, err := app.SaveTemplate(context.Background(), store, ownerAccess, "", domain.Template{
		Goal:    goal,
		AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa",
		Budget:  budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func automationState(t *testing.T, owner *pgxpool.Pool, id string) (int, string, string) {
	t.Helper()
	var failures int
	var mode, reason string
	if err := owner.QueryRow(context.Background(), `SELECT failures, mode, reason FROM tasks.automations WHERE id = $1`, id).Scan(&failures, &mode, &reason); err != nil {
		t.Fatal(err)
	}
	return failures, mode, reason
}
