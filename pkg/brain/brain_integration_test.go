//go:build integration

package brain

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/tasks"
	taskpostgres "github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	taskdomain "github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestBrainNewCreatesConfiguredVolumeDirs(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	cfg := Config{
		Env:          "development",
		PublicURL:    "http://localhost:5173",
		WebAuthnRPID: "localhost",
		ArtifactsDir: filepath.Join(root, "artifacts"),
		KnowledgeDir: filepath.Join(root, "knowledge"),
	}
	withWorker(t, owner, &cfg)
	for start := 0; start < 2; start++ {
		app, err := New(ctx, cfg,
			servingPools(t, owner),
			WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
		if err != nil {
			t.Fatalf("start %d: %v", start, err)
		}
		app.Close()
		for _, dir := range []string{cfg.ArtifactsDir, cfg.KnowledgeDir} {
			info, err := os.Stat(dir)
			wantMode := os.FileMode(0o700)
			if start == 1 {
				wantMode = 0o750
			}
			if err != nil || !info.IsDir() || info.Mode().Perm() != wantMode {
				t.Fatalf("start %d directory %s = %v, %v; want mode %o", start, dir, info, err, wantMode)
			}
			if start == 0 {
				if err := os.Chmod(dir, 0o750); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// brain.New parses UPMO_ENV once: "Development " (accepted by ParseEnv) is
// development for every service client, so each http one-label URL opens.
func TestBrainNewNormalizesEnvForEveryClient(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	key := func(audience string) string {
		return svcsig.KeyPrefix + audience + "_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'k'}, 32))
	}
	cfg := Config{
		Env: "Development ", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		GatewayURL: "http://gateway:8082", GatewayKey: key("gateway"), ChatRoute: "test", TaskWorkers: 1,
		SandboxdURL: "http://sandboxd:8083", SandboxdKey: key("sandboxd"),
		MarkitdownURL: "http://markitdown:8000", MarkitdownKey: key("markitdown"),
	}
	withWorker(t, owner, &cfg)
	app, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("New with Env %q: %v", cfg.Env, err)
	}
	defer app.Close()
	if app.deps.Config.Env != "development" {
		t.Fatalf("deps.Config.Env = %q, want %q", app.deps.Config.Env, "development")
	}
}

func TestBrainRegistersTaskRunWorker(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO identity.users(email,email_hash,email_hash_key_id,name,role_id,joined_at) VALUES('task-runner-owner@example.test',sha256('task-runner-owner@example.test'::bytea),'test','Task Runner Owner',(SELECT id FROM identity.roles WHERE key='owner'),now())`); err != nil {
		t.Fatal(err)
	}
	const userID = "018f3b2c-7a10-7c4a-8e11-111111111111"
	if _, err := owner.Exec(ctx, `INSERT INTO identity.users(id,email,email_hash,email_hash_key_id,name,role_id,joined_at) VALUES($1::uuid,'task-runner@example.test',sha256('task-runner@example.test'::bytea),'test','Task Runner',(SELECT id FROM identity.roles WHERE key='owner'),now())`, userID); err != nil {
		t.Fatal(err)
	}
	var accountID, routeID string
	if err := owner.QueryRow(ctx, `INSERT INTO gateway.provider_accounts(owner_user_id,visibility,team_ids,name,provider,adapter,credential_ref,plan_kind,house,status) VALUES($1::uuid,'everyone','{}'::uuid[],'task-runner','openai','fake','task_runner_key','subscription',false,'Connected') RETURNING id::text`, userID).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.provider_models(account_id,model,position) VALUES($1::uuid,'task-model',1)`, accountID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO gateway.routes(name,capability,installed) VALUES('test','chat',true) RETURNING id::text`).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.route_links(route_id,position,provider_account_id,model) VALUES($1::uuid,1,$2::uuid,'task-model')`, routeID, accountID); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := calls.Add(1)
		w.Header().Set("Content-Type", "application/x-ndjson")
		if call == 1 {
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"plan","name":"submit_plan","arguments":{"units":[{"unit":1,"title":"Plan","criteria":[{"criterion":1,"text":"Review source data","kind":"rule"}] }]}}]}}`)
			return
		}
		if call == 2 {
			_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"done","name":"task_done","arguments":{"summary":"complete"}}]}}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":null,"tool_calls":[{"id":"verdict","name":"submit_verdict","arguments":{"verdicts":[{"unit":1,"criterion":1,"verdict":"pass","reason":"reviewed"}]}}]}}`)
	}))
	defer server.Close()
	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'g'}, 32))
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
		GatewayURL: server.URL, GatewayKey: secret, ChatRoute: "test", TaskWorkers: 1,
	}
	withWorker(t, owner, &cfg)
	brain, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer brain.Close()
	store := taskpostgres.Store{Pool: brain.deps.App, Runner: brain.runner, Enqueuer: brain.deps.Jobs}
	access := taskapp.Access{UserID: userID, Allow: "task:create,task:view,task:edit,task:share,task:delete"}
	agentStore := agents.NewStore(brain.deps.App)
	agent, err := agents.CreateAgent(ctx, agentStore, nil, agents.Access{UserID: userID, Allow: "agent:create,agent:view,agent:edit"}, agents.AgentFields{
		Name: "Task runner agent", Enabled: true, DefaultRoute: "test", PlanApproval: "never", Visibility: agents.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := taskapp.ApplyTransition(ctx, store, access, "", taskdomain.Input{Kind: taskdomain.Open, Goal: "Run task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskapp.ApplyTransition(ctx, store, access, task.ID, taskdomain.Input{Kind: taskdomain.Plan}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET runner_owned=true,agent_id=$2::uuid,flow='light',plan_approval='never' WHERE id=$1::uuid`, task.ID, agent.ID); err != nil {
		t.Fatal(err)
	}
	run, err := taskapp.Admit(ctx, store, access, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	args := taskapp.RunJobArgs{TaskID: task.ID, RunID: run.ID, Seq: 1, UserID: userID}
	opts := args.InsertOpts()
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brain.work.InsertTx(ctx, tx, args, &opts); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := owner.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id=$1::uuid`, task.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == string(taskdomain.Done) {
			if calls.Load() != 3 {
				t.Fatalf("gateway calls=%d, want three task turns", calls.Load())
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("task_run worker did not fail the null-agent task")
}

func TestBrainNewVolumeDirFailureBeforePools(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, volume := range []string{"artifacts", "knowledge"} {
		cfg := Config{Env: "development", PublicURL: "http://localhost:5173"}
		if volume == "artifacts" {
			cfg.ArtifactsDir = filepath.Join(file, "child")
		} else {
			cfg.KnowledgeDir = filepath.Join(file, "child")
		}
		app, err := New(context.Background(), cfg)
		if app != nil {
			app.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "brain: create "+volume+" directory:") {
			t.Fatalf("%s: expected directory error before opening pools, got %v", volume, err)
		}
	}
}

func TestBrainNewAndExtensionOptions(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}

	provKey := svcsig.KeyPrefix + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'p'}, 32))
	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
		ProvisionKeys:   []string{provKey},
	}
	withWorker(t, owner, &cfg)

	extraWorkersCalled := false
	var capturedDeps Deps

	app, err := New(ctx, cfg,
		servingPools(t, owner),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		WithExtraWorkers(func(_ *river.Workers, deps Deps) {
			extraWorkersCalled = true
			capturedDeps = deps
		}),
		WithExtraRoutes(func(mux *http.ServeMux, deps Deps) {
			mux.HandleFunc("GET /api/ee/ping", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(deps.BuildInfo.Version))
			})
		}),
	)
	if err != nil {
		t.Fatalf("brain.New: %v", err)
	}
	defer app.Close()

	if !extraWorkersCalled {
		t.Fatal("WithExtraWorkers hook was not called")
	}
	if capturedDeps.App == nil || capturedDeps.Members == nil || capturedDeps.Identity == nil || capturedDeps.Logger == nil {
		t.Fatalf("Deps missing required fields: %+v", capturedDeps)
	}

	// Custom route registered via WithExtraRoutes works.
	eeRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(eeRec, httptest.NewRequest(http.MethodGet, "/api/ee/ping", nil))
	if eeRec.Code != http.StatusOK || eeRec.Body.String() == "" {
		t.Fatalf("GET /api/ee/ping = %d %q", eeRec.Code, eeRec.Body.String())
	}

	// Provisioning is the worker's route now: brain answers 404 even with
	// provision keys configured.
	statusRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "/api/v1/provision/status", nil))
	if statusRec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/provision/status on brain = %d, want 404", statusRec.Code)
	}

	// The schema heads come through the definer the app role may call.
	versionRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(versionRec, httptest.NewRequest(http.MethodGet, "/version", nil))
	var version struct {
		Schemas map[string]int64 `json:"schema_versions"`
	}
	if err := json.Unmarshal(versionRec.Body.Bytes(), &version); err != nil || versionRec.Code != http.StatusOK || version.Schemas["identity"] != 1 || version.Schemas["platform"] != 1 {
		t.Fatalf("GET /version = %d %s %v", versionRec.Code, versionRec.Body.String(), err)
	}
}

// New built directly from a Config runs the same guard as the loaders, so the
// compose development values refuse brain in production before any pool or
// database is touched. An empty Env is production, like an unset one.
func TestBrainNewRefusesDevelopmentValuesInProduction(t *testing.T) {
	cfg := Config{
		DatabaseAppURL:  "postgres://upmo_app:upmo_app@postgres:5432/upmo?sslmode=disable",
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		GatewayKey:      "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'g'}, 32)),
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		ShutdownTimeout: 2 * time.Second,
	}
	_, err := New(context.Background(), cfg)
	if err == nil || err.Error() != "config: UPMO_GATEWAY_KEY uses a development or weak key; set a unique key or UPMO_ENV=development" {
		t.Fatalf("New err = %v", err)
	}
	if strings.Contains(err.Error(), cfg.DatabaseAppURL) || strings.Contains(err.Error(), cfg.GatewayKey) {
		t.Fatalf("New err holds a value: %v", err)
	}
}

// Invariant 9: brain never holds a master key. New, which brain.Run and every
// embedder call, refuses UPMO_MASTER_KEY or a previous key alone before any
// pool opens, in development too, and starts with neither set.
func TestBrainRefusesTheMasterKey(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
	withWorker(t, owner, &cfg)
	quiet := WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, name := range []string{"UPMO_MASTER_KEY", "UPMO_MASTER_KEY_PREVIOUS_k0"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'q'}, 32)))
			app, err := New(ctx, cfg, servingPools(t, owner), quiet)
			if app != nil {
				app.Close()
			}
			if err == nil || err.Error() != "config: UPMO_MASTER_KEY is refused" {
				t.Fatalf("New with %s = %v, want config: UPMO_MASTER_KEY is refused", name, err)
			}
		})
	}
	app, err := New(ctx, cfg, servingPools(t, owner), quiet)
	if err != nil {
		t.Fatalf("New with no master key: %v", err)
	}
	app.Close()
}

type hookJobArgs struct{}

func (hookJobArgs) Kind() string { return "brain_hook_test" }

type hookJobWorker struct {
	river.WorkerDefaults[hookJobArgs]
	done chan struct{}
}

func (w *hookJobWorker) Work(context.Context, *river.Job[hookJobArgs]) error {
	w.done <- struct{}{}
	return nil
}

func TestExtensionHooksCanEnqueueJobs(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}

	withWorker(t, owner, &cfg)
	var workerJobs, periodicJobs JobClient
	worker := &hookJobWorker{done: make(chan struct{}, 2)}
	app, err := New(ctx, cfg,
		servingPools(t, owner),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		WithExtraWorkers(func(workers *river.Workers, deps Deps) {
			workerJobs = deps.Jobs
			river.AddWorker(workers, worker)
		}),
		WithExtraPeriodic(func(deps Deps) []*river.PeriodicJob {
			periodicJobs = deps.Jobs
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("brain.New: %v", err)
	}
	defer app.Close()

	if workerJobs == nil || periodicJobs == nil {
		t.Fatalf("hooks got Jobs %v and %v, want both set", workerJobs, periodicJobs)
	}
	for name, jobs := range map[string]JobClient{"worker hook": workerJobs, "periodic hook": periodicJobs} {
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.InsertTx(ctx, tx, hookJobArgs{}, nil); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s: InsertTx: %v", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case <-worker.done:
		case <-time.After(10 * time.Second):
			t.Fatal("job inserted through a hook's Jobs never ran")
		}
	}
}

func TestBrainSchedulesTaskReconcile(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
	withWorker(t, owner, &cfg)
	app, err := New(ctx, cfg,
		servingPools(t, owner),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	if err != nil {
		t.Fatalf("brain.New: %v", err)
	}
	defer app.Close()

	// The periodic job runs on start, so brain inserts one task_reconcile job right away.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_reconcile'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("brain inserted no task_reconcile job within 10s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestCreateAutomationRejectsInvalidScheduleBeforeTemplate(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT 'schedule-input@example.test', sha256(convert_to('schedule-input@example.test', 'UTF8')), 'test', 'Schedule input', id, now()
		FROM identity.roles WHERE key='owner'
		RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	tools := chatActionTools{
		tasks:   tasks.NewStore(pgtest.App(t, owner), pgtest.Runner(t, owner), nil),
		members: identity.Members(pgtest.App(t, owner), nil, "", nil, nil),
	}
	_, _, err := tools.CreateAutomation(ctx, chat.Access{UserID: userID}, chat.AccessScope{UserID: userID}, chat.AutomationInput{
		Goal: "Invalid schedule", Name: "Invalid schedule", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", Kind: "cron", Spec: "@daily", BudgetCents: 100,
	})
	if !errors.Is(err, tasks.ErrInput) {
		t.Fatalf("CreateAutomation invalid cron = %v, want %v", err, tasks.ErrInput)
	}
	var templates int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM tasks.templates`).Scan(&templates); err != nil {
		t.Fatal(err)
	}
	if templates != 0 {
		t.Fatalf("templates after invalid schedule = %d, want 0", templates)
	}
}

func TestSchedulerPrivilegesAndPeriodic(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Env: "development", PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost",
		SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, ShutdownTimeout: 2 * time.Second,
	}
	withWorker(t, owner, &cfg)
	app, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	periodic := reflect.ValueOf(tasks.SchedulerPeriodic()).Elem()
	opts := periodic.FieldByName("opts")
	if opts.IsNil() || !opts.Elem().FieldByName("RunOnStart").Bool() {
		t.Fatal("scheduler periodic job does not run on start")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var jobs int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM platform.river_job WHERE kind='automation_scheduler'`).Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		if jobs >= 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("brain inserted no automation_scheduler job within 10s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestFeature_UPM365_UsesIncludesTeamSharedAgentsThroughBrain(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
	withWorker(t, owner, &cfg)
	app, err := New(ctx, cfg,
		servingPools(t, owner),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	if err != nil {
		t.Fatalf("brain.New: %v", err)
	}
	defer app.Close()

	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('owner@example.com', sha256('owner@example.com'::bytea), 'k1', 'Owner', (SELECT id FROM identity.roles WHERE key = 'owner'), now())`); err != nil {
		t.Fatal(err)
	}
	var memberID, otherID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('ada@example.com', sha256('ada@example.com'::bytea), 'k1', 'Ada', (SELECT id FROM identity.roles WHERE key = 'member'), now())
		RETURNING id::text`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('bob@example.com', sha256('bob@example.com'::bytea), 'k1', 'Bob', (SELECT id FROM identity.roles WHERE key = 'member'), now())
		RETURNING id::text`).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	var teamT, otherTeam string
	if err := owner.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ('Team T') RETURNING id::text`).Scan(&teamT); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ('Other team') RETURNING id::text`).Scan(&otherTeam); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO identity.team_members (team_id, user_id)
		VALUES ($1::uuid, $2::uuid), ($3::uuid, $4::uuid)`,
		teamT, memberID, otherTeam, otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `
		INSERT INTO agents.agents (owner_user_id, visibility, team_ids, name, slug, default_model_provider, default_model_id)
		VALUES
		  ($1::uuid, 'team', ARRAY[$2::uuid], 'Team T agent', 'team-t-agent', 'openai', 'm1'),
		  ($1::uuid, 'team', ARRAY[$3::uuid], 'Other team agent', 'other-team-agent', 'openai', 'm1'),
		  ($1::uuid, 'private', '{}'::uuid[], 'Other private agent', 'other-private-agent', 'openai', 'm1')`,
		otherID, teamT, otherTeam); err != nil {
		t.Fatal(err)
	}

	uid, err := identity.ParseUserID(memberID)
	if err != nil {
		t.Fatal(err)
	}
	sessions := identity.Sessions(owner, cfg.SessionIdle, cfg.SessionMaxAge)
	token, _, err := sessions.Start(ctx, uid, "passkey", "")
	if err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: "__Host-upmo_session", Value: token, Path: "/", Secure: true, HttpOnly: true}

	addReq := httptest.NewRequest(http.MethodPost, "/api/providers", strings.NewReader(`{
		"provider":"openai","name":"Member key","adapter":"openai_compat",
		"plan_kind":"metered","base_url":"https://api.example.com",
		"api_key":"sk-ada-aaaa-aaaa-aaaa-aaaa","models":["m1"]
	}`))
	addReq.AddCookie(cookie)
	addRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(addRec, addReq)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/providers = %d %s", addRec.Code, addRec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(addRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	usesReq := httptest.NewRequest(http.MethodGet, "/api/providers/"+created.ID+"/uses", nil)
	usesReq.AddCookie(cookie)
	usesRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(usesRec, usesReq)
	if usesRec.Code != http.StatusOK {
		t.Fatalf("GET /api/providers/%s/uses = %d %s", created.ID, usesRec.Code, usesRec.Body.String())
	}
	var uses struct {
		Routes      []string `json:"routes"`
		Agents      []string `json:"agents"`
		Automations []string `json:"automations"`
	}
	if err := json.Unmarshal(usesRec.Body.Bytes(), &uses); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(uses.Agents, []string{"Team T agent"}) {
		t.Fatalf("uses.agents = %v, want [Team T agent]", uses.Agents)
	}
	if len(uses.Routes) != 0 || len(uses.Automations) != 0 {
		t.Fatalf("uses = %+v, want empty routes and automations", uses)
	}

	if _, err := owner.Exec(ctx, `UPDATE identity.workspace SET allow_member_providers = false WHERE id`); err != nil {
		t.Fatal(err)
	}
	listReq := httptest.NewRequest(http.MethodGet, "/api/providers", nil)
	listReq.AddCookie(cookie)
	listRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/providers = %d %s", listRec.Code, listRec.Body.String())
	}
	var listed []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range listed {
		if row.ID == created.ID {
			found = true
			if row.Status != domain.StatusWorkspaceOff {
				t.Fatalf("provider %s status = %q, want %q", created.ID, row.Status, domain.StatusWorkspaceOff)
			}
		}
	}
	if !found {
		t.Fatalf("provider %s not found in GET /api/providers: %+v", created.ID, listed)
	}

	blockedReq := httptest.NewRequest(http.MethodPost, "/api/providers", strings.NewReader(`{
		"provider":"openai","name":"Blocked key","adapter":"openai_compat",
		"plan_kind":"metered","base_url":"https://api.example.com",
		"api_key":"sk-ada-bbbb-bbbb-bbbb-bbbb","models":["m1"]
	}`))
	blockedReq.AddCookie(cookie)
	blockedRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(blockedRec, blockedReq)
	if blockedRec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/providers with policy off = %d %s, want 403", blockedRec.Code, blockedRec.Body.String())
	}
}

func TestFeature_UPM357_BrainUsageLimitsRoute(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
	withWorker(t, owner, &cfg)
	app, err := New(ctx, cfg,
		servingPools(t, owner),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	if err != nil {
		t.Fatalf("brain.New: %v", err)
	}
	defer app.Close()

	var ownerID, memberID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('owner@example.com', sha256('owner@example.com'::bytea), 'k1', 'Owner', (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		RETURNING id::text`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ('member@example.com', sha256('member@example.com'::bytea), 'k1', 'Member', (SELECT id FROM identity.roles WHERE key = 'member'), now())
		RETURNING id::text`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}

	var tplID, autoID string
	if err := owner.QueryRow(ctx, `
		INSERT INTO tasks.templates (owner_user_id, goal, agent_id, budget)
		VALUES ($1::uuid, 'Daily report', '40000000-0000-7000-8000-000000000099'::uuid, 100)
		RETURNING id::text`, memberID).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(ctx, `
		INSERT INTO tasks.automations (owner_user_id, template_id, name, kind, spec, time_zone)
		VALUES ($1::uuid, $2::uuid, 'Daily report', 'cron', '0 8 * * *', 'UTC')
		RETURNING id::text`, memberID, tplID).Scan(&autoID); err != nil {
		t.Fatal(err)
	}

	sessions := identity.Sessions(owner, cfg.SessionIdle, cfg.SessionMaxAge)
	startCookie := func(userID string) *http.Cookie {
		uid, err := identity.ParseUserID(userID)
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := sessions.Start(ctx, uid, "passkey", "")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: "__Host-upmo_session", Value: tok, Path: "/", Secure: true, HttpOnly: true}
	}
	ownerCookie := startCookie(ownerID)
	memberCookie := startCookie(memberID)

	// Owner sets an automation limit (owned by memberID) through brain.
	putReq := httptest.NewRequest(http.MethodPut, "/api/usage/limits", strings.NewReader(`{"kind":"automation","subject_id":"`+autoID+`","amount_micro_usd":4200}`))
	putReq.AddCookie(ownerCookie)
	putRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("owner PUT automation limit = %d %s", putRec.Code, putRec.Body.String())
	}

	// Owner GET sees the automation row; member GET omits rows.
	ownerGet := httptest.NewRequest(http.MethodGet, "/api/usage/limits", nil)
	ownerGet.AddCookie(ownerCookie)
	ownerGetRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(ownerGetRec, ownerGet)
	if ownerGetRec.Code != http.StatusOK {
		t.Fatalf("owner GET = %d %s", ownerGetRec.Code, ownerGetRec.Body.String())
	}
	var ownerView gateway.UsageLimitsView
	if err := json.Unmarshal(ownerGetRec.Body.Bytes(), &ownerView); err != nil {
		t.Fatal(err)
	}
	if ownerView.Rows == nil || len(*ownerView.Rows) != 1 || (*ownerView.Rows)[0].SubjectID != autoID {
		t.Fatalf("owner view rows = %+v, want automation %s", ownerView.Rows, autoID)
	}

	memberGet := httptest.NewRequest(http.MethodGet, "/api/usage/limits", nil)
	memberGet.AddCookie(memberCookie)
	memberGetRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(memberGetRec, memberGet)
	if memberGetRec.Code != http.StatusOK {
		t.Fatalf("member GET = %d %s", memberGetRec.Code, memberGetRec.Body.String())
	}
	var memberView gateway.UsageLimitsView
	if err := json.Unmarshal(memberGetRec.Body.Bytes(), &memberView); err != nil {
		t.Fatal(err)
	}
	if memberView.Rows != nil {
		t.Fatalf("member view rows = %+v, want nil", *memberView.Rows)
	}
}

// Brain saves provider keys through the worker, so it checks the worker,
// signed, at start: a worker that is gone stops brain before it serves.
func TestBrainStartNeedsAReadyWorker(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
	worker := withWorker(t, owner, &cfg)
	worker.Stop()
	app, err := New(ctx, cfg, servingPools(t, owner), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err == nil {
		app.Close()
	}
	if err == nil || err.Error() != "config: worker is not ready" {
		t.Fatalf("brain.New with the worker down = %v", err)
	}
}
