//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	wsSpendViewer = "019a0000-0000-7000-8000-000000000533"
	wsSpendMember = "019a0000-0000-7000-8000-000000000534"
)

func newWorkspaceSpendLimits(t *testing.T) (postgres.UsageLimits, func(query string, args ...any)) {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := owner.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	return postgres.UsageLimits{Pool: pgtest.App(t, owner)}, exec
}

func ownJSONKeys(t *testing.T, view app.UsageLimitsView) map[string]any {
	t.Helper()
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Own map[string]any `json:"own"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	return raw.Own
}

func TestFeature_UPM533_UsageLimitsWorkspaceSpendOnlyForUsageView(t *testing.T) {
	ctx := context.Background()
	limits, exec := newWorkspaceSpendLimits(t)
	period := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	// One $100 workspace cap. The member spent $90 and holds $2; the viewer spent $5.
	exec(`INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('workspace', NULL, 100000000)`)
	exec(`
		INSERT INTO gateway.usage_spend (kind, subject_id, period_start, spent_micro_usd, held_micro_usd) VALUES
		  ('workspace', NULL, '2026-11-01', 95000000, 2000000),
		  ('person', $1::uuid, '2026-11-01', 5000000, 0),
		  ('person', $2::uuid, '2026-11-01', 90000000, 2000000),
		  ('workspace', NULL, '2026-10-01', 77000000, 1000000)`,
		wsSpendViewer, wsSpendMember)

	viewer, err := limits.GetUsageLimits(ctx, app.Caller{User: wsSpendViewer, Allow: "usage:view"}, period, true)
	if err != nil {
		t.Fatal(err)
	}
	if viewer.Own.WorkspaceSpentMicroUSD == nil || *viewer.Own.WorkspaceSpentMicroUSD != 95000000 ||
		viewer.Own.WorkspaceHeldMicroUSD == nil || *viewer.Own.WorkspaceHeldMicroUSD != 2000000 {
		t.Fatalf("viewer workspace spent/held = %v/%v, want 95000000/2000000", viewer.Own.WorkspaceSpentMicroUSD, viewer.Own.WorkspaceHeldMicroUSD)
	}
	if viewer.Own.SpentMicroUSD != 5000000 || viewer.Own.HeldMicroUSD != 0 {
		t.Fatalf("viewer own spent/held = %d/%d, want 5000000/0", viewer.Own.SpentMicroUSD, viewer.Own.HeldMicroUSD)
	}
	keys := ownJSONKeys(t, viewer)
	if keys["workspace_spent_micro_usd"] != float64(95000000) || keys["workspace_held_micro_usd"] != float64(2000000) {
		t.Fatalf("viewer own JSON = %v, want workspace_spent_micro_usd 95000000 and workspace_held_micro_usd 2000000", keys)
	}
	if viewer.Rows == nil || len(*viewer.Rows) != 3 {
		t.Fatalf("viewer rows = %v, want 3 rows", viewer.Rows)
	}
	rows := *viewer.Rows
	if rows[0].Kind != "workspace" || rows[0].SubjectID != "" || rows[0].AmountMicroUSD == nil || *rows[0].AmountMicroUSD != 100000000 ||
		rows[0].SpentMicroUSD != 95000000 || rows[0].HeldMicroUSD != 2000000 {
		t.Fatalf("viewer rows[0] = %+v, want workspace limit 100000000 and spent/held 95000000/2000000", rows[0])
	}
	if rows[1].Kind != "person" || rows[1].SubjectID != wsSpendViewer || rows[1].AmountMicroUSD != nil ||
		rows[1].SpentMicroUSD != 5000000 || rows[1].HeldMicroUSD != 0 {
		t.Fatalf("viewer rows[1] = %+v, want person %s spent/held 5000000/0", rows[1], wsSpendViewer)
	}
	if rows[2].Kind != "person" || rows[2].SubjectID != wsSpendMember || rows[2].AmountMicroUSD != nil ||
		rows[2].SpentMicroUSD != 90000000 || rows[2].HeldMicroUSD != 2000000 {
		t.Fatalf("viewer rows[2] = %+v, want person %s spent/held 90000000/2000000", rows[2], wsSpendMember)
	}

	member, err := limits.GetUsageLimits(ctx, app.Caller{User: wsSpendMember}, period, false)
	if err != nil {
		t.Fatal(err)
	}
	if member.Own.WorkspaceSpentMicroUSD != nil || member.Own.WorkspaceHeldMicroUSD != nil {
		t.Fatalf("member workspace spent/held = %v/%v, want nil/nil", member.Own.WorkspaceSpentMicroUSD, member.Own.WorkspaceHeldMicroUSD)
	}
	if member.Rows != nil {
		t.Fatalf("member rows = %v, want nil", member.Rows)
	}
	if member.Own.WorkspaceLimitMicroUSD == nil || *member.Own.WorkspaceLimitMicroUSD != 100000000 ||
		member.Own.SpentMicroUSD != 90000000 || member.Own.HeldMicroUSD != 2000000 {
		t.Fatalf("member own = %+v, want workspace limit 100000000 and own spent/held 90000000/2000000", member.Own)
	}
	keys = ownJSONKeys(t, member)
	for _, key := range []string{"workspace_spent_micro_usd", "workspace_held_micro_usd"} {
		if _, ok := keys[key]; ok {
			t.Fatalf("member own JSON has %s: %v", key, keys)
		}
	}
}

func TestFeature_UPM533_UsageLimitsWorkspaceSpendZeroWithoutRow(t *testing.T) {
	ctx := context.Background()
	limits, exec := newWorkspaceSpendLimits(t)
	exec(`INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('workspace', NULL, 100000000)`)
	// Only last month has a workspace spend row.
	exec(`
		INSERT INTO gateway.usage_spend (kind, subject_id, period_start, spent_micro_usd, held_micro_usd)
		VALUES ('workspace', NULL, '2026-10-01', 77000000, 1000000)`)

	viewer, err := limits.GetUsageLimits(ctx, app.Caller{User: wsSpendViewer, Allow: "usage:view"}, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), true)
	if err != nil {
		t.Fatal(err)
	}
	if viewer.Own.WorkspaceSpentMicroUSD == nil || *viewer.Own.WorkspaceSpentMicroUSD != 0 ||
		viewer.Own.WorkspaceHeldMicroUSD == nil || *viewer.Own.WorkspaceHeldMicroUSD != 0 {
		t.Fatalf("viewer workspace spent/held = %v/%v, want 0/0", viewer.Own.WorkspaceSpentMicroUSD, viewer.Own.WorkspaceHeldMicroUSD)
	}
	keys := ownJSONKeys(t, viewer)
	if keys["workspace_spent_micro_usd"] != float64(0) || keys["workspace_held_micro_usd"] != float64(0) {
		t.Fatalf("viewer own JSON = %v, want workspace_spent_micro_usd 0 and workspace_held_micro_usd 0", keys)
	}
}
