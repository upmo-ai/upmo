//go:build integration

package brain

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	ctx       context.Context
	owner     *pgxpool.Pool
	brain     *App
	cookie    *http.Cookie
	tokenHash []byte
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
	token, session, err := identity.Sessions(brain.deps.App, cfg.SessionIdle, cfg.SessionMaxAge).Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	r.tokenHash = session.TokenHash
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
	return r.send(method, path, "")
}

func (r revokeRig) send(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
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

// addPerson inserts a person holding the role with id roleID, joined and
// disabled as asked.
func (r revokeRig) addPerson(t *testing.T, id, roleID string, joined, disabled bool) {
	t.Helper()
	if _, err := r.owner.Exec(r.ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at, disabled_at)
		VALUES ($1::uuid, $2::text, sha256(convert_to($2::text, 'UTF8')), 'test', 'Revoke Person', $3::uuid,
		        CASE WHEN $4 THEN now() END, CASE WHEN $5 THEN now() END)`,
		id, id+"@revoke.example.test", roleID, joined, disabled); err != nil {
		t.Fatal(err)
	}
}

func (r revokeRig) systemRole(t *testing.T, key string) string {
	t.Helper()
	return r.textQuery(t, `SELECT id::text FROM identity.roles WHERE key = $1`, key)
}

func (r revokeRig) customRole(t *testing.T, name string, permissions ...string) string {
	t.Helper()
	return r.textQuery(t, `INSERT INTO identity.roles (name, permissions) VALUES ($1, $2) RETURNING id::text`, name, permissions)
}

func wantNoSweep(t *testing.T, got []sweepRow, userID string) {
	t.Helper()
	if len(got) != 0 {
		t.Fatalf("task_sweep rows for %s = %+v, want none", userID, got)
	}
}

// waitBlockedOrDone waits until some backend waits on a lock held by
// holderPID, or until done delivers, and returns what done delivered (nil if
// the call is still waiting).
func (r revokeRig) waitBlockedOrDone(t *testing.T, holderPID int32, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case rec := <-done:
			return rec
		default:
		}
		if r.intQuery(t, `
			SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1::int = ANY (pg_blocking_pids(pid))`, holderPID) > 0 {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("call neither waited on pid %d nor returned within 5s", holderPID)
	return nil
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

	t.Run("assign_role", func(t *testing.T) {
		member := r.systemRole(t, "member")
		viewer := r.systemRole(t, "viewer")
		editors := r.customRole(t, "Assign editors", "task:view", "task:edit")
		for _, tc := range []struct {
			name, id, to string
			joined       bool
			want         int
		}{
			{"member to viewer", "018f3b2c-7a10-7c4a-8e11-455000000111", viewer, true, 1},
			{"member to admin", "018f3b2c-7a10-7c4a-8e11-455000000112", r.systemRole(t, "admin"), true, 0},
			{"member to custom editor", "018f3b2c-7a10-7c4a-8e11-455000000113", editors, true, 0},
			{"member to member", "018f3b2c-7a10-7c4a-8e11-455000000114", member, true, 0},
			{"unjoined member to viewer", "018f3b2c-7a10-7c4a-8e11-455000000115", viewer, false, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r.addPerson(t, tc.id, member, tc.joined, false)
				if rec := r.send(http.MethodPut, "/api/members/"+tc.id+"/role", `{"role_id":"`+tc.to+`"}`); rec.Code != http.StatusNoContent {
					t.Fatalf("PUT member role = %d %s, want 204", rec.Code, rec.Body.String())
				}
				if got := r.textQuery(t, `SELECT role_id::text FROM identity.users WHERE id = $1::uuid`, tc.id); got != tc.to {
					t.Fatalf("role_id = %s, want %s", got, tc.to)
				}
				if tc.want == 1 {
					wantOneSweep(t, r.sweepRows(t, tc.id), tc.id)
				} else {
					wantNoSweep(t, r.sweepRows(t, tc.id), tc.id)
				}
			})
		}
	})

	t.Run("change_role", func(t *testing.T) {
		t.Run("remove task:edit", func(t *testing.T) {
			role := r.customRole(t, "Change editors", "task:view", "task:edit")
			const (
				active1  = "018f3b2c-7a10-7c4a-8e11-455000000121"
				active2  = "018f3b2c-7a10-7c4a-8e11-455000000122"
				disabled = "018f3b2c-7a10-7c4a-8e11-455000000123"
				unjoined = "018f3b2c-7a10-7c4a-8e11-455000000124"
			)
			r.addPerson(t, active1, role, true, false)
			r.addPerson(t, active2, role, true, false)
			r.addPerson(t, disabled, role, true, true)
			r.addPerson(t, unjoined, role, false, false)
			if rec := r.send(http.MethodPut, "/api/roles/"+role, `{"name":"Change editors","permissions":["task:view"]}`); rec.Code != http.StatusNoContent {
				t.Fatalf("PUT role = %d %s, want 204", rec.Code, rec.Body.String())
			}
			if got := r.intQuery(t, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_sweep' AND args->>'user_id' = ANY ($1)`,
				[]string{active1, active2, disabled, unjoined}); got != 2 {
				t.Fatalf("task_sweep rows for role holders = %d, want 2", got)
			}
			wantOneSweep(t, r.sweepRows(t, active1), active1)
			wantOneSweep(t, r.sweepRows(t, active2), active2)
			wantNoSweep(t, r.sweepRows(t, disabled), disabled)
			wantNoSweep(t, r.sweepRows(t, unjoined), unjoined)
		})

		t.Run("keep task:edit", func(t *testing.T) {
			role := r.customRole(t, "Keep editors", "task:view", "task:edit")
			holders := []string{"018f3b2c-7a10-7c4a-8e11-455000000125", "018f3b2c-7a10-7c4a-8e11-455000000126"}
			for _, id := range holders {
				r.addPerson(t, id, role, true, false)
			}
			if rec := r.send(http.MethodPut, "/api/roles/"+role, `{"name":"Keep editors","permissions":["task:view","task:edit","task:create"]}`); rec.Code != http.StatusNoContent {
				t.Fatalf("PUT role = %d %s, want 204", rec.Code, rec.Body.String())
			}
			for _, id := range holders {
				wantNoSweep(t, r.sweepRows(t, id), id)
			}
		})

		t.Run("never had task:edit", func(t *testing.T) {
			role := r.customRole(t, "Plain viewers", "task:view")
			const holder = "018f3b2c-7a10-7c4a-8e11-455000000127"
			r.addPerson(t, holder, role, true, false)
			if rec := r.send(http.MethodPut, "/api/roles/"+role, `{"name":"Plain viewers","permissions":["task:view","task:create"]}`); rec.Code != http.StatusNoContent {
				t.Fatalf("PUT role = %d %s, want 204", rec.Code, rec.Body.String())
			}
			wantNoSweep(t, r.sweepRows(t, holder), holder)
		})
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

	t.Run("assign_role", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000211"
		member := r.systemRole(t, "member")
		r.addPerson(t, memberID, member, true, false)
		if rec := r.send(http.MethodPut, "/api/members/"+memberID+"/role", `{"role_id":"`+r.systemRole(t, "viewer")+`"}`); rec.Code != http.StatusInternalServerError {
			t.Fatalf("PUT member role = %d %s, want 500", rec.Code, rec.Body.String())
		}
		if got := r.textQuery(t, `SELECT role_id::text FROM identity.users WHERE id = $1::uuid`, memberID); got != member {
			t.Fatalf("role_id = %s, want %s (member)", got, member)
		}
		if got := r.auditCount(t, "member.role_change", "success", memberID); got != 0 {
			t.Fatalf("member.role_change success audit rows = %d, want 0", got)
		}
		wantNoSweep(t, r.sweepRows(t, memberID), memberID)
	})

	t.Run("change_role", func(t *testing.T) {
		const holder = "018f3b2c-7a10-7c4a-8e11-455000000212"
		role := r.customRole(t, "Rollback editors", "task:view", "task:edit")
		r.addPerson(t, holder, role, true, false)
		if rec := r.send(http.MethodPut, "/api/roles/"+role, `{"name":"Rollback editors","permissions":["task:view"]}`); rec.Code != http.StatusInternalServerError {
			t.Fatalf("PUT role = %d %s, want 500", rec.Code, rec.Body.String())
		}
		if got := r.textQuery(t, `SELECT array_to_string(permissions, ',') FROM identity.roles WHERE id = $1::uuid`, role); got != "task:view,task:edit" {
			t.Fatalf("stored permissions = %q, want task:view,task:edit", got)
		}
		if got := r.auditCount(t, "role.update", "success", role); got != 0 {
			t.Fatalf("role.update success audit rows = %d, want 0", got)
		}
		wantNoSweep(t, r.sweepRows(t, holder), holder)
	})
}

func TestRoleEditAndAssignSerialize(t *testing.T) {
	r := openRevokeRig(t)

	// hold runs first on a raw upmo_app transaction and keeps it open while
	// call runs, until call waits on its locks or returns. Then it commits and
	// returns call's response.
	hold := func(t *testing.T, first string, args []any, call func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		tx, err := r.brain.deps.App.Begin(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(r.ctx) }()
		var pid int32
		if err := tx.QueryRow(r.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(r.ctx, first, args...); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- call() }()
		rec := r.waitBlockedOrDone(t, pid, done)
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		if rec == nil {
			select {
			case rec = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("call did not return within 5s of the commit")
			}
		}
		return rec
	}

	t.Run("assign_first", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000401"
		a := r.customRole(t, "Serial A1", "task:view", "task:edit")
		b := r.customRole(t, "Serial B1", "task:view", "task:edit")
		r.addPerson(t, memberID, a, true, false)
		rec := hold(t, `SELECT * FROM identity.member_set_role($1, $2::uuid, $3::uuid)`, []any{r.tokenHash, memberID, b}, func() *httptest.ResponseRecorder {
			return r.send(http.MethodPut, "/api/roles/"+b, `{"name":"Serial B1","permissions":["task:view"]}`)
		})
		if rec.Code != http.StatusNoContent {
			t.Fatalf("PUT role = %d %s, want 204", rec.Code, rec.Body.String())
		}
		wantOneSweep(t, r.sweepRows(t, memberID), memberID)
	})

	t.Run("edit_first", func(t *testing.T) {
		const memberID = "018f3b2c-7a10-7c4a-8e11-455000000402"
		a := r.customRole(t, "Serial A2", "task:view", "task:edit")
		b := r.customRole(t, "Serial B2", "task:view", "task:edit")
		r.addPerson(t, memberID, a, true, false)
		rec := hold(t, `SELECT identity.role_change($1, $2::uuid, $3, $4)`, []any{r.tokenHash, b, "Serial B2", []string{"task:view"}}, func() *httptest.ResponseRecorder {
			return r.send(http.MethodPut, "/api/members/"+memberID+"/role", `{"role_id":"`+b+`"}`)
		})
		if rec.Code != http.StatusNoContent {
			t.Fatalf("PUT member role = %d %s, want 204", rec.Code, rec.Body.String())
		}
		if got := r.textQuery(t, `SELECT role_id::text FROM identity.users WHERE id = $1::uuid`, memberID); got != b {
			t.Fatalf("role_id = %s, want %s", got, b)
		}
		wantOneSweep(t, r.sweepRows(t, memberID), memberID)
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

		var state, lastErr string
		var attempt int
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if err := r.owner.QueryRow(r.ctx, `
				SELECT state::text, attempt, COALESCE(errors[array_upper(errors, 1)]->>'error', '') FROM platform.river_job
				WHERE kind = 'task_sweep' AND args->>'user_id' = $1`, memberID).Scan(&state, &attempt, &lastErr); err != nil {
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
		// The sweep's own runner gate refuses, not a later failure inside admission.
		if lastErr != tasks.ErrRunnerUnavailable.Error() {
			t.Fatalf("task_sweep last error = %q, want %q", lastErr, tasks.ErrRunnerUnavailable.Error())
		}
		if got := r.textQuery(t, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runID); got != "queued" {
			t.Fatalf("intact run state = %q, want queued", got)
		}
	})
}
