//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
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

func TestEndRacesFinishingChild(t *testing.T) {
	p, c := raceFinishingChild(t, func(ctx context.Context, store postgres.Store, id string) error {
		_, err := store.EndTask(ctx, ownerAccess, id)
		return err
	})
	if p != "Working:true:ended" {
		t.Fatalf("parent = %q, want Working:true:ended", p)
	}
	if c != "Failed:stalled" {
		t.Fatalf("child = %q, want Failed:stalled", c)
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
