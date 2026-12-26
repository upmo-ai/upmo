//go:build integration

package brain

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/memory"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/notices"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// newNoticeRig is the account rig on a database brainops.MigrateAll built,
// so notices migrate after tasks as in production.
func newNoticeRig(t *testing.T) *accountRig {
	t.Helper()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	// A person's Fail queues the scout and extract jobs; they are queued, never run.
	workers := river.NewWorkers()
	river.AddWorker(workers, parkedScout{})
	river.AddWorker(workers, parkedExtract{})
	return accountRigOn(t, quietAccount(), owner, jobs.WithWorkers(workers))
}

type parkedScout struct {
	river.WorkerDefaults[taskapp.ScoutJobArgs]
}

func (parkedScout) Work(context.Context, *river.Job[taskapp.ScoutJobArgs]) error { return nil }

type parkedExtract struct {
	river.WorkerDefaults[memory.ExtractJobArgs]
}

func (parkedExtract) Work(context.Context, *river.Job[memory.ExtractJobArgs]) error { return nil }

// noticeRow is one notification as user, kind, title and task.
type noticeRow [4]string

// rows is every notification, oldest first, with ids turned into names.
func (r *accountRig) rows() []noticeRow {
	r.t.Helper()
	names := map[string]string{}
	for name, id := range r.ids {
		names[id] = name
	}
	list, err := r.owner.Query(r.ctx, `
		SELECT user_id::text, kind, title, COALESCE(task_id::text, '')
		FROM notices.notifications
		ORDER BY created_at, id`)
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := pgx.CollectRows(list, func(row pgx.CollectableRow) (noticeRow, error) {
		var n noticeRow
		err := row.Scan(&n[0], &n[1], &n[2], &n[3])
		n[0] = names[n[0]]
		return n, err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *accountRig) wantRows(want ...noticeRow) {
	r.t.Helper()
	got := r.rows()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		r.t.Fatalf("notifications = %v, want %v", got, want)
	}
}

// post sends body to path as name and returns the status.
func (r *accountRig) post(name, path, body string) int {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.ctx, http.MethodPost, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "__Host-upmo_session", Value: r.tokens[name]})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		answer, _ := io.ReadAll(resp.Body)
		r.t.Logf("POST %s as %s = %d %s", path, name, resp.StatusCode, answer)
	}
	return resp.StatusCode
}

// step applies inputs to task as name through the store.
func (r *accountRig) step(name, task string, inputs ...domain.Input) {
	r.t.Helper()
	for _, input := range inputs {
		if _, err := tasks.ApplyTransition(r.ctx, r.store, r.access(name), task, input); err != nil {
			r.t.Fatalf("%s: %v", input.Kind, err)
		}
	}
}

// verifying opens a task of Ann's and takes it to Verifying with passing checks.
func (r *accountRig) verifying(goal string) string {
	r.t.Helper()
	task := r.openTask("ann", goal)
	r.step("ann", task, domain.Input{Kind: domain.Plan}, domain.Input{Kind: domain.Advance}, domain.Input{Kind: domain.Advance, Turn: domain.Sentinel})
	if _, err := taskapp.RecordChecks(r.ctx, r.store, r.access("ann"), task, []domain.Check{{Name: "go test", Code: 0}}, nil); err != nil {
		r.t.Fatal(err)
	}
	return task
}

// runnerStatus moves Ann's task to status as upmo_runner, the way the runner
// writes its event and its row.
func (r *accountRig) runnerStatus(pool *pgxpool.Pool, task, status string) {
	r.t.Helper()
	err := pgx.BeginFunc(r.ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, r.ids["ann"]); err != nil {
			return err
		}
		input := map[string]string{"Done": "pass", "Failed": "fail"}[status]
		if _, err := tx.Exec(r.ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			SELECT $1::uuid, MAX(event.seq) + 1, (SELECT status FROM tasks.tasks WHERE id = $1::uuid), $2, $3, 'core'
			FROM tasks.task_events AS event WHERE event.task_id = $1::uuid`, task, status, input); err != nil {
			return err
		}
		_, err := tx.Exec(r.ctx, `
			UPDATE tasks.tasks
			SET status = $2, passes = ($2 = 'Done'), cause = CASE WHEN $2 = 'Failed' THEN 'stalled' ELSE '' END
			WHERE id = $1::uuid`, task, status)
		return err
	})
	if err != nil {
		r.t.Fatalf("%s as runner: %v", status, err)
	}
}

// claimed opens a runner-owned task of Ann's in Planning, admits and claims
// its run, and returns the task and the claim token.
func (r *accountRig) claimed(goal string) (string, string) {
	r.t.Helper()
	task := r.openTask("ann", goal)
	r.step("ann", task, domain.Input{Kind: domain.Plan})
	if _, err := r.owner.Exec(r.ctx, `UPDATE tasks.tasks SET runner_owned = true, plan_approval = 'never', flow = 'light' WHERE id = $1::uuid`, task); err != nil {
		r.t.Fatal(err)
	}
	run, err := taskapp.Admit(r.ctx, r.store, r.access("ann"), task, "")
	if err != nil {
		r.t.Fatal(err)
	}
	claim, err := r.store.ClaimRun(r.ctx, r.access("ann"), task, run.ID, 1)
	if err != nil {
		r.t.Fatal(err)
	}
	return task, claim.Token
}

// boxes is a sandbox service that refuses, or that takes the sandbox and
// fails it later through done.
type boxes struct {
	refuse bool
	done   runtime.Done
}

func (b *boxes) Ready() bool { return true }

func (b *boxes) Provision(_ context.Context, _, _ string, _ []runtime.Class, done runtime.Done) (bool, error) {
	if b.refuse {
		return false, errors.New("sandbox refused")
	}
	b.done = done
	return true, nil
}

func (b *boxes) Release(context.Context, string) error { return nil }

// 1.a Ann's main task passes under upmo_runner: one finished notice.
func TestTaskNoticeFinished(t *testing.T) {
	r := newNoticeRig(t)
	task := r.verifying("Close the books")
	r.runnerStatus(r.runner, task, "Done")
	r.wantRows(noticeRow{"ann", "finished", "Close the books", task})
}

// 1.b the runner fails the task; 1.c a sandbox fails it, refused by Provision
// and through its done callback; 1.d Ann denies a stalled approval. One failed
// notice each.
func TestTaskNoticeFailed(t *testing.T) {
	r := newNoticeRig(t)
	ran, token := r.claimed("Run the report")
	if err := r.store.FailRunner(r.ctx, r.access("ann"), ran, token, "stalled"); err != nil {
		t.Fatal(err)
	}
	want := []noticeRow{{"ann", "failed", "Run the report", ran}}
	r.wantRows(want...)

	refused, err := tasks.OpenTask(r.ctx, r.store, &boxes{refuse: true}, r.access("ann"), tasks.Opening{Goal: "Refused sandbox", Classes: []string{"shell"}})
	if err == nil || refused.Status != domain.Failed {
		t.Fatalf("refused sandbox = %s, %v; want Failed and an error", refused.Status, err)
	}
	want = append(want, noticeRow{"ann", "failed", "Refused sandbox", refused.ID})
	r.wantRows(want...)

	later := &boxes{}
	opened, err := tasks.OpenTask(r.ctx, r.store, later, r.access("ann"), tasks.Opening{Goal: "Late sandbox", Classes: []string{"shell"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := later.done(r.ctx, errors.New("clone failed")); err != nil {
		t.Fatal(err)
	}
	want = append(want, noticeRow{"ann", "failed", "Late sandbox", opened.ID})
	r.wantRows(want...)

	stalled := r.verifying("Stall the books")
	if err := r.store.SaveBrake(r.ctx, r.access("ann"), stalled, domain.BrakeState{Stalls: 2, Failures: 2, LastGap: "g1"}); err != nil {
		t.Fatal(err)
	}
	held, err := taskapp.RequestApproval(r.ctx, r.store, r.access("ann"), stalled, "review", domain.ReasonStalled, "Stop and wait")
	if err != nil {
		t.Fatal(err)
	}
	r.wantRows(want...)
	if _, err := r.store.Decide(r.ctx, r.access("ann"), held.ID, domain.Deny); err != nil {
		t.Fatal(err)
	}
	want = append(want, noticeRow{"ann", "failed", "Stall the books", stalled})
	r.wantRows(want...)
}

// 2.a Ben, an editor by share, fails Ann's task through the API: Ann has one
// failed notice, Ben none. 3.a Ben's upmo.user_id is unchanged after the
// trigger, in the same transaction.
func TestTaskNoticeOwnerOnly(t *testing.T) {
	r := newNoticeRig(t)
	share := func(task string) {
		t.Helper()
		if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
			VALUES ('task', $1::uuid, $2::uuid, 'editor', $3::uuid)`, task, r.ids["ben"], r.ids["ann"]); err != nil {
			t.Fatal(err)
		}
	}
	task := r.openTask("ann", "Ann's shared work")
	share(task)
	r.step("ann", task, domain.Input{Kind: domain.Plan})
	if code := r.post("ben", "/api/tasks/"+task, `{"kind":"fail"}`); code != http.StatusOK {
		t.Fatalf("Ben's fail = %d, want 200", code)
	}
	r.wantRows(noticeRow{"ann", "failed", "Ann's shared work", task})

	other := r.verifying("Ann's other work")
	err := pgx.BeginFunc(r.ctx, r.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, r.ids["ben"]); err != nil {
			return err
		}
		if _, err := tx.Exec(r.ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			SELECT $1::uuid, MAX(seq) + 1, 'Verifying', 'Done', 'pass', 'person'
			FROM tasks.task_events WHERE task_id = $1::uuid`, other); err != nil {
			return err
		}
		if _, err := tx.Exec(r.ctx, `UPDATE tasks.tasks SET status = 'Done', passes = true WHERE id = $1::uuid`, other); err != nil {
			return err
		}
		var caller string
		if err := tx.QueryRow(r.ctx, `SELECT current_setting('upmo.user_id')`).Scan(&caller); err != nil {
			return err
		}
		if caller != r.ids["ben"] {
			t.Fatalf("upmo.user_id after the update = %s, want Ben's %s", caller, r.ids["ben"])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.wantRows(noticeRow{"ann", "failed", "Ann's shared work", task}, noticeRow{"ann", "finished", "Ann's other work", other})
}

// 4.a Ann's own POST kind fail: 200, no notice. 4.b Ann ends a task: no
// notice. 4.c after 4.a a runner failure of another task notifies, and the
// person flag did not outlive 4.a's transaction on its connection.
func TestTaskNoticeOwnActions(t *testing.T) {
	r := newNoticeRig(t)
	task := r.openTask("ann", "Drop this")
	r.step("ann", task, domain.Input{Kind: domain.Plan})
	if code := r.post("ann", "/api/tasks/"+task, `{"kind":"fail"}`); code != http.StatusOK {
		t.Fatalf("Ann's fail = %d, want 200", code)
	}
	r.wantRows()

	ended, _ := r.claimed("End this")
	if code := r.post("ann", "/api/tasks/"+ended+"/end", `{}`); code != http.StatusOK {
		t.Fatalf("Ann's end = %d, want 200", code)
	}
	r.wantRows()

	// One connection, so the next transaction would see a leaked flag.
	cfg := r.app.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(r.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	single := tasks.NewStore(one, r.runner, nil)
	first := r.openTask("ann", "Fail me myself")
	r.step("ann", first, domain.Input{Kind: domain.Plan})
	if _, err := tasks.ApplyTransition(r.ctx, single, r.access("ann"), first, tasks.Input{Kind: domain.Fail}); err != nil {
		t.Fatal(err)
	}
	var flag string
	if err := one.QueryRow(r.ctx, `SELECT COALESCE(current_setting('upmo.task_failed_by_person', true), '')`).Scan(&flag); err != nil || flag != "" {
		t.Fatalf("flag after the transaction = %q, %v; want empty", flag, err)
	}
	second, token := r.claimed("Fail me runner")
	if err := r.store.FailRunner(r.ctx, r.access("ann"), second, token, "stalled"); err != nil {
		t.Fatal(err)
	}
	r.wantRows(noticeRow{"ann", "failed", "Fail me runner", second})

	// 4.d the same own Fail with the id in uppercase, and without hyphens.
	for _, spell := range []func(string) string{strings.ToUpper, func(id string) string { return strings.ReplaceAll(id, "-", "") }} {
		task := r.openTask("ann", "Spelled my way")
		r.step("ann", task, domain.Input{Kind: domain.Plan})
		if code := r.post("ann", "/api/tasks/"+spell(task), `{"kind":"fail"}`); code != http.StatusOK {
			t.Fatalf("Ann's fail of %s = %d, want 200", spell(task), code)
		}
	}
	r.wantRows(noticeRow{"ann", "failed", "Fail me runner", second})
}

// 5.a a subtask passes, another fails, then Ann ends the parent, which fails
// its open subtask: no notice.
func TestTaskNoticeSubtask(t *testing.T) {
	r := newNoticeRig(t)
	parent := r.openTask("ann", "Parent work")
	var children []string
	for _, goal := range []string{"Child passes", "Child fails", "Child stays"} {
		child, err := taskapp.Spawn(r.ctx, r.store, r.access("ann"), parent, goal, 1, "task:view")
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, child.ID)
	}
	r.step("ann", children[0], domain.Input{Kind: domain.Plan}, domain.Input{Kind: domain.Advance}, domain.Input{Kind: domain.Advance, Turn: domain.Sentinel})
	if _, err := taskapp.RecordChecks(r.ctx, r.store, r.access("ann"), children[0], []domain.Check{{Name: "go test", Code: 0}}, nil); err != nil {
		t.Fatal(err)
	}
	r.runnerStatus(r.runner, children[0], "Done")
	r.runnerStatus(r.runner, children[1], "Failed")
	r.step("ann", parent, domain.Input{Kind: domain.Plan})
	if _, err := r.owner.Exec(r.ctx, `UPDATE tasks.tasks SET runner_owned = true, plan_approval = 'never', flow = 'light' WHERE id = $1::uuid`, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := taskapp.Admit(r.ctx, r.store, r.access("ann"), parent, ""); err != nil {
		t.Fatal(err)
	}
	if code := r.post("ann", "/api/tasks/"+parent+"/end", `{}`); code != http.StatusOK {
		t.Fatalf("end parent = %d, want 200", code)
	}
	var status string
	if err := r.owner.QueryRow(r.ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid`, children[2]).Scan(&status); err != nil || status != "Failed" {
		t.Fatalf("open subtask = %s, %v; want Failed", status, err)
	}
	// A main task the runner fails in the same rig does notify.
	main := r.openTask("ann", "Main fails")
	r.runnerStatus(r.runner, main, "Failed")
	r.wantRows(noticeRow{"ann", "failed", "Main fails", main})
}

// pauseChildren pauses two subtasks of parent as upmo_runner in two open
// transactions; the second waits for the first.
func (r *accountRig) pauseChildren(pool *pgxpool.Pool, children [2]string) {
	r.t.Helper()
	begin := func() pgx.Tx {
		tx, err := pool.Begin(r.ctx)
		if err != nil {
			r.t.Fatal(err)
		}
		r.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, r.ids["ann"]); err != nil {
			r.t.Fatal(err)
		}
		return tx
	}
	first, second := begin(), begin()
	if _, err := first.Exec(r.ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, children[0]); err != nil {
		r.t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := second.Exec(r.ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, children[1])
		errc <- err
	}()
	deadline := time.Now().Add(accountWait)
	for {
		var waiting int
		if err := r.owner.QueryRow(r.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			r.t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			r.t.Fatal("the second pause never waited")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := first.Commit(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	if err := <-errc; err != nil {
		r.t.Fatal(err)
	}
	if err := second.Commit(r.ctx); err != nil {
		r.t.Fatal(err)
	}
}

// spawnTwo opens a parent of Ann's with two subtasks.
func (r *accountRig) spawnTwo(goal string) (string, [2]string) {
	r.t.Helper()
	parent := r.openTask("ann", goal)
	var children [2]string
	for i, child := range []string{"First child", "Second child"} {
		task, err := taskapp.Spawn(r.ctx, r.store, r.access("ann"), parent, child, 1, "task:view")
		if err != nil {
			r.t.Fatal(err)
		}
		children[i] = task.ID
	}
	return parent, children
}

// 6.a budget pauses: one notice until it is dismissed. 6.b a limit pause.
// 6.c two subtasks pause at once: one notice, on the parent.
func TestTaskNoticePaused(t *testing.T) {
	r := newNoticeRig(t)
	ann := r.access("ann")
	task := r.openTask("ann", "Spend it all")
	if err := taskapp.Spend(r.ctx, r.store, ann, task, domain.DefaultBudget); err != nil {
		t.Fatal(err)
	}
	first := noticeRow{"ann", "paused", "Spend it all", task}
	r.wantRows(first)
	if err := taskapp.Fund(r.ctx, r.store, ann, task, domain.DefaultBudget); err != nil {
		t.Fatal(err)
	}
	if err := taskapp.Spend(r.ctx, r.store, ann, task, domain.DefaultBudget); err != nil {
		t.Fatal(err)
	}
	r.wantRows(first)
	var id uuid.UUID
	if err := r.owner.QueryRow(r.ctx, `SELECT id FROM notices.notifications WHERE task_id = $1::uuid`, task).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.notices.Dismiss(r.ctx, uuid.MustParse(r.ids["ann"]), id); err != nil || !ok {
		t.Fatalf("dismiss = %v, %v", ok, err)
	}
	if err := taskapp.Fund(r.ctx, r.store, ann, task, domain.DefaultBudget); err != nil {
		t.Fatal(err)
	}
	if err := taskapp.Spend(r.ctx, r.store, ann, task, domain.DefaultBudget); err != nil {
		t.Fatal(err)
	}
	want := []noticeRow{first, first}
	r.wantRows(want...)

	limited, token := r.claimed("Hit the limit")
	if err := r.store.PauseLimitRunner(r.ctx, ann, limited, token); err != nil {
		t.Fatal(err)
	}
	want = append(want, noticeRow{"ann", "paused", "Hit the limit", limited})
	r.wantRows(want...)

	parent, children := r.spawnTwo("Wait for both")
	r.pauseChildren(r.runner, children)
	want = append(want, noticeRow{"ann", "paused", "First child", parent})
	r.wantRows(want...)
}

// 7.a a pause writes its notice in its own transaction; rolled back, none.
func TestTaskNoticeRollback(t *testing.T) {
	r := newNoticeRig(t)
	task := r.openTask("ann", "Never paused")
	// The owner pool, so the open transaction can read notices; upmo_runner has no grant there.
	tx, err := r.owner.Begin(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(r.ctx) }()
	if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true)`, r.ids["ann"]); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(r.ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task); err != nil {
		t.Fatal(err)
	}
	var inside noticeRow
	if err := tx.QueryRow(r.ctx, `SELECT user_id::text, kind, title, task_id::text FROM notices.notifications`).Scan(&inside[0], &inside[1], &inside[2], &inside[3]); err != nil {
		t.Fatalf("paused row inside the transaction: %v", err)
	}
	if want := (noticeRow{r.ids["ann"], "paused", "Never paused", task}); inside != want {
		t.Fatalf("inside the transaction = %v, want %v", inside, want)
	}
	if err := tx.Rollback(r.ctx); err != nil {
		t.Fatal(err)
	}
	r.wantRows()
}

// 8.a the trigger is on tasks.tasks after MigrateAll; notices migrate alone
// where tasks do not exist.
func TestTaskNoticeMigration(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_catalog.pg_trigger
		WHERE tgname = 'tasks_task_notice' AND tgrelid = 'tasks.tasks'::regclass`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("trigger = %d, %v; want 1", n, err)
	}

	alone := pgtest.New(t)
	if err := audit.Up(ctx, alone); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, alone, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := notices.Up(ctx, alone); err != nil {
		t.Fatalf("notices without tasks: %v", err)
	}
	var fn int
	if err := alone.QueryRow(ctx, `SELECT count(*) FROM pg_catalog.pg_proc WHERE proname = 'task_notice'`).Scan(&fn); err != nil || fn != 1 {
		t.Fatalf("function = %d, %v; want 1", fn, err)
	}
}

// 9.a tasks.tasks, notices.notifications and notices.task_notice() owned by
// a role that is neither superuser nor bypasses row security: 1.a and 6.c hold,
// and Ben, an editor by share, failing Ann's task writes Ann's row only.
func TestTaskNoticePlainOwner(t *testing.T) {
	r := newNoticeRig(t)
	const role = "task_notice_owner"
	if _, err := r.owner.Exec(r.ctx, `DROP ROLE IF EXISTS `+role); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(r.ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			_, _ = r.owner.Exec(context.Background(), stmt)
		}
	})
	for _, stmt := range []string{
		`ALTER TABLE tasks.tasks OWNER TO ` + role,
		`ALTER TABLE notices.notifications OWNER TO ` + role,
		`ALTER FUNCTION notices.task_notice() OWNER TO ` + role,
		`GRANT USAGE ON SCHEMA tasks, identity, notices TO ` + role,
		`GRANT EXECUTE ON FUNCTION identity.may(text, text, uuid, text, uuid, uuid) TO ` + role,
	} {
		if _, err := r.owner.Exec(r.ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var super, bypass bool
	if err := r.owner.QueryRow(r.ctx, `
		SELECT owner.rolsuper, owner.rolbypassrls
		FROM pg_catalog.pg_proc AS fn JOIN pg_catalog.pg_roles AS owner ON owner.oid = fn.proowner
		WHERE fn.oid = 'notices.task_notice()'::regprocedure`).Scan(&super, &bypass); err != nil || super || bypass {
		t.Fatalf("function owner super %v bypass %v: %v", super, bypass, err)
	}

	task := r.verifying("Close the books")
	r.runnerStatus(r.runner, task, "Done")
	parent, children := r.spawnTwo("Wait for both")
	r.pauseChildren(r.runner, children)
	shared := r.openTask("ann", "Ann's shared work")
	if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('task', $1::uuid, $2::uuid, 'editor', $3::uuid)`, shared, r.ids["ben"], r.ids["ann"]); err != nil {
		t.Fatal(err)
	}
	r.step("ann", shared, domain.Input{Kind: domain.Plan})
	if code := r.post("ben", "/api/tasks/"+shared, `{"kind":"fail"}`); code != http.StatusOK {
		t.Fatalf("Ben's fail = %d, want 200", code)
	}
	r.wantRows(noticeRow{"ann", "finished", "Close the books", task}, noticeRow{"ann", "paused", "First child", parent},
		noticeRow{"ann", "failed", "Ann's shared work", shared})
}
