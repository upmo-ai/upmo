//go:build integration

package brain

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	revokeAdminID = "018f3b2c-7a10-7c4a-8e11-455000000001"
	revokeAgentID = "018f3b2c-7a10-7c4a-8e11-455000000002"
)

type revokeRig struct {
	ctx    context.Context
	owner  *pgxpool.Pool
	brain  *App
	cookie *http.Cookie
}

// openRevokeRig starts brain with no gateway, an owner-role admin and that
// admin's session cookie.
func openRevokeRig(t *testing.T) revokeRig {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	r := revokeRig{ctx: ctx, owner: owner}
	r.addMember(t, revokeAdminID, "owner")

	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(brain.Close)
	r.brain = brain

	uid, err := identity.ParseUserID(revokeAdminID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	r.cookie = &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}
	return r
}

func (r revokeRig) addMember(t *testing.T, id, role string) {
	t.Helper()
	if _, err := r.owner.Exec(r.ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, $2::text, sha256(convert_to($2::text, 'UTF8')), 'test', 'Revoke Person',
		        (SELECT id FROM identity.roles WHERE key = $3), now())`,
		id, id+"@revoke.example.test", role); err != nil {
		t.Fatal(err)
	}
}

func (r revokeRig) do(method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.AddCookie(r.cookie)
	rec := httptest.NewRecorder()
	r.brain.Handler().ServeHTTP(rec, req)
	return rec
}

type sweepRow struct {
	kind, queue string
	maxAttempts int
	args        string
}

func (r revokeRig) sweepRows(t *testing.T, userID string) []sweepRow {
	t.Helper()
	rows, err := r.owner.Query(r.ctx, `
		SELECT kind, queue, max_attempts, args::text
		FROM platform.river_job
		WHERE kind = 'task_sweep' AND args->>'user_id' = $1
		ORDER BY id`, userID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []sweepRow
	for rows.Next() {
		var row sweepRow
		if err := rows.Scan(&row.kind, &row.queue, &row.maxAttempts, &row.args); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantOneSweep(t *testing.T, got []sweepRow, userID string) {
	t.Helper()
	want := sweepRow{kind: "task_sweep", queue: "task_run", maxAttempts: 25, args: `{"user_id": "` + userID + `"}`}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("task_sweep rows = %+v, want [%+v]", got, want)
	}
}

func (r revokeRig) intQuery(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.owner.QueryRow(r.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r revokeRig) textQuery(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := r.owner.QueryRow(r.ctx, sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// seedRunnerTask inserts a runner-owned Planning task of ownerID with one
// queued run, as the schema owner.
func (r revokeRig) seedRunnerTask(t *testing.T, ownerID, goal string, paused bool) (string, string) {
	t.Helper()
	tx, err := r.owner.Begin(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(r.ctx) }()
	var taskID, runID string
	if err := tx.QueryRow(r.ctx, `
		INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, budget, runner_owned, agent_id, paused)
		VALUES ($1::uuid, 'private', $2, 'Planning', 'task:create,task:view,task:edit', 2000000, true, $3::uuid, $4)
		RETURNING id::text`, ownerID, goal, revokeAgentID, paused).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(r.ctx, `
		INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
		VALUES ($1::uuid, 1, '', 'Planning', 'open', 'person')`, taskID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(r.ctx, `
		INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, taskID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(r.ctx, `
		INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
		VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	return taskID, runID
}

func (r revokeRig) auditCount(t *testing.T, action, outcome, targetID string) int {
	t.Helper()
	return r.intQuery(t, `
		SELECT count(*) FROM (
			SELECT action, outcome, target_id FROM audit.pending
			UNION ALL
			SELECT action, outcome, target_id FROM audit.events
		) AS event
		WHERE action = $1 AND outcome = $2 AND ($3 = '' OR target_id = $3)`, action, outcome, targetID)
}

func TestRevokeEnqueuesSweep(t *testing.T) {
	r := openRevokeRig(t)

	t.Run("remove_member", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000101"
		r.addMember(t, memberID, "member")
		if rec := r.do(http.MethodDelete, "/api/members/"+memberID); rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE member = %d %s, want 204", rec.Code, rec.Body.String())
		}
		wantOneSweep(t, r.sweepRows(t, memberID), memberID)
	})
}

func TestRevokeRollsBack(t *testing.T) {
	r := openRevokeRig(t)
	if _, err := r.owner.Exec(r.ctx, `ALTER TABLE platform.river_job ADD CONSTRAINT upm455_no_sweep CHECK (kind <> 'task_sweep') NOT VALID`); err != nil {
		t.Fatal(err)
	}

	t.Run("remove_member", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000201"
		r.addMember(t, memberID, "member")
		if rec := r.do(http.MethodDelete, "/api/members/"+memberID); rec.Code != http.StatusInternalServerError {
			t.Fatalf("DELETE member = %d %s, want 500", rec.Code, rec.Body.String())
		}
		if got := r.intQuery(t, `SELECT count(*) FROM identity.users WHERE id = $1::uuid AND disabled_at IS NULL`, memberID); got != 1 {
			t.Fatalf("enabled rows for member = %d, want 1", got)
		}
		if got := r.auditCount(t, "member.disable", "success", memberID); got != 0 {
			t.Fatalf("member.disable success audit rows = %d, want 0", got)
		}
		if got := r.auditCount(t, "member.disable", "failure", ""); got != 1 {
			t.Fatalf("member.disable failure audit rows = %d, want 1", got)
		}
		if got := r.sweepRows(t, memberID); len(got) != 0 {
			t.Fatalf("task_sweep rows = %+v, want none", got)
		}
	})
}

func TestSweepWithoutGateway(t *testing.T) {
	r := openRevokeRig(t)

	t.Run("lost", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000301"
		r.addMember(t, memberID, "member")
		lostTask, lostRun := r.seedRunnerTask(t, memberID, "Lost queued", false)
		pausedTask, pausedRun := r.seedRunnerTask(t, memberID, "Lost paused", true)

		if rec := r.do(http.MethodDelete, "/api/members/"+memberID); rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE member = %d %s, want 204", rec.Code, rec.Body.String())
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			done := r.intQuery(t, `
				SELECT count(*) FROM platform.river_job
				WHERE kind = 'task_sweep' AND args->>'user_id' = $1 AND state = 'completed'`, memberID)
			if done == 1 && r.textQuery(t, `SELECT status FROM tasks.tasks WHERE id = $1::uuid`, lostTask) == "Failed" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if got := r.textQuery(t, `SELECT status || '/' || cause FROM tasks.tasks WHERE id = $1::uuid`, lostTask); got != "Failed/access" {
			t.Fatalf("lost task status/cause = %q, want Failed/access", got)
		}
		if got := r.textQuery(t, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, lostRun); got != "ended" {
			t.Fatalf("lost run state = %q, want ended", got)
		}
		if got := r.textQuery(t, `SELECT state::text FROM platform.river_job WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, memberID); got != "completed" {
			t.Fatalf("task_sweep state = %q, want completed", got)
		}
		if got := r.textQuery(t, `SELECT status || '/' || paused::text FROM tasks.tasks WHERE id = $1::uuid`, pausedTask); got != "Planning/true" {
			t.Fatalf("paused task status/paused = %q, want Planning/true", got)
		}
		if got := r.textQuery(t, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, pausedRun); got != "queued" {
			t.Fatalf("paused run state = %q, want queued", got)
		}
	})

	t.Run("intact", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000302"
		r.addMember(t, memberID, "member")
		_, runID := r.seedRunnerTask(t, memberID, "Intact queued", false)

		tx, err := r.owner.Begin(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := tasks.EnqueueSweepTx(r.ctx, tx, memberID); err != nil {
			_ = tx.Rollback(r.ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}

		var state string
		var attempt int
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if err := r.owner.QueryRow(r.ctx, `
				SELECT state::text, attempt FROM platform.river_job
				WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, memberID).Scan(&state, &attempt); err != nil {
				t.Fatal(err)
			}
			if state == "retryable" && attempt >= 1 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if state != "retryable" || attempt < 1 {
			t.Fatalf("task_sweep (state, attempt) = (%s, %d), want (retryable, >=1)", state, attempt)
		}
		if got := r.textQuery(t, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runID); got != "queued" {
			t.Fatalf("intact run state = %q, want queued", got)
		}
	})
}
