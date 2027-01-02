package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/metrics"
)

// Attempt is one provider call after secrets are resolved. It does not
// include the secret in logs; adapters receive it as an argument.
type Attempt struct {
	Adapter string
	BaseURL string
	Model   string
	Secret  string
	// PlanKind decides which network addresses the adapter may dial: only a
	// local account may reach a private or loopback address.
	PlanKind string
}

// Decider is the decide adapter for one account.adapter value.
type Decider interface {
	Decide(ctx context.Context, attempt Attempt, req domain.DecideRequest) (domain.DecideResult, domain.Usage, domain.FailureClass, error)
}

// Chatter is the chat adapter for one account.adapter value.
type Chatter interface {
	Chat(ctx context.Context, attempt Attempt, req domain.Request) (domain.ChatResult, domain.FailureClass, error)
}

// StreamChatter is the streaming chat adapter for one account.adapter value,
// beside Chatter. emit receives each text delta in order; when it returns an
// error the caller is gone and the adapter stops reading.
type StreamChatter interface {
	ChatStream(ctx context.Context, attempt Attempt, req domain.Request, emit func(text string) error) (domain.Usage, domain.FailureClass, error)
}

// ToolCallDelta is one streamed tool-call fragment emitted during a chat stream.
type ToolCallDelta struct {
	Index          int    `json:"index"`
	ID             string `json:"id,omitempty"`
	Name           string `json:"name,omitempty"`
	ArgumentsDelta string `json:"arguments_delta,omitempty"`
}

// StreamEvents carries callbacks for streaming text and tool-call deltas.
type StreamEvents struct {
	Text     func(text string) error
	ToolCall func(delta ToolCallDelta) error
}

// ToolStreamChatter is an optional extension of StreamChatter for adapters
// that stream tool-call deltas and final tool calls alongside text.
type ToolStreamChatter interface {
	StreamChatter
	ChatStreamTools(ctx context.Context, attempt Attempt, req domain.Request, events StreamEvents) (domain.ChatResult, domain.FailureClass, error)
}

// Embedder is the embed adapter for one account.adapter value.
type Embedder interface {
	Embed(ctx context.Context, attempt Attempt, inputs []string) ([][]float32, domain.Usage, domain.FailureClass, error)
}

// Prices looks up a catalog row for a vendor and model, falling back to the
// model-only row. Missing is not an error.
type Prices interface {
	Price(ctx context.Context, vendor, model string) (domain.Price, bool, error)
}

// CallPricing is the full per-call pricing inputs for an account and model:
// optional override, optional provider-list pricing, optional exact vendor
// models.dev catalog row, optional cross-provider (”) row, vendor highest
// rate, whether zero reported cost is allowed, and the account's seen context
// length for the model (0 when unknown).
type CallPricing struct {
	Override          *domain.PriceOverride
	ProviderList      *domain.Price
	Catalog           domain.Price
	CatalogFound      bool
	CrossProvider     *domain.Price
	EstimateRate      int64
	EstimateRateKnown bool
	ZeroCostAllowed   bool
	SeenContextWindow int
}

// CallPricer is an optional extension of Prices that loads override, provider
// list, and catalog pricing together.
type CallPricer interface {
	LookupCallPricing(ctx context.Context, accountID, vendor, model string) (CallPricing, error)
}

// EstimateNotifier sends a one-time notice per (account, model) to settings
// managers when a metered call falls back to the default estimate rate (5c).
type EstimateNotifier interface {
	NotifyEstimatedModel(ctx context.Context, account domain.Account, model string) error
}

// InputSupport is an optional extension of Prices that checks which input
// modalities (image, audio, file) a model accepts and suggests a usable chat
// model on the same account that accepts a missing modality.
type InputSupport interface {
	ModelInputs(ctx context.Context, accountID, vendor, model string) (inputs []string, ok bool, err error)
	SuggestModelForInput(ctx context.Context, accountID, vendor, needInput string) (model string, ok bool, err error)
}

// ProviderPrices supplies the highest catalog rate for a picker vendor.
// It is optional so dispatch remains usable with lightweight price readers.
type ProviderPrices interface {
	HighestRate(ctx context.Context, vendor string) (int64, bool, error)
}

type ProviderEstimateRates interface {
	EstimateRate(ctx context.Context, vendor string) (int64, bool, error)
}

// Ledger stores one row per attempt.
type Ledger interface {
	Record(ctx context.Context, row domain.Entry) error
}

// Reservation is a temporary spend hold taken before a metered attempt.
type Reservation struct {
	ID               string
	At               time.Time
	PeriodStart      time.Time
	Amount           int64
	ReserveRate      int64
	ReserveRateKnown bool
	UserID           string
	Source           string
	AutomationID     string
}

// ReserveRequest describes a metered attempt before it calls a provider.
type ReserveRequest struct {
	UserID       string
	Source       string
	AutomationID string
	Estimate     int64
	PeriodStart  time.Time
}

// Limits reserves spend estimates before metered attempts, settles them in
// the same transaction as the ledger row, and releases unsettled holds.
type Limits interface {
	Reserve(ctx context.Context, req ReserveRequest) (Reservation, error)
	Settle(ctx context.Context, res Reservation, row domain.Entry) error
	Release(ctx context.Context, res Reservation) error
}

// Bundles loads a named tool surface.
type Bundles interface {
	Bundle(ctx context.Context, name string) (domain.Bundle, error)
}

// Routes loads one named route from the gateway schema.
type Routes interface {
	ByName(ctx context.Context, name string) (domain.Route, error)
}

// UserRoutes is an optional extension of Routes that resolves a named route
// according to the caller's principal (system worker vs user, optionally
// narrowed to a single team).
type UserRoutes interface {
	ByNameFor(ctx context.Context, name string, who domain.Principal) (domain.Route, error)
}

// IDRoutes is an optional extension of Routes that loads a route by id for
// the caller, as UserRoutes does by name. A saved chat route needs it.
type IDRoutes interface {
	ByIDFor(ctx context.Context, id string, who domain.Principal) (domain.Route, error)
}

// Teams lists the teams a person is on, by id. The accounts shared with those
// teams are among the ones the person may use.
type Teams interface {
	TeamsOf(ctx context.Context, user string) ([]string, error)
}

// PinAccounts looks up the provider account a pin names. ok is false when
// there is no such account or it does not list the model.
type PinAccounts interface {
	// PinAccount loads the account with the teams it is shared with, so the
	// caller can judge whether the person, who is on teams, may use it.
	PinAccount(ctx context.Context, user string, teams []string, id, model string) (account domain.Account, ok bool, err error)
	// PinProvider resolves a provider name and a model for one person, who
	// is on teams: their own account of that provider that lists the model,
	// else one shared with a team of theirs, else a workspace one. ok is
	// false when there is none.
	PinProvider(ctx context.Context, user string, teams []string, provider, model string) (account domain.Account, ok bool, err error)
}

// ChatAccounts lists the provider accounts a person, who is on teams, may
// chat with when the default chat route does not exist, best reach first.
type ChatAccounts interface {
	ChatAccounts(ctx context.Context, user string, teams []string) ([]domain.Provider, error)
}

// Secrets resolves a credential_ref. Implementations must not log the value.
type Secrets interface {
	Get(ref string) (string, error)
}

// KeyMode says which access rule a dispatch key read checks: the person's
// own reach, a caller-named BYO ref, a house account, or the workspace's
// embedding account.
type KeyMode string

const (
	KeyPerson    KeyMode = "person"
	KeyBYO       KeyMode = "byo"
	KeyHouse     KeyMode = "house"
	KeyWorkspace KeyMode = "workspace"
	KeyReindex   KeyMode = "reindex"
)

// WorkspaceEmbedding reads the workspace's embedding account and model as
// one link. It is domain.ErrNoEmbeddingModel when none is set, and
// domain.ErrEmbeddingAccount when the account may no longer be used.
type WorkspaceEmbedding interface {
	EmbeddingLink(ctx context.Context) (domain.Link, error)
}

// ReindexEmbedding reads the running reindex target as one link.
type ReindexEmbedding interface {
	ReindexLink(ctx context.Context) (domain.Link, error)
}

// TestEmbedding reads one candidate account and model for a fixed test call.
type TestEmbedding interface {
	TestEmbeddingLink(ctx context.Context, accountID, model string) (domain.Link, error)
}

// KeyRequest is one key read before one completion request. Link carries
// the account id, ref, adapter, base URL and plan kind the attempt will use.
// Person and TeamID are set in person mode only.
type KeyRequest struct {
	Mode   KeyMode
	Link   domain.Link
	Person string
	TeamID string
}

// Key is the secret for one completion request, the team that authorized
// it ("" for none) and the account's visibility in the same read.
type Key struct {
	Secret     string
	ViaTeam    string
	Visibility string
}

// billed is link as the key read saw it: the attempt reserves and books by
// the visibility that authorized it, not the one the turn started with.
// An empty Visibility keeps the link's.
func (k Key) billed(link domain.Link) domain.Link {
	if k.Visibility != "" {
		link.Account.Visibility = k.Visibility
	}
	return link
}

// KeyReader re-checks access and returns the key for one completion
// request. A refusal is ErrKeyRefused; anything else that yields no key is
// a credential failure. Implementations must not log the value.
type KeyReader interface {
	Read(ctx context.Context, req KeyRequest) (Key, error)
}

// ErrKeyRefused is a key read refused because the caller may no longer use
// the account, or the account no longer holds the ref or endpoint.
var ErrKeyRefused = errors.New("gateway: provider account access refused")

// ErrStaleToken is a provider call refused for a cached token; dispatch
// retries it once with a fresh read.
var ErrStaleToken = errors.New("gateway: cached provider token rejected")

// Caps reports the capabilities one model offers. ok is false when the model
// is absent from the catalog.
type Caps func(model string) (have []string, ok bool)

// VendorCaps reports the capabilities one model offers for a specific vendor.
// ok is false when the model is absent from the catalog.
type VendorCaps func(vendor, model string) (have []string, ok bool)

// Dispatch walks a route's links using the failover table.
type Dispatch struct {
	Routes Routes
	Pins   PinAccounts
	// Workspace serves an embed call that names no route. Nil is a workspace
	// with no embedding model.
	Workspace WorkspaceEmbedding
	// Accounts builds a person's chat route when the default one does not
	// exist. Nil keeps the missing route an ErrNoRoute.
	Accounts ChatAccounts
	Secrets  KeyReader
	Prices   Prices
	Ledger   Ledger
	Limits   Limits
	// TimeZone returns the workspace IANA time zone for monthly spend periods.
	// Nil defaults to UTC.
	TimeZone func(ctx context.Context) (string, error)
	// Now returns the current time for limit periods and ledger timestamps.
	// Nil defaults to time.Now.
	Now     func() time.Time
	Bundles Bundles
	// Teams says which teams a person is on, for the accounts shared with
	// them. Nil means nobody is on a team.
	Teams      Teams
	Decide     map[string]Decider
	Chat       map[string]Chatter
	Stream     map[string]StreamChatter
	Embed      map[string]Embedder
	Gates      *Gates
	Caps       Caps
	VendorCaps VendorCaps
	// Status hears the outcome of every attempt, by credential ref. It must
	// not block. Nil hears nothing.
	Status Statuses
	// EstimateNotice sends a one-time notice per (account, model) when a
	// metered call falls back to the last-resort default estimate rate.
	EstimateNotice EstimateNotifier
	// Metrics records gateway calls, latency, tokens, cost, and cache hits.
	Metrics *metrics.Registry
	// Log records internal dispatch failures such as failed hold releases.
	Log *slog.Logger
}

func (d Dispatch) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d Dispatch) periodStart(ctx context.Context, at time.Time) (time.Time, error) {
	return resolvePeriodStart(ctx, d.TimeZone, at)
}

func resolvePeriodStart(ctx context.Context, timeZone func(context.Context) (string, error), at time.Time) (time.Time, error) {
	tz := "UTC"
	if timeZone != nil {
		var err error
		tz, err = timeZone(ctx)
		if err != nil {
			return time.Time{}, err
		}
		if tz == "" {
			tz = "UTC"
		}
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, fmt.Errorf("gateway: invalid workspace time zone %q: %w", tz, err)
	}
	return domain.PeriodStart(at, loc), nil
}

func (d Dispatch) vendorHighestRate(ctx context.Context, vendor string) (rate int64, known bool, err error) {
	if prices, ok := d.Prices.(ProviderPrices); ok {
		r, hasRate, err := prices.HighestRate(ctx, vendor)
		if err != nil {
			return 0, false, err
		}
		if hasRate && r > 0 {
			return r, true, nil
		}
	}
	return domain.ReserveHoldMicroUSDPerMTok, false, nil
}

func (d Dispatch) vendorEstimateRate(ctx context.Context, vendor string) (rate int64, known bool, err error) {
	if prices, ok := d.Prices.(ProviderEstimateRates); ok {
		return prices.EstimateRate(ctx, vendor)
	}
	return d.vendorHighestRate(ctx, vendor)
}

const (
	priceLookupTimeout = 5 * time.Second
	settleTimeout      = 5 * time.Second
	noticeTimeout      = 5 * time.Second
)

func (d Dispatch) reserve(ctx context.Context, link domain.Link, who domain.Principal, inputBytes, maxOutputTokens int) (Reservation, error) {
	if d.Limits == nil || !domain.AccountChargedToLimit(link.Account) {
		return Reservation{}, nil
	}
	at := d.now()
	periodStart, err := d.periodStart(ctx, at)
	if err != nil {
		return Reservation{}, err
	}
	rate, known, err := d.vendorHighestRate(ctx, domain.PricingVendor(link.Account))
	if err != nil {
		return Reservation{}, err
	}
	estimate := domain.ReserveEstimate(link.Account.PlanKind, rate, inputBytes, maxOutputTokens)
	res, err := d.Limits.Reserve(ctx, ReserveRequest{
		UserID:       who.User,
		Source:       who.Source,
		AutomationID: who.AutomationID,
		Estimate:     estimate,
		PeriodStart:  periodStart,
	})
	if err != nil {
		return Reservation{}, err
	}
	res.At = at
	res.ReserveRate = rate
	res.ReserveRateKnown = known
	return res, nil
}

func (d Dispatch) releaseHold(ctx context.Context, res Reservation) {
	if res.Amount <= 0 || d.Limits == nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := d.Limits.Release(rctx, res); err != nil {
		d.Metrics.IncGatewayHoldReleaseFailure()
		logger := d.Log
		if logger == nil {
			logger = slog.Default()
		}
		logger.ErrorContext(rctx, "gateway release hold failed",
			"reservation_id", res.ID,
			"amount_micro_usd", res.Amount,
			"err", err,
		)
	}
}

func (d Dispatch) withReservation(ctx context.Context, link domain.Link, who domain.Principal, inputBytes, maxOutputTokens int, fn func(res Reservation) (settled bool, err error)) error {
	res, err := d.reserve(ctx, link, who, inputBytes, maxOutputTokens)
	if err != nil {
		return err
	}
	settled := false
	defer func() {
		if !settled {
			d.releaseHold(ctx, res)
		}
	}()
	settled, err = fn(res)
	return err
}

func (d Dispatch) recordAttempt(ctx context.Context, route string, link domain.Link, ownerTeam string, who domain.Principal, class domain.FailureClass, usage domain.Usage, inputBytes, outputBytes int, started time.Time, reached, producedOutput bool, res Reservation, observe bool) (*float64, pricedCost, error) {
	baseCtx := context.WithoutCancel(ctx)
	var latencyMS *int
	if reached {
		ms := int(time.Since(started).Milliseconds())
		latencyMS = &ms
	}
	cost, priced, err := d.writeCost(baseCtx, route, link, ownerTeam, who, class, usage, inputBytes, outputBytes, latencyMS, reached, producedOutput, res)
	if err != nil {
		return nil, pricedCost{}, err
	}
	if observe {
		d.seen(link.Account.CredentialRef, class, started)
	}
	d.recordMetrics(link, class, usage, priced.micro, started)
	return cost, priced, nil
}

func (d Dispatch) recordMetrics(link domain.Link, class domain.FailureClass, usage domain.Usage, costMicroUSD *int64, started time.Time) {
	if d.Metrics == nil {
		return
	}
	provider := link.Account.Provider
	if provider == "" {
		provider = link.Account.Adapter
	}
	if provider == "" {
		provider = "unknown"
	}
	outcome := string(class)
	if class == domain.ClassOK {
		outcome = "ok"
	}
	d.Metrics.ObserveGatewayCall(provider, link.Model, outcome, time.Since(started))
	d.Metrics.AddGatewayTokens(provider, link.Model, "input", usage.Input)
	d.Metrics.AddGatewayTokens(provider, link.Model, "output", usage.Output)
	d.Metrics.AddGatewayTokens(provider, link.Model, "cache_read", usage.CacheRead)
	d.Metrics.AddGatewayTokens(provider, link.Model, "cache_write", usage.CacheWrite)
	d.Metrics.AddGatewayTokens(provider, link.Model, "reasoning", usage.Reasoning)
	if costMicroUSD != nil && *costMicroUSD > 0 {
		d.Metrics.AddGatewayCostMicroUSD(provider, link.Model, float64(*costMicroUSD))
	}
	if usage.Arrived {
		if usage.CacheRead > 0 {
			d.Metrics.IncGatewayCacheHit(provider, link.Model)
		} else if usage.Input > 0 {
			d.Metrics.IncGatewayCacheMiss(provider, link.Model)
		}
	}
}

// writeCost prices one attempt, records its ledger row and returns the cost
// it priced, with its source and the model's context window, so a caller can
// report the same numbers the row holds. The row keeps ownerTeam, the team that authorized
// the request when its key was read.
func (d Dispatch) writeCost(baseCtx context.Context, route string, link domain.Link, ownerTeam string, who domain.Principal, class domain.FailureClass, usage domain.Usage, inputBytes, outputBytes int, latencyMS *int, reached, producedOutput bool, res Reservation) (*float64, pricedCost, error) {
	knownZero := class != domain.ClassOK && !usage.Arrived && !producedOutput
	pctx, pcancel := context.WithTimeout(baseCtx, priceLookupTimeout)
	priced, err := d.priceCost(pctx, link, usage, inputBytes, outputBytes, knownZero, res)
	pcancel()
	if err != nil {
		return nil, pricedCost{}, err
	}
	cost := domain.USDFromMicro(priced.micro)
	at := res.At
	if at.IsZero() {
		at = d.now()
	}
	charged := !knownZero && domain.AccountChargedToLimit(link.Account)
	entry := domain.Entry{
		At:               at,
		Route:            route,
		LinkPosition:     link.Position,
		AccountID:        link.Account.ID,
		Model:            link.Model,
		PlanKind:         link.Account.PlanKind,
		Class:            class,
		Principal:        who,
		Usage:            usage,
		CostMicroUSD:     priced.micro,
		ListCostMicroUSD: priced.listMicro,
		Estimated:        priced.estimated,
		LatencyMS:        latencyMS,
		ChargedToLimit:   charged,
		PriceSource:      priced.priceSource,
		PriceVersion:     priced.version,
		OwnerTeamID:      ownerTeam,
	}
	if res.Amount > 0 && d.Limits != nil {
		settleOnce := func() error {
			sctx, scancel := context.WithTimeout(baseCtx, settleTimeout)
			defer scancel()
			return d.Limits.Settle(sctx, res, entry)
		}
		err = settleOnce()
		if err != nil && reached {
			err = settleOnce()
		}
		if err != nil {
			d.Metrics.IncGatewaySettleFailure()
			logger := d.Log
			if logger == nil {
				logger = slog.Default()
			}
			var costLog any
			if priced.micro != nil {
				costLog = *priced.micro
			}
			logger.ErrorContext(baseCtx, "gateway settle failed",
				"reservation_id", res.ID,
				"account_id", link.Account.ID,
				"model", link.Model,
				"user_id", who.User,
				"source", who.Source,
				"automation_id", who.AutomationID,
				"cost_micro_usd", costLog,
				"estimated", priced.estimated,
				"price_source", priced.priceSource,
				"service_tier", usage.ServiceTier,
				"input_tokens", usage.Input,
				"output_tokens", usage.Output,
				"cache_read", usage.CacheRead,
				"cache_write", usage.CacheWrite,
				"cache_write_1h", usage.CacheWrite1h,
				"reasoning", usage.Reasoning,
				"err", err,
			)
			return cost, priced, err
		}
	} else if d.Ledger != nil {
		sctx, scancel := context.WithTimeout(baseCtx, settleTimeout)
		err = d.Ledger.Record(sctx, entry)
		scancel()
		if err != nil {
			return cost, priced, err
		}
	}
	if priced.notifyUnknownPrice && d.EstimateNotice != nil {
		nctx, ncancel := context.WithTimeout(baseCtx, noticeTimeout)
		if nerr := d.EstimateNotice.NotifyEstimatedModel(nctx, link.Account, link.Model); nerr != nil {
			logger := d.Log
			if logger == nil {
				logger = slog.Default()
			}
			logger.WarnContext(nctx, "gateway estimate notice failed",
				"account_id", link.Account.ID,
				"model", link.Model,
				"err", nerr,
			)
		}
		ncancel()
	}
	return cost, priced, nil
}

type pricedCost struct {
	micro              *int64
	listMicro          *int64
	estimated          bool
	priceSource        string
	version            string
	ctxWindow          int
	notifyUnknownPrice bool
}

func hasMissingRate(p domain.Price) bool {
	return p.InputMicroUSDPerMTok == nil ||
		p.OutputMicroUSDPerMTok == nil ||
		p.CacheReadMicroUSDPerMTok == nil ||
		p.CacheWriteMicroUSDPerMTok == nil
}

// priceCost prices one attempt exactly as its ledger row does: the cost in
// micro-USD, whether it is estimated, the price source, the catalog version it
// came from, and the model's context window.
func (d Dispatch) priceCost(ctx context.Context, link domain.Link, usage domain.Usage, inputBytes, outputBytes int, knownZero bool, reservation Reservation) (pricedCost, error) {
	vendor := domain.PricingVendor(link.Account)
	var cp CallPricing
	lookupFailed := false
	applySavedReserveRate := func() {
		if reservation.ReserveRateKnown && reservation.ReserveRate > 0 {
			cp.EstimateRate = reservation.ReserveRate
			cp.EstimateRateKnown = true
		}
	}
	logLookupErr := func(err error) {
		logger := d.Log
		if logger == nil {
			logger = slog.Default()
		}
		logger.WarnContext(ctx, "gateway price lookup failed",
			"account_id", link.Account.ID,
			"vendor", vendor,
			"model", link.Model,
			"err", err,
		)
	}
	if pricer, ok := d.Prices.(CallPricer); ok {
		var err error
		cp, err = pricer.LookupCallPricing(ctx, link.Account.ID, vendor, link.Model)
		if err != nil {
			logLookupErr(err)
			cp = CallPricing{}
			lookupFailed = true
		} else if !cp.EstimateRateKnown && cp.EstimateRate <= 0 {
			rate, known, herr := d.vendorEstimateRate(ctx, vendor)
			if herr != nil {
				logLookupErr(herr)
				applySavedReserveRate()
			} else if known {
				cp.EstimateRate, cp.EstimateRateKnown = rate, true
			}
		}
	} else {
		if d.Prices != nil {
			if vendor != "" {
				p, ok, err := d.Prices.Price(ctx, vendor, link.Model)
				if err != nil {
					logLookupErr(err)
					cp = CallPricing{}
					lookupFailed = true
				} else {
					cp.Catalog, cp.CatalogFound = p, ok
					if !ok || hasMissingRate(p) {
						if cross, cok, cerr := d.Prices.Price(ctx, "", link.Model); cerr == nil && cok {
							cp.CrossProvider = &cross
						}
					}
				}
			} else {
				cross, cok, err := d.Prices.Price(ctx, "", link.Model)
				if err != nil {
					logLookupErr(err)
					cp = CallPricing{}
					lookupFailed = true
				} else if cok {
					cp.CrossProvider = &cross
				}
			}
		}
		if !lookupFailed {
			cp.ZeroCostAllowed = domain.ZeroCostAllowed(link.Model, nil)
			rate, known, herr := d.vendorEstimateRate(ctx, vendor)
			if herr != nil {
				logLookupErr(herr)
				applySavedReserveRate()
			} else if known {
				cp.EstimateRate, cp.EstimateRateKnown = rate, true
			}
		}
	}
	if lookupFailed {
		cp.ZeroCostAllowed = domain.ZeroCostAllowed(link.Model, nil)
		applySavedReserveRate()
		if !cp.EstimateRateKnown {
			hctx, hcancel := context.WithTimeout(context.WithoutCancel(ctx), priceLookupTimeout)
			rate, known, herr := d.vendorEstimateRate(hctx, vendor)
			hcancel()
			if herr == nil && known {
				cp.EstimateRate, cp.EstimateRateKnown = rate, true
			}
		}
	}
	// Same order as MergeModel: seen context length, catalog, cross-provider, default.
	ctxWindow := domain.DefaultContextWindow
	if cp.SeenContextWindow > 0 {
		ctxWindow = cp.SeenContextWindow
	} else if cp.Catalog.ContextWindow > 0 {
		ctxWindow = cp.Catalog.ContextWindow
	} else if cp.CrossProvider != nil && cp.CrossProvider.ContextWindow > 0 {
		ctxWindow = cp.CrossProvider.ContextWindow
	}
	var estimateRate int64
	if cp.EstimateRateKnown {
		estimateRate = cp.EstimateRate
	}
	in := domain.CallPriceInput{
		PlanKind:          link.Account.PlanKind,
		Model:             link.Model,
		Usage:             usage,
		Override:          cp.Override,
		ProviderList:      cp.ProviderList,
		Catalog:           cp.Catalog,
		CatalogFound:      cp.CatalogFound,
		CrossProvider:     cp.CrossProvider,
		ZeroCostAllowed:   cp.ZeroCostAllowed,
		EstimateRate:      estimateRate,
		EstimateRateKnown: cp.EstimateRateKnown,
		InputBytes:        inputBytes,
		OutputBytes:       outputBytes,
		KnownZero:         knownZero,
	}
	res := domain.ResolveCallCost(in)
	var listMicro *int64
	if link.Account.PlanKind != domain.PlanMetered {
		if cp.CatalogFound {
			listMicro = domain.ListCostMicroUSD(usage, cp.Catalog)
		} else if cp.CrossProvider != nil {
			listMicro = domain.ListCostMicroUSD(usage, *cp.CrossProvider)
		}
	}
	version := ""
	if cp.CatalogFound && (res.Source == "models_dev" || res.Source == "override") {
		version = cp.Catalog.Version
	}
	return pricedCost{
		micro:              res.CostMicroUSD,
		listMicro:          listMicro,
		estimated:          res.Estimated,
		priceSource:        res.Source,
		version:            version,
		ctxWindow:          ctxWindow,
		notifyUnknownPrice: res.Source == "unknown" && !lookupFailed && !domain.IsNonStandardServiceTier(usage.ServiceTier),
	}, nil
}

func (d Dispatch) routeByName(ctx context.Context, name string, who domain.Principal) (domain.Route, error) {
	if ur, ok := d.Routes.(UserRoutes); ok {
		return ur.ByNameFor(ctx, name, who)
	}
	return d.Routes.ByName(ctx, name)
}

func decideInputBytes(req domain.DecideRequest) int {
	n := len(req.Prompt)
	for _, option := range req.Options {
		n += len(option)
	}
	return n
}

func requestInputBytes(req domain.Request) int {
	n := len(req.System)
	for _, tool := range req.Tools {
		n += len(tool.Name) + len(tool.Description) + len(tool.Schema)
	}
	for _, message := range req.Messages {
		n += len(message.Text)
		for _, part := range message.Parts {
			n += len(part.Text)
			if part.Kind == domain.InputImage {
				n += domain.ImageHoldTokens * 4
			}
		}
		for _, tc := range message.ToolCalls {
			n += len(tc.Name) + len(tc.Arguments)
		}
	}
	return n
}

func embedInputBytes(inputs []string) int {
	n := 0
	for _, input := range inputs {
		n += len(input)
	}
	return n
}

func (d Dispatch) DecideCall(ctx context.Context, routeName, credentialRef string, who domain.Principal, req domain.DecideRequest) (domain.DecideResult, error) {
	if err := req.Check(); err != nil {
		return domain.DecideResult{}, err
	}
	inputBytes := decideInputBytes(req)
	route, err := d.routeByName(ctx, routeName, who)
	if err != nil {
		return domain.DecideResult{}, err
	}
	if route.Capability != domain.CapDecide || route.Decision != req.Kind {
		return domain.DecideResult{}, fmt.Errorf("gateway: route %q is %s %s", routeName, route.Capability, route.Decision)
	}
	links, err := route.LinksFor(credentialRef)
	if err != nil {
		return domain.DecideResult{}, err
	}
	var last error
	for _, link := range links {
		decider := d.Decide[link.Account.Adapter]
		if decider == nil {
			last = fmt.Errorf("gateway: no decide adapter %q", link.Account.Adapter)
			continue
		}
		if skip, err := d.skip(link); skip {
			last = err
			continue
		}
		attempt := Attempt{Adapter: link.Account.Adapter, BaseURL: link.Account.BaseURL, Model: link.Model, PlanKind: link.Account.PlanKind}
		retries := link.RetryBudget
		staleRetried := false
		for {
			// The key is read, and access re-checked, before every request.
			started := time.Now()
			key, kerr := d.Secrets.Read(ctx, keyRequest(link, credentialRef, who, false))
			if errors.Is(kerr, ErrKeyRefused) {
				if werr := d.refused(ctx, routeName, link, who, inputBytes); werr != nil {
					return domain.DecideResult{}, werr
				}
				last = kerr
				break
			}
			if kerr != nil {
				if _, _, werr := d.recordAttempt(ctx, routeName, link, link.ViaTeam, who, domain.ClassCredential, domain.Usage{}, inputBytes, 0, started, false, false, Reservation{}, true); werr != nil {
					return domain.DecideResult{}, werr
				}
				if domain.NextAction(domain.ClassCredential, 0) == domain.ActionNext {
					last = kerr
					break
				}
				return domain.DecideResult{}, kerr
			}
			attempt.Secret = key.Secret
			billed := key.billed(link)
			var (
				stale  bool
				result domain.DecideResult
				usage  domain.Usage
				class  domain.FailureClass
				cost   *float64
				priced pricedCost
				err    error
			)
			if werr := d.withReservation(ctx, billed, who, inputBytes, 0, func(res Reservation) (bool, error) {
				started := time.Now()
				result, usage, class, err = decider.Decide(ctx, attempt, req)
				stale = staleToken(class, err)
				var rerr error
				cost, priced, rerr = d.recordAttempt(ctx, routeName, billed, key.ViaTeam, who, class, usage, inputBytes, 0, started, true, usage.Output > 0, res, !stale)
				return rerr == nil, rerr
			}); werr != nil {
				return domain.DecideResult{}, werr
			}
			if class == domain.ClassOK && err == nil {
				result.Model = link.Model
				result.Usage = usage
				result.CostUSD = cost
				result.CostMicroUSD = priced.micro
				result.ContextWindow = priced.ctxWindow
				return result, nil
			}
			last = err
			if last == nil {
				last = fmt.Errorf("gateway: %s", class)
			}
			if stale && !staleRetried {
				// A cached token was rejected: read again and resend once,
				// as its own request, outside the retry budget.
				staleRetried = true
				continue
			}
			switch domain.NextAction(class, retries) {
			case domain.ActionRetry:
				retries--
				continue
			case domain.ActionNext:
			default:
				return domain.DecideResult{}, last
			}
			break
		}
	}
	if last == nil {
		last = fmt.Errorf("gateway: route %q exhausted", routeName)
	}
	return domain.DecideResult{}, last
}

func (d Dispatch) applyBundle(ctx context.Context, in domain.Input) (domain.Input, error) {
	if in.Bundle == "" {
		return in, nil
	}
	if d.Bundles == nil {
		return in, fmt.Errorf("gateway: no bundle %q", in.Bundle)
	}
	b, err := d.Bundles.Bundle(ctx, in.Bundle)
	if err != nil {
		return in, err
	}
	allow, err := domain.ResolveAllow(b.Tools, in.AllowTools, true)
	if err != nil {
		return in, err
	}
	in.AllowTools = allow
	in.Mask = true
	return in, nil
}

func (d Dispatch) ChatCall(ctx context.Context, routeName, credentialRef string, who domain.Principal, in domain.Input) (domain.ChatResult, error) {
	in, err := d.applyBundle(ctx, in)
	if err != nil {
		return domain.ChatResult{}, err
	}
	built, err := domain.Build(in)
	if err != nil {
		return domain.ChatResult{}, err
	}
	if len(built.Messages) == 0 {
		return domain.ChatResult{}, fmt.Errorf("gateway: chat prompt is empty")
	}
	inputBytes := requestInputBytes(built)
	route, err := d.routeByName(ctx, routeName, who)
	if err != nil {
		return domain.ChatResult{}, err
	}
	if route.Capability != domain.CapChat {
		return domain.ChatResult{}, fmt.Errorf("gateway: route %q is %s", routeName, route.Capability)
	}
	var links []domain.Link
	if credentialRef == "" && who.User != "" {
		teams, err := d.teamsOf(ctx, credentialRef, who)
		if err != nil {
			return domain.ChatResult{}, err
		}
		links, err = route.LinksForUser(who.User, teams)
		if err != nil {
			return domain.ChatResult{}, err
		}
	} else {
		links, err = route.LinksFor(credentialRef)
		if err != nil {
			return domain.ChatResult{}, err
		}
	}
	if links, err = d.filterSupportedInputs(ctx, links, built.RequiredInputs()); err != nil {
		return domain.ChatResult{}, err
	}
	var last error
	for _, link := range links {
		chatter := d.Chat[link.Account.Adapter]
		if chatter == nil {
			last = fmt.Errorf("gateway: no chat adapter %q", link.Account.Adapter)
			continue
		}
		if skip, err := d.skip(link); skip {
			last = err
			continue
		}
		attempt := Attempt{Adapter: link.Account.Adapter, BaseURL: link.Account.BaseURL, Model: link.Model, PlanKind: link.Account.PlanKind}
		retries := link.RetryBudget
		staleRetried := false
		for {
			// The key is read, and access re-checked, before every request.
			started := time.Now()
			key, kerr := d.Secrets.Read(ctx, keyRequest(link, credentialRef, who, true))
			if errors.Is(kerr, ErrKeyRefused) {
				if werr := d.refused(ctx, routeName, link, who, inputBytes); werr != nil {
					return domain.ChatResult{}, werr
				}
				last = kerr
				break
			}
			if kerr != nil {
				if _, _, werr := d.recordAttempt(ctx, routeName, link, link.ViaTeam, who, domain.ClassCredential, domain.Usage{}, inputBytes, 0, started, false, false, Reservation{}, true); werr != nil {
					return domain.ChatResult{}, werr
				}
				last = kerr
				break
			}
			attempt.Secret = key.Secret
			billed := key.billed(link)
			var (
				stale  bool
				res    domain.ChatResult
				class  domain.FailureClass
				cost   *float64
				priced pricedCost
				err    error
			)
			if werr := d.withReservation(ctx, billed, who, inputBytes, built.MaxOutputTokens, func(reservation Reservation) (bool, error) {
				started := time.Now()
				res, class, err = chatter.Chat(ctx, attempt, built)
				stale = staleToken(class, err)
				var rerr error
				cost, priced, rerr = d.recordAttempt(ctx, routeName, billed, key.ViaTeam, who, class, res.Usage, inputBytes, 0, started, true, res.Usage.Output > 0, reservation, !stale)
				return rerr == nil, rerr
			}); werr != nil {
				return domain.ChatResult{}, werr
			}
			if class == domain.ClassOK && err == nil {
				res.Model = link.Model
				res.CostUSD = cost
				res.CostMicroUSD = priced.micro
				res.ContextWindow = priced.ctxWindow
				res.PriceSource = priced.priceSource
				res.Estimated = priced.estimated
				return res, nil
			}
			last = err
			if last == nil {
				last = fmt.Errorf("gateway: %s", class)
			}
			if stale && !staleRetried {
				// A cached token was rejected: read again and resend once,
				// as its own request, outside the retry budget.
				staleRetried = true
				continue
			}
			switch domain.NextAction(class, retries) {
			case domain.ActionRetry:
				retries--
				continue
			case domain.ActionNext:
			default:
				return domain.ChatResult{}, last
			}
			break
		}
	}
	if last == nil {
		last = fmt.Errorf("gateway: route %q exhausted", routeName)
	}
	return domain.ChatResult{}, last
}

// StreamNotice names the link that failed before its first text and the link
// the walk tries next, which is empty when the walk is over.
type StreamNotice struct {
	FailedModel string
	Class       domain.FailureClass
	NextModel   string
}

// StreamDone is the successful end of a streamed reply. PriceSource and
// Estimated are the ledger row's price source and estimate flag.
type StreamDone struct {
	Model         string
	Usage         domain.Usage
	CostUSD       *float64
	CostMicroUSD  *int64
	ContextWindow int
	PriceSource   string
	Estimated     bool
	ToolCalls     []domain.ToolCall
	StopReason    string
}

// StreamFail is the failed end of a streamed reply. Model is the model that
// was writing when the call failed.
type StreamFail struct {
	Model string
	Class domain.FailureClass
	Err   error
}

// StreamSink hears one streamed chat call: text deltas in order, a notice
// each time a link fails before its first text and the walk moves on, and
// exactly one Done or Fail. Delta and Notice return an error when the
// caller is gone; the walk then stops at once.
type StreamSink interface {
	Delta(text string) error
	Notice(notice StreamNotice) error
	Done(done StreamDone)
	Fail(fail StreamFail)
}

// ToolStreamSink is an optional extension of StreamSink that receives
// streaming tool-call deltas.
type ToolStreamSink interface {
	StreamSink
	ToolCallDelta(delta ToolCallDelta) error
}

// ChatStreamCall walks a chat route streaming the reply to sink. Failover
// and retries happen only while no text has been emitted; once text has
// arrived a failure ends the call with no further link. A credential that
// cannot be resolved fails its link like any pre-text fault. One ledger row
// is written per attempt, as in ChatCall.
func (d Dispatch) ChatStreamCall(ctx context.Context, routeName, credentialRef string, who domain.Principal, in domain.Input, maxOutputTokens int, sink StreamSink) error {
	return d.ChatStreamPinned(ctx, routeName, credentialRef, who, in, domain.Pin{}, maxOutputTokens, sink)
}

// ChatStreamPinned is ChatStreamCall with an optional pin. A pin is tried
// before the route's chain, on the credential of the account it names, and
// the chain follows as the fallback with the pinned account and model taken
// out of it. A pin names an account, or a provider that is resolved to the
// person's own account of it that lists the model, else one shared with a
// team of theirs, else a workspace one. A pin to an account the person may
// not use is refused before any frame.
// A pin that cannot be used (no such account, or no stream adapter for it)
// is skipped, and the sink hears a notice that names the pinned model before
// the chain starts. The zero pin leaves the call as ChatStreamCall made it.
func (d Dispatch) ChatStreamPinned(ctx context.Context, routeName, credentialRef string, who domain.Principal, in domain.Input, pin domain.Pin, maxOutputTokens int, sink StreamSink) error {
	return d.chatStream(ctx, routeName, credentialRef, who, in, pin, maxOutputTokens, sink, false)
}

// ChatStreamDefault is ChatStreamPinned on the install's default chat route.
// When that route does not exist, a person's chat or task call with no
// credential ref is served from the accounts they may use, as if the route listed every chat
// model of theirs, their teams' and the workspace's.
func (d Dispatch) ChatStreamDefault(ctx context.Context, routeName, credentialRef string, who domain.Principal, in domain.Input, pin domain.Pin, maxOutputTokens int, sink StreamSink) error {
	return d.chatStream(ctx, routeName, credentialRef, who, in, pin, maxOutputTokens, sink, true)
}

// ErrStoredPins is a stored chat model on a dispatch with no pin account
// store: the call fails closed rather than reading the model as stale.
var ErrStoredPins = errors.New("gateway: stored chat model requires a pin account store")

// ErrStoredAccounts is a stored chat choice that needs the person's implicit
// chat route on a dispatch with no chat account store.
var ErrStoredAccounts = errors.New("gateway: stored chat fallback requires a chat account store")

// ChatStreamStored is ChatStreamDefault for a person's saved chat model. The
// pin goes first; when the person can no longer use it, or it is gone, it is
// skipped with a notice that names no model, and the call goes on as
// ChatStreamDefault. The fallback is the full order of the route, never only
// the person's own links. With noFallback the saved model runs alone: one it
// can no longer use ends the call as domain.ErrNoLink before any frame, and
// its failure ends the call, with no route after it.
func (d Dispatch) ChatStreamStored(ctx context.Context, routeName string, who domain.Principal, in domain.Input, pin domain.Pin, maxOutputTokens int, noFallback bool, sink StreamSink) error {
	if pin.IsZero() || pin.Provider != "" {
		return domain.Invalid("Use a valid stored chat choice.")
	}
	if d.Pins == nil {
		return ErrStoredPins
	}
	return d.chatStreamWith(ctx, routeName, "", who, in, pin, maxOutputTokens, sink, streamMode{defaultRoute: true, stored: true, noFallback: noFallback})
}

// ErrStoredRoutes is a stored chat route on a dispatch whose route store
// cannot load a route by id.
var ErrStoredRoutes = errors.New("gateway: stored chat route requires a route store with ByIDFor")

// ChatStreamStoredRoute serves a reply on a person's saved chat route, found
// by its id whatever it is named now. A usable saved route runs its own hops
// and nothing else: when they all fail the reply fails. A saved route that is
// gone, that the person may no longer use, that is not a chat route or that
// has no hop they may use is stale: it is skipped with a notice that names no
// model, and the call goes on as ChatStreamDefault on routeName. With
// noFallback a stale saved route ends the call before any frame instead:
// domain.ErrNoRoute when it is gone, not theirs or not a chat route, and
// domain.ErrNoLink when no hop is left for them.
func (d Dispatch) ChatStreamStoredRoute(ctx context.Context, routeName, routeID string, who domain.Principal, in domain.Input, maxOutputTokens int, noFallback bool, sink StreamSink) error {
	ids, ok := d.Routes.(IDRoutes)
	if !ok {
		return ErrStoredRoutes
	}
	if _, err := domain.CleanRouteName(routeName); err != nil {
		return err
	}
	teams, err := d.teamsOf(ctx, "", who)
	if err != nil {
		return err
	}
	saved, err := ids.ByIDFor(ctx, routeID, who)
	noRoute, noLink := errors.Is(err, domain.ErrNoRoute), errors.Is(err, domain.ErrNoLink)
	if err != nil && !noRoute && !noLink {
		return err
	}
	if err == nil {
		noRoute = saved.Capability != domain.CapChat
		noLink = !noRoute && !d.hasStreamLink(saved, who, teams)
	}
	switch {
	case noFallback && noRoute:
		return domain.ErrNoRoute
	case noFallback && noLink:
		return domain.ErrNoLink
	}
	if noRoute || noLink {
		return d.chatStreamWith(ctx, routeName, "", who, in, domain.Pin{}, maxOutputTokens, sink, streamMode{defaultRoute: true, stored: true, stale: true})
	}
	return d.chatStreamWith(ctx, saved.Name, "", who, in, domain.Pin{}, maxOutputTokens, sink, streamMode{saved: &saved})
}

// hasStreamLink says whether the person, who is on teams, may use a hop of
// route that has a stream adapter.
func (d Dispatch) hasStreamLink(route domain.Route, who domain.Principal, teams []string) bool {
	links, err := route.LinksForUser(who.User, teams)
	if err != nil {
		return false
	}
	for _, link := range links {
		if d.Stream[link.Account.Adapter] != nil {
			return true
		}
	}
	return false
}

func (d Dispatch) chatStream(ctx context.Context, routeName, credentialRef string, who domain.Principal, in domain.Input, pin domain.Pin, maxOutputTokens int, sink StreamSink, defaultRoute bool) error {
	return d.chatStreamWith(ctx, routeName, credentialRef, who, in, pin, maxOutputTokens, sink, streamMode{defaultRoute: defaultRoute})
}

// streamMode says how a chat stream was asked for. defaultRoute says the
// route is the install's default. stored says the pin is the person's saved
// default: one they may not use, or that is gone, is skipped, not refused.
// stale says the person's saved route was skipped before the walk, so the
// walk starts with the notice. saved is the person's saved route, already
// loaded, which the walk runs alone. noFallback, with stored, says the saved
// model runs alone: no install route, no implicit one, nothing after it.
type streamMode struct {
	defaultRoute, stored, stale, noFallback bool
	saved                                   *domain.Route
}

// chatStreamWith walks the stream as mode says.
func (d Dispatch) chatStreamWith(ctx context.Context, routeName, credentialRef string, who domain.Principal, in domain.Input, pin domain.Pin, maxOutputTokens int, sink StreamSink, mode streamMode) error {
	defaultRoute, stored := mode.defaultRoute, mode.stored
	if err := pin.Check(); err != nil {
		return err
	}
	if defaultRoute {
		name, verr := domain.CleanRouteName(routeName)
		if verr != nil {
			return verr // a domain.Invalid, so 400
		}
		routeName = name
	}
	if !pin.IsZero() && (who.User == "" || credentialRef != "") {
		return domain.ErrPinCaller
	}
	// The teams the person is on say which shared accounts they may use.
	teams, err := d.teamsOf(ctx, credentialRef, who)
	if err != nil {
		return err
	}
	// Whose account the pin names is settled first, so another person's
	// account is refused whatever else is wrong with the call.
	account, found, reach, via, err := d.pinAccount(ctx, who, teams, pin)
	if mode.noFallback && errors.Is(err, domain.ErrPinAccount) {
		return domain.ErrNoLink
	}
	if stored && errors.Is(err, domain.ErrPinAccount) {
		// A saved model the person may no longer use is stale: skip it.
		account, found, reach, via, err = domain.Account{}, false, domain.ReachNone, "", nil
	}
	if err != nil {
		return err
	}
	in, err = d.applyBundle(ctx, in)
	if err != nil {
		return err
	}
	built, err := domain.Build(in)
	if err != nil {
		return err
	}
	if len(built.Messages) == 0 {
		return fmt.Errorf("gateway: chat prompt is empty")
	}
	if maxOutputTokens > 0 {
		built.MaxOutputTokens = maxOutputTokens
	}
	inputBytes := requestInputBytes(built)
	// ByName checks the route, and a route with no hops is a config error that
	// a pin does not bypass.
	var route domain.Route
	switch {
	case mode.saved != nil:
		route = *mode.saved
	case mode.noFallback:
		// The saved model alone, on an empty route of the install's name.
		route = domain.Route{Name: routeName, Capability: domain.CapChat}
		if d.pinLink(route, account, found, via, pin) == nil {
			return domain.ErrNoLink
		}
	default:
		route, err = d.routeByName(ctx, routeName, who)
	}
	// The HTTP layer lets a task here only under its run claim.
	implicit := defaultRoute && (who.Source == domain.SourceChat || who.Source == domain.SourceTask) && who.User != "" && credentialRef == "" && errors.Is(err, domain.ErrNoRoute)
	if implicit {
		if d.Accounts == nil {
			if stored {
				return ErrStoredAccounts
			}
			return err
		}
		accounts, aerr := d.Accounts.ChatAccounts(ctx, who.User, teams)
		if aerr != nil {
			return aerr
		}
		route, err = domain.ImplicitChatRoute(routeName, accounts), nil
	}
	// An install route with no hop left for the person is an empty fallback
	// for a saved choice: a usable saved model still runs alone.
	noLink := stored && errors.Is(err, domain.ErrNoLink)
	if noLink {
		route, err = domain.Route{Name: routeName, Capability: domain.CapChat}, nil
	}
	if err != nil {
		return err
	}
	if route.Capability != domain.CapChat {
		return fmt.Errorf("gateway: route %q is %s", routeName, route.Capability)
	}
	var links []domain.Link
	if credentialRef == "" && who.User != "" {
		// A streamed reply is paid by the person it is for when the route has
		// links they may use: their own, their teams', the workspace's.
		links, err = route.LinksForUser(who.User, teams)
	} else {
		links, err = route.LinksFor(credentialRef)
	}
	if (implicit || noLink) && len(links) == 0 && d.pinLink(route, account, found, via, pin) == nil {
		if stored {
			// The skipped saved choice is told before the reply ends no_model.
			if nerr := sink.Notice(StreamNotice{Class: domain.ClassModelAccess}); nerr != nil {
				return nerr
			}
		}
		return domain.WithRouteError(domain.ErrNoLink, "gateway: no usable chat model for this person")
	}
	var (
		last      error
		lastModel string
		lastClass domain.FailureClass
		pinFirst  bool
	)
	used := 0     // implicit links the walk has tried, the pin aside
	requests := 0 // completion requests of the turn, the pin's included
	// capped is the only check of the implicit turn's request cap.
	capped := func() bool { return implicit && requests >= domain.MaxTurnRequests }
	// nextAt names the model the walk will call next from the given index.
	nextAt := func(from int) string {
		if capped() {
			return ""
		}
		for j := from; j < len(links); j++ {
			if implicit && used >= domain.MaxImplicitLinks {
				return ""
			}
			if d.Stream[links[j].Account.Adapter] == nil {
				continue
			}
			if skip, _ := d.skip(links[j]); skip {
				continue
			}
			return links[j].Model
		}
		return ""
	}
	if !pin.IsZero() || mode.stale {
		pinned := d.pinLink(route, account, found, via, pin)
		if reach == domain.ReachOwn && !stored {
			// A pin to the person's own account is paid by them alone: the
			// fallback is their own links of the route, which may be none.
			links, err = route.OwnLinks(who.User), nil
		}
		if pinned != nil {
			// The pin does not need the route to have a link for the person.
			err = nil
			links = domain.Pinned(*pinned, links)
			pinFirst = true
		} else {
			if err != nil {
				if stored && errors.Is(err, domain.ErrNoLink) {
					// The install route has no usable hop: the skipped saved choice is told before no_model.
					if nerr := sink.Notice(StreamNotice{Class: domain.ClassModelAccess}); nerr != nil {
						return nerr
					}
				}
				return err
			}
			var ferr error
			if links, ferr = d.filterSupportedInputs(ctx, links, built.RequiredInputs()); ferr != nil {
				return ferr
			}
			next := nextAt(0)
			failed := pin.Model
			if stored {
				// A stale saved model may be another person's: name none.
				failed = ""
			}
			if nerr := sink.Notice(StreamNotice{FailedModel: failed, Class: domain.ClassModelAccess, NextModel: next}); nerr != nil {
				return nerr
			}
			last, lastModel, lastClass = fmt.Errorf("gateway: the pinned model cannot be used"), failed, domain.ClassModelAccess
		}
	}
	if err != nil {
		return err
	}
	if pinFirst {
		// A pin that cannot read the input is dropped before the walk, so it takes no part in the implicit route's caps.
		pinned := links[0]
		missing, ferr := d.missingInput(ctx, pinned, built.RequiredInputs())
		if ferr != nil {
			return ferr
		}
		if missing != "" {
			refusal := d.unsupportedInputError(ctx, pinned, missing)
			fallback, ferr := d.filterSupportedInputs(ctx, links[1:], built.RequiredInputs())
			var unsupported domain.UnsupportedInputError
			if ferr != nil && !errors.As(ferr, &unsupported) {
				return ferr
			}
			if len(fallback) == 0 {
				return refusal
			}
			links, pinFirst = fallback, false
			last, lastModel, lastClass = refusal, pinned.Model, domain.ClassModelAccess
			if nerr := sink.Notice(StreamNotice{FailedModel: pinned.Model, Class: domain.ClassModelAccess, NextModel: nextAt(0)}); nerr != nil {
				return nerr
			}
		}
	}
	if (pin.IsZero() && !mode.stale) || pinFirst {
		if links, err = d.filterSupportedInputs(ctx, links, built.RequiredInputs()); err != nil {
			return err
		}
	}
	// skipped hears of a pinned link that is passed over before any call: the
	// person is told, like for a pin that cannot be used at all.
	skipped := func(i int, link domain.Link, cause error) error {
		last = cause
		if !pinFirst || i != 0 {
			return nil
		}
		lastModel, lastClass = link.Model, domain.ClassModelAccess
		next := nextAt(1)
		return sink.Notice(StreamNotice{FailedModel: link.Model, Class: domain.ClassModelAccess, NextModel: next})
	}
	allCooling := len(links) > 0
links:
	for i, link := range links {
		if capped() {
			break
		}
		streamer := d.Stream[link.Account.Adapter]
		if streamer == nil {
			allCooling = false
			if nerr := skipped(i, link, fmt.Errorf("gateway: no stream adapter %q", link.Account.Adapter)); nerr != nil {
				return nerr
			}
			continue
		}
		if skip, err := d.skip(link); skip {
			if !errors.Is(err, domain.ErrCooling) {
				allCooling = false
			}
			if nerr := skipped(i, link, err); nerr != nil {
				return nerr
			}
			continue
		}
		allCooling = false
		if implicit && (!pinFirst || i != 0) {
			if used == domain.MaxImplicitLinks {
				break
			}
			used++
		}
		attempt := Attempt{Adapter: link.Account.Adapter, BaseURL: link.Account.BaseURL, Model: link.Model, PlanKind: link.Account.PlanKind}
		retries := link.RetryBudget
		staleRetried := false
		for {
			if capped() {
				break links
			}
			// The key is read, and access re-checked, before every request.
			started := time.Now()
			key, kerr := d.Secrets.Read(ctx, keyRequest(link, credentialRef, who, true))
			if errors.Is(kerr, ErrKeyRefused) {
				if werr := d.refused(ctx, routeName, link, who, inputBytes); werr != nil {
					return werr
				}
				last, lastModel, lastClass = kerr, link.Model, domain.ClassModelAccess
				if nerr := sink.Notice(StreamNotice{FailedModel: link.Model, Class: domain.ClassModelAccess, NextModel: nextAt(i + 1)}); nerr != nil {
					return nerr
				}
				break
			}
			if kerr != nil {
				if _, _, werr := d.recordAttempt(ctx, routeName, link, link.ViaTeam, who, domain.ClassCredential, domain.Usage{}, inputBytes, 0, started, false, false, Reservation{}, true); werr != nil {
					return werr
				}
				last, lastModel, lastClass = kerr, link.Model, domain.ClassCredential
				if nerr := sink.Notice(StreamNotice{FailedModel: link.Model, Class: domain.ClassCredential, NextModel: nextAt(i + 1)}); nerr != nil {
					return nerr
				}
				break
			}
			attempt.Secret = key.Secret
			billed := key.billed(link)
			requests++
			var (
				stale   bool
				emitted bool
				res     domain.ChatResult
				class   domain.FailureClass
				cost    *float64
				priced  pricedCost
				err     error
			)
			if werr := d.withReservation(ctx, billed, who, inputBytes, built.MaxOutputTokens, func(reservation Reservation) (bool, error) {
				started := time.Now()
				outputBytes := 0
				var toolEmit func(ToolCallDelta) error
				if tsink, ok := sink.(ToolStreamSink); ok {
					toolEmit = func(delta ToolCallDelta) error {
						if err := tsink.ToolCallDelta(delta); err != nil {
							return err
						}
						emitted = true
						outputBytes += len(delta.Name) + len(delta.ArgumentsDelta)
						return nil
					}
				}
				res, class, err = chatStreamTools(ctx, streamer, attempt, built, StreamEvents{
					Text: func(delta string) error {
						if err := sink.Delta(delta); err != nil {
							return err
						}
						emitted = true
						outputBytes += len(delta)
						return nil
					},
					ToolCall: toolEmit,
				})
				stale = staleToken(class, err)
				var rerr error
				cost, priced, rerr = d.recordAttempt(ctx, routeName, billed, key.ViaTeam, who, class, res.Usage, inputBytes, outputBytes, started, true, emitted || res.Usage.Output > 0, reservation, !stale)
				return rerr == nil, rerr
			}); werr != nil {
				return werr
			}
			if class == domain.ClassOK && err == nil {
				sink.Done(StreamDone{
					Model:         link.Model,
					Usage:         res.Usage,
					CostUSD:       cost,
					CostMicroUSD:  priced.micro,
					ContextWindow: priced.ctxWindow,
					PriceSource:   priced.priceSource,
					Estimated:     priced.estimated,
					ToolCalls:     res.ToolCalls,
					StopReason:    res.StopReason,
				})
				return nil
			}
			if err == nil {
				err = fmt.Errorf("gateway: %s", class)
			}
			last, lastModel, lastClass = err, link.Model, class
			if emitted {
				// The caller has partial output; a failure now ends the call.
				sink.Fail(StreamFail{Model: link.Model, Class: class, Err: err})
				return nil
			}
			if stale && !staleRetried && !capped() {
				// A cached token was rejected: read again and resend once,
				// as its own request, outside the retry budget and with no notice.
				staleRetried = true
				continue
			}
			switch domain.NextAction(class, retries) {
			case domain.ActionRetry:
				if nerr := sink.Notice(StreamNotice{FailedModel: link.Model, Class: class, NextModel: link.Model}); nerr != nil {
					return nerr
				}
				retries--
				continue
			case domain.ActionNext:
				next := nextAt(i + 1)
				if nerr := sink.Notice(StreamNotice{FailedModel: link.Model, Class: class, NextModel: next}); nerr != nil {
					return nerr
				}
			default:
				sink.Fail(StreamFail{Model: link.Model, Class: class, Err: err})
				return nil
			}
			break
		}
	}
	if last == nil {
		last = fmt.Errorf("gateway: route %q exhausted", routeName)
	}
	if lastClass == "" && allCooling {
		lastClass = domain.ClassTransient
	}
	sink.Fail(StreamFail{Model: lastModel, Class: lastClass, Err: last})
	return nil
}

// chatStreamTools runs one streaming attempt. A panic in the adapter fails that
// attempt as internal so the ledger row, the status note and the end of the
// walk still happen. The panic value stays in the returned error; the wire
// carries a fixed phrase instead. A panic in emit is the gateway's own and
// is raised again, not booked against the provider.
func chatStreamTools(ctx context.Context, streamer StreamChatter, attempt Attempt, req domain.Request, events StreamEvents) (res domain.ChatResult, class domain.FailureClass, err error) {
	inEmit := false
	defer func() {
		if rec := recover(); rec != nil {
			if inEmit {
				panic(rec)
			}
			res, class, err = domain.ChatResult{}, domain.ClassInternal, fmt.Errorf("gateway: stream adapter panic: %v", rec)
		}
	}()
	wrapped := StreamEvents{
		Text: func(text string) error {
			if events.Text == nil {
				return nil
			}
			inEmit = true
			err := events.Text(text)
			inEmit = false
			return err
		},
	}
	if events.ToolCall != nil {
		wrapped.ToolCall = func(delta ToolCallDelta) error {
			inEmit = true
			err := events.ToolCall(delta)
			inEmit = false
			return err
		}
	}
	if ts, ok := streamer.(ToolStreamChatter); ok {
		return ts.ChatStreamTools(ctx, attempt, req, wrapped)
	}
	usage, class, err := streamer.ChatStream(ctx, attempt, req, wrapped.Text)
	return domain.ChatResult{Usage: usage, Model: attempt.Model}, class, err
}

// EmbedCall walks an embed route and returns the link model with one vector
// per input. A vector of the wrong shape skips that link. Nothing is returned
// until every vector is EmbedDim, finite, and non-zero.
func (d Dispatch) EmbedCall(ctx context.Context, routeName, credentialRef string, who domain.Principal, inputs []string) (string, [][]float32, error) {
	return d.embedCall(ctx, routeName, credentialRef, who, inputs, false)
}

// ReindexEmbedCall embeds only with the account and model of the running reindex.
func (d Dispatch) ReindexEmbedCall(ctx context.Context, who domain.Principal, inputs []string) (string, [][]float32, error) {
	return d.embedCall(ctx, "", "", who, inputs, true)
}

// TestEmbedCall checks one candidate workspace embedding model with a fixed
// input. The account lookup and person key mode are deliberately distinct
// from the installed workspace setting.
func (d Dispatch) TestEmbedCall(ctx context.Context, who domain.Principal, accountID, model string) (string, [][]float32, error) {
	if who.User == "" || who.Source != domain.SourceSystem {
		return "", nil, domain.ErrTestEmbedBody
	}
	state, ok := d.Workspace.(TestEmbedding)
	if !ok {
		return "", nil, domain.ErrEmbeddingAccount
	}
	link, err := state.TestEmbeddingLink(ctx, accountID, model)
	if err != nil {
		return "", nil, err
	}
	embedder := d.Embed[link.Account.Adapter]
	if embedder == nil {
		return "", nil, domain.ErrEmbeddingAccount
	}
	link.RetryBudget = 0
	input := []string{domain.TestEmbeddingText}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	model, vectors, err := d.embedLinks(ctx, domain.TestEmbeddingRoute, []domain.Link{link}, "", KeyPerson, who, input)
	var wide domain.EmbedTooWide
	if errors.As(err, &wide) {
		return "", nil, fmt.Errorf("%w: %w", domain.ErrTestEmbedding, wide)
	}
	if errors.Is(err, domain.ErrEmbedVector) {
		return "", nil, domain.ErrTestEmbedding
	}
	return model, vectors, err
}

func (d Dispatch) embedCall(ctx context.Context, routeName, credentialRef string, who domain.Principal, inputs []string, reindex bool) (string, [][]float32, error) {
	if err := domain.CheckEmbedInputs(inputs); err != nil {
		return "", nil, err
	}
	workspace := routeName == ""
	var links []domain.Link
	if workspace {
		if credentialRef != "" {
			return "", nil, domain.ErrEmbedCredential
		}
		if d.Workspace == nil {
			if reindex {
				return "", nil, domain.ErrNoReindex
			}
			return "", nil, domain.ErrNoEmbeddingModel
		}
		var link domain.Link
		var err error
		if reindex {
			state, ok := d.Workspace.(ReindexEmbedding)
			if !ok {
				return "", nil, domain.ErrNoReindex
			}
			link, err = state.ReindexLink(ctx)
		} else {
			link, err = d.Workspace.EmbeddingLink(ctx)
		}
		if err != nil {
			return "", nil, err
		}
		links = []domain.Link{link}
		routeName = domain.WorkspaceEmbedRoute
	} else {
		route, err := d.routeByName(ctx, routeName, who)
		if err != nil {
			return "", nil, err
		}
		if route.Capability != domain.CapEmbed {
			return "", nil, fmt.Errorf("gateway: route %q is %s", routeName, route.Capability)
		}
		links, err = route.LinksFor(credentialRef)
		if err != nil {
			return "", nil, err
		}
	}
	return d.embedLinks(ctx, routeName, links, credentialRef, func() KeyMode {
		if reindex {
			return KeyReindex
		}
		if workspace {
			return KeyWorkspace
		}
		return ""
	}(), who, inputs)
}

// embedLinks performs the common provider loop after routing chose the links.
// An empty mode preserves keyRequest's route-call behavior.
func (d Dispatch) embedLinks(ctx context.Context, routeName string, links []domain.Link, credentialRef string, mode KeyMode, who domain.Principal, inputs []string) (string, [][]float32, error) {
	inputBytes := embedInputBytes(inputs)
	var last error
	for _, link := range links {
		embedder := d.Embed[link.Account.Adapter]
		if embedder == nil {
			last = fmt.Errorf("gateway: no embed adapter %q", link.Account.Adapter)
			continue
		}
		if skip, err := d.skip(link); skip {
			last = err
			continue
		}
		if link.Account.Adapter == domain.AdapterOpenAI && domain.CompatPaths(link.Account.BaseURL).EmbedPath == "" {
			last = domain.ErrCapability
			continue
		}
		attempt := Attempt{Adapter: link.Account.Adapter, BaseURL: link.Account.BaseURL, Model: link.Model, PlanKind: link.Account.PlanKind}
		retries := link.RetryBudget
		for {
			// The key is read, and access re-checked, before every request.
			started := time.Now()
			req := keyRequest(link, credentialRef, who, false)
			if mode != "" {
				req.Mode = mode
				if mode == KeyPerson {
					req.Person = who.User
					req.TeamID = who.TeamID
				}
			}
			key, kerr := d.Secrets.Read(ctx, req)
			if errors.Is(kerr, ErrKeyRefused) {
				if werr := d.refused(ctx, routeName, link, who, inputBytes); werr != nil {
					return "", nil, werr
				}
				last = kerr
				break
			}
			if kerr != nil {
				if _, _, werr := d.recordAttempt(ctx, routeName, link, link.ViaTeam, who, domain.ClassCredential, domain.Usage{}, inputBytes, 0, started, false, false, Reservation{}, true); werr != nil {
					return "", nil, werr
				}
				last = kerr
				break
			}
			attempt.Secret = key.Secret
			billed := key.billed(link)
			var (
				vectors [][]float32
				usage   domain.Usage
				class   domain.FailureClass
				err     error
			)
			if werr := d.withReservation(ctx, billed, who, inputBytes, 0, func(res Reservation) (bool, error) {
				started := time.Now()
				vectors, usage, class, err = embedder.Embed(ctx, attempt, inputs)
				if class == domain.ClassOK && err == nil {
					for i, v := range vectors {
						if len(v) > 0 && len(v) < domain.EmbedDim {
							vectors[i] = append(v, make([]float32, domain.EmbedDim-len(v))...)
						}
					}
					if verr := domain.CheckEmbeddings(len(inputs), vectors); verr != nil {
						class = domain.ClassModelAccess
						err = verr
						vectors = nil
					}
				}
				_, _, rerr := d.recordAttempt(ctx, routeName, billed, key.ViaTeam, who, class, usage, inputBytes, 0, started, true, usage.Output > 0, res, true)
				return rerr == nil, rerr
			}); werr != nil {
				return "", nil, werr
			}
			if class == domain.ClassOK && err == nil {
				return link.Model, vectors, nil
			}
			last = err
			if last == nil {
				last = fmt.Errorf("gateway: %s", class)
			}
			switch domain.NextAction(class, retries) {
			case domain.ActionRetry:
				retries--
				continue
			case domain.ActionNext:
			default:
				return "", nil, last
			}
			break
		}
	}
	if mode == KeyReindex && errors.Is(last, ErrKeyRefused) {
		return "", nil, domain.ErrReindexEmbeddingAccount
	}
	if last == nil {
		last = fmt.Errorf("gateway: route %q exhausted", routeName)
	}
	return "", nil, last
}

// teamsOf looks up the teams the person is on, for a call that is paid by the
// person (no credential ref). When who.TeamID is set, the returned slice is
// narrowed to the intersection of the person's actual teams and {who.TeamID},
// never granting membership the person does not hold.
func (d Dispatch) teamsOf(ctx context.Context, credentialRef string, who domain.Principal) ([]string, error) {
	if d.Teams == nil || credentialRef != "" || who.User == "" {
		return nil, nil
	}
	teams, err := d.Teams.TeamsOf(ctx, who.User)
	if err != nil {
		return nil, err
	}
	if who.TeamID == "" {
		return teams, nil
	}
	for _, id := range teams {
		if id == who.TeamID {
			return []string{who.TeamID}, nil
		}
	}
	return []string{}, nil
}

// pinAccount looks up the account a pin names and settles whether the person,
// who is on teams, may use it. It returns an error for an account they may
// not, which is refused. found is false when there is no such account, or no
// lookup; reach says how the person reaches the account (their own, a team's,
// the workspace's) and via the team, for a team account.
func (d Dispatch) pinAccount(ctx context.Context, who domain.Principal, teams []string, pin domain.Pin) (account domain.Account, found bool, reach domain.Reach, via string, err error) {
	if pin.IsZero() || d.Pins == nil {
		return domain.Account{}, false, domain.ReachNone, "", nil
	}
	if pin.Provider != "" {
		account, found, err = d.Pins.PinProvider(ctx, who.User, teams, pin.Provider, pin.Model)
	} else {
		account, found, err = d.Pins.PinAccount(ctx, who.User, teams, pin.AccountID, pin.Model)
	}
	if err != nil || !found {
		return domain.Account{}, false, domain.ReachNone, "", err
	}
	if !domain.PinUsable(account, who.User, teams) {
		return domain.Account{}, false, domain.ReachNone, "", domain.ErrPinAccount
	}
	reach, via = account.ReachedBy(who.User, teams)
	return account, true, reach, via, nil
}

// pinLink makes the link that goes first from a found account, with the
// credential ref of that account and the team it was reached through. It is
// nil for a pin that cannot be used: no such account, or no stream adapter
// for it.
func (d Dispatch) pinLink(route domain.Route, account domain.Account, found bool, via string, pin domain.Pin) *domain.Link {
	if !found || d.Stream[account.Adapter] == nil {
		return nil
	}
	link := route.PinLink(account, pin.Model)
	link.ViaTeam = via
	return &link
}

func (d Dispatch) skip(link domain.Link) (bool, error) {
	if link.Account.Disabled {
		return true, fmt.Errorf("gateway: provider account is disabled")
	}
	if d.Gates != nil && !d.Gates.Closed(link.Account.CredentialRef) {
		return true, domain.ErrCooling
	}
	if len(link.Need) == 0 {
		return false, nil
	}
	var (
		have []string
		ok   bool
	)
	switch {
	case d.VendorCaps != nil:
		have, ok = d.VendorCaps(domain.PricingVendor(link.Account), link.Model)
	case d.Caps != nil:
		have, ok = d.Caps(link.Model)
	default:
		return true, domain.ErrCapability
	}
	if !ok || domain.Fit(link.Need, have) != nil {
		return true, domain.ErrCapability
	}
	return false, nil
}

// keyRequest builds the key read for one request on link. person is true for
// the calls a person pays for (ChatCall and chatStream); a ref is BYO, and
// anything else reads a house account.
func keyRequest(link domain.Link, credentialRef string, who domain.Principal, person bool) KeyRequest {
	switch {
	case credentialRef != "":
		return KeyRequest{Mode: KeyBYO, Link: link}
	case person && who.User != "":
		return KeyRequest{Mode: KeyPerson, Link: link, Person: who.User, TeamID: who.TeamID}
	}
	return KeyRequest{Mode: KeyHouse, Link: link}
}

// staleToken is a result refused for a cached token. It is booked without
// seen, so the account is neither cooled nor marked for it.
func staleToken(class domain.FailureClass, err error) bool {
	return class == domain.ClassCredential && errors.Is(err, ErrStaleToken)
}

// refused books a key read that was refused: one model_access row with no
// latency, usage, hold or team. It does not call seen, so the account is
// neither cooled nor marked for one person's lost access.
func (d Dispatch) refused(ctx context.Context, route string, link domain.Link, who domain.Principal, inputBytes int) error {
	_, _, err := d.writeCost(context.WithoutCancel(ctx), route, link, "", who, domain.ClassModelAccess, domain.Usage{}, inputBytes, 0, nil, false, false, Reservation{})
	return err
}

func (d Dispatch) seen(ref string, class domain.FailureClass, started time.Time) {
	if d.Gates != nil {
		d.Gates.Observe(ref, class, 0)
	}
	if d.Status != nil {
		d.Status.Note(ref, class, started)
	}
}

func (d Dispatch) filterSupportedInputs(ctx context.Context, links []domain.Link, required []string) ([]domain.Link, error) {
	if len(required) == 0 || len(links) == 0 {
		return links, nil
	}
	supported := make([]domain.Link, 0, len(links))
	var firstUnsupported domain.Link
	var firstMissing string
	for _, link := range links {
		missing, err := d.missingInput(ctx, link, required)
		if err != nil {
			return nil, err
		}
		if missing == "" {
			supported = append(supported, link)
			continue
		}
		if firstMissing == "" {
			firstUnsupported = link
			firstMissing = missing
		}
	}
	if len(supported) == 0 {
		return nil, d.unsupportedInputError(ctx, firstUnsupported, firstMissing)
	}
	return supported, nil
}

func (d Dispatch) missingInput(ctx context.Context, link domain.Link, required []string) (string, error) {
	if len(required) == 0 {
		return "", nil
	}
	// A model with no catalog row counts as chat with text input only.
	var inputs []string
	if checker, ok := d.Prices.(InputSupport); ok {
		have, found, err := checker.ModelInputs(ctx, link.Account.ID, domain.PricingVendor(link.Account), link.Model)
		if err != nil {
			return "", err
		}
		if found {
			inputs = have
		}
	}
	if len(inputs) == 0 {
		inputs = []string{domain.InputText}
	}
	for _, need := range required {
		if !slices.Contains(inputs, need) {
			return need, nil
		}
	}
	return "", nil
}

func (d Dispatch) unsupportedInputError(ctx context.Context, link domain.Link, need string) error {
	suggestion := ""
	if checker, ok := d.Prices.(InputSupport); ok {
		if m, found, err := checker.SuggestModelForInput(ctx, link.Account.ID, domain.PricingVendor(link.Account), need); err == nil && found {
			suggestion = m
		}
	}
	return domain.UnsupportedInputError{Model: link.Model, Input: need, Suggestion: suggestion}
}
