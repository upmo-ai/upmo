package gateway

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/anthropic"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/fake"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/openai"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/openrouter"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/vertex"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/metrics"
	"github.com/upmo-ai/upmo/internal/platform/notices"
)

// Schema is the Postgres schema this process owns.
const Schema = "gateway"

// Ledger source constants are exposed through the gateway facade for callers
// in other contexts; validation and persistence use the domain values.
const (
	SourceChat           = domain.SourceChat
	SourceTask           = domain.SourceTask
	SourceAutomation     = domain.SourceAutomation
	SourceKnowledge      = domain.SourceKnowledge
	SourceMemory         = domain.SourceMemory
	SourceSystem         = domain.SourceSystem
	DefaultContextWindow = domain.DefaultContextWindow
)

// PlanMetered is the gateway plan kind billed per token.
const PlanMetered = domain.PlanMetered

// ReserveEstimate estimates the maximum cost reserved before a model call.
func ReserveEstimate(plan string, estimateRate int64, inputBytes, maxOutputTokens int) int64 {
	return domain.ReserveEstimate(plan, estimateRate, inputBytes, maxOutputTokens)
}

// ProviderCaller is the provider settings caller passed to composition ports.
type ProviderCaller = app.Caller

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations returns this process's migration files.
func Migrations() fs.FS {
	files, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic("gateway: embed migrations: " + err.Error())
	}
	return files
}

// adapter is everything every adapter key can do. An adapter may also embed
// (app.Embedder); one that cannot, such as anthropic, simply lacks the method.
type adapter interface {
	app.Decider
	app.Chatter
	app.StreamChatter
	app.Prober
}

// adapters is the one table of adapters the gateway knows. Dispatch and the
// provider settings both read it, so a key that can be saved is a key that
// can be called.
func adapters() map[string]adapter {
	return map[string]adapter{
		domain.AdapterFake:      fake.Adapter{YesNo: true, Reply: "ok"},
		domain.AdapterOpenAI:    openai.Adapter{},
		domain.AdapterAnthropic: anthropic.Adapter{},
		domain.AdapterVertex:    vertex.NewAdapter(),
	}
}

// MountOption configures Mount.
type MountOption func(*mountConfig)

type mountConfig struct {
	metrics          *metrics.Registry
	timeZone         func(context.Context) (string, error)
	settingsManagers func(context.Context) ([]string, error)
	fakeHoldScript   bool
}

// WithFakeHoldScript lets the fake adapter's fake-hold model ask for
// approval. Only an e2e gateway turns it on.
func WithFakeHoldScript(on bool) MountOption {
	return func(c *mountConfig) {
		c.fakeHoldScript = on
	}
}

// mountAdapters is the table Mount dispatches to. Only it carries the fake
// hold script; the provider settings and probes read adapters() as is.
func mountAdapters(cfg mountConfig) map[string]adapter {
	table := adapters()
	f := table[domain.AdapterFake].(fake.Adapter)
	f.HoldScript = cfg.fakeHoldScript
	table[domain.AdapterFake] = f
	return table
}

// WithMetrics attaches a Prometheus registry to the gateway dispatch handler.
func WithMetrics(reg *metrics.Registry) MountOption {
	return func(c *mountConfig) {
		c.metrics = reg
	}
}

// WithTimeZone attaches the workspace time zone lookup used for spend limit periods.
func WithTimeZone(fn func(context.Context) (string, error)) MountOption {
	return func(c *mountConfig) {
		c.timeZone = fn
	}
}

// WithSettingsManagers attaches the settings-manager user id lookup used for
// best-effort one-time unpriced-model estimate notices.
func WithSettingsManagers(fn func(context.Context) ([]string, error)) MountOption {
	return func(c *mountConfig) {
		c.settingsManagers = fn
	}
}

// Mount registers the JSON debug routes. cmd/gateway wraps them with HMAC.
func Mount(mux *http.ServeMux, pool *pgxpool.Pool, secrets app.KeyReader, log *slog.Logger, opts ...MountOption) {
	var cfg mountConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	store := postgres.Store{Pool: pool}
	var estimateNotice app.EstimateNotifier
	if cfg.settingsManagers != nil {
		estimateNotice = postgres.EstimateNotifier{
			Pool:             pool,
			SettingsManagers: cfg.settingsManagers,
			Notify: func(ctx context.Context, tx pgx.Tx, userID, title string) error {
				uid, err := uuid.Parse(userID)
				if err != nil {
					return err
				}
				_, err = notices.InsertForManagerTx(ctx, tx, uid, notices.KindFailed, title)
				return err
			},
		}
	}
	decide := map[string]app.Decider{}
	chat := map[string]app.Chatter{}
	stream := map[string]app.StreamChatter{}
	embed := map[string]app.Embedder{}
	for name, a := range mountAdapters(cfg) {
		decide[name], chat[name], stream[name] = a, a, a
		// An adapter without embeddings stays out of the embed table, so an
		// embed route that reaches it finds no embed adapter and moves on.
		if e, ok := a.(app.Embedder); ok {
			embed[name] = e
		}
	}
	httpapi.Handler{
		Dispatch: app.Dispatch{
			Routes:         store,
			Pins:           store,
			Workspace:      store,
			Accounts:       store,
			Secrets:        secrets,
			Prices:         store,
			Ledger:         store,
			Limits:         store,
			TimeZone:       cfg.timeZone,
			Bundles:        store,
			Teams:          store,
			Decide:         decide,
			Chat:           chat,
			Stream:         stream,
			Embed:          embed,
			Gates:          app.NewGates(),
			Status:         app.NewStatusRecorder(store.RecordStatus),
			EstimateNotice: estimateNotice,
			Metrics:        cfg.metrics,
			Log:            log,
			Caps: func(model string) ([]string, bool) {
				have, ok, err := store.Capabilities(context.Background(), model)
				if err != nil || !ok {
					return nil, false
				}
				return have, true
			},
			VendorCaps: func(vendor, model string) ([]string, bool) {
				have, ok, err := store.CapabilitiesForVendor(context.Background(), vendor, model)
				if err != nil || !ok {
					return nil, false
				}
				return have, true
			},
		},
		Names: func(r *http.Request) ([]string, error) {
			return store.Names(r.Context())
		},
		Log: log,
	}.Mount(mux)
}

func defaultProbes() map[string]app.Prober {
	table := adapters()
	probes := make(map[string]app.Prober, len(table))
	for name, a := range table {
		probes[name] = a
	}
	return probes
}

// NewProviders is the use case behind the provider settings. It seals the
// keys a person adds with keys: brain passes a WorkerSealer, which also
// tests saved keys through the worker, and a sealer that is not Ready
// leaves it unable to save one. Nobody may share an
// account until the caller sets Allow.
func NewProviders(pool *pgxpool.Pool, keys app.CredentialSealer, log *slog.Logger) app.Providers {
	if keys == nil {
		keys = Keyring{}
	}
	table := adapters()
	accounts := postgres.Providers{Pool: pool}
	catalog := postgres.Store{Pool: pool}
	// A WorkerSealer also tests saved keys through the worker.
	saved, _ := keys.(app.SavedTester)
	return app.Providers{
		Accounts: accounts,
		Catalog:  catalog,
		SealTest: accounts.SealTest,
		Keys:     keys,
		Saved:    saved,
		Known: func(name string) bool {
			_, ok := table[name]
			return ok
		},
		Probes:  defaultProbes(),
		Limiter: app.NewTestLimiter(10, time.Minute),
		Log:     log,
	}
}

// NewOpenRouter is the OpenRouter sign-in behind the provider routes: the key
// exchange on its guarded client, and publicURL as the browser origin
// OpenRouter returns the browser to.
func NewOpenRouter(publicURL string) *app.OpenRouter {
	return &app.OpenRouter{PublicURL: publicURL, Exchange: openrouter.NewKeys().Exchange}
}

// SharedChatRoute reports whether a chat route of that name is installed or
// shared with everyone, inside tx, a transaction of another context.
func SharedChatRoute(ctx context.Context, tx pgx.Tx, name string) (bool, error) {
	return postgres.SharedChatRoute(ctx, tx, name)
}

// NewRouteBook reads routing rows for settings screens. It never resolves secrets.
func NewRouteBook(pool *pgxpool.Pool) app.RouteBook {
	return postgres.Store{Pool: pool}
}

// NewRoutes is the use case behind creating, editing, sharing, and deleting
// gateway routes. Nobody may share a route until the caller sets Allow.
func NewRoutes(pool *pgxpool.Pool, log *slog.Logger) app.RouteService {
	return app.RouteService{
		Store: postgres.Routes{Pool: pool},
		Log:   log,
	}
}

// NewUsageLimits is the use case behind reading and managing monthly spend
// limits.
func NewUsageLimits(pool *pgxpool.Pool, log *slog.Logger) app.UsageLimits {
	return app.UsageLimits{
		Store: postgres.UsageLimits{Pool: pool},
		Log:   log,
	}
}

// NewUsage is the use case behind the usage reports. Nobody may read the
// workspace's usage until the caller sets Allow.
func NewUsage(pool *pgxpool.Pool) app.UsageService {
	return app.UsageService{Store: postgres.Usage{Pool: pool}}
}

// EmbedSizeHeader carries the refused vector size on a test RPC.
const EmbedSizeHeader = httpapi.EmbedSizeHeader

// NewEmbeddingSettings is the use case behind the embedding-model setting.
func NewEmbeddingSettings(pool *pgxpool.Pool) app.EmbeddingSettings {
	return app.EmbeddingSettings{
		Store: postgres.EmbeddingSettings{Pool: pool, CanEmbed: EmbedAdapter},
	}
}

// RoutesHandler serves the routing rows to a signed-in settings manager.
type RoutesHandler = httpapi.RoutesHandler

// ProvidersHandler serves a signed-in person's provider accounts.
type ProvidersHandler = httpapi.ProvidersHandler

// UsageLimitsHandler serves monthly spend limits to a signed-in person.
type UsageLimitsHandler = httpapi.UsageLimitsHandler

// UsageHandler serves the usage reports to a signed-in person.
type UsageHandler = httpapi.UsageHandler

// EmbeddingSettingsHandler serves the embedding-model settings routes.
type EmbeddingSettingsHandler = httpapi.EmbeddingSettingsHandler

// A model request and the input it is built from.
type (
	Input                 = domain.Input
	Message               = domain.Message
	Part                  = domain.Part
	UnsupportedInputError = domain.UnsupportedInputError
	Request               = domain.Request
	Role                  = domain.Role
	Breakpoint            = domain.Breakpoint
	Principal             = domain.Principal
	Tool                  = domain.Tool
	ToolCall              = domain.ToolCall
	ToolChoice            = domain.ToolChoice
	ChatResult            = domain.ChatResult
	Usage                 = domain.Usage
	ListedHop             = app.ListedHop
	ListedRoute           = app.ListedRoute
	RouteBook             = app.RouteBook
	RouteService          = app.RouteService
	UsageLimits           = app.UsageLimits
	EmbeddingSettings     = app.EmbeddingSettings
	UsageService          = app.UsageService
	UsageLimitsView       = app.UsageLimitsView
	UsageLimitRow         = app.UsageLimitRow
	OwnUsageLimits        = app.OwnUsageLimits
	SetUsageLimit         = app.SetUsageLimit
	UpdatedUsageLimit     = app.UpdatedUsageLimit
	Providers             = app.Providers
	Provider              = domain.Provider
	ModelKind             = domain.ModelKind
	ModelOverride         = domain.ModelOverride
	MergedModel           = domain.MergedModel
)

// UsableAgent reports whether an agent can be offered to a person now.
func UsableAgent(enabled bool, route, modelProvider, modelID string, routes []ListedRoute, accounts []Provider, defaultRoute string) bool {
	return app.UsableAgent(enabled, route, modelProvider, modelID, routes, accounts, defaultRoute)
}

// UsableModel reports whether a model of an account can carry a chat call
// now. It does not check whether the person may use the account.
func UsableModel(p Provider, model string) bool { return domain.UsableModel(p, model) }

// MarkUsable sets Usable on each route from the accounts the person can use.
func MarkUsable(routes []ListedRoute, accounts []Provider) { app.MarkUsable(routes, accounts) }

// StreamAdapter reports whether dispatch has a stream adapter for the
// adapter key, so a chat reply through it would be attempted.
func StreamAdapter(name string) bool {
	_, ok := adapters()[name]
	return ok
}

// EmbedAdapter reports whether dispatch would attempt an embed call through
// the adapter key at baseURL: the adapter embeds, and an OpenAI-compatible
// base URL has an embed path.
func EmbedAdapter(name, baseURL string) bool {
	a, ok := adapters()[name]
	if !ok {
		return false
	}
	if _, ok := a.(app.Embedder); !ok {
		return false
	}
	return name != domain.AdapterOpenAI || domain.CompatPaths(baseURL).EmbedPath != ""
}

// FirstImplicitChat is the first link a person's chat reply would try when
// the default chat route does not exist: the implicit chat route over the
// accounts given, which must be ones they may use, skipping a disabled
// account and one with no stream adapter. ok is false when there is none.
func FirstImplicitChat(name string, accounts []Provider) (accountID, model string, ok bool) {
	for _, link := range domain.ImplicitChatRoute(name, accounts).Links {
		if !link.Account.Disabled && StreamAdapter(link.Account.Adapter) {
			return link.Account.ID, link.Model, true
		}
	}
	return "", "", false
}

// Message roles, input modalities, model kinds, and cache breakpoints.
const (
	RoleUser           = domain.RoleUser
	InputText          = domain.InputText
	InputImage         = domain.InputImage
	InputAudio         = domain.InputAudio
	InputFile          = domain.InputFile
	KindChat           = domain.KindChat
	KindEmbedding      = domain.KindEmbedding
	KindImage          = domain.KindImage
	KindRerank         = domain.KindRerank
	BreakSystem        = domain.BreakSystem
	StatusConnected    = domain.StatusConnected
	StatusNotConnected = domain.StatusNotConnected
)

// Build returns the provider-neutral request for in.
func Build(in Input) (Request, error) { return domain.Build(in) }

// CheckDispatchKeys refuses a database whose schema predates the dispatch
// key read: the gateway login must execute gateway.credential_for_dispatch
// and must read no column of gateway.credentials. A stale dev database
// would otherwise fail every key read as a credential fault.
func CheckDispatchKeys(ctx context.Context, pool *pgxpool.Pool) error {
	stale := fmt.Errorf("gateway: the database schema is older than this gateway; rebuild the database")
	if pool == nil {
		return stale
	}
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT has_function_privilege('gateway.credential_for_dispatch(uuid, text, text, text, text, text, uuid, uuid)', 'EXECUTE')
		   AND NOT has_any_column_privilege('gateway.credentials', 'SELECT')`).Scan(&ok)
	if err != nil || !ok {
		return stale
	}
	return nil
}

// SchemaVersions returns each schema's applied migration head through the
// gateway.schema_versions definer, for a serving role that may not read the
// goose tables. It is the map migrate.SchemaVersions returns.
func SchemaVersions(ctx context.Context, pool *pgxpool.Pool) (map[string]int64, error) {
	rows, err := pool.Query(ctx, `SELECT schema_name, version FROM gateway.schema_versions()`)
	if err != nil {
		return nil, fmt.Errorf("gateway: schema versions: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var schema string
		var version int64
		if err := rows.Scan(&schema, &version); err != nil {
			return nil, fmt.Errorf("gateway: schema versions: %w", err)
		}
		out[schema] = version
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gateway: schema versions: %w", err)
	}
	return out, nil
}
