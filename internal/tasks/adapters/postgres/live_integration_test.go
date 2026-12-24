//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// liveRow is the task's live row as the table owner sees it.
func liveRow(t *testing.T, owner *pgxpool.Pool, taskID string) (id, body string, ok bool) {
	t.Helper()
	err := owner.QueryRow(context.Background(), `SELECT id::text, body FROM tasks.live_turns WHERE task_id = $1::uuid`, taskID).Scan(&id, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return id, body, true
}

const livePlanReply = `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"flow":"light","units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"}]}]}}]}}`

// liveWorker is a runner whose gateway answers every call with frames, one
// line each, flushed and 100 ms apart, so the live text has time to be written.
func liveWorker(t *testing.T, store postgres.Store, frames ...string) postgres.TaskRunWorker {
	t.Helper()
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, frame := range frames {
			_, _ = fmt.Fprintln(w, frame)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	t.Cleanup(closeServer)
	return postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}, ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
		return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
	}}
}

// turnEntries lists the messages of the task's turn entries as access reads them.
func turnEntries(t *testing.T, store postgres.Store, access taskapp.Access, taskID string) []string {
	t.Helper()
	view, err := taskapp.ViewTask(context.Background(), store, access, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, event := range view.Events {
		if event.Type == taskapp.LiveType {
			t.Fatalf("the detail read has a live entry %+v", event)
		}
		if event.Type == taskapp.TurnType {
			got = append(got, event.Message)
		}
	}
	return got
}

func TestLiveTextFenced(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	taskID, _, token := claimedTask(t, owner, store, "Fenced live text")

	if err := store.WriteLiveText(ctx, ownerAccess, taskID, uuid.NewString(), "wrong token", false); !errors.Is(err, taskapp.ErrFenced) {
		t.Fatalf("write with a wrong token = %v, want ErrFenced", err)
	}
	if err := store.WriteLiveText(ctx, otherAccess, taskID, token, "another person", false); !errors.Is(err, taskapp.ErrFenced) {
		t.Fatalf("write by another person = %v, want ErrFenced", err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, taskID); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveText(ctx, ownerAccess, taskID, token, "expired lease", false); !errors.Is(err, taskapp.ErrFenced) {
		t.Fatalf("write with an expired lease = %v, want ErrFenced", err)
	}
	if _, body, ok := liveRow(t, owner, taskID); ok {
		t.Fatalf("a refused write left a row %q", body)
	}

	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() + interval '5 minutes' WHERE id = $1::uuid`, taskID); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveText(ctx, ownerAccess, taskID, token, "the claim holder", false); err != nil {
		t.Fatalf("write by the claim holder = %v", err)
	}
	if _, body, _ := liveRow(t, owner, taskID); body != "the claim holder" {
		t.Fatalf("body = %q, want the claim holder", body)
	}
}

func TestLiveTextAppCannotWrite(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	taskID, _, _ := claimedTask(t, owner, store, "App write")
	for _, stmt := range []string{
		`INSERT INTO tasks.live_turns (task_id, body) VALUES ($1::uuid, 'x')`,
		`UPDATE tasks.live_turns SET body = 'x' WHERE task_id = $1::uuid`,
		`DELETE FROM tasks.live_turns WHERE task_id = $1::uuid`,
	} {
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			if _, err := tx.Exec(context.Background(), stmt, taskID); sqlState(err) != "42501" {
				t.Errorf("upmo_app %q = %v, want 42501", stmt, err)
			}
		})
	}
}

func TestLiveTextClearedWhenClaimEnds(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, taskID, runID, token string)
	}{
		{"settle", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, runID, token string) {
			if err := settleViaRunnerTx(ctx, store, taskID, runID, token, 0, 1, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"Release", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, _, token string) {
			if err := store.Release(ctx, ownerAccess, taskID, token); err != nil {
				t.Fatal(err)
			}
		}},
		{"FailRunner", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, _, token string) {
			if err := store.FailRunner(ctx, ownerAccess, taskID, token, domain.CauseUnknown); err != nil {
				t.Fatal(err)
			}
		}},
		{"RecordSnooze", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, runID, token string) {
			if _, err := store.RecordSnooze(ctx, ownerAccess, taskID, runID, token, false); err != nil {
				t.Fatal(err)
			}
		}},
		{"PauseLimitRunner", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, _, token string) {
			if err := store.PauseLimitRunner(ctx, ownerAccess, taskID, token); err != nil {
				t.Fatal(err)
			}
		}},
		{"FailLostAccess", func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, taskID, runID, token string) {
			if _, err := owner.Exec(ctx, `
				UPDATE identity.users
				SET role_id = (SELECT id FROM identity.roles WHERE key = 'viewer')
				WHERE id = $1::uuid`, ownerUser); err != nil {
				t.Fatal(err)
			}
			if got, err := store.FailLostAccess(ctx, ownerUser, taskID, runID, token); err != nil || got != postgres.LostFailed {
				t.Fatalf("FailLostAccess = %v, %v, want LostFailed", got, err)
			}
		}},
		{"Cancel", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, _, _ string) {
			if _, err := store.Cancel(ctx, ownerAccess, taskID); err != nil {
				t.Fatal(err)
			}
		}},
		{"end_task", func(t *testing.T, _ *pgxpool.Pool, store postgres.Store, taskID, _, _ string) {
			if _, err := store.EndTask(ctx, ownerAccess, taskID); err != nil {
				t.Fatal(err)
			}
		}},
		{"release_runs with fence", func(t *testing.T, owner *pgxpool.Pool, _ postgres.Store, taskID, _, _ string) {
			// An awaiting Working task gives up its run, the way a parent
			// that spawned subtasks does.
			asRole(t, owner, "upmo_runner", ownerAccess, true, func(tx pgx.Tx) {
				if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET awaiting = true WHERE id = $1::uuid`, taskID); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, `SELECT count(*) FROM tasks.release_runs($1::uuid, true)`, taskID); err != nil {
					t.Fatal(err)
				}
			})
		}},
		{"lease reconcile", func(t *testing.T, owner *pgxpool.Pool, store postgres.Store, taskID, _, token string) {
			if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, taskID); err != nil {
				t.Fatal(err)
			}
			insertTaskLedger(t, owner, taskID, token, 300)
			if err := store.ReconcileOwner(ctx, ownerUser); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := up(t)
			store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
			taskID, runID, token := claimedTask(t, owner, store, "Live "+tc.name)
			if err := store.WriteLiveText(ctx, ownerAccess, taskID, token, "draft", false); err != nil {
				t.Fatal(err)
			}
			before, body, _ := liveRow(t, owner, taskID)
			if body != "draft" {
				t.Fatalf("body before = %q, want draft", body)
			}
			tc.end(t, owner, store, taskID, runID, token)
			if claim := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE id = $1::uuid AND claim_token IS NULL`, taskID); claim != 1 {
				t.Fatal("the claim did not end")
			}
			after, body, ok := liveRow(t, owner, taskID)
			if !ok || body != "" || after == before {
				t.Fatalf("after %s: row %t, body %q, id changed %t; want a blank row with a new id", tc.name, ok, body, after != before)
			}
		})
	}
}

func TestLiveTextFailureKeepsTurn(t *testing.T) {
	ctx := context.Background()
	frames := []string{`{"delta":"Reading the file"}`, livePlanReply}
	run := func(t *testing.T, failing bool) (*pgxpool.Pool, string) {
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		if failing {
			if _, err := owner.Exec(ctx, `REVOKE INSERT, UPDATE ON tasks.live_turns FROM upmo_runner`); err != nil {
				t.Fatal(err)
			}
		}
		if err := liveWorker(t, store, frames...).RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn = %v", err)
		}
		return owner, task.ID
	}

	owner, control := run(t, false)
	if _, body, ok := liveRow(t, owner, control); !ok || body != "" {
		t.Fatalf("control live row %t %q, want a blank row the turn wrote", ok, body)
	}
	wantSpent := spentOf(t, owner, control)
	wantStatus := taskStatus(t, owner, control)

	owner, failed := run(t, true)
	if _, body, ok := liveRow(t, owner, failed); ok {
		t.Fatalf("a failed live write left a row %q", body)
	}
	if got := spentOf(t, owner, failed); got != wantSpent {
		t.Fatalf("spent = %d, want %d as without live text", got, wantSpent)
	}
	if got := taskStatus(t, owner, failed); got != wantStatus {
		t.Fatalf("status = %s, want %s", got, wantStatus)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.turns WHERE task_id = $1::uuid AND role = 'assistant' AND body = 'Reading the file'`, failed); got != 1 {
		t.Fatalf("assistant turn rows = %d, want 1", got)
	}
}

// A live write that blocks ends at its 2 s timeout: the turn still commits,
// delayed by that one bounded write at most.
func TestLiveTextBlockedWriteKeepsTurn(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
	// The writer's upsert waits on this blank row's lock. The claim-end
	// trigger touches only a row with text, so the commit does not wait on it.
	if _, err := owner.Exec(ctx, `INSERT INTO tasks.live_turns (task_id) VALUES ($1::uuid)`, task.ID); err != nil {
		t.Fatal(err)
	}
	lock, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT 1 FROM tasks.live_turns WHERE task_id = $1::uuid FOR UPDATE`, task.ID); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := liveWorker(t, store, `{"delta":"Reading the file"}`, livePlanReply).RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("RunTaskTurn = %v", err)
	}
	// The lock is still held here, so only the write's own timeout let the turn go on.
	if took := time.Since(start); took < 2*time.Second || took >= 5*time.Second {
		t.Fatalf("turn took %s, want one 2 s write timeout and not much more", took)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.turns WHERE task_id = $1::uuid AND role = 'assistant' AND body = 'Reading the file'`, task.ID); got != 1 {
		t.Fatalf("assistant turn rows = %d, want 1", got)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, body, _ := liveRow(t, owner, task.ID); body != "" {
		t.Fatalf("live body = %q, want the blocked write never stored", body)
	}
}

func TestTurnTextEntries(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		frames []string
		want   []string
	}{
		{"text and a tool call", []string{`{"delta":"I will plan "}`, `{"delta":"the work."}`, livePlanReply}, []string{"I will plan the work."}},
		{"empty text", []string{livePlanReply}, nil},
		{"nudge", []string{`{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100}}`}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
			if err := liveWorker(t, store, tc.frames...).RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
				t.Fatalf("RunTaskTurn = %v", err)
			}
			if tc.name == "nudge" && taskInt(t, owner, `SELECT count(*) FROM tasks.turns WHERE task_id = $1::uuid AND role = 'user' AND body = 'Continue by calling submit_plan or task_done.'`, task.ID) != 1 {
				t.Fatal("the turn wrote no nudge")
			}
			if got := turnEntries(t, store, ownerAccess, task.ID); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("turn entries = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTurnTextPrivateOwnerOnly(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()
	taskID, runID, _ := claimedTask(t, owner, store, "Private turn")
	if err := store.SaveVisibility(ctx, ownerAccess, taskID, "everyone", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO tasks.turns (task_id, run_id, seq, role, actor, body, private_read)
		VALUES ($1::uuid, $2::uuid, 1, 'assistant', 'worker', 'private plan', true)`, taskID, runID); err != nil {
		t.Fatal(err)
	}
	if got := turnEntries(t, store, ownerAccess, taskID); !reflect.DeepEqual(got, []string{"private plan"}) {
		t.Fatalf("owner turn entries = %q, want [private plan]", got)
	}
	view, err := taskapp.ViewTask(ctx, store, ownerAccess, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if last := view.Events[len(view.Events)-1]; last.Type != taskapp.TurnType || last.Phase != domain.Working {
		t.Fatalf("turn entry = %+v, want type turn in phase Working", last)
	}
	if got := turnEntries(t, store, otherAccess, taskID); len(got) != 0 {
		t.Fatalf("viewer turn entries = %q, want none", got)
	}
}
