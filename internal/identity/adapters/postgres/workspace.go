package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

const workspaceColumns = `
	name, logo_url, time_zone, locale, default_route, default_agent_id,
	allow_member_providers, allow_member_routes, allow_member_connectors,
	allow_member_agents, audit_client_details, sso_required, updated_at`

func scanWorkspace(row pgx.Row) (domain.Workspace, error) {
	var w domain.Workspace
	err := row.Scan(
		&w.Name, &w.LogoURL, &w.TimeZone, &w.Locale, &w.DefaultRoute, &w.DefaultAgentID,
		&w.AllowMemberProviders, &w.AllowMemberRoutes, &w.AllowMemberConnectors,
		&w.AllowMemberAgents, &w.AuditClientDetails, &w.SSORequired, &w.UpdatedAt,
	)
	return w, err
}

// WorkspaceTimeZone reads the workspace's configured time zone through the
// identity.workspace_time_zone definer, so any serving role may ask.
func WorkspaceTimeZone(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	if pool == nil {
		return "UTC", nil
	}
	var tz string
	if err := pool.QueryRow(ctx, `SELECT identity.workspace_time_zone()`).Scan(&tz); err != nil {
		return "", err
	}
	return tz, nil
}

// PersonTimeZone returns the person's configured zone, or the workspace zone.
func PersonTimeZone(ctx context.Context, pool *pgxpool.Pool, userID string) (string, error) {
	if pool == nil {
		return "UTC", nil
	}
	var zone *string
	if err := pool.QueryRow(ctx, `SELECT time_zone FROM identity.users WHERE id = $1::uuid`, userID).Scan(&zone); err != nil {
		return "", err
	}
	if zone != nil && *zone != "" {
		return *zone, nil
	}
	return WorkspaceTimeZone(ctx, pool)
}

// SettingsManagers returns the IDs of all active (joined, non-disabled) users
// holding settings:manage, through the identity.settings_manager_ids definer.
func SettingsManagers(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	if pool == nil {
		return nil, nil
	}
	rows, err := pool.Query(ctx, `SELECT id::text FROM identity.settings_manager_ids() AS id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ActiveUser reports whether userID is a joined, non-disabled user, read on the
// owner pool.
func ActiveUser(ctx context.Context, owner *pgxpool.Pool, userID string) (bool, error) {
	if owner == nil {
		return false, nil
	}
	if _, err := uuid.Parse(userID); err != nil {
		return false, nil
	}
	var active bool
	err := owner.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM identity.users AS u
			WHERE u.id = $1::uuid
			  AND u.joined_at IS NOT NULL
			  AND u.disabled_at IS NULL
		)`, userID).Scan(&active)
	return active, err
}

// ActorOfTokenHash names the joined, enabled person whose unexpired session
// or API token hashes to hash, on the owner pool. No match is false.
func ActorOfTokenHash(ctx context.Context, owner *pgxpool.Pool, hash []byte) (string, bool, error) {
	if owner == nil || len(hash) == 0 {
		return "", false, nil
	}
	var user string
	err := owner.QueryRow(ctx, `
		SELECT person.id::text
		FROM identity.users AS person
		WHERE person.joined_at IS NOT NULL
		  AND person.disabled_at IS NULL
		  AND (EXISTS (SELECT 1 FROM identity.sessions AS s
		               WHERE s.user_id = person.id AND s.token_hash = $1 AND s.expires_at > now())
		    OR EXISTS (SELECT 1 FROM identity.api_tokens AS t
		               WHERE t.user_id = person.id AND t.token_hash = $1 AND t.expires_at > now()))`, hash).Scan(&user)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return user, true, nil
}

// GetWorkspace reads the single-row workspace settings under row security for actor.
func (p Passkeys) GetWorkspace(ctx context.Context, actor domain.UserID) (domain.Workspace, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return domain.Workspace{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, actor.String()); err != nil {
		return domain.Workspace{}, err
	}
	w, err := scanWorkspace(tx.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM identity.workspace WHERE id = true`))
	if err != nil {
		return domain.Workspace{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Workspace{}, err
	}
	return w, nil
}

// UpdateWorkspace updates the single-row workspace settings and seals the
// workspace.update event in the same transaction.
func (p Passkeys) UpdateWorkspace(ctx context.Context, actor domain.UserID, allow string, next domain.WorkspaceUpdate, now time.Time) (domain.Workspace, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return domain.Workspace{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		SELECT set_config('upmo.user_id', $1, true),
		       set_config('upmo.allow', $2, true)`, actor.String(), allow); err != nil {
		return domain.Workspace{}, err
	}

	before, err := scanWorkspace(tx.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM identity.workspace WHERE id = true FOR UPDATE`))
	if err != nil {
		return domain.Workspace{}, mapWorkspaceWrite(err)
	}

	fields, values := workspaceChanges(before, next)
	if len(fields) == 0 && len(values) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return domain.Workspace{}, err
		}
		audit.NoChange(ctx)
		return before, nil
	}

	// Record before the update so a switch event uses the value it replaces.
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.WorkspaceUpdate,
		Outcome:  audit.Success,
		TargetID: "workspace",
		Changes: audit.Changes{
			Fields: fields,
			Values: values,
		},
	}); err != nil {
		return domain.Workspace{}, err
	}

	var updatedAt time.Time
	err = tx.QueryRow(ctx, `
		UPDATE identity.workspace
		SET name = $1,
		    logo_url = $2,
		    time_zone = $3,
		    locale = $4,
		    default_route = $5,
		    default_agent_id = $6,
		    allow_member_providers = $7,
		    allow_member_routes = $8,
		    allow_member_connectors = $9,
		    allow_member_agents = $10,
		    audit_client_details = $11,
		    sso_required = $12,
		    updated_at = $13
		WHERE id = true
		RETURNING updated_at`,
		next.Name, next.LogoURL, next.TimeZone, next.Locale, next.DefaultRoute, next.DefaultAgentID,
		next.AllowMemberProviders, next.AllowMemberRoutes, next.AllowMemberConnectors,
		next.AllowMemberAgents, next.AuditClientDetails, next.SSORequired, now,
	).Scan(&updatedAt)
	if err != nil {
		return domain.Workspace{}, mapWorkspaceWrite(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Workspace{}, err
	}

	return domain.Workspace{
		Name:                  next.Name,
		LogoURL:               next.LogoURL,
		TimeZone:              next.TimeZone,
		Locale:                next.Locale,
		DefaultRoute:          next.DefaultRoute,
		DefaultAgentID:        next.DefaultAgentID,
		AllowMemberProviders:  next.AllowMemberProviders,
		AllowMemberRoutes:     next.AllowMemberRoutes,
		AllowMemberConnectors: next.AllowMemberConnectors,
		AllowMemberAgents:     next.AllowMemberAgents,
		AuditClientDetails:    next.AuditClientDetails,
		SSORequired:           next.SSORequired,
		UpdatedAt:             updatedAt,
	}, nil
}

func mapWorkspaceWrite(err error) error {
	var pgErr *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pgErr) && pgErr.Code == "42501") {
		return domain.ErrSettingsOnly
	}
	return err
}

func workspaceChanges(before domain.Workspace, next domain.WorkspaceUpdate) ([]string, map[string]audit.Change) {
	var fields []string
	values := map[string]audit.Change{}
	if before.Name != next.Name {
		fields = append(fields, "name")
	}
	if before.LogoURL != next.LogoURL {
		fields = append(fields, "logo_url")
	}
	if before.TimeZone != next.TimeZone {
		values["time_zone"] = audit.Change{From: before.TimeZone, To: next.TimeZone}
	}
	if before.Locale != next.Locale {
		values["locale"] = audit.Change{From: before.Locale, To: next.Locale}
	}
	if before.DefaultRoute != next.DefaultRoute {
		values["default_route"] = audit.Change{From: before.DefaultRoute, To: next.DefaultRoute}
	}
	if !uuidPtrEqual(before.DefaultAgentID, next.DefaultAgentID) {
		values["default_agent_id"] = audit.Change{From: uuidString(before.DefaultAgentID), To: uuidString(next.DefaultAgentID)}
	}
	if before.AllowMemberProviders != next.AllowMemberProviders {
		values["allow_member_providers"] = audit.Change{From: before.AllowMemberProviders, To: next.AllowMemberProviders}
	}
	if before.AllowMemberRoutes != next.AllowMemberRoutes {
		values["allow_member_routes"] = audit.Change{From: before.AllowMemberRoutes, To: next.AllowMemberRoutes}
	}
	if before.AllowMemberConnectors != next.AllowMemberConnectors {
		values["allow_member_connectors"] = audit.Change{From: before.AllowMemberConnectors, To: next.AllowMemberConnectors}
	}
	if before.AllowMemberAgents != next.AllowMemberAgents {
		values["allow_member_agents"] = audit.Change{From: before.AllowMemberAgents, To: next.AllowMemberAgents}
	}
	if before.AuditClientDetails != next.AuditClientDetails {
		values["audit_client_details"] = audit.Change{From: before.AuditClientDetails, To: next.AuditClientDetails}
	}
	if before.SSORequired != next.SSORequired {
		values["sso_required"] = audit.Change{From: before.SSORequired, To: next.SSORequired}
	}
	return fields, values
}

func uuidPtrEqual(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func uuidString(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}
