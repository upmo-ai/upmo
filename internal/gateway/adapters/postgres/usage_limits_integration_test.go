//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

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

const wsBandManager = "019a0000-0000-7000-8000-000000000535"

// UPM-316 5.a: the workspace band counts spent plus held, is exact at 80%,
// reached at the limit or at a refusal at the limit, and none without a
// limit. A caller without usage:view gets the band and never the figures.
func TestUsageLimitsWorkspaceBandAccessAndThresholds(t *testing.T) {
	ctx := context.Background()
	limits, exec := newWorkspaceSpendLimits(t)
	period := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	ptr := func(v int64) *int64 { return &v }
	cases := []struct {
		name               string
		workspace, ceiling *int64
		spent, held        int64
		refused            *int64
		wantBand           string
	}{
		{name: "79.99999% is none", workspace: ptr(10_000_000), spent: 7_999_999},
		{name: "exact 80% with held", workspace: ptr(10_000_000), spent: 7_000_000, held: 1_000_000, wantBand: "80%"},
		{name: "100% with held", workspace: ptr(10_000_000), spent: 9_500_000, held: 500_000, wantBand: "reached"},
		{name: "refused at the limit", workspace: ptr(10_000_000), spent: 100, refused: ptr(10_000_000), wantBand: "reached"},
		{name: "refused at an older limit", workspace: ptr(10_000_000), spent: 100, refused: ptr(5_000_000), wantBand: "none"},
		{name: "no workspace limit", spent: 9_000_000_000, held: 1},
		{name: "ceiling under workspace", workspace: ptr(20_000_000), ceiling: ptr(10_000_000), spent: 8_000_000, wantBand: "80%"},
		{name: "80% rounds up", workspace: ptr(10_000_003), spent: 8_000_002, wantBand: "none"},
		{name: "80% rounds up, at it", workspace: ptr(10_000_003), spent: 8_000_003, wantBand: "80%"},
		{name: "spent plus held past int64", workspace: ptr(9_000_000_000_000_000_000), spent: 5_000_000_000_000_000_000, held: 5_000_000_000_000_000_000, wantBand: "reached"},
		{name: "zero limit", workspace: ptr(0), wantBand: "reached"},
	}
	for _, tc := range cases {
		if tc.wantBand == "" {
			tc.wantBand = "none"
		}
		exec(`DELETE FROM gateway.usage_limits`)
		exec(`DELETE FROM gateway.usage_spend`)
		if tc.workspace != nil {
			exec(`INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('workspace', NULL, $1)`, *tc.workspace)
		}
		if tc.ceiling != nil {
			exec(`INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('ceiling', NULL, $1)`, *tc.ceiling)
		}
		exec(`
			INSERT INTO gateway.usage_spend (kind, subject_id, period_start, spent_micro_usd, held_micro_usd, refused_limit_micro_usd) VALUES
			  ('workspace', NULL, '2026-11-01', $1, $2, $3),
			  ('workspace', NULL, '2026-10-01', 10000000, 10000000, 10000000)`,
			tc.spent, tc.held, tc.refused)

		member, err := limits.GetUsageLimits(ctx, app.Caller{User: wsSpendMember}, period, false)
		if err != nil {
			t.Fatalf("%s: member: %v", tc.name, err)
		}
		keys := ownJSONKeys(t, member)
		if keys["workspace_band"] != tc.wantBand {
			t.Fatalf("%s: member own.workspace_band = %v, want %q", tc.name, keys["workspace_band"], tc.wantBand)
		}
		for _, key := range []string{"workspace_spent_micro_usd", "workspace_held_micro_usd"} {
			if _, ok := keys[key]; ok {
				t.Fatalf("%s: member own JSON has %s: %v", tc.name, key, keys)
			}
		}
		if member.Rows != nil {
			t.Fatalf("%s: member rows = %v, want nil", tc.name, *member.Rows)
		}

		manager, err := limits.GetUsageLimits(ctx, app.Caller{User: wsBandManager, Allow: "usage:view"}, period, true)
		if err != nil {
			t.Fatalf("%s: manager: %v", tc.name, err)
		}
		keys = ownJSONKeys(t, manager)
		if keys["workspace_band"] != tc.wantBand {
			t.Fatalf("%s: manager own.workspace_band = %v, want %q", tc.name, keys["workspace_band"], tc.wantBand)
		}
		if manager.Own.WorkspaceSpentMicroUSD == nil || *manager.Own.WorkspaceSpentMicroUSD != tc.spent ||
			manager.Own.WorkspaceHeldMicroUSD == nil || *manager.Own.WorkspaceHeldMicroUSD != tc.held {
			t.Fatalf("%s: manager workspace spent/held = %v/%v, want %d/%d", tc.name, manager.Own.WorkspaceSpentMicroUSD, manager.Own.WorkspaceHeldMicroUSD, tc.spent, tc.held)
		}
		if manager.Rows == nil {
			t.Fatalf("%s: manager rows = nil, want rows", tc.name)
		}
	}

	// No workspace spend row this period yet: the band reads spent 0.
	exec(`DELETE FROM gateway.usage_spend WHERE period_start = '2026-11-01'`)
	exec(`DELETE FROM gateway.usage_limits`)
	exec(`INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('workspace', NULL, 10000000)`)
	member, err := limits.GetUsageLimits(ctx, app.Caller{User: wsSpendMember}, period, false)
	if err != nil {
		t.Fatal(err)
	}
	if member.Own.WorkspaceBand != "none" {
		t.Fatalf("no spend row: member band = %q, want none", member.Own.WorkspaceBand)
	}
}

// UPM-316 5.b: the band refuses a caller with no user, only upmo_app may run
// it, and goose Down drops it.
func TestWorkspaceSpendBandRequiresUserAndDropsInDown(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if _, err := owner.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+gateway.Schema); err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*owner.Config().ConnConfig)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, gateway.Migrations(), goose.WithTableName(gateway.Schema+".goose_db_version"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up: %v", err)
	}
	appPool := pgtest.App(t, owner)

	call := func(user, period string) error {
		t.Helper()
		tx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', 'usage:view', true)`, user); err != nil {
			t.Fatal(err)
		}
		var band string
		return tx.QueryRow(ctx, `SELECT gateway.workspace_spend_band($1::date)`, period).Scan(&band)
	}
	wantRefused := func(label string, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("%s: err = %v, want SQLSTATE 42501", label, err)
		}
	}
	wantRefused("no upmo.user_id", call("", "2026-11-01"))
	var nullPeriod *string
	tx, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, wsSpendMember); err != nil {
		t.Fatal(err)
	}
	var band string
	wantRefused("null period", tx.QueryRow(ctx, `SELECT gateway.workspace_spend_band($1::date)`, nullPeriod).Scan(&band))
	_ = tx.Rollback(ctx)
	if err := call(wsSpendMember, "2026-11-01"); err != nil {
		t.Fatalf("member call: %v", err)
	}

	var definer, publicExec, gatewayExec, appExec bool
	if err := owner.QueryRow(ctx, `
		SELECT p.prosecdef,
		       has_function_privilege('public', p.oid, 'EXECUTE'),
		       has_function_privilege('upmo_gateway', p.oid, 'EXECUTE'),
		       has_function_privilege('upmo_app', p.oid, 'EXECUTE')
		FROM pg_proc AS p
		JOIN pg_namespace AS n ON n.oid = p.pronamespace
		WHERE n.nspname = 'gateway' AND p.proname = 'workspace_spend_band'`).Scan(&definer, &publicExec, &gatewayExec, &appExec); err != nil {
		t.Fatal(err)
	}
	if !definer || publicExec || gatewayExec || !appExec {
		t.Fatalf("definer=%t public=%t upmo_gateway=%t upmo_app=%t, want true/false/false/true", definer, publicExec, gatewayExec, appExec)
	}

	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatalf("down to 0: %v", err)
	}
	var left int
	if err := owner.QueryRow(ctx, `
		SELECT count(*) FROM pg_proc AS p
		JOIN pg_namespace AS n ON n.oid = p.pronamespace
		WHERE n.nspname = 'gateway' AND p.proname = 'workspace_spend_band'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("gateway.workspace_spend_band functions after down = %d, want 0", left)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up after down: %v", err)
	}
}

// statementLog records every statement a pool sends, with its arguments.
type statementLog struct {
	mu    sync.Mutex
	stmts []loggedStatement
}

type loggedStatement struct {
	sql  string
	args []any
}

func (l *statementLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	l.mu.Lock()
	l.stmts = append(l.stmts, loggedStatement{sql: data.SQL, args: data.Args})
	l.mu.Unlock()
	return ctx
}

func (l *statementLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (l *statementLog) take() []loggedStatement {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.stmts
	l.stmts = nil
	return out
}

// planRelations returns every relation an EXPLAIN (FORMAT JSON) plan reads.
func planRelations(node any, out map[string]bool) {
	switch v := node.(type) {
	case map[string]any:
		if name, ok := v["Relation Name"].(string); ok {
			out[name] = true
		}
		for _, child := range v {
			planRelations(child, out)
		}
	case []any:
		for _, child := range v {
			planRelations(child, out)
		}
	}
}

// UPM-316 6.a (limits side): every statement GET /api/usage/limits sends,
// the band included, plans and runs without reading gateway.ledger.
func TestUsageLimitsAndChatReadNeverScanLedger(t *testing.T) {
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
	exec(`INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('workspace', NULL, 10000000), ('person', $1::uuid, 5000000)`, wsSpendMember)
	exec(`
		INSERT INTO gateway.usage_spend (kind, subject_id, period_start, spent_micro_usd, held_micro_usd) VALUES
		  ('workspace', NULL, '2026-11-01', 8000000, 0),
		  ('person', $1::uuid, '2026-11-01', 4000000, 0)`, wsSpendMember)
	exec(`
		INSERT INTO gateway.ledger (route, link_position, model, plan_kind, failure_class, user_id, cost_micro_usd, source, price_source)
		SELECT 'r', 1, 'm', 'metered', '', u::uuid, 25, 'chat', 'models_dev'
		FROM unnest(ARRAY[$1, $2]::text[]) AS u, generate_series(1, 50)`, wsSpendMember, wsBandManager)
	exec(`ANALYZE gateway.ledger`)

	appPool := pgtest.App(t, owner)
	log := &statementLog{}
	cfg := appPool.Config()
	cfg.ConnConfig.Tracer = log
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	limits := postgres.UsageLimits{Pool: traced}
	period := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	// Pending backend stats can hold earlier transactions on the same
	// connection, so the check compares the counter within one transaction.
	ledgerReads := func(tx pgx.Tx) int64 {
		t.Helper()
		var n int64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(sum(seq_scan + COALESCE(idx_scan, 0)), 0)::bigint
			FROM pg_stat_xact_user_tables
			WHERE schemaname = 'gateway' AND relname = 'ledger'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	control, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Rollback(ctx) }()
	if _, err := control.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, wsSpendMember); err != nil {
		t.Fatal(err)
	}
	before := ledgerReads(control)
	var seen int
	if err := control.QueryRow(ctx, `SELECT count(*) FROM gateway.ledger`).Scan(&seen); err != nil || seen != 50 {
		t.Fatalf("control ledger count = %d, %v, want 50", seen, err)
	}
	if ledgerReads(control) == before {
		t.Fatal("control: pg_stat_xact_user_tables shows no ledger read after reading it")
	}
	_ = control.Rollback(ctx)

	for _, who := range []struct {
		caller     app.Caller
		includeAll bool
	}{
		{app.Caller{User: wsSpendMember}, false},
		{app.Caller{User: wsBandManager, Allow: "usage:view"}, true},
	} {
		log.take()
		view, err := limits.GetUsageLimits(ctx, who.caller, period, who.includeAll)
		if err != nil {
			t.Fatal(err)
		}
		if view.Own.WorkspaceBand != "80%" {
			t.Fatalf("%s band = %q, want 80%%", who.caller.User, view.Own.WorkspaceBand)
		}
		stmts := log.take()
		sawBand := false
		tx, err := appPool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, who.caller.User, who.caller.Allow); err != nil {
			t.Fatal(err)
		}
		before := ledgerReads(tx)
		for _, st := range stmts {
			if strings.Contains(st.sql, "set_config(") || !strings.Contains(strings.ToUpper(st.sql), "SELECT") {
				continue
			}
			if strings.Contains(st.sql, "gateway.workspace_spend_band(") {
				sawBand = true
			}
			var raw []byte
			if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+st.sql, st.args...).Scan(&raw); err != nil {
				t.Fatalf("explain %q: %v", st.sql, err)
			}
			var plan any
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			rels := map[string]bool{}
			planRelations(plan, rels)
			if rels["ledger"] {
				t.Fatalf("%s: plan of %q reads gateway.ledger:\n%s", who.caller.User, st.sql, raw)
			}
			rows, err := tx.Query(ctx, st.sql, st.args...)
			if err != nil {
				t.Fatalf("run %q: %v", st.sql, err)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatalf("run %q: %v", st.sql, err)
			}
		}
		if n := ledgerReads(tx) - before; n != 0 {
			t.Fatalf("%s: GET /api/usage/limits statements read gateway.ledger %d times", who.caller.User, n)
		}
		_ = tx.Rollback(ctx)
		if !sawBand {
			t.Fatalf("%s: GetUsageLimits sent no gateway.workspace_spend_band call; statements: %v", who.caller.User, stmts)
		}
	}
}
