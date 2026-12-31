// Package tasks is the tasks context. It embeds this context's SQL.
// A task moves through one pure step, and one writer appends the event.
// A signed-in person opens and moves a task over HTTP.
package tasks

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/tasks/adapters/http"
	"github.com/upmo-ai/upmo/internal/tasks/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Schema is the Postgres schema this context owns.
const Schema = "tasks"

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations returns this context's migration files. A runner applies them
// and nothing from any other context.
func Migrations() fs.FS {
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic("tasks: embed migrations: " + err.Error())
	}
	return files
}

// Handler opens and moves tasks for a signed-in person. Access is who asks,
// and Store keeps tasks in the tasks schema.
type (
	Handler        = httpapi.Handler
	Access         = app.Access
	Store          = postgres.Store
	Book           = app.Book
	AutoOpener     = app.AutoOpener
	AutoOpenInput  = app.AutoOpenInput
	AutoOpenResult = app.AutoOpenResult
	AutoGate       = app.AutoGate
	Lister         = app.Lister
	TemplateBook   = app.TemplateBook
	Automations    = app.Automations
	AutomationBook = app.AutomationBook
	Sandboxes      = app.Sandboxes
	Opening        = app.Opening
	Task           = app.Task
	TaskSummary    = app.TaskSummary
	Template       = domain.Template
	NewAutomation  = domain.NewAutomation
	PlanApproval   = domain.PlanApproval
	Input          = domain.Input
	EditorSigner   = app.EditorSigner
	EditorTokens   = app.EditorTokens
	RunJobArgs     = app.RunJobArgs
	SweepJobArgs   = app.SweepJobArgs
	FireSweepArgs  = postgres.FireSweepArgs
	SchedulerArgs  = postgres.SchedulerArgs
	Scheduler      = postgres.Scheduler
	SettleJobArgs  = app.SettleJobArgs
	TaskRunner     = app.TaskRunner
	WakeBook       = app.WakeBook
	EndBook        = app.EndBook
)

const (
	RunQueue           = app.RunQueue
	DefaultTaskWorkers = app.DefaultTaskWorkers
	MaxSnoozes         = app.MaxSnoozes
)

// RunAgentLookup finds an agent using the task owner's access.
type RunAgentLookup = postgres.TaskRunAgentLookup

// SavedChoice is a task owner's saved chat default: a route id, or an
// account and a model.
type SavedChoice = domain.SavedChoice

// SavedDefaultReader reads the saved chat default of the task owner, and
// only theirs. nil with no error means none is saved.
type SavedDefaultReader func(ctx context.Context, ownerID string) (*SavedChoice, error)

// OpenRunWorker creates a task runner backed by the signed gateway client.
// boxes runs a Working turn's sandbox tools; nil or not ready offers none.
func OpenRunWorker(baseURL, serviceKey string, development bool, caFile string, store Store, agentLookup RunAgentLookup, defaultRoute string, savedDefault SavedDefaultReader, boxes *runtime.TaskSandboxes) (TaskRunner, error) {
	client, err := gateway.Open(baseURL, serviceKey, development, caFile)
	if err != nil {
		return nil, err
	}
	if savedDefault == nil {
		return nil, errors.New("tasks: saved default reader required")
	}
	return &postgres.TaskRunWorker{
		Store: store, Gateway: client, Agents: agentLookup, DefaultRoute: defaultRoute, SavedDefault: savedDefault, Sandboxes: boxes,
	}, nil
}

var AddRunWorker = app.AddRunWorker

// EnqueueSweepTx enqueues one task_sweep job for a user inside the caller's transaction.
var EnqueueSweepTx = postgres.EnqueueSweepTx

// AddSweepWorker registers the owner run sweep worker on workers.
func AddSweepWorker(workers *river.Workers, store Store) {
	postgres.AddSweepWorker(workers, store)
}

// AddFireSweep registers the owner automation-fire retention worker.
func AddFireSweep(workers *river.Workers, owner *pgxpool.Pool) {
	postgres.AddFireSweep(workers, owner)
}

// AddScheduler registers the durable automation scheduler worker.
func AddScheduler(workers *river.Workers, scheduler Scheduler) {
	postgres.AddScheduler(workers, scheduler)
}

// SchedulerPeriodic schedules the automation scheduler every minute.
func SchedulerPeriodic() *river.PeriodicJob {
	return postgres.SchedulerPeriodic()
}

// TimeZone validates an IANA zone name for a task automation.
func TimeZone(zone string) (string, error) { return domain.TimeZone(zone) }

// Trigger validates an automation trigger and schedule.
func Trigger(kind, spec, zone string) (string, error) { return domain.Trigger(kind, spec, zone) }

// FireSweepPeriodic schedules automation-fire retention daily.
func FireSweepPeriodic() *river.PeriodicJob { return postgres.FireSweepPeriodic() }

// AddSettleWorker registers the durable orphan settlement worker on workers.
func AddSettleWorker(workers *river.Workers, store Store) {
	postgres.AddSettleWorker(workers, store)
}

// ReconcileJobArgs is the River payload for the gateway ledger reconcile.
type ReconcileJobArgs = app.ReconcileJobArgs

// AddReconcileWorker registers the gateway ledger reconcile worker on workers.
func AddReconcileWorker(workers *river.Workers, store Store) {
	postgres.AddReconcileWorker(workers, store)
}

// ReconcilePeriodic schedules the gateway ledger reconcile every ten minutes.
var ReconcilePeriodic = app.ReconcilePeriodic

// Open is the task transition input kind that opens a new task.
const Open = domain.Open

// Planning is the status an auto-run task opens in.
const Planning = domain.Planning

// ErrAccess is a missing person or an empty allow list.
var ErrAccess = app.ErrAccess

// GoalRunes is the longest task goal; DefaultBudget is the budget of an
// open that names none, in micro-USD.
const (
	GoalRunes     = domain.GoalRunes
	DefaultBudget = domain.DefaultBudget
)

var (
	ErrInput               = domain.ErrInput
	ErrRunnerUnavailable   = app.ErrRunnerUnavailable
	ErrAgentUnusable       = app.ErrAgentUnusable
	ErrIdempotencyConflict = app.ErrIdempotencyConflict
)

// AutoOpenDigest, ReplayAutoOpen and OpenAutoChecked are the auto open steps
// that HTTP and chat share.
var (
	AutoOpenDigest  = app.AutoOpenDigest
	ReplayAutoOpen  = app.ReplayAutoOpen
	OpenAutoChecked = app.OpenAutoChecked
)

// OpenTask opens a task in Preparing (delegating to app.OpenTask -> app.ApplyTransition).
// Passing boxes == nil opens a task that does not provision a sandbox at open time.
func OpenTask(ctx context.Context, book Book, boxes Sandboxes, access Access, open Opening) (Task, error) {
	return app.OpenTask(ctx, book, boxes, access, open)
}

// ApplyTransition validates the caller and applies one task transition.
func ApplyTransition(ctx context.Context, book Book, access Access, taskID string, input Input) (Task, error) {
	return app.ApplyTransition(ctx, book, access, taskID, input)
}

func WakeTask(ctx context.Context, book WakeBook, access Access, taskID string) (app.TaskView, error) {
	return app.WakeTask(ctx, book, access, taskID)
}

// EndTask validates the caller, ends a runner-owned task and releases its sandbox.
func EndTask(ctx context.Context, book EndBook, boxes Sandboxes, access Access, taskID string) (app.TaskView, error) {
	return app.EndTask(ctx, book, boxes, access, taskID)
}

// ListTasks validates the caller and returns visible tasks newest update first.
func ListTasks(ctx context.Context, book Lister, access Access) ([]TaskSummary, error) {
	return app.ListTasks(ctx, book, access)
}

// SaveTemplate validates the caller and template and stores it under row security.
func SaveTemplate(ctx context.Context, book TemplateBook, access Access, id string, in Template) (string, error) {
	return app.SaveTemplate(ctx, book, access, id, in)
}

// SaveAutomation validates the caller, name, trigger and zone and records a switched-off automation.
func SaveAutomation(ctx context.Context, book Automations, access Access, in NewAutomation) (string, error) {
	return app.SaveAutomation(ctx, book, access, in)
}

// The task share port and what it carries. Another context's data sits behind
// ShareGrants, so cmd wires an adapter to it.
type (
	ShareGrants = app.ShareGrants
	ShareMember = app.ShareMember
	ShareGrant  = domain.ShareGrant
)

// The proposal scout and what it reads.
type (
	ScoutDeps    = app.ScoutDeps
	Proposer     = app.Proposer
	MemoryFact   = app.MemoryFact
	KnowledgeHit = app.KnowledgeHit
)

// ErrRetry asks River to run a scout job again.
var ErrRetry = app.ErrRetry

// The task event streams of one process.
type (
	StreamHub    = app.StreamHub
	StreamConfig = app.StreamConfig
	Stream       = app.Stream
	StreamSpec   = app.StreamSpec
)

// NewStreamHub returns the stream hub of this process. It reads through pool
// and listens for new events on one connection of its own made from conn,
// which is the same database the pool uses. A zero cfg takes the defaults.
// The caller starts it with Start and stops it with Close.
func NewStreamHub(pool *pgxpool.Pool, conn *pgx.ConnConfig, log *slog.Logger, cfg StreamConfig) *StreamHub {
	return app.NewStreamHub(postgres.Store{Pool: pool}, postgres.Listener{Config: conn, Log: log}, log, cfg)
}

// NewStore returns the tasks Store on pool. runner logs in as upmo_runner and
// writes the runner columns upmo_app may not. A nil enqueuer enqueues no jobs.
func NewStore(pool, runner *pgxpool.Pool, enqueuer jobs.Enqueuer) Store {
	return postgres.Store{Pool: pool, Runner: runner, Enqueuer: enqueuer}
}

// NewEditorTokens builds the editor token signer from the editor keys.
func NewEditorTokens(current, previous string) (EditorTokens, error) {
	return app.NewEditorTokens(current, previous)
}

// AddScoutWorker registers the proposal scout worker on workers.
func AddScoutWorker(workers *river.Workers, deps ScoutDeps) { app.AddScoutWorker(workers, deps) }

// AutomationExists reports whether id names an existing automation.
func AutomationExists(ctx context.Context, pool *pgxpool.Pool, id string) (bool, error) {
	return postgres.AutomationExists(ctx, pool, id)
}
