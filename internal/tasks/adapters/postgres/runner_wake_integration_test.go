//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/jobs"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

type wakeTestRunner struct{}

func (wakeTestRunner) RunTaskTurn(context.Context, *river.Job[taskapp.RunJobArgs]) error { return nil }

func TestRunnerWakeAndFundEnqueue(t *testing.T) {
	ctx := context.Background()
	t.Run("owner can wake own task", func(t *testing.T) {
		owner, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused=true WHERE id=$1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.WakeTask(ctx, store, taskapp.Access{UserID: otherUser, Allow: "task:edit"}, task.ID); !errors.Is(err, taskapp.ErrGone) {
			t.Fatalf("non-owner wake=%v, want ErrGone", err)
		}
		if _, err := taskapp.WakeTask(ctx, store, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}
		if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatal("owner wake left task paused")
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='1'`, task.ID); got != 1 {
			t.Fatalf("wake seq 1 jobs=%d, want 1", got)
		}
	})
	t.Run("owner_wake", func(t *testing.T) {
		owner, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused=true WHERE id=$1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
		editor := taskapp.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: "{" + task.ID + "}", SharedEdit: "{" + task.ID + "}"}
		var visible int
		if err := asAccess(t, store.Pool, editor, `SELECT count(*) FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&visible); err != nil || visible != 1 {
			t.Fatalf("shared editor cannot read fixture through upmo_app RLS: rows=%d err=%v", visible, err)
		}
		if _, err := taskapp.WakeTask(ctx, store, editor, task.ID); !errors.Is(err, taskapp.ErrAccess) {
			t.Fatalf("non-owner editor wake=%v, want ErrAccess", err)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatal("rejected editor wake unpaused the task")
		}
		if taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action='task.update' AND target_id=$1 AND changes::text LIKE '%paused%'`, task.ID) != 0 {
			t.Fatal("rejected editor wake wrote an audit update")
		}
		if taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1`, task.ID) != 0 {
			t.Fatal("rejected editor wake enqueued a task")
		}
	})
	t.Run("fund clears pause and enqueues", func(t *testing.T) {
		owner, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused=true WHERE id=$1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := taskapp.Fund(ctx, store, ownerAccess, task.ID, domain.DefaultBudget+1); err != nil {
			t.Fatal(err)
		}
		if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
			t.Fatal("fund left task paused")
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='1'`, task.ID); got != 1 {
			t.Fatalf("fund seq 1 jobs=%d, want 1", got)
		}
	})
	t.Run("spent budget refuses wake", func(t *testing.T) {
		_, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
		if err := taskapp.Spend(ctx, store, ownerAccess, task.ID, domain.DefaultBudget); err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.WakeTask(ctx, store, ownerAccess, task.ID); !errors.Is(err, domain.ErrExhausted) {
			t.Fatalf("wake exhausted task=%v, want ErrExhausted", err)
		}
	})
	t.Run("resume enqueues", func(t *testing.T) {
		owner, store, task, _, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
		workers := river.NewWorkers()
		taskapp.AddRunWorker(workers, wakeTestRunner{})
		enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enqueuer
		store.RunnerReady = func() bool { return true }
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Pause}); err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Resume}); err != nil {
			t.Fatal(err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("resume status=%s, want Working", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'task_id'=$1 AND args->>'seq'='1'`, task.ID); got != 1 {
			t.Fatalf("resume seq 1 jobs=%d, want 1", got)
		}
	})
}
