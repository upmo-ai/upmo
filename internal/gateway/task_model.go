package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	teams = taskTeams(teams, teamID)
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

// ReviewRoute is the optional route a person names for task reviews.
const ReviewRoute = "review"

// ReviewerModel is the model a verify turn asks for. SameModel says no other
// model was usable, so the worker's own model reviews in a clean context.
type ReviewerModel struct {
	Meta      TaskModelMeta
	SameModel bool
}

// ResolveReviewerModel finds, with the task owner's gateway access, the model
// a verify turn asks for: the route named review when one of its links is on
// a model other than workerModel, else another model on the worker's route,
// a different provider first. With neither it is the worker's own choice,
// and SameModel is true. Teams narrow to teamID as in ResolveTaskModel.
func ResolveReviewerModel(ctx context.Context, pool *pgxpool.Pool, userID string, teams []string, teamID string, worker TaskModelChoice, workerModel string) (ReviewerModel, error) {
	if pool == nil || userID == "" || worker.Route == "" {
		return ReviewerModel{}, fmt.Errorf("gateway: task model access")
	}
	narrowed := taskTeams(teams, teamID)
	store := postgres.Store{Pool: pool}
	who := domain.Principal{User: userID, TeamID: teamID, TeamIDs: append([]string{}, narrowed...)}
	candidates, err := workerLinks(ctx, store, who, worker)
	if err != nil {
		return ReviewerModel{}, err
	}
	workerProvider := ""
	for _, link := range candidates {
		if link.Model == workerModel {
			workerProvider = link.Account.Provider
			break
		}
	}
	route, review, err := namedRouteLinks(ctx, store, who, ReviewRoute)
	if err != nil && !routeGone(err) {
		return ReviewerModel{}, err
	}
	if err == nil && route.Capability == domain.CapChat && len(review) > 0 {
		// The route's first link is what the route serves unpinned.
		meta, ok := tryReviewers(review, workerProvider, workerModel, func(link domain.Link) (TaskModelMeta, error) {
			choice := TaskModelChoice{Route: ReviewRoute}
			if !sameLink(link, review[0]) {
				choice.PinProvider, choice.PinModel = link.Account.Provider, link.Model
			}
			return ResolveTaskModel(ctx, pool, userID, teams, teamID, choice)
		})
		if ok {
			return ReviewerModel{Meta: meta}, nil
		}
	}
	meta, ok := tryReviewers(candidates, workerProvider, workerModel, func(link domain.Link) (TaskModelMeta, error) {
		return ResolveTaskModel(ctx, pool, userID, teams, teamID, TaskModelChoice{Route: worker.Route, Default: worker.Default, PinProvider: link.Account.Provider, PinModel: link.Model})
	})
	if ok {
		return ReviewerModel{Meta: meta}, nil
	}
	meta, err = ResolveTaskModel(ctx, pool, userID, teams, teamID, worker)
	if err != nil {
		return ReviewerModel{}, err
	}
	return ReviewerModel{Meta: meta, SameModel: true}, nil
}

// workerLinks is the enabled links the worker's choice could be served by:
// the saved route when it still serves chat, else the route by name, else,
// for the default route that does not exist, the implicit chat links. A
// route or link that is gone gives none.
func workerLinks(ctx context.Context, store postgres.Store, who domain.Principal, worker TaskModelChoice) ([]domain.Link, error) {
	if worker.Stored && worker.RouteID != "" {
		route, err := store.ByIDFor(ctx, worker.RouteID, who)
		if err != nil && !routeGone(err) {
			return nil, err
		}
		if err == nil && route.Capability == domain.CapChat {
			if links, err := route.LinksForUser(who.User, who.TeamIDs); err == nil && len(links) > 0 {
				return links, nil
			}
		}
	}
	_, links, err := namedRouteLinks(ctx, store, who, worker.Route)
	switch {
	case worker.Default && errors.Is(err, domain.ErrNoRoute):
		accounts, aerr := store.ChatAccounts(ctx, who.User, who.TeamIDs)
		if aerr != nil {
			return nil, aerr
		}
		var implicit []domain.Link
		for _, link := range domain.ImplicitChatRoute(worker.Route, accounts).Links {
			if !link.Account.Disabled && StreamAdapter(link.Account.Adapter) {
				implicit = append(implicit, link)
			}
		}
		return implicit, nil
	case err != nil && !routeGone(err):
		return nil, err
	}
	return links, nil
}

// namedRouteLinks is the route name the person may use and its enabled links
// for them. A route with no link for them has none.
func namedRouteLinks(ctx context.Context, store postgres.Store, who domain.Principal, name string) (domain.Route, []domain.Link, error) {
	route, err := store.ByNameFor(ctx, name, who)
	if err != nil {
		return domain.Route{}, nil, err
	}
	links, err := route.LinksForUser(who.User, who.TeamIDs)
	if errors.Is(err, domain.ErrNoLink) {
		return route, nil, nil
	}
	return route, links, err
}

func routeGone(err error) bool {
	return errors.Is(err, domain.ErrNoRoute) || errors.Is(err, domain.ErrNoLink)
}

// tryReviewers resolves the reviewer picks from links in turn and returns the
// first that resolves. ok is false when none does.
func tryReviewers(links []domain.Link, workerProvider, workerModel string, resolve func(domain.Link) (TaskModelMeta, error)) (TaskModelMeta, bool) {
	rest := links
	for {
		link, ok := pickReviewerLink(rest, workerProvider, workerModel)
		if !ok {
			return TaskModelMeta{}, false
		}
		if meta, err := resolve(link); err == nil {
			return meta, true
		}
		rest = slices.DeleteFunc(slices.Clone(rest), func(l domain.Link) bool { return sameLink(l, link) })
	}
}

func sameLink(a, b domain.Link) bool {
	return a.Position == b.Position && a.Account.ID == b.Account.ID && a.Model == b.Model
}

// pickReviewerLink is the first enabled link on a model other than
// workerModel from a provider other than workerProvider, else the first
// enabled link on another model. ok is false when there is none.
func pickReviewerLink(links []domain.Link, workerProvider, workerModel string) (domain.Link, bool) {
	var pick domain.Link
	found := false
	for _, link := range links {
		if link.Account.Disabled || link.Model == workerModel {
			continue
		}
		if !strings.EqualFold(link.Account.Provider, workerProvider) {
			return link, true
		}
		if !found {
			pick, found = link, true
		}
	}
	return pick, found
}

// taskTeams narrows the owner's teams to the task's team when it has one.
func taskTeams(teams []string, teamID string) []string {
	if teamID == "" {
		return teams
	}
	if slices.Contains(teams, teamID) {
		return []string{teamID}
	}
	return []string{}
}
