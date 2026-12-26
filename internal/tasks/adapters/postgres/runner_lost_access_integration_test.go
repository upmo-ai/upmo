//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/agents"
	agentapp "github.com/upmo-ai/upmo/internal/agents/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	gatewaydomain "github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	taskapp "github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestRunTaskTurnNonOwnerArgsReturnsNilWithoutWrites(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer closeServer()

	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	nonOwnerJob := taskJob(task, run, 1, time.Now())
	nonOwnerJob.Args.UserID = otherUser
	if err := worker.RunTaskTurn(ctx, nonOwnerJob); err != nil {
		t.Fatalf("RunTaskTurn(non-owner args) = %v, want nil", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("gateway calls = %d, want 0", calls.Load())
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %q, want Working", got)
	}
	var runState string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
		t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 0 {
		t.Fatalf("failure events = %d, want 0", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 0 {
		t.Fatalf("release audit rows = %d, want 0", got)
	}
}

func TestRunTaskTurnLostAccessAtClaimDisabledMember(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	var calls atomic.Int32
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer closeServer()

	if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
		t.Fatal(err)
	}

	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
		t.Fatalf("RunTaskTurn(disabled member) = %v, want nil", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("gateway calls = %d, want 0", calls.Load())
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
		t.Fatalf("status = %q, want Failed", got)
	}
	var cause string
	if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
		t.Fatalf("cause = %q, err = %v, want %q", cause, err, domain.CauseAccess)
	}
	if taskBool(t, owner, `SELECT claim_token IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
		t.Fatal("claim_token remained set after lost access")
	}
	var runState string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
		t.Fatalf("run state = %q, err = %v, want ended", runState, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed' AND actor = 'core'`, task.ID); got != 1 {
		t.Fatalf("failure events = %d, want 1", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 1 {
		t.Fatalf("release audit rows = %d, want 1", got)
	}
}

func TestRunTaskTurnLostAccessMatrix(t *testing.T) {
	roles := []string{"member", "manager", "admin"}
	losses := []string{"disabled", "unjoined", "demoted"}
	stages := []string{"at_claim", "post_claim_live_access", "commit_err_access"}

	for _, role := range roles {
		for _, loss := range losses {
			for _, stage := range stages {
				name := fmt.Sprintf("%s/%s/%s", role, loss, stage)
				t.Run(name, func(t *testing.T) {
					ctx := context.Background()
					owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)

					switch role {
					case "member":
						if _, err := owner.Exec(ctx, `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = 'member') WHERE id = $1::uuid`, ownerUser); err != nil {
							t.Fatal(err)
						}
					case "admin":
						if _, err := owner.Exec(ctx, `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = 'admin') WHERE id = $1::uuid`, ownerUser); err != nil {
							t.Fatal(err)
						}
					case "manager":
						var managerRoleID string
						if err := owner.QueryRow(ctx, `INSERT INTO identity.roles (name, permissions) VALUES ('Task Manager', ARRAY['task:create','task:view','task:edit','teams:manage']) RETURNING id::text`).Scan(&managerRoleID); err != nil {
							t.Fatal(err)
						}
						if _, err := owner.Exec(ctx, `UPDATE identity.users SET role_id = $1::uuid WHERE id = $2::uuid`, managerRoleID, ownerUser); err != nil {
							t.Fatal(err)
						}
					}

					revokeSQL := func() string {
						switch loss {
						case "disabled":
							return `UPDATE identity.users SET disabled_at = now() WHERE id = '` + ownerUser + `'::uuid`
						case "unjoined":
							return `UPDATE identity.users SET joined_at = NULL WHERE id = '` + ownerUser + `'::uuid`
						case "demoted":
							return `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = 'viewer') WHERE id = '` + ownerUser + `'::uuid`
						default:
							t.Fatalf("unknown loss %q", loss)
							return ""
						}
					}()

					var calls atomic.Int32
					client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						calls.Add(1)
						if stage == "commit_err_access" {
							if _, err := owner.Exec(ctx, revokeSQL); err != nil {
								t.Errorf("revoke during gateway call: %v", err)
							}
						}
						w.Header().Set("Content-Type", "application/x-ndjson")
						_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":10,"output_tokens":2,"cost_micro_usd":0,"tool_calls":[{"id":"done-1","name":"task_done","arguments":{"summary":"ok"}}]}}`)
					}))
					defer closeServer()

					switch stage {
					case "at_claim":
						if _, err := owner.Exec(ctx, revokeSQL); err != nil {
							t.Fatal(err)
						}
					case "post_claim_live_access":
						if _, err := owner.Exec(ctx, `CREATE TABLE public.lost_access_once (done boolean NOT NULL DEFAULT false)`); err != nil {
							t.Fatal(err)
						}
						if _, err := owner.Exec(ctx, `INSERT INTO public.lost_access_once (done) VALUES (false)`); err != nil {
							t.Fatal(err)
						}
						fnSQL := fmt.Sprintf(`
							CREATE FUNCTION public.revoke_on_claim_fn() RETURNS trigger
							LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, identity, public AS $$
							DECLARE did boolean;
							BEGIN
								SELECT done INTO did FROM public.lost_access_once LIMIT 1;
								IF NOT did AND NEW.claim_token IS NOT NULL AND OLD.claim_token IS NULL THEN
									UPDATE public.lost_access_once SET done = true;
									%s;
								END IF;
								RETURN NEW;
							END $$;`, revokeSQL)
						if _, err := owner.Exec(ctx, fnSQL); err != nil {
							t.Fatal(err)
						}
						if _, err := owner.Exec(ctx, `CREATE TRIGGER revoke_on_claim_trigger AFTER UPDATE ON tasks.tasks FOR EACH ROW EXECUTE FUNCTION public.revoke_on_claim_fn()`); err != nil {
							t.Fatal(err)
						}
					}

					worker := postgres.TaskRunWorker{
						Store:   store,
						Gateway: client,
						Agents:  behaviorAgents{enabled: true},
						ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
							return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
						},
					}
					if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
						t.Fatalf("RunTaskTurn(%s) = %v, want nil", name, err)
					}
					wantCalls := int32(0)
					if stage == "commit_err_access" {
						wantCalls = 1
					}
					if calls.Load() != wantCalls {
						t.Fatalf("gateway calls = %d, want %d", calls.Load(), wantCalls)
					}
					if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
						t.Fatalf("status = %q, want Failed", got)
					}
					var cause string
					if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
						t.Fatalf("cause = %q, err = %v, want %q", cause, err, domain.CauseAccess)
					}
					if taskBool(t, owner, `SELECT claim_token IS NOT NULL FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
						t.Fatal("claim_token remained set after lost access")
					}
					var runState string
					if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
						t.Fatalf("run state = %q, err = %v, want ended", runState, err)
					}
				})
			}
		}
	}
}

func TestFailLostAccessOutcomesAndIdempotence(t *testing.T) {
	t.Run("active owner returns LostIntact without writes", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		outcome, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
		if err != nil || outcome != postgres.LostIntact {
			t.Fatalf("FailLostAccess(active) = (%v, %v), want (LostIntact, nil)", outcome, err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
			t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 0 {
			t.Fatalf("failure events = %d, want 0", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 0 {
			t.Fatalf("release audit rows = %d, want 0", got)
		}
	})

	t.Run("missing user zero rows returns LostFailed and repeated delivery is LostObsolete", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Planning)
		if _, err := owner.Exec(ctx, `DELETE FROM identity.users WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}

		outcome, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
		if err != nil || outcome != postgres.LostFailed {
			t.Fatalf("first FailLostAccess(missing user) = (%v, %v), want (LostFailed, nil)", outcome, err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want %q", cause, err, domain.CauseAccess)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
			t.Fatalf("run state = %q, err = %v, want ended", runState, err)
		}

		second, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
		if err != nil || second != postgres.LostObsolete {
			t.Fatalf("second FailLostAccess = (%v, %v), want (LostObsolete, nil)", second, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 1 {
			t.Fatalf("failure events after repeated delivery = %d, want 1", got)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM audit.pending WHERE action = 'task.run' AND target_id = $1 AND changes #>> '{values,state,to}' = 'ended'`, run.ID); got != 1 {
			t.Fatalf("release audit rows after repeated delivery = %d, want 1", got)
		}
	})
}

func TestRunTaskTurnLostAccessLookupErrorSnoozesWithoutWrite(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer closeServer()

	if _, err := owner.Exec(ctx, `REVOKE EXECUTE ON FUNCTION identity.runner_access(uuid) FROM upmo_runner`); err != nil {
		t.Fatal(err)
	}

	if outcome, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, ""); err == nil || outcome != 0 {
		t.Fatalf("FailLostAccess(lookup failure) = (%v, %v), want (0, err)", outcome, err)
	}

	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn(lookup failure) = %v, want JobSnooze(30s)", err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %q, want Working", got)
	}
	var runState string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
		t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
	}
	if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 0 {
		t.Fatalf("snoozes = %d, want 0", got)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 0 {
		t.Fatalf("failure events = %d, want 0", got)
	}
}

func TestFailLostAccessAndRunTaskTurnBusyWithoutAgeCutoff(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	if _, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1); err != nil {
		t.Fatal(err)
	}

	outcome, err := store.FailLostAccess(ctx, ownerUser, task.ID, run.ID, "")
	if err != nil || outcome != postgres.LostBusy {
		t.Fatalf("FailLostAccess(live lease) = (%v, %v), want (LostBusy, nil)", outcome, err)
	}

	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer closeServer()
	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	err = worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now().Add(-20*time.Minute)))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn(20m-old busy job) = %v, want JobSnooze(30s)", err)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %q, want Working", got)
	}
	if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 0 {
		t.Fatalf("snoozes = %d, want 0", got)
	}
}

func TestRunTaskTurnNeverReturnsPlainErrorOnClaimFailure(t *testing.T) {
	if taskapp.RunMaxAttempts != 2 {
		t.Fatalf("RunMaxAttempts = %d, want 2", taskapp.RunMaxAttempts)
	}
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer closeServer()

	if _, err := owner.Exec(ctx, `REVOKE SELECT ON tasks.tasks FROM upmo_runner`); err != nil {
		t.Fatal(err)
	}

	worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
	for attempt := 1; attempt <= 2; attempt++ {
		job := taskJob(task, run, 1, time.Now())
		job.Attempt = attempt
		err := worker.RunTaskTurn(ctx, job)
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("attempt %d RunTaskTurn = %v, want JobSnooze(30s)", attempt, err)
		}
	}
	var runState string
	if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
		t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
	}

	// Verify the registered River worker leaves the persisted job scheduled across both attempts.
	counted := &countingTaskRunner{inner: worker}
	workers := river.NewWorkers()
	taskapp.AddRunWorker(workers, counted)
	riverClient, err := jobs.Open(owner, jobs.WithWorkers(workers), jobs.WithQueue(taskapp.RunQueue, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := riverClient.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = riverClient.Stop(stop)
	}()

	args := taskapp.RunJobArgs{TaskID: task.ID, RunID: run.ID, Seq: 1, UserID: ownerUser}
	opts := args.InsertOpts()
	if opts.MaxAttempts != 2 {
		t.Fatalf("InsertOpts.MaxAttempts = %d, want 2", opts.MaxAttempts)
	}
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inserted, err := riverClient.InsertTx(ctx, tx, args, &opts)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	waitScheduledRun := func(wantCalls int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var state string
			var snoozedFar bool
			err := owner.QueryRow(ctx, `SELECT state::text, scheduled_at > now() + interval '15 seconds' FROM platform.river_job WHERE id = $1`, inserted.Job.ID).Scan(&state, &snoozedFar)
			if err != nil {
				t.Fatal(err)
			}
			if state == "discarded" {
				t.Fatalf("job %d discarded after %d calls", inserted.Job.ID, counted.calls.Load())
			}
			if counted.calls.Load() >= wantCalls && state == "scheduled" && snoozedFar {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		var state string
		var attempt int
		_ = owner.QueryRow(ctx, `SELECT state::text, attempt FROM platform.river_job WHERE id = $1`, inserted.Job.ID).Scan(&state, &attempt)
		t.Fatalf("job %d state=%q attempt=%d calls=%d, want scheduled after %d calls", inserted.Job.ID, state, attempt, counted.calls.Load(), wantCalls)
	}

	waitScheduledRun(1)
	if _, err := owner.Exec(ctx, `UPDATE platform.river_job SET state = 'available', scheduled_at = now() WHERE id = $1`, inserted.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `SELECT pg_notify('platform.river_insert', '{"queue":"task_run"}')`); err != nil {
		t.Fatal(err)
	}
	waitScheduledRun(2)
}

type countingTaskRunner struct {
	inner postgres.TaskRunWorker
	calls atomic.Int32
}

func (r *countingTaskRunner) RunTaskTurn(ctx context.Context, job *river.Job[taskapp.RunJobArgs]) error {
	defer r.calls.Add(1)
	return r.inner.RunTaskTurn(ctx, job)
}

func TestRunTaskTurnAgentErrorClassification(t *testing.T) {
	t.Run("ErrAgentNotFound fails with access", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{err: agents.ErrAgentNotFound}}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn(ErrAgentNotFound) = %v, want nil", err)
		}
		if calls.Load() != 0 || taskStatus(t, owner, task.ID) != string(domain.Failed) {
			t.Fatalf("calls=%d status=%s", calls.Load(), taskStatus(t, owner, task.ID))
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want access", cause, err)
		}
	})

	t.Run("other GetAgent error snoozes bounded", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{err: errors.New("agent store unavailable")}}
		err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second || calls.Load() != 0 {
			t.Fatalf("RunTaskTurn(agent db err) = %v calls=%d, want 30s snooze", err, calls.Load())
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 1 {
			t.Fatalf("snoozes = %d, want 1", got)
		}
	})

	t.Run("nil Agents dependency snoozes bounded", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: nil}
		err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second || calls.Load() != 0 {
			t.Fatalf("RunTaskTurn(nil Agents) = %v calls=%d, want 30s snooze", err, calls.Load())
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 1 {
			t.Fatalf("snoozes = %d, want 1", got)
		}
	})
}

func TestRunTaskTurnModelErrorClassification(t *testing.T) {
	t.Run("deleted route fails with access", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()

		worker := postgres.TaskRunWorker{
			Store:        store,
			Gateway:      client,
			Agents:       behaviorAgents{enabled: true},
			DefaultRoute: "deleted_route",
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn(deleted route) = %v, want nil", err)
		}
		if calls.Load() != 0 || taskStatus(t, owner, task.ID) != string(domain.Failed) {
			t.Fatalf("calls=%d status=%s", calls.Load(), taskStatus(t, owner, task.ID))
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want access", cause, err)
		}
	})

	t.Run("visible route with unreachable linked account fails with access", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		var accountID, routeID string
		if err := owner.QueryRow(ctx, `
			INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
			VALUES ($1::uuid, 'private', '{}'::uuid[], 'other-private', 'openai', 'fake', 'other-ref', 'subscription', false, 'Connected')
			RETURNING id::text`, otherUser).Scan(&accountID); err != nil {
			t.Fatal(err)
		}
		if err := owner.QueryRow(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ('shared-route-no-link', 'chat', true) RETURNING id::text`).Scan(&routeID); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO gateway.route_links (route_id, position, provider_account_id, model) VALUES ($1::uuid, 1, $2::uuid, 'm1')`, routeID, accountID); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer closeServer()
		worker := postgres.TaskRunWorker{
			Store:        store,
			Gateway:      client,
			Agents:       behaviorAgents{enabled: true},
			DefaultRoute: "shared-route-no-link",
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn(no link) = %v, want nil", err)
		}
		if calls.Load() != 0 || taskStatus(t, owner, task.ID) != string(domain.Failed) {
			t.Fatalf("calls=%d status=%s", calls.Load(), taskStatus(t, owner, task.ID))
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want access", cause, err)
		}
	})

	t.Run("nil pool resolve error snoozes bounded", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer closeServer()

		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(ctx context.Context, userID string, _ agentapp.Agent, teams []string) (gateway.TaskModelMeta, error) {
				return gateway.ResolveTaskModel(ctx, nil, userID, teams, "", gateway.TaskModelChoice{Route: "chat", Default: true})
			},
		}
		err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("RunTaskTurn(nil pool) = %v, want JobSnooze(30s)", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 1 {
			t.Fatalf("snoozes = %d, want 1", got)
		}
	})
}

func TestRecordSnoozeSaturatesAtSix(t *testing.T) {
	ctx := context.Background()
	for _, start := range []int{6, 2147483647} {
		t.Run(fmt.Sprintf("from_%d", start), func(t *testing.T) {
			owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
			claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := owner.Exec(ctx, `UPDATE tasks.runs SET snoozes = $2 WHERE id = $1::uuid`, run.ID, start); err != nil {
				t.Fatal(err)
			}
			count, err := store.RecordSnooze(ctx, ownerAccess, task.ID, run.ID, claim.Token, false)
			if err != nil || count != 6 {
				t.Fatalf("RecordSnooze(from %d) = (%d, %v), want (6, nil)", start, count, err)
			}
			if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 6 {
				t.Fatalf("stored snoozes = %d, want 6", got)
			}
		})
	}
}

func TestRunTaskTurnUnboundedRetries(t *testing.T) {
	t.Run("503 eight times saturates at 15m and stays Working", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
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
		wantDelays := []time.Duration{
			30 * time.Second,
			time.Minute,
			2 * time.Minute,
			4 * time.Minute,
			8 * time.Minute,
			15 * time.Minute,
			15 * time.Minute,
			15 * time.Minute,
		}
		for i, want := range wantDelays {
			err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != want {
				t.Fatalf("503 #%d = %v, want %v", i+1, err, want)
			}
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
			t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
		}
	})

	t.Run("closed gateway server transport error is unbounded", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closeServer()

		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "test", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}
		wantDelays := []time.Duration{
			30 * time.Second,
			time.Minute,
			2 * time.Minute,
			4 * time.Minute,
			8 * time.Minute,
			15 * time.Minute,
		}
		for i, want := range wantDelays {
			err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != want {
				t.Fatalf("transport #%d = %v, want %v", i+1, err, want)
			}
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
	})

	t.Run("all links cooling through real ChatStream emits transient and task snoozes", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)

		gates := gatewayapp.NewGates()
		gates.Observe("cool-ref", gatewaydomain.ClassRateLimit, time.Minute)
		route := gatewaydomain.Route{
			Name:       "cool-route",
			Capability: gatewaydomain.CapChat,
			Links: []gatewaydomain.Link{
				{
					Position: 1,
					Account:  gatewaydomain.Account{ID: "a1", Adapter: "fake", CredentialRef: "cool-ref", House: true},
					Model:    "m1",
				},
			},
		}
		disp := gatewayapp.Dispatch{
			Routes:  coolingRouteReader{route: route},
			Secrets: coolingSecrets{"cool-ref": "secret"},
			Gates:   gates,
			Stream:  map[string]gatewayapp.StreamChatter{"fake": coolingNoopStream{}},
		}
		mux := http.NewServeMux()
		httpapi.Handler{Dispatch: disp}.Mount(mux)
		client, closeServer := openTaskGateway(t, mux)
		defer closeServer()

		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				return gateway.TaskModelMeta{Route: "cool-route", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}
		for i := 0; i < 6; i++ {
			err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) {
				t.Fatalf("cooling #%d = %v, want JobSnoozeError", i+1, err)
			}
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
	})
}

type coolingRouteReader struct{ route gatewaydomain.Route }

func (r coolingRouteReader) ByName(context.Context, string) (gatewaydomain.Route, error) {
	return r.route, nil
}

type coolingSecrets map[string]string

func (s coolingSecrets) Get(ref string) (string, error) {
	v, ok := s[ref]
	if !ok {
		return "", errors.New("missing secret")
	}
	return v, nil
}

func (s coolingSecrets) Read(_ context.Context, req gatewayapp.KeyRequest) (gatewayapp.Key, error) {
	v, err := s.Get(req.Link.Account.CredentialRef)
	return gatewayapp.Key{Secret: v, ViaTeam: req.Link.ViaTeam}, err
}

type coolingNoopStream struct{}

func (coolingNoopStream) ChatStream(context.Context, gatewayapp.Attempt, gatewaydomain.Request, func(string) error) (gatewaydomain.Usage, gatewaydomain.FailureClass, error) {
	return gatewaydomain.Usage{}, gatewaydomain.ClassOK, nil
}

func TestRunTaskTurnBoundedRetriesFailUnknownOnSixth(t *testing.T) {
	t.Run("fallthrough error fails unknown on sixth", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer closeServer()
		worker := postgres.TaskRunWorker{
			Store:   store,
			Gateway: client,
			Agents:  behaviorAgents{enabled: true},
			ResolveModel: func(context.Context, string, agentapp.Agent, []string) (gateway.TaskModelMeta, error) {
				// Leading/trailing whitespace passes TrimSpace != "" and triggers plain error in Client.Complete.
				return gateway.TaskModelMeta{Route: " test ", PlanKind: "subscription", ContextWindow: 8192}, nil
			},
		}
		for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
			err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != want {
				t.Fatalf("fallthrough #%d = %v, want %v", i+1, err, want)
			}
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("6th fallthrough = %v, want nil", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseUnknown {
			t.Fatalf("cause = %q, err = %v, want unknown", cause, err)
		}
	})

	t.Run("gateway caller six times fails unknown on sixth", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "bad caller", http.StatusBadRequest)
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
		for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
			err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != want {
				t.Fatalf("caller #%d = %v, want %v", i+1, err, want)
			}
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("6th caller = %v, want nil", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseUnknown {
			t.Fatalf("cause = %q, err = %v, want unknown", cause, err)
		}
	})

	t.Run("database net.OpError on CheckClaim fails unknown on sixth", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		store.Runner = openResettingRunnerPool(t, store.Runner)
		var calls atomic.Int32
		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			calls.Add(1)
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
		for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
			err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != want {
				t.Fatalf("db reset #%d = %v, want %v", i+1, err, want)
			}
		}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("6th db reset = %v, want nil", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("gateway calls = %d, want 0", calls.Load())
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != domain.CauseUnknown {
			t.Fatalf("cause = %q, err = %v, want unknown", cause, err)
		}
	})
}

func TestSweepWorkerLostAndRestoredAccess(t *testing.T) {
	setupQueued := func(t *testing.T) (*pgxpool.Pool, postgres.Store, taskapp.Task, taskapp.Run, taskapp.Run, func()) {
		t.Helper()
		ctx := context.Background()
		owner := up(t)
		store, _, stop := openRunnerSweepRig(t, owner)
		taskA := createRunnerWorkingTask(t, owner, store, "Sweep slot A")
		taskB := createRunnerWorkingTask(t, owner, store, "Sweep slot B")
		taskC := createRunnerWorkingTask(t, owner, store, "Sweep queued C")
		runA, err := taskapp.Admit(ctx, store, ownerAccess, taskA.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := taskapp.Admit(ctx, store, ownerAccess, taskB.ID, ""); err != nil {
			t.Fatal(err)
		}
		runC, err := taskapp.Admit(ctx, store, ownerAccess, taskC.ID, "")
		if err != nil || runC.State != domain.RunQueued {
			t.Fatalf("admit C = %+v, %v", runC, err)
		}
		endRunnerRunFixture(t, owner, runA.ID)
		return owner, store, taskC, runA, runC, stop
	}

	t.Run("disabled owner fails queued task with access", func(t *testing.T) {
		ctx := context.Background()
		owner, store, taskC, _, runC, stop := setupQueued(t)
		defer stop()

		if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		if err := (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		}); err != nil {
			t.Fatalf("Work(disabled) = %v, want nil", err)
		}
		if got := taskStatus(t, owner, taskC.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause, runState string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, taskC.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want access", cause, err)
		}
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
			t.Fatalf("run C state = %q, err = %v, want ended", runState, err)
		}
	})

	t.Run("demoted owner fails queued task with access", func(t *testing.T) {
		ctx := context.Background()
		owner, store, taskC, _, runC, stop := setupQueued(t)
		defer stop()

		if _, err := owner.Exec(ctx, `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE key = 'viewer') WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		if err := (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		}); err != nil {
			t.Fatalf("Work(demoted) = %v, want nil", err)
		}
		if got := taskStatus(t, owner, taskC.ID); got != string(domain.Failed) {
			t.Fatalf("status = %q, want Failed", got)
		}
		var cause, runState string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, taskC.ID).Scan(&cause); err != nil || cause != domain.CauseAccess {
			t.Fatalf("cause = %q, err = %v, want access", cause, err)
		}
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
			t.Fatalf("run C state = %q, err = %v, want ended", runState, err)
		}
	})

	t.Run("access restored before recheck snoozes then admits and queues turn job", func(t *testing.T) {
		ctx := context.Background()
		owner, store, taskC, _, runC, stop := setupQueued(t)
		defer stop()

		// Simulate race: owner is disabled when SweepWorker checks liveRunnerAccess,
		// then restored right as FailLostAccess locks taskC.
		if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		lockTx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lockTx.Rollback(ctx) }()
		var lockPID int32
		if err := lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&lockPID); err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, taskC.ID); err != nil {
			t.Fatal(err)
		}

		workErr := make(chan error, 1)
		workDone := make(chan struct{})
		go func() {
			defer close(workDone)
			workErr <- (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
				Args: taskapp.SweepJobArgs{UserID: ownerUser},
			})
		}()

		// SweepWorker passes liveRunnerAccess (sees disabled), lists taskC (SELECT without FOR UPDATE succeeds!),
		// and then blocks on FailLostAccess's SELECT ... FOR UPDATE on taskC!
		waitUntilBlocked(t, owner, lockPID, "", workDone)
		if _, err := lockTx.Exec(ctx, `UPDATE identity.users SET disabled_at = NULL WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}
		if err := lockTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		err = <-workErr
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
			t.Fatalf("first Work(restored) = %v, want JobSnooze(30s)", err)
		}
		if got := taskStatus(t, owner, taskC.ID); got != string(domain.Working) {
			t.Fatalf("task C status after snooze = %q, want Working", got)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&runState); err != nil || runState != string(domain.RunQueued) {
			t.Fatalf("run C state after snooze = %q, err = %v, want queued", runState, err)
		}

		// Second sweep sees restored access, admits runC, and queues one task_run job.
		if err := (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{
			Args: taskapp.SweepJobArgs{UserID: ownerUser},
		}); err != nil {
			t.Fatalf("second Work = %v, want nil", err)
		}
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, runC.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
			t.Fatalf("run C state after second sweep = %q, err = %v, want admitted", runState, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM platform.river_job WHERE kind = 'task_run' AND args->>'run_id' = $1`, runC.ID); got != 1 {
			t.Fatalf("task_run jobs for run C = %d, want 1", got)
		}
	})
}

func disableOwner(t *testing.T, owner *pgxpool.Pool, disabled bool) {
	t.Helper()
	at := "now()"
	if !disabled {
		at = "NULL"
	}
	if _, err := owner.Exec(context.Background(), `UPDATE identity.users SET disabled_at = `+at+` WHERE id = $1::uuid`, ownerUser); err != nil {
		t.Fatal(err)
	}
}

func assertFailedAccess(t *testing.T, owner *pgxpool.Pool, taskID string) {
	t.Helper()
	var status, cause string
	if err := owner.QueryRow(context.Background(), `SELECT status, cause FROM tasks.tasks WHERE id = $1::uuid`, taskID).Scan(&status, &cause); err != nil || status != string(domain.Failed) || cause != domain.CauseAccess {
		t.Fatalf("task %s = %s cause %q, err = %v, want Failed cause access", taskID, status, cause, err)
	}
	if got := taskInt(t, owner, `SELECT count(*) FROM tasks.runs WHERE task_id = $1::uuid AND state IN ('queued', 'admitted')`, taskID); got != 0 {
		t.Fatalf("task %s live runs = %d, want 0", taskID, got)
	}
}

// pausedBudgetUnreleased pauses task on its budget and clears the claim; its run stays admitted until a sweep.
func (r slotRig) pausedBudgetUnreleased(t *testing.T, task taskapp.Task, run taskapp.Run) {
	t.Helper()
	token := r.claim(t, task, run)
	r.reserveRefused(t, task, token)
	r.release(t, task, token)
}

func TestSweepFailsPausedTasksOnLostAccess(t *testing.T) {
	t.Run("RunTaskTurn leaves limit-paused Working task paused and admitted when owner disabled", func(t *testing.T) {
		ctx := context.Background()
		owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
		claim, err := store.ClaimRun(ctx, ownerAccess, task.ID, run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PauseLimitRunner(ctx, ownerAccess, task.ID, claim.Token); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `UPDATE identity.users SET disabled_at = now() WHERE id = $1::uuid`, ownerUser); err != nil {
			t.Fatal(err)
		}

		client, closeServer := openTaskGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer closeServer()
		worker := postgres.TaskRunWorker{Store: store, Gateway: client, Agents: behaviorAgents{enabled: true}}
		if err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now())); err != nil {
			t.Fatalf("RunTaskTurn(paused, disabled owner) = %v, want nil", err)
		}
		if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
			t.Fatalf("status = %q, want Working", got)
		}
		if !taskBool(t, owner, `SELECT paused FROM tasks.tasks WHERE id = $1::uuid`, task.ID) {
			t.Fatal("paused became false")
		}
		var cause string
		if err := owner.QueryRow(ctx, `SELECT cause FROM tasks.tasks WHERE id = $1::uuid`, task.ID).Scan(&cause); err != nil || cause != "" {
			t.Fatalf("cause = %q, err = %v, want empty", cause, err)
		}
		var runState string
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunAdmitted) {
			t.Fatalf("run state = %q, err = %v, want admitted", runState, err)
		}
		if got := taskInt(t, owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, task.ID); got != 0 {
			t.Fatalf("failure events = %d, want 0", got)
		}

		// The sweep fails the task it was left to.
		if err := (postgres.SweepWorker{Store: store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}}); err != nil {
			t.Fatalf("SweepWorker.Work = %v, want nil", err)
		}
		assertFailedAccess(t, owner, task.ID)
		if err := owner.QueryRow(ctx, `SELECT state FROM tasks.runs WHERE id = $1::uuid`, run.ID).Scan(&runState); err != nil || runState != string(domain.RunEnded) {
			t.Fatalf("run state after the sweep = %q, err = %v, want ended", runState, err)
		}
	})

	t.Run("disabled owner fails paused budget, limit and ended tasks with access", func(t *testing.T) {
		ctx := context.Background()
		r := newSlotRig(t)
		limit, _ := r.limitPausedTask(t, "Paused limit")
		ended, _ := r.admitted(t, "Paused ended", domain.RunAdmitted)
		if _, err := r.store.EndTask(ctx, ownerAccess, ended.ID); err != nil {
			t.Fatalf("EndTask = %v", err)
		}
		budget, runBudget := r.admitted(t, "Paused budget", domain.RunAdmitted)
		r.pausedBudgetUnreleased(t, budget, runBudget)
		disableOwner(t, r.owner, true)

		r.sweep(t)
		for _, task := range []taskapp.Task{budget, limit, ended} {
			assertFailedAccess(t, r.owner, task.ID)
		}
		assertRunEndedWithAudit(t, r.owner, runBudget.ID, string(domain.RunAdmitted), 2)
	})

	t.Run("listed run ended before the fail step still fails the task", func(t *testing.T) {
		ctx := context.Background()
		r := newSlotRig(t)
		a, runA := r.admitted(t, "Paused budget", domain.RunAdmitted)
		r.pausedBudgetUnreleased(t, a, runA)
		disableOwner(t, r.owner, true)

		lockTx, err := r.owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lockTx.Rollback(ctx) }()
		var pid int32
		if err := lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `SELECT id FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, a.ID); err != nil {
			t.Fatal(err)
		}
		errs := make(chan error, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			errs <- (postgres.SweepWorker{Store: r.store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}})
		}()
		// The sweep listed A and waits on its row; the run ends before the fail step.
		waitUntilBlocked(t, r.owner, pid, "", done)
		if _, err := lockTx.Exec(ctx, `
			INSERT INTO tasks.run_events (run_id, seq, from_state, to_state, input)
			VALUES ($1::uuid, 2, 'admitted', 'ended', 'end')`, runA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `UPDATE tasks.runs SET state = 'ended' WHERE id = $1::uuid`, runA.ID); err != nil {
			t.Fatal(err)
		}
		if err := lockTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-errs; err != nil {
			t.Fatalf("SweepWorker.Work = %v, want nil", err)
		}
		assertFailedAccess(t, r.owner, a.ID)
	})

	t.Run("access restored before the sweep keeps the task paused", func(t *testing.T) {
		r := newSlotRig(t)
		a, runA := r.admitted(t, "Paused budget", domain.RunAdmitted)
		r.pausedBudgetUnreleased(t, a, runA)
		disableOwner(t, r.owner, true)
		disableOwner(t, r.owner, false)

		r.sweep(t)
		if !taskBool(t, r.owner, `SELECT status = 'Working' AND paused AND pause_reason = 'budget' FROM tasks.tasks WHERE id = $1::uuid`, a.ID) {
			t.Fatal("A is not Working and paused budget")
		}
		if got := taskInt(t, r.owner, `SELECT count(*) FROM tasks.task_events WHERE task_id = $1::uuid AND to_status = 'Failed'`, a.ID); got != 0 {
			t.Fatalf("A failure events = %d, want 0", got)
		}
	})
}

func TestSweepRetriesBusyLostAccess(t *testing.T) {
	ctx := context.Background()
	r := newSlotRig(t)
	busy, runBusy := r.admitted(t, "Busy", domain.RunAdmitted)
	token := r.claim(t, busy, runBusy)
	r.reserveRefused(t, busy, token)
	free, runFree := r.admitted(t, "Free", domain.RunAdmitted)
	if err := r.store.PauseLimitRunner(ctx, ownerAccess, free.ID, r.claim(t, free, runFree)); err != nil {
		t.Fatalf("PauseLimitRunner = %v", err)
	}
	disableOwner(t, r.owner, true)
	work := func() error {
		return (postgres.SweepWorker{Store: r.store}).Work(ctx, &river.Job[taskapp.SweepJobArgs]{Args: taskapp.SweepJobArgs{UserID: ownerUser}})
	}

	var snooze *river.JobSnoozeError
	if err := work(); !errors.As(err, &snooze) || snooze.Duration != taskapp.SnoozeBase {
		t.Fatalf("Work with a live claim = %v, want JobSnooze(%s)", err, taskapp.SnoozeBase)
	}
	assertFailedAccess(t, r.owner, free.ID)
	if !taskBool(t, r.owner, `SELECT status = 'Working' AND paused AND claim_token = '`+token+`'::uuid FROM tasks.tasks WHERE id = $1::uuid`, busy.ID) {
		t.Fatal("busy task is not Working, paused and claimed")
	}

	if _, err := r.owner.Exec(ctx, `UPDATE tasks.tasks SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, busy.ID); err != nil {
		t.Fatal(err)
	}
	if err := work(); err != nil {
		t.Fatalf("Work after the lease = %v, want nil", err)
	}
	assertFailedAccess(t, r.owner, busy.ID)
}

func TestRunTaskTurnRecordSnoozeFencedReturns30sSnooze(t *testing.T) {
	ctx := context.Background()
	owner, store, task, run, _ := setupRunnerTask(t, 1_000_000, domain.Working)
	client, closeServer := openTaskGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET claim_token = gen_random_uuid() WHERE id = $1::uuid`, task.ID); err != nil {
			t.Errorf("fence claim token: %v", err)
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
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
	err := worker.RunTaskTurn(ctx, taskJob(task, run, 1, time.Now()))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 30*time.Second {
		t.Fatalf("RunTaskTurn(fenced RecordSnooze) = %v, want JobSnooze(30s)", err)
	}
	if got := taskInt(t, owner, `SELECT snoozes FROM tasks.runs WHERE id = $1::uuid`, run.ID); got != 0 {
		t.Fatalf("snoozes = %d, want 0", got)
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.Working) {
		t.Fatalf("status = %q, want Working", got)
	}
}

func openResettingRunnerPool(t *testing.T, base *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := base.Config()
	upstream := net.JoinHostPort(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port)))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				up, err := net.Dial("tcp", upstream)
				if err != nil {
					_ = c.Close()
					return
				}
				defer func() {
					_ = c.Close()
					_ = up.Close()
				}()
				go func() {
					_, _ = io.Copy(c, up)
					_ = c.Close()
				}()
				buf := make([]byte, 32*1024)
				for {
					n, rerr := c.Read(buf)
					if n > 0 {
						pkt := buf[:n]
						if bytes.Contains(pkt, []byte("lease_until >= now()")) && !bytes.Contains(pkt, []byte("FOR UPDATE")) {
							if tc, ok := c.(*net.TCPConn); ok {
								_ = tc.SetLinger(0)
							}
							return
						}
						if _, werr := up.Write(pkt); werr != nil {
							return
						}
					}
					if rerr != nil {
						return
					}
				}
			}(client)
		}
	}()
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Host = host
	cfg.ConnConfig.Port = uint16(port)
	proxyPool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxyPool.Close)
	return proxyPool
}
