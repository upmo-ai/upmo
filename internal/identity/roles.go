package identity

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/identity/app"
)

// RoleService is the roles use case.
type RoleService = app.Roles

// Roles builds the role use case.
func Roles(pool *pgxpool.Pool, log *slog.Logger) app.Roles {
	return app.Roles{Store: postgres.Passkeys{Pool: pool}, Log: log}
}

// WithRoleSweepEnqueuer makes role assignments and role edits that take
// task:edit from an active member enqueue a task sweep through enqueue.
func WithRoleSweepEnqueuer(roles app.Roles, enqueue SweepEnqueuer) app.Roles {
	if store, ok := roles.Store.(postgres.Passkeys); ok {
		store.SweepEnqueuer = enqueue
		roles.Store = store
	}
	return roles
}

// MountRoles registers the role routes.
func MountRoles(mux *http.ServeMux, roles app.Roles, sessions app.Service) {
	(httpapi.Roles{Roles: roles, Sessions: sessions}).Mount(mux)
}
