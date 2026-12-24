package postgres

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// grantTx begins a transaction under row security for user: every grant
// statement sees and writes only that person's rows.
func (p Passkeys) grantTx(ctx context.Context, user domain.UserID) (pgx.Tx, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true)`, user.String()); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// mapGrant turns a refused grant statement (42501) into domain.ErrGrantRefused.
func mapGrant(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		return domain.ErrGrantRefused
	}
	return err
}

// ListConnectorGrants returns the person's saved grants, connector name first.
func (p Passkeys) ListConnectorGrants(ctx context.Context, user domain.UserID) ([]domain.ConnectorGrant, error) {
	tx, err := p.grantTx(ctx, user)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT connector, resource_scope, resource_ids, changes
		FROM identity.connector_grants
		WHERE user_id = $1
		ORDER BY connector`, user)
	if err != nil {
		return nil, mapGrant(err)
	}
	var out []domain.ConnectorGrant
	for rows.Next() {
		grant, err := scanGrant(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, grant)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, mapGrant(err)
	}
	return out, tx.Commit(ctx)
}

// CreateConnectorGrant adds one grant and records the connector_grant.set
// event, with the resource scope and the change policy as its safe values, in
// the same transaction. A saved grant is never overwritten: it returns
// domain.ErrGrantExists and writes nothing.
func (p Passkeys) CreateConnectorGrant(ctx context.Context, user domain.UserID, grant domain.ConnectorGrant) error {
	tx, err := p.grantTx(ctx, user)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		INSERT INTO identity.connector_grants (user_id, connector, resource_scope, resource_ids, changes)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (user_id, connector) DO NOTHING`,
		user, grant.Connector, string(grant.Scope), grantIDs(grant), string(grant.Changes))
	if err != nil {
		return mapGrant(err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrGrantExists
	}
	if err := recordGrantSet(ctx, tx, grant); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EditConnectorGrant changes a saved grant and records the
// connector_grant.set event in the same transaction. A missing grant returns
// domain.ErrGrantMissing and writes nothing; equal values record no event.
func (p Passkeys) EditConnectorGrant(ctx context.Context, user domain.UserID, grant domain.ConnectorGrant) error {
	tx, err := p.grantTx(ctx, user)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ids := grantIDs(grant)
	var scope, changes string
	var oldIDs []string
	err = tx.QueryRow(ctx, `
		UPDATE identity.connector_grants
		SET resource_scope = $3, resource_ids = $4, changes = $5
		WHERE user_id = $1 AND connector = $2
		RETURNING old.resource_scope, old.resource_ids, old.changes`,
		user, grant.Connector, string(grant.Scope), ids, string(grant.Changes)).Scan(&scope, &oldIDs, &changes)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrGrantMissing
	}
	if err != nil {
		return mapGrant(err)
	}
	if scope == string(grant.Scope) && changes == string(grant.Changes) && slices.Equal(oldIDs, ids) {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		audit.NoChange(ctx)
		return nil
	}
	if err := recordGrantSet(ctx, tx, grant); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func grantIDs(grant domain.ConnectorGrant) []string {
	if grant.Resources == nil {
		return []string{}
	}
	return grant.Resources
}

func recordGrantSet(ctx context.Context, tx pgx.Tx, grant domain.ConnectorGrant) error {
	return audit.Record(ctx, tx, audit.Event{
		Action:   audit.ConnectorGrantSet,
		Outcome:  audit.Success,
		TargetID: grant.Connector,
		Changes: audit.Changes{
			Values: map[string]audit.Change{
				"resource_scope": {To: string(grant.Scope)},
				"changes":        {To: string(grant.Changes)},
			},
		},
	})
}

// DeleteConnectorGrant removes a saved grant and records the
// connector_grant.remove event in the same transaction. Missing is not an
// error, and the answer stays 204; with no grant saved nothing changed, so
// nothing is recorded.
func (p Passkeys) DeleteConnectorGrant(ctx context.Context, user domain.UserID, connector string) error {
	tx, err := p.grantTx(ctx, user)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `DELETE FROM identity.connector_grants WHERE user_id = $1 AND connector = $2`, user, connector)
	if err != nil {
		return mapGrant(err)
	}
	if tag.RowsAffected() == 0 {
		// No grant was saved, so nothing changed and there is no event.
		audit.NoChange(ctx)
		return tx.Commit(ctx)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.ConnectorGrantRemove,
		Outcome:  audit.Success,
		TargetID: connector,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// LoadConnectorGrant returns a saved grant, or ok false when none is saved
// (the connector is then blocked).
func (p Passkeys) LoadConnectorGrant(ctx context.Context, user domain.UserID, connector string) (domain.ConnectorGrant, bool, error) {
	tx, err := p.grantTx(ctx, user)
	if err != nil {
		return domain.ConnectorGrant{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	grant, err := scanGrant(tx.QueryRow(ctx, `
		SELECT connector, resource_scope, resource_ids, changes
		FROM identity.connector_grants
		WHERE user_id = $1 AND connector = $2`, user, connector))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ConnectorGrant{}, false, tx.Commit(ctx)
	}
	if err != nil {
		return domain.ConnectorGrant{}, false, mapGrant(err)
	}
	return grant, true, tx.Commit(ctx)
}

type grantRow interface {
	Scan(dest ...any) error
}

func scanGrant(row grantRow) (domain.ConnectorGrant, error) {
	var grant domain.ConnectorGrant
	var scope, changes string
	var ids []string
	if err := row.Scan(&grant.Connector, &scope, &ids, &changes); err != nil {
		return domain.ConnectorGrant{}, err
	}
	if ids == nil {
		ids = []string{}
	}
	grant.Scope = domain.ResourceScope(scope)
	grant.Resources = ids
	grant.Changes = domain.ChangePolicy(changes)
	return grant, nil
}
