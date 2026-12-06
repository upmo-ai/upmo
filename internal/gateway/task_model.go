package gateway

import (
	"context"
	"errors"
	"fmt"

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

// TaskModelMeta is the route and conservative reservation metadata for a task turn.
type TaskModelMeta struct {
	Route         string
	PinProvider   string
	PinModel      string
	PlanKind      string
	EstimateRate  int64
	ContextWindow int
}

// ResolveTaskModel resolves the route or pin with the task owner's gateway access.
func ResolveTaskModel(ctx context.Context, pool *pgxpool.Pool, userID string, teams []string, teamID, routeName, pinProvider, pinModel string) (TaskModelMeta, error) {
	if pool == nil || userID == "" {
		return TaskModelMeta{}, fmt.Errorf("gateway: task model access")
	}
	if routeName == "" {
		routeName = "chat"
	}
	store := postgres.Store{Pool: pool}
	if pinProvider != "" || pinModel != "" {
		if pinProvider == "" || pinModel == "" {
			return TaskModelMeta{}, fmt.Errorf("gateway: incomplete task model pin")
		}
		account, ok, err := store.PinProvider(ctx, userID, teams, pinProvider, pinModel)
		if err != nil {
			return TaskModelMeta{}, err
		}
		if !ok || account.Disabled {
			return TaskModelMeta{}, taskModelError{err: fmt.Errorf("gateway: task model pin unavailable")}
		}
		return taskModelMeta(ctx, store, routeName, pinProvider, pinModel, account.Provider, account.PlanKind)
	}
	route, err := store.ByNameFor(ctx, routeName, domain.Principal{User: userID, TeamID: teamID, TeamIDs: append([]string{}, teams...)})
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
		if link.Account.Disabled {
			continue
		}
		return taskModelMeta(ctx, store, routeName, "", "", link.Account.Provider, link.Account.PlanKind, link.Model)
	}
	return TaskModelMeta{}, taskModelError{err: fmt.Errorf("gateway: task route has no usable link")}
}

func taskModelMeta(ctx context.Context, store postgres.Store, route, provider, model, vendor, plan string, catalogModel ...string) (TaskModelMeta, error) {
	rate, ok, err := store.HighestRate(ctx, vendor)
	if err != nil {
		return TaskModelMeta{}, err
	}
	if !ok || rate <= 0 {
		rate = domain.ReserveHoldMicroUSDPerMTok
	}
	window := DefaultContextWindow
	if model == "" && len(catalogModel) > 0 {
		model = catalogModel[0]
	}
	if model != "" {
		price, _, err := store.Price(ctx, vendor, model)
		if err != nil {
			return TaskModelMeta{}, err
		}
		if price.ContextWindow > 0 {
			window = price.ContextWindow
		}
	}
	pinModel := model
	if provider == "" {
		pinModel = ""
	}
	return TaskModelMeta{Route: route, PinProvider: provider, PinModel: pinModel, PlanKind: plan, EstimateRate: rate, ContextWindow: window}, nil
}
