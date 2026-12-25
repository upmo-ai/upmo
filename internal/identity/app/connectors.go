package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/runjwt"
)

// ConnectorGrantStore is the per-user connector grant table.
type ConnectorGrantStore interface {
	ListConnectorGrants(ctx context.Context, user domain.UserID) ([]domain.ConnectorGrant, error)
	// The writes act on the person of the session with this token hash.
	// CreateConnectorGrant adds a grant, or returns domain.ErrGrantExists.
	CreateConnectorGrant(ctx context.Context, actorTokenHash []byte, grant domain.ConnectorGrant) error
	// EditConnectorGrant changes a saved grant, or returns domain.ErrGrantMissing.
	EditConnectorGrant(ctx context.Context, actorTokenHash []byte, grant domain.ConnectorGrant) error
	DeleteConnectorGrant(ctx context.Context, actorTokenHash []byte, connector string) error
	LoadConnectorGrant(ctx context.Context, user domain.UserID, connector string) (domain.ConnectorGrant, bool, error)
}

// ConnectorGrants is listing, saving and deciding a person's connector grants.
type ConnectorGrants struct {
	Store ConnectorGrantStore
	Log   *slog.Logger
}

// List returns saved grants. A connector with no grant is blocked.
func (g ConnectorGrants) List(ctx context.Context, user domain.UserID) ([]domain.ConnectorGrant, error) {
	return g.Store.ListConnectorGrants(ctx, user)
}

// Put saves one grant for the signed-in person. A create never overwrites a
// saved grant, and an edit never adds a missing one.
func (g ConnectorGrants) Put(ctx context.Context, actorTokenHash []byte, connector, scope string, resources []string, changes string, edit bool) (domain.ConnectorGrant, error) {
	grant, err := domain.ParseConnectorGrant(connector, scope, resources, changes)
	if err != nil {
		return domain.ConnectorGrant{}, err
	}
	save := g.Store.CreateConnectorGrant
	if edit {
		save = g.Store.EditConnectorGrant
	}
	if err := save(ctx, actorTokenHash, grant); err != nil {
		return domain.ConnectorGrant{}, err
	}
	return grant, nil
}

// Remove deletes a saved grant, so the connector is blocked again.
func (g ConnectorGrants) Remove(ctx context.Context, actorTokenHash []byte, connector string) error {
	name, err := domain.ParseConnector(connector)
	if err != nil {
		return err
	}
	return g.Store.DeleteConnectorGrant(ctx, actorTokenHash, name)
}

var errNoGrantStore = errors.New("identity: no connector grant store")

// Decide loads the saved grant and returns allow, ask or block. A missing
// grant blocks, and so does any error.
func (g ConnectorGrants) Decide(ctx context.Context, user domain.UserID, connector string, action domain.ConnectorAction, resource string) (domain.ConnectorVerdict, error) {
	if g.Store == nil {
		return domain.ConnectorBlock, errNoGrantStore
	}
	name, err := domain.ParseConnector(connector)
	if err != nil {
		return domain.ConnectorBlock, err
	}
	grant, ok, err := g.Store.LoadConnectorGrant(ctx, user, name)
	if err != nil {
		return domain.ConnectorBlock, err
	}
	if !ok {
		return domain.ConnectorBlock, nil
	}
	return domain.ConnectorDecide(grant, action, resource), nil
}

// RunTokens mints and verifies the per-run JWT.
type RunTokens struct {
	keys runjwt.Keys
}

// NewRunTokens parses the current and optional previous run key
// (UPMO_RUN_KEY, UPMO_RUN_KEY_PREVIOUS).
func NewRunTokens(current, previous string) (RunTokens, error) {
	keys, err := runjwt.ParseKeys(current, previous)
	if err != nil {
		return RunTokens{}, err
	}
	return RunTokens{keys: keys}, nil
}

// Mint returns a 15-minute JWT for this audience, user and run.
func (t RunTokens) Mint(audience string, user domain.UserID, run string, now time.Time) (string, error) {
	return t.keys.Sign(audience, user.String(), run, now)
}

// Verify checks a run JWT for this audience.
func (t RunTokens) Verify(audience, token string, now time.Time) (runjwt.Claims, error) {
	return t.keys.Verify(audience, token, now)
}
