//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// The owner without task:create. Row security refuses each insert below with
// SQLSTATE 42501; the store answers ErrAccess (403), never a wrapped 500 error,
// and the rolled-back transaction leaves no row. The automation_fires insert
// sits behind the task insert in Fire, so it cannot be refused on its own.
var narrowAccess = app.Access{UserID: ownerUser, Allow: "task:view,task:edit,automation:view,automation:edit"}

func TestTemplateSaveWithoutCreateIsRefused(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	template := domain.Template{Goal: "File the receipts", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", Budget: 40}

	if _, err := app.SaveTemplate(ctx, store, narrowAccess, "", template); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("save template error = %v, want %v", err, app.ErrAccess)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.templates WHERE owner_user_id = $1::uuid`, ownerUser); got != 0 {
		t.Fatalf("templates after refusal = %d, want 0", got)
	}

	if _, err := app.SaveTemplate(ctx, store, ownerAccess, "", template); err != nil {
		t.Fatalf("save template with create: %v", err)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.templates WHERE owner_user_id = $1::uuid`, ownerUser); got != 1 {
		t.Fatalf("templates with create = %d, want 1", got)
	}
}

func TestAutomationSaveWithoutCreateIsRefused(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner)}
	ctx := context.Background()
	templateID := saveAutomationTemplate(t, store, "File the {{kind}}", 40)

	if _, err := app.SaveAutomation(ctx, store, narrowAccess, domain.NewAutomation{TemplateID: templateID, Name: "Receipt filed", Kind: domain.KindEvent, Spec: "receipts.filed", TimeZone: "UTC"}); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("save automation error = %v, want %v", err, app.ErrAccess)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automations WHERE template_id = $1::uuid`, templateID); got != 0 {
		t.Fatalf("automations after refusal = %d, want 0", got)
	}

	if _, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{TemplateID: templateID, Name: "Receipt filed", Kind: domain.KindEvent, Spec: "receipts.filed", TimeZone: "UTC"}); err != nil {
		t.Fatalf("save automation with create: %v", err)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automations WHERE template_id = $1::uuid`, templateID); got != 1 {
		t.Fatalf("automations with create = %d, want 1", got)
	}
}

func TestFireWithoutCreateIsRefused(t *testing.T) {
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
	values := map[string]string{"kind": "receipts"}

	if _, _, err := app.Fire(ctx, store, gate, narrowAccess, automationID, "monday", values, ""); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("fire error = %v, want %v", err, app.ErrAccess)
	}
	tasks := countRows(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID)
	fires := countRows(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, automationID)
	if tasks != 0 || fires != 0 {
		t.Fatalf("after refusal tasks=%d fires=%d, want 0 0", tasks, fires)
	}

	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "monday", values, ""); err != nil {
		t.Fatalf("fire with create: %v", err)
	}
	tasks = countRows(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID)
	fires = countRows(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, automationID)
	if tasks != 1 || fires != 1 {
		t.Fatalf("with create tasks=%d fires=%d, want 1 1", tasks, fires)
	}
}

func TestSpawnWithoutCreateIsRefused(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	parent := openRoot(t, store, "File the receipts")

	if _, err := app.Spawn(ctx, store, narrowAccess, parent.ID, "File them", 1, "task:view"); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("spawn error = %v, want %v", err, app.ErrAccess)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, parent.ID); got != 0 {
		t.Fatalf("children after refusal = %d, want 0", got)
	}

	if _, err := app.Spawn(ctx, store, ownerAccess, parent.ID, "File them", 1, "task:view"); err != nil {
		t.Fatalf("spawn with create: %v", err)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.tasks WHERE parent_id = $1::uuid`, parent.ID); got != 1 {
		t.Fatalf("children with create = %d, want 1", got)
	}
}

func countRows(t *testing.T, owner *pgxpool.Pool, query, arg string) int {
	t.Helper()
	var n int
	if err := owner.QueryRow(context.Background(), query, arg).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
