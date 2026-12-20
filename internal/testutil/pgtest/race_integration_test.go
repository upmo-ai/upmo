//go:build integration

package pgtest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBothOrdersRunsEachLockOrder(t *testing.T) {
	pool := New(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE TABLE race_rows (id int PRIMARY KEY, n int)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO race_rows (id, n) VALUES (1, 0), (2, 0)`); err != nil {
		t.Fatal(err)
	}

	var ran []string
	race := func(name string, n int, leftFirst bool, want string) func(*testing.T) {
		return func(t *testing.T) {
			ran = append(ran, name)
			if retries := raceRows(t, pool, n, leftFirst); retries != 1 {
				t.Errorf("40P01 retries = %d, want 1", retries)
			}
			if got := raceRowsText(t, pool); got != want {
				t.Errorf("rows = %q, want %q", got, want)
			}
		}
	}
	BothOrders(t, map[string]func(*testing.T){
		"child-first": race("child-first", 1, true, "1:1,2:1"),
		"end-first":   race("end-first", 2, false, "1:2,2:2"),
	})
	if want := []string{"child-first", "end-first"}; !reflect.DeepEqual(ran, want) {
		t.Errorf("orders ran = %q, want %q", ran, want)
	}
	if got := raceRowsText(t, pool); got != "1:2,2:2" {
		t.Errorf("rows after both orders = %q, want 1:2,2:2", got)
	}

	noop := func(*testing.T) {}
	for name, orders := range map[string]map[string]func(*testing.T){
		"missing end-first": {"child-first": noop},
		"extra key":         {"child-first": noop, "end-first": noop, "cancel-first": noop},
		"nil callback":      {"child-first": noop, "end-first": nil},
	} {
		called := false
		err := checkBothOrders(orders, func(string, func(*testing.T)) { called = true })
		if err == nil || called {
			t.Errorf("%s: checkBothOrders err = %v, ran an order = %v, want an error and no order run", name, err, called)
		}
	}
}

type raceSide struct {
	retries int
	err     error
}

// raceRows races a left transaction that sets n on row 1 then row 2 against a
// right one that sets n on row 2 then row 1. The side that locks first also
// waits first, and the other side closes the deadlock only after it does. It
// returns how many 40P01 errors the two sides retried.
func raceRows(t *testing.T, pool *pgxpool.Pool, n int, leftFirst bool) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type order struct {
		a, b int
		next chan struct{}
	}
	sides := [2]order{{1, 2, make(chan struct{})}, {2, 1, make(chan struct{})}}
	if !leftFirst {
		sides[0], sides[1] = sides[1], sides[0]
	}
	var pids [2]int32
	var dones [2]chan raceSide
	for i, s := range sides {
		locked := make(chan int32, 1)
		dones[i] = make(chan raceSide, 1)
		go func() {
			retries, err := lockPair(ctx, pool, s.a, s.b, n, locked, s.next)
			dones[i] <- raceSide{retries, err}
		}()
		select {
		case pids[i] = <-locked:
		case r := <-dones[i]:
			t.Fatalf("side on row %d finished before it held the row: %v", s.a, r.err)
		}
	}
	close(sides[0].next)
	waitBlockedBy(ctx, t, pool, pids[1])
	close(sides[1].next)
	retries := 0
	for i, done := range dones {
		r := <-done
		if r.err != nil {
			t.Fatalf("side on row %d: %v", sides[i].a, r.err)
		}
		retries += r.retries
	}
	return retries
}

// lockPair sets n on row a and then row b in one transaction, retrying 40P01
// up to 3 attempts. On the first attempt it sends its pid once it holds a and
// waits for next before it touches b.
func lockPair(ctx context.Context, pool *pgxpool.Pool, a, b, n int, locked chan<- int32, next <-chan struct{}) (int, error) {
	retries := 0
	var err error
	for attempt := range 3 {
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE race_rows SET n = $2 WHERE id = $1`, a, n); err != nil {
				return err
			}
			if attempt == 0 {
				var pid int32
				if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					return err
				}
				locked <- pid
				select {
				case <-next:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			_, err := tx.Exec(ctx, `UPDATE race_rows SET n = $2 WHERE id = $1`, b, n)
			return err
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
			return retries, err
		}
		retries++
	}
	return retries, err
}

// waitBlockedBy polls until a backend in this database waits on a lock that
// pid holds.
func waitBlockedBy(ctx context.Context, t *testing.T, pool *pgxpool.Pool, pid int32) {
	t.Helper()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatalf("wait for a backend blocked by pid %d: %v", pid, err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func raceRowsText(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var got string
	if err := pool.QueryRow(context.Background(),
		`SELECT string_agg(id || ':' || n, ',' ORDER BY id) FROM race_rows`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}
