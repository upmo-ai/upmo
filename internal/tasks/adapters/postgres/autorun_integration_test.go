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
		{name: "plan_approval never", mutate: func(r *shapeRow) { r.planApproval = "never" }},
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
	newHTTP := func(enq jobs.Enqueuer, workerReady bool) http.Handler {
		store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enq}
		mux := http.NewServeMux()
		httpapi.Handler{
			Book:                 store,
			AutoOpen:             store,
			List:                 store,
			View:                 store,
			TaskWorkerRegistered: func() bool { return workerReady },
			AgentUsable:          func(context.Context, string, string) (bool, error) { return true, nil },
			Access: func(r *http.Request) (app.Access, bool) {
				audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
				return ownerAccess, true
			},
		}.Mount(mux, nil)
		return audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)
	}

	// 1. Pre-inserted River job with same unique args causes UniqueSkippedAsDuplicate after writes -> 503 and full rollback.
	dupKey := uuid.NewString()
	hDup := newHTTP(preInsertingEnqueuer{t: t, owner: owner, inner: riverClient}, true)
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Rollback on skipped job","auto_run":true,"agent_id":"`+agentID+`"}`))
	req.Header.Set("Idempotency-Key", dupKey)
	rec := httptest.NewRecorder()
	hDup.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("dup skip status = %d body %s, want 503", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"task runner unavailable"`) {
		t.Fatalf("dup skip body = %s, want task runner unavailable", rec.Body.String())
	}

	var tasksCount, eventsCount, runsCount, auditCount int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, dupKey).Scan(&tasksCount); err != nil {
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
		t.Fatalf("after rolled-back enqueue: tasks=%d events=%d runs=%d audit=%d, want all 0", tasksCount, eventsCount, runsCount, auditCount)
	}

	// 2. Worker not registered -> 503 before any write (even without pre-inserted job).
	noWorkerKey := uuid.NewString()
	hNoWorker := newHTTP(riverClient, false)
	req2 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"No worker registered","auto_run":true,"agent_id":"`+agentID+`"}`))
	req2.Header.Set("Idempotency-Key", noWorkerKey)
	rec2 := httptest.NewRecorder()
	hNoWorker.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable || !strings.Contains(rec2.Body.String(), `"task runner unavailable"`) {
		t.Fatalf("unregistered worker = %d %s, want 503 task runner unavailable", rec2.Code, rec2.Body.String())
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, noWorkerKey); got != 0 {
		t.Fatalf("tasks after unregistered worker = %d, want 0", got)
	}

	// 3. Nil enqueuer -> 503 before any write.
	nilEnqKey := uuid.NewString()
	hNilEnq := newHTTP(nil, true)
	req3 := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"goal":"Nil enqueuer","auto_run":true,"agent_id":"`+agentID+`"}`))
	req3.Header.Set("Idempotency-Key", nilEnqKey)
	rec3 := httptest.NewRecorder()
	hNilEnq.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusServiceUnavailable || !strings.Contains(rec3.Body.String(), `"task runner unavailable"`) {
		t.Fatalf("nil enqueuer = %d %s, want 503 task runner unavailable", rec3.Code, rec3.Body.String())
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE open_key = $1::uuid`, nilEnqKey); got != 0 {
		t.Fatalf("tasks after nil enqueuer = %d, want 0", got)
	}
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
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient}
	mux := http.NewServeMux()
	httpapi.Handler{
		Book:                 store,
		AutoOpen:             store,
		List:                 store,
		View:                 store,
		TaskWorkerRegistered: func() bool { return true },
		AgentUsable:          func(context.Context, string, string) (bool, error) { return true, nil },
		Access: func(r *http.Request) (app.Access, bool) {
			audit.WithActor(r.Context(), audit.Actor{Type: "user", ID: ownerUser, CredentialType: "session"})
			return ownerAccess, true
		},
	}.Mount(mux, nil)
	served := audit.Middleware(audit.Routes(), mux, appPool, "brain", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))(mux)

	agentID := "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04"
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

func newAutoRunTestHTTP(t *testing.T, owner, appPool *pgxpool.Pool, enq jobs.Enqueuer, usable func(context.Context, string, string) (bool, error), caller *app.Access) http.Handler {
	t.Helper()
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enq}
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

	var agentEnabled = true
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, func(context.Context, string, string) (bool, error) {
		return agentEnabled, nil
	}, nil)

	const agentA = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa11"
	const agentB = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa12"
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
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"idempotency key reused"`) {
			t.Fatalf("%s: got %d %s, want 409 idempotency key reused", mismatch.name, rec.Code, rec.Body.String())
		}
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE owner_user_id = $1::uuid`, ownerUser); got != 1 {
		t.Fatalf("tasks after mismatches = %d, want 1", got)
	}

	// 2. Replay after agent was disabled -> still 200 with equal JSON.
	agentEnabled = false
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
	agentEnabled = true

	// 3. Concurrent same-key opens (forced interleave via advisory lock before commit) -> one 201, one 200, one task.
	raceSameKey := uuid.NewString()
	lockTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0::bigint))`, ownerUser); err != nil {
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
	otherServed := newAutoRunTestHTTP(t, owner, appPool, riverClient, func(context.Context, string, string) (bool, error) {
		return true, nil
	}, &otherOpenAccess)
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
	if _, err := lockTx2.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0::bigint))`, otherUser); err != nil {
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

	beginAppTx := func() pgx.Tx {
		tx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			SELECT set_config('upmo.user_id', $1, true),
			       set_config('upmo.allow', $2, true),
			       set_config('upmo.teams', '{}', true),
			       set_config('upmo.shared_view', '{}', true),
			       set_config('upmo.shared_edit', '{}', true)`,
			thirdUser, thirdAccess.Allow); err != nil {
			t.Fatal(err)
		}
		return tx
	}

	tx1 := beginAppTx()
	tx2 := beginAppTx()
	defer func() { _ = tx1.Rollback(ctx) }()
	defer func() { _ = tx2.Rollback(ctx) }()

	tx1Inserted := make(chan struct{})
	releaseTx1 := make(chan struct{})
	tx2Inserted := make(chan error, 1)
	tx1Err := make(chan error, 1)
	tx2Err := make(chan error, 1)

	go func() {
		var runID string
		err := tx1.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted') RETURNING id::text`, manualIDs[1]).Scan(&runID)
		close(tx1Inserted)
		if err != nil {
			tx1Err <- err
			return
		}
		<-releaseTx1
		if _, err := tx1.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'admitted', 'admit')`, runID); err != nil {
			tx1Err <- err
			return
		}
		tx1Err <- tx1.Commit(ctx)
	}()

	<-tx1Inserted
	go func() {
		var runID string
		err := tx2.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'admitted') RETURNING id::text`, manualIDs[2]).Scan(&runID)
		tx2Inserted <- err
		if err != nil {
			tx2Err <- err
			return
		}
		if _, err := tx2.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'admitted', 'admit')`, runID); err != nil {
			tx2Err <- err
			return
		}
		tx2Err <- tx2.Commit(ctx)
	}()

	// Either tx2 immediately finished its INSERT (meaning cap_run had no advisory lock!) or it blocks in pg_locks.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-tx2Inserted:
			close(releaseTx1)
			<-tx1Err
			tx2CommitErr := <-tx2Err
			t.Fatalf("direct SQL second admission did not wait on cap_run advisory lock (insertErr=%v, commitErr=%v)", err, tx2CommitErr)
		default:
		}
		var waiting int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseTx1)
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
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: enq}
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
	reply := `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":100,"tool_calls":[{"id":"plan-1","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Check input","kind":"rule"},{"criterion":2,"text":"Verify output","kind":"rule"}]}]}}]}}`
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
	store := postgres.Store{Pool: appPool, Runner: pgtest.Runner(t, owner), Enqueuer: riverClient}

	taskID, approvalID := openAutoTaskInNeedsApproval(t, owner, appPool, riverClient, "Owner plan decision")
	editor := app.Access{
		UserID: otherUser, Allow: otherAccess.Allow,
		SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
	}

	// 1. Go owner check must run BEFORE taking FOR UPDATE OF approval.
	lockTx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM tasks.approvals WHERE id = $1::uuid FOR UPDATE`, approvalID); err != nil {
		t.Fatal(err)
	}
	fastCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, decErr := store.Decide(fastCtx, editor, approvalID, domain.Approve)
	cancel()
	if !errors.Is(decErr, app.ErrApprovalOwner) {
		_ = lockTx.Rollback(ctx)
		t.Fatalf("editor Decide while approval locked = %v, want app.ErrApprovalOwner before row lock", decErr)
	}
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// 2. HTTP shared editor approve and deny -> 403 "only the owner decides this task", approval still pending.
	caller := editor
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, func(context.Context, string, string) (bool, error) { return true, nil }, &caller)
	for _, action := range []string{"approve", "deny"} {
		req := httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID+"/"+action, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"only the owner decides this task"`) {
			t.Fatalf("editor %s = %d %s, want 403 only the owner decides this task", action, rec.Code, rec.Body.String())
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
	jobsBefore := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID)
	reqOK := httptest.NewRequest(http.MethodPost, "/api/approvals/"+approvalID+"/approve", strings.NewReader(`{}`))
	recOK := httptest.NewRecorder()
	served.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("owner approve = %d %s, want 200", recOK.Code, recOK.Body.String())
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
	editor := app.Access{
		UserID: otherUser, Allow: otherAccess.Allow,
		SharedView: "{" + taskID + "}", SharedEdit: "{" + taskID + "}",
	}

	// Direct upmo_app UPDATE as shared editor to 'approved' or 'denied' -> refused by trigger.
	for _, targetState := range []string{"approved", "denied"} {
		asRole(t, owner, "upmo_app", editor, false, func(tx pgx.Tx) {
			_, err := tx.Exec(ctx, `UPDATE tasks.approvals SET state = $2, decided_at = now() WHERE id = $1::uuid`, approvalID, targetState)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "tasks: owner decides" {
				t.Fatalf("direct SQL %s update err = %v, want P0001 tasks: owner decides", targetState, err)
			}
		})
	}

	// Editor Fail still moves the task to Failed and closes the approval.
	if _, err := store.Transition(ctx, editor, taskID, domain.Input{Kind: domain.Fail}); err != nil {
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

	caller := ownerAccess
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, func(context.Context, string, string) (bool, error) { return true, nil }, &caller)

	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa31"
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

	// Shared editor list + view for auto-run task -> can_control false.
	caller = app.Access{
		UserID: otherUser, Allow: otherAccess.Allow,
		SharedView: "{" + autoID + "}", SharedEdit: "{" + autoID + "}",
	}
	recListEditor := httptest.NewRecorder()
	served.ServeHTTP(recListEditor, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if recListEditor.Code != http.StatusOK {
		t.Fatalf("editor list = %d %s", recListEditor.Code, recListEditor.Body.String())
	}
	var listEditor []map[string]any
	if err := json.Unmarshal(recListEditor.Body.Bytes(), &listEditor); err != nil {
		t.Fatal(err)
	}
	if len(listEditor) != 1 || listEditor[0]["id"] != autoID {
		t.Fatalf("editor list = %#v, want single task %s", listEditor, autoID)
	}
	assertFields("editor list auto", listEditor[0], true, agentID, "admitted", false)

	recViewEditor := httptest.NewRecorder()
	served.ServeHTTP(recViewEditor, httptest.NewRequest(http.MethodGet, "/api/tasks/"+autoID, nil))
	if recViewEditor.Code != http.StatusOK {
		t.Fatalf("editor view = %d %s", recViewEditor.Code, recViewEditor.Body.String())
	}
	var viewEditor map[string]any
	if err := json.Unmarshal(recViewEditor.Body.Bytes(), &viewEditor); err != nil {
		t.Fatal(err)
	}
	assertFields("editor view auto", viewEditor, true, agentID, "admitted", false)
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
	served := newAutoRunTestHTTP(t, owner, appPool, riverClient, func(context.Context, string, string) (bool, error) { return true, nil }, nil)

	const agentID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa41"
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
