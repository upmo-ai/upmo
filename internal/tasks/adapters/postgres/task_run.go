package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/agents"
	gatewayapi "github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/runtime"
	taskgateway "github.com/upmo-ai/upmo/internal/tasks/adapters/gateway"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const (
	BusySnooze = app.SnoozeBase
	firstNudge = "Continue by calling submit_plan or task_done."
)

type TaskRunAgentLookup interface {
	GetAgent(context.Context, agents.Access, string) (agents.Agent, error)
}

type TaskRunWorker struct {
	Store        Store
	Gateway      taskgateway.Client
	Agents       TaskRunAgentLookup
	DefaultRoute string
	ResolveModel func(context.Context, string, agents.Agent, []string) (gatewayapi.TaskModelMeta, error)
	// SavedDefault reads the task owner's saved chat default; nil result is
	// none saved. A nil func is none saved too: OpenRunWorker never leaves it
	// nil.
	SavedDefault func(ctx context.Context, ownerID string) (*domain.SavedChoice, error)
	// Sandboxes runs a Working turn's sandbox tools. Nil or not Ready offers none.
	Sandboxes *runtime.TaskSandboxes
}

// installRoute is the install's chat route, "chat" when none is set.
func (w TaskRunWorker) installRoute() string {
	if w.DefaultRoute == "" {
		return "chat"
	}
	return w.DefaultRoute
}

type taskRunSnapshot struct {
	AgentID, TeamID, Goal, Flow, PlanApproval, Status, Visibility, Repo string
	Budget, Spent, Held                                                 int64
	Plan, Result                                                        []byte
	Tainted, Paused, PlanApproved                                       bool
}

// RunTaskTurn runs one turn, then releases the task sandbox when the turn
// left the task Done, Failed or ended.
func (w TaskRunWorker) RunTaskTurn(ctx context.Context, job *river.Job[app.RunJobArgs]) error {
	args := job.Args
	if _, err := uuid.Parse(args.TaskID); err != nil || len(args.TaskID) != 36 || !uuidNotEmpty(args.RunID) || !uuidNotEmpty(args.UserID) || args.Seq < 1 {
		return river.JobCancel(app.ErrNotRunnable)
	}
	err := w.runTaskTurn(ctx, args)
	w.releaseEndedSandbox(ctx, args)
	return err
}

// releaseEndedSandbox releases the task sandbox once the task is Done,
// Failed or ended. Budget and limit pauses keep it; sandboxd reclaims it at
// its TTL and a later turn re-creates it. A failure is logged.
func (w TaskRunWorker) releaseEndedSandbox(ctx context.Context, args app.RunJobArgs) {
	if !w.Sandboxes.Ready() {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tx, err := w.Store.beginRunner(cleanup, app.Access{UserID: args.UserID, Allow: "task:edit"})
	if err != nil {
		slog.Warn("tasks: release task sandbox", "task_id", args.TaskID, "error", err)
		return
	}
	var status, reason string
	err = tx.QueryRow(cleanup, `SELECT status, COALESCE(pause_reason, '') FROM tasks.tasks WHERE id = $1::uuid`, args.TaskID).Scan(&status, &reason)
	_ = tx.Rollback(cleanup)
	if err != nil {
		slog.Warn("tasks: release task sandbox", "task_id", args.TaskID, "error", err)
		return
	}
	if status != string(domain.Done) && status != string(domain.Failed) && reason != "ended" {
		return
	}
	if err := w.Sandboxes.Release(cleanup, args.TaskID); err != nil {
		slog.Warn("tasks: release task sandbox", "task_id", args.TaskID, "error", err)
	}
}

func (w TaskRunWorker) runTaskTurn(ctx context.Context, args app.RunJobArgs) error {
	access := app.Access{UserID: args.UserID, Allow: "task:edit"}
	claim, err := w.Store.ClaimRun(ctx, access, args.TaskID, args.RunID, args.Seq)
	if errors.Is(err, app.ErrBusy) {
		return river.JobSnooze(BusySnooze)
	}
	if errors.Is(err, app.ErrAlready) || errors.Is(err, app.ErrNotRunnable) || errors.Is(err, app.ErrGone) {
		return nil
	}
	if errors.Is(err, app.ErrAccess) {
		return w.handleLostAccess(ctx, args, "", func() error {
			return river.JobSnooze(app.SnoozeBase)
		})
	}
	if err != nil {
		return river.JobSnooze(app.SnoozeBase)
	}
	allow, teams, err := w.Store.liveRunnerAccess(ctx, args.UserID)
	if errors.Is(err, app.ErrAccess) || (err == nil && !hasPermission(strings.Join(allow, ","), "task:edit")) {
		return w.handleLostAccess(ctx, args, claim.Token, func() error {
			w.release(ctx, access, args.TaskID, claim.Token)
			return river.JobSnooze(app.SnoozeBase)
		})
	}
	if err != nil {
		w.release(ctx, access, args.TaskID, claim.Token)
		return river.JobSnooze(app.SnoozeBase)
	}
	access.Allow = strings.Join(allow, ",")
	access.Teams = "{" + strings.Join(teams, ",") + "}"
	snapshot, err := w.loadTask(ctx, access, args, claim.Status, teams)
	if errors.Is(err, pgx.ErrNoRows) {
		return w.handleLostAccess(ctx, args, claim.Token, func() error {
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		})
	}
	if err != nil {
		return w.snoozeOrFail(ctx, access, args, claim.Token, true)
	}
	if snapshot.AgentID == "" {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseAccess)
	}
	if w.Agents == nil {
		return w.snoozeOrFail(ctx, access, args, claim.Token, true)
	}
	agent, err := w.Agents.GetAgent(ctx, agents.Access{UserID: args.UserID, Allow: access.Allow, Teams: access.Teams}, snapshot.AgentID)
	if errors.Is(err, agents.ErrAgentNotFound) {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseAccess)
	}
	if err != nil {
		return w.snoozeOrFail(ctx, access, args, claim.Token, true)
	}
	if !agent.Share.CanUse || !agent.Enabled {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseAccess)
	}
	var plan *domain.TaskPlan
	var locked []domain.Criterion
	if len(snapshot.Plan) > 0 {
		plan = &domain.TaskPlan{}
		if err := json.Unmarshal(snapshot.Plan, plan); err != nil {
			if claim.Status == domain.Verifying {
				return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
			}
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		}
		for _, unit := range plan.Units {
			for _, criterion := range unit.Criteria {
				if criterion.Source == domain.SourceTemplate || criterion.Source == domain.SourcePerson {
					locked = append(locked, criterion)
				}
			}
		}
	}
	if claim.Status == domain.Verifying && (plan == nil || !planHasCriteria(*plan) || len(snapshot.Result) == 0) {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
	}
	var classes []string
	if w.Sandboxes.Ready() {
		classes = agent.ToolClasses
	}
	if claim.Status != domain.Planning && !snapshot.PlanApproved {
		// Shell and file run only after a person approved a plan for this task.
		classes = slices.DeleteFunc(slices.Clone(classes), impactClass)
	}
	var review *app.Review
	var result domain.Result
	var workerModel string
	if claim.Status == domain.Verifying {
		if err := json.Unmarshal(snapshot.Result, &result); err != nil {
			return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
		}
		if _, err := domain.AcceptResult(result.Summary, result.Detail); err != nil {
			return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
		}
		inputs, err := resultInputs(*plan, result)
		if err != nil {
			return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
		}
		var scope app.Review
		if scope, workerModel, err = w.reviewRead(ctx, access, args.TaskID, *plan, inputs); err != nil {
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		}
		review = &scope
	}
	// The model is chosen after the review read: a verify turn needs the
	// worker's model to pick a different one.
	var meta gatewayapi.TaskModelMeta
	reviewSame := false
	if w.ResolveModel != nil {
		meta, err = w.ResolveModel(ctx, args.UserID, agent, teams)
	} else {
		agentModel := domain.AgentModel{Route: agent.DefaultRoute, Provider: agent.DefaultModelProvider, Model: agent.DefaultModelID}
		var saved *domain.SavedChoice
		if domain.SavedEligible(agentModel) && w.SavedDefault != nil {
			// Only the owner's own saved default applies, read fresh each step.
			if saved, err = w.SavedDefault(ctx, args.UserID); err != nil {
				return w.snoozeOrFail(ctx, access, args, claim.Token, true)
			}
		}
		choice := gatewayapi.TaskModelChoice(domain.ChooseModel(agentModel, saved, w.installRoute()))
		if claim.Status == domain.Verifying {
			var reviewer gatewayapi.ReviewerModel
			reviewer, err = gatewayapi.ResolveReviewerModel(ctx, w.Store.Pool, args.UserID, teams, snapshot.TeamID, choice, workerModel)
			meta, reviewSame = reviewer.Meta, reviewer.SameModel
		} else {
			meta, err = gatewayapi.ResolveTaskModel(ctx, w.Store.Pool, args.UserID, teams, snapshot.TeamID, choice)
		}
	}
	if errors.Is(err, gatewayapi.ErrTaskModelUnavailable) {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseAccess)
	}
	if err != nil || strings.TrimSpace(meta.Route) == "" {
		return w.snoozeOrFail(ctx, access, args, claim.Token, true)
	}
	tools, handlers := app.StageTools(claim.Status, domain.Flow(snapshot.Flow), locked, plan, classes, review)
	var history []agentloop.Message
	var parentSeen int
	var decisionSeen string
	system := "You are executing a task. Use submit_plan while planning or task_done when the work is complete."
	if claim.Status == domain.Verifying {
		resultRaw, err := json.Marshal(result)
		if err != nil {
			return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
		}
		history = []agentloop.Message{{Role: agentloop.RoleUser, Text: verifierPrompt(snapshot.Goal, *review, string(resultRaw))}}
		system = "You are verifying a task result. Judge each criterion only from the result below. Call submit_verdict once with one verdict per criterion: pass, fail or unknown, and a short reason."
		if review.Round > 1 {
			system = "You are verifying a task result. Judge each listed criterion and each open finding only from the result below. Call submit_verdict once with one verdict per listed criterion and one resolution per open finding: fixed true or false."
		}
	} else {
		var err error
		history, err = w.Store.LoadHistory(ctx, access, args.TaskID, args.RunID)
		if err != nil {
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		}
		if len(history) == 0 {
			history = []agentloop.Message{{Role: agentloop.RoleUser, Text: snapshot.Goal}}
		}
		callID, state, answer, err := w.Store.AskDecision(ctx, access, args.TaskID)
		if err != nil {
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		}
		switch domain.ApprovalState(state) {
		case domain.ApprovalApproved:
			history = answerAsk(history, callID, "The task owner answered: "+answer)
		case domain.ApprovalDenied:
			history = answerAsk(history, callID, domain.DeclinedToolResult)
		}
		if awaitPending(history) {
			outcomes, err := w.Store.SubtaskOutcomes(ctx, access, args.TaskID)
			if err != nil {
				return w.snoozeOrFail(ctx, access, args, claim.Token, true)
			}
			history = answerAwait(history, outcomes)
		}
		denials, denialSeen, err := w.Store.PlanDenials(ctx, access, args.TaskID)
		if err != nil {
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		}
		for _, text := range denials {
			history = append(history, agentloop.Message{Role: agentloop.RoleUser, Text: text})
		}
		decisionSeen = denialSeen
		lines, last, err := w.Store.ParentLines(ctx, access, args.TaskID)
		if err != nil {
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		}
		if len(lines) > 0 {
			history = append(history, agentloop.Message{Role: agentloop.RoleUser, Text: parentMessage(lines)})
			parentSeen = last
		}
	}
	var paidCost int64
	liveText := &liveWriter{ctx: ctx, write: func(ctx context.Context, text string) error {
		return w.Store.WriteLiveText(ctx, access, args.TaskID, claim.Token, text, claim.PrivateRead)
	}}
	model := taskgateway.Turns{Client: w.Gateway, TaskID: args.TaskID, ClaimToken: claim.Token, AgentID: agent.ID, TeamID: snapshot.TeamID, LastCost: &paidCost, OnText: liveText.add}
	model.ModelMeta.Route = meta.Route
	model.ModelMeta.PinProvider = meta.PinProvider
	model.ModelMeta.PinModel = meta.PinModel
	model.ModelMeta.PinAccount = meta.PinAccount
	model.ModelMeta.RouteID = meta.RouteID
	model.ModelMeta.DefaultRoute = meta.DefaultRoute
	model.ModelMeta.Stored = meta.Stored
	model.ModelMeta.ContextWindow = meta.ContextWindow
	modelAccess := agentloop.AccessScope{UserID: args.UserID, Allow: access.Allow, UserTeams: teams, ObjectID: args.TaskID, ObjectVisibility: agentloop.Visibility(snapshot.Visibility), VisibilityTeamID: snapshot.TeamID}
	// classes holds the agent's classes only when sandboxd is Ready.
	canRun := slices.Contains(classes, "shell")
	live := func(ctx context.Context) error { return w.Store.CheckClaim(ctx, access, args.TaskID, claim.Token) }
	turnStore := TaskTurnStore{Store: w.Store, Scope: modelAccess, ClaimToken: claim.Token, CanRun: canRun, Impact: slices.ContainsFunc(agent.ToolClasses, impactClass), ParentSeen: parentSeen, DecisionSeen: decisionSeen, WorkerModel: workerModel, ReviewSameModel: reviewSame}
	if claim.Status == domain.Verifying && coreCriteria(*plan) {
		var checker *TaskSandboxManager
		if canRun {
			checker = &TaskSandboxManager{Boxes: w.Sandboxes, Repo: snapshot.Repo, Classes: []runtime.Class{runtime.ClassShell}, Live: live}
		}
		workDir := runtime.ScratchDir
		if snapshot.Repo != "" {
			workDir = runtime.RepoDir
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(app.WorkerTimeout)
		}
		checksCtx, cancel := context.WithDeadline(ctx, deadline.Add(-checksReserve))
		turnStore.CoreChecks, turnStore.CoreReplaced = runCoreChecks(checksCtx, checker, args.TaskID, workDir, *plan)
		cancel()
	}
	// SettleTx applies the task budget after the stage effect is committed.
	run := &agentloop.RunState{
		RunID: args.RunID, ObjectID: args.TaskID, ObjectType: "task", UserID: args.UserID, AgentID: agent.ID,
		Access: modelAccess, Budgeted: meta.PlanKind == gatewayapi.PlanMetered, BudgetMicroUSD: math.MaxInt64, SpentMicroUSD: snapshot.Spent,
		Paused: snapshot.Paused, Exposure: agentloop.ExposureState{Tainted: claim.Tainted, PrivateRead: claim.PrivateRead},
		Catalog: agentloop.NewToolCatalog(tools, nil), Seq: claim.MsgSeq,
	}
	reserveModel := reserveBeforeCall{model: model.Bind(), store: w.Store, access: access, taskID: args.TaskID, token: claim.Token, meta: meta, live: liveText}
	executor := agentloop.DefaultExecutor{Direct: handlers}
	if boxClasses := sandboxClasses(tools); len(boxClasses) > 0 {
		executor.Sandbox = &TaskSandboxManager{
			Boxes: w.Sandboxes, Repo: snapshot.Repo, Classes: boxClasses,
			Live: live,
		}
	}
	engine := agentloop.Engine{
		Model: reserveModel, Executor: executor, TurnStore: turnStore,
		WritePolicy:   taskStageWritePolicy{},
		ContextWindow: meta.ContextWindow, MaxToolCallsPerRound: 1,
		FallbackCostMicroUSD: taskFallbackCost(meta, system, history, tools),
	}
	if claim.Status == domain.Verifying && len(review.Judge) == 0 && len(review.Resolve) == 0 {
		// No model work is due: core checks and carried passes settle the
		// turn with no model call, no reserve, cost 0.
		_, err = turnStore.CommitSettledRunnerTurn(ctx, agentloop.TurnCommit{
			RunID: args.RunID, ObjectID: args.TaskID, UserID: args.UserID, SeqStart: claim.MsgSeq + 1, Status: agentloop.TurnDone,
			Exposure: agentloop.ExposureState{Tainted: claim.Tainted, PrivateRead: claim.PrivateRead},
		})
	} else {
		_, err = engine.RunTurn(ctx, run, history, system)
	}
	if err == nil {
		return nil
	}
	if paidCost > 0 {
		w.settleOrphan(ctx, access, args.TaskID, claim.Token, paidCost)
	}
	if errors.Is(err, app.ErrFenced) {
		return river.JobSnooze(app.SnoozeBase)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		w.release(ctx, access, args.TaskID, claim.Token)
		return river.JobSnooze(app.SnoozeBase)
	}
	if errors.Is(err, app.ErrAccess) {
		return w.handleLostAccess(ctx, args, claim.Token, func() error {
			w.release(ctx, access, args.TaskID, claim.Token)
			return river.JobSnooze(app.SnoozeBase)
		})
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return w.snoozeOrFail(ctx, access, args, claim.Token, false)
	}
	if errors.Is(err, app.ErrReserve) {
		w.release(ctx, access, args.TaskID, claim.Token)
		return nil
	}
	if errors.Is(err, agentloop.ErrContextExceeded) {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
	}
	if errors.Is(err, context.Canceled) {
		return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
	}
	var gatewayErr *taskgateway.GatewayError
	if errors.As(err, &gatewayErr) {
		switch gatewayErr.Class {
		case taskgateway.ClassLimitReached:
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err := w.Store.PauseLimitRunner(cleanup, access, args.TaskID, claim.Token)
			cancel()
			if err != nil {
				return river.JobSnooze(app.SnoozeBase)
			}
			return nil
		case "transient", "rate_limit", "overloaded", "timeout":
			return w.snoozeOrFail(ctx, access, args, claim.Token, false)
		case "caller", "model_access":
			return w.snoozeOrFail(ctx, access, args, claim.Token, true)
		default:
			return w.failAndRelease(ctx, access, args.TaskID, claim.Token, domain.CauseUnknown)
		}
	}
	if errors.Is(err, taskgateway.ErrCut) || errors.Is(err, taskgateway.ErrTransport) {
		return w.snoozeOrFail(ctx, access, args, claim.Token, false)
	}
	return w.snoozeOrFail(ctx, access, args, claim.Token, true)
}

type taskStageWritePolicy struct{}

func (taskStageWritePolicy) Decide(context.Context, string, string, agentloop.ToolOp, json.RawMessage) (agentloop.PolicyDecision, error) {
	return agentloop.PolicyDecision{Verdict: "allow"}, nil
}

type reserveBeforeCall struct {
	model  agentloop.ModelClient
	store  Store
	access app.Access
	taskID string
	token  string
	meta   gatewayapi.TaskModelMeta
	// live is closed when the call returns, before the turn commits.
	live *liveWriter
}

func (m reserveBeforeCall) Complete(ctx context.Context, req agentloop.PromptRequest) (agentloop.PromptResponse, error) {
	defer m.live.close()
	inputBytes := len(req.System)
	for _, tool := range req.Tools {
		inputBytes += len(tool.Name) + len(tool.Description) + len(tool.Schema)
	}
	for _, message := range req.Messages {
		inputBytes += len(message.Text)
		for _, call := range message.ToolCalls {
			inputBytes += len(call.Name) + len(call.Arguments)
		}
	}
	if reserve := gatewayapi.ReserveEstimate(m.meta.PlanKind, m.meta.EstimateRate, inputBytes, 4096); reserve > 0 {
		if err := m.store.Reserve(ctx, m.access, m.taskID, m.token, reserve); err != nil {
			return agentloop.PromptResponse{}, err
		}
	} else if err := m.store.CheckClaim(ctx, m.access, m.taskID, m.token); err != nil {
		return agentloop.PromptResponse{}, err
	}
	return m.model.Complete(ctx, req)
}

func (w TaskRunWorker) handleLostAccess(ctx context.Context, args app.RunJobArgs, token string, onIntact func() error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	outcome, err := w.Store.FailLostAccess(cleanup, args.UserID, args.TaskID, args.RunID, token)
	if err != nil {
		if errors.Is(err, app.ErrAccess) {
			return nil
		}
		return river.JobSnooze(app.SnoozeBase)
	}
	switch outcome {
	case LostFailed, LostObsolete:
		return nil
	case LostBusy:
		return river.JobSnooze(app.SnoozeBase)
	case LostIntact:
		if onIntact != nil {
			return onIntact()
		}
		return river.JobSnooze(app.SnoozeBase)
	default:
		return river.JobSnooze(app.SnoozeBase)
	}
}

func (w TaskRunWorker) snoozeOrFail(ctx context.Context, access app.Access, args app.RunJobArgs, token string, bounded bool) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	count, err := w.Store.RecordSnooze(cleanup, access, args.TaskID, args.RunID, token, bounded)
	if err != nil {
		return river.JobSnooze(app.SnoozeBase)
	}
	if bounded && count > app.MaxSnoozes {
		return nil
	}
	return river.JobSnooze(app.SnoozeDelay(count))
}

func (w TaskRunWorker) failAndRelease(ctx context.Context, access app.Access, taskID, token, cause string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := w.fail(cleanup, access, taskID, token, cause); err != nil {
		return river.JobSnooze(app.SnoozeBase)
	}
	return nil
}

func (w TaskRunWorker) fail(ctx context.Context, access app.Access, taskID, token, cause string) error {
	return w.Store.FailRunner(ctx, access, taskID, token, cause)
}

func (w TaskRunWorker) release(ctx context.Context, access app.Access, taskID, token string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = w.Store.Release(cleanup, access, taskID, token)
}

func (w TaskRunWorker) settleOrphan(ctx context.Context, access app.Access, taskID, token string, cost int64) {
	if cost <= 0 {
		return
	}
	base := context.WithoutCancel(ctx)
	cleanup, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	if err := w.Store.EnqueueOrphanSettle(cleanup, access, taskID, token, cost); err != nil {
		slog.Error("tasks: record orphan settle", "task_id", taskID, "error", err)
		fallback, fallbackCancel := context.WithTimeout(base, 5*time.Second)
		defer fallbackCancel()
		if err := w.Store.SettleOrphan(audit.WithRunner(fallback, audit.CredentialRun), access, taskID, token, cost); err != nil && !errors.Is(err, app.ErrAlready) {
			slog.Error("tasks: settle orphan runner spend", "task_id", taskID, "error", err)
		}
	}
}

func taskFallbackCost(meta gatewayapi.TaskModelMeta, system string, history []agentloop.Message, tools []agentloop.ToolDef) int64 {
	if meta.PlanKind != gatewayapi.PlanMetered {
		return 0
	}
	inputBytes := len(system)
	for _, tool := range tools {
		inputBytes += len(tool.Name) + len(tool.Description) + len(tool.Schema)
	}
	for _, message := range history {
		inputBytes += len(message.Text)
		for _, call := range message.ToolCalls {
			inputBytes += len(call.Name) + len(call.Arguments)
		}
	}
	return gatewayapi.ReserveEstimate(meta.PlanKind, meta.EstimateRate, inputBytes, 4096)
}

func (w TaskRunWorker) loadTask(ctx context.Context, access app.Access, args app.RunJobArgs, status domain.Status, teams []string) (taskRunSnapshot, error) {
	scope := agentloop.AccessScope{UserID: args.UserID, Allow: access.Allow, UserTeams: teams, ObjectID: args.TaskID}
	var out taskRunSnapshot
	err := w.Store.NarrowedTx(ctx, scope, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT COALESCE(agent_id::text,''), COALESCE(visibility_team_id::text,''), goal, flow, plan_approval, status, budget, spent, held, plan, result, tainted, paused, visibility, repo,
			EXISTS (SELECT 1 FROM tasks.approvals AS approval WHERE approval.task_id = task.id AND approval.reason = 'plan' AND approval.state = 'approved')
			FROM tasks.tasks AS task WHERE id=$1::uuid`, args.TaskID).Scan(
			&out.AgentID, &out.TeamID, &out.Goal, &out.Flow, &out.PlanApproval, &out.Status, &out.Budget, &out.Spent, &out.Held, &out.Plan, &out.Result, &out.Tainted, &out.Paused, &out.Visibility, &out.Repo, &out.PlanApproved)
		if err != nil {
			return err
		}
		if out.Status != string(status) {
			return app.ErrNotRunnable
		}
		return nil
	})
	return out, err
}

// reviewRead reads, on the runner pool, the checks and findings that scope
// this review and the newest model that served the worker.
func (w TaskRunWorker) reviewRead(ctx context.Context, access app.Access, taskID string, plan domain.TaskPlan, inputs map[int]string) (app.Review, string, error) {
	tx, err := w.Store.beginRunner(ctx, access)
	if err != nil {
		return app.Review{}, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	checks, err := loadChecks(ctx, tx, taskID)
	if err != nil {
		return app.Review{}, "", err
	}
	findings, err := loadFindings(ctx, tx, taskID, false)
	if err != nil {
		return app.Review{}, "", err
	}
	var model string
	err = tx.QueryRow(ctx, `
		SELECT model FROM tasks.turns
		WHERE task_id = $1::uuid AND actor = 'worker' AND role = 'assistant' AND model <> ''
		ORDER BY created_at DESC, id DESC
		LIMIT 1`, taskID).Scan(&model)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return app.Review{}, "", fmt.Errorf("tasks: worker model: %w", err)
	}
	return app.ReviewScope(plan, checks, findings, inputs), model, nil
}

// verifierPrompt lists the goal, the Judge criteria, the open findings and
// the fenced result. It never carries the worker transcript.
func verifierPrompt(goal string, review app.Review, resultRaw string) string {
	var prompt strings.Builder
	prompt.WriteString(goal)
	for _, due := range review.Judge {
		_, _ = fmt.Fprintf(&prompt, "\nu%dc%d [%s] %s", due.Unit, due.Criterion, due.Kind, due.Text)
		if due.Target != "" {
			_, _ = fmt.Fprintf(&prompt, " (target: %s)", due.Target)
		}
	}
	if len(review.Resolve) > 0 {
		prompt.WriteString("\nOpen findings:")
		for _, finding := range review.Resolve {
			_, _ = fmt.Fprintf(&prompt, "\n#%d u%dc%d %s", finding.Seq, finding.Unit, finding.Criterion, findingFence(finding))
		}
	}
	prompt.WriteString("\nResult:\n")
	prompt.WriteString(trustfence.Wrap(trustfence.TagUntrust, "task-result", resultRaw))
	return prompt.String()
}

func planHasCriteria(plan domain.TaskPlan) bool {
	if len(plan.Units) == 0 {
		return false
	}
	for _, unit := range plan.Units {
		if len(unit.Criteria) == 0 {
			return false
		}
	}
	return true
}

// impactClass is a tool class that reaches the task sandbox.
func impactClass(class string) bool { return class == "shell" || class == "file" }

func uuidNotEmpty(value string) bool {
	_, err := uuid.Parse(value)
	return err == nil && len(value) == 36
}
