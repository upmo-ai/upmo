//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// automationFireStore supplies the real queue Fire needs and its passing gate.
func automationFireStore(t *testing.T, owner *pgxpool.Pool) (postgres.Store, app.AutoGate) {
	t.Helper()
	appPool := pgtest.App(t, owner)
	workers := river.NewWorkers()
	app.AddRunWorker(workers, wakeTestRunner{})
	enqueuer, err := jobs.Open(appPool, jobs.WithWorkers(workers))
	if err != nil {
		t.Fatal(err)
	}
	return postgres.Store{
		Pool:        appPool,
		Runner:      pgtest.Runner(t, owner),
		Enqueuer:    enqueuer,
		RunnerReady: func() bool { return true },
	}, app.AutoGate{
		Registered: func() bool { return true },
		AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
			return domain.PlanApprovalAlways, true, nil
		},
	}
}

func TestFireOpensARunnerOwnedTask(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "File the {{kind}}", 40)
	automationID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Morning digest", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * 1", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	taskID, reused, err := app.Fire(context.Background(), store, gate, ownerAccess, automationID, "monday", map[string]string{"kind": "receipts"}, "")
	if err != nil || reused {
		t.Fatalf("Fire = %q reused=%t err=%v", taskID, reused, err)
	}
	var runnerOwned, tainted, openKeyNull bool
	var visibility, status, agentID, approval string
	var budget int64
	if err := owner.QueryRow(context.Background(), `
		SELECT runner_owned, tainted, open_key IS NULL, visibility, status, agent_id::text, budget, plan_approval
		FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&runnerOwned, &tainted, &openKeyNull, &visibility, &status, &agentID, &budget, &approval); err != nil {
		t.Fatal(err)
	}
	if !runnerOwned || tainted || !openKeyNull || visibility != "private" || status != string(domain.Planning) || agentID != "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa" || budget != 40 || approval != string(domain.PlanApprovalAlways) {
		t.Fatalf("task = runner=%t tainted=%t openKeyNull=%t visibility=%q status=%q agent=%q budget=%d approval=%q", runnerOwned, tainted, openKeyNull, visibility, status, agentID, budget, approval)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, taskID); got != 1 {
		t.Fatalf("admitted runs = %d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID); got != 1 {
		t.Fatalf("task_run jobs = %d, want 1", got)
	}
}

func TestFiredTaskIsClaimed(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Claim this", 40)
	automationID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Claim", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	taskID, _, err := app.Fire(context.Background(), store, gate, ownerAccess, automationID, "claim", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid`, taskID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimRun(context.Background(), ownerAccess, taskID, runID, 1)
	if err != nil || claimed.Token == "" || claimed.Status != domain.Planning {
		t.Fatalf("ClaimRun = %+v %v", claimed, err)
	}
}

func TestFireQueuesWhenSlotsAreFull(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	for n := 0; n < domain.UserCap; n++ {
		task := openRoot(t, store, "Use an admission slot")
		if _, err := app.Admit(context.Background(), store, ownerAccess, task.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	templateID := saveAutomationTemplate(t, store, "Queue this", 40)
	automationID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Queue", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	taskID, _, err := app.Fire(context.Background(), store, gate, ownerAccess, automationID, "queued", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var queuedID string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'queued'`, taskID).Scan(&queuedID); err != nil {
		t.Fatal(err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID); got != 0 {
		t.Fatalf("queued task_run jobs = %d, want 0", got)
	}
	var admittedID string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.runs WHERE state = 'admitted' ORDER BY created_at, id LIMIT 1`).Scan(&admittedID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.EndRun(context.Background(), store, ownerAccess, admittedID); err != nil {
		t.Fatal(err)
	}
	swept, err := app.Sweep(context.Background(), store, ownerAccess)
	if err != nil || len(swept) != 1 || swept[0].ID != queuedID || swept[0].State != domain.RunAdmitted {
		t.Fatalf("Sweep = %+v %v", swept, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'task_id' = $1`, taskID); got != 1 {
		t.Fatalf("swept task_run jobs = %d, want 1", got)
	}
}

func TestAutomationTaskInsertPolicy(t *testing.T) {
	owner := up(t)
	store, _ := automationFireStore(t, owner)
	ctx := context.Background()
	createAutomation := func(access app.Access, kind string) string {
		t.Helper()
		spec := "0 9 * * *"
		if kind == domain.KindOnce {
			spec = "2026-12-30T09:00:00Z"
		}
		templateID, err := app.SaveTemplate(ctx, store, access, "", domain.Template{Goal: "Policy", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", Budget: 40})
		if err != nil {
			t.Fatal(err)
		}
		id, err := app.SaveAutomation(ctx, store, access, domain.NewAutomation{Name: "Policy " + kind, TemplateID: templateID, Kind: kind, Spec: spec, TimeZone: "UTC"})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.SetMode(ctx, store, access, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
		return id
	}
	cronID := createAutomation(ownerAccess, domain.KindCron)
	onceID := createAutomation(ownerAccess, domain.KindOnce)
	webhookID := createAutomation(ownerAccess, domain.KindWebhook)
	otherAccess := app.Access{UserID: otherUser, Allow: ownerAccess.Allow}
	otherID := createAutomation(otherAccess, domain.KindCron)
	insert := func(tx pgx.Tx, automationID *string, runnerOwned, tainted bool, openKey *string) (string, error) {
		var id string
		err := tx.QueryRow(ctx, `
			INSERT INTO tasks.tasks (owner_user_id, visibility, goal, status, allow, budget, runner_owned, automation_id, agent_id, plan_approval, tainted, open_key, open_digest)
			VALUES ($1::uuid, 'private', 'Policy task', 'Planning', $2, 40, $3, $4::uuid, $5::uuid, 'risky', $6, $7::uuid, CASE WHEN $7::uuid IS NULL THEN NULL ELSE repeat('a', 64) END)
			RETURNING id::text`, ownerUser, ownerAccess.Allow, runnerOwned, automationID, "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", tainted, openKey).Scan(&id)
		return id, err
	}
	finish := func(tx pgx.Tx, taskID string) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.task_events (task_id, seq, from_status, to_status, input, actor) VALUES ($1::uuid, 1, '', 'Planning', 'open', 'person')`, taskID); err != nil {
			return err
		}
		var runID string
		if err := tx.QueryRow(ctx, `INSERT INTO tasks.runs (task_id, state) VALUES ($1::uuid, 'queued') RETURNING id::text`, taskID).Scan(&runID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input) VALUES ($1::uuid, 1, '', 'queued', 'admit')`, runID)
		return err
	}
	openKey := uuid.NewString()
	offID := createAutomation(ownerAccess, domain.KindCron)
	if err := app.SetMode(ctx, store, ownerAccess, offID, domain.ModeOff); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		automationID *string
		runnerOwned  bool
		tainted      bool
		openKey      *string
		access       app.Access
		want         string
	}{
		{"valid automation", &cronID, true, false, nil, ownerAccess, ""},
		{"valid once automation", &onceID, true, false, nil, ownerAccess, ""},
		{"automation off", &offID, true, false, nil, ownerAccess, "42501"},
		{"other owner", &otherID, true, false, nil, app.Access{UserID: ownerUser, Allow: ownerAccess.Allow + ",members:manage"}, "42501"},
		{"not runner owned", &cronID, false, false, nil, ownerAccess, "42501"},
		{"unknown automation", ptr(uuid.NewString()), true, false, nil, ownerAccess, "42501"},
		{"automation open key", &cronID, true, false, &openKey, ownerAccess, "42501"},
		{"webhook untainted", &webhookID, true, false, nil, ownerAccess, "42501"},
		{"webhook tainted", &webhookID, true, true, nil, ownerAccess, ""},
		{"cron tainted", &cronID, true, true, nil, ownerAccess, ""},
		{"no automation tainted", nil, true, true, &openKey, ownerAccess, "42501"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asRole(t, owner, "upmo_app", tc.access, tc.want == "", func(tx pgx.Tx) {
				id, err := insert(tx, tc.automationID, tc.runnerOwned, tc.tainted, tc.openKey)
				if sqlState(err) != tc.want {
					t.Fatalf("insert = %v (code %s), want %s", err, sqlState(err), tc.want)
				}
				if tc.want == "" && finish(tx, id) != nil {
					t.Fatal("valid runner-owned automation task did not accept its event and run")
				}
			})
		})
	}
}

func TestWebhookFireOpensTainted(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Webhook", 40)
	automationID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Webhook", TemplateID: templateID, Kind: domain.KindWebhook, Spec: "webhook", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	taskID, _, err := app.Fire(context.Background(), store, gate, ownerAccess, automationID, "webhook", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := owner.QueryRow(context.Background(), `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid`, taskID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimRun(context.Background(), ownerAccess, taskID, runID, 1)
	if err != nil || !claimed.Tainted {
		t.Fatalf("ClaimRun = %+v %v, want tainted", claimed, err)
	}
}

func TestFireKeepsTheTaintOfItsSource(t *testing.T) {
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Source", 40)
	automationID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Source", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	plain := openRoot(t, store, "Plain source")
	webhookID, err := app.SaveAutomation(context.Background(), store, ownerAccess, domain.NewAutomation{Name: "Tainted source", TemplateID: templateID, Kind: domain.KindWebhook, Spec: "webhook", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(context.Background(), store, ownerAccess, webhookID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	tainted, _, err := app.Fire(context.Background(), store, gate, ownerAccess, webhookID, "source", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, source string
		want        bool
	}{{"plain", plain.ID, false}, {"tainted", tainted, true}} {
		t.Run(tc.key, func(t *testing.T) {
			id, _, err := app.Fire(context.Background(), store, gate, ownerAccess, automationID, tc.key, nil, tc.source)
			if err != nil {
				t.Fatal(err)
			}
			if got := taskBool(t, owner, `SELECT tainted FROM tasks.tasks WHERE id = $1::uuid`, id); got != tc.want {
				t.Fatalf("tainted = %t, want %t", got, tc.want)
			}
		})
	}
}

func ptr(value string) *string { return &value }

func TestFireRefusesAnUnusableAgent(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, _ := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Unusable agent", 40)
	automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "Unusable", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	gate := app.AutoGate{
		Registered: func() bool { return true },
		AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
			return "", false, nil
		},
	}
	for n := 1; n <= domain.BreakerLimit; n++ {
		if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "unusable-"+string(rune('0'+n)), nil, ""); !errors.Is(err, app.ErrAgentUnusable) {
			t.Fatalf("fire %d = %v, want %v", n, err, app.ErrAgentUnusable)
		}
		failures, mode, reason := automationState(t, owner, automationID)
		if failures != n {
			t.Fatalf("fire %d failures = %d, want %d", n, failures, n)
		}
		if n < domain.BreakerLimit && (mode != domain.ModeOn || reason != "") {
			t.Fatalf("fire %d state = %s %q, want on with no reason", n, mode, reason)
		}
	}
	_, mode, reason := automationState(t, owner, automationID)
	if mode != domain.ModeOff || reason != domain.ReasonBreaker {
		t.Fatalf("breaker state = %s %q, want off %q", mode, reason, domain.ReasonBreaker)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID); got != 0 {
		t.Fatalf("tasks = %d, want 0", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, automationID); got != 0 {
		t.Fatalf("fires = %d, want 0", got)
	}
}

func TestFireWithoutARunnerWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*postgres.Store, *app.AutoGate)
	}{
		{
			name: "worker not registered",
			change: func(_ *postgres.Store, gate *app.AutoGate) {
				gate.Registered = func() bool { return false }
			},
		},
		{
			name: "agent lookup fails",
			change: func(_ *postgres.Store, gate *app.AutoGate) {
				gate.AgentUsable = func(context.Context, string, string) (domain.PlanApproval, bool, error) {
					return "", false, errors.New("agent lookup failed")
				}
			},
		},
		{
			name:   "no enqueuer",
			change: func(store *postgres.Store, _ *app.AutoGate) { store.Enqueuer = nil },
		},
		{
			name: "no enqueuer and an unusable agent",
			change: func(store *postgres.Store, gate *app.AutoGate) {
				store.Enqueuer = nil
				gate.AgentUsable = func(context.Context, string, string) (domain.PlanApproval, bool, error) {
					return "", false, nil
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			owner := up(t)
			store, gate := automationFireStore(t, owner)
			templateID := saveAutomationTemplate(t, store, "No runner", 40)
			automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "No runner", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
			if err != nil {
				t.Fatal(err)
			}
			if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
				t.Fatal(err)
			}
			tc.change(&store, &gate)
			if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "no-runner", nil, ""); !errors.Is(err, app.ErrRunnerUnavailable) {
				t.Fatalf("Fire = %v, want %v", err, app.ErrRunnerUnavailable)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID); got != 0 {
				t.Fatalf("tasks = %d, want 0", got)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id WHERE task.automation_id = $1::uuid`, automationID); got != 0 {
				t.Fatalf("runs = %d, want 0", got)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, automationID); got != 0 {
				t.Fatalf("fires = %d, want 0", got)
			}
			if failures, _, _ := automationState(t, owner, automationID); failures != 0 {
				t.Fatalf("failures = %d, want 0", failures)
			}
		})
	}
}

func TestFireRefusesAChangedAgent(t *testing.T) {
	for _, usable := range []bool{true, false} {
		name := "not usable"
		if usable {
			name = "usable"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			owner := up(t)
			store, _ := automationFireStore(t, owner)
			templateID := saveAutomationTemplate(t, store, "Changed agent", 40)
			automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "Changed agent", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
			if err != nil {
				t.Fatal(err)
			}
			if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
				t.Fatal(err)
			}
			gate := app.AutoGate{
				Registered: func() bool { return true },
				AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
					if _, err := owner.Exec(ctx, `UPDATE tasks.templates SET agent_id = '018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb'::uuid WHERE id = $1::uuid`, templateID); err != nil {
						t.Fatal(err)
					}
					return domain.PlanApprovalAlways, usable, nil
				},
			}
			if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "changed-agent", nil, ""); !errors.Is(err, app.ErrBusy) {
				t.Fatalf("Fire = %v, want %v", err, app.ErrBusy)
			}
			if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID); got != 0 {
				t.Fatalf("tasks = %d, want 0", got)
			}
			if failures, _, _ := automationState(t, owner, automationID); failures != 0 {
				t.Fatalf("failures = %d, want 0", failures)
			}
		})
	}
}

func TestReplayAnswersBeforeTheGate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*postgres.Store, *app.AutoGate)
	}{
		{
			name: "unusable agent",
			change: func(_ *postgres.Store, gate *app.AutoGate) {
				gate.AgentUsable = func(context.Context, string, string) (domain.PlanApproval, bool, error) {
					return "", false, nil
				}
			},
		},
		{
			name:   "no enqueuer",
			change: func(store *postgres.Store, _ *app.AutoGate) { store.Enqueuer = nil },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			owner := up(t)
			store, gate := automationFireStore(t, owner)
			templateID := saveAutomationTemplate(t, store, "Replay first", 40)
			automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "Replay", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
			if err != nil {
				t.Fatal(err)
			}
			if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
				t.Fatal(err)
			}
			first, reused, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "replay", nil, "")
			if err != nil || reused {
				t.Fatalf("first = %q reused=%t err=%v", first, reused, err)
			}
			tc.change(&store, &gate)
			again, reused, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "replay", nil, "")
			if err != nil || !reused || again != first {
				t.Fatalf("replay = %q reused=%t err=%v, want %q true nil", again, reused, err, first)
			}
			if failures, _, _ := automationState(t, owner, automationID); failures != 0 {
				t.Fatalf("failures = %d, want 0", failures)
			}
		})
	}
}

func TestFireTakesTheAdmissionLockFirst(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Lock first", 40)
	automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "Lock first", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	held, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback(ctx) }()
	var pid int32
	if err := held.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := held.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tasks:admit:' || $1::text, 0::bigint))`, ownerUser); err != nil {
		t.Fatal(err)
	}
	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, _, fireErr := app.Fire(ctx, store, gate, ownerAccess, automationID, "lock-first", nil, "")
		done <- result{id: id, err: fireErr}
	}()
	waitAutomationBlocked(t, store.Pool, pid)
	probe, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Rollback(ctx) }()
	var locked string
	if err := probe.QueryRow(ctx, `SELECT id::text FROM tasks.automations WHERE id = $1::uuid FOR UPDATE NOWAIT`, automationID).Scan(&locked); err != nil || locked != automationID {
		t.Fatalf("automation NOWAIT lock = %q %v, want %q nil", locked, err, automationID)
	}
	if err := probe.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.id == "" {
		t.Fatalf("Fire = %q %v, want task id and nil", got.id, got.err)
	}
}

func TestFireRechecksLiveAccess(t *testing.T) {
	for _, gate := range []struct {
		name string
		gate app.AutoGate
	}{
		{name: "passing gate", gate: app.AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
			return domain.PlanApprovalAlways, true, nil
		}}},
		{name: "unusable gate", gate: app.AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) { return "", false, nil }}},
	} {
		for _, missing := range []string{"task:create", "task:edit"} {
			t.Run(gate.name+" without "+missing, func(t *testing.T) {
				ctx := context.Background()
				owner := up(t)
				store, _ := automationFireStore(t, owner)
				templateID := saveAutomationTemplate(t, store, "Live access", 40)
				automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "Live access", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
				if err != nil {
					t.Fatal(err)
				}
				if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
					t.Fatal(err)
				}
				if _, err := owner.Exec(ctx, `
				WITH narrowed AS (
					INSERT INTO identity.roles (name, permissions)
					VALUES ('Narrowed', array_remove(ARRAY['task:create','task:view','task:edit','automation:create','automation:view','automation:edit','agent:view'], $2::text))
					RETURNING id
				)
				UPDATE identity.users SET role_id = (SELECT id FROM narrowed) WHERE id = $1::uuid`, ownerUser, missing); err != nil {
					t.Fatal(err)
				}
				if _, _, err := app.Fire(ctx, store, gate.gate, ownerAccess, automationID, "no-live-access", nil, ""); !errors.Is(err, app.ErrAccess) {
					t.Fatalf("Fire = %v, want %v", err, app.ErrAccess)
				}
				if got := taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID); got != 0 {
					t.Fatalf("tasks = %d, want 0", got)
				}
				if failures, _, _ := automationState(t, owner, automationID); failures != 0 {
					t.Fatalf("failures = %d, want 0", failures)
				}
			})
		}
	}
}

func TestFireRollsBackWhenTheJobFails(t *testing.T) {
	ctx := context.Background()
	owner := up(t)
	store, gate := automationFireStore(t, owner)
	templateID := saveAutomationTemplate(t, store, "Job failure", 40)
	automationID, err := app.SaveAutomation(ctx, store, ownerAccess, domain.NewAutomation{Name: "Job failure", TemplateID: templateID, Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SetMode(ctx, store, ownerAccess, automationID, domain.ModeOn); err != nil {
		t.Fatal(err)
	}
	queueErr := errors.New("queue failed")
	store.Enqueuer = failingEnqueuer{err: queueErr}
	counts := func() [4]int64 {
		return [4]int64{
			taskInt(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id = $1::uuid`, automationID),
			taskInt(t, owner, `SELECT count(*) FROM tasks.runs AS run JOIN tasks.tasks AS task ON task.id = run.task_id WHERE task.automation_id = $1::uuid`, automationID),
			taskInt(t, owner, `SELECT count(*) FROM tasks.automation_fires WHERE automation_id = $1::uuid`, automationID),
			taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action IN ('task.create', 'task.run') AND $1::uuid IS NOT NULL`, automationID),
		}
	}
	before := counts()
	if _, _, err := app.Fire(ctx, store, gate, ownerAccess, automationID, "job-fails", nil, ""); !errors.Is(err, queueErr) {
		t.Fatalf("Fire = %v, want %v", err, queueErr)
	}
	if after := counts(); after != before {
		t.Fatalf("counts after failed fire = %v, want %v", after, before)
	}
	assertOpenCount(t, owner, automationID, 0)
}

func assertOpenCount(t *testing.T, owner *pgxpool.Pool, id string, want int) {
	t.Helper()
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automation_opens WHERE automation_id = $1::uuid`, id); got != want {
		t.Fatalf("ledger rows for %s = %d, want %d", id, got, want)
	}
}

func seedDailyFires(t *testing.T, owner *pgxpool.Pool, store postgres.Store, id string, n int) string {
	t.Helper()
	task := seedOpenedFire(t, owner, store, id, "seed-1")
	if _, err := owner.Exec(t.Context(), `
		INSERT INTO tasks.automation_fires (automation_id, dedup_key, task_id, outcome)
		SELECT $1::uuid, 'seed-' || i, $2::uuid, 'opened' FROM generate_series(2, $3::int) i`, id, task, n); err != nil {
		t.Fatal(err)
	}
	return task
}

func ageOldestOpen(t *testing.T, owner *pgxpool.Pool, id, age string) {
	t.Helper()
	if tag, err := owner.Exec(t.Context(), `
		UPDATE tasks.automation_opens SET opened_at = clock_timestamp() - $2::interval
		WHERE id = (SELECT id FROM tasks.automation_opens WHERE automation_id = $1::uuid ORDER BY opened_at, id LIMIT 1)`, id, age); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age oldest open = %v, %v", tag, err)
	}
}

func dailyRefusal(t *testing.T, reused bool, err error) {
	t.Helper()
	if reused || !errors.Is(err, domain.NotOpened{Outcome: domain.OutcomeRefused, Reason: domain.ReasonDailyLimit}) {
		t.Fatalf("fire = reused:%t err:%v, want new refused/daily_limit", reused, err)
	}
}

func TestDailyLimitCountsOpenedFiresOnly(t *testing.T) {
	ctx := t.Context()
	owner, store, gate, id := schedulerAutomation(t, "0 9 * * *")
	first, reused, err := app.FireManual(ctx, store, gate, ownerAccess, id, "manual", nil)
	if err != nil || reused || first == "" {
		t.Fatalf("manual = %q %t %v", first, reused, err)
	}
	assertOpenCount(t, owner, id, 1)
	if again, reused, err := app.FireManual(ctx, store, gate, ownerAccess, id, "manual", nil); err != nil || !reused || again != first {
		t.Fatalf("replay = %q %t %v", again, reused, err)
	}
	if _, _, err := app.Fire(ctx, store, app.AutoGate{}, ownerAccess, id, "failed", nil, ""); !errors.Is(err, app.ErrRunnerUnavailable) {
		t.Fatalf("failed gate = %v", err)
	}
	setScheduledPending(t, owner, id, "skip", nil)
	if _, _, err := app.FireScheduled(ctx, store, gate, ownerAccess, id, "skip"); !errors.Is(err, domain.NotOpened{Outcome: domain.OutcomeSkipped, Reason: domain.ReasonPreviousOpen}) {
		t.Fatalf("previous open = %v", err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused=true, pause_reason='ended' WHERE id=$1::uuid`, first); err != nil {
		t.Fatal(err)
	}
	setScheduledPending(t, owner, id, "complete", nil)
	if _, err := owner.Exec(ctx, `UPDATE tasks.automation_fires SET fired_at = now() - interval '91 days' WHERE automation_id=$1::uuid AND dedup_key='complete'`, id); err != nil {
		t.Fatal(err)
	}
	assertOpenCount(t, owner, id, 1)
	if task, reused, err := app.FireScheduled(ctx, store, gate, ownerAccess, id, "complete"); err != nil || reused || task == "" {
		t.Fatalf("completion = %q %t %v", task, reused, err)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.automation_fires SET outcome='opened' WHERE automation_id=$1::uuid AND outcome='opened'`, id); err != nil {
		t.Fatal(err)
	}
	assertOpenCount(t, owner, id, 2)
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automation_opens WHERE automation_id=$1::uuid AND opened_at > now() - interval '24 hours'`, id); got != 2 {
		t.Fatalf("live opens after scheduled completion = %d, want 2", got)
	}
	if swept, err := postgres.FireSweep(ctx, owner); err != nil || swept != 1 {
		t.Fatalf("swept claims = %d, %v, want 1", swept, err)
	}
	assertOpenCount(t, owner, id, 2)
}

func TestDailyLimitSurvivesReassign(t *testing.T) {
	ctx := t.Context()
	owner, store, gate, id := schedulerAutomation(t, "0 9 * * *")
	task := seedDailyFires(t, owner, store, id, 100)
	for _, user := range []string{ownerUser, otherUser} {
		if err := app.Reassign(ctx, store, adminAccess, id, user); err != nil {
			t.Fatal(err)
		}
		if err := app.SetMode(ctx, store, app.Access{UserID: user, Allow: ownerAccess.Allow}, id, domain.ModeOn); err != nil {
			t.Fatal(err)
		}
		if user == ownerUser {
			if got, reused, err := app.Fire(ctx, store, gate, ownerAccess, id, "seed-1", nil, ""); err != nil || !reused || got != task {
				t.Fatalf("same owner replay = %q %t %v", got, reused, err)
			}
			assertOpenCount(t, owner, id, 100)
		}
	}
	bo := app.Access{UserID: otherUser, Allow: ownerAccess.Allow}
	_, reused, err := app.FireManual(ctx, store, gate, bo, id, "manual", nil)
	dailyRefusal(t, reused, err)
	_, reused, err = app.Fire(ctx, store, gate, bo, id, "seed-1", nil, "")
	dailyRefusal(t, reused, err)
	setScheduledPending(t, owner, id, "scheduled", nil)
	_, reused, err = app.FireScheduled(ctx, store, gate, bo, id, "scheduled")
	dailyRefusal(t, reused, err)
	for _, key := range []string{"manual", "seed-1", "scheduled"} {
		if got := fireState(t, owner, id, key); got != "refused/daily_limit" {
			t.Fatalf("fire %s = %s", key, got)
		}
	}
	assertOpenCount(t, owner, id, 100)
	ageOldestOpen(t, owner, id, "24 hours")
	if task, reused, err := app.Fire(ctx, store, gate, bo, id, "next", nil, ""); err != nil || reused || task == "" {
		t.Fatalf("after expiry = %q %t %v", task, reused, err)
	}
	_, reused, err = app.Fire(ctx, store, gate, bo, id, "over", nil, "")
	dailyRefusal(t, reused, err)
	assertOpenCount(t, owner, id, 100)
}

func TestDailyLimitGoesWithTheAutomation(t *testing.T) {
	ctx := t.Context()
	owner, store, _, id := schedulerAutomation(t, "0 9 * * *")
	seedOpenedFire(t, owner, store, id, "first")
	b, err := app.DuplicateAutomation(ctx, store, ownerAccess, id)
	if err != nil {
		t.Fatal(err)
	}
	assertOpenCount(t, owner, id, 1)
	assertOpenCount(t, owner, b.ID, 0)
	seedOpenedFire(t, owner, store, b.ID, "second")
	access := ownerAccess
	access.Allow += ",task:delete,automation:delete"
	if err := app.DeleteAutomation(ctx, store, access, id); err != nil {
		t.Fatal(err)
	}
	assertOpenCount(t, owner, id, 0)
	assertOpenCount(t, owner, b.ID, 1)
}

const lockAutomation = `SELECT 1 FROM tasks.automations WHERE id=$1::uuid FOR UPDATE`

func TestDailyLimitRaceAfterReassign(t *testing.T) {
	for _, order := range []string{"two fires", "fire first", "reassign first"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			owner, store, gate, id := schedulerAutomation(t, "0 9 * * *")
			seedDailyFires(t, owner, store, id, 99)
			bo := app.Access{UserID: otherUser, Allow: ownerAccess.Allow}
			in := app.FireInput{AutomationID: id, AgentID: schemaAgent, Dedup: "last"}
			if order == "two fires" {
				if err := app.Reassign(ctx, store, adminAccess, id, otherUser); err != nil {
					t.Fatal(err)
				}
				if err := app.SetMode(ctx, store, bo, id, domain.ModeOn); err != nil {
					t.Fatal(err)
				}
				tx := holdWebhookRow(t, owner, lockAutomation, id)
				first := startFire(t, store, bo, in)
				pid := waitUntilBlocked(t, owner, automationPID(t, tx), "", first.done)
				in.Dedup = "extra"
				second := startFire(t, store, bo, in)
				waitUntilBlocked(t, owner, pid, "advisory", second.done)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				first.opened(t, "")
				<-second.done
				dailyRefusal(t, second.reused, second.err)
			} else {
				tx := holdWebhookRow(t, owner, lockAutomation, id)
				pid := automationPID(t, tx)
				var fire *fireResult
				if order == "fire first" {
					fire = startFire(t, store, ownerAccess, in)
					waitUntilBlocked(t, owner, pid, "", fire.done)
				}
				reassigned := make(chan error, 1)
				go func() { reassigned <- app.Reassign(ctx, store, adminAccess, id, otherUser) }()
				if order == "reassign first" {
					waitAutomationBlocked(t, owner, pid)
					fire = startFire(t, store, ownerAccess, in)
				}
				waitUntilBlockedCount(t, owner, pid, 2, fire.done)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-reassigned; err != nil {
					t.Fatal(err)
				}
				if err := app.SetMode(ctx, store, bo, id, domain.ModeOn); err != nil {
					t.Fatal(err)
				}
				if order == "fire first" {
					fire.opened(t, "")
				} else {
					<-fire.done
					if !errors.Is(fire.err, app.ErrGone) {
						t.Fatalf("old owner fire = %v, want gone", fire.err)
					}
					startFire(t, store, bo, in).opened(t, "")
				}
			}
			_, reused, err := app.Fire(ctx, store, gate, bo, id, "over", nil, "")
			dailyRefusal(t, reused, err)
			assertOpenCount(t, owner, id, 100)
		})
	}
}

func TestDailyLimitCapturesTimeAfterAutomationLock(t *testing.T) {
	ctx := t.Context()
	owner, store, gate, id := schedulerAutomation(t, "0 9 * * *")
	seedDailyFires(t, owner, store, id, 100)
	ageOldestOpen(t, owner, id, "23 hours 59 minutes")
	tx := holdWebhookRow(t, owner, lockAutomation, id)
	fire := startFire(t, store, ownerAccess, app.FireInput{AutomationID: id, AgentID: schemaAgent, Dedup: "waiting"})
	waitUntilBlocked(t, owner, automationPID(t, tx), "transactionid", fire.done)
	ageOldestOpen(t, owner, id, "24 hours")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	fire.opened(t, "")
	_, reused, err := app.Fire(ctx, store, gate, ownerAccess, id, "extra", nil, "")
	dailyRefusal(t, reused, err)
	assertOpenCount(t, owner, id, 100)
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.automation_opens WHERE automation_id=$1::uuid AND opened_at > now() - interval '24 hours'`, id); got != 100 {
		t.Fatalf("live opens = %d, want 100", got)
	}
	if got := countRows(t, owner, `SELECT count(*) FROM tasks.tasks WHERE automation_id=$1::uuid`, id); got != 1 {
		t.Fatalf("new tasks = %d, want 1", got)
	}
}
