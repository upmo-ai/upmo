//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestAdmitQueuesTheThirdRunForOnePerson(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "File the receipts")

	for index, want := range []domain.RunState{
		domain.RunAdmitted,
		domain.RunAdmitted,
		domain.RunQueued,
	} {
		got, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil || got.State != want {
			t.Fatalf("admit %d = %+v %v, want %s", index+1, got, err, want)
		}
	}

	var admitted int
	if err := owner.QueryRow(
		ctx,
		`SELECT count(*) FROM tasks.runs WHERE state = 'admitted'`,
	).Scan(&admitted); err != nil {
		t.Fatal(err)
	}
	if admitted != domain.UserCap {
		t.Fatalf("admitted runs = %d, want %d", admitted, domain.UserCap)
	}
}

func TestEndThenSweepAdmitsTheQueuedRun(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "File the receipts")

	first, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	queued, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || queued.State != domain.RunQueued {
		t.Fatalf("queued = %+v %v", queued, err)
	}

	ended, err := app.EndRun(ctx, store, ownerAccess, first.ID)
	if err != nil || ended.State != domain.RunEnded {
		t.Fatalf("ended = %+v %v", ended, err)
	}
	swept, err := app.Sweep(ctx, store, ownerAccess)
	if err != nil {
		t.Fatal(err)
	}
	if len(swept) != 1 || swept[0].ID != queued.ID || swept[0].State != domain.RunAdmitted {
		t.Fatalf("swept = %+v", swept)
	}

	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1`, queued.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.RunAdmitted) {
		t.Fatalf("queued run state = %s", state)
	}
}

func TestAdmissionCapIsPerPerson(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	ownerTask := openRunTask(t, store, ownerAccess, "File the receipts")

	for range domain.UserCap {
		got, err := app.Admit(ctx, store, ownerAccess, ownerTask.ID, "")
		if err != nil || got.State != domain.RunAdmitted {
			t.Fatalf("owner admit = %+v %v", got, err)
		}
	}

	secondAccess := app.Access{
		UserID: otherUser,
		Allow:  "task:create,task:view,task:edit",
	}
	secondTask := openRunTask(t, store, secondAccess, "Sort the mail")
	got, err := app.Admit(ctx, store, secondAccess, secondTask.ID, "")
	if err != nil || got.State != domain.RunAdmitted {
		t.Fatalf("second person admit = %+v %v", got, err)
	}
}

func TestAdmitRefusesADoneTaskWithoutStoringARun(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "File the receipts")

	task, _ = advanceRunTask(t, store, ownerAccess, task.ID, domain.Input{Kind: domain.Advance}, domain.Working)
	task, _ = advanceRunTask(
		t,
		store,
		ownerAccess,
		task.ID,
		domain.Input{Kind: domain.Advance, Turn: "upmo:end"},
		domain.Verifying,
	)
	passed, err := app.RecordChecks(
		ctx,
		store,
		ownerAccess,
		task.ID,
		[]domain.Check{{Name: "go test", Code: 0}},
		nil,
	)
	if err != nil || !passed {
		t.Fatalf("record checks passed=%t err=%v", passed, err)
	}
	task, err = app.ApplyTransition(ctx, store, ownerAccess, task.ID, domain.Input{Kind: domain.Pass})
	if err != nil || task.Status != domain.Done {
		t.Fatalf("pass = %+v %v", task, err)
	}

	if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); !errors.Is(err, domain.ErrTerminal) {
		t.Fatalf("admit Done task = %v", err)
	}
	var runs int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE task_id = $1`, task.ID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("stored runs = %d", runs)
	}
}

func TestDirectUpdateCannotAdmitAThirdRun(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "File the receipts")

	for range domain.UserCap {
		if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	queued, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || queued.State != domain.RunQueued {
		t.Fatalf("queued = %+v %v", queued, err)
	}
	if _, err := owner.Exec(
		ctx,
		`UPDATE tasks.runs SET state = 'admitted' WHERE id = $1`,
		queued.ID,
	); err == nil {
		t.Fatal("a third run was admitted directly")
	}

	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1`, queued.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.RunQueued) {
		t.Fatalf("third run state = %s", state)
	}
}

func TestRunEventsCannotBeUpdatedOrDeleted(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "File the receipts")
	run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := owner.Exec(
		ctx,
		`UPDATE tasks.run_events SET input = 'end' WHERE run_id = $1`,
		run.ID,
	); err == nil {
		t.Fatal("a run event was updated")
	}
	if _, err := owner.Exec(ctx, `DELETE FROM tasks.run_events WHERE run_id = $1`, run.ID); err == nil {
		t.Fatal("a run event was deleted")
	}
}

func TestReadmittingAnAdmittedRunIsIdempotent(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "File the receipts")
	run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	got, err := app.Admit(ctx, store, ownerAccess, task.ID, run.ID)
	if err != nil || got.State != domain.RunAdmitted {
		t.Fatalf("readmit = %+v %v", got, err)
	}
	var events int
	if err := owner.QueryRow(
		ctx,
		`SELECT count(*) FROM tasks.run_events WHERE run_id = $1`,
		run.ID,
	).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("run events = %d", events)
	}

	second, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || second.State != domain.RunAdmitted {
		t.Fatalf("second run = %+v %v", second, err)
	}
}

func TestRunnerOwnedControlsAreOwnerOnly(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: pgtest.App(t, owner), Enqueuer: enqueuer, RunnerReady: func() bool { return true }}

	working := reach(t, store, "Runner controls", domain.Working)
	markTaskRunnerOwned(t, owner, working.ID)
	runs := make([]app.Run, 0, 3)
	for range 3 {
		run, err := app.Admit(ctx, store, ownerAccess, working.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, run)
	}
	if runs[2].State != domain.RunQueued {
		t.Fatalf("third run = %s, want queued", runs[2].State)
	}

	resume := reach(t, store, "Runner resume", domain.NeedsApproval)
	markTaskRunnerOwned(t, owner, resume.ID)
	newRun := reach(t, store, "Runner new admission", domain.Working)
	markTaskRunnerOwned(t, owner, newRun.ID)

	editor := app.Access{UserID: otherUser, Allow: otherAccess.Allow,
		SharedView: "{" + working.ID + "," + resume.ID + "," + newRun.ID + "}",
		SharedEdit: "{" + working.ID + "," + resume.ID + "," + newRun.ID + "}"}
	adminEditor := app.Access{UserID: adminUser, Allow: adminAccess.Allow,
		SharedView: editor.SharedView, SharedEdit: editor.SharedEdit}
	stranger := otherAccess
	initialBudget := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, working.ID)
	for _, person := range []struct {
		name   string
		access app.Access
		want   error
	}{{"shared editor", editor, app.ErrAccess}, {"admin", adminEditor, app.ErrAccess}, {"unshared admin", adminAccess, app.ErrGone}, {"stranger", stranger, app.ErrGone}} {
		t.Run(person.name, func(t *testing.T) {
			for _, add := range []int64{1, 1_000_000} {
				if err := app.Fund(ctx, store, person.access, working.ID, add); !errors.Is(err, person.want) {
					t.Errorf("Fund(%d) = %v, want %v", add, err, person.want)
				}
			}
			if person.name == "shared editor" {
				if code, _ := postFund(t, store, person.access, working.ID, `{"kind":"fund","add":1000000}`); code != 403 {
					t.Errorf("HTTP Fund = %d, want 403", code)
				}
				h := approvalServer(store, map[string]app.Access{"editor": person.access})
				if code, _ := postTaskStep(h, "editor", resume.ID, `{"kind":"resume"}`); code != 400 {
					t.Errorf("HTTP Resume = %d, want 400", code)
				}
			}
			if _, err := app.ApplyTransition(ctx, store, person.access, resume.ID, domain.Input{Kind: domain.Resume}); !errors.Is(err, person.want) {
				t.Errorf("Resume = %v, want %v", err, person.want)
			}
			if _, err := app.EndRun(ctx, store, person.access, runs[0].ID); !errors.Is(err, person.want) {
				t.Errorf("End = %v, want %v", err, person.want)
			}
			if _, err := app.Admit(ctx, store, person.access, newRun.ID, ""); !errors.Is(err, person.want) {
				t.Errorf("Admit new = %v, want %v", err, person.want)
			}
			if _, err := app.Admit(ctx, store, person.access, working.ID, runs[0].ID); !errors.Is(err, person.want) {
				t.Errorf("Admit existing admitted = %v, want %v", err, person.want)
			}
			if _, err := app.Admit(ctx, store, person.access, working.ID, runs[2].ID); !errors.Is(err, person.want) {
				t.Errorf("Admit existing queued = %v, want %v", err, person.want)
			}
		})
	}
	if budget := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, working.ID); budget != initialBudget {
		t.Fatalf("denied Fund changed budget from %d to %d", initialBudget, budget)
	}
	var state string
	var newRunCount int
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runs[0].ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, newRun.ID).Scan(&newRunCount); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.RunAdmitted) || newRunCount != 0 {
		t.Fatalf("denied controls changed run state=%s new-task runs=%d", state, newRunCount)
	}
	if got := taskStatus(t, owner, resume.ID); got != string(domain.NeedsApproval) {
		t.Fatalf("denied Resume changed status to %s", got)
	}
	if err := app.Fund(ctx, store, ownerAccess, working.ID, 123); err != nil {
		t.Fatalf("member owner Fund raise = %v", err)
	}
	if got := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, working.ID); got != initialBudget+123 {
		t.Fatalf("member owner Fund budget = %d, want %d", got, initialBudget+123)
	}
	if _, err := app.ApplyTransition(ctx, store, ownerAccess, resume.ID, domain.Input{Kind: domain.Resume}); err != nil {
		t.Fatalf("member owner Resume = %v", err)
	}
	if got := taskStatus(t, owner, resume.ID); got != string(domain.Working) {
		t.Fatalf("member owner Resume status = %s, want Working", got)
	}
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runs[2].ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.RunQueued) {
		t.Fatalf("denied Admit changed queued run state to %s", state)
	}
	adminTask, err := app.ApplyTransition(ctx, store, adminAccess, "", domain.Input{Kind: domain.Open, Goal: "Admin owner controls"})
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []domain.Status{domain.Working} {
		adminTask, err = app.ApplyTransition(ctx, store, adminAccess, adminTask.ID, domain.Input{Kind: domain.Advance})
		if err != nil || adminTask.Status != status {
			t.Fatalf("admin owner advance = %+v %v, want %s", adminTask, err, status)
		}
	}
	markTaskRunnerOwned(t, owner, adminTask.ID)
	adminBudget := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, adminTask.ID)
	if err := app.Fund(ctx, store, adminAccess, adminTask.ID, 456); err != nil {
		t.Fatalf("admin owner Fund raise = %v", err)
	}
	if got := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, adminTask.ID); got != adminBudget+456 {
		t.Fatalf("admin owner Fund budget = %d, want %d", got, adminBudget+456)
	}
	adminResume, err := app.ApplyTransition(ctx, store, adminAccess, "", domain.Input{Kind: domain.Open, Goal: "Admin owner resume"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.ApplyTransition(ctx, store, adminAccess, adminResume.ID, domain.Input{Kind: domain.Advance}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ApplyTransition(ctx, store, adminAccess, adminResume.ID, domain.Input{Kind: domain.Pause}); err != nil {
		t.Fatal(err)
	}
	markTaskRunnerOwned(t, owner, adminResume.ID)
	if _, err := app.ApplyTransition(ctx, store, adminAccess, adminResume.ID, domain.Input{Kind: domain.Resume}); err != nil {
		t.Fatalf("admin owner Resume = %v", err)
	}
	if got := taskStatus(t, owner, adminResume.ID); got != string(domain.Working) {
		t.Fatalf("admin owner Resume status = %s, want Working", got)
	}
	var adminResumeRunID string
	if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, adminResume.ID).Scan(&adminResumeRunID); err != nil {
		t.Fatalf("admin resume run = %v", err)
	}
	if _, err := app.EndTask(ctx, store, nil, adminAccess, adminResume.ID); err != nil {
		t.Fatalf("admin owner EndTask after Resume = %v", err)
	}
	adminRuns := make([]app.Run, 0, 3)
	for range 3 {
		admitted, err := app.Admit(ctx, store, adminAccess, adminTask.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		adminRuns = append(adminRuns, admitted)
	}
	if adminRuns[2].State != domain.RunQueued {
		t.Fatalf("admin owner queued run = %s, want queued", adminRuns[2].State)
	}
	endRunnerRunFixture(t, owner, adminRuns[0].ID)
	adminSwept, err := app.Sweep(ctx, store, adminAccess)
	if err != nil || len(adminSwept) != 1 || adminSwept[0].ID != adminRuns[2].ID || adminSwept[0].State != domain.RunAdmitted {
		t.Fatalf("admin owner Sweep = %+v %v, want queued run admitted", adminSwept, err)
	}
	if swept, err := app.Sweep(ctx, store, editor); err != nil || len(swept) != 0 {
		t.Fatalf("editor Sweep = %+v %v, want no visible owned queue", swept, err)
	}
	endRunnerRunFixture(t, owner, runs[0].ID)
	if swept, err := app.Sweep(ctx, store, ownerAccess); err != nil || len(swept) != 1 || swept[0].ID != runs[2].ID || swept[0].State != domain.RunAdmitted {
		t.Fatalf("owner Sweep = %+v %v, want queued runner-owned run admitted", swept, err)
	}
	// Free one owner slot so the shared manual Admit below stays within the owner's cap of 2.
	endRunnerRunFixture(t, owner, runs[1].ID)
	manual := reach(t, store, "Shared manual controls", domain.NeedsApproval)
	manualEditor := app.Access{UserID: otherUser, Allow: otherAccess.Allow,
		SharedView: "{" + manual.ID + "}", SharedEdit: "{" + manual.ID + "}"}
	manualBudget := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, manual.ID)
	if err := app.Fund(ctx, store, manualEditor, manual.ID, 1); err != nil {
		t.Fatalf("shared manual Fund = %v", err)
	}
	if got := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, manual.ID); got != manualBudget+1 {
		t.Fatalf("shared manual Fund budget = %d, want %d", got, manualBudget+1)
	}
	if _, err := app.ApplyTransition(ctx, store, manualEditor, manual.ID, domain.Input{Kind: domain.Resume}); err != nil {
		t.Fatalf("shared manual Resume = %v", err)
	}
	manualRun, err := app.Admit(ctx, store, manualEditor, manual.ID, "")
	if err != nil {
		t.Fatalf("shared manual Admit = %v", err)
	}
	if _, err := app.EndRun(ctx, store, manualEditor, manualRun.ID); err != nil {
		t.Fatalf("shared manual End = %v", err)
	}
}

func TestSharedEditorAtHiddenOwnerCapGetsQueued(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	// Owner fills the cap on private tasks that the shared editor cannot see.
	for _, goal := range []string{"Private 1", "Private 2"} {
		privateTask := openRunTask(t, store, ownerAccess, goal)
		run, err := app.Admit(ctx, store, ownerAccess, privateTask.ID, "")
		if err != nil || run.State != domain.RunAdmitted {
			t.Fatalf("owner private admit %s = %+v %v, want admitted", goal, run, err)
		}
	}

	editors := []struct {
		name   string
		userID string
		allow  string
	}{
		{name: "member", userID: otherUser, allow: otherAccess.Allow},
		{name: "manager", userID: otherUser, allow: "members:manage,settings:manage,task:view,task:edit"},
		{name: "admin", userID: adminUser, allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view"},
	}

	for _, tc := range editors {
		t.Run(tc.name+"/new_run", func(t *testing.T) {
			sharedTask := openRunTask(t, store, ownerAccess, "Shared task "+tc.name)
			editor := app.Access{
				UserID:     tc.userID,
				Allow:      tc.allow,
				SharedView: "{" + sharedTask.ID + "}",
				SharedEdit: "{" + sharedTask.ID + "}",
			}

			got, err := app.Admit(ctx, store, editor, sharedTask.ID, "")
			if err != nil {
				t.Fatalf("editor Admit = %+v %v, want nil error", got, err)
			}
			if got.ID == "" || got.TaskID != sharedTask.ID || got.State != domain.RunQueued {
				t.Fatalf("editor Admit = %+v, want queued run for task %s", got, sharedTask.ID)
			}

			var storedState string
			if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, got.ID).Scan(&storedState); err != nil {
				t.Fatal(err)
			}
			if storedState != string(domain.RunQueued) {
				t.Fatalf("stored run state = %s, want queued", storedState)
			}

			var eventCount int
			var fromState, toState, input string
			if err := owner.QueryRow(ctx, `
				SELECT count(*), COALESCE(min(from_state), ''), COALESCE(min(to_state), ''), COALESCE(min(input), '')
				FROM tasks.run_events
				WHERE run_id = $1::uuid`, got.ID).Scan(&eventCount, &fromState, &toState, &input); err != nil {
				t.Fatal(err)
			}
			if eventCount != 1 || fromState != "" || toState != string(domain.RunQueued) || input != string(domain.RunAdmit) {
				t.Fatalf("run_events = count:%d from:%q to:%q input:%q, want 1 ''->queued admit", eventCount, fromState, toState, input)
			}

			var auditCount int
			var auditFrom, auditTo string
			if err := owner.QueryRow(ctx, `
				SELECT count(*),
				       COALESCE(min(changes->'values'->'state'->>'from'), ''),
				       COALESCE(min(changes->'values'->'state'->>'to'), '')
				FROM audit.pending
				WHERE action = 'task.run' AND outcome = 'success' AND target_id = $1`, got.ID).Scan(&auditCount, &auditFrom, &auditTo); err != nil {
				t.Fatal(err)
			}
			if auditCount != 1 || auditFrom != "" || auditTo != string(domain.RunQueued) {
				t.Fatalf("audit.pending = count:%d from:%q to:%q, want 1 ''->queued", auditCount, auditFrom, auditTo)
			}
		})

		t.Run(tc.name+"/existing_run", func(t *testing.T) {
			sharedTask := openRunTask(t, store, ownerAccess, "Shared existing "+tc.name)
			queuedRun, err := app.Admit(ctx, store, ownerAccess, sharedTask.ID, "")
			if err != nil || queuedRun.State != domain.RunQueued {
				t.Fatalf("owner setup queued = %+v %v, want queued", queuedRun, err)
			}
			editor := app.Access{
				UserID:     tc.userID,
				Allow:      tc.allow,
				SharedView: "{" + sharedTask.ID + "}",
				SharedEdit: "{" + sharedTask.ID + "}",
			}

			got, err := app.Admit(ctx, store, editor, sharedTask.ID, queuedRun.ID)
			if err != nil {
				t.Fatalf("editor Admit existing = %+v %v, want nil error", got, err)
			}
			if got.ID != queuedRun.ID || got.TaskID != sharedTask.ID || got.State != domain.RunQueued {
				t.Fatalf("editor Admit existing = %+v, want queued run %s", got, queuedRun.ID)
			}

			var storedState string
			if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, queuedRun.ID).Scan(&storedState); err != nil {
				t.Fatal(err)
			}
			if storedState != string(domain.RunQueued) {
				t.Fatalf("stored run state = %s, want queued", storedState)
			}
			if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queuedRun.ID); events != 1 {
				t.Fatalf("run_events count = %d, want 1", events)
			}
			var audits int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1`, queuedRun.ID).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if audits != 1 {
				t.Fatalf("audit.pending count = %d, want 1", audits)
			}
		})
	}

	var ownerAdmitted int
	if err := owner.QueryRow(ctx, `
		SELECT count(*)
		FROM tasks.runs AS run
		JOIN tasks.tasks AS task ON task.id = run.task_id
		WHERE task.owner_user_id = $1::uuid AND run.state = 'admitted'`, ownerUser).Scan(&ownerAdmitted); err != nil {
		t.Fatal(err)
	}
	if ownerAdmitted != domain.UserCap {
		t.Fatalf("owner admitted runs = %d, want %d", ownerAdmitted, domain.UserCap)
	}
}

func TestCapRunRefusesRepeatableReadWriter(t *testing.T) {
	owner := up(t)
	appPool := pgtest.App(t, owner)
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "RepeatableRead isolation guard")

	tx, err := appPool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadWrite})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true),
		       set_config('upmo.teams', '{}', true),
		       set_config('upmo.shared_view', '{}', true),
		       set_config('upmo.shared_edit', '{}', true)`,
		ownerAccess.UserID, ownerAccess.Allow); err != nil {
		t.Fatal(err)
	}

	_, err = tx.Exec(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted')`, task.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: isolation" {
		t.Fatalf("RepeatableRead INSERT admitted = %v, want P0001 'tasks: isolation'", err)
	}
}

func repeatableReadAppPool(t *testing.T, owner *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := owner.Config()
	setRoleAndRR := func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, "SET ROLE upmo_app"); err != nil {
			return err
		}
		_, err := conn.Exec(ctx, "SET default_transaction_isolation = 'repeatable read'")
		return err
	}
	cfg.AfterConnect = setRoleAndRR
	cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		err := setRoleAndRR(ctx, conn)
		return err == nil, err
	}
	rrAppPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rrAppPool.Close)
	return rrAppPool
}

func TestAdmitPinsReadCommitted(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}

	rrAppPool := repeatableReadAppPool(t, owner)

	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(rrAppPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}

	store := postgres.Store{
		Pool:     rrAppPool,
		Runner:   pgtest.Runner(t, owner),
		Enqueuer: riverClient,
	}

	autoRes, err := store.OpenAuto(ctx, ownerAccess, app.AutoOpenInput{
		Goal:       "OpenAuto pins ReadCommitted",
		AgentID:    "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01",
		Budget:     domain.DefaultBudget,
		OpenKey:    uuid.NewString(),
		OpenDigest: strings.Repeat("a", 64),
	})
	if err != nil || autoRes.Task.RunState != domain.RunAdmitted {
		t.Fatalf("OpenAuto under RR session = %+v %v, want admitted", autoRes, err)
	}

	task := openRunTask(t, store, ownerAccess, "Admit pins ReadCommitted")
	run2, err := store.Admit(ctx, ownerAccess, task.ID, "")
	if err != nil || run2.State != domain.RunAdmitted {
		t.Fatalf("Store.Admit new under RR session = %+v %v, want admitted", run2, err)
	}

	queued, err := store.Admit(ctx, ownerAccess, task.ID, "")
	if err != nil || queued.State != domain.RunQueued {
		t.Fatalf("Store.Admit queued under RR session = %+v %v, want queued", queued, err)
	}
	if _, err := store.End(ctx, ownerAccess, run2.ID); err != nil {
		t.Fatalf("Store.End under RR session = %v", err)
	}
	admitted, err := store.Admit(ctx, ownerAccess, task.ID, queued.ID)
	if err != nil || admitted.State != domain.RunAdmitted {
		t.Fatalf("Store.Admit existing under RR session = %+v %v, want admitted", admitted, err)
	}

	// A status write that releases runs passes tasks.run_slot_check's Read Committed guard.
	// No enqueuer: Fail would enqueue scout and extract jobs this client has no workers for.
	failStore := store
	failStore.Enqueuer = nil
	failed, err := failStore.Transition(ctx, ownerAccess, task.ID, domain.Input{Kind: domain.Fail})
	if err != nil || failed.Status != domain.Failed {
		t.Fatalf("Transition Fail under RR session = %+v %v, want Failed", failed, err)
	}
	var live int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, task.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live runs after Fail under RR session = %d, want 0", live)
	}
}

func TestDirectUpdateAtCapRaisesCap(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "Direct update at cap")

	for range domain.UserCap {
		if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	queued, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || queued.State != domain.RunQueued {
		t.Fatalf("queued = %+v %v", queued, err)
	}

	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
		VALUES ($1::uuid, 2, 'queued', 'admitted', 'admit')`, queued.ID); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `UPDATE tasks.runs SET state = 'admitted' WHERE id = $1::uuid`, queued.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: cap" {
		t.Fatalf("direct UPDATE queued->admitted at cap = %v, want P0001 'tasks: cap'", err)
	}
}

func TestCapRunSkipsCounterUpdates(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	task := openRunTask(t, store, ownerAccess, "Counter update skips cap_run")
	run1, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || run1.State != domain.RunAdmitted {
		t.Fatalf("run1 = %+v %v", run1, err)
	}
	run2, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || run2.State != domain.RunAdmitted {
		t.Fatalf("run2 = %+v %v", run2, err)
	}
	run3, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
	if err != nil || run3.State != domain.RunQueued {
		t.Fatalf("run3 = %+v %v", run3, err)
	}

	probe, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Rollback(ctx) }()
	if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}

	fastCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	runnerPool := pgtest.Runner(t, owner)
	rtx, err := runnerPool.Begin(fastCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback(ctx) }()
	if _, err := rtx.Exec(fastCtx, `SELECT set_config('upmo.user_id', $1, true)`, ownerUser); err != nil {
		t.Fatal(err)
	}
	var snoozes int
	if err := rtx.QueryRow(fastCtx, `
		UPDATE tasks.runs
		SET snoozes = snoozes + 1
		WHERE id = $1::uuid AND task_id = $2::uuid
		RETURNING snoozes`, run1.ID, task.ID).Scan(&snoozes); err != nil {
		t.Fatalf("upmo_runner snooze update while admission lock held = %v", err)
	}
	if snoozes != 1 {
		t.Fatalf("snoozes = %d, want 1", snoozes)
	}
	if err := rtx.Commit(fastCtx); err != nil {
		t.Fatal(err)
	}
	if err := probe.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	capTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = capTx.Rollback(ctx) }()
	if _, err := capTx.Exec(ctx, `
		INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
		VALUES ($1::uuid, 2, 'queued', 'admitted', 'admit')`, run3.ID); err != nil {
		t.Fatal(err)
	}
	_, err = capTx.Exec(ctx, `UPDATE tasks.runs SET state = 'admitted' WHERE id = $1::uuid`, run3.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: cap" {
		t.Fatalf("queued->admitted at cap = %v, want P0001 'tasks: cap'", err)
	}
}

func TestAdmitAuthorizesBeforeLocking(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	manualTask := openRunTask(t, store, ownerAccess, "Viewer cannot lock")
	manualRun, err := app.Admit(ctx, store, ownerAccess, manualTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	runnerTask := openRunTask(t, store, ownerAccess, "Runner shared cannot lock")
	markTaskRunnerOwned(t, owner, runnerTask.ID)
	runnerRun, err := app.Admit(ctx, store, ownerAccess, runnerTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	probe, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Rollback(ctx) }()
	if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}

	roles := []struct {
		name   string
		userID string
		allow  string
	}{
		{name: "member", userID: otherUser, allow: otherAccess.Allow},
		{name: "manager", userID: otherUser, allow: "members:manage,settings:manage,task:view,task:edit"},
		{name: "admin", userID: adminUser, allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view"},
	}

	fastCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	for _, r := range roles {
		viewer := app.Access{
			UserID:     r.userID,
			Allow:      r.allow,
			SharedView: "{" + manualTask.ID + "}",
		}
		runnerEditor := app.Access{
			UserID:     r.userID,
			Allow:      r.allow,
			SharedView: "{" + runnerTask.ID + "}",
			SharedEdit: "{" + runnerTask.ID + "}",
		}
		if _, err := store.Admit(fastCtx, viewer, manualTask.ID, ""); !errors.Is(err, app.ErrAccess) {
			t.Fatalf("%s viewer new Admit = %v, want ErrAccess", r.name, err)
		}
		if _, err := store.Admit(fastCtx, viewer, manualTask.ID, manualRun.ID); !errors.Is(err, app.ErrAccess) {
			t.Fatalf("%s viewer existing Admit = %v, want ErrAccess", r.name, err)
		}
		if _, err := store.Admit(fastCtx, runnerEditor, runnerTask.ID, ""); !errors.Is(err, app.ErrAccess) {
			t.Fatalf("%s runner editor new Admit = %v, want ErrAccess", r.name, err)
		}
		if _, err := store.Admit(fastCtx, runnerEditor, runnerTask.ID, runnerRun.ID); !errors.Is(err, app.ErrAccess) {
			t.Fatalf("%s runner editor existing Admit = %v, want ErrAccess", r.name, err)
		}
	}

	if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, manualTask.ID); runs != 1 {
		t.Fatalf("manual task runs = %d, want 1", runs)
	}
	if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, runnerTask.ID); runs != 1 {
		t.Fatalf("runner task runs = %d, want 1", runs)
	}
}

func TestEndAuthorizesBeforeLocking(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	runnerTask := openRunTask(t, store, ownerAccess, "Runner shared end cannot lock")
	markTaskRunnerOwned(t, owner, runnerTask.ID)
	runnerRun, err := app.Admit(ctx, store, ownerAccess, runnerTask.ID, "")
	if err != nil || runnerRun.State != domain.RunAdmitted {
		t.Fatalf("setup admit = %+v %v, want admitted", runnerRun, err)
	}
	beforeEvents := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runnerRun.ID)

	probe, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Rollback(ctx) }()
	var lockedID string
	if err := probe.QueryRow(ctx, `SELECT id::text FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, runnerTask.ID).Scan(&lockedID); err != nil {
		t.Fatal(err)
	}

	roles := []struct {
		name   string
		userID string
		allow  string
	}{
		{name: "member", userID: otherUser, allow: otherAccess.Allow},
		{name: "manager", userID: otherUser, allow: "members:manage,settings:manage,task:view,task:edit"},
		{name: "admin", userID: adminUser, allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view"},
	}

	for _, r := range roles {
		runnerEditor := app.Access{
			UserID:     r.userID,
			Allow:      r.allow,
			SharedView: "{" + runnerTask.ID + "}",
			SharedEdit: "{" + runnerTask.ID + "}",
		}
		fastCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := store.End(fastCtx, runnerEditor, runnerRun.ID)
		cancel()
		if !errors.Is(err, app.ErrAccess) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s runner editor End = %v, want ErrAccess without waiting", r.name, err)
		}
	}

	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runnerRun.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.RunAdmitted) {
		t.Fatalf("runner task run state = %s, want %s", state, domain.RunAdmitted)
	}
	if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runnerRun.ID); events != beforeEvents {
		t.Fatalf("runner task run_events = %d, want %d", events, beforeEvents)
	}
}

func TestStoreAdmitRejectsMissingCaller(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "Missing caller check")

	badAccesses := []app.Access{
		{UserID: "", Allow: "task:view,task:edit", SharedView: "{" + task.ID + "}", SharedEdit: "{" + task.ID + "}"},
		{UserID: "not-a-uuid", Allow: "task:view,task:edit", SharedView: "{" + task.ID + "}", SharedEdit: "{" + task.ID + "}"},
		{UserID: otherUser, Allow: "", SharedView: "{" + task.ID + "}", SharedEdit: "{" + task.ID + "}"},
	}
	for i, bad := range badAccesses {
		if _, err := store.Admit(ctx, bad, task.ID, ""); !errors.Is(err, app.ErrAccess) {
			t.Fatalf("case %d store.Admit = %v, want ErrAccess", i, err)
		}
	}

	if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, task.ID); runs != 0 {
		t.Fatalf("runs = %d, want 0", runs)
	}
	if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events re JOIN tasks.runs r ON r.id = re.run_id WHERE r.task_id = $1::uuid`, task.ID); events != 0 {
		t.Fatalf("run_events = %d, want 0", events)
	}
	var audits int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.run'`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 0 {
		t.Fatalf("task.run audits = %d, want 0", audits)
	}
}

func TestAdmitWaitsOnAdmissionLockFirst(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new_run"
		if existing {
			name = "existing_run"
		}
		t.Run(name, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
			ctx := context.Background()

			// If existing, fill cap first so we get a queued run, then free one slot so admit transitions queued->admitted.
			var p1 app.Run
			if existing {
				priv := openRunTask(t, store, ownerAccess, "Private cap 1")
				var err error
				p1, err = app.Admit(ctx, store, ownerAccess, priv.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				priv2 := openRunTask(t, store, ownerAccess, "Private cap 2")
				if _, err := app.Admit(ctx, store, ownerAccess, priv2.ID, ""); err != nil {
					t.Fatal(err)
				}
			}

			task := openRunTask(t, store, ownerAccess, "Wait order "+name)
			var runID string
			if existing {
				queued, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
				if err != nil || queued.State != domain.RunQueued {
					t.Fatalf("setup queued = %+v %v", queued, err)
				}
				runID = queued.ID
				if _, err := app.EndRun(ctx, store, ownerAccess, p1.ID); err != nil {
					t.Fatal(err)
				}
			}

			editor := app.Access{
				UserID:     otherUser,
				Allow:      otherAccess.Allow,
				SharedView: "{" + task.ID + "}",
				SharedEdit: "{" + task.ID + "}",
			}

			probe, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = probe.Rollback(ctx) }()
			var probePID int32
			if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
				t.Fatal(err)
			}
			if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
				t.Fatal(err)
			}

			type admitResult struct {
				run app.Run
				err error
			}
			resCh := make(chan admitResult, 1)
			doneCh := make(chan struct{})
			go func() {
				r, aerr := store.Admit(ctx, editor, task.ID, runID)
				close(doneCh)
				resCh <- admitResult{run: r, err: aerr}
			}()

			waiterPID := waitUntilBlocked(t, owner, probePID, "advisory", doneCh)

			var ungrantedAdv int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = $1 AND NOT granted`, waiterPID).Scan(&ungrantedAdv); err != nil {
				t.Fatal(err)
			}
			if ungrantedAdv != 1 {
				t.Fatalf("waiting advisory locks for pid %d = %d, want 1", waiterPID, ungrantedAdv)
			}

			nowaitTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var lockedTaskID string
			if err := nowaitTx.QueryRow(ctx, `SELECT id::text FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE NOWAIT`, task.ID).Scan(&lockedTaskID); err != nil {
				_ = nowaitTx.Rollback(ctx)
				t.Fatalf("task FOR UPDATE NOWAIT while waiting on advisory lock = %v", err)
			}
			if existing {
				var lockedRunID string
				if err := nowaitTx.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE id = $1::uuid FOR UPDATE NOWAIT`, runID).Scan(&lockedRunID); err != nil {
					_ = nowaitTx.Rollback(ctx)
					t.Fatalf("run FOR UPDATE NOWAIT while waiting on advisory lock = %v", err)
				}
			}
			if err := nowaitTx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			if err := probe.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			res := <-resCh
			if res.err != nil || res.run.State != domain.RunAdmitted {
				t.Fatalf("Admit after lock release = %+v %v, want admitted", res.run, res.err)
			}
		})
	}
}

func TestAdmitAndEndInterleave(t *testing.T) {
	for _, rrSession := range []bool{false, true} {
		poolName := "read_committed_session"
		if rrSession {
			poolName = "repeatable_read_session"
		}
		t.Run(poolName, func(t *testing.T) {
			for _, order := range []string{"admit_then_end", "end_then_admit", "concurrent_race"} {
				t.Run(order, func(t *testing.T) {
					owner := up(t)
					ctx := context.Background()
					appPool := pgtest.App(t, owner)
					if rrSession {
						if err := brainops.MigrateAll(ctx, owner); err != nil {
							t.Fatal(err)
						}
						appPool = repeatableReadAppPool(t, owner)
					}
					store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}

					// Create a queued run while cap is full, then free a slot so Admit wants to transition queued->admitted.
					p1 := openRunTask(t, store, ownerAccess, "Cap 1")
					r1, err := app.Admit(ctx, store, ownerAccess, p1.ID, "")
					if err != nil {
						t.Fatal(err)
					}
					p2 := openRunTask(t, store, ownerAccess, "Cap 2")
					if _, err := app.Admit(ctx, store, ownerAccess, p2.ID, ""); err != nil {
						t.Fatal(err)
					}
					task := openRunTask(t, store, ownerAccess, "Interleave "+order)
					queued, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
					if err != nil || queued.State != domain.RunQueued {
						t.Fatalf("setup queued = %+v %v", queued, err)
					}
					if _, err := app.EndRun(ctx, store, ownerAccess, r1.ID); err != nil {
						t.Fatal(err)
					}

					probe, err := owner.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = probe.Rollback(ctx) }()
					var probePID int32
					if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
						t.Fatal(err)
					}
					// Postgres does not wake row-lock waiters in FIFO order, so the ordered cases stage
					// on a lock only one side takes: the run row (Admit holds the task row first) or the
					// owner admission lock (End never takes it).
					switch order {
					case "admit_then_end":
						if _, err := probe.Exec(ctx, `SELECT id FROM tasks.runs WHERE id = $1::uuid FOR UPDATE`, queued.ID); err != nil {
							t.Fatal(err)
						}
					case "end_then_admit":
						if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
							t.Fatal(err)
						}
					default:
						if _, err := probe.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, task.ID); err != nil {
							t.Fatal(err)
						}
					}

					type runRes struct {
						run app.Run
						err error
					}
					admitRes := make(chan runRes, 1)
					admitDone := make(chan struct{})
					endRes := make(chan runRes, 1)
					endDone := make(chan struct{})

					startAdmit := func() {
						go func() {
							r, aerr := store.Admit(ctx, ownerAccess, task.ID, queued.ID)
							close(admitDone)
							admitRes <- runRes{run: r, err: aerr}
						}()
					}
					startEnd := func() {
						go func() {
							r, eerr := store.End(ctx, ownerAccess, queued.ID)
							close(endDone)
							endRes <- runRes{run: r, err: eerr}
						}()
					}

					var ar, er runRes
					switch order {
					case "admit_then_end":
						// Admit holds the task row and waits on the run row; End then waits on Admit.
						startAdmit()
						admitPID := waitUntilBlocked(t, owner, probePID, "", admitDone)
						startEnd()
						waitUntilBlocked(t, owner, admitPID, "", endDone)
						if err := probe.Rollback(ctx); err != nil {
							t.Fatal(err)
						}
						ar = <-admitRes
						er = <-endRes
					case "end_then_admit":
						// Admit waits on the admission lock before it reads or locks the task row.
						startAdmit()
						waitUntilBlocked(t, owner, probePID, "advisory", admitDone)
						r, eerr := store.End(ctx, ownerAccess, queued.ID)
						er = runRes{run: r, err: eerr}
						select {
						case <-admitDone:
							t.Fatal("Admit finished before the admission lock was released")
						default:
						}
						if err := probe.Rollback(ctx); err != nil {
							t.Fatal(err)
						}
						ar = <-admitRes
					default:
						// Both wait on the task row and race when probe commits.
						startAdmit()
						waitUntilBlocked(t, owner, probePID, "", admitDone)
						startEnd()
						waitUntilBlockedCount(t, owner, probePID, 2, endDone)
						if _, err := probe.Exec(ctx, `UPDATE tasks.tasks SET goal = goal WHERE id = $1::uuid`, task.ID); err != nil {
							t.Fatal(err)
						}
						if err := probe.Commit(ctx); err != nil {
							t.Fatal(err)
						}
						ar = <-admitRes
						er = <-endRes
					}

					var pgErr *pgconn.PgError
					if errors.As(ar.err, &pgErr) && pgErr.Code == "40P01" {
						t.Fatalf("Admit hit deadlock 40P01: %v", ar.err)
					}
					if errors.As(er.err, &pgErr) && pgErr.Code == "40P01" {
						t.Fatalf("End hit deadlock 40P01: %v", er.err)
					}
					if er.err != nil || er.run.State != domain.RunEnded {
						t.Fatalf("End = %+v %v, want ended", er.run, er.err)
					}
					wantFrom := domain.RunQueued
					wantEvents := 2
					// In the race either side may win; Admit's error decides which outcome to pin.
					if order == "admit_then_end" || (order == "concurrent_race" && ar.err == nil) {
						wantFrom = domain.RunAdmitted
						wantEvents = 3
						if ar.err != nil || ar.run.State != domain.RunAdmitted {
							t.Fatalf("Admit = %+v %v, want admitted", ar.run, ar.err)
						}
					} else if !errors.Is(ar.err, domain.ErrTerminal) {
						t.Fatalf("Admit after End = %+v %v, want ErrTerminal", ar.run, ar.err)
					}

					var events int
					if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queued.ID).Scan(&events); err != nil {
						t.Fatal(err)
					}
					if events != wantEvents {
						t.Fatalf("run_events count = %d, want %d", events, wantEvents)
					}
					var fromState, toState, input string
					if wantEvents == 3 {
						if err := owner.QueryRow(ctx, `
							SELECT from_state, to_state, input
							FROM tasks.run_events
							WHERE run_id = $1::uuid AND seq = 2`, queued.ID).Scan(&fromState, &toState, &input); err != nil {
							t.Fatal(err)
						}
						if fromState != string(domain.RunQueued) || toState != string(domain.RunAdmitted) || input != string(domain.RunAdmit) {
							t.Fatalf("admit event = %s->%s (%s), want queued->admitted (admit)", fromState, toState, input)
						}
					}
					if err := owner.QueryRow(ctx, `
						SELECT from_state, to_state, input
						FROM tasks.run_events
						WHERE run_id = $1::uuid AND seq = $2`, queued.ID, wantEvents).Scan(&fromState, &toState, &input); err != nil {
						t.Fatal(err)
					}
					if fromState != string(wantFrom) || toState != string(domain.RunEnded) || input != string(domain.RunEnd) {
						t.Fatalf("end event = %s->%s (%s), want %s->ended (end)", fromState, toState, input, wantFrom)
					}

					var finalState string
					if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, queued.ID).Scan(&finalState); err != nil {
						t.Fatal(err)
					}
					if finalState != string(domain.RunEnded) {
						t.Fatalf("final run state = %s, want ended", finalState)
					}
				})
			}
		})
	}
}

func TestAdmitWithWorkerSettleAndSnooze(t *testing.T) {
	t.Run("settle", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		ctx := context.Background()

		task := reach(t, store, "Runner settle interleave", domain.Working)
		markTaskRunnerOwned(t, owner, task.ID)
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		asRole(t, owner, "upmo_runner", ownerAccess, true, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET reserved = 400000 WHERE id = $1::uuid`, task.ID); err != nil {
				t.Fatal(err)
			}
		})

		probe, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Rollback(ctx) }()
		var probePID int32
		if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
			t.Fatal(err)
		}
		var lockedRun string
		if err := probe.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE id = $1::uuid FOR UPDATE`, run.ID).Scan(&lockedRun); err != nil {
			t.Fatal(err)
		}

		settleErr := make(chan error, 1)
		settleDone := make(chan struct{})
		go func() {
			serr := settleViaRunnerTx(ctx, store, task.ID, run.ID, claim.Token, 250_000, 1, 0)
			close(settleDone)
			settleErr <- serr
		}()

		settlePID := waitUntilBlocked(t, owner, probePID, "", settleDone)

		admitErr := make(chan error, 1)
		admitDone := make(chan struct{})
		go func() {
			_, aerr := store.Admit(ctx, ownerAccess, task.ID, "")
			close(admitDone)
			admitErr <- aerr
		}()

		waitUntilBlocked(t, owner, settlePID, "", admitDone)

		if err := probe.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		if err := <-settleErr; err != nil {
			t.Fatalf("SettleTx = %v, want nil (no 40P01)", err)
		}
		if err := <-admitErr; err != nil {
			t.Fatalf("Admit = %v, want nil (no 40P01)", err)
		}
	})

	t.Run("snooze", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		ctx := context.Background()

		task := reach(t, store, "Runner snooze interleave", domain.Working)
		markTaskRunnerOwned(t, owner, task.ID)
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}

		probe, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Rollback(ctx) }()
		var probePID int32
		if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
			t.Fatal(err)
		}
		var lockedRun string
		if err := probe.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE id = $1::uuid FOR UPDATE`, run.ID).Scan(&lockedRun); err != nil {
			t.Fatal(err)
		}

		snoozeErr := make(chan error, 1)
		snoozeDone := make(chan struct{})
		go func() {
			_, serr := store.RecordSnooze(ctx, ownerAccess, task.ID, run.ID, claim.Token, true)
			close(snoozeDone)
			snoozeErr <- serr
		}()

		snoozePID := waitUntilBlocked(t, owner, probePID, "", snoozeDone)

		admitErr := make(chan error, 1)
		admitDone := make(chan struct{})
		go func() {
			_, aerr := store.Admit(ctx, ownerAccess, task.ID, "")
			close(admitDone)
			admitErr <- aerr
		}()

		waitUntilBlocked(t, owner, snoozePID, "", admitDone)

		if err := probe.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		if err := <-snoozeErr; err != nil {
			t.Fatalf("RecordSnooze = %v, want nil (no 40P01)", err)
		}
		if err := <-admitErr; err != nil {
			t.Fatalf("Admit = %v, want nil (no 40P01)", err)
		}
	})
}

func TestAdmissionKeyNotSharedWithMemory(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	task := openRunTask(t, store, ownerAccess, "Separate lock namespace")

	probe, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Rollback(ctx) }()
	if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}

	fastCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	got, err := app.Admit(fastCtx, store, ownerAccess, task.ID, "")
	if err != nil || got.State != domain.RunAdmitted {
		t.Fatalf("Admit while memory key held = %+v %v, want admitted", got, err)
	}
}

func TestAdmitRecheckAfterLock(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new_run"
		if existing {
			name = "existing_run"
		}
		t.Run(name, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
			ctx := context.Background()

			task := openRunTask(t, store, ownerAccess, "Recheck after lock "+name)
			var runID string
			if existing {
				r, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				// Make it queued by filling cap? No, even queued/admitted works; use queued so step 4+5 would actually proceed if recheck dropped.
				if _, err := app.EndRun(ctx, store, ownerAccess, r.ID); err != nil {
					t.Fatal(err)
				}
				p1 := openRunTask(t, store, ownerAccess, "Cap 1 "+name)
				if _, err := app.Admit(ctx, store, ownerAccess, p1.ID, ""); err != nil {
					t.Fatal(err)
				}
				p2 := openRunTask(t, store, ownerAccess, "Cap 2 "+name)
				if _, err := app.Admit(ctx, store, ownerAccess, p2.ID, ""); err != nil {
					t.Fatal(err)
				}
				q, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				runID = q.ID
			}

			editor := app.Access{
				UserID:     otherUser,
				Allow:      otherAccess.Allow,
				SharedView: "{" + task.ID + "}",
				SharedEdit: "{" + task.ID + "}",
			}

			probe, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = probe.Rollback(ctx) }()
			var probePID int32
			if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
				t.Fatal(err)
			}
			if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
				t.Fatal(err)
			}

			type admitResult struct {
				run app.Run
				err error
			}
			resCh := make(chan admitResult, 1)
			doneCh := make(chan struct{})
			go func() {
				r, aerr := store.Admit(ctx, editor, task.ID, runID)
				close(doneCh)
				resCh <- admitResult{run: r, err: aerr}
			}()

			waitUntilBlocked(t, owner, probePID, "advisory", doneCh)

			if _, err := probe.Exec(ctx, `UPDATE tasks.tasks SET runner_owned = true WHERE id = $1::uuid`, task.ID); err != nil {
				t.Fatal(err)
			}
			if err := probe.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			res := <-resCh
			if !errors.Is(res.err, app.ErrAccess) {
				t.Fatalf("Admit after task became runner_owned = %+v %v, want ErrAccess", res.run, res.err)
			}

			var wantRuns int64
			if existing {
				wantRuns = 2
			}
			if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, task.ID); runs != wantRuns {
				t.Fatalf("runs count = %d, want %d", runs, wantRuns)
			}
		})
	}

	t.Run("existing_run_moved", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		ctx := context.Background()

		task1 := openRunTask(t, store, ownerAccess, "Recheck moved from")
		task2 := openRunTask(t, store, ownerAccess, "Recheck moved to")
		p1 := openRunTask(t, store, ownerAccess, "Cap 1 moved")
		r1, err := app.Admit(ctx, store, ownerAccess, p1.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		p2 := openRunTask(t, store, ownerAccess, "Cap 2 moved")
		if _, err := app.Admit(ctx, store, ownerAccess, p2.ID, ""); err != nil {
			t.Fatal(err)
		}
		queued, err := app.Admit(ctx, store, ownerAccess, task1.ID, "")
		if err != nil || queued.State != domain.RunQueued {
			t.Fatalf("setup queued = %+v %v", queued, err)
		}
		if _, err := app.EndRun(ctx, store, ownerAccess, r1.ID); err != nil {
			t.Fatal(err)
		}

		beforeEvents := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queued.ID)
		beforeAudits := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1`, queued.ID)

		editor := app.Access{
			UserID:     otherUser,
			Allow:      otherAccess.Allow,
			SharedView: "{" + task1.ID + "," + task2.ID + "}",
			SharedEdit: "{" + task1.ID + "," + task2.ID + "}",
		}

		probe, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Rollback(ctx) }()
		var probePID int32
		if err := probe.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&probePID); err != nil {
			t.Fatal(err)
		}
		if _, err := probe.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
			t.Fatal(err)
		}

		type admitResult struct {
			run app.Run
			err error
		}
		resCh := make(chan admitResult, 1)
		doneCh := make(chan struct{})
		go func() {
			r, aerr := store.Admit(ctx, editor, task1.ID, queued.ID)
			close(doneCh)
			resCh <- admitResult{run: r, err: aerr}
		}()

		waitUntilBlocked(t, owner, probePID, "advisory", doneCh)

		if _, err := probe.Exec(ctx, `UPDATE tasks.runs SET task_id = $2::uuid WHERE id = $1::uuid`, queued.ID, task2.ID); err != nil {
			t.Fatal(err)
		}
		if err := probe.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		res := <-resCh
		if !errors.Is(res.err, app.ErrGone) {
			t.Fatalf("Admit after run moved = %+v %v, want ErrGone", res.run, res.err)
		}
		if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queued.ID); events != beforeEvents {
			t.Fatalf("run_events = %d, want %d", events, beforeEvents)
		}
		if audits := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1`, queued.ID); audits != beforeAudits {
			t.Fatalf("audits = %d, want %d", audits, beforeAudits)
		}
		var state, taskID string
		if err := owner.QueryRow(ctx, `SELECT state, task_id::text FROM tasks.runs WHERE id = $1::uuid`, queued.ID).Scan(&state, &taskID); err != nil {
			t.Fatal(err)
		}
		if state != string(domain.RunQueued) || taskID != task2.ID {
			t.Fatalf("run state/task = %s/%s, want queued/%s", state, taskID, task2.ID)
		}
	})
}

func TestAdmitRejectsRunOfOtherTask(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	taskA := openRunTask(t, store, ownerAccess, "Task A")
	taskB := openRunTask(t, store, ownerAccess, "Task B")

	// Fill cap so taskB gets a queued run, then end one filler so taskB's run can be admitted with upper-case UUID.
	p1 := openRunTask(t, store, ownerAccess, "Filler 1")
	r1, err := app.Admit(ctx, store, ownerAccess, p1.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	p2 := openRunTask(t, store, ownerAccess, "Filler 2")
	if _, err := app.Admit(ctx, store, ownerAccess, p2.ID, ""); err != nil {
		t.Fatal(err)
	}
	runB, err := app.Admit(ctx, store, ownerAccess, taskB.ID, "")
	if err != nil || runB.State != domain.RunQueued {
		t.Fatalf("runB = %+v %v", runB, err)
	}
	if _, err := app.EndRun(ctx, store, ownerAccess, r1.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Admit(ctx, ownerAccess, taskA.ID, runB.ID); !errors.Is(err, app.ErrRun) {
		t.Fatalf("Admit(taskA, runOfTaskB) = %v, want ErrRun", err)
	}
	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runB.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(domain.RunQueued) {
		t.Fatalf("runB state after mismatch = %s, want queued", state)
	}

	got, err := store.Admit(ctx, ownerAccess, strings.ToUpper(taskB.ID), runB.ID)
	if err != nil || got.ID != runB.ID || got.State != domain.RunAdmitted {
		t.Fatalf("Admit(upper(taskB), runB) = %+v %v, want admitted", got, err)
	}
}

func TestOwnerCountNotCallerCount(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	// Editor fills its own cap (2 admitted runs).
	editorCreate := app.Access{UserID: otherUser, Allow: "task:create,task:view,task:edit"}
	for _, goal := range []string{"Editor own 1", "Editor own 2"} {
		editorTask := openRunTask(t, store, editorCreate, goal)
		r, err := app.Admit(ctx, store, editorCreate, editorTask.ID, "")
		if err != nil || r.State != domain.RunAdmitted {
			t.Fatalf("editor own admit = %+v %v", r, err)
		}
	}

	// Owner has room (0 admitted runs) on sharedTask.
	sharedTask := openRunTask(t, store, ownerAccess, "Owner has room")
	editor := app.Access{
		UserID:     otherUser,
		Allow:      otherAccess.Allow,
		SharedView: "{" + sharedTask.ID + "}",
		SharedEdit: "{" + sharedTask.ID + "}",
	}

	gotNew, err := app.Admit(ctx, store, editor, sharedTask.ID, "")
	if err != nil || gotNew.State != domain.RunAdmitted {
		t.Fatalf("editor new Admit when owner has room = %+v %v, want admitted", gotNew, err)
	}

	// Also verify existing queued run when owner has room (now owner has 1 admitted run, room for 1 more).
	p1 := openRunTask(t, store, ownerAccess, "Temp cap")
	rTemp, err := app.Admit(ctx, store, ownerAccess, p1.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := app.Admit(ctx, store, ownerAccess, sharedTask.ID, "")
	if err != nil || queued.State != domain.RunQueued {
		t.Fatalf("setup queued = %+v %v", queued, err)
	}
	if _, err := app.EndRun(ctx, store, ownerAccess, rTemp.ID); err != nil {
		t.Fatal(err)
	}

	gotExisting, err := app.Admit(ctx, store, editor, sharedTask.ID, queued.ID)
	if err != nil || gotExisting.State != domain.RunAdmitted {
		t.Fatalf("editor existing Admit when owner has room = %+v %v, want admitted", gotExisting, err)
	}
}

func TestOtherP0001FailsTheCall(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new_run"
		if existing {
			name = "existing_run"
		}
		t.Run(name, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
			ctx := context.Background()
			task := openRunTask(t, store, ownerAccess, "Other P0001 "+name)

			var queuedID string
			if existing {
				p1 := openRunTask(t, store, ownerAccess, "Cap 1 "+name)
				r1, err := app.Admit(ctx, store, ownerAccess, p1.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				p2 := openRunTask(t, store, ownerAccess, "Cap 2 "+name)
				if _, err := app.Admit(ctx, store, ownerAccess, p2.ID, ""); err != nil {
					t.Fatal(err)
				}
				q, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
				if err != nil {
					t.Fatal(err)
				}
				queuedID = q.ID
				if _, err := app.EndRun(ctx, store, ownerAccess, r1.ID); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := owner.Exec(ctx, `
				CREATE FUNCTION tasks.test_other_p0001() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					IF NEW.state = 'admitted' THEN
						RAISE EXCEPTION 'tasks: other';
					END IF;
					RETURN NEW;
				END;
				$$;
				CREATE TRIGGER test_other_p0001_trg
					BEFORE INSERT OR UPDATE ON tasks.runs
					FOR EACH ROW EXECUTE FUNCTION tasks.test_other_p0001();`); err != nil {
				t.Fatal(err)
			}

			_, err := app.Admit(ctx, store, ownerAccess, task.ID, queuedID)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: other" {
				t.Fatalf("Admit with tasks: other = %v, want P0001 'tasks: other'", err)
			}

			if !existing {
				if runs := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, task.ID); runs != 0 {
					t.Fatalf("runs committed = %d, want 0", runs)
				}
			} else {
				var state string
				if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, queuedID).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state != string(domain.RunQueued) {
					t.Fatalf("run state after failure = %s, want queued", state)
				}
				if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queuedID); events != 1 {
					t.Fatalf("run_events = %d, want 1", events)
				}
			}
		})
	}
}

func TestCappedRetryWritesNothing(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	priv1 := openRunTask(t, store, ownerAccess, "Priv 1")
	r1, err := app.Admit(ctx, store, ownerAccess, priv1.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	priv2 := openRunTask(t, store, ownerAccess, "Priv 2")
	if _, err := app.Admit(ctx, store, ownerAccess, priv2.ID, ""); err != nil {
		t.Fatal(err)
	}

	shared := openRunTask(t, store, ownerAccess, "Shared retry")
	queued, err := app.Admit(ctx, store, ownerAccess, shared.ID, "")
	if err != nil || queued.State != domain.RunQueued {
		t.Fatalf("setup queued = %+v %v", queued, err)
	}
	editor := app.Access{
		UserID:     otherUser,
		Allow:      otherAccess.Allow,
		SharedView: "{" + shared.ID + "}",
		SharedEdit: "{" + shared.ID + "}",
	}

	retry, err := app.Admit(ctx, store, editor, shared.ID, queued.ID)
	if err != nil || retry.State != domain.RunQueued {
		t.Fatalf("capped retry = %+v %v, want queued", retry, err)
	}
	if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queued.ID); events != 1 {
		t.Fatalf("run_events after capped retry = %d, want 1", events)
	}
	var audits int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1`, queued.ID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("audits after capped retry = %d, want 1", audits)
	}

	if _, err := app.EndRun(ctx, store, ownerAccess, r1.ID); err != nil {
		t.Fatal(err)
	}

	admitted, err := app.Admit(ctx, store, editor, shared.ID, queued.ID)
	if err != nil || admitted.State != domain.RunAdmitted {
		t.Fatalf("retry after end = %+v %v, want admitted", admitted, err)
	}
	if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queued.ID); events != 2 {
		t.Fatalf("run_events after admit = %d, want 2", events)
	}
	var fromState, toState, input string
	if err := owner.QueryRow(ctx, `
		SELECT from_state, to_state, input
		FROM tasks.run_events
		WHERE run_id = $1::uuid AND seq = 2`, queued.ID).Scan(&fromState, &toState, &input); err != nil {
		t.Fatal(err)
	}
	if fromState != string(domain.RunQueued) || toState != string(domain.RunAdmitted) || input != string(domain.RunAdmit) {
		t.Fatalf("seq 2 event = %s->%s (%s), want queued->admitted (admit)", fromState, toState, input)
	}

	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1`, queued.ID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 2 {
		t.Fatalf("audits after admit = %d, want 2", audits)
	}
	var auditFrom, auditTo string
	if err := owner.QueryRow(ctx, `
		SELECT changes->'values'->'state'->>'from', changes->'values'->'state'->>'to'
		FROM audit.pending
		WHERE action = 'task.run' AND target_id = $1
		ORDER BY id DESC LIMIT 1`, queued.ID).Scan(&auditFrom, &auditTo); err != nil {
		t.Fatal(err)
	}
	if auditFrom != string(domain.RunQueued) || auditTo != string(domain.RunAdmitted) {
		t.Fatalf("new audit = %s->%s, want queued->admitted", auditFrom, auditTo)
	}
}

func TestRunnerOwnedRunsRefuseNonOwnerSQL(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	// Create a queued run on a runner-owned task while owner is below cap.
	p1 := openRunTask(t, store, ownerAccess, "Cap 1")
	r1, err := app.Admit(ctx, store, ownerAccess, p1.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	p2 := openRunTask(t, store, ownerAccess, "Cap 2")
	if _, err := app.Admit(ctx, store, ownerAccess, p2.ID, ""); err != nil {
		t.Fatal(err)
	}
	runnerTask := openRunTask(t, store, ownerAccess, "Runner owned SQL boundary")
	markTaskRunnerOwned(t, owner, runnerTask.ID)
	queuedRun, err := app.Admit(ctx, store, ownerAccess, runnerTask.ID, "")
	if err != nil || queuedRun.State != domain.RunQueued {
		t.Fatalf("setup queued = %+v %v", queuedRun, err)
	}
	if _, err := app.EndRun(ctx, store, ownerAccess, r1.ID); err != nil {
		t.Fatal(err)
	}

	roles := []struct {
		name   string
		userID string
		allow  string
	}{
		{name: "member", userID: otherUser, allow: otherAccess.Allow},
		{name: "manager", userID: otherUser, allow: "members:manage,settings:manage,task:view,task:edit"},
		{name: "admin", userID: adminUser, allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view"},
	}

	beforeEvents := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queuedRun.ID)

	for _, tc := range roles {
		t.Run(tc.name, func(t *testing.T) {
			editor := app.Access{
				UserID:     tc.userID,
				Allow:      tc.allow,
				SharedView: "{" + runnerTask.ID + "}",
				SharedEdit: "{" + runnerTask.ID + "}",
			}

			asRole(t, owner, "upmo_app", editor, false, func(tx pgx.Tx) {
				var seen int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks.runs WHERE id = $1::uuid`, queuedRun.ID).Scan(&seen); err != nil {
					t.Fatal(err)
				}
				if seen != 1 {
					t.Fatalf("visible runner run count = %d, want 1", seen)
				}

				_, err := tx.Exec(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued')`, runnerTask.ID)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
					t.Fatalf("direct INSERT queued = %v, want 42501", err)
				}
			})

			func() {
				updateTx, err := owner.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = updateTx.Rollback(ctx) }()
				if _, err := updateTx.Exec(ctx, `
					INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
					SELECT $1::uuid,
					       COALESCE((SELECT MAX(seq) FROM tasks.run_events WHERE run_id = $1::uuid), 0) + 1,
					       'queued', 'admitted', 'admit'`, queuedRun.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := updateTx.Exec(ctx, `SET LOCAL ROLE upmo_app`); err != nil {
					t.Fatal(err)
				}
				if _, err := updateTx.Exec(ctx, `
					SELECT set_config('upmo.user_id', $1, true),
					       set_config('upmo.allow', $2, true),
					       set_config('upmo.teams', '{}', true),
					       set_config('upmo.shared_view', $3, true),
					       set_config('upmo.shared_edit', $4, true)`,
					editor.UserID, editor.Allow, arrayLiteral(editor.SharedView), arrayLiteral(editor.SharedEdit)); err != nil {
					t.Fatal(err)
				}
				tag, err := updateTx.Exec(ctx, `UPDATE tasks.runs SET state = 'admitted' WHERE id = $1::uuid`, queuedRun.ID)
				if err != nil || tag.RowsAffected() != 0 {
					t.Fatalf("direct UPDATE queued->admitted = rows:%d err:%v, want 0 rows nil err", tag.RowsAffected(), err)
				}
			}()

			eventTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = eventTx.Rollback(ctx) }()
			if _, err := eventTx.Exec(ctx, `SET LOCAL ROLE upmo_app`); err != nil {
				t.Fatal(err)
			}
			if _, err := eventTx.Exec(ctx, `
				SELECT set_config('upmo.user_id', $1, true),
				       set_config('upmo.allow', $2, true),
				       set_config('upmo.teams', '{}', true),
				       set_config('upmo.shared_view', $3, true),
				       set_config('upmo.shared_edit', $4, true)`,
				editor.UserID, editor.Allow, arrayLiteral(editor.SharedView), arrayLiteral(editor.SharedEdit)); err != nil {
				t.Fatal(err)
			}
			_, insertErr := eventTx.Exec(ctx, `
				INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
				SELECT $1::uuid,
				       COALESCE((SELECT MAX(seq) FROM tasks.run_events WHERE run_id = $1::uuid), 0) + 1,
				       'queued', 'admitted', 'admit'`, queuedRun.ID)
			commitErr := eventTx.Commit(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(insertErr, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("direct INSERT run_events = %v (commitErr=%v), want 42501", insertErr, commitErr)
			}
			if events := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, queuedRun.ID); events != beforeEvents {
				t.Fatalf("run_events count = %d, want %d", events, beforeEvents)
			}

			if _, err := store.Admit(ctx, editor, runnerTask.ID, ""); !errors.Is(err, app.ErrAccess) {
				t.Fatalf("store.Admit new = %v, want ErrAccess", err)
			}
			if _, err := store.Admit(ctx, editor, runnerTask.ID, queuedRun.ID); !errors.Is(err, app.ErrAccess) {
				t.Fatalf("store.Admit existing = %v, want ErrAccess", err)
			}
			if _, err := store.End(ctx, editor, queuedRun.ID); !errors.Is(err, app.ErrAccess) {
				t.Fatalf("store.End = %v, want ErrAccess", err)
			}
		})
	}

	var finalState string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, queuedRun.ID).Scan(&finalState); err != nil {
		t.Fatal(err)
	}
	if finalState != string(domain.RunQueued) {
		t.Fatalf("runner run state = %s, want queued", finalState)
	}
}

func TestSharedEditorSeesOnlyVisibleRuns(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	for _, goal := range []string{"Private 1", "Private 2"} {
		priv := openRunTask(t, store, ownerAccess, goal)
		r, err := app.Admit(ctx, store, ownerAccess, priv.ID, "")
		if err != nil || r.State != domain.RunAdmitted {
			t.Fatalf("owner private admit %s = %+v %v", goal, r, err)
		}
	}

	shared := openRunTask(t, store, ownerAccess, "Shared visible task")
	editor := app.Access{
		UserID:     otherUser,
		Allow:      otherAccess.Allow,
		SharedView: "{" + shared.ID + "}",
		SharedEdit: "{" + shared.ID + "}",
	}
	sharedRun, err := app.Admit(ctx, store, editor, shared.ID, "")
	if err != nil || sharedRun.State != domain.RunQueued {
		t.Fatalf("editor admit = %+v %v, want queued", sharedRun, err)
	}

	asRole(t, owner, "upmo_app", editor, false, func(tx pgx.Tx) {
		rows, err := tx.Query(ctx, `SELECT id::text FROM tasks.runs ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != sharedRun.ID {
			t.Fatalf("visible runs = %v, want [%s]", ids, sharedRun.ID)
		}
	})
}

func waitUntilBlocked(t *testing.T, owner *pgxpool.Pool, holderPID int32, waitEvent string, done <-chan struct{}) int32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		select {
		case <-done:
			t.Fatalf("operation finished before blocking on holder pid %d (wait_event=%q)", holderPID, waitEvent)
		default:
		}
		var blockedPID int32
		err := owner.QueryRow(ctx, `
			SELECT a.pid
			FROM pg_stat_activity a
			JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
			WHERE a.datname = current_database()
			  AND a.pid <> pg_backend_pid()
			  AND a.wait_event_type = 'Lock'
			  AND ($2 = '' OR a.wait_event = $2)
			  AND $1 = ANY(pg_blocking_pids(a.pid))
			LIMIT 1`, holderPID, waitEvent).Scan(&blockedPID)
		if err == nil {
			return blockedPID
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("waitUntilBlocked: %v", err)
		}
		runtime.Gosched()
	}
}

func waitUntilBlockedCount(t *testing.T, owner *pgxpool.Pool, holderPID int32, want int, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		select {
		case <-done:
			t.Fatalf("second operation finished before blocking on holder pid %d", holderPID)
		default:
		}
		var blocked int
		if err := owner.QueryRow(ctx, `
			WITH RECURSIVE blocked(pid) AS (
				SELECT a.pid
				FROM pg_stat_activity a
				JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
				WHERE a.datname = current_database()
				  AND a.pid <> pg_backend_pid()
				  AND a.wait_event_type = 'Lock'
				  AND $1 = ANY(pg_blocking_pids(a.pid))
				UNION
				SELECT a.pid
				FROM pg_stat_activity a
				JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
				JOIN blocked b ON b.pid = ANY(pg_blocking_pids(a.pid))
				WHERE a.datname = current_database()
				  AND a.pid <> pg_backend_pid()
				  AND a.wait_event_type = 'Lock'
			)
			SELECT count(*) FROM blocked`, holderPID).Scan(&blocked); err != nil {
			t.Fatalf("waitUntilBlockedCount: %v", err)
		}
		if blocked >= want {
			return
		}
		runtime.Gosched()
	}
}

func openRunTask(t *testing.T, store postgres.Store, access app.Access, goal string) app.Task {
	t.Helper()
	task, err := app.ApplyTransition(
		context.Background(),
		store,
		access,
		"",
		domain.Input{Kind: domain.Open, Goal: goal},
	)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func advanceRunTask(
	t *testing.T,
	store postgres.Store,
	access app.Access,
	taskID string,
	input domain.Input,
	want domain.Status,
) (app.Task, error) {
	t.Helper()
	task, err := app.ApplyTransition(context.Background(), store, access, taskID, input)
	if err != nil || task.Status != want {
		t.Fatalf("advance to %s = %+v %v", want, task, err)
	}
	return task, err
}
