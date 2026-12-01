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
	"testing"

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
