package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivershared/uniquestates"
	"github.com/riverqueue/river/rivertype"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// CommitSettledRunnerTurn commits a paid runner turn, its stage effect, settlement,
// history, and optional next job in one upmo_runner transaction.
func (s TaskTurnStore) CommitSettledRunnerTurn(ctx context.Context, commit agentloop.TurnCommit) (RunnerCommitResult, error) {
	if s.ClaimToken == "" {
		return RunnerCommitResult{}, app.ErrEnqueueHook
	}
	userID := commit.UserID
	if userID == "" || userID != s.Scope.UserID || !hasPermission(s.Scope.Allow, "task:edit") || !uuidOK(userID) {
		return RunnerCommitResult{}, app.ErrAccess
	}
	liveAllow, liveTeams, err := s.Store.liveRunnerAccess(ctx, userID)
	if err != nil {
		return RunnerCommitResult{}, err
	}
	if !hasPermission(stringsJoin(liveAllow), "task:edit") {
		return RunnerCommitResult{}, app.ErrAccess
	}
	scope := s.Scope
	scope.Allow = stringsJoin(liveAllow)
	scope.UserTeams = liveTeams
	var result RunnerCommitResult
	err = s.Store.NarrowedRunnerTx(ctx, scope, func(tx pgx.Tx) error {
		var owner, status, planApproval, flow, claim, planDigest string
		var runnerOwned, tainted, privateRead bool
		var budget, held, spent int64
		var planRaw []byte
		if err := tx.QueryRow(ctx, `
			SELECT owner_user_id::text, status, runner_owned, tainted, private_read,
			       budget, held, spent, plan_approval, flow, plan, plan_digest, COALESCE(claim_token::text, '')
			FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, commit.ObjectID).Scan(
			&owner, &status, &runnerOwned, &tainted, &privateRead, &budget, &held, &spent,
			&planApproval, &flow, &planRaw, &planDigest, &claim); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return app.ErrGone
			}
			return fmt.Errorf("tasks: lock settled turn: %w", err)
		}
		if owner != userID || !runnerOwned {
			return app.ErrAccess
		}
		if claim != s.ClaimToken {
			return fmt.Errorf("tasks: settled turn claim: %w", app.ErrFenced)
		}
		noTool := !hasRunnerToolCall(commit.Messages)
		firstNoTool := noTool && !runnerHistoryHasNudge(commit.History)
		if firstNoTool {
			nudge := agentloop.Message{Role: agentloop.RoleUser, Text: firstNudge}
			commit.Messages = append(commit.Messages, nudge)
			commit.History = append(commit.History, nudge)
		}
		if err := InsertTurnRows(ctx, tx, commit, stageActor(domain.Status(status))); err != nil {
			return err
		}
		if firstNoTool {
			if _, err := insertChatEvent(ctx, tx, commit.ObjectID, firstNudge); err != nil {
				return err
			}
		}
		if err := applyRunnerStageTools(ctx, tx, commit, userID, domain.Status(status), planRaw, domain.Flow(flow), planApproval, planDigest, spent, held, budget, tainted || commit.Exposure.Tainted); err != nil {
			return err
		}
		if commit.Hold != nil {
			if _, err := insertBatchApprovalTx(ctx, tx, commit.ObjectID, owner, "core", "", *commit.Hold, false); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET tainted = tainted OR $2, private_read = private_read OR $3, updated_at = now() WHERE id = $1::uuid`, commit.ObjectID, commit.Exposure.Tainted, commit.Exposure.PrivateRead); err != nil {
			return fmt.Errorf("tasks: merge runner exposure: %w", err)
		}
		if err := s.Store.SaveHistoryTx(ctx, tx, commit.ObjectID, commit.RunID, s.ClaimToken, commit.History); err != nil {
			return fmt.Errorf("tasks: save settled history: %w", err)
		}
		if err := s.Store.SettleTx(audit.WithRunner(ctx, audit.CredentialRun), tx, commit.ObjectID, commit.RunID, s.ClaimToken, commit.CostMicroUSD, commit.SeqStart, len(commit.Messages)); err != nil {
			return fmt.Errorf("tasks: settle runner turn: %w", err)
		}
		if noTool && !firstNoTool {
			if err := applyRunnerFailure(ctx, tx, commit.ObjectID, domain.Status(status), domain.CauseUnknown); err != nil {
				return err
			}
		}
		var paused, pending bool
		if err := tx.QueryRow(ctx, `
			SELECT task.runner_owned, task.status, task.paused,
			       EXISTS (SELECT 1 FROM tasks.approvals WHERE task_id = task.id AND state = 'pending')
			FROM tasks.tasks AS task WHERE task.id = $1::uuid`, commit.ObjectID).Scan(
			&result.Continue, &status, &paused, &pending); err != nil {
			return fmt.Errorf("tasks: read settled continuation: %w", err)
		}
		result.Continue = result.Continue && (domain.Status(status) == domain.Planning || domain.Status(status) == domain.Working) && !paused && !pending
		if !result.Continue {
			return nil
		}
		var seq int
		if err := tx.QueryRow(ctx, `SELECT turn_seq + 1 FROM tasks.runs WHERE id = $1::uuid AND task_id = $2::uuid`, commit.RunID, commit.ObjectID).Scan(&seq); err != nil {
			return fmt.Errorf("tasks: next turn sequence: %w", err)
		}
		args := app.RunJobArgs{TaskID: commit.ObjectID, RunID: commit.RunID, Seq: seq, UserID: userID}
		encoded, err := json.Marshal(args)
		if err != nil {
			return fmt.Errorf("tasks: encode next runner turn: %w", err)
		}
		uniqueKey, uniqueStates, err := taskRunUnique(args)
		if err != nil {
			return fmt.Errorf("tasks: build next runner uniqueness: %w", err)
		}
		// Match River's partial unique index while keeping the runner's INSERT-only grant.
		tag, err := tx.Exec(ctx, `INSERT INTO platform.river_job (args, kind, max_attempts, queue, unique_key, unique_states) VALUES ($1::jsonb, $2, $3, $4, $5, $6::integer::bit(8)) ON CONFLICT (unique_key) WHERE unique_key IS NOT NULL AND unique_states IS NOT NULL AND platform.river_job_state_in_bitmask(unique_states, state) DO NOTHING`, encoded, args.Kind(), app.RunMaxAttempts, app.RunQueue, uniqueKey, uniqueStates)
		if err != nil {
			return fmt.Errorf("tasks: enqueue next runner turn: %w", err)
		}
		if tag.RowsAffected() == 1 {
			if _, err := tx.Exec(ctx, `SELECT pg_notify('platform.river_insert', '{"queue":"task_run"}')`); err != nil {
				return fmt.Errorf("tasks: notify task runner: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return RunnerCommitResult{}, err
	}
	return result, nil
}

func hasRunnerToolCall(messages []agentloop.Message) bool {
	for _, message := range messages {
		if message.Role == agentloop.RoleAssistant && len(message.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

func runnerHistoryHasNudge(history []agentloop.Message) bool {
	if len(history) < 2 {
		return false
	}
	previous := history[len(history)-2]
	return previous.Role == agentloop.RoleUser && previous.Text == firstNudge
}

func applyRunnerFailure(ctx context.Context, tx pgx.Tx, taskID string, status domain.Status, cause string) error {
	next, effect, err := domain.Step(status, domain.Input{Kind: domain.Fail})
	if err != nil {
		return err
	}
	if err := insertTaskEvent(ctx, tx, taskID, effect, "core"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status=$2, cause=$3, claim_token=NULL, lease_until=NULL, reserved=0, updated_at=now() WHERE id=$1::uuid`, taskID, string(next), cause); err != nil {
		return fmt.Errorf("tasks: fail runner stage: %w", err)
	}
	if isSlotFreeStatus(next) {
		if err := releaseRunsTx(ctx, tx, taskID, true); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.approvals SET state='closed', decided_at=now() WHERE task_id=$1::uuid AND state='pending'`, taskID); err != nil {
		return fmt.Errorf("tasks: close approvals on runner failure: %w", err)
	}
	return nil
}

func taskRunUnique(args app.RunJobArgs) ([]byte, byte, error) {
	uniqueArgs, err := json.Marshal(map[string]any{
		"run_id":  args.RunID,
		"seq":     args.Seq,
		"task_id": args.TaskID,
	})
	if err != nil {
		return nil, 0, err
	}
	key := sha256.Sum256([]byte("&kind=" + args.Kind() + "&args=" + string(uniqueArgs)))
	states := uniquestates.UniqueStatesToBitmask([]rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled})
	return key[:], states, nil
}

func uuidOK(value string) bool           { _, err := uuid.Parse(value); return err == nil && len(value) == 36 }
func stringsJoin(values []string) string { return strings.Join(values, ",") }

func applyRunnerStageTools(ctx context.Context, tx pgx.Tx, commit agentloop.TurnCommit, userID string, status domain.Status, planRaw []byte, flow domain.Flow, planApproval, planDigest string, spent, held, budget int64, tainted bool) error {
	results := make(map[string]bool)
	for _, msg := range commit.Messages {
		if msg.Role == agentloop.RoleTool {
			results[msg.ToolID] = !msg.IsError
		}
	}
	var applied bool
	for _, msg := range commit.Messages {
		if msg.Role != agentloop.RoleAssistant {
			continue
		}
		for _, call := range msg.ToolCalls {
			if !results[call.ID] || (call.Name != "submit_plan" && call.Name != "task_done") {
				continue
			}
			if applied {
				return fmt.Errorf("tasks: multiple stage tools in one turn")
			}
			applied = true
			switch call.Name {
			case "submit_plan":
				if status != domain.Planning {
					continue
				}
				var input app.SubmitPlanInput
				if err := json.Unmarshal(call.Arguments, &input); err != nil {
					return fmt.Errorf("tasks: parse plan tool: %w", err)
				}
				var locked []domain.Criterion
				first := planDigest == ""
				if !first {
					var current domain.TaskPlan
					if err := json.Unmarshal(planRaw, &current); err != nil {
						return fmt.Errorf("tasks: read locked plan criteria: %w", err)
					}
					for _, unit := range current.Units {
						for _, criterion := range unit.Criteria {
							if criterion.Source == domain.SourceTemplate || criterion.Source == domain.SourcePerson {
								locked = append(locked, criterion)
							}
						}
					}
				}
				plan, digest, err := app.AcceptSubmitPlan(input, flow, locked)
				if err != nil {
					return fmt.Errorf("tasks: accept plan: %w", err)
				}
				encoded, err := json.Marshal(plan)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET plan = $2::jsonb, plan_digest = $3, passes = false, updated_at = now() WHERE id = $1::uuid`, commit.ObjectID, encoded, digest); err != nil {
					return fmt.Errorf("tasks: save plan: %w", err)
				}
				needsPerson := domain.PlanNeedsPerson(domain.PlanApproval(planApproval), domain.Facts{HasImpact: input.HasImpact, Tainted: tainted, OverBudget: budget > 0 && spent >= budget-held, DigestChanged: planDigest != "" && planDigest != digest, FirstPlan: first})
				kind := domain.Advance
				if needsPerson {
					kind = domain.AskPlan
				}
				if err := applyRunnerTransition(ctx, tx, commit.ObjectID, userID, "planner", status, kind); err != nil {
					return err
				}
				if needsPerson {
					if _, err := tx.Exec(ctx, `INSERT INTO tasks.approvals (task_id,user_id,tool,reason,action,from_status) VALUES ($1::uuid,$2::uuid,'submit_plan','plan',$3,'Planning')`, commit.ObjectID, userID, plan.Units[0].Title); err != nil {
						return fmt.Errorf("tasks: request plan approval: %w", err)
					}
				}
			case "task_done":
				if status != domain.Working {
					continue
				}
				var input app.TaskDoneInput
				if err := json.Unmarshal(call.Arguments, &input); err != nil {
					return fmt.Errorf("tasks: parse done tool: %w", err)
				}
				result, err := app.AcceptTaskDone(input)
				if err != nil {
					return fmt.Errorf("tasks: accept result: %w", err)
				}
				if _, err := insertChatEvent(ctx, tx, commit.ObjectID, result.Summary); err != nil {
					return err
				}
				if err := applyRunnerTransition(ctx, tx, commit.ObjectID, userID, "worker", status, domain.Advance); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func applyRunnerTransition(ctx context.Context, tx pgx.Tx, taskID, userID, actor string, status domain.Status, kind domain.Kind) error {
	next, effect, err := domain.Step(status, domain.Input{Kind: kind})
	if err != nil {
		return err
	}
	if err := insertTaskEvent(ctx, tx, taskID, effect, actor); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET status = $2, updated_at = now() WHERE id = $1::uuid`, taskID, string(next)); err != nil {
		return fmt.Errorf("tasks: runner stage transition: %w", err)
	}
	if isSlotFreeStatus(next) {
		if err := releaseRunsTx(ctx, tx, taskID, false); err != nil {
			return err
		}
	}
	return nil
}
