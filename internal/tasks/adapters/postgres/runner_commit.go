package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivershared/uniquestates"
	"github.com/riverqueue/river/rivertype"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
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
		var owner, status, goal, planApproval, flow, claim, planDigest string
		var runnerOwned, tainted, privateRead, replanned bool
		var budget, held, spent int64
		var stalls, failures int
		var lastGap string
		var planRaw, resultRaw []byte
		if err := tx.QueryRow(ctx, `
			SELECT owner_user_id::text, status, goal, runner_owned, tainted, private_read,
			       budget, held, spent, plan_approval, flow, plan, result, plan_digest,
			       stalls, failures, replanned, last_gap, COALESCE(claim_token::text, '')
			FROM tasks.tasks WHERE id = $1::uuid FOR UPDATE`, commit.ObjectID).Scan(
			&owner, &status, &goal, &runnerOwned, &tainted, &privateRead, &budget, &held, &spent,
			&planApproval, &flow, &planRaw, &resultRaw, &planDigest, &stalls, &failures, &replanned, &lastGap, &claim); err != nil {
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
		verifying := domain.Status(status) == domain.Verifying
		var verifier verifierTurn
		if verifying {
			var err error
			verifier, err = prepareVerifierTurn(ctx, tx, commit.ObjectID, planRaw, resultRaw, commit, s, stalls, failures, replanned, lastGap)
			if err != nil {
				return err
			}
			verifier.goal = goal
		}
		noTool := !hasRunnerToolCall(commit.Messages)
		firstNoTool := !verifying && noTool && !runnerHistoryHasNudge(commit.History)
		if firstNoTool {
			nudge := agentloop.Message{Role: agentloop.RoleUser, Text: firstNudge}
			commit.Messages = append(commit.Messages, nudge)
			commit.History = append(commit.History, nudge)
		}
		var awaiting bool
		if !verifying && domain.Status(status) == domain.Working {
			var err error
			if awaiting, err = applySubtaskTools(ctx, tx, &commit, userID, s.ClaimToken); err != nil {
				return err
			}
		}
		if err := InsertTurnRows(ctx, tx, commit, stageActor(domain.Status(status))); err != nil {
			return err
		}
		if firstNoTool {
			if _, err := insertChatEvent(ctx, tx, commit.ObjectID, firstNudge); err != nil {
				return err
			}
		}
		if !verifying {
			if err := applyRunnerStageTools(ctx, tx, commit, userID, domain.Status(status), planRaw, domain.Flow(flow), planApproval, planDigest, spent, held, budget, tainted || commit.Exposure.Tainted, s.CanRun, s.Impact); err != nil {
				return err
			}
		}
		if !verifying && commit.Hold != nil {
			if _, err := insertBatchApprovalTx(ctx, tx, commit.ObjectID, owner, "core", "", *commit.Hold, false); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET tainted = tainted OR $2, private_read = private_read OR $3, updated_at = now() WHERE id = $1::uuid`, commit.ObjectID, commit.Exposure.Tainted, commit.Exposure.PrivateRead); err != nil {
			return fmt.Errorf("tasks: merge runner exposure: %w", err)
		}
		if verifying {
			if verifier.historyMessage != "" {
				history, err := loadRunHistoryTx(ctx, tx, commit.ObjectID, commit.RunID)
				if err != nil {
					return err
				}
				if len(history) == 0 {
					history = []agentloop.Message{{Role: agentloop.RoleUser, Text: verifier.goal}}
				}
				history = append(history, agentloop.Message{Role: agentloop.RoleUser, Text: verifier.historyMessage})
				if err := s.Store.SaveHistoryTx(ctx, tx, commit.ObjectID, commit.RunID, s.ClaimToken, history); err != nil {
					if errors.Is(err, errHistoryTooLarge) {
						verifier.forceCause = domain.CauseUnknown
					} else {
						return fmt.Errorf("tasks: save verifier history: %w", err)
					}
				}
			}
		} else {
			if err := s.Store.SaveHistoryTx(ctx, tx, commit.ObjectID, commit.RunID, s.ClaimToken, commit.History); err != nil {
				return fmt.Errorf("tasks: save settled history: %w", err)
			}
			if s.ParentSeen > 0 {
				// The parent lines this history got are read; the next turn starts after them.
				if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET parent_seen = GREATEST(parent_seen, $2), updated_at = now() WHERE id = $1::uuid`, commit.ObjectID, s.ParentSeen); err != nil {
					return fmt.Errorf("tasks: move parent cursor: %w", err)
				}
			}
			if s.DecisionSeen != "" {
				if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET decision_seen = GREATEST(decision_seen, $2::uuid), updated_at = now() WHERE id = $1::uuid`, commit.ObjectID, s.DecisionSeen); err != nil {
					return fmt.Errorf("tasks: move decision cursor: %w", err)
				}
			}
		}
		if err := s.Store.SettleTx(audit.WithRunner(ctx, audit.CredentialRun), tx, commit.ObjectID, commit.RunID, s.ClaimToken, commit.CostMicroUSD, commit.SeqStart, len(commit.Messages)); err != nil {
			return fmt.Errorf("tasks: settle runner turn: %w", err)
		}
		if verifying {
			if err := applyVerifierTurn(ctx, tx, commit.ObjectID, userID, verifier); err != nil {
				return err
			}
		} else if noTool && !firstNoTool {
			if err := applyRunnerFailure(ctx, tx, commit.ObjectID, domain.Status(status), domain.CauseUnknown); err != nil {
				return err
			}
		}
		if awaiting {
			// The parent waits for its subtasks without a run slot; wake_parents queues the next run.
			if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET awaiting = true, updated_at = now() WHERE id = $1::uuid`, commit.ObjectID); err != nil {
				return fmt.Errorf("tasks: mark awaiting: %w", err)
			}
			if err := releaseRunsTx(ctx, tx, commit.ObjectID, true); err != nil {
				return err
			}
		}
		var paused, pending, taskAwaiting bool
		if err := tx.QueryRow(ctx, `
			SELECT task.runner_owned, task.status, task.paused, task.awaiting,
			       EXISTS (SELECT 1 FROM tasks.approvals WHERE task_id = task.id AND state = 'pending')
			FROM tasks.tasks AS task WHERE task.id = $1::uuid`, commit.ObjectID).Scan(
			&result.Continue, &status, &paused, &taskAwaiting, &pending); err != nil {
			return fmt.Errorf("tasks: read settled continuation: %w", err)
		}
		result.Continue = result.Continue && isRunnerActiveStatus(domain.Status(status)) && !paused && !pending && !taskAwaiting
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

type verifierTurn struct {
	goal, chat, historyMessage, forceCause string
	plan                                   *domain.TaskPlan
	checks                                 []domain.Check
	inputs                                 map[int]string
	passes, invalid, replaced              bool
	gap                                    string
	brake                                  domain.BrakeDecision
	// findings are the gated new findings with their seq; fixed and
	// stillOpen are resolved seqs; round is this review's round.
	findings         []domain.ReviewFinding
	fixed, stillOpen []int
	round            int
	coreUnknown      bool
	modelUnknown     bool
}

// resultInputs maps every plan unit to the digest of the canonical result.
func resultInputs(plan domain.TaskPlan, result domain.Result) (map[int]string, error) {
	canonical, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	input := fmt.Sprintf("%x", sha256.Sum256(canonical))
	inputs := make(map[int]string, len(plan.Units))
	for _, unit := range plan.Units {
		inputs[unit.Unit] = input
	}
	return inputs, nil
}

func prepareVerifierTurn(ctx context.Context, tx pgx.Tx, taskID string, planRaw, resultRaw []byte, commit agentloop.TurnCommit, store TaskTurnStore, stalls, failures int, replanned bool, lastGap string) (verifierTurn, error) {
	out := verifierTurn{}
	if len(planRaw) == 0 || len(resultRaw) == 0 {
		out.invalid = true
		return out, nil
	}
	var plan domain.TaskPlan
	if err := json.Unmarshal(planRaw, &plan); err != nil || !planHasCriteria(plan) {
		out.invalid = true
		return out, nil
	}
	var result domain.Result
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		out.invalid = true
		return out, nil
	}
	if _, err := domain.AcceptResult(result.Summary, result.Detail); err != nil {
		out.invalid = true
		return out, nil
	}
	inputs, err := resultInputs(plan, result)
	if err != nil {
		return out, err
	}
	out.plan = &plan
	out.inputs = inputs
	var batch int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(batch), 0) + 1 FROM tasks.checks WHERE task_id=$1::uuid`, taskID).Scan(&batch); err != nil {
		return out, fmt.Errorf("tasks: verifier batch: %w", err)
	}
	existing, err := loadChecks(ctx, tx, taskID)
	if err != nil {
		return out, err
	}
	findings, err := loadFindings(ctx, tx, taskID, false)
	if err != nil {
		return out, err
	}
	review := app.ReviewScope(plan, existing, findings, out.inputs)
	out.round = review.Round
	same := store.ReviewSameModel || (commit.Model != "" && commit.Model == store.WorkerModel)
	checks, verdict, coreUnknown, modelUnknown := mergeVerifierChecks(plan, review, commit, store.CoreChecks, same)
	out.checks = checks
	out.coreUnknown, out.modelUnknown = coreUnknown, modelUnknown
	out.fixed, out.stillOpen = verdict.Fixed, verdict.StillOpen
	// Findings land before recordTx, so tasks.follow() and PlanPasses see the same rows.
	var seq int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM tasks.review_findings WHERE task_id=$1::uuid`, taskID).Scan(&seq); err != nil {
		return out, fmt.Errorf("tasks: finding seq: %w", err)
	}
	for _, finding := range app.GateFindings(verdict.Findings, result) {
		finding.Seq, finding.Round, finding.State = seq, review.Round, domain.FindingOpen
		out.findings = append(out.findings, finding)
		seq++
	}
	after := make([]domain.ReviewFinding, 0, len(findings)+len(out.findings))
	for _, finding := range findings {
		switch {
		case slices.Contains(out.fixed, finding.Seq):
			finding.State = domain.FindingFixed
		case slices.Contains(out.stillOpen, finding.Seq):
			finding.Round = review.Round
		}
		after = append(after, finding)
	}
	after = append(after, out.findings...)
	var open []domain.ReviewFinding
	for _, finding := range after {
		if finding.State == domain.FindingOpen && finding.Blocking {
			open = append(open, finding)
		}
	}
	candidate := append([]domain.Check(nil), checks...)
	var failed []domain.Check
	for i := range candidate {
		criterion, ok := criterionAt(&plan, candidate[i].Unit, candidate[i].Criterion)
		if !ok {
			return out, domain.ErrPlan
		}
		candidate[i].Batch, candidate[i].Seq = batch, i+1
		candidate[i].Digest = domain.CheckDigest(criterion, out.inputs[candidate[i].Unit])
		if candidate[i].Verdict != domain.VerdictPass {
			failed = append(failed, candidate[i])
		}
	}
	out.passes = domain.PlanPasses(&plan, append(existing, candidate...), after, out.inputs)
	if out.passes {
		out.chat = fmt.Sprintf("Checks passed: %d of %d", len(checks), len(checks))
		return out, nil
	}
	out.gap = verdictGap(failed)
	out.chat = verifierChat(failed, len(checks))
	if store.CoreReplaced {
		// A replaced sandbox lost earlier work: rework, never counted by the brake.
		out.replaced = true
		out.historyMessage = sandboxReplacedRework
		return out, nil
	}
	if out.gap == "" {
		out.forceCause = domain.CauseUnknown
		return out, nil
	}
	reviewRound := 0
	if len(open) > 0 {
		reviewRound = review.Round
	}
	out.brake = domain.Brake(domain.BrakeState{Stalls: stalls, Failures: failures, Replanned: replanned, LastGap: lastGap, ReviewRound: reviewRound, HasUnknown: coreUnknown || modelUnknown}, out.gap)
	switch {
	case out.brake.Action == domain.BrakeContinue, out.reviewHold():
		out.historyMessage = verifierReworkMessage(failed, open, false)
	case out.brake.Action == domain.BrakeReplan:
		out.historyMessage = verifierReworkMessage(failed, open, true)
	}
	return out, nil
}

// reviewHold reports a brake hold the owner decides: the review limit, or a
// model verdict that stayed unknown while every core check was read.
func (turn verifierTurn) reviewHold() bool {
	if turn.brake.Action != domain.BrakeHold {
		return false
	}
	return turn.brake.Reason == domain.ReasonReviewLimit || (turn.brake.Reason == domain.ReasonUnknown && !turn.coreUnknown && turn.modelUnknown)
}

func acceptedVerdict(commit agentloop.TurnCommit, plan domain.TaskPlan, review app.Review) (app.Verdict, bool) {
	results := map[string]bool{}
	for _, msg := range commit.Messages {
		if msg.Role == agentloop.RoleTool && !msg.IsError {
			results[msg.ToolID] = true
		}
	}
	for _, msg := range commit.Messages {
		if msg.Role != agentloop.RoleAssistant {
			continue
		}
		for _, call := range msg.ToolCalls {
			if call.Name != "submit_verdict" || !results[call.ID] {
				continue
			}
			var input app.SubmitVerdictInput
			if err := json.Unmarshal(call.Arguments, &input); err != nil {
				return app.Verdict{}, false
			}
			verdict, err := app.AcceptVerdict(input, plan, review)
			return verdict, err == nil
		}
	}
	return app.Verdict{}, false
}

// sandboxReplacedRework is the history text of a verify turn whose sandbox was replaced.
const sandboxReplacedRework = "The task sandbox was replaced during verification. Files and changes from earlier steps are gone. Redo the work, then call task_done again."

// mergeVerifierChecks returns the batch rows in plan order: core's check for
// every exists and command criterion, the accepted verdict (or unknown) for
// each Judge and Resolve criterion, and a pass for each Carry criterion.
// Model rows record the served model. coreUnknown is a core check that is
// unknown; modelUnknown is a model row that is unknown or a missing verdict.
func mergeVerifierChecks(plan domain.TaskPlan, review app.Review, commit agentloop.TurnCommit, core []domain.Check, same bool) (checks []domain.Check, verdict app.Verdict, coreUnknown, modelUnknown bool) {
	verdict, ok := acceptedVerdict(commit, plan, review)
	model := verdict.Checks
	if !ok {
		verdict = app.Verdict{}
		model = unknownVerdictChecks(plan, review)
	}
	find := func(from []domain.Check, unit, criterion int) (domain.Check, bool) {
		for _, check := range from {
			if check.Unit == unit && check.Criterion == criterion {
				return check, true
			}
		}
		return domain.Check{}, false
	}
	carried := func(unit, criterion int) bool {
		return slices.ContainsFunc(review.Carry, func(due domain.DueCheck) bool { return due.Unit == unit && due.Criterion == criterion })
	}
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			if app.ModelJudged(criterion.Kind) {
				if check, ok := find(model, unit.Unit, criterion.Criterion); ok {
					check.Model, check.SameModel = commit.Model, same
					modelUnknown = modelUnknown || check.Verdict == domain.VerdictUnknown
					checks = append(checks, check)
				} else if carried(unit.Unit, criterion.Criterion) {
					checks = append(checks, domain.Check{Name: fmt.Sprintf("u%dc%d", unit.Unit, criterion.Criterion), Unit: unit.Unit, Criterion: criterion.Criterion, Kind: criterion.Kind, Verdict: domain.VerdictPass, Code: 0, Excerpt: "carried from an earlier round"})
				}
				continue
			}
			check, ok := find(core, unit.Unit, criterion.Criterion)
			if !ok {
				check = domain.Check{Name: fmt.Sprintf("u%dc%d", unit.Unit, criterion.Criterion), Unit: unit.Unit, Criterion: criterion.Criterion, Kind: criterion.Kind, Verdict: domain.VerdictUnknown, Code: 1, Excerpt: "no core check"}
			}
			coreUnknown = coreUnknown || check.Verdict == domain.VerdictUnknown
			checks = append(checks, check)
		}
	}
	return checks, verdict, coreUnknown, modelUnknown
}

// unknownVerdictChecks is one unknown check per Judge and Resolve criterion, in plan order.
func unknownVerdictChecks(plan domain.TaskPlan, review app.Review) []domain.Check {
	checks := make([]domain.Check, 0)
	for _, unit := range plan.Units {
		for _, criterion := range unit.Criteria {
			judged := slices.ContainsFunc(review.Judge, func(due domain.DueCheck) bool { return due.Unit == unit.Unit && due.Criterion == criterion.Criterion })
			resolved := slices.ContainsFunc(review.Resolve, func(f domain.ReviewFinding) bool { return f.Unit == unit.Unit && f.Criterion == criterion.Criterion })
			if !app.ModelJudged(criterion.Kind) || (!judged && !resolved) {
				continue
			}
			checks = append(checks, domain.Check{Name: fmt.Sprintf("u%dc%d", unit.Unit, criterion.Criterion), Unit: unit.Unit, Criterion: criterion.Criterion, Kind: criterion.Kind, Verdict: domain.VerdictUnknown, Code: 1, Excerpt: "no valid verdict"})
		}
	}
	return checks
}

func verdictGap(checks []domain.Check) string {
	pairs := make([]string, 0, len(checks))
	for _, check := range checks {
		pairs = append(pairs, fmt.Sprintf("u%dc%d", check.Unit, check.Criterion))
	}
	return strings.Join(pairs, ",")
}

func verifierChat(failed []domain.Check, total int) string {
	parts := make([]string, 0, len(failed))
	for _, check := range failed {
		parts = append(parts, fmt.Sprintf("u%dc%d %s: %s", check.Unit, check.Criterion, check.Verdict, check.Excerpt))
	}
	return truncateRunes(fmt.Sprintf("Checks failed: %d of %d: %s", len(failed), total, strings.Join(parts, "; ")), domain.ChatRunes)
}

func verifierReworkMessage(failed []domain.Check, open []domain.ReviewFinding, replan bool) string {
	prefix := "Verification failed. Fix these criteria, then call task_done again:\n"
	if replan {
		prefix = "Verification failed twice on the same criteria. Submit a new plan with submit_plan that fixes them:\n"
	}
	var body strings.Builder
	body.WriteString(prefix)
	for _, check := range failed {
		_, _ = fmt.Fprintf(&body, "- u%dc%d %s: %s\n", check.Unit, check.Criterion, check.Verdict, trustfence.Wrap(trustfence.TagUntrust, "verdict-reason", check.Excerpt))
	}
	for _, finding := range open {
		_, _ = fmt.Fprintf(&body, "- finding %d u%dc%d: %s\n", finding.Seq, finding.Unit, finding.Criterion, findingFence(finding))
	}
	return strings.TrimSuffix(body.String(), "\n")
}

// findingFence wraps a reviewer finding as untrusted text.
func findingFence(finding domain.ReviewFinding) string {
	return trustfence.Wrap(trustfence.TagUntrust, "finding", finding.Title+"\n"+finding.Detail+"\nEvidence: "+finding.Evidence)
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func loadRunHistoryTx(ctx context.Context, tx pgx.Tx, taskID, runID string) ([]agentloop.Message, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT history FROM tasks.run_history WHERE run_id=$1::uuid`, runID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tasks: load verifier history: %w", err)
	}
	var history []agentloop.Message
	if err := json.Unmarshal(raw, &history); err != nil {
		return nil, fmt.Errorf("tasks: decode verifier history: %w", err)
	}
	return history, nil
}

func applyVerifierTurn(ctx context.Context, tx pgx.Tx, taskID, userID string, turn verifierTurn) error {
	if turn.invalid {
		return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, domain.CauseUnknown)
	}
	for _, finding := range turn.findings {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks.review_findings (task_id, seq, unit, criterion, title, detail, evidence, blocking, round)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)`,
			taskID, finding.Seq, finding.Unit, finding.Criterion, finding.Title, finding.Detail, finding.Evidence, finding.Blocking, finding.Round); err != nil {
			return fmt.Errorf("tasks: insert finding: %w", err)
		}
	}
	if len(turn.fixed) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE tasks.review_findings SET state='fixed' WHERE task_id=$1::uuid AND seq = ANY($2) AND state='open'`, taskID, turn.fixed); err != nil {
			return fmt.Errorf("tasks: fix findings: %w", err)
		}
	}
	if len(turn.stillOpen) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE tasks.review_findings SET round=$3 WHERE task_id=$1::uuid AND seq = ANY($2) AND state='open'`, taskID, turn.stillOpen, turn.round); err != nil {
			return fmt.Errorf("tasks: keep findings open: %w", err)
		}
	}
	passes, err := recordTx(ctx, tx, taskID, turn.plan, turn.checks, turn.inputs)
	if err != nil {
		return err
	}
	if passes != turn.passes {
		return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, domain.CauseUnknown)
	}
	if _, err := insertChatEvent(ctx, tx, taskID, turn.chat); err != nil {
		return err
	}
	if passes {
		return applyRunnerTransition(ctx, tx, taskID, userID, "core", domain.Verifying, domain.Pass)
	}
	if turn.forceCause != "" {
		return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, turn.forceCause)
	}
	if turn.replaced {
		return applyRunnerTransition(ctx, tx, taskID, userID, "core", domain.Verifying, domain.Rework)
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET stalls=$2, failures=$3, replanned=$4, last_gap=$5, updated_at=now() WHERE id=$1::uuid`, taskID, turn.brake.Stalls, turn.brake.Failures, turn.brake.Replanned, turn.brake.LastGap); err != nil {
		return fmt.Errorf("tasks: save verifier brake: %w", err)
	}
	switch turn.brake.Action {
	case domain.BrakeContinue:
		return applyRunnerTransition(ctx, tx, taskID, userID, "core", domain.Verifying, domain.Rework)
	case domain.BrakeReplan:
		if err := applyRunnerTransition(ctx, tx, taskID, userID, "core", domain.Verifying, domain.Rework); err != nil {
			return err
		}
		return applyRunnerTransition(ctx, tx, taskID, userID, "core", domain.Working, domain.Replan)
	case domain.BrakeHold:
		if turn.reviewHold() {
			if err := applyRunnerStep(ctx, tx, taskID, "core", domain.Verifying, domain.Input{Kind: domain.Hold, Reason: turn.brake.Reason}); err != nil {
				return err
			}
			action := "Verification could not decide every criterion"
			if turn.brake.Reason == domain.ReasonReviewLimit {
				action = "Review still finds blocking issues after 3 rounds"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO tasks.approvals (task_id, user_id, tool, reason, action, from_status) VALUES ($1::uuid, $2::uuid, 'submit_verdict', $3, $4, 'Verifying')`, taskID, userID, turn.brake.Reason, action); err != nil {
				return fmt.Errorf("tasks: request review approval: %w", err)
			}
			return nil
		}
		switch turn.brake.Reason {
		case domain.ReasonFailing:
			return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, domain.CauseFailing)
		case domain.ReasonStalled:
			return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, domain.CauseStalled)
		default:
			return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, domain.CauseUnknown)
		}
	default:
		return applyRunnerFailure(ctx, tx, taskID, domain.Verifying, domain.CauseUnknown)
	}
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

func applyRunnerStageTools(ctx context.Context, tx pgx.Tx, commit agentloop.TurnCommit, userID string, status domain.Status, planRaw []byte, flow domain.Flow, planApproval, planDigest string, spent, held, budget int64, tainted, canRun, impact bool) error {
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
			if !results[call.ID] || (call.Name != "submit_plan" && call.Name != "task_done" && call.Name != "ask_person" && call.Name != "spawn_subtask" && call.Name != "await_subtasks" && call.Name != "send_subtask" && call.Name != "cancel_subtask") {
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
				plan, digest, err := app.AcceptSubmitPlan(input, flow, locked, canRun)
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
				if planDigest != "" && planDigest != digest {
					// A new plan makes every open finding stale.
					if _, err := tx.Exec(ctx, `UPDATE tasks.review_findings SET state='dismissed' WHERE task_id=$1::uuid AND state='open'`, commit.ObjectID); err != nil {
						return fmt.Errorf("tasks: dismiss findings: %w", err)
					}
				}
				needsPerson := domain.PlanNeedsPerson(domain.PlanApproval(planApproval), domain.Facts{HasImpact: input.HasImpact || impact, Tainted: tainted, OverBudget: (budget > 0 && spent >= budget-held) || budget > domain.DefaultBudget, DigestChanged: planDigest != "" && planDigest != digest, FirstPlan: first})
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
				encoded, err := json.Marshal(result)
				if err != nil {
					return fmt.Errorf("tasks: encode result: %w", err)
				}
				if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET result=$2::jsonb, updated_at=now() WHERE id=$1::uuid`, commit.ObjectID, encoded); err != nil {
					return fmt.Errorf("tasks: save result: %w", err)
				}
				if _, err := insertChatEvent(ctx, tx, commit.ObjectID, result.Summary); err != nil {
					return err
				}
				if err := applyRunnerTransition(ctx, tx, commit.ObjectID, userID, "worker", status, domain.Advance); err != nil {
					return err
				}
			case "ask_person":
				if status != domain.Planning && status != domain.Working {
					continue
				}
				question, ok := app.AskPersonQuestion(call.Arguments)
				if !ok {
					return fmt.Errorf("tasks: parse ask_person tool: %w", domain.ErrChat)
				}
				firstLine, _, _ := strings.Cut(question, "\n")
				ask, err := domain.NewAsk("ask_person", domain.ReasonQuestion, truncateRunes(strings.TrimSpace(firstLine), domain.ActionRunes))
				if err != nil {
					return fmt.Errorf("tasks: ask_person action: %w", err)
				}
				actor := "worker"
				if status == domain.Planning {
					actor = "planner"
				}
				if err := applyRunnerStep(ctx, tx, commit.ObjectID, actor, status, domain.Input{Kind: domain.Hold, Reason: domain.ReasonQuestion}); err != nil {
					return err
				}
				callRef, err := json.Marshal(struct {
					CallID   string `json:"call_id"`
					ToolName string `json:"tool_name"`
				}{call.ID, "ask_person"})
				if err != nil {
					return fmt.Errorf("tasks: encode ask_person call: %w", err)
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO tasks.approvals (task_id, user_id, tool, reason, action, preview, from_status, calls, untrusted_origin)
					VALUES ($1::uuid, $2::uuid, 'ask_person', 'question', $3, $4, $5, ARRAY[$6::jsonb], $7)`,
					commit.ObjectID, userID, ask.Action, question, string(status), string(callRef), tainted); err != nil {
					return fmt.Errorf("tasks: request ask_person approval: %w", err)
				}
			}
		}
	}
	return nil
}

func applyRunnerTransition(ctx context.Context, tx pgx.Tx, taskID, userID, actor string, status domain.Status, kind domain.Kind) error {
	return applyRunnerStep(ctx, tx, taskID, actor, status, domain.Input{Kind: kind})
}

func applyRunnerStep(ctx context.Context, tx pgx.Tx, taskID, actor string, status domain.Status, input domain.Input) error {
	next, effect, err := domain.Step(status, input)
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

// applySubtaskTools applies the turn's accepted spawn_subtask,
// await_subtasks, send_subtask or cancel_subtask call and writes its tool result into commit. A spawn the
// database refuses rolls back its savepoint only, so the turn still commits
// with a result that names the reason. awaiting reports an await call with
// open subtasks: the result stays the placeholder until the wake.
func applySubtaskTools(ctx context.Context, tx pgx.Tx, commit *agentloop.TurnCommit, userID, claim string) (bool, error) {
	awaiting := false
	results := make(map[string]bool)
	for _, msg := range commit.Messages {
		if msg.Role == agentloop.RoleTool {
			results[msg.ToolID] = !msg.IsError
		}
	}
	for _, msg := range commit.Messages {
		if msg.Role != agentloop.RoleAssistant {
			continue
		}
		for _, call := range msg.ToolCalls {
			if !results[call.ID] {
				continue
			}
			switch call.Name {
			case "spawn_subtask":
				goal, budget, ok := app.SpawnSubtaskInput(call.Arguments)
				if !ok {
					return false, fmt.Errorf("tasks: parse spawn_subtask tool: %w", domain.ErrInput)
				}
				text, refused, err := spawnSubtaskTx(ctx, tx, commit.ObjectID, claim, userID, goal, budget)
				if err != nil {
					return false, err
				}
				setToolResult(commit, call.ID, text, refused)
			case "await_subtasks":
				rows, open, err := readSubtasksTx(ctx, tx, commit.ObjectID)
				if err != nil {
					return false, err
				}
				if open > 0 {
					awaiting = true
					continue
				}
				setToolResult(commit, call.ID, subtaskOutcomes(rows), false)
			case "send_subtask":
				childID, message, ok := app.SendSubtaskInput(call.Arguments)
				if !ok {
					return false, fmt.Errorf("tasks: parse send_subtask tool: %w", domain.ErrInput)
				}
				_, refusal, err := lockOpenChildTx(ctx, tx, commit.ObjectID, childID)
				if err != nil {
					return false, err
				}
				if refusal != "" {
					setToolResult(commit, call.ID, refusal, true)
					continue
				}
				if err := insertParentLine(ctx, tx, childID, message); err != nil {
					return false, err
				}
				setToolResult(commit, call.ID, "message sent to subtask "+childID, false)
			case "cancel_subtask":
				childID, reason, ok := app.CancelSubtaskInput(call.Arguments)
				if !ok {
					return false, fmt.Errorf("tasks: parse cancel_subtask tool: %w", domain.ErrInput)
				}
				status, refusal, err := lockOpenChildTx(ctx, tx, commit.ObjectID, childID)
				if err != nil {
					return false, err
				}
				if refusal != "" {
					setToolResult(commit, call.ID, refusal, true)
					continue
				}
				if err := failRunnerTx(ctx, tx, childID, string(status), domain.ParentCanceled); err != nil {
					return false, err
				}
				if err := insertParentLine(ctx, tx, childID, "Canceled: "+reason); err != nil {
					return false, err
				}
				setToolResult(commit, call.ID, "subtask "+childID+" canceled", false)
			}
		}
	}
	return awaiting, nil
}

// lockOpenChildTx locks child childID of parentID. refusal is the tool
// result when it is not a child of parentID (or not visible) or has finished.
func lockOpenChildTx(ctx context.Context, tx pgx.Tx, parentID, childID string) (status domain.Status, refusal string, err error) {
	var raw string
	err = tx.QueryRow(ctx, `SELECT status FROM tasks.tasks WHERE id = $1::uuid AND parent_id = $2::uuid FOR UPDATE`, childID, parentID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "subtask refused: " + childID + " is not a subtask of this task", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("tasks: lock subtask: %w", err)
	}
	status = domain.Status(raw)
	if status == domain.Done || status == domain.Failed {
		return status, "subtask refused: " + childID + " already finished", nil
	}
	return status, "", nil
}

// spawnSubtaskTx opens one child through tasks.spawn_child in a savepoint
// and returns the tool result text. refused is true when the database
// refused the child for a reason the model can act on.
func spawnSubtaskTx(ctx context.Context, tx pgx.Tx, parentID, claim, userID, goal string, budget int64) (text string, refused bool, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("tasks: spawn savepoint: %w", err)
	}
	var childID string
	err = sp.QueryRow(ctx, `SELECT tasks.spawn_child($1::uuid, $2::uuid, $3, $4)::text`, parentID, claim, goal, budget).Scan(&childID)
	if err == nil {
		err = insertTaskEvent(ctx, sp, childID, domain.Effect{Kind: domain.Open, To: domain.Planning}, "core")
	}
	if err != nil {
		if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
			return "", false, fmt.Errorf("tasks: spawn rollback: %w", rollbackErr)
		}
		if reason, ok := spawnRefusal(err); ok {
			return reason, true, nil
		}
		return "", false, fmt.Errorf("tasks: spawn subtask: %w", err)
	}
	if err := sp.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("tasks: spawn release: %w", err)
	}
	if err := EnqueueSweepTx(ctx, tx, userID); err != nil {
		return "", false, err
	}
	return fmt.Sprintf("subtask %s started: %s", childID, goal), false, nil
}

// spawnRefusal maps a refused spawn_child to the tool result text. Any
// other error fails the turn.
func spawnRefusal(err error) (string, bool) {
	if isAccessRefusal(err) || errors.Is(err, app.ErrAccess) || strings.Contains(err.Error(), "tasks: spawn") {
		return "subtask refused: not allowed", true
	}
	mapped := childWriteErr(err)
	switch {
	case errors.Is(mapped, domain.ErrDepth):
		return "subtask refused: a subtask cannot start subtasks", true
	case errors.Is(mapped, domain.ErrFanout):
		return fmt.Sprintf("subtask refused: this task already has %d subtasks", domain.Fanout), true
	case errors.Is(mapped, domain.ErrCeiling):
		return fmt.Sprintf("subtask refused: %d subtasks are open, wait for one to finish", domain.ChildCap), true
	case errors.Is(mapped, domain.ErrBudget):
		return "subtask refused: the budget is more than this task has left", true
	case errors.Is(mapped, domain.ErrAuthority), errors.Is(mapped, domain.ErrTaint):
		return "subtask refused: not allowed", true
	default:
		return "", false
	}
}

// setToolResult rewrites the result of call callID in the turn's messages
// and in the saved history.
func setToolResult(commit *agentloop.TurnCommit, callID, text string, isError bool) {
	for _, list := range [][]agentloop.Message{commit.Messages, commit.History} {
		for i := range list {
			if list[i].Role == agentloop.RoleTool && list[i].ToolID == callID {
				list[i].Text = text
				list[i].IsError = isError
			}
		}
	}
}
