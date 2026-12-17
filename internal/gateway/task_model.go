package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// ErrTaskModelUnavailable indicates the task owner has no route, link, or pin
// available for the requested task model.
var ErrTaskModelUnavailable = errors.New("gateway: task model unavailable")

type taskModelError struct{ err error }

func (e taskModelError) Error() string { return e.err.Error() }

func (e taskModelError) Unwrap() []error {
	return []error{ErrTaskModelUnavailable, e.err}
}

// TaskModelMeta is the route and conservative reservation metadata for a task
// turn. Route, the pin, DefaultRoute, Stored and RouteID echo the choice; the
// plan kind, estimate rate and context window come from the account that goes
// first.
type TaskModelMeta struct {
	Route         string
	PinProvider   string
	PinModel      string
	PinAccount    string
	RouteID       string
	DefaultRoute  bool
	Stored        bool
	PlanKind      string
	EstimateRate  int64
	ContextWindow int
}

// TaskModelChoice is the route and pin a task turn asks for. Default says
// Route is the install's default chat route, which the gateway serves from
// the owner's accounts when it does not exist. Stored says RouteID or the
// account pin is the owner's saved default: a stale one is skipped.
type TaskModelChoice struct {
	Route                                      string
	Default, Stored                            bool
	RouteID, PinAccount, PinProvider, PinModel string
}

// ResolveTaskModel finds, with the task owner's gateway access, the account
// the gateway will call first for choice, for the estimate. An agent route
// or an agent route with a model the owner cannot use is
// ErrTaskModelUnavailable. A default choice falls back like the gateway: a
// stale saved choice or an unusable agent model goes on as the install
// route, and a missing install route as the owner's implicit chat order.
func ResolveTaskModel(ctx context.Context, pool *pgxpool.Pool, userID string, teams []string, teamID string, choice TaskModelChoice) (TaskModelMeta, error) {
	if pool == nil || userID == "" || choice.Route == "" {
		return TaskModelMeta{}, fmt.Errorf("gateway: task model access")
	}
	if choice.PinAccount != "" && choice.PinProvider != "" {
		return TaskModelMeta{}, fmt.Errorf("gateway: task model has two pins")
	}
	// The turn's gateway call narrows the owner's teams to the task's team,
	// the way Dispatch.teamsOf does, so the estimate prices the account that
	// call will reach.
	if teamID != "" {
		if slices.Contains(teams, teamID) {
			teams = []string{teamID}
		} else {
			teams = []string{}
		}
	}
	store := postgres.Store{Pool: pool}
	who := domain.Principal{User: userID, TeamID: teamID, TeamIDs: append([]string{}, teams...)}
	echo := func(meta TaskModelMeta, err error) (TaskModelMeta, error) {
		if err != nil {
			return TaskModelMeta{}, err
		}
		meta.Route, meta.DefaultRoute, meta.Stored, meta.RouteID = choice.Route, choice.Default, choice.Stored, choice.RouteID
		meta.PinAccount, meta.PinProvider, meta.PinModel = choice.PinAccount, choice.PinProvider, choice.PinModel
		return meta, nil
	}
	switch {
	case choice.PinProvider != "" || (choice.PinModel != "" && choice.PinAccount == ""):
		// The agent's model, by provider.
		if choice.PinProvider == "" || choice.PinModel == "" {
			return TaskModelMeta{}, fmt.Errorf("gateway: incomplete task model pin")
		}
		account, ok, err := store.PinProvider(ctx, userID, teams, choice.PinProvider, choice.PinModel)
		if err != nil {
			return TaskModelMeta{}, err
		}
		if ok && !account.Disabled {
			return echo(taskModelMeta(ctx, store, account.Provider, account.PlanKind, choice.PinModel))
		}
		if !choice.Default {
			return TaskModelMeta{}, taskModelError{err: fmt.Errorf("gateway: task model pin unavailable")}
		}
	case choice.Stored && choice.PinAccount != "":
		// The owner's saved model, on an account.
		account, ok, err := store.PinAccount(ctx, userID, teams, choice.PinAccount, choice.PinModel)
		if err != nil {
			return TaskModelMeta{}, err
		}
		if ok && !account.Disabled && domain.PinUsable(account, userID, teams) {
			return echo(taskModelMeta(ctx, store, account.Provider, account.PlanKind, choice.PinModel))
		}
	case choice.Stored && choice.RouteID != "":
		// The owner's saved route, by id.
		route, err := store.ByIDFor(ctx, choice.RouteID, who)
		if err != nil && !errors.Is(err, domain.ErrNoRoute) && !errors.Is(err, domain.ErrNoLink) {
			return TaskModelMeta{}, err
		}
		if err == nil && route.Capability == domain.CapChat {
			if link, ok := firstTaskLink(route, userID, teams); ok {
				return echo(taskModelMeta(ctx, store, link.Account.Provider, link.Account.PlanKind, link.Model))
			}
		}
	case choice.Stored || choice.PinAccount != "" || choice.RouteID != "":
		return TaskModelMeta{}, fmt.Errorf("gateway: invalid stored task model")
	}
	route, err := store.ByNameFor(ctx, choice.Route, who)
	if choice.Default && errors.Is(err, domain.ErrNoRoute) {
		accounts, aerr := store.ChatAccounts(ctx, userID, teams)
		if aerr != nil {
			return TaskModelMeta{}, aerr
		}
		if accountID, model, ok := FirstImplicitChat(choice.Route, accounts); ok {
			for _, account := range accounts {
				if account.ID == accountID {
					return echo(taskModelMeta(ctx, store, account.Provider, account.PlanKind, model))
				}
			}
		}
		return TaskModelMeta{}, taskModelError{err: err}
	}
	if err != nil {
		if errors.Is(err, domain.ErrNoRoute) || errors.Is(err, domain.ErrNoLink) {
			return TaskModelMeta{}, taskModelError{err: err}
		}
		return TaskModelMeta{}, err
	}
	links, err := route.LinksForUser(userID, teams)
	if err != nil {
		if errors.Is(err, domain.ErrNoLink) {
			return TaskModelMeta{}, taskModelError{err: err}
		}
		return TaskModelMeta{}, err
	}
	for _, link := range links {
		if !link.Account.Disabled {
			return echo(taskModelMeta(ctx, store, link.Account.Provider, link.Account.PlanKind, link.Model))
		}
	}
	return TaskModelMeta{}, taskModelError{err: fmt.Errorf("gateway: task route has no usable link")}
}

// firstTaskLink is the first hop of route the person, who is on teams, may
// use on an enabled account.
func firstTaskLink(route domain.Route, userID string, teams []string) (domain.Link, bool) {
	links, err := route.LinksForUser(userID, teams)
	if err != nil {
		return domain.Link{}, false
	}
	for _, link := range links {
		if !link.Account.Disabled {
			return link, true
		}
	}
	return domain.Link{}, false
}

// taskModelMeta is the estimate for a call that goes first to model on an
// account of vendor: the vendor's highest rate, as the gateway reserves,
// and the model's context window.
func taskModelMeta(ctx context.Context, store postgres.Store, vendor, plan, model string) (TaskModelMeta, error) {
	rate, ok, err := store.HighestRate(ctx, vendor)
	if err != nil {
		return TaskModelMeta{}, err
	}
	if !ok || rate <= 0 {
		rate = domain.ReserveHoldMicroUSDPerMTok
	}
	window := DefaultContextWindow
	if model != "" {
		price, _, err := store.Price(ctx, vendor, model)
		if err != nil {
			return TaskModelMeta{}, err
		}
		if price.ContextWindow > 0 {
			window = price.ContextWindow
		}
	}
	return TaskModelMeta{PlanKind: plan, EstimateRate: rate, ContextWindow: window}, nil
}
