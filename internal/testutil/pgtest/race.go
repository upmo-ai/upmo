package pgtest

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// BlockedBy reports whether a backend in this database waits on a lock that
// pid holds.
func BlockedBy(ctx context.Context, pool *pgxpool.Pool, pid int32) (bool, error) {
	var blocked bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
	return blocked, err
}

// lockOrders are the two orders of a race between a finishing child and its
// parent: the child locks its row first, or End locks the parent first.
var lockOrders = []string{"child-first", "end-first"}

// BothOrders runs a race in each lock order as a subtest, child-first then
// end-first. Each callback starts both sides, waits until they overlap, and
// returns only after both finish. It fatals unless orders holds exactly those
// two keys, each with a callback.
func BothOrders(t *testing.T, orders map[string]func(*testing.T)) {
	t.Helper()
	if err := checkBothOrders(orders, func(name string, fn func(*testing.T)) { t.Run(name, fn) }); err != nil {
		t.Fatal(err)
	}
}

// checkBothOrders checks orders and then passes each one to run, in lock order.
func checkBothOrders(orders map[string]func(*testing.T), run func(string, func(*testing.T))) error {
	if len(orders) != len(lockOrders) {
		return fmt.Errorf("pgtest: %d race orders, want exactly %q", len(orders), lockOrders)
	}
	for _, name := range lockOrders {
		if orders[name] == nil {
			return fmt.Errorf("pgtest: race order %q has no callback", name)
		}
	}
	for _, name := range lockOrders {
		run(name, orders[name])
	}
	return nil
}
