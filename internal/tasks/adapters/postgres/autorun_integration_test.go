//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	httpapi "github.com/upmo-ai/upmo/internal/tasks/adapters/http"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestAutoRunInsertShapePolicy(t *testing.T) {
	owner := up(t)
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}
	ctx := context.Background()

	parent := openRoot(t, store, "Parent for policy shape test")
	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01"
	openKey := "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb01"
	openDigest := strings.Repeat("a", 64)

	var templateID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO tasks.templates (owner_user_id, goal, agent_id, budget)
		VALUES ($1::uuid, 'Template goal', $2::uuid, 2000000)
		RETURNING id::text`, ownerUser, agentID).Scan(&templateID); err != nil {
		t.Fatal(err)
	}

	type shapeRow struct {
		ownerUserID  string
		parentID     *string
		automationID *string
		agentID      *string
		openKey      *string
		openDigest   *string
		status       string
		budget       int64
		paused       bool
		reserved     int64
		held         int64
		spent        int64
		claimToken   *string
		leaseUntil   *string
		flow         string
		planApproval string
		plan         *string
		planDigest   string
		passes       bool
		stalls       int
		failures     int
		replanned    bool
		tainted      bool
		privateRead  bool
		templateID   *string
		sourceChatID *string
	}

	base := func() shapeRow {
		a := agentID
		k := openKey
		d := openDigest
		return shapeRow{
			ownerUserID:  ownerUser,
			agentID:      &a,
			openKey:      &k,
			openDigest:   &d,
			status:       "Planning",
			budget:       2_000_000,
			flow:         "standard",
			planApproval: "risky",
		}
	}

	insertSQL := `
		INSERT INTO tasks.tasks (
			owner_user_id, visibility, goal, status, allow, budget, runner_owned,
			parent_id, automation_id, agent_id, open_key, open_digest,
			paused, reserved, held, spent, claim_token, lease_until,
			flow, plan_approval, plan, plan_digest, passes,
			stalls, failures, replanned, tainted, private_read,
			template_id, source_chat_id
		) VALUES (
			$1::uuid, 'private', 'Runner shape check', $2, 'task:create,task:view,task:edit', $3, true,
			$4::uuid, $5::uuid, $6::uuid, $7::uuid, $8,
			$9, $10, $11, $12, $13::uuid, $14::timestamptz,
			$15, $16, $17::jsonb, $18, $19,
			$20, $21, $22, $23, $24,
			$25::uuid, $26::uuid
		) RETURNING id::text`

	execInsert := func(tx pgx.Tx, r shapeRow) (string, error) {
		var id string
		err := tx.QueryRow(ctx, insertSQL,
			r.ownerUserID, r.status, r.budget,
			r.parentID, r.automationID, r.agentID, r.openKey, r.openDigest,
			r.paused, r.reserved, r.held, r.spent, r.claimToken, r.leaseUntil,
			r.flow, r.planApproval, r.plan, r.planDigest, r.passes,
			r.stalls, r.failures, r.replanned, r.tainted, r.privateRead,
			r.templateID, r.sourceChatID,
		).Scan(&id)
		return id, err
	}

	someUUID := "018f3b2c-7a10-7c4a-8e11-cccccccccccc"
	someTime := "2026-12-01T12:00:00Z"
	somePlan := `{"units":[]}`
	someDigest := strings.Repeat("b", 64)

	badCases := []struct {
		name   string
		mutate func(*shapeRow)
	}{
		{name: "other owner", mutate: func(r *shapeRow) { r.ownerUserID = otherUser }},
		{name: "parent_id set", mutate: func(r *shapeRow) { r.parentID = &parent.ID }},
		{name: "automation_id set", mutate: func(r *shapeRow) { r.automationID = &someUUID }},
		{name: "agent_id NULL", mutate: func(r *shapeRow) { r.agentID = nil }},
		{name: "open_key NULL", mutate: func(r *shapeRow) { r.openKey = nil; r.openDigest = nil }},
		{name: "status Preparing", mutate: func(r *shapeRow) { r.status = "Preparing" }},
		{name: "budget 0", mutate: func(r *shapeRow) { r.budget = 0 }},
		{name: "paused true", mutate: func(r *shapeRow) { r.paused = true }},
		{name: "reserved 1", mutate: func(r *shapeRow) { r.reserved = 1 }},
		{name: "held 1", mutate: func(r *shapeRow) { r.held = 1 }},
		{name: "spent 1", mutate: func(r *shapeRow) { r.spent = 1 }},
		{name: "claim_token set", mutate: func(r *shapeRow) { r.claimToken = &someUUID }},
		{name: "lease_until set", mutate: func(r *shapeRow) { r.leaseUntil = &someTime }},
		{name: "flow light", mutate: func(r *shapeRow) { r.flow = "light" }},
		{name: "plan set", mutate: func(r *shapeRow) { r.plan = &somePlan }},
		{name: "plan_digest set", mutate: func(r *shapeRow) { r.planDigest = someDigest }},
		{name: "passes true", mutate: func(r *shapeRow) { r.passes = true }},
		{name: "stalls 1", mutate: func(r *shapeRow) { r.stalls = 1 }},
		{name: "failures 1", mutate: func(r *shapeRow) { r.failures = 1 }},
		{name: "replanned true", mutate: func(r *shapeRow) { r.replanned = true }},
		{name: "tainted true", mutate: func(r *shapeRow) { r.tainted = true }},
		{name: "private_read true", mutate: func(r *shapeRow) { r.privateRead = true }},
		{name: "template_id set", mutate: func(r *shapeRow) { r.templateID = &templateID }},
		{name: "source_chat_id set", mutate: func(r *shapeRow) { r.sourceChatID = &someUUID }},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			row := base()
			tc.mutate(&row)
			asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
				if _, err := execInsert(tx, row); sqlState(err) != "42501" {
					t.Fatalf("%s: insert err = %v (code %s), want 42501", tc.name, err, sqlState(err))
				}
			})
		})
	}

	// The agent's preference is the task's: any value the check allows inserts.
	for _, pref := range []string{"always", "never"} {
		t.Run("plan_approval "+pref, func(t *testing.T) {
			row := base()
			row.planApproval = pref
			asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
				if _, err := execInsert(tx, row); err != nil {
					t.Fatalf("insert with plan_approval %s = %v, want allowed", pref, err)
				}
			})
		})
	}
	t.Run("plan_approval sometimes", func(t *testing.T) {
		row := base()
		row.planApproval = "sometimes"
		asRole(t, owner, "upmo_app", ownerAccess, false, func(tx pgx.Tx) {
			if _, err := execInsert(tx, row); sqlState(err) != "23514" {
				t.Fatalf("insert with plan_approval sometimes = %v (code %s), want 23514", err, sqlState(err))
			}
		})
	})

	// Valid runner_owned row with open event + 1 run commits cleanly.
	var createdID string
	asRole(t, owner, "upmo_app", ownerAccess, true, func(tx pgx.Tx) {
		id, err := execInsert(tx, base())
		if err != nil {
			t.Fatalf("valid runner_owned insert = %v", err)
		}
		createdID = id
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 1, '', 'Planning', 'open', 'person')`, id); err != nil {
			t.Fatal(err)
		}
		var runID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted') RETURNING id::text`, id).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			VALUES ($1::uuid, 1, '', 'admitted', 'admit')`, runID); err != nil {
			t.Fatal(err)
		}
	})
	if createdID == "" {
		t.Fatal("valid insert produced empty id")
	}
}

func TestAutoRunFirstRunTrigger(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02"

	insertRunnerTask := func(tx pgx.Tx, key string) string {
		t.Helper()
		var id string
		if err := tx.QueryRow(ctx, `
			INSERT INTO tasks.tasks (
				owner_user_id, visibility, goal, status, allow, budget,
				runner_owned, agent_id, open_key, open_digest
			) VALUES ($1::uuid, 'private', 'Trigger check', 'Planning', $2, 2000000, true, $3::uuid, $4::uuid, $5)
			RETURNING id::text`,
			ownerUser, ownerAccess.Allow, agentID, key, strings.Repeat("c", 64)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor)
			VALUES ($1::uuid, 1, '', 'Planning', 'open', 'person')`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	addRun := func(tx pgx.Tx, taskID, state string) {
		t.Helper()
		var runID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, $2) RETURNING id::text`,
			taskID, state).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			VALUES ($1::uuid, 1, '', $2, 'admit')`, runID, state); err != nil {
			t.Fatal(err)
		}
	}

	// Zero runs -> commit fails with 'tasks: runner open'.
	zeroKey := uuid.NewString()
	appPool := pgtest.App(t, owner)
	runTx := func(fn func(pgx.Tx)) error {
		tx, err := appPool.Begin(ctx)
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
			ownerUser, ownerAccess.Allow); err != nil {
			t.Fatal(err)
		}
		fn(tx)
		return tx.Commit(ctx)
	}

	err := runTx(func(tx pgx.Tx) {
		insertRunnerTask(tx, zeroKey)
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: runner open" {
		t.Fatalf("0 runs commit err = %v, want P0001 tasks: runner open", err)
	}

	// Two runs -> commit fails with 'tasks: runner open'.
	twoKey := uuid.NewString()
	err = runTx(func(tx pgx.Tx) {
		id := insertRunnerTask(tx, twoKey)
		addRun(tx, id, "admitted")
		addRun(tx, id, "queued")
	})
	pgErr = nil
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: runner open" {
		t.Fatalf("2 runs commit err = %v, want P0001 tasks: runner open", err)
	}

	// One queued run -> commit succeeds.
	queuedKey := uuid.NewString()
	if err := runTx(func(tx pgx.Tx) {
		id := insertRunnerTask(tx, queuedKey)
		addRun(tx, id, "queued")
	}); err != nil {
		t.Fatalf("1 queued run commit = %v", err)
	}

	// One admitted run -> commit succeeds.
	admittedKey := uuid.NewString()
	if err := runTx(func(tx pgx.Tx) {
		id := insertRunnerTask(tx, admittedKey)
		addRun(tx, id, "admitted")
	}); err != nil {
		t.Fatalf("1 admitted run commit = %v", err)
	}
}

type preInsertingEnqueuer struct {
	t     *testing.T
	owner *pgxpool.Pool
	inner *jobs.Client
}

func (p preInsertingEnqueuer) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	outside, err := p.owner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	preRes, err := p.inner.InsertTx(ctx, outside, args, opts)
	if err != nil {
		_ = outside.Rollback(ctx)
		return nil, err
	}
	if preRes == nil || preRes.UniqueSkippedAsDuplicate {
		_ = outside.Rollback(ctx)
		p.t.Fatalf("pre-insert unexpectedly skipped: %#v", preRes)
	}
	if err := outside.Commit(ctx); err != nil {
		return nil, err
	}
	res, err := p.inner.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return nil, err
	}
	if res == nil || !res.UniqueSkippedAsDuplicate {
		p.t.Fatalf("second InsertTx did not report UniqueSkippedAsDuplicate: %#v", res)
	}
	return res, nil
}

type emptyResultEnqueuer struct{}

func (emptyResultEnqueuer) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return &rivertype.JobInsertResult{}, nil
}

type failingLookupOpener struct {
	inner     app.AutoOpener
	err       error
	openCalls int
}

func (f *failingLookupOpener) LookupOpenKey(context.Context, app.Access, string) (bool, string, app.TaskView, error) {
	return false, "", app.TaskView{}, f.err
}

func (f *failingLookupOpener) OpenAuto(ctx context.Context, access app.Access, in app.AutoOpenInput) (app.AutoOpenResult, error) {
	f.openCalls++
	return f.inner.OpenAuto(ctx, access, in)
}

func allowAgents(ids ...string) func(context.Context, string, string) (domain.PlanApproval, bool, error) {
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	return func(_ context.Context, _, agentID string) (domain.PlanApproval, bool, error) {
		return domain.PlanApprovalRisky, allowed[agentID], nil
	}
}

func TestAutoRunOneTransactionAndConfirmedEnqueue(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}

	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03"
	newHTTPWith := func(enq jobs.Enqueuer, autoOpener app.AutoOpener, workerReady bool, usable func(context.Context, string, string) (domain.PlanApproval, bool, error)) http.Handler {
		store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enq, RunnerReady: func() bool { return true }}
		if autoOpener == nil {
			autoOpener = store
		}
		mux := http.NewServeMux()
		httpapi.Handler{
			Book:                 store,
			AutoOpen:             autoOpener,
			List:                 store,
			View:                 store,
			TaskWorkerRegistered: func() bool { return workerReady },
			AgentUsable:          usable,
			Access: func(r *http.Request) (app.Access, bool) {
				audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
				return ownerAccess, true
			},
		}.Mount(mux, nil)
		return audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)
	}
	newHTTP := func(enq jobs.Enqueuer, workerReady bool, usable func(context.Context, string, string) (domain.PlanApproval, bool, error)) http.Handler {
		return newHTTPWith(enq, nil, workerReady, usable)
	}

	assertZeroWrites := func(label, key string) {
		t.Helper()
		var tasksCount, eventsCount, runsCount, auditCount int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key).Scan(&tasksCount); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.task_events`).Scan(&eventsCount); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.runs`).Scan(&runsCount); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action IN ('task.create', 'task.run') AND outcome = 'success'`).Scan(&auditCount); err != nil {
			t.Fatal(err)
		}
		if tasksCount != 0 || eventsCount != 0 || runsCount != 0 || auditCount != 0 {
			t.Fatalf("%s: tasks=%d events=%d runs=%d audit=%d, want all 0", label, tasksCount, eventsCount, runsCount, auditCount)
		}
	}

	// 1. Pre-inserted River job with same unique args causes UniqueSkippedAsDuplicate after writes -> 503 and full rollback.
	dupKey := uuid.NewString()
	hDup := newHTTP(preInsertingEnqueuer{t: t, owner: owner, inner: riverClient}, true, allowAgents(agentID))
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Rollback on skipped job","auto_run":true,"agent_id":"`+agentID+`"}`))
	req.Header.Set("Idempotency-Key", dupKey)
	rec := httptest.NewRecorder()
	hDup.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"error":"task runner unavailable"}` {
		t.Fatalf("dup skip = %d %s, want 503 task runner unavailable", rec.Code, rec.Body.String())
	}
	assertZeroWrites("dup skip", dupKey)

	// 2. Worker not registered -> 503 before any write (even without pre-inserted job).
	noWorkerKey := uuid.NewString()
	hNoWorker := newHTTP(riverClient, false, allowAgents(agentID))
	req2 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"No worker registered","auto_run":true,"agent_id":"`+agentID+`"}`))
	req2.Header.Set("Idempotency-Key", noWorkerKey)
	rec2 := httptest.NewRecorder()
	hNoWorker.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec2.Body.String()) != `{"error":"task runner unavailable"}` {
		t.Fatalf("unregistered worker = %d %s, want 503 task runner unavailable", rec2.Code, rec2.Body.String())
	}
	assertZeroWrites("unregistered worker", noWorkerKey)

	// 3. Nil enqueuer -> 503 before any write.
	nilEnqKey := uuid.NewString()
	hNilEnq := newHTTP(nil, true, allowAgents(agentID))
	req3 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Nil enqueuer","auto_run":true,"agent_id":"`+agentID+`"}`))
	req3.Header.Set("Idempotency-Key", nilEnqKey)
	rec3 := httptest.NewRecorder()
	hNilEnq.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec3.Body.String()) != `{"error":"task runner unavailable"}` {
		t.Fatalf("nil enqueuer = %d %s, want 503 task runner unavailable", rec3.Code, rec3.Body.String())
	}
	assertZeroWrites("nil enqueuer", nilEnqKey)

	// 4. Enqueuer returning an empty result (res.Job == nil) -> 503 and full rollback.
	emptyResKey := uuid.NewString()
	hEmptyRes := newHTTP(emptyResultEnqueuer{}, true, allowAgents(agentID))
	req4 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Empty enqueue result","auto_run":true,"agent_id":"`+agentID+`"}`))
	req4.Header.Set("Idempotency-Key", emptyResKey)
	rec4 := httptest.NewRecorder()
	hEmptyRes.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec4.Body.String()) != `{"error":"task runner unavailable"}` {
		t.Fatalf("empty enqueue result = %d %s, want 503 task runner unavailable", rec4.Code, rec4.Body.String())
	}
	assertZeroWrites("empty enqueue result", emptyResKey)

	// 5. Agent not in allowed set -> 400 "agent not usable" and zero writes.
	badAgentKey := uuid.NewString()
	hBadAgent := newHTTP(riverClient, true, allowAgents(agentID))
	req5 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Unusable agent","auto_run":true,"agent_id":"018f3b2c-7a10-7c4a-8e11-dddddddddddd"}`))
	req5.Header.Set("Idempotency-Key", badAgentKey)
	rec5 := httptest.NewRecorder()
	hBadAgent.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusBadRequest || strings.TrimSpace(rec5.Body.String()) != `{"error":"agent not usable"}` {
		t.Fatalf("disallowed agent = %d %s, want 400 agent not usable", rec5.Code, rec5.Body.String())
	}
	assertZeroWrites("disallowed agent", badAgentKey)

	// 6. Agent-check error -> 503 and zero writes.
	agentErrKey := uuid.NewString()
	hAgentErr := newHTTP(riverClient, true, func(context.Context, string, string) (domain.PlanApproval, bool, error) {
		return "", false, errors.New("agent store unavailable")
	})
	req6 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Agent check error","auto_run":true,"agent_id":"`+agentID+`"}`))
	req6.Header.Set("Idempotency-Key", agentErrKey)
	rec6 := httptest.NewRecorder()
	hAgentErr.ServeHTTP(rec6, req6)
	if rec6.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec6.Body.String()) != `{"error":"task runner unavailable"}` {
		t.Fatalf("agent check error = %d %s, want 503 task runner unavailable", rec6.Code, rec6.Body.String())
	}
	assertZeroWrites("agent check error", agentErrKey)

	// 7. Nil agent checker -> 503 and zero writes.
	nilAgentKey := uuid.NewString()
	hNilAgent := newHTTP(riverClient, true, nil)
	req7 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Nil agent checker","auto_run":true,"agent_id":"`+agentID+`"}`))
	req7.Header.Set("Idempotency-Key", nilAgentKey)
	rec7 := httptest.NewRecorder()
	hNilAgent.ServeHTTP(rec7, req7)
	if rec7.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec7.Body.String()) != `{"error":"task runner unavailable"}` {
		t.Fatalf("nil agent checker = %d %s, want 503 task runner unavailable", rec7.Code, rec7.Body.String())
	}
	assertZeroWrites("nil agent checker", nilAgentKey)

	// 8. Key-lookup error -> fails closed (500) before OpenAuto and writes zero rows.
	lookupErrKey := uuid.NewString()
	failingOpener := &failingLookupOpener{
		inner: postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient},
		err:   errors.New("open key lookup failed"),
	}
	hLookupErr := newHTTPWith(riverClient, failingOpener, true, allowAgents(agentID))
	req8 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Key lookup error","auto_run":true,"agent_id":"`+agentID+`"}`))
	req8.Header.Set("Idempotency-Key", lookupErrKey)
	rec8 := httptest.NewRecorder()
	hLookupErr.ServeHTTP(rec8, req8)
	if rec8.Code != http.StatusInternalServerError || strings.TrimSpace(rec8.Body.String()) != `{"error":"task"}` {
		t.Fatalf("key lookup error = %d %s, want 500 task", rec8.Code, rec8.Body.String())
	}
	if failingOpener.openCalls != 0 {
		t.Fatalf("OpenAuto calls after lookup error = %d, want 0", failingOpener.openCalls)
	}
	assertZeroWrites("key lookup error", lookupErrKey)
}

func TestAutoRunIdempotenceReplay(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04"
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient, RunnerReady: func() bool { return true }}
	mux := http.NewServeMux()
	httpapi.Handler{
		Book:                 store,
		AutoOpen:             store,
		List:                 store,
		View:                 store,
		TaskWorkerRegistered: func() bool { return true },
		AgentUsable:          allowAgents(agentID),
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
			return ownerAccess, true
		},
	}.Mount(mux, nil)
	served := audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)

	key := uuid.NewString()
	body := `{"goal":"  Idempotent auto task  ","auto_run":true,"agent_id":"` + strings.ToUpper(agentID) + `"}`

	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		return rec
	}

	first := post()
	if first.Code != http.StatusCreated {
		t.Fatalf("first open = %d %s, want 201", first.Code, first.Body.String())
	}
	var auditBeforeReplay int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending`).Scan(&auditBeforeReplay); err != nil {
		t.Fatal(err)
	}
	second := post()
	if second.Code != http.StatusOK {
		t.Fatalf("replay open = %d %s, want 200", second.Code, second.Body.String())
	}

	var firstJSON, secondJSON map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &firstJSON); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(firstJSON, secondJSON) {
		t.Fatalf("replay JSON differs:\nfirst:  %#v\nsecond: %#v", firstJSON, secondJSON)
	}
	if firstJSON["runner_owned"] != true || firstJSON["agent_id"] != agentID || firstJSON["run_state"] != "admitted" || firstJSON["can_control"] != true {
		t.Fatalf("unexpected auto_run fields: %#v", firstJSON)
	}

	taskID, _ := firstJSON["id"].(string)
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE owner_user_id = $1::uuid`, ownerUser); got != 1 {
		t.Fatalf("task count = %d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, taskID); got != 1 {
		t.Fatalf("run count = %d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID); got != 1 {
		t.Fatalf("river job count = %d, want 1", got)
	}

	// Verify stored digest matches canonical sha256 and second request recorded NoChange (no extra audit rows).
	wantSum := sha256.Sum256([]byte(`{"auto_run":true,"goal":"Idempotent auto task","agent_id":"` + agentID + `","budget":2000000}`))
	wantDigest := hex.EncodeToString(wantSum[:])
	var storedDigest string
	if err := owner.QueryRow(ctx, `SELECT open_digest FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&storedDigest); err != nil {
		t.Fatal(err)
	}
	if storedDigest != wantDigest {
		t.Fatalf("stored open_digest = %q, want %q", storedDigest, wantDigest)
	}
	var createAudit, runAudit, unrecordedAudit, auditAfterReplay int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.create'`).Scan(&createAudit); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'task.run'`).Scan(&runAudit); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE reason = 'unrecorded'`).Scan(&unrecordedAudit); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending`).Scan(&auditAfterReplay); err != nil {
		t.Fatal(err)
	}
	if createAudit != 1 || runAudit != 1 || unrecordedAudit != 0 || auditAfterReplay != auditBeforeReplay {
		t.Fatalf("audit counts create=%d run=%d unrecorded=%d before=%d after=%d, want 1/1/0/equal", createAudit, runAudit, unrecordedAudit, auditBeforeReplay, auditAfterReplay)
	}
}

func newAutoRunTestHTTP(t *testing.T, owner, appPool *pgxpool.Pool, enq jobs.Enqueuer, usable func(context.Context, string, string) (domain.PlanApproval, bool, error), caller *app.Access) http.Handler {
	t.Helper()
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enq, RunnerReady: func() bool { return true }}
	mux := http.NewServeMux()
	httpapi.Handler{
		Book:                 store,
		AutoOpen:             store,
		List:                 store,
		View:                 store,
		Approvals:            store,
		StepUp:               func(*http.Request) bool { return true },
		TaskWorkerRegistered: func() bool { return true },
		AgentUsable:          usable,
		Access: func(r *http.Request) (app.Access, bool) {
			a := ownerAccess
			if caller != nil {
				a = *caller
			}
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: a.UserID, CredentialType: "session"})
			return a, true
		},
	}.Mount(mux, nil)
	return audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)
}

func TestAutoRunIdempotenceAndSlotConcurrency(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}

	const agentA = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa11"
	const agentB = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa12"
	allowedAgents := map[string]bool{agentA: true, agentB: true}
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, func(_ context.Context, _, id string) (domain.PlanApproval, bool, error) {
		return domain.PlanApprovalRisky, allowedAgents[id], nil
	}, nil)

	key1 := uuid.NewString()

	post := func(body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		return rec
	}

	// 1. Open once, then reuse key with different goal / agent_id / budget -> 409.
	rec1 := post(`{"goal":"Original goal","auto_run":true,"agent_id":"`+agentA+`","budget":2000000}`, key1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first open = %d %s, want 201", rec1.Code, rec1.Body.String())
	}
	var firstJSON map[string]any
	if err := json.Unmarshal(rec1.Body.Bytes(), &firstJSON); err != nil {
		t.Fatal(err)
	}
	for _, mismatch := range []struct {
		name string
		body string
	}{
		{name: "different goal", body: `{"goal":"Changed goal","auto_run":true,"agent_id":"` + agentA + `","budget":2000000}`},
		{name: "different agent_id", body: `{"goal":"Original goal","auto_run":true,"agent_id":"` + agentB + `","budget":2000000}`},
		{name: "different budget", body: `{"goal":"Original goal","auto_run":true,"agent_id":"` + agentA + `","budget":3000000}`},
	} {
		rec := post(mismatch.body, key1)
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != `{"error":"idempotency key reused"}` {
			t.Fatalf("%s: got %d %s, want 409 idempotency key reused", mismatch.name, rec.Code, rec.Body.String())
		}
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE owner_user_id = $1::uuid`, ownerUser); got != 1 {
		t.Fatalf("tasks after mismatches = %d, want 1", got)
	}

	// 2. Replay after agent was disabled -> still 200 with equal JSON.
	allowedAgents[agentA] = false
	replayDisabled := post(`{"goal":"Original goal","auto_run":true,"agent_id":"`+agentA+`","budget":2000000}`, key1)
	if replayDisabled.Code != http.StatusOK {
		t.Fatalf("replay after disable = %d %s, want 200", replayDisabled.Code, replayDisabled.Body.String())
	}
	var replayJSON map[string]any
	if err := json.Unmarshal(replayDisabled.Body.Bytes(), &replayJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(firstJSON, replayJSON) {
		t.Fatalf("replay after disable JSON differs:\nfirst:  %#v\nsecond: %#v", firstJSON, replayJSON)
	}
	allowedAgents[agentA] = true

	// 3. Concurrent same-key opens (forced interleave via advisory lock before commit) -> one 201, one 200, one task.
	raceSameKey := uuid.NewString()
	lockTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			recs[idx] = post(`{"goal":"Same key race","auto_run":true,"agent_id":"`+agentA+`"}`, raceSameKey)
		}(i)
	}
	waitForAdvisoryWaiters(t, owner, 2)
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	var codes [2]int
	codes[0], codes[1] = recs[0].Code, recs[1].Code
	if !((codes[0] == http.StatusCreated && codes[1] == http.StatusOK) || (codes[0] == http.StatusOK && codes[1] == http.StatusCreated)) {
		t.Fatalf("same-key race codes = %v (%s / %s), want one 201 and one 200", codes, recs[0].Body.String(), recs[1].Body.String())
	}
	var raceJSON0, raceJSON1 map[string]any
	if err := json.Unmarshal(recs[0].Body.Bytes(), &raceJSON0); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(recs[1].Body.Bytes(), &raceJSON1); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(raceJSON0, raceJSON1) {
		t.Fatalf("same-key race JSON differs:\n0: %#v\n1: %#v", raceJSON0, raceJSON1)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, raceSameKey); got != 1 {
		t.Fatalf("same-key race tasks = %d, want 1", got)
	}

	// 4. Two concurrent opens with distinct keys when 1 slot is left (owner already has 2 admitted? Wait: reset or test on fresh state!).
	// Wait: ownerUser currently has 2 admitted runs (key1 + raceSameKey). Let's test 1-slot race on a clean owner or end one run?
	// No: otherUser has 0 admitted runs! Let's use otherUser with 1 admitted run first, then race 2 distinct keys!
	otherOpenAccess := app.Access{UserID: otherUser, Allow: ownerAccess.Allow}
	otherServed := newAutoRunTestHTTP(t, owner, appPool, riverClient, allowAgents(agentA), &otherOpenAccess)
	postOther := func(body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		otherServed.ServeHTTP(rec, req)
		return rec
	}
	if r := postOther(`{"goal":"Slot 1","auto_run":true,"agent_id":"`+agentA+`"}`, uuid.NewString()); r.Code != http.StatusCreated {
		t.Fatalf("slot 1 open = %d %s", r.Code, r.Body.String())
	}

	lockTx2, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx2.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, otherUser); err != nil {
		t.Fatal(err)
	}
	slotRecs := make([]*httptest.ResponseRecorder, 2)
	slotKeys := []string{uuid.NewString(), uuid.NewString()}
	var wgSlots sync.WaitGroup
	for i := range 2 {
		wgSlots.Add(1)
		go func(idx int) {
			defer wgSlots.Done()
			slotRecs[idx] = postOther(`{"goal":"Last slot race","auto_run":true,"agent_id":"`+agentA+`"}`, slotKeys[idx])
		}(i)
	}
	waitForAdvisoryWaiters(t, owner, 2)
	if err := lockTx2.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	wgSlots.Wait()

	states := map[string]int{}
	for i := range 2 {
		if slotRecs[i].Code != http.StatusCreated {
			t.Fatalf("distinct race %d status = %d %s, want 201", i, slotRecs[i].Code, slotRecs[i].Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(slotRecs[i].Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		s, _ := body["run_state"].(string)
		states[s]++
	}
	if states["admitted"] != 1 || states["queued"] != 1 {
		t.Fatalf("distinct last-slot race run_states = %#v, want 1 admitted and 1 queued", states)
	}

	// 5. Direct SQL concurrent two-admission test (proves cap_run's own advisory lock serializes SQL admissions).
	const thirdUser = "018f3b2c-7a10-7c4a-8e11-444444444444"
	thirdAccess := app.Access{UserID: thirdUser, Allow: ownerAccess.Allow}
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}
	var manualIDs [3]string
	for i := range 3 {
		task, err := store.Transition(ctx, thirdAccess, "", domain.Input{Kind: domain.Open, Goal: "SQL cap race"})
		if err != nil {
			t.Fatal(err)
		}
		manualIDs[i] = task.ID
	}
	if _, err := store.Admit(ctx, thirdAccess, manualIDs[0], ""); err != nil {
		t.Fatal(err)
	}

	raceCtx, cancelRace := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRace()

	beginAppTx := func(txCtx context.Context) (pgx.Tx, int32, error) {
		tx, err := appPool.Begin(txCtx)
		if err != nil {
			return nil, 0, err
		}
		if _, err := tx.Exec(txCtx, `
			SELECT set_config('upmo.user_id', $1, true),
			       set_config('upmo.allow', $2, true),
			       set_config('upmo.teams', '{}', true),
			       set_config('upmo.shared_view', '{}', true),
			       set_config('upmo.shared_edit', '{}', true)`,
			thirdUser, thirdAccess.Allow); err != nil {
			rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = tx.Rollback(rbCtx)
			cancel()
			return nil, 0, err
		}
		var pid int32
		if err := tx.QueryRow(txCtx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = tx.Rollback(rbCtx)
			cancel()
			return nil, 0, err
		}
		return tx, pid, nil
	}

	type pidResult struct {
		pid int32
		err error
	}
	tx1PIDCh := make(chan pidResult, 1)
	tx2PIDCh := make(chan pidResult, 1)
	tx1Inserted := make(chan error, 1)
	releaseTx1 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseTx1) })
	}
	tx2Inserted := make(chan error, 1)
	tx1Err := make(chan error, 1)
	tx2Err := make(chan error, 1)

	var wgSQL sync.WaitGroup
	defer func() {
		cancelRace()
		release()
		wgSQL.Wait()
	}()

	wgSQL.Add(1)
	go func() {
		defer wgSQL.Done()
		tx1, pid, err := beginAppTx(raceCtx)
		tx1PIDCh <- pidResult{pid: pid, err: err}
		if err != nil {
			tx1Inserted <- err
			tx1Err <- err
			return
		}
		defer func() {
			rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = tx1.Rollback(rbCtx)
		}()

		var runID string
		err = tx1.QueryRow(raceCtx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted') RETURNING id::text`, manualIDs[1]).Scan(&runID)
		tx1Inserted <- err
		if err != nil {
			tx1Err <- err
			return
		}
		select {
		case <-releaseTx1:
		case <-raceCtx.Done():
			tx1Err <- raceCtx.Err()
			return
		}
		if _, err := tx1.Exec(raceCtx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'admitted', 'admit')`, runID); err != nil {
			tx1Err <- err
			return
		}
		tx1Err <- tx1.Commit(raceCtx)
	}()

	p1 := <-tx1PIDCh
	ins1 := <-tx1Inserted
	if p1.err != nil || ins1 != nil {
		cancelRace()
		release()
		wgSQL.Wait()
		t.Fatalf("tx1 setup = pidErr:%v insertErr:%v", p1.err, ins1)
	}
	tx1PID := p1.pid

	wgSQL.Add(1)
	go func() {
		defer wgSQL.Done()
		tx2, pid, err := beginAppTx(raceCtx)
		tx2PIDCh <- pidResult{pid: pid, err: err}
		if err != nil {
			tx2Inserted <- err
			tx2Err <- err
			return
		}
		defer func() {
			rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = tx2.Rollback(rbCtx)
		}()

		var runID string
		err = tx2.QueryRow(raceCtx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted') RETURNING id::text`, manualIDs[2]).Scan(&runID)
		tx2Inserted <- err
		if err != nil {
			tx2Err <- err
			return
		}
		if _, err := tx2.Exec(raceCtx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'admitted', 'admit')`, runID); err != nil {
			tx2Err <- err
			return
		}
		tx2Err <- tx2.Commit(raceCtx)
	}()

	p2 := <-tx2PIDCh
	if p2.err != nil {
		cancelRace()
		release()
		wgSQL.Wait()
		t.Fatalf("begin tx2 = %v", p2.err)
	}
	tx2PID := p2.pid

	// Either tx2 immediately finished its INSERT (meaning cap_run had no advisory lock!) or it blocks on tx1's advisory lock.
	blocked := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-tx2Inserted:
			release()
			wgSQL.Wait()
			tx2CommitErr := <-tx2Err
			t.Fatalf("direct SQL second admission did not wait on cap_run advisory lock (insertErr=%v, commitErr=%v)", err, tx2CommitErr)
		default:
		}
		var isBlocked bool
		if err := owner.QueryRow(raceCtx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity a
				JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
				WHERE a.datname = current_database()
				  AND a.pid = $2
				  AND a.wait_event_type = 'Lock'
				  AND a.wait_event = 'advisory'
				  AND $1 = ANY(pg_blocking_pids(a.pid))
			)`, tx1PID, tx2PID).Scan(&isBlocked); err != nil {
			cancelRace()
			release()
			wgSQL.Wait()
			t.Fatalf("probe advisory waiter: %v", err)
		}
		if isBlocked {
			blocked = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !blocked {
		cancelRace()
		release()
		wgSQL.Wait()
		t.Fatalf("timed out waiting for tx2 (pid %d) to block on tx1 (pid %d) advisory lock", tx2PID, tx1PID)
	}
	release()
	wgSQL.Wait()
	if err := <-tx1Err; err != nil {
		t.Fatalf("tx1 commit = %v", err)
	}
	if err := <-tx2Err; err == nil || !strings.Contains(err.Error(), "tasks: cap") {
		t.Fatalf("tx2 err = %v, want tasks: cap", err)
	}
	if got := taskInt(t, owner, `
		SELECT count(*) FROM tasks.runs AS r
		JOIN tasks.tasks AS t ON t.id = r.task_id
		WHERE t.owner_user_id = $1::uuid AND r.state = 'admitted'`, thirdUser); got != 2 {
		t.Fatalf("admitted count = %d, want 2", got)
	}
}

func waitForAdvisoryWaiters(t *testing.T, owner *pgxpool.Pool, want int) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d advisory lock waiters", want)
}

func openAutoTaskInNeedsApproval(t *testing.T, owner, appPool *pgxpool.Pool, enq jobs.Enqueuer, goal string) (taskID, approvalID string) {
	t.Helper()
	ctx := context.Background()
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enq, RunnerReady: func() bool { return true }}
	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa21"
	res, err := store.OpenAuto(ctx, ownerAccess, app.AutoOpenInput{
		Goal:       goal,
		AgentID:    agentID,
		Budget:     domain.DefaultBudget,
		OpenKey:    uuid.NewString(),
		OpenDigest: strings.Repeat("d", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID = res.Task.ID
	var runID string
	if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid`, taskID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"has_impact":true,"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"},{"criterion":2,"text":"Verify output","kind":"rule"}]}]}}]}}`
	worker, closeServer := taskRunnerForReply(t, store, reply)
	defer closeServer()
	if err := worker.RunTaskTurn(ctx, taskJob(app.Task{ID: taskID, Status: domain.Planning, Goal: goal}, app.Run{ID: runID, TaskID: taskID, State: domain.RunAdmitted}, 1, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `SELECT id::text FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending'`, taskID).Scan(&approvalID); err != nil {
		t.Fatal(err)
	}
	return taskID, approvalID
}

func TestAutoRunPlanDecisionsOwnerOnly(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient, RunnerReady: func() bool { return true }}

	taskID, approvalID := openAutoTaskInNeedsApproval(t, owner, appPool, riverClient, "Owner plan decision")
	nonOwners := []struct {
		name   string
		access app.Access
	}{
		{
			name: "shared member",
			access: app.Access{
				UserID: otherUser, Allow: otherAccess.Allow,
				SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
			},
		},
		{
			name: "shared manager",
			access: app.Access{
				UserID: otherUser, Allow: "members:manage,settings:manage,task:view,task:edit",
				SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
			},
		},
		{
			name: "shared admin",
			access: app.Access{
				UserID: adminUser, Allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view",
				SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
			},
		},
	}

	// 1. Go owner check must run BEFORE taking FOR UPDATE OF approval for member, manager, and admin.
	lockTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM tasks.approvals WHERE id = $1::uuid FOR UPDATE`, approvalID); err != nil {
		t.Fatal(err)
	}
	for _, nonOwner := range nonOwners {
		fastCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_, decErr := store.Decide(fastCtx, nonOwner.access, approvalID, domain.Approve)
		cancel()
		if !errors.Is(decErr, app.ErrApprovalOwner) {
			_ = lockTx.Rollback(ctx)
			t.Fatalf("%s Decide while approval locked = %v, want app.ErrApprovalOwner before row lock", nonOwner.name, decErr)
		}
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// 2. HTTP shared member, manager, and admin approve and deny -> 403 "only the owner decides this task", approval still pending.
	var caller app.Access
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, allowAgents(), &caller)
	for _, nonOwner := range nonOwners {
		caller = nonOwner.access
		listed := httptest.NewRecorder()
		served.ServeHTTP(listed, httptest.NewRequest(http.MethodGet, "/api/approvals", nil))
		if listed.Code != http.StatusOK || strings.TrimSpace(listed.Body.String()) != `[]` {
			t.Fatalf("%s approvals = %d %s, want 200 []", nonOwner.name, listed.Code, listed.Body.String())
		}
		for _, action := range []string{"approve", "deny"} {
			req := httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID+"/"+action, strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			served.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != `{"error":"only the owner decides this task"}` {
				t.Fatalf("%s %s = %d %s, want 403 only the owner decides this task", nonOwner.name, action, rec.Code, rec.Body.String())
			}
		}
	}
	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.approvals WHERE id = $1::uuid`, approvalID).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("approval state = %q (%v), want pending", state, err)
	}

	// 3. Invisible caller -> 404.
	caller = otherAccess
	req404 := httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID+"/approve", strings.NewReader(`{}`))
	rec404 := httptest.NewRecorder()
	served.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("invisible approve = %d %s, want 404", rec404.Code, rec404.Body.String())
	}

	// 4. Owner approve -> 200 and continues existing admitted run (next task_run job enqueued).
	caller = ownerAccess
	listed := httptest.NewRecorder()
	served.ServeHTTP(listed, httptest.NewRequest(http.MethodGet, "/api/approvals", nil))
	if listed.Code != http.StatusOK {
		t.Fatalf("owner approvals = %d %s", listed.Code, listed.Body.String())
	}
	pending := decode[[]approvalJSON](t, listed.Body.Bytes())
	if len(pending) != 1 || pending[0].ID != approvalID || pending[0].TaskID != taskID || pending[0].Reason != "plan" || pending[0].State != "pending" {
		t.Fatalf("owner approvals = %+v, want pending plan approval %s", pending, approvalID)
	}
	jobsBefore := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID)
	reqOK := httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID+"/approve", strings.NewReader(`{}`))
	recOK := httptest.NewRecorder()
	served.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("owner approve = %d %s, want 200", recOK.Code, recOK.Body.String())
	}
	if got := decode[approvalJSON](t, recOK.Body.Bytes()); got.ID != approvalID || got.Reason != "plan" || got.State != "approved" {
		t.Fatalf("owner approve = %+v, want approved plan approval %s", got, approvalID)
	}
	if got := taskStatus(t, owner, taskID); got != string(domain.Working) {
		t.Fatalf("status after owner approve = %s, want Working", got)
	}
	jobsAfter := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID)
	if jobsAfter != jobsBefore+1 {
		t.Fatalf("river jobs before=%d after=%d, want +1", jobsBefore, jobsAfter)
	}
}

func TestAutoRunApprovalOwnerTriggerDirectSQL(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner)}

	taskID, approvalID := openAutoTaskInNeedsApproval(t, owner, appPool, riverClient, "Trigger owner approval check")
	nonOwners := []struct {
		name   string
		access app.Access
	}{
		{
			name: "shared member",
			access: app.Access{
				UserID: otherUser, Allow: otherAccess.Allow,
				SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
			},
		},
		{
			name: "shared manager",
			access: app.Access{
				UserID: otherUser, Allow: "members:manage,settings:manage,task:view,task:edit",
				SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
			},
		},
		{
			name: "shared admin",
			access: app.Access{
				UserID: adminUser, Allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view",
				SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
			},
		},
	}

	// Direct upmo_app UPDATE as shared member, manager, or admin to 'approved' or 'denied' -> refused by trigger.
	for _, nonOwner := range nonOwners {
		for _, targetState := range []string{"approved", "denied"} {
			asRole(t, owner, "upmo_app", nonOwner.access, false, func(tx pgx.Tx) {
				_, err := tx.Exec(ctx, `UPDATE tasks.approvals SET state = $2, decided_at = now() WHERE id = $1::uuid`, approvalID, targetState)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: owner decides" {
					t.Fatalf("direct SQL (%s) %s update err = %v, want P0001 tasks: owner decides", nonOwner.name, targetState, err)
				}
			})
		}
	}

	// Editor Fail still moves the task to Failed and closes the approval.
	if _, err := store.Transition(ctx, nonOwners[0].access, taskID, domain.Input{Kind: domain.Fail}); err != nil {
		t.Fatalf("editor Fail = %v", err)
	}
	if got := taskStatus(t, owner, taskID); got != string(domain.Failed) {
		t.Fatalf("status after editor Fail = %s, want Failed", got)
	}
	var state string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.approvals WHERE id = $1::uuid`, approvalID).Scan(&state); err != nil || state != "closed" {
		t.Fatalf("approval state after editor Fail = %q (%v), want closed", state, err)
	}
}

func TestAutoRunTaskJSONFields(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}

	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa31"
	caller := ownerAccess
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, allowAgents(agentID), &caller)

	// Disallowed agent is refused 400 "agent not usable" with zero writes.
	refusedKey := uuid.NewString()
	reqRefused := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Refused agent","auto_run":true,"agent_id":"018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee"}`))
	reqRefused.Header.Set("Idempotency-Key", refusedKey)
	recRefused := httptest.NewRecorder()
	served.ServeHTTP(recRefused, reqRefused)
	if recRefused.Code != http.StatusBadRequest || strings.TrimSpace(recRefused.Body.String()) != `{"error":"agent not usable"}` {
		t.Fatalf("refused agent = %d %s, want 400 agent not usable", recRefused.Code, recRefused.Body.String())
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, refusedKey); got != 0 {
		t.Fatalf("tasks after refused agent = %d, want 0", got)
	}
	reqAuto := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"JSON auto","auto_run":true,"agent_id":"`+agentID+`"}`))
	reqAuto.Header.Set("Idempotency-Key", uuid.NewString())
	recAuto := httptest.NewRecorder()
	served.ServeHTTP(recAuto, reqAuto)
	if recAuto.Code != http.StatusCreated {
		t.Fatalf("open auto = %d %s", recAuto.Code, recAuto.Body.String())
	}
	var autoMap map[string]any
	if err := json.Unmarshal(recAuto.Body.Bytes(), &autoMap); err != nil {
		t.Fatal(err)
	}
	autoID, _ := autoMap["id"].(string)

	reqManual := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"JSON manual"}`))
	recManual := httptest.NewRecorder()
	served.ServeHTTP(recManual, reqManual)
	if recManual.Code != http.StatusCreated {
		t.Fatalf("open manual = %d %s", recManual.Code, recManual.Body.String())
	}
	var manualMap map[string]any
	if err := json.Unmarshal(recManual.Body.Bytes(), &manualMap); err != nil {
		t.Fatal(err)
	}
	manualID, _ := manualMap["id"].(string)

	assertFields := func(label string, m map[string]any, wantRunner bool, wantAgent, wantRunState any, wantControl bool) {
		t.Helper()
		if m["runner_owned"] != wantRunner || m["agent_id"] != wantAgent || m["run_state"] != wantRunState || m["can_control"] != wantControl {
			t.Fatalf("%s fields = (runner_owned=%#v, agent_id=%#v, run_state=%#v, can_control=%#v), want (%v, %v, %v, %v)",
				label, m["runner_owned"], m["agent_id"], m["run_state"], m["can_control"],
				wantRunner, wantAgent, wantRunState, wantControl)
		}
	}

	// Owner list + view for auto-run and manual tasks.
	caller = ownerAccess
	recListOwner := httptest.NewRecorder()
	served.ServeHTTP(recListOwner, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if recListOwner.Code != http.StatusOK {
		t.Fatalf("owner list = %d %s", recListOwner.Code, recListOwner.Body.String())
	}
	var listOwner []map[string]any
	if err := json.Unmarshal(recListOwner.Body.Bytes(), &listOwner); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	for _, item := range listOwner {
		id, _ := item["id"].(string)
		byID[id] = item
	}
	assertFields("owner list auto", byID[autoID], true, agentID, "admitted", true)
	assertFields("owner list manual", byID[manualID], false, nil, nil, true)

	for _, tc := range []struct {
		id           string
		label        string
		wantRunner   bool
		wantAgent    any
		wantRunState any
	}{
		{id: autoID, label: "owner view auto", wantRunner: true, wantAgent: agentID, wantRunState: "admitted"},
		{id: manualID, label: "owner view manual", wantRunner: false, wantAgent: nil, wantRunState: nil},
	} {
		recView := httptest.NewRecorder()
		served.ServeHTTP(recView, httptest.NewRequest(http.MethodGet, "/api/tasks/"+tc.id, nil))
		if recView.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", tc.label, recView.Code, recView.Body.String())
		}
		var got map[string]any
		if err := json.Unmarshal(recView.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		assertFields(tc.label, got, tc.wantRunner, tc.wantAgent, tc.wantRunState, true)
	}

	// Shared member, manager, and admin list + view for auto-run task -> can_control false.
	nonOwners := []struct {
		name   string
		access app.Access
	}{
		{
			name: "shared member",
			access: app.Access{
				UserID: otherUser, Allow: otherAccess.Allow,
				SharedView: "{" + autoID + "}", SharedEdit: "{" + autoID + "}",
			},
		},
		{
			name: "shared manager",
			access: app.Access{
				UserID: otherUser, Allow: "members:manage,settings:manage,task:view,task:edit",
				SharedView: "{" + autoID + "}", SharedEdit: "{" + autoID + "}",
			},
		},
		{
			name: "shared admin",
			access: app.Access{
				UserID: adminUser, Allow: "task:create,task:view,task:edit,task:share,task:delete,members:manage,teams:manage,roles:manage,settings:manage,connectors:manage,audit:view,usage:view",
				SharedView: "{" + autoID + "}", SharedEdit: "{" + autoID + "}",
			},
		},
	}
	for _, nonOwner := range nonOwners {
		caller = nonOwner.access
		recListNonOwner := httptest.NewRecorder()
		served.ServeHTTP(recListNonOwner, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
		if recListNonOwner.Code != http.StatusOK {
			t.Fatalf("%s list = %d %s", nonOwner.name, recListNonOwner.Code, recListNonOwner.Body.String())
		}
		var listNonOwner []map[string]any
		if err := json.Unmarshal(recListNonOwner.Body.Bytes(), &listNonOwner); err != nil {
			t.Fatal(err)
		}
		if len(listNonOwner) != 1 || listNonOwner[0]["id"] != autoID {
			t.Fatalf("%s list = %#v, want single task %s", nonOwner.name, listNonOwner, autoID)
		}
		assertFields(nonOwner.name+" list auto", listNonOwner[0], true, agentID, "admitted", false)

		recViewNonOwner := httptest.NewRecorder()
		served.ServeHTTP(recViewNonOwner, httptest.NewRequest(http.MethodGet, "/api/tasks/"+autoID, nil))
		if recViewNonOwner.Code != http.StatusOK {
			t.Fatalf("%s view = %d %s", nonOwner.name, recViewNonOwner.Code, recViewNonOwner.Body.String())
		}
		var viewNonOwner map[string]any
		if err := json.Unmarshal(recViewNonOwner.Body.Bytes(), &viewNonOwner); err != nil {
			t.Fatal(err)
		}
		assertFields(nonOwner.name+" view auto", viewNonOwner, true, agentID, "admitted", false)
	}
}

func TestAutoRunIgnoresCallerExposureAndPlanFields(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa41"
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, allowAgents(agentID), nil)

	body := `{"goal":"Ignore exposure","auto_run":true,"agent_id":"` + agentID + `","tainted":true,"private_read":true,"plan":{"units":[]},"plan_approval":"never","owner_user_id":"` + otherUser + `","status":"Done"}`
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", uuid.NewString())
	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("open = %d %s, want 201", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	taskID, _ := got["id"].(string)

	var tainted, privateRead, planIsNull bool
	var planApproval, storedOwner, status string
	if err := owner.QueryRow(ctx, `
		SELECT tainted, private_read, plan IS NULL, plan_approval, owner_user_id::text, status
		FROM tasks.tasks
		WHERE id = $1::uuid`, taskID).Scan(&tainted, &privateRead, &planIsNull, &planApproval, &storedOwner, &status); err != nil {
		t.Fatal(err)
	}
	if tainted || privateRead || !planIsNull || planApproval != "risky" || storedOwner != ownerUser || status != "Planning" {
		t.Fatalf("row = (tainted=%t, private_read=%t, planNull=%t, plan_approval=%q, owner=%s, status=%q), want (false, false, true, risky, %s, Planning)",
			tainted, privateRead, planIsNull, planApproval, storedOwner, status, ownerUser)
	}
}

func TestAutoRunCapRunCrossVisibilityDirectSQL(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	store := postgres.Store{Pool: pgtest.App(t, owner), Runner: pgtest.Runner(t, owner)}

	// Owner opens 2 private tasks and admits a run on each.
	for i := range 2 {
		task := openRoot(t, store, "Owner private task")
		run, err := store.Admit(ctx, ownerAccess, task.ID, "")
		if err != nil || run.State != domain.RunAdmitted {
			t.Fatalf("admit private %d = %+v %v", i, run, err)
		}
	}

	// Owner opens a 3rd task shared with otherUser (shared editor cannot see the 2 private tasks).
	shared := openRoot(t, store, "Shared task at owner cap")
	editor := app.Access{
		UserID: otherUser, Allow: otherAccess.Allow,
		SharedView: "{" + shared.ID + "}", SharedEdit: "{" + shared.ID + "}",
	}
	asRole(t, owner, "upmo_app", editor, false, func(tx pgx.Tx) {
		_, err := tx.Exec(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted')`, shared.ID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: cap" {
			t.Fatalf("shared editor direct SQL admit = %v, want P0001 tasks: cap", err)
		}
	})

	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid`, shared.ID); got != 0 {
		t.Fatalf("shared task runs = %d, want 0", got)
	}
	if got := taskInt(t, owner, `
		SELECT count(*) FROM tasks.runs AS r
		JOIN tasks.tasks AS t ON t.id = r.task_id
		WHERE t.owner_user_id = $1::uuid AND r.state = 'admitted'`, ownerUser); got != 2 {
		t.Fatalf("owner admitted runs = %d, want 2", got)
	}
}

func TestAutoRunNulGoalStepUpAndRunsIndex(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}

	// Verify runs_task_idx exists on tasks.runs (task_id, created_at DESC, id DESC).
	var indexDef string
	if err := owner.QueryRow(ctx, `
		SELECT indexdef FROM pg_indexes
		WHERE schemaname = 'tasks' AND tablename = 'runs' AND indexname = 'runs_task_idx'`).Scan(&indexDef); err != nil {
		t.Fatalf("lookup runs_task_idx: %v", err)
	}
	if !strings.Contains(indexDef, "(task_id, created_at DESC, id DESC)") {
		t.Fatalf("runs_task_idx = %q, want (task_id, created_at DESC, id DESC)", indexDef)
	}

	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa51"
	stepUp := false
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient, RunnerReady: func() bool { return true }}
	mux := http.NewServeMux()
	httpapi.Handler{
		Book:                 store,
		AutoOpen:             store,
		List:                 store,
		View:                 store,
		StepUp:               func(*http.Request) bool { return stepUp },
		TaskWorkerRegistered: func() bool { return true },
		AgentUsable:          allowAgents(agentID),
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
			return ownerAccess, true
		},
	}.Mount(mux, nil)
	served := audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)

	post := func(body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		return rec
	}

	// 1. NUL in goal -> 400 "the task input was refused" for both manual and auto-run, zero rows.
	stepUp = true
	nulManual := post(`{"goal":"Manual\u0000NUL"}`, "")
	if nulManual.Code != http.StatusBadRequest || strings.TrimSpace(nulManual.Body.String()) != `{"error":"the task input was refused"}` {
		t.Fatalf("manual NUL goal = %d %s, want 400 the task input was refused", nulManual.Code, nulManual.Body.String())
	}
	nulAutoKey := uuid.NewString()
	nulAuto := post(`{"goal":"Auto\u0000NUL","auto_run":true,"agent_id":"`+agentID+`"}`, nulAutoKey)
	if nulAuto.Code != http.StatusBadRequest || strings.TrimSpace(nulAuto.Body.String()) != `{"error":"the task input was refused"}` {
		t.Fatalf("auto NUL goal = %d %s, want 400 the task input was refused", nulAuto.Code, nulAuto.Body.String())
	}
	var nulCount int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks`).Scan(&nulCount); err != nil {
		t.Fatal(err)
	}
	if nulCount != 0 {
		t.Fatalf("tasks after NUL opens = %d, want 0", nulCount)
	}

	// 2. Step-up: above DefaultBudget without step-up -> 403 and zero rows.
	stepUp = false
	bigKey := uuid.NewString()
	bigBody := `{"goal":"High budget auto","auto_run":true,"agent_id":"` + agentID + `","budget":3000000}`
	rec403 := post(bigBody, bigKey)
	if rec403.Code != http.StatusForbidden || strings.TrimSpace(rec403.Body.String()) != `{"error":"sign in again"}` {
		t.Fatalf("above default without step-up = %d %s, want 403 sign in again", rec403.Code, rec403.Body.String())
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, bigKey); got != 0 {
		t.Fatalf("tasks after step-up refusal = %d, want 0", got)
	}
	var auditCount int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action IN ('task.create', 'task.run') AND outcome = 'success'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 0 {
		t.Fatalf("audit rows after step-up refusal = %d, want 0", auditCount)
	}

	// 3. At DefaultBudget without step-up -> 201.
	defaultKey := uuid.NewString()
	recDefault := post(`{"goal":"Default budget auto","auto_run":true,"agent_id":"`+agentID+`","budget":2000000}`, defaultKey)
	if recDefault.Code != http.StatusCreated {
		t.Fatalf("default budget without step-up = %d %s, want 201", recDefault.Code, recDefault.Body.String())
	}

	// 4. Above DefaultBudget with step-up -> 201, then replay without step-up -> 200 with equal JSON.
	stepUp = true
	rec201 := post(bigBody, bigKey)
	if rec201.Code != http.StatusCreated {
		t.Fatalf("above default with step-up = %d %s, want 201", rec201.Code, rec201.Body.String())
	}
	stepUp = false
	recReplay := post(bigBody, bigKey)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("replay above default without step-up = %d %s, want 200", recReplay.Code, recReplay.Body.String())
	}
	var m201, mReplay map[string]any
	if err := json.Unmarshal(rec201.Body.Bytes(), &m201); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(recReplay.Body.Bytes(), &mReplay); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m201, mReplay) {
		t.Fatalf("replay JSON differs:\n201:    %#v\nreplay: %#v", m201, mReplay)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, bigKey); got != 1 {
		t.Fatalf("tasks for bigKey = %d, want 1", got)
	}
}

// Every gate refusal stops OpenAutoChecked before the real store writes.
func TestAutoGateRefusalsRealStore(t *testing.T) {
	owner := up(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	riverClient, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient, RunnerReady: func() bool { return true }}
	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa09"
	ready := func() bool { return true }
	usable := allowAgents(agentID)
	cases := []struct {
		name string
		gate app.AutoGate
		want error
	}{
		{"worker not registered", app.AutoGate{Registered: func() bool { return false }, AgentUsable: usable}, app.ErrRunnerUnavailable},
		{"nil registered", app.AutoGate{AgentUsable: usable}, app.ErrRunnerUnavailable},
		{"nil agent check", app.AutoGate{Registered: ready}, app.ErrRunnerUnavailable},
		{"agent check error", app.AutoGate{Registered: ready, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
			return "", false, errors.New("agent store unavailable")
		}}, app.ErrRunnerUnavailable},
		{"agent not usable", app.AutoGate{Registered: ready, AgentUsable: allowAgents()}, app.ErrAgentUnusable},
	}
	open := func(gate app.AutoGate, key string) error {
		in := app.AutoOpenInput{Goal: "Gate refusal", AgentID: agentID, Budget: domain.DefaultBudget, OpenKey: key}
		digest, err := app.AutoOpenDigest(in.Goal, in.AgentID, in.Budget)
		if err != nil {
			t.Fatal(err)
		}
		in.OpenDigest = digest
		_, err = app.OpenAutoChecked(ctx, store, gate, ownerAccess, in)
		return err
	}
	for _, tc := range cases {
		key := uuid.NewString()
		if err := open(tc.gate, key); !errors.Is(err, tc.want) {
			t.Fatalf("%s: OpenAutoChecked = %v, want %v", tc.name, err, tc.want)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key); got != 0 {
			t.Fatalf("%s: tasks = %d, want 0", tc.name, got)
		}
	}
	key := uuid.NewString()
	if err := open(app.AutoGate{Registered: ready, AgentUsable: usable}, key); err != nil {
		t.Fatalf("passing gate: %v", err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, key); got != 1 {
		t.Fatalf("passing gate: tasks = %d, want 1", got)
	}
}
