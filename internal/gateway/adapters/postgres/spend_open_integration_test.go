//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	spendUser  = "018f3b2c-7a10-7c4a-8e11-777777777771"
	spendOther = "018f3b2c-7a10-7c4a-8e11-777777777772"
)

// spendOpen calls gateway.spend_open(user) on pool with upmo.user_id set to caller.
func spendOpen(ctx context.Context, pool *pgxpool.Pool, caller, user string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var open bool
	err = tx.QueryRow(ctx, `SELECT set_config('upmo.user_id', $1, true) IS NOT NULL AND gateway.spend_open($2::uuid)`, caller, user).Scan(&open)
	return open, err
}

func TestSpendOpen(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	runner := pgtest.Runner(t, owner)
	store := postgres.Store{Pool: owner}
	var period time.Time
	if err := owner.QueryRow(ctx, `SELECT date_trunc('month', now() AT TIME ZONE identity.workspace_time_zone())::date`).Scan(&period); err != nil {
		t.Fatal(err)
	}

	type limit struct {
		kind, subject string
		amount        int64
	}
	type spend struct {
		kind, subject string
		lastMonth     bool
		spent         int64
		refused       any
	}
	for _, tc := range []struct {
		name     string
		limits   []limit
		spends   []spend
		estimate int64
		open     bool
	}{
		{name: "no limits", estimate: 1, open: true},
		{name: "workspace under its limit", limits: []limit{{kind: "workspace", amount: 1000}}, spends: []spend{{kind: "workspace", spent: 400}}, estimate: 1, open: true},
		{name: "workspace spent reaches its limit", limits: []limit{{kind: "workspace", amount: 1000}}, spends: []spend{{kind: "workspace", spent: 1000}}, estimate: 1},
		{name: "workspace refused at this limit", limits: []limit{{kind: "workspace", amount: 1000}}, estimate: 2000},
		{name: "workspace raised after a refusal", limits: []limit{{kind: "workspace", amount: 3000}}, spends: []spend{{kind: "workspace", refused: int64(1000)}}, estimate: 2000, open: true},
		{name: "workspace removed after a refusal", spends: []spend{{kind: "workspace", spent: 1000, refused: int64(1000)}}, estimate: 1, open: true},
		{name: "both limits, person refused", limits: []limit{{kind: "workspace", amount: 10000}, {kind: "person", subject: spendUser, amount: 500}}, estimate: 1000},
		{name: "both limits, workspace refused", limits: []limit{{kind: "workspace", amount: 500}, {kind: "person", subject: spendUser, amount: 10000}}, estimate: 1000},
		{name: "both limits open", limits: []limit{{kind: "workspace", amount: 10000}, {kind: "person", subject: spendUser, amount: 10000}}, spends: []spend{{kind: "workspace", spent: 9000}, {kind: "person", subject: spendUser, spent: 9000}}, estimate: 1, open: true},
		{name: "ceiling binds without a workspace limit", limits: []limit{{kind: "ceiling", amount: 1000}}, spends: []spend{{kind: "workspace", spent: 1000}}, estimate: 1},
		{name: "lower workspace limit binds under the ceiling", limits: []limit{{kind: "ceiling", amount: 5000}, {kind: "workspace", amount: 1000}}, spends: []spend{{kind: "workspace", spent: 1000}}, estimate: 1},
		{name: "person default binds", limits: []limit{{kind: "person_default", amount: 1000}}, spends: []spend{{kind: "person", subject: spendUser, spent: 1000}}, estimate: 1},
		{name: "person override lifts the default", limits: []limit{{kind: "person_default", amount: 1000}, {kind: "person", subject: spendUser, amount: 3000}}, spends: []spend{{kind: "person", subject: spendUser, spent: 1000, refused: int64(1000)}}, estimate: 1, open: true},
		{name: "another person's refusal does not count", limits: []limit{{kind: "person_default", amount: 1000}}, spends: []spend{{kind: "person", subject: spendOther, spent: 1000, refused: int64(1000)}}, estimate: 1, open: true},
		{name: "new month with no spend row yet", limits: []limit{{kind: "workspace", amount: 1000}}, spends: []spend{{kind: "workspace", lastMonth: true, spent: 1000, refused: int64(1000)}}, estimate: 1, open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stmt := range []string{`DELETE FROM gateway.usage_holds`, `DELETE FROM gateway.usage_spend`, `DELETE FROM gateway.usage_limits`} {
				if _, err := owner.Exec(ctx, stmt); err != nil {
					t.Fatal(err)
				}
			}
			for _, l := range tc.limits {
				if _, err := owner.Exec(ctx, `INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ($1, NULLIF($2, '')::uuid, $3)`, l.kind, l.subject, l.amount); err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range tc.spends {
				at := period
				if s.lastMonth {
					at = period.AddDate(0, -1, 0)
				}
				if _, err := owner.Exec(ctx, `
					INSERT INTO gateway.usage_spend (kind, subject_id, period_start, spent_micro_usd, refused_limit_micro_usd)
					VALUES ($1, NULLIF($2, '')::uuid, $3::date, $4, $5)`, s.kind, s.subject, at, s.spent, s.refused); err != nil {
					t.Fatal(err)
				}
			}

			// The gateway's refusal rule runs first on the same rows and records any refusal.
			res, err := store.Reserve(ctx, app.ReserveRequest{UserID: spendUser, Source: domain.SourceTask, Estimate: tc.estimate, PeriodStart: period})
			var reached domain.LimitReached
			refused := errors.As(err, &reached)
			if err != nil && !refused {
				t.Fatalf("Reserve = %v", err)
			}
			if !refused {
				if err := store.Release(ctx, res); err != nil {
					t.Fatal(err)
				}
			}
			open, err := spendOpen(ctx, runner, spendUser, spendUser)
			if err != nil {
				t.Fatalf("spend_open = %v", err)
			}
			if open != tc.open || refused == open {
				t.Fatalf("spend_open = %t, Reserve refused = %t, want open %t and the two to agree", open, refused, tc.open)
			}
		})
	}

	t.Run("refused to anyone but the caller and the runner", func(t *testing.T) {
		for _, c := range []struct {
			name         string
			pool         *pgxpool.Pool
			caller, user string
		}{
			{"another user", runner, spendUser, spendOther},
			{"no caller", runner, "", spendUser},
			{"upmo_app", pgtest.AppLogin(t, owner), spendUser, spendUser},
		} {
			_, err := spendOpen(ctx, c.pool, c.caller, c.user)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Errorf("%s: spend_open = %v, want 42501", c.name, err)
			}
		}
	})
}
