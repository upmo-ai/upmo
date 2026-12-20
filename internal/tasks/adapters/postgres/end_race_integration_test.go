//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// raceFinishingChild seeds a Working parent with one open child, then runs
// call on the parent while a holder fails the child. The holder locks the
// child first and then, through release_escrow, the parent, so call is the
// deadlock victim on its first attempt. It returns the parent's
// status:paused:pause_reason and the child's status:cause.
func raceFinishingChild(t *testing.T, call func(ctx context.Context, store postgres.Store, parentID string) error) (string, string) {
	t.Helper()
	ctx := context.Background()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":1000}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 1 {
		t.Fatalf("children = %+v", children)
	}
	c := children[0].ID
	// The holder fails C with plain SQL, which the slot check refuses while C has a live run.
	endRunnerRunFixture(t, owner, runs[0].ID)

	x, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = x.Rollback(ctx) }()
	var holder int32
	if err := x.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	// The call runs its deadlock check first, so it is always the victim.
	if _, err := x.Exec(ctx, `SET LOCAL deadlock_timeout = '10s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, c); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		errc <- call(ctx, store, parent.ID)
		close(done)
	}()
	waitUntilBlocked(t, owner, holder, "", done)

	if _, err := x.Exec(ctx, `
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		VALUES ($1::uuid, 2, 'Planning', 'Failed', 'fail', 'core')`, c); err != nil {
		t.Fatal(err)
	}
	// release_escrow updates the parent here, whose row the call holds.
	if _, err := x.Exec(ctx, `UPDATE tasks.tasks SET status = 'Failed', cause = 'stalled' WHERE id = $1::uuid`, c); err != nil {
		t.Fatalf("holder fail child: %v", err)
	}
	if err := x.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatalf("call = %v, want nil", err)
	}
	p := subText(t, owner, `SELECT status || ':' || paused || ':' || COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, parent.ID)
	child := subText(t, owner, `SELECT status || ':' || cause FROM tasks.tasks WHERE id = $1::uuid`, c)
	return p, child
}

// TestEndRacesFinishingChild races End on the parent against a holder that
// fails the child, in both lock orders. End locks the parent then the child;
// the holder locks the child, and release_escrow then updates the parent.
func TestEndRacesFinishingChild(t *testing.T) {
	pgtest.BothOrders(t, map[string]func(*testing.T){
		// The holder waits 10s before its deadlock check, so End is the victim and retries.
		"child-first": func(t *testing.T) {
			ctx := context.Background()
			owner, store, parentID, c := seedFinishingChild(t)
			done := make(chan struct{})
			errc := make(chan error, 1)
			retries, err := holdChild(ctx, owner, c, "10s", func(holder int32) {
				go func() {
					_, err := store.EndTask(ctx, ownerAccess, parentID)
					errc <- err
					close(done)
				}()
				waitUntilBlocked(t, owner, holder, "", done)
			})
			if err != nil {
				t.Fatalf("holder = %v, want nil", err)
			}
			if err := <-errc; err != nil {
				t.Fatalf("EndTask = %v, want nil", err)
			}
			if retries != 0 {
				t.Fatalf("holder 40P01 retries = %d, want 0", retries)
			}
			assertEndRace(t, owner, parentID, c, "Failed:stalled")
		},
		// End holds the parent while the holder holds the child. Every End connection
		// waits 10s before its deadlock check and the holder 1s, so the holder is the victim.
		"end-first": func(t *testing.T) {
			ctx := context.Background()
			owner, store, parentID, c := seedFinishingChild(t)
			cfg := store.Pool.Config()
			cfg.ConnConfig.RuntimeParams["deadlock_timeout"] = "10s"
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			store.Pool = pool

			barrier, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = barrier.Rollback(ctx) }()
			var barrierPID int32
			if err := barrier.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&barrierPID); err != nil {
				t.Fatal(err)
			}
			if _, err := barrier.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, parentID); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			errc := make(chan error, 1)
			go func() {
				_, err := store.EndTask(ctx, ownerAccess, parentID)
				errc <- err
				close(done)
			}()
			waitUntilBlocked(t, owner, barrierPID, "", done)

			retries, err := holdChild(ctx, owner, c, "1s", func(holder int32) {
				if err := barrier.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				waitUntilBlocked(t, owner, holder, "", done)
			})
			if err != nil {
				t.Fatalf("holder = %v, want nil", err)
			}
			if err := <-errc; err != nil {
				t.Fatalf("EndTask = %v, want nil", err)
			}
			if retries != 1 {
				t.Fatalf("holder 40P01 retries = %d, want 1", retries)
			}
			assertEndRace(t, owner, parentID, c, "Failed:parent_ended")
		},
	})
}

// seedFinishingChild seeds a Working parent with one open child whose run has
// ended, and returns the owner pool, the store, the parent id and the child id.
func seedFinishingChild(t *testing.T) (*pgxpool.Pool, postgres.Store, string, string) {
	t.Helper()
	owner, store, parent, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
	subTurn(t, store, parent, run, 1, subReply("spawn-1", "spawn_subtask", `{"goal":"Draft the summary","budget":1000}`))
	children, runs := subChildren(t, owner, parent.ID)
	if len(children) != 1 {
		t.Fatalf("children = %+v", children)
	}
	// The holder fails the child with plain SQL, which the slot check refuses while it has a live run.
	endRunnerRunFixture(t, owner, runs[0].ID)
	return owner, store, parent.ID, children[0].ID
}

// holdChild fails child c on the owner pool the way a finishing runner does:
// lock c, insert its fail event and set it Failed:stalled, which makes
// release_escrow update the parent. deadlockTimeout is set for the holder
// transaction only. overlap runs once, on the first attempt, while the holder
// holds c. A 40P01 retries, up to 3 attempts, and a retry that finds c
// already Failed writes nothing. It returns how many 40P01 errors it retried.
func holdChild(ctx context.Context, owner *pgxpool.Pool, c, deadlockTimeout string, overlap func(holder int32)) (int, error) {
	retries := 0
	var err error
	for attempt := range 3 { // the 3-attempt rule of retryDeadlock
		err = pgx.BeginFunc(ctx, owner, func(x pgx.Tx) error {
			var holder int32
			if err := x.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
				return err
			}
			// set_config with is_local true is SET LOCAL.
			if _, err := x.Exec(ctx, `SELECT set_config('deadlock_timeout', $1, true)`, deadlockTimeout); err != nil {
				return err
			}
			var status string
			if err := x.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, c).Scan(&status); err != nil {
				return err
			}
			if attempt == 0 {
				overlap(holder)
			}
			// A retry after End failed the child leaves End's cause.
			if status == string(domain.Failed) {
				return nil
			}
			if _, err := x.Exec(ctx, `
				INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
				VALUES ($1::uuid, 2, 'Planning', 'Failed', 'fail', 'core')`, c); err != nil {
				return err
			}
			_, err := x.Exec(ctx, `UPDATE tasks.tasks SET status = 'Failed', cause = 'stalled' WHERE id = $1::uuid`, c)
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

// assertEndRace checks the parent ended while Working and the child's status:cause.
func assertEndRace(t *testing.T, owner *pgxpool.Pool, parentID, c, wantChild string) {
	t.Helper()
	if p := subText(t, owner, `SELECT status || ':' || paused || ':' || COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, parentID); p != "Working:true:ended" {
		t.Fatalf("parent = %q, want Working:true:ended", p)
	}
	if child := subText(t, owner, `SELECT status || ':' || cause FROM tasks.tasks WHERE id = $1::uuid`, c); child != wantChild {
		t.Fatalf("child = %q, want %q", child, wantChild)
	}
}

func TestCancelRacesFinishingChild(t *testing.T) {
	p, c := raceFinishingChild(t, func(ctx context.Context, store postgres.Store, id string) error {
		_, err := store.Cancel(ctx, ownerAccess, id)
		return err
	})
	if p != "Failed:false:" {
		t.Fatalf("parent = %q, want Failed:false:", p)
	}
	if c != "Failed:stalled" {
		t.Fatalf("child = %q, want Failed:stalled", c)
	}
}
