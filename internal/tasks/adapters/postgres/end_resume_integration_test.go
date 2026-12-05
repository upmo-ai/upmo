//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks"
	httpapi "github.com/upmo-ai/upmo/internal/tasks/adapters/http"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func mountTaskAuditServer(t *testing.T, store postgres.Store, appPool *pgxpool.Pool, people map[string]app.Access) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	tasks.Handler{
		StepUp: func(*http.Request) bool { return true },
		Book:   store,
		List:   store,
		View:   store,
		Access: func(r *http.Request) (app.Access, bool) {
			access, ok := people[r.Header.Get("X-As")]
			if ok {
				audit.WithActor(r.Context(), audit.Actor{
					Type:           "user",
					ID:             access.UserID,
					CredentialType: "session",
				})
			}
			return access, ok
		},
	}.Mount(mux, nil)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, log)(mux)
}

func postTaskAction(h http.Handler, as, method, path string) (int, []byte) {
	req := httptest.NewRequest(method, path, nil)
	if as != "" {
		req.Header.Set("X-As", as)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func TestEndRouteAccessOrder(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}

	runnerTask := reach(t, store, "Runner end access", domain.Working)
	markTaskRunnerOwned(t, owner, runnerTask.ID)
	runnerRun, err := app.Admit(ctx, store, ownerAccess, runnerTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	manualTask := reach(t, store, "Manual end access", domain.Working)
	manualRun, err := app.Admit(ctx, store, ownerAccess, manualTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	// Owner lacking task:edit (viewer role allow list) and shared editor / viewer / role matrix.
	runnerEditor := app.Access{
		UserID:     otherUser,
		Allow:      otherAccess.Allow,
		SharedView: "{" + runnerTask.ID + "}",
		SharedEdit: "{" + runnerTask.ID + "}",
	}
	manualViewer := app.Access{
		UserID:     otherUser,
		Allow:      "task:view",
		SharedView: "{" + manualTask.ID + "}",
	}
	ownerNoEdit := app.Access{
		UserID: ownerUser,
		Allow:  "task:view",
	}
	managerNoEdit := app.Access{
		UserID:     otherUser,
		Allow:      "members:manage,settings:manage,task:view",
		SharedView: "{" + runnerTask.ID + "}",
	}
	adminNoEdit := app.Access{
		UserID:     adminUser,
		Allow:      "task:view,members:manage,settings:manage",
		SharedView: "{" + runnerTask.ID + "}",
	}
	adminEditor := app.Access{
		UserID:     adminUser,
		Allow:      adminAccess.Allow,
		SharedView: "{" + runnerTask.ID + "}",
		SharedEdit: "{" + runnerTask.ID + "}",
	}

	people := map[string]app.Access{
		"owner":         ownerAccess,
		"stranger":      otherAccess,
		"editor":        runnerEditor,
		"manual_viewer": manualViewer,
		"owner_no_edit": ownerNoEdit,
		"member_stranger": {
			UserID: otherUser,
			Allow:  "task:view,task:edit",
		},
		"manager_unshared": {
			UserID: otherUser,
			Allow:  "members:manage,settings:manage,task:view",
		},
		"manager_shared_no_edit": managerNoEdit,
		"admin_unshared": {
			UserID: adminUser,
			Allow:  "task:view,members:manage,settings:manage",
		},
		"admin_shared_no_edit": adminNoEdit,
		"admin_editor":         adminEditor,
	}
	srv := mountTaskAuditServer(t, store, appPool, people)

	cases := []struct {
		name     string
		as       string
		taskID   string
		wantCode int
		wantErr  string
	}{
		{name: "malformed id", as: "owner", taskID: "not-a-uuid", wantCode: http.StatusBadRequest, wantErr: "the task input was refused"},
		{name: "stranger", as: "stranger", taskID: runnerTask.ID, wantCode: http.StatusNotFound, wantErr: "no such task"},
		{name: "shared editor", as: "editor", taskID: runnerTask.ID, wantCode: http.StatusForbidden, wantErr: "unauthorized"},
		{name: "viewer of manual task", as: "manual_viewer", taskID: manualTask.ID, wantCode: http.StatusForbidden, wantErr: "unauthorized"},
		{name: "owner without task:edit", as: "owner_no_edit", taskID: runnerTask.ID, wantCode: http.StatusForbidden, wantErr: "unauthorized"},
		{name: "owner of manual task", as: "owner", taskID: manualTask.ID, wantCode: http.StatusConflict, wantErr: "the task cannot take that step"},
		{name: "member unshared", as: "member_stranger", taskID: runnerTask.ID, wantCode: http.StatusNotFound, wantErr: "no such task"},
		{name: "manager unshared", as: "manager_unshared", taskID: runnerTask.ID, wantCode: http.StatusNotFound, wantErr: "no such task"},
		{name: "manager shared without edit", as: "manager_shared_no_edit", taskID: runnerTask.ID, wantCode: http.StatusForbidden, wantErr: "unauthorized"},
		{name: "admin unshared", as: "admin_unshared", taskID: runnerTask.ID, wantCode: http.StatusNotFound, wantErr: "no such task"},
		{name: "admin shared without edit", as: "admin_shared_no_edit", taskID: runnerTask.ID, wantCode: http.StatusForbidden, wantErr: "unauthorized"},
		{name: "admin shared editor", as: "admin_editor", taskID: runnerTask.ID, wantCode: http.StatusForbidden, wantErr: "unauthorized"},
	}

	beforeChatRunner := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, runnerTask.ID)
	beforeChatManual := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, manualTask.ID)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var beforeDenied int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE outcome = 'denied'`).Scan(&beforeDenied); err != nil {
				t.Fatal(err)
			}
			code, body := postTaskAction(srv, tc.as, http.MethodPost, "/api/tasks/"+tc.taskID+"/end")
			if code != tc.wantCode {
				t.Fatalf("status = %d (%s), want %d", code, body, tc.wantCode)
			}
			var got struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(body, &got); err != nil || got.Error != tc.wantErr {
				t.Fatalf("error body = %s (%v), want %q", body, err, tc.wantErr)
			}
			var afterDenied int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE outcome = 'denied'`).Scan(&afterDenied); err != nil {
				t.Fatal(err)
			}
			if tc.wantCode == http.StatusForbidden {
				if afterDenied != beforeDenied+1 {
					t.Fatalf("denied audit rows added = %d, want 1", afterDenied-beforeDenied)
				}
			} else if afterDenied != beforeDenied {
				t.Fatalf("denied audit rows added = %d, want 0", afterDenied-beforeDenied)
			}

			if gotState := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runnerRun.ID); gotState != string(domain.RunAdmitted) {
				t.Fatalf("runner run state = %q, want admitted", gotState)
			}
			if gotState := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, manualRun.ID); gotState != string(domain.RunAdmitted) {
				t.Fatalf("manual run state = %q, want admitted", gotState)
			}
			if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID) {
				t.Fatal("runner task was paused")
			}
			if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, manualTask.ID) {
				t.Fatal("manual task was paused")
			}
			if taskBool(t, owner, `SELECT pause_reason IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID) {
				t.Fatal("runner task got pause_reason")
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, runnerTask.ID); got != beforeChatRunner {
				t.Fatalf("runner chat_events = %d, want %d", got, beforeChatRunner)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, manualTask.ID); got != beforeChatManual {
				t.Fatalf("manual chat_events = %d, want %d", got, beforeChatManual)
			}
		})
	}

	// SQL direct: tasks.end_task as upmo_app with a shared editor's settings raises 'tasks: end'.
	asRole(t, owner, "upmo_app", runnerEditor, false, func(tx pgx.Tx) {
		var rid, st string
		err := tx.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.end_task($1::uuid)`, runnerTask.ID).Scan(&rid, &st)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: end" {
			t.Fatalf("direct SQL tasks.end_task as editor = %v, want P0001 'tasks: end'", err)
		}
	})
}

func TestEndTaskLifecycleAndIdempotence(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}
	srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

	t.Run("admitted run end clears claim pauses ended audits and enqueues one sweep", func(t *testing.T) {
		task := reach(t, store, "End admitted", domain.Working)
		markTaskRunnerOwned(t, owner, task.ID)
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil || run.State != domain.RunAdmitted {
			t.Fatalf("admit = %+v %v", run, err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Reserve(ctx, ownerAccess, task.ID, claim.Token, 50_000); err != nil {
			t.Fatal(err)
		}

		var beforeSweeps, beforeUpdAudit int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep'`).Scan(&beforeSweeps); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, task.ID).Scan(&beforeUpdAudit); err != nil {
			t.Fatal(err)
		}

		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code != http.StatusOK {
			t.Fatalf("end = %d %s", code, body)
		}

		if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != string(domain.RunEnded) {
			t.Fatalf("run state = %q, want ended", got)
		}
		var fromState, toState, input string
		if err := owner.QueryRow(ctx, `SELECT from_state, to_state, input FROM tasks.run_events WHERE run_id = $1::uuid AND seq = 2`, run.ID).Scan(&fromState, &toState, &input); err != nil {
			t.Fatal(err)
		}
		if fromState != "admitted" || toState != "ended" || input != "end" {
			t.Fatalf("run_events seq 2 = %s->%s (%s), want admitted->ended (end)", fromState, toState, input)
		}
		var runAuditFrom, runAuditTo string
		if err := owner.QueryRow(ctx, `
			SELECT changes->'values'->'state'->>'from', changes->'values'->'state'->>'to'
			FROM audit.pending
			WHERE action = 'task.run' AND target_id = $1
			ORDER BY id DESC LIMIT 1`, run.ID).Scan(&runAuditFrom, &runAuditTo); err != nil {
			t.Fatal(err)
		}
		if runAuditFrom != "admitted" || runAuditTo != "ended" {
			t.Fatalf("task.run audit = %s->%s, want admitted->ended", runAuditFrom, runAuditTo)
		}

		var paused bool
		var reason string
		var claimTok *string
		var lease *time.Time
		var reserved int64
		if err := owner.QueryRow(ctx, `SELECT paused, pause_reason, claim_token::text, lease_until, reserved FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(
			&paused, &reason, &claimTok, &lease, &reserved); err != nil {
			t.Fatal(err)
		}
		if !paused || reason != "ended" || claimTok != nil || lease != nil || reserved != 0 {
			t.Fatalf("task row = paused=%t reason=%q claim=%v lease=%v reserved=%d", paused, reason, claimTok, lease, reserved)
		}

		var updCount int
		var updChanges string
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, task.ID).Scan(&updCount); err != nil {
			t.Fatal(err)
		}
		if updCount != beforeUpdAudit+1 {
			t.Fatalf("task.update audit count added = %d, want 1", updCount-beforeUpdAudit)
		}
		if err := owner.QueryRow(ctx, `SELECT changes::text FROM audit.pending WHERE action = 'task.update' AND target_id = $1 ORDER BY id DESC LIMIT 1`, task.ID).Scan(&updChanges); err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Fields []string `json:"fields"`
			Values map[string]struct {
				From any `json:"from"`
				To   any `json:"to"`
			} `json:"values"`
		}
		if err := json.Unmarshal([]byte(updChanges), &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.Values["paused"].From != false || parsed.Values["paused"].To != true ||
			parsed.Values["pause_reason"].From != nil || parsed.Values["pause_reason"].To != "ended" {
			t.Fatalf("task.update audit values = %+v, want paused false->true and pause_reason null->ended", parsed.Values)
		}

		var afterSweeps int
		var sweepUser string
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep'`).Scan(&afterSweeps); err != nil {
			t.Fatal(err)
		}
		if afterSweeps != beforeSweeps+1 {
			t.Fatalf("sweep jobs added = %d, want 1", afterSweeps-beforeSweeps)
		}
		if err := owner.QueryRow(ctx, `SELECT args->>'user_id' FROM platform.river_job WHERE kind = 'task_sweep' ORDER BY id DESC LIMIT 1`).Scan(&sweepUser); err != nil {
			t.Fatal(err)
		}
		if sweepUser != ownerUser {
			t.Fatalf("sweep user_id = %q, want %q", sweepUser, ownerUser)
		}

		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Stopped by the owner.'`, task.ID); got != 1 {
			t.Fatalf("stopped chat lines = %d, want 1", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Budget exhausted.'`, task.ID); got != 0 {
			t.Fatalf("budget chat lines = %d, want 0", got)
		}

		// Repeat End: 200, NoChange (no new audit rows, chat lines, run events, or sweep jobs).
		beforeAllAudit := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE target_id = $1`, task.ID)
		beforeRunEvents := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, run.ID)
		code2, body2 := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code2 != http.StatusOK {
			t.Fatalf("second end = %d %s", code2, body2)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE target_id = $1`, task.ID); got != beforeAllAudit {
			t.Fatalf("audit rows after repeat End = %d, want %d", got, beforeAllAudit)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, run.ID); got != beforeRunEvents {
			t.Fatalf("run_events after repeat End = %d, want %d", got, beforeRunEvents)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, task.ID); got != 1 {
			t.Fatalf("chat_events after repeat End = %d, want 1", got)
		}
		var sweepsAfterRepeat int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep'`).Scan(&sweepsAfterRepeat); err != nil {
			t.Fatal(err)
		}
		if sweepsAfterRepeat != afterSweeps {
			t.Fatalf("sweep jobs after repeat End = %d, want %d", sweepsAfterRepeat, afterSweeps)
		}

		// Free slots for next subtests.
		endRunnerRunFixture(t, owner, run.ID)
	})

	t.Run("queued-only task ends with zero sweep jobs", func(t *testing.T) {
		f1 := createRunnerWorkingTask(t, owner, store, "Filler 1")
		r1, err := app.Admit(ctx, store, ownerAccess, f1.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		f2 := createRunnerWorkingTask(t, owner, store, "Filler 2")
		r2, err := app.Admit(ctx, store, ownerAccess, f2.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		qTask := createRunnerWorkingTask(t, owner, store, "Queued only")
		qRun, err := app.Admit(ctx, store, ownerAccess, qTask.ID, "")
		if err != nil || qRun.State != domain.RunQueued {
			t.Fatalf("qRun = %+v %v, want queued", qRun, err)
		}
		defer func() {
			endRunnerRunFixture(t, owner, r1.ID)
			endRunnerRunFixture(t, owner, r2.ID)
		}()

		var beforeSweeps int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep'`).Scan(&beforeSweeps); err != nil {
			t.Fatal(err)
		}
		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+qTask.ID+"/end")
		if code != http.StatusOK {
			t.Fatalf("queued end = %d %s", code, body)
		}
		var afterSweeps int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep'`).Scan(&afterSweeps); err != nil {
			t.Fatal(err)
		}
		if afterSweeps != beforeSweeps {
			t.Fatalf("sweep jobs added for queued-only = %d, want 0", afterSweeps-beforeSweeps)
		}
		if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, qRun.ID); got != string(domain.RunEnded) {
			t.Fatalf("qRun state = %q, want ended", got)
		}
	})

	t.Run("budget-paused task switches to ended with no extra budget line", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Budget then End")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Reserve(ctx, ownerAccess, task.ID, claim.Token, domain.DefaultBudget+1); !errors.Is(err, app.ErrReserve) {
			t.Fatalf("Reserve over budget = %v, want ErrReserve", err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Budget exhausted.'`, task.ID); got != 1 {
			t.Fatalf("budget lines before End = %d, want 1", got)
		}

		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code != http.StatusOK {
			t.Fatalf("end budget-paused = %d %s", code, body)
		}
		if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != "ended" {
			t.Fatalf("pause_reason = %q, want ended", got)
		}
		if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != string(domain.RunEnded) {
			t.Fatalf("run state = %q, want ended", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Budget exhausted.'`, task.ID); got != 1 {
			t.Fatalf("budget lines after End = %d, want 1 (no extra line)", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Stopped by the owner.'`, task.ID); got != 1 {
			t.Fatalf("stopped lines after End = %d, want 1", got)
		}
	})

	t.Run("needs approval refuses 409 and raw SQL rejects wrong status and upmo_runner", func(t *testing.T) {
		task := reach(t, store, "Needs approval end", domain.NeedsApproval)
		markTaskRunnerOwned(t, owner, task.ID)

		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code != http.StatusConflict {
			t.Fatalf("end Needs approval = %d %s, want 409", code, body)
		}
		if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Needs approval task was paused")
		}
		if taskBool(t, owner, `SELECT pause_reason IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Needs approval task got pause_reason")
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, task.ID); got != 0 {
			t.Fatalf("chat_events = %d, want 0", got)
		}

		// Raw SQL tasks.end_task on Needs approval as owner raises 'tasks: end'.
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			var rid, st string
			err := tx.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.end_task($1::uuid)`, task.ID).Scan(&rid, &st)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: end" {
				t.Fatalf("raw SQL tasks.end_task on Needs approval = %v, want P0001 'tasks: end'", err)
			}
		})

		// upmo_runner has no EXECUTE on tasks.end_task -> 42501.
		asRole(t, owner, "upmo_runner", ownerAccess, false, func(tx pgx.Tx) {
			var rid, st string
			err := tx.QueryRow(ctx, `SELECT run_id::text, from_state FROM tasks.end_task($1::uuid)`, task.ID).Scan(&rid, &st)
			if sqlState(err) != "42501" {
				t.Fatalf("upmo_runner tasks.end_task = %v (code %s), want 42501", err, sqlState(err))
			}
		})
	})
}

func TestStoreEndRefusesRunnerTasks(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

	runnerTask := createRunnerWorkingTask(t, owner, store, "Store.End runner")
	runnerRun, err := app.Admit(ctx, store, ownerAccess, runnerTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runnerRun.ID)

	if _, err := store.End(ctx, ownerAccess, runnerRun.ID); !errors.Is(err, app.ErrRunnerOwned) {
		t.Fatalf("Store.End on runner task = %v, want ErrRunnerOwned", err)
	}
	if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runnerRun.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("runner run state = %q, want admitted", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.run_events WHERE run_id = $1::uuid`, runnerRun.ID); got != beforeEvents {
		t.Fatalf("runner run_events = %d, want %d", got, beforeEvents)
	}

	manualTask := reach(t, store, "Store.End manual", domain.Working)
	manualRun, err := app.Admit(ctx, store, ownerAccess, manualTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	ended, err := store.End(ctx, ownerAccess, manualRun.ID)
	if err != nil || ended.State != domain.RunEnded {
		t.Fatalf("Store.End on manual task = %+v %v, want ended", ended, err)
	}
}

func TestPauseReasonInvariantsAndNotices(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	enqStore := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

	// 1. Raw SQL as upmo_app: INSERT paused=true with pause_reason='ended' -> stored 'budget'.
	asRole(t, owner, "upmo_app", ownerAccess, true, func(tx pgx.Tx) {
		taskID := uuid.NewString()
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.tasks (id, owner_user_id, goal, status, paused, pause_reason)
			VALUES ($1::uuid, $2::uuid, 'Inserted paused', 'Working', true, 'ended')`, taskID, ownerUser); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 1, '', 'Working', 'open', 'person')`, taskID); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := tx.QueryRow(ctx, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "budget" {
			t.Fatalf("INSERT pause_reason = %q, want budget", got)
		}
	})

	// 2. upmo_app UPDATE pause_reason -> 42501; shared editor unpause of runner task -> 'tasks: pause'.
	runnerTask := createRunnerWorkingTask(t, owner, enqStore, "Fill trigger guards")
	runnerRun, err := app.Admit(ctx, enqStore, ownerAccess, runnerTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, runnerTask.ID); err != nil {
		t.Fatal(err)
	}
	if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID); got != "budget" {
		t.Fatalf("pause_reason after paused=true = %q, want budget", got)
	}

	asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
		_, err := tx.Exec(ctx, `UPDATE tasks.tasks SET pause_reason = 'ended' WHERE id = $1::uuid`, runnerTask.ID)
		if sqlState(err) != "42501" {
			t.Fatalf("upmo_app UPDATE pause_reason = %v (code %s), want 42501", err, sqlState(err))
		}
	})

	editor := app.Access{
		UserID:     otherUser,
		Allow:      otherAccess.Allow,
		SharedView: "{" + runnerTask.ID + "}",
		SharedEdit: "{" + runnerTask.ID + "}",
	}
	asRole(t, owner, "upmo_app", editor, false, func(tx pgx.Tx) {
		_, err := tx.Exec(ctx, `UPDATE tasks.tasks SET paused = false WHERE id = $1::uuid`, runnerTask.ID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: pause" {
			t.Fatalf("shared editor unpause = %v, want P0001 'tasks: pause'", err)
		}
	})

	// 3. Reserve pause -> 'budget' + "Budget exhausted."; PauseLimitRunner on unpaused -> 'limit' + own line, no "Budget exhausted.";
	//    PauseLimitRunner on 'budget'-paused -> upgrades to 'limit'; Wake clears to NULL.
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = false WHERE id = $1::uuid`, runnerTask.ID); err != nil {
		t.Fatal(err)
	}
	if got := taskBool(t, owner, `SELECT pause_reason IS NULL FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID); !got {
		t.Fatal("unpause did not clear pause_reason to NULL")
	}
	claim, err := enqStore.ClaimRun(ctx, ownerAccess, runnerTask.ID, runnerRun.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := enqStore.Reserve(ctx, ownerAccess, runnerTask.ID, claim.Token, domain.DefaultBudget+1); !errors.Is(err, app.ErrReserve) {
		t.Fatalf("Reserve = %v, want ErrReserve", err)
	}
	if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID); got != "budget" {
		t.Fatalf("Reserve pause_reason = %q, want budget", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Budget exhausted.'`, runnerTask.ID); got < 1 {
		t.Fatalf("Budget exhausted lines = %d, want >= 1", got)
	}
	// PauseLimitRunner on the 'budget'-paused task upgrades reason to 'limit'.
	if err := enqStore.PauseLimitRunner(ctx, ownerAccess, runnerTask.ID, claim.Token); err != nil {
		t.Fatalf("PauseLimitRunner on budget-paused = %v", err)
	}
	if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID); got != "limit" {
		t.Fatalf("upgraded pause_reason = %q, want limit", got)
	}

	// PauseLimitRunner on a fresh unpaused task -> 'limit', own line, no "Budget exhausted.".
	limitTask := createRunnerWorkingTask(t, owner, enqStore, "Limit pause fresh")
	limitRun, err := app.Admit(ctx, enqStore, ownerAccess, limitTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	limitClaim, err := enqStore.ClaimRun(ctx, ownerAccess, limitTask.ID, limitRun.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := enqStore.PauseLimitRunner(ctx, ownerAccess, limitTask.ID, limitClaim.Token); err != nil {
		t.Fatalf("PauseLimitRunner fresh = %v", err)
	}
	if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, limitTask.ID); got != "limit" {
		t.Fatalf("fresh limit pause_reason = %q, want limit", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Budget exhausted.'`, limitTask.ID); got != 0 {
		t.Fatalf("fresh limit Budget exhausted lines = %d, want 0", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body LIKE 'Model spend limit reached%'`, limitTask.ID); got != 1 {
		t.Fatalf("fresh limit own lines = %d, want 1", got)
	}

	// Wake clears pause_reason to NULL.
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	enqueuer, err := jobs.Open(owner, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	wakeStore := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner), Enqueuer: enqueuer}
	if err := wakeStore.Wake(ctx, ownerAccess, limitTask.ID); err != nil {
		t.Fatalf("Wake = %v", err)
	}
	if !taskBool(t, owner, `SELECT NOT paused AND pause_reason IS NULL FROM tasks.tasks WHERE id = $1::uuid`, limitTask.ID) {
		t.Fatal("Wake did not clear paused and pause_reason")
	}

	// 4. CHECK constraints with triggers bypassed (replica mode): 23514 on mismatch.
	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			name:  "paused false with pause_reason ended",
			query: `UPDATE tasks.tasks SET paused = false, pause_reason = 'ended' WHERE id = $1::uuid`,
		},
		{
			name:  "paused true with pause_reason null",
			query: `UPDATE tasks.tasks SET paused = true, pause_reason = NULL WHERE id = $1::uuid`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, tc.query, limitTask.ID)
			if sqlState(err) != "23514" {
				t.Fatalf("%s = %v (code %s), want 23514", tc.name, err, sqlState(err))
			}
		})
	}
}

func TestEndHTTPRouteAndView(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}
	srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

	t.Run("GET shows explicit null when not paused and End returns ended", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "HTTP end view")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}

		code, getBody := postTaskAction(srv, "owner", http.MethodGet, "/api/tasks/"+task.ID)
		if code != http.StatusOK {
			t.Fatalf("GET = %d %s", code, getBody)
		}
		var getJSON map[string]any
		if err := json.Unmarshal(getBody, &getJSON); err != nil {
			t.Fatal(err)
		}
		val, hasKey := getJSON["pause_reason"]
		if !hasKey || val != nil {
			t.Fatalf("GET pause_reason = (%t, %#v), want explicit null", hasKey, val)
		}

		code, endBody := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code != http.StatusOK {
			t.Fatalf("POST end = %d %s", code, endBody)
		}
		var endJSON map[string]any
		if err := json.Unmarshal(endBody, &endJSON); err != nil {
			t.Fatal(err)
		}
		if endJSON["pause_reason"] != "ended" || endJSON["run_state"] != "ended" {
			t.Fatalf("end response = pause_reason=%#v run_state=%#v, want ended/ended", endJSON["pause_reason"], endJSON["run_state"])
		}
		_ = run
	})

	t.Run("Needs approval returns 409 the task cannot take that step", func(t *testing.T) {
		task := reach(t, store, "HTTP Needs approval end", domain.NeedsApproval)
		markTaskRunnerOwned(t, owner, task.ID)

		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code != http.StatusConflict {
			t.Fatalf("status = %d %s, want 409", code, body)
		}
		var errBody struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &errBody); err != nil || errBody.Error != "the task cannot take that step" {
			t.Fatalf("error = %s (%v), want 'the task cannot take that step'", body, err)
		}
	})

	t.Run("missing store answers 404", func(t *testing.T) {
		mux := http.NewServeMux()
		httpapi.Handler{
			Access: func(*http.Request) (app.Access, bool) { return ownerAccess, true },
		}.Mount(mux, nil)
		code, _ := postTaskAction(mux, "owner", http.MethodPost, "/api/tasks/"+uuid.NewString()+"/end")
		if code != http.StatusNotFound {
			t.Fatalf("missing store end = %d, want 404", code)
		}
	})

	t.Run("refuse mappings for ErrNotRunnable ErrBusy ErrEnqueueHook", func(t *testing.T) {
		for _, tc := range []struct {
			err      error
			wantCode int
			wantMsg  string
		}{
			{err: app.ErrNotRunnable, wantCode: http.StatusConflict, wantMsg: "the task cannot take that step"},
			{err: app.ErrBusy, wantCode: http.StatusConflict, wantMsg: "the task is busy, try again"},
			{err: app.ErrEnqueueHook, wantCode: http.StatusServiceUnavailable, wantMsg: "task runner unavailable"},
		} {
			mux := http.NewServeMux()
			httpapi.Handler{
				EndBook: errEndBook{err: tc.err},
				Access:  func(*http.Request) (app.Access, bool) { return ownerAccess, true },
			}.Mount(mux, nil)
			code, body := postTaskAction(mux, "owner", http.MethodPost, "/api/tasks/"+uuid.NewString()+"/end")
			var errBody struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(body, &errBody)
			if code != tc.wantCode || errBody.Error != tc.wantMsg {
				t.Fatalf("refuse(%v) = %d %q, want %d %q", tc.err, code, errBody.Error, tc.wantCode, tc.wantMsg)
			}
		}
	})

	t.Run("EndTask builds view inside transaction before commit", func(t *testing.T) {
		// Hold a trigger-guarded pause on chat_events so a concurrent unpause queues behind EndTask's row lock,
		// committing immediately after EndTask commits. EndTask must still return pause_reason "ended".
		const lockKey int64 = 4429001
		if _, err := owner.Exec(ctx, `
			CREATE FUNCTION tasks.test_pause_before_commit() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.body = 'Stopped by the owner.' THEN
					PERFORM pg_advisory_lock(4429001);
					PERFORM pg_advisory_unlock(4429001);
				END IF;
				RETURN NEW;
			END;
			$$;
			CREATE TRIGGER test_pause_before_commit_trg
				AFTER INSERT ON tasks.chat_events
				FOR EACH ROW EXECUTE FUNCTION tasks.test_pause_before_commit();`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = owner.Exec(ctx, `
				DROP TRIGGER IF EXISTS test_pause_before_commit_trg ON tasks.chat_events;
				DROP FUNCTION IF EXISTS tasks.test_pause_before_commit();`)
		}()

		task := createRunnerWorkingTask(t, owner, store, "View before commit")
		if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}

		for iter := range 40 {
			if iter > 0 {
				if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = false WHERE id = $1::uuid`, task.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
					t.Fatal(err)
				}
			}
			holderTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var holderPID int32
			if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
				_ = holderTx.Rollback(ctx)
				t.Fatal(err)
			}
			if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
				_ = holderTx.Rollback(ctx)
				t.Fatal(err)
			}

			type endRes struct {
				code int
				body []byte
			}
			endCh := make(chan endRes, 1)
			endDone := make(chan struct{})
			go func() {
				c, b := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
				close(endDone)
				endCh <- endRes{code: c, body: b}
			}()

			endPID := waitUntilBlocked(t, owner, holderPID, "advisory", endDone)

			unpauseDone := make(chan struct{})
			unpauseErr := make(chan error, 1)
			go func() {
				defer close(unpauseDone)
				utx, uerr := owner.Begin(ctx)
				if uerr != nil {
					unpauseErr <- uerr
					return
				}
				if _, uerr = utx.Exec(ctx, `SET LOCAL synchronous_commit = off`); uerr != nil {
					_ = utx.Rollback(ctx)
					unpauseErr <- uerr
					return
				}
				if _, uerr = utx.Exec(ctx, `UPDATE tasks.tasks SET paused = false WHERE id = $1::uuid`, task.ID); uerr != nil {
					_ = utx.Rollback(ctx)
					unpauseErr <- uerr
					return
				}
				unpauseErr <- utx.Commit(ctx)
			}()
			waitUntilBlocked(t, owner, endPID, "", unpauseDone)

			if err := holderTx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if uerr := <-unpauseErr; uerr != nil {
				t.Fatalf("concurrent unpause = %v", uerr)
			}
			res := <-endCh
			if res.code != http.StatusOK {
				t.Fatalf("end = %d %s", res.code, res.body)
			}
			var endJSON map[string]any
			if err := json.Unmarshal(res.body, &endJSON); err != nil {
				t.Fatal(err)
			}
			if endJSON["pause_reason"] != "ended" {
				t.Fatalf("iter %d: end pause_reason = %#v, want ended (view read inside tx)", iter, endJSON["pause_reason"])
			}
		}
	})
}

type errEndBook struct {
	err error
}

func (e errEndBook) EndTask(context.Context, app.Access, string) (app.TaskView, error) {
	return app.TaskView{}, e.err
}
