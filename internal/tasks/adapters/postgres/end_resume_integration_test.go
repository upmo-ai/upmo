//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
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
	wakeStore := postgres.Store{
		Pool:        pgtest.App(t, owner),
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    enqueuer,
		RunnerReady: func() bool { return true },
	}
	if _, err := wakeStore.Wake(ctx, ownerAccess, limitTask.ID); err != nil {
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
		// Hold a trigger-guarded pause on chat_events so a concurrent Wake queues behind EndTask's row lock,
		// committing immediately after EndTask commits. EndTask must still return pause_reason "ended".
		workers := river.NewWorkers()
		app.AddRunWorker(workers, wakeTestRunner{})
		enq, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		wakeStore := postgres.Store{
			Pool:        appPool,
			Runner:      pgtest.Runner(t, owner),
			Enqueuer:    enq,
			RunnerReady: func() bool { return true },
		}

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
				_, uerr := wakeStore.Wake(ctx, ownerAccess, task.ID)
				unpauseErr <- uerr
			}()
			waitUntilBlocked(t, owner, endPID, "", unpauseDone)

			if err := holderTx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if uerr := <-unpauseErr; uerr != nil {
				t.Fatalf("concurrent wake = %v", uerr)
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

type errWakeBook struct {
	err error
}

func (e errWakeBook) Wake(context.Context, app.Access, string) (app.TaskView, error) {
	return app.TaskView{}, e.err
}

func openRun2Enqueuer(t *testing.T, owner *pgxpool.Pool) jobs.Enqueuer {
	t.Helper()
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	enq, err := jobs.Open(owner, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	return enq
}

func testVerifyingRunnerResume(t *testing.T) {
	for _, action := range []string{"Wake", "Fund"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Working)
			prepareVerifierFixture(t, owner, store, task, true, true)
			var calls atomic.Int32
			client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var request verifierRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 1 || !strings.Contains(request.Messages[0].Text, `<untrust source="task-result">`) {
					http.Error(w, "expected verifier request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprintf(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"verdict","name":"submit_verdict","arguments":%s}]}}`+"\n", verifierTestPass)
			}))
			t.Cleanup(closeServer)
			worker := verifierWorker(store, client)
			resolve := worker.ResolveModel
			worker.ResolveModel = func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: gateway.PlanMetered, ContextWindow: 8192, EstimateRate: 1_000_000_000_000_000}, nil
			}
			if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
				t.Fatal(err)
			}
			if !taskBool(t, owner, `SELECT status='Verifying' AND paused AND pause_reason='budget' AND spent=0 FROM tasks.tasks WHERE id=$1::uuid`, task.ID) || calls.Load() != 0 {
				t.Fatalf("verifier did not pause before the model call, gateway calls=%d", calls.Load())
			}
			worker.ResolveModel = resolve
			workers := river.NewWorkers()
			app.AddRunWorker(workers, &worker)
			riverClient, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(app.RunQueue, 1))
			if err != nil {
				t.Fatal(err)
			}
			store.Enqueuer = riverClient
			store.RunnerReady = func() bool { return true }
			if action == "Wake" {
				_, err = app.WakeTask(ctx, store, ownerAccess, task.ID)
			} else {
				err = app.Fund(ctx, store, ownerAccess, task.ID, 1)
			}
			if err != nil {
				t.Fatalf("%s Verifying: %v", action, err)
			}
			if !taskBool(t, owner, `SELECT status='Verifying' AND NOT paused AND pause_reason IS NULL FROM tasks.tasks WHERE id=$1::uuid`, task.ID) {
				t.Fatalf("%s did not unpause in Verifying", action)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind='task_run' AND args->>'run_id'=$1 AND args->>'seq'='1' AND state='available'`, run.ID); got != 1 {
				t.Fatalf("%s enqueued %d jobs for the same run and sequence, want 1", action, got)
			}
			if err := riverClient.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = riverClient.Stop(stop)
			})
			waitForTaskStatus(t, owner, task.ID, domain.Done)
			if got := calls.Load(); got != 1 {
				t.Fatalf("resumed gateway calls=%d, want 1", got)
			}
		})
	}
}

func TestResumeRouteAccessOrder(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	store := postgres.Store{
		Pool:        appPool,
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    openRun2Enqueuer(t, owner),
		RunnerReady: func() bool { return true },
	}

	runnerTask := reach(t, store, "Runner resume access", domain.Working)
	markTaskRunnerOwned(t, owner, runnerTask.ID)
	runnerRun, err := app.Admit(ctx, store, ownerAccess, runnerTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, runnerTask.ID); err != nil {
		t.Fatal(err)
	}

	manualTask := reach(t, store, "Manual resume access", domain.Working)
	manualRun, err := app.Admit(ctx, store, ownerAccess, manualTask.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, manualTask.ID); err != nil {
		t.Fatal(err)
	}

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
			code, body := postTaskAction(srv, tc.as, http.MethodPost, "/api/tasks/"+tc.taskID+"/resume")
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
			if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID) {
				t.Fatal("runner task was unpaused")
			}
			if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, manualTask.ID) {
				t.Fatal("manual task was unpaused")
			}
			if got := taskText(t, owner, `SELECT COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, runnerTask.ID); got != "budget" {
				t.Fatalf("runner pause_reason = %q, want budget", got)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, runnerTask.ID); got != beforeChatRunner {
				t.Fatalf("runner chat_events = %d, want %d", got, beforeChatRunner)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, manualTask.ID); got != beforeChatManual {
				t.Fatalf("manual chat_events = %d, want %d", got, beforeChatManual)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, runnerTask.ID); got != 0 {
				t.Fatalf("refused resume enqueued %d jobs, want 0", got)
			}
		})
	}
}

func TestClaimFencingAndNonMeteredCheck(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

	t.Run("metered CommitSettledRunnerTurn after End returns ErrFenced", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Metered fence")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Reserve(ctx, ownerAccess, task.ID, claim.Token, 10_000); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}
		turnStore := postgres.TaskTurnStore{
			Store:      store,
			Scope:      agentloop.AccessScope{UserID: ownerUser, Allow: ownerAccess.Allow, ObjectID: task.ID},
			ClaimToken: claim.Token,
		}
		_, err = turnStore.CommitSettledRunnerTurn(ctx, agentloop.TurnCommit{
			RunID:        run.ID,
			ObjectID:     task.ID,
			UserID:       ownerUser,
			SeqStart:     1,
			CostMicroUSD: 1234,
			Messages:     []agentloop.Message{{Role: agentloop.RoleAssistant, Text: "fenced"}},
		})
		if !errors.Is(err, app.ErrFenced) {
			t.Fatalf("CommitSettledRunnerTurn after End = %v, want ErrFenced", err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.turns WHERE task_id = $1::uuid`, task.ID); got != 0 {
			t.Fatalf("turns stored after ErrFenced = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.settlements WHERE task_id = $1::uuid`, task.ID); got != 0 {
			t.Fatalf("settlements from CommitSettledRunnerTurn = %d, want 0", got)
		}
		if _, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1); !errors.Is(err, app.ErrNotRunnable) {
			t.Fatalf("ClaimRun on ended run = %v, want ErrNotRunnable", err)
		}
	})

	t.Run("non-metered check stops worker before model call after End", func(t *testing.T) {
		task := createRunnerTaskWithAgent(t, owner, store, domain.Working, "Non-metered claim check")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		var modelCalls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			modelCalls.Add(1)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"ok","detail":"ok"}}]}}`)
		}))
		defer closeServer()

		claimed := make(chan struct{})
		release := make(chan struct{})
		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				close(claimed)
				<-release
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", EstimateRate: 0, ContextWindow: 8192}, nil
			},
		}

		workerErr := make(chan error, 1)
		go func() {
			workerErr <- worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		}()

		select {
		case <-claimed:
		case err := <-workerErr:
			t.Fatalf("worker exited before ResolveModel: %v", err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			close(release)
			t.Fatalf("EndTask while worker paused before model call = %v", err)
		}
		close(release)

		var snooze *river.JobSnoozeError
		if err := <-workerErr; !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("worker RunTaskTurn = %v, want JobSnooze(30s) (fenced)", err)
		}
		if got := modelCalls.Load(); got != 0 {
			t.Fatalf("model call count = %d, want 0 (CheckClaim must fence before model call)", got)
		}
	})

	t.Run("owner SQL ending runner run while claim_token set fails tasks: slot", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "SQL slot claim check")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		_ = claim

		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			VALUES ($1::uuid, 2, 'admitted', 'ended', 'end')`, run.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.runs SET state = 'ended' WHERE id = $1::uuid`, run.ID); err != nil {
			t.Fatal(err)
		}
		err = tx.Commit(ctx)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: slot" {
			t.Fatalf("commit ending run with live claim = %v, want P0001 'tasks: slot'", err)
		}
		endRunnerRunFixture(t, owner, run.ID)
	})
}

func createRunnerTaskWithAgent(t *testing.T, owner *pgxpool.Pool, store postgres.Store, status domain.Status, goal string) app.Task {
	t.Helper()
	task := reach(t, store, goal, status)
	if _, err := owner.Exec(context.Background(), `
		UPDATE tasks.tasks
		SET runner_owned = true, agent_id = $2::uuid, plan_approval = 'never', flow = 'light'
		WHERE id = $1::uuid`, task.ID, behaviorAgentID); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestDurableOrphanSettlement(t *testing.T) {
	ctx := context.Background()

	runFencedTurn := func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, initialSpent int64, cost int64) (app.Task, string) {
		t.Helper()
		task := createRunnerTaskWithAgent(t, owner, store, domain.Working, "Fenced paid turn")
		if initialSpent > 0 {
			if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET spent = $2 WHERE id = $1::uuid`, task.ID, initialSpent); err != nil {
				t.Fatal(err)
			}
		}
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}

		inModel := make(chan struct{})
		releaseModel := make(chan struct{})
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(inModel)
			<-releaseModel
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintf(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":%d,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"ok","detail":"ok"}}]}}`+"\n", cost)
		}))
		defer closeServer()

		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}

		workerErr := make(chan error, 1)
		go func() {
			workerErr <- worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		}()

		select {
		case <-inModel:
		case err := <-workerErr:
			t.Fatalf("worker exited before model call: %v", err)
		}
		var claimTok string
		if err := owner.QueryRow(ctx, `SELECT claim_token::text FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&claimTok); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}
		close(releaseModel)
		var snooze *river.JobSnoozeError
		if err := <-workerErr; !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("RunTaskTurn = %v, want JobSnooze(30s) (fenced)", err)
		}
		return task, claimTok
	}

	t.Run("fenced paid turn records orphan_charges, runs SettleWorker, handles idempotence and disabled owner", func(t *testing.T) {
		owner := up(t)
		appPool := pgtest.App(t, owner)
		runnerPool := pgtest.Runner(t, owner)
		store := postgres.Store{Pool: appPool, Runner: runnerPool}

		task, claimTok := runFencedTurn(t, owner, store, 0, 1234)

		var ocAmount int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.orphan_charges WHERE task_id = $1::uuid AND token = $2::uuid`, task.ID, claimTok).Scan(&ocAmount); err != nil || ocAmount != 1234 {
			t.Fatalf("orphan_charges = (%d, %v), want 1234", ocAmount, err)
		}
		var jobTaskID, jobUserID, jobToken string
		if err := owner.QueryRow(ctx, `
			SELECT args->>'task_id', args->>'user_id', args->>'token'
			FROM platform.river_job
			WHERE kind = 'task_settle' AND args->>'task_id' = $1`, task.ID).Scan(&jobTaskID, &jobUserID, &jobToken); err != nil {
			t.Fatalf("task_settle job missing: %v", err)
		}
		if jobTaskID != task.ID || jobUserID != ownerUser || jobToken != claimTok {
			t.Fatalf("task_settle args = (%s, %s, %s), want (%s, %s, %s)", jobTaskID, jobUserID, jobToken, task.ID, ownerUser, claimTok)
		}

		// Disable owner before SettleWorker runs: disabled owner still settles 1234!
		if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}

		sw := postgres.SettleWorker{Store: store}
		job := &river.Job[app.SettleJobArgs]{
			Args: app.SettleJobArgs{TaskID: task.ID, UserID: ownerUser, Token: claimTok},
		}
		if err := sw.Work(ctx, job); err != nil {
			t.Fatalf("SettleWorker.Work = %v", err)
		}

		var settledAmount int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid AND claim_token = $2::uuid`, task.ID, claimTok).Scan(&settledAmount); err != nil || settledAmount != 1234 {
			t.Fatalf("settlements = (%d, %v), want 1234", settledAmount, err)
		}
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 1234 {
			t.Fatalf("spent = %d, want 1234", got)
		}
		var mode string
		if err := owner.QueryRow(ctx, `
			SELECT changes->'values'->'mode'->>'to'
			FROM audit.pending
			WHERE action = 'task.settle' AND target_id = $1`, task.ID).Scan(&mode); err != nil || mode != "orphan" {
			t.Fatalf("task.settle audit mode = (%q, %v), want orphan", mode, err)
		}

		// Running SettleWorker again completes with nil and leaves spent unchanged.
		if err := sw.Work(ctx, job); err != nil {
			t.Fatalf("repeat SettleWorker.Work = %v, want nil", err)
		}
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 1234 {
			t.Fatalf("spent after repeat SettleWorker = %d, want 1234", got)
		}

		// Forged app-pool task_settle job with no orphan_charges row -> JobCancel, spent unchanged.
		forgedToken := uuid.NewString()
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			encoded, _ := json.Marshal(map[string]any{"task_id": task.ID, "user_id": ownerUser, "token": forgedToken, "amount": 999999})
			if _, err := tx.Exec(ctx, `
				INSERT INTO platform.river_job (args, kind, max_attempts, queue)
				VALUES ($1::jsonb, 'task_settle', 25, $2)`, encoded, app.RunQueue); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SELECT count(*) FROM tasks.orphan_charges`); sqlState(err) != "42501" {
				t.Fatalf("upmo_app SELECT orphan_charges = %v (%s), want 42501", err, sqlState(err))
			}
		})
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			_, err := tx.Exec(ctx, `INSERT INTO tasks.orphan_charges (task_id, token, amount) VALUES ($1::uuid, $2::uuid, 999)`, task.ID, forgedToken)
			if sqlState(err) != "42501" {
				t.Fatalf("upmo_app INSERT orphan_charges = %v (%s), want 42501", err, sqlState(err))
			}
		})

		forgedErr := sw.Work(ctx, &river.Job[app.SettleJobArgs]{
			Args: app.SettleJobArgs{TaskID: task.ID, UserID: ownerUser, Token: forgedToken},
		})
		var cancelErr *river.JobCancelError
		if !errors.As(forgedErr, &cancelErr) {
			t.Fatalf("forged SettleWorker.Work = %v, want JobCancelError", forgedErr)
		}
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 1234 {
			t.Fatalf("spent after forged job = %d, want 1234", got)
		}

		// Also verify real River execution of task_settle end-to-end when owner is active.
		if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = NULL WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		task2, claimTok2 := runFencedTurn(t, owner, store, domain.DefaultBudget-500, 1234)
		workers := river.NewWorkers()
		tasks.AddSettleWorker(workers, store)
		tasks.AddSweepWorker(workers, store)
		app.AddRunWorker(workers, wakeTestRunner{})
		riverClient, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(app.RunQueue, 1))
		if err != nil {
			t.Fatal(err)
		}
		if err := riverClient.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = riverClient.Stop(stopCtx)
		}()

		wantSpent := int64(domain.DefaultBudget - 500 + 1234)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task2.ID) == wantSpent {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task2.ID); got != wantSpent {
			t.Fatalf("River settle on budget-crossing ended task spent = %d, want %d (token %s)", got, wantSpent, claimTok2)
		}
		if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, task2.ID); got != "ended" {
			t.Fatalf("pause_reason after budget-crossing orphan settle = %q, want ended", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body = 'Budget exhausted.'`, task2.ID); got != 0 {
			t.Fatalf("Budget exhausted lines after ended orphan settle = %d, want 0", got)
		}
	})

	t.Run("orphan_charges write failure falls back to inline settlement", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

		// Drop orphan_charges in this isolated test DB so EnqueueOrphanSettle fails.
		if _, err := owner.Exec(ctx, `DROP TABLE tasks.orphan_charges`); err != nil {
			t.Fatal(err)
		}
		task, claimTok := runFencedTurn(t, owner, store, 0, 1234)
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 1234 {
			t.Fatalf("inline fallback spent = %d, want 1234", got)
		}
		var settledAmt int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid AND claim_token = $2::uuid`, task.ID, claimTok).Scan(&settledAmt); err != nil || settledAmt != 1234 {
			t.Fatalf("inline fallback settlement amount = (%d, %v), want 1234", settledAmt, err)
		}
	})

	t.Run("slow EnqueueOrphanSettle timeout still settles inline with fresh fallback context", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := createRunnerTaskWithAgent(t, owner, store, domain.Working, "Slow orphan fallback")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}

		inModel := make(chan struct{})
		releaseModel := make(chan struct{})
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(inModel)
			<-releaseModel
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":1234,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"ok","detail":"ok"}}]}}`)
		}))
		defer closeServer()

		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}

		workerErr := make(chan error, 1)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			workerErr <- worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		}()

		select {
		case <-inModel:
		case err := <-workerErr:
			t.Fatalf("worker exited before model call: %v", err)
		}
		var claimTok string
		if err := owner.QueryRow(ctx, `SELECT claim_token::text FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&claimTok); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}

		holderTx, err := owner.Begin(ctx)
		if err != nil {
			close(releaseModel)
			t.Fatal(err)
		}
		defer func() { _ = holderTx.Rollback(ctx) }()
		var holderPID int32
		if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}
		if _, err := holderTx.Exec(ctx, `LOCK TABLE tasks.orphan_charges IN ACCESS EXCLUSIVE MODE`); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}

		close(releaseModel)
		waitUntilBlocked(t, owner, holderPID, "", workerDone)

		select {
		case err := <-workerErr:
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
				t.Fatalf("RunTaskTurn = %v, want JobSnooze(30s) (fenced)", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for slow EnqueueOrphanSettle + inline SettleOrphan fallback")
		}
		if err := holderTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 1234 {
			t.Fatalf("spent after slow EnqueueOrphanSettle fallback = %d, want 1234", got)
		}
		var settledAmt int64
		if err := owner.QueryRow(ctx, `SELECT amount FROM tasks.settlements WHERE task_id = $1::uuid AND claim_token = $2::uuid`, task.ID, claimTok).Scan(&settledAmt); err != nil || settledAmt != 1234 {
			t.Fatalf("settlements amount after slow fallback = (%d, %v), want 1234", settledAmt, err)
		}
	})
}

func TestResumeLifecycleAndLockOrder(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	enq := openRun2Enqueuer(t, owner)
	store := postgres.Store{
		Pool:        appPool,
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    enq,
		RunnerReady: func() bool { return true },
	}
	srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

	t.Run("resume after End admits new run, enqueues seq 1, clears reason, audits", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Resume after End")
		oldRun, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}

		beforeAudit := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, task.ID)
		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
		if code != http.StatusOK {
			t.Fatalf("resume = %d %s", code, body)
		}

		if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("task still paused after Resume")
		}
		if taskBool(t, owner, `SELECT pause_reason IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("pause_reason not NULL after Resume")
		}
		var newRunID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID).Scan(&newRunID); err != nil {
			t.Fatalf("admitted run after Resume: %v", err)
		}
		if newRunID == oldRun.ID {
			t.Fatalf("Resume reused old run id %s", oldRun.ID)
		}
		var runJobs int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'run_id' = $2 AND args->>'seq' = '1'`, task.ID, newRunID).Scan(&runJobs); err != nil {
			t.Fatal(err)
		}
		if runJobs != 1 {
			t.Fatalf("task_run seq 1 jobs = %d, want 1", runJobs)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, task.ID); got != beforeAudit+1 {
			t.Fatalf("task.update audit count = %d, want %d", got, beforeAudit+1)
		}
		var updChanges string
		if err := owner.QueryRow(ctx, `SELECT changes::text FROM audit.pending WHERE action = 'task.update' AND target_id = $1 ORDER BY id DESC LIMIT 1`, task.ID).Scan(&updChanges); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(updChanges, `"paused"`) || !strings.Contains(updChanges, `"pause_reason"`) {
			t.Fatalf("audit changes = %s, want paused and pause_reason", updChanges)
		}
		endRunnerRunFixture(t, owner, newRunID)
	})

	t.Run("resume at owner cap queues new run with no job", func(t *testing.T) {
		f1 := createRunnerWorkingTask(t, owner, store, "Cap filler 1")
		r1, err := app.Admit(ctx, store, ownerAccess, f1.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		f2 := createRunnerWorkingTask(t, owner, store, "Cap filler 2")
		r2, err := app.Admit(ctx, store, ownerAccess, f2.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			endRunnerRunFixture(t, owner, r1.ID)
			endRunnerRunFixture(t, owner, r2.ID)
		}()

		task := createRunnerWorkingTask(t, owner, store, "Cap resume target")
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}
		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
		if code != http.StatusOK {
			t.Fatalf("resume at cap = %d %s", code, body)
		}
		var queuedID string
		if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'queued'`, task.ID).Scan(&queuedID); err != nil {
			t.Fatalf("queued run missing: %v", err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); got != 0 {
			t.Fatalf("jobs for queued resume = %d, want 0", got)
		}
	})

	t.Run("budget-paused with turn_seq 3 enqueues seq 4, duplicate running job returns 409 ErrBusy", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Turn seq 3 wake")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.runs SET turn_seq = 3 WHERE id = $1::uuid`, run.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}

		// Insert a running job with the same unique key (task, run, seq=4).
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		args := app.RunJobArgs{TaskID: task.ID, RunID: run.ID, Seq: 4, UserID: ownerUser}
		opts := args.InsertOpts()
		res, err := enq.InsertTx(ctx, tx, args, &opts)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE platform.river_job SET state = 'running' WHERE id = $1`, res.Job.ID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		// While running job owns the key -> 409 "the task is busy, try again", still paused.
		code, body := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
		if code != http.StatusConflict || !strings.Contains(string(body), "the task is busy, try again") {
			t.Fatalf("busy resume = %d %s, want 409 'the task is busy, try again'", code, body)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("busy resume unpaused the task")
		}

		// Complete the running job, then Resume succeeds and inserts seq=4.
		if _, err := owner.Exec(ctx, `UPDATE platform.river_job SET state = 'completed', finalized_at = now() WHERE id = $1`, res.Job.ID); err != nil {
			t.Fatal(err)
		}
		code2, body2 := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
		if code2 != http.StatusOK {
			t.Fatalf("resume after old job completed = %d %s", code2, body2)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'seq' = '4' AND state = 'available'`, task.ID); got != 1 {
			t.Fatalf("available seq 4 jobs = %d, want 1", got)
		}
		endRunnerRunFixture(t, owner, run.ID)
	})

	t.Run("RunnerReady false returns 503, wrong states return 409", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Refusal states")
		if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
		// Not paused -> 409.
		if code, _ := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume"); code != http.StatusConflict {
			t.Fatalf("unpaused resume = %d, want 409", code)
		}

		// Ended -> RunnerReady false -> 503, nothing written.
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}
		unreadyStore := store
		unreadyStore.RunnerReady = func() bool { return false }
		unreadySrv := mountTaskAuditServer(t, unreadyStore, appPool, map[string]app.Access{"owner": ownerAccess})
		beforeAudit := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, task.ID)
		code, body := postTaskAction(unreadySrv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
		if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "task runner unavailable") {
			t.Fatalf("unready resume = %d %s, want 503", code, body)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("unready resume unpaused task")
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.update' AND target_id = $1`, task.ID); got != beforeAudit {
			t.Fatalf("unready resume wrote audit rows: %d -> %d", beforeAudit, got)
		}

		// Exhausted -> 409.
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET spent = budget WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}
		if code, _ := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume"); code != http.StatusConflict {
			t.Fatalf("exhausted resume = %d, want 409", code)
		}

		// Pending approval -> 409.
		if _, err := owner.Exec(ctx, `
			INSERT INTO tasks.approvals (task_id, user_id, tool, action, reason, from_status)
			VALUES ($1::uuid, $2::uuid, 'tool', 'Tool', 'ask', 'Working')`, task.ID, ownerUser); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Wake(ctx, ownerAccess, task.ID); !errors.Is(err, domain.ErrPending) {
			t.Fatalf("pending approval Wake = %v, want ErrPending", err)
		}
	})

	t.Run("lock order acquires owner advisory lock before task FOR UPDATE", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Wake lock order")
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			t.Fatal(err)
		}

		holderTx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holderTx.Rollback(ctx) }()
		var holderPID int32
		if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			t.Fatal(err)
		}
		if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
			t.Fatal(err)
		}

		wakeDone := make(chan struct{})
		wakeErr := make(chan error, 1)
		go func() {
			defer close(wakeDone)
			_, werr := store.Wake(ctx, ownerAccess, task.ID)
			wakeErr <- werr
		}()

		waitUntilBlocked(t, owner, holderPID, "advisory", wakeDone)

		// Verify third tx can lock the task FOR UPDATE NOWAIT while Wake waits on advisory lock.
		tx3, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var lockedID string
		if err := tx3.QueryRow(ctx, `SELECT id::text FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE NOWAIT`, task.ID).Scan(&lockedID); err != nil {
			_ = tx3.Rollback(ctx)
			t.Fatalf("FOR UPDATE NOWAIT while Wake waits on advisory lock failed: %v", err)
		}
		_ = tx3.Rollback(ctx)

		if err := holderTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-wakeErr; err != nil {
			t.Fatalf("Wake after advisory release = %v", err)
		}
	})
}

func TestUnpauseRunnerTaskRequiresLiveRun(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

	task := createRunnerWorkingTask(t, owner, store, "Unpause requires live run")
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}

	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET paused = false WHERE id = $1::uuid`, task.ID); err != nil {
		t.Fatal(err)
	}
	err = tx.Commit(ctx)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: slot" {
		t.Fatalf("commit unpausing runner task with 0 live runs = %v, want P0001 'tasks: slot'", err)
	}
}

func TestFundRespectsPauseReasonAndConfirmedEnqueue(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	enq := openRun2Enqueuer(t, owner)
	store := postgres.Store{
		Pool:        appPool,
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    enq,
		RunnerReady: func() bool { return true },
	}

	t.Run("Fund lifts budget pause and confirms enqueue, returns ErrBusy when old job running", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Fund budget pause")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}

		// Running job with same key -> ErrBusy, budget unchanged, still paused.
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		args := app.RunJobArgs{TaskID: task.ID, RunID: run.ID, Seq: 1, UserID: ownerUser}
		opts := args.InsertOpts()
		res, err := enq.InsertTx(ctx, tx, args, &opts)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE platform.river_job SET state = 'running' WHERE id = $1`, res.Job.ID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		if err := app.Fund(ctx, store, ownerAccess, task.ID, 1000); !errors.Is(err, app.ErrBusy) {
			t.Fatalf("Fund while job running = %v, want ErrBusy", err)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("busy Fund unpaused task")
		}
		if got := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != domain.DefaultBudget {
			t.Fatalf("busy Fund changed budget to %d", got)
		}

		if _, err := owner.Exec(ctx, `UPDATE platform.river_job SET state = 'completed', finalized_at = now() WHERE id = $1`, res.Job.ID); err != nil {
			t.Fatal(err)
		}
		if err := app.Fund(ctx, store, ownerAccess, task.ID, 1000); err != nil {
			t.Fatalf("Fund after job completed = %v", err)
		}
		if taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Fund did not unpause budget-paused task")
		}
		if taskBool(t, owner, `SELECT pause_reason IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Fund did not clear pause_reason")
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND state = 'available'`, task.ID); got != 1 {
			t.Fatalf("Fund enqueued jobs = %d, want 1", got)
		}
		endRunnerRunFixture(t, owner, run.ID)
	})

	t.Run("Fund keeps ended and limit tasks paused with no job", func(t *testing.T) {
		endedTask := createRunnerWorkingTask(t, owner, store, "Fund ended")
		if _, err := store.EndTask(ctx, ownerAccess, endedTask.ID); err != nil {
			t.Fatal(err)
		}
		if err := app.Fund(ctx, store, ownerAccess, endedTask.ID, 1_000_000); err != nil {
			t.Fatal(err)
		}
		if got := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, endedTask.ID); got != domain.DefaultBudget+1_000_000 {
			t.Fatalf("ended budget after Fund = %d, want %d", got, domain.DefaultBudget+1_000_000)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, endedTask.ID) {
			t.Fatal("Fund unpaused ended task")
		}
		if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, endedTask.ID); got != "ended" {
			t.Fatalf("ended pause_reason after Fund = %q, want ended", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, endedTask.ID); got != 0 {
			t.Fatalf("jobs after Fund on ended = %d, want 0", got)
		}

		limitTask := createRunnerWorkingTask(t, owner, store, "Fund limit")
		limitRun, err := app.Admit(ctx, store, ownerAccess, limitTask.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimRun(ctx, ownerAccess, limitTask.ID, limitRun.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PauseLimitRunner(ctx, ownerAccess, limitTask.ID, claim.Token); err != nil {
			t.Fatal(err)
		}
		if err := app.Fund(ctx, store, ownerAccess, limitTask.ID, 500); err != nil {
			t.Fatal(err)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, limitTask.ID) {
			t.Fatal("Fund unpaused limit task")
		}
		if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, limitTask.ID); got != "limit" {
			t.Fatalf("limit pause_reason after Fund = %q, want limit", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, limitTask.ID); got != 0 {
			t.Fatalf("jobs after Fund on limit = %d, want 0", got)
		}
	})

	t.Run("Fund keeps budget-paused runner task paused when runner unavailable, then Resume works", func(t *testing.T) {
		task := createRunnerWorkingTask(t, owner, store, "Fund without enqueuer")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task.ID); err != nil {
			t.Fatal(err)
		}

		noEnqStore := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}
		newBudget := int64(domain.DefaultBudget + 500)
		if err := app.Fund(ctx, noEnqStore, ownerAccess, task.ID, 500); err != nil {
			t.Fatalf("Fund without enqueuer = %v", err)
		}
		if got := taskInt(t, owner, `SELECT budget FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != newBudget {
			t.Fatalf("budget = %d, want %d", got, newBudget)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Fund without enqueuer unpaused runner task")
		}
		if got := taskText(t, owner, `SELECT COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != "budget" {
			t.Fatalf("pause_reason = %q, want budget", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); got != 0 {
			t.Fatalf("jobs after Fund without enqueuer = %d, want 0", got)
		}

		// Also verify RunnerReady false keeps it paused with no job.
		unreadyStore := store
		unreadyStore.RunnerReady = func() bool { return false }
		if err := app.Fund(ctx, unreadyStore, ownerAccess, task.ID, 500); err != nil {
			t.Fatalf("Fund with RunnerReady false = %v", err)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Fund with RunnerReady false unpaused runner task")
		}
		if got := taskText(t, owner, `SELECT COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != "budget" {
			t.Fatalf("pause_reason after unready Fund = %q, want budget", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); got != 0 {
			t.Fatalf("jobs after unready Fund = %d, want 0", got)
		}

		view, err := store.Wake(ctx, ownerAccess, task.ID)
		if err != nil {
			t.Fatalf("Resume after unready Fund = %v", err)
		}
		if view.PauseReason != "" {
			t.Fatalf("Resume view pause_reason = %q, want empty", view.PauseReason)
		}
		if !taskBool(t, owner, `SELECT NOT paused AND pause_reason IS NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("Resume after unready Fund left task paused or pause_reason set")
		}
		var jobsAfterResume int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'run_id' = $2 AND args->>'seq' = '1'`, task.ID, run.ID).Scan(&jobsAfterResume); err != nil {
			t.Fatal(err)
		}
		if jobsAfterResume != 1 {
			t.Fatalf("jobs after Resume = %d, want 1", jobsAfterResume)
		}
		endRunnerRunFixture(t, owner, run.ID)
	})
}

func TestResumeHTTPRouteAndView(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	appPool := pgtest.App(t, owner)
	store := postgres.Store{
		Pool:        appPool,
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    openRun2Enqueuer(t, owner),
		RunnerReady: func() bool { return true },
	}
	srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

	task := createRunnerWorkingTask(t, owner, store, "HTTP end resume view")
	if _, err := app.Admit(ctx, store, ownerAccess, task.ID, ""); err != nil {
		t.Fatal(err)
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
		t.Fatalf("end body = pause_reason=%#v run_state=%#v, want ended/ended", endJSON["pause_reason"], endJSON["run_state"])
	}

	code, resBody := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
	if code != http.StatusOK {
		t.Fatalf("POST resume = %d %s", code, resBody)
	}
	var resJSON map[string]any
	if err := json.Unmarshal(resBody, &resJSON); err != nil {
		t.Fatal(err)
	}
	val, hasKey := resJSON["pause_reason"]
	if !hasKey || val != nil || resJSON["run_state"] != "admitted" {
		t.Fatalf("resume body = has=%t pause_reason=%#v run_state=%#v, want explicit null / admitted", hasKey, val, resJSON["run_state"])
	}

	code, getBody := postTaskAction(srv, "owner", http.MethodGet, "/api/tasks/"+task.ID)
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s", code, getBody)
	}
	var getJSON map[string]any
	if err := json.Unmarshal(getBody, &getJSON); err != nil {
		t.Fatal(err)
	}
	val, hasKey = getJSON["pause_reason"]
	if !hasKey || val != nil {
		t.Fatalf("GET pause_reason = (%t, %#v), want explicit null", hasKey, val)
	}

	t.Run("missing store answers 404 on resume", func(t *testing.T) {
		mux := http.NewServeMux()
		httpapi.Handler{
			Access: func(*http.Request) (app.Access, bool) { return ownerAccess, true },
		}.Mount(mux, nil)
		code, _ := postTaskAction(mux, "owner", http.MethodPost, "/api/tasks/"+uuid.NewString()+"/resume")
		if code != http.StatusNotFound {
			t.Fatalf("missing store resume = %d, want 404", code)
		}
	})

	t.Run("refuse ErrBusy on resume route", func(t *testing.T) {
		mux := http.NewServeMux()
		httpapi.Handler{
			WakeBook: errWakeBook{err: app.ErrBusy},
			Access:   func(*http.Request) (app.Access, bool) { return ownerAccess, true },
		}.Mount(mux, nil)
		code, body := postTaskAction(mux, "owner", http.MethodPost, "/api/tasks/"+uuid.NewString()+"/resume")
		if code != http.StatusConflict || !strings.Contains(string(body), "the task is busy, try again") {
			t.Fatalf("resume ErrBusy = %d %s, want 409", code, body)
		}
	})
}

func TestConcurrencyEndVsPaidTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("commit first then End", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := createRunnerTaskWithAgent(t, owner, store, domain.Working, "Commit first")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":1234,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"ok","detail":"ok"}}]}}`)
		}))
		defer closeServer()

		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("worker = %v", err)
		}
		// Turn committed (spent=1234, status=Verifying, and the admitted run continues).
		if got := taskInt(t, owner, `SELECT spent FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != 1234 {
			t.Fatalf("spent = %d, want 1234", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.orphan_charges WHERE task_id = $1::uuid`, task.ID); got != 0 {
			t.Fatalf("orphan_charges = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_settle' AND args->>'task_id' = $1`, task.ID); got != 0 {
			t.Fatalf("task_settle jobs = %d, want 0", got)
		}

		// Also test commit-first while still Working (tool call doesn't leave Working) then EndTask.
		task2 := createRunnerTaskWithAgent(t, owner, store, domain.Planning, "Commit first still Working")
		run2, err := app.Admit(ctx, store, ownerAccess, task2.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		workers := river.NewWorkers()
		app.AddRunWorker(workers, wakeTestRunner{})
		enq, err := jobs.Open(owner, jobs.WithWorkers(workers))
		if err != nil {
			t.Fatal(err)
		}
		store.Enqueuer = enq
		store.RunnerReady = func() bool { return true }

		client2, closeServer2 := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":1234,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"U1","criteria":[{"criterion":1,"text":"C1","kind":"rule"}]}]}}]}}`)
		}))
		defer closeServer2()
		worker2 := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client2,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}
		if err := worker2.RunTaskTurn(ctx, taskJob(task2, run2, 1, time.Now())); err != nil {
			t.Fatalf("worker2 = %v", err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task2.ID); err != nil {
			t.Fatalf("EndTask after commit = %v", err)
		}
		if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run2.ID); got != "ended" {
			t.Fatalf("run2 state = %q, want ended", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.orphan_charges WHERE task_id = $1::uuid`, task2.ID); got != 0 {
			t.Fatalf("orphan_charges = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_settle' AND args->>'task_id' = $1`, task2.ID); got != 0 {
			t.Fatalf("task_settle jobs = %d, want 0", got)
		}
	})

	t.Run("End first then worker commit fenced and settled durably", func(t *testing.T) {
		owner := up(t)
		store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
		task := createRunnerTaskWithAgent(t, owner, store, domain.Working, "End first fence")
		run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		inModel := make(chan struct{})
		releaseModel := make(chan struct{})
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(inModel)
			<-releaseModel
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":1234,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"ok","detail":"ok"}}]}}`)
		}))
		defer closeServer()
		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}
		workerErr := make(chan error, 1)
		go func() {
			workerErr <- worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		}()
		select {
		case <-inModel:
		case err := <-workerErr:
			t.Fatalf("worker exited before model call: %v", err)
		}
		if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
			close(releaseModel)
			t.Fatal(err)
		}
		close(releaseModel)
		var snooze *river.JobSnoozeError
		if err := <-workerErr; !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("worker = %v, want JobSnooze(30s) (fenced)", err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.orphan_charges WHERE task_id = $1::uuid AND amount = 1234`, task.ID); got != 1 {
			t.Fatalf("orphan_charges = %d, want 1", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_settle' AND args->>'task_id' = $1`, task.ID); got != 1 {
			t.Fatalf("task_settle jobs = %d, want 1", got)
		}
	})
}

func TestConcurrencyEndVsDecideApprove(t *testing.T) {
	t.Run("End before Decide returns 409 then Decide approves", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		owner := up(t)
		appPool := pgtest.App(t, owner)
		store := postgres.Store{
			Pool:        appPool,
			Runner:      pgtest.Runner(t, owner),
			Enqueuer:    openRun2Enqueuer(t, owner),
			RunnerReady: func() bool { return true },
		}
		srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

		task := reach(t, store, "End before Decide", domain.NeedsApproval)
		markTaskRunnerOwned(t, owner, task.ID)
		var approvalID string
		if err := owner.QueryRow(ctx, `
			INSERT INTO tasks.approvals (task_id, user_id, tool, action, reason, from_status)
			VALUES ($1::uuid, $2::uuid, 'submit_plan', 'Plan', 'plan', 'Planning')
			RETURNING id::text`, task.ID, ownerUser).Scan(&approvalID); err != nil {
			t.Fatal(err)
		}

		// Hold Decide on the owner admission advisory lock (before tasks.tasks FOR UPDATE) so End runs first -> 409.
		holderTx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holderTx.Rollback(ctx) }()
		var holderPID int32
		if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			t.Fatal(err)
		}
		if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
			t.Fatal(err)
		}

		decideDone := make(chan struct{})
		decideErr := make(chan error, 1)
		go func() {
			defer close(decideDone)
			_, derr := store.Decide(ctx, ownerAccess, approvalID, domain.Approve)
			decideErr <- derr
		}()
		waitUntilBlocked(t, owner, holderPID, "advisory", decideDone)

		code, _ := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
		if code != http.StatusConflict {
			t.Fatalf("End while Needs approval = %d, want 409", code)
		}
		if err := holderTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-decideErr; err != nil {
			t.Fatalf("Decide = %v", err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, task.ID); got != 1 {
			t.Fatalf("admitted runs after Decide = %d, want 1", got)
		}
	})

	t.Run("Decide first then End ends the newly admitted run", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		owner := up(t)
		appPool := pgtest.App(t, owner)
		store := postgres.Store{
			Pool:        appPool,
			Runner:      pgtest.Runner(t, owner),
			Enqueuer:    openRun2Enqueuer(t, owner),
			RunnerReady: func() bool { return true },
		}
		srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

		task := reach(t, store, "Decide holds task then End", domain.NeedsApproval)
		markTaskRunnerOwned(t, owner, task.ID)
		var approvalID string
		if err := owner.QueryRow(ctx, `
			INSERT INTO tasks.approvals (task_id, user_id, tool, action, reason, from_status)
			VALUES ($1::uuid, $2::uuid, 'submit_plan', 'Plan', 'plan', 'Planning')
			RETURNING id::text`, task.ID, ownerUser).Scan(&approvalID); err != nil {
			t.Fatal(err)
		}
		const lockKey int64 = 4429002
		if _, err := owner.Exec(ctx, `
			CREATE FUNCTION tasks.test_pause_run_insert() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM pg_advisory_lock(4429002);
				PERFORM pg_advisory_unlock(4429002);
				RETURN NEW;
			END;
			$$;
			CREATE TRIGGER test_pause_run_insert_trg
				AFTER INSERT ON tasks.runs
				FOR EACH ROW EXECUTE FUNCTION tasks.test_pause_run_insert();`); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = owner.Exec(ctx, `
				DROP TRIGGER IF EXISTS test_pause_run_insert_trg ON tasks.runs;
				DROP FUNCTION IF EXISTS tasks.test_pause_run_insert();`)
		}()

		holderTx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holderTx.Rollback(ctx) }()
		var holderPID int32
		if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			t.Fatal(err)
		}
		if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
			t.Fatal(err)
		}

		decideDone := make(chan struct{})
		decideErr := make(chan error, 1)
		go func() {
			defer close(decideDone)
			_, derr := store.Decide(ctx, ownerAccess, approvalID, domain.Approve)
			decideErr <- derr
		}()
		decidePID := waitUntilBlocked(t, owner, holderPID, "advisory", decideDone)

		endDone := make(chan struct{})
		type endRes struct {
			code int
			body []byte
		}
		endCh := make(chan endRes, 1)
		go func() {
			c, b := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/end")
			close(endDone)
			endCh <- endRes{code: c, body: b}
		}()
		waitUntilBlocked(t, owner, decidePID, "", endDone)

		if err := holderTx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-decideErr; err != nil {
			t.Fatalf("Decide = %v", err)
		}
		res := <-endCh
		if res.code != http.StatusOK {
			t.Fatalf("End after Decide = %d %s", res.code, res.body)
		}
		if got := taskText(t, owner, `SELECT pause_reason FROM tasks.tasks WHERE id = $1::uuid`, task.ID); got != "ended" {
			t.Fatalf("pause_reason = %q, want ended", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued','admitted')`, task.ID); got != 0 {
			t.Fatalf("live runs after End = %d, want 0", got)
		}
	})
}

func TestConcurrencyEndVsSweep(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := up(t)
	store, client, stop := openRunnerSweepRig(t, owner)
	defer stop()

	taskA := createRunnerWorkingTask(t, owner, store, "Sweep A")
	if _, err := app.Admit(ctx, store, ownerAccess, taskA.ID, ""); err != nil {
		t.Fatal(err)
	}
	taskB := createRunnerWorkingTask(t, owner, store, "Sweep B")
	runB, err := app.Admit(ctx, store, ownerAccess, taskB.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	defer endRunnerRunFixture(t, owner, runB.ID)

	taskC := createRunnerWorkingTask(t, owner, store, "Sweep C")
	runC, err := app.Admit(ctx, store, ownerAccess, taskC.ID, "")
	if err != nil || runC.State != domain.RunQueued {
		t.Fatalf("runC = %+v %v, want queued", runC, err)
	}

	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EndTask(ctx, ownerAccess, taskA.ID); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID) == string(domain.RunAdmitted) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID); got != string(domain.RunAdmitted) {
		t.Fatalf("runC state = %q, want admitted", got)
	}
	var cJobs int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1 AND args->>'run_id' = $2`, taskC.ID, runC.ID).Scan(&cJobs); err != nil {
		t.Fatal(err)
	}
	if cJobs != 1 {
		t.Fatalf("task_run jobs for C = %d, want 1", cJobs)
	}
}

func TestConcurrencyResumeVsSweepAtCap(t *testing.T) {
	for _, order := range []string{"resume first", "sweep first"} {
		t.Run(order, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			owner := up(t)
			store, _, stop := openRunnerSweepRig(t, owner)
			defer stop()

			// Owner at cap 2: taskA (ended -> will Resume), taskB (admitted), taskD (admitted -> will EndTask), taskC (queued).
			taskA := createRunnerWorkingTask(t, owner, store, "Resume vs Sweep A "+order)
			if _, err := store.EndTask(ctx, ownerAccess, taskA.ID); err != nil {
				t.Fatal(err)
			}
			taskB := createRunnerWorkingTask(t, owner, store, "Resume vs Sweep B "+order)
			runB, err := app.Admit(ctx, store, ownerAccess, taskB.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			taskD := createRunnerWorkingTask(t, owner, store, "Resume vs Sweep D "+order)
			runD, err := app.Admit(ctx, store, ownerAccess, taskD.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			taskC := createRunnerWorkingTask(t, owner, store, "Resume vs Sweep C "+order)
			runC, err := app.Admit(ctx, store, ownerAccess, taskC.ID, "")
			if err != nil || runC.State != domain.RunQueued {
				t.Fatalf("runC = %+v %v, want queued", runC, err)
			}
			// EndTask(taskD) releases taskD (enqueuing a task_sweep job; River client is not started so C stays queued).
			if _, err := store.EndTask(ctx, ownerAccess, taskD.ID); err != nil {
				t.Fatal(err)
			}
			if got := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID); got != string(domain.RunQueued) {
				t.Fatalf("runC state before race = %q, want queued", got)
			}
			var beforeJobs int
			if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run'`).Scan(&beforeJobs); err != nil {
				t.Fatal(err)
			}
			if beforeJobs != 0 {
				t.Fatalf("task_run jobs before race = %d, want 0", beforeJobs)
			}

			holderTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holderTx.Rollback(ctx) }()
			var holderPID int32
			if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
				t.Fatal(err)
			}
			if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			wg.Add(2)
			firstDone := make(chan struct{})
			bothDone := make(chan struct{})
			var resumeErr, sweepErr error
			startResume := func(done chan struct{}) {
				go func() {
					defer wg.Done()
					if done != nil {
						defer close(done)
					}
					_, resumeErr = store.Wake(ctx, ownerAccess, taskA.ID)
				}()
			}
			startSweep := func(done chan struct{}) {
				go func() {
					defer wg.Done()
					if done != nil {
						defer close(done)
					}
					sweepErr = (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[app.SweepJobArgs]{
						Args: app.SweepJobArgs{UserID: ownerUser},
					})
				}()
			}

			if order == "resume first" {
				startResume(firstDone)
				waitUntilBlockedCount(t, owner, holderPID, 1, firstDone)
				startSweep(nil)
			} else {
				startSweep(firstDone)
				waitUntilBlockedCount(t, owner, holderPID, 1, firstDone)
				startResume(nil)
			}
			go func() {
				wg.Wait()
				close(bothDone)
			}()

			waitUntilBlockedCount(t, owner, holderPID, 2, bothDone)
			if err := holderTx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			<-bothDone

			if resumeErr != nil {
				t.Fatalf("Resume = %v", resumeErr)
			}
			if sweepErr != nil {
				t.Fatalf("Sweep = %v", sweepErr)
			}

			var runAID, runAState string
			if err := owner.QueryRow(ctx, `SELECT id::text, state FROM tasks.runs WHERE task_id = $1::uuid`, taskA.ID).Scan(&runAID, &runAState); err != nil {
				t.Fatalf("query taskA run: %v", err)
			}
			gotB := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runB.ID)
			gotC := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID)
			gotD := taskText(t, owner, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runD.ID)

			if gotB != string(domain.RunAdmitted) {
				t.Fatalf("taskB run state = %q, want admitted", gotB)
			}
			if gotD != string(domain.RunEnded) {
				t.Fatalf("taskD run state = %q, want ended", gotD)
			}

			type jobPair struct {
				taskID string
				runID  string
			}
			rows, err := owner.Query(ctx, `SELECT args->>'task_id', args->>'run_id' FROM platform.river_job WHERE kind = 'task_run' ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			var gotJobs []jobPair
			for rows.Next() {
				var jp jobPair
				if err := rows.Scan(&jp.taskID, &jp.runID); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				gotJobs = append(gotJobs, jp)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			rows.Close()

			// Both orders end the same: Sweep reads the queue (Store.Queued) and admits (Store.Admit) in
			// separate transactions, so a waiting Resume takes the free slot in between; Sweep's Admit
			// then finds the cap full and C stays queued.
			if runAState != string(domain.RunAdmitted) || gotC != string(domain.RunQueued) {
				t.Fatalf("%s states: A=%q C=%q, want admitted/queued", order, runAState, gotC)
			}
			if len(gotJobs) != 1 || gotJobs[0].taskID != taskA.ID || gotJobs[0].runID != runAID {
				t.Fatalf("%s jobs = %+v, want [{task:%s run:%s}]", order, gotJobs, taskA.ID, runAID)
			}
		})
	}
}

func TestConcurrencyResumeVsFund(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, order := range []string{"resume_first", "fund_first"} {
		t.Run(order, func(t *testing.T) {
			owner := up(t)
			appPool := pgtest.App(t, owner)
			store := postgres.Store{
				Pool:        appPool,
				Runner:      pgtest.Runner(t, owner),
				Enqueuer:    openRun2Enqueuer(t, owner),
				RunnerReady: func() bool { return true },
			}
			srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

			task := createRunnerWorkingTask(t, owner, store, "Resume vs Fund "+order)
			run, err := app.Admit(ctx, store, ownerAccess, task.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task.ID); err != nil {
				t.Fatal(err)
			}

			holderTx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holderTx.Rollback(ctx) }()
			var holderPID int32
			if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
				t.Fatal(err)
			}

			resumeCh := make(chan int, 1)
			fundCh := make(chan int, 1)
			resumeDone := make(chan struct{})
			fundDone := make(chan struct{})

			runResume := func() {
				c, _ := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
				close(resumeDone)
				resumeCh <- c
			}
			runFund := func() {
				req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+task.ID, bytes.NewBufferString(`{"kind":"fund","add":1000}`))
				req.Header.Set("X-As", "owner")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				close(fundDone)
				fundCh <- rec.Code
			}

			if order == "resume_first" {
				// Pause Resume after it holds the task row lock (on unpause UPDATE) so Fund blocks behind Resume.
				const lockKey int64 = 4429003
				if _, err := owner.Exec(ctx, `
					CREATE FUNCTION tasks.test_pause_resume_unpause() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN
						IF OLD.paused AND NOT NEW.paused THEN
							PERFORM pg_advisory_lock(4429003);
							PERFORM pg_advisory_unlock(4429003);
						END IF;
						RETURN NEW;
					END;
					$$;
					CREATE TRIGGER test_pause_resume_unpause_trg
						AFTER UPDATE OF paused ON tasks.tasks
						FOR EACH ROW EXECUTE FUNCTION tasks.test_pause_resume_unpause();`); err != nil {
					t.Fatal(err)
				}
				defer func() {
					_, _ = owner.Exec(ctx, `
						DROP TRIGGER IF EXISTS test_pause_resume_unpause_trg ON tasks.tasks;
						DROP FUNCTION IF EXISTS tasks.test_pause_resume_unpause();`)
				}()
				if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
					t.Fatal(err)
				}
				go runResume()
				resumePID := waitUntilBlocked(t, owner, holderPID, "advisory", resumeDone)
				go runFund()
				waitUntilBlocked(t, owner, resumePID, "", fundDone)
			} else {
				// Holder holds owner advisory lock so Resume blocks on advisory lock; Fund grabs task lock? No, Fund finishes first while Resume is blocked on advisory lock!
				if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
					t.Fatal(err)
				}
				go runResume()
				waitUntilBlocked(t, owner, holderPID, "advisory", resumeDone)
				go runFund()
				if code := <-fundCh; code != http.StatusOK {
					t.Fatalf("fund_first Fund = %d, want 200", code)
				}
				fundCh <- http.StatusOK
			}

			if err := holderTx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			rCode := <-resumeCh
			fCode := <-fundCh
			if order == "resume_first" {
				if rCode != http.StatusOK || fCode != http.StatusOK {
					t.Fatalf("resume_first codes = resume:%d fund:%d, want 200/200", rCode, fCode)
				}
			} else {
				if fCode != http.StatusOK || rCode != http.StatusConflict {
					t.Fatalf("fund_first codes = fund:%d resume:%d, want 200/409", fCode, rCode)
				}
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); got != 1 {
				t.Fatalf("task_run jobs = %d, want exactly 1", got)
			}
			endRunnerRunFixture(t, owner, run.ID)
		})
	}
}

func TestConcurrencyDoubleResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := up(t)
	appPool := pgtest.App(t, owner)
	store := postgres.Store{
		Pool:        appPool,
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    openRun2Enqueuer(t, owner),
		RunnerReady: func() bool { return true },
	}
	srv := mountTaskAuditServer(t, store, appPool, map[string]app.Access{"owner": ownerAccess})

	task := createRunnerWorkingTask(t, owner, store, "Double resume")
	if _, err := store.EndTask(ctx, ownerAccess, task.ID); err != nil {
		t.Fatal(err)
	}

	holderTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holderTx.Rollback(ctx) }()
	var holderPID int32
	if err := holderTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := holderTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	bothDone := make(chan struct{})
	codes := make([]int, 2)
	for i := range 2 {
		go func(idx int) {
			defer wg.Done()
			c, _ := postTaskAction(srv, "owner", http.MethodPost, "/api/tasks/"+task.ID+"/resume")
			codes[idx] = c
		}(i)
	}
	go func() {
		wg.Wait()
		close(bothDone)
	}()

	waitUntilBlockedCount(t, owner, holderPID, 2, bothDone)
	if err := holderTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	<-bothDone

	okCount, conflictCount := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("double resume codes = %v, want one 200 and one 409", codes)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, task.ID); got != 1 {
		t.Fatalf("task_run jobs = %d, want 1", got)
	}
}
