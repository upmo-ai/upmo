//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/provision"
)

type provisionSweepRig struct {
	ctx     context.Context
	owner   *pgxpool.Pool
	handler http.Handler
	derived []byte
}

func openProvisionSweepRig(t *testing.T) provisionSweepRig {
	t.Helper()
	owner := migrated(t)
	provKey := svcsig.KeyPrefix + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'p'}, 32))
	keys, err := provision.ParseKeys([]string{provKey})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := workerKeyConfig(t)
	cfg.PublicURL, cfg.AvatarsDir = "http://localhost:5173", t.TempDir()
	h, err := workerHandler(owner, cfg, workerRing(t, "k1"), keys, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	master, err := svcsig.ParseKey(provKey)
	if err != nil {
		t.Fatal(err)
	}
	derived, err := svcsig.Derive(master, svcsig.AudienceProvision)
	if err != nil {
		t.Fatal(err)
	}
	r := provisionSweepRig{ctx: context.Background(), owner: owner, handler: h, derived: derived}
	// identity.users requires a joined owner before anyone else is added.
	r.seed(t, "sweep-install-owner", "owner", true, false)
	return r
}

func (r provisionSweepRig) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	tok, err := svcsig.SignRequest(r.derived, svcsig.AudienceProvision, method, path, "", []byte(body), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

// seed inserts a provisioned person with external id ext in role (a system
// key, or the name of a custom role), joined unless unjoined, and returns its id.
func (r provisionSweepRig) seed(t *testing.T, ext, role string, joined, disabled bool) string {
	t.Helper()
	var id string
	if err := r.owner.QueryRow(r.ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, external_id, joined_at, disabled_at)
		VALUES ($1::text, sha256(convert_to($1::text, 'UTF8')), 'test', 'Provisioned Person',
		        (SELECT id FROM identity.roles WHERE key = $2 OR (key IS NULL AND name = $2)), $3,
		        CASE WHEN $4 THEN now() END, CASE WHEN $5 THEN now() END)
		RETURNING id::text`, ext+"@provision.example.test", role, ext, joined, disabled).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (r provisionSweepRig) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.owner.QueryRow(r.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r provisionSweepRig) sweeps(t *testing.T, userID string) int {
	t.Helper()
	return r.count(t, `
		SELECT count(*) FROM platform.river_job
		WHERE kind = 'task_sweep' AND queue = 'task_run' AND max_attempts = 25
		  AND args = jsonb_build_object('user_id', $1::text)`, userID)
}

func (r provisionSweepRig) successAudits(t *testing.T, action, targetID string) int {
	t.Helper()
	return r.count(t, `
		SELECT count(*) FROM (
			SELECT action, outcome, target_id FROM audit.pending
			UNION ALL
			SELECT action, outcome, target_id FROM audit.events
		) AS event
		WHERE action = $1 AND outcome = 'success' AND target_id = $2`, action, targetID)
}

func updateBody(ext, role, active string) string {
	body := `{"email":"` + ext + `@provision.example.test","name":"Provisioned Person","role":"` + role + `"`
	if active != "" {
		body += `,"active":` + active
	}
	return body + `}`
}

func TestWorkerProvisionSweep(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		r := openProvisionSweepRig(t)
		id := r.seed(t, "sweep-delete", "member", true, false)
		for i := range 2 {
			if rec := r.do(t, http.MethodDelete, "/api/v1/provision/members/sweep-delete", ""); rec.Code != http.StatusNoContent {
				t.Fatalf("DELETE %d = %d %s, want 204", i+1, rec.Code, rec.Body.String())
			}
			if got := r.sweeps(t, id); got != 1 {
				t.Fatalf("task_sweep rows after DELETE %d = %d, want 1", i+1, got)
			}
		}
	})

	t.Run("update", func(t *testing.T) {
		r := openProvisionSweepRig(t)
		if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.roles (name, permissions) VALUES ('Sweep editors', '{task:view,task:edit}')`); err != nil {
			t.Fatal(err)
		}
		put := func(t *testing.T, ext, body string) {
			t.Helper()
			if rec := r.do(t, http.MethodPut, "/api/v1/provision/members/"+ext, body); rec.Code != http.StatusOK {
				t.Fatalf("PUT %s %s = %d %s, want 200", ext, body, rec.Code, rec.Body.String())
			}
		}
		for _, tc := range []struct {
			name, ext, role string
			joined          bool
			disabled        bool
			bodies          []string
			want            int
		}{
			{"disable keeping member then repeat", "upd-disable", "member", true, false,
				[]string{updateBody("upd-disable", "member", "false"), updateBody("upd-disable", "member", "false")}, 1},
			{"omitted active member to viewer", "upd-omit", "member", true, false,
				[]string{updateBody("upd-omit", "viewer", "")}, 1},
			{"null active member to viewer", "upd-null", "member", true, false,
				[]string{updateBody("upd-null", "viewer", "null")}, 1},
			{"custom editor to viewer", "upd-custom", "Sweep editors", true, false,
				[]string{updateBody("upd-custom", "viewer", "")}, 1},
			{"disable and viewer at once", "upd-both", "member", true, false,
				[]string{updateBody("upd-both", "viewer", "false")}, 1},
			{"disabled reactivated", "upd-reactivate", "member", true, true,
				[]string{updateBody("upd-reactivate", "member", "true")}, 0},
			{"unjoined member to viewer", "upd-unjoined", "member", false, false,
				[]string{updateBody("upd-unjoined", "viewer", "")}, 0},
			{"member to admin", "upd-admin", "member", true, false,
				[]string{updateBody("upd-admin", "admin", "")}, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id := r.seed(t, tc.ext, tc.role, tc.joined, tc.disabled)
				for _, body := range tc.bodies {
					put(t, tc.ext, body)
				}
				if got := r.sweeps(t, id); got != tc.want {
					t.Fatalf("task_sweep rows = %d, want %d", got, tc.want)
				}
			})
		}
	})

	t.Run("rollback", func(t *testing.T) {
		r := openProvisionSweepRig(t)
		if _, err := r.owner.Exec(r.ctx, `ALTER TABLE platform.river_job ADD CONSTRAINT upm455_no_sweep CHECK (kind <> 'task_sweep') NOT VALID`); err != nil {
			t.Fatal(err)
		}
		deleted := r.seed(t, "rb-delete", "member", true, false)
		if rec := r.do(t, http.MethodDelete, "/api/v1/provision/members/rb-delete", ""); rec.Code != http.StatusInternalServerError {
			t.Fatalf("DELETE = %d %s, want 500", rec.Code, rec.Body.String())
		}
		updated := r.seed(t, "rb-update", "member", true, false)
		if rec := r.do(t, http.MethodPut, "/api/v1/provision/members/rb-update", updateBody("rb-update", "member", "false")); rec.Code != http.StatusInternalServerError {
			t.Fatalf("PUT active:false = %d %s, want 500", rec.Code, rec.Body.String())
		}
		for _, c := range []struct{ id, action string }{
			{deleted, "provision.member_delete"},
			{updated, "provision.member_update"},
		} {
			if got := r.count(t, `SELECT count(*) FROM identity.users WHERE id = $1::uuid AND disabled_at IS NULL`, c.id); got != 1 {
				t.Fatalf("%s: enabled rows = %d, want 1", c.action, got)
			}
			if got := r.successAudits(t, c.action, c.id); got != 0 {
				t.Fatalf("%s success audit rows = %d, want 0", c.action, got)
			}
			if got := r.sweeps(t, c.id); got != 0 {
				t.Fatalf("%s task_sweep rows = %d, want 0", c.action, got)
			}
		}
	})
}
