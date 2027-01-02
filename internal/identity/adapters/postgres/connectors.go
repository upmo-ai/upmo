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
// read sees only that person's rows.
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
		SELECT connector, resource_scope, resource_ids, changes, reads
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

// CreateConnectorGrant adds the session person's grant and records the
// connector_grant.set event, with the resource scope and the change policy as
// its safe values, in the same transaction. A saved grant is never
// overwritten: it returns domain.ErrGrantExists and writes nothing.
func (p Passkeys) CreateConnectorGrant(ctx context.Context, actorTokenHash []byte, grant domain.ConnectorGrant) error {
	return p.saveConnectorGrant(ctx, actorTokenHash, grant, false)
}

// EditConnectorGrant changes the session person's saved grant and records the
// connector_grant.set event in the same transaction. A missing grant returns
// domain.ErrGrantMissing and writes nothing; equal values record no event.
func (p Passkeys) EditConnectorGrant(ctx context.Context, actorTokenHash []byte, grant domain.ConnectorGrant) error {
	return p.saveConnectorGrant(ctx, actorTokenHash, grant, true)
}

func (p Passkeys) saveConnectorGrant(ctx context.Context, actorTokenHash []byte, grant domain.ConnectorGrant, edit bool) error {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ids := grantIDs(grant)
	var written bool
	var scope, changes *string
	var oldIDs []string
	err = tx.QueryRow(ctx, `SELECT * FROM identity.connector_grant_save($1, $2, $3, $4, $5, $6)`,
		actorTokenHash, grant.Connector, string(grant.Scope), ids, string(grant.Changes), edit).Scan(&written, &scope, &oldIDs, &changes)
	if err != nil {
		return mapGrant(err)
	}
	switch {
	case !written && edit:
		return domain.ErrGrantMissing
	case !written:
		return domain.ErrGrantExists
	case edit && *scope == string(grant.Scope) && *changes == string(grant.Changes) && slices.Equal(oldIDs, ids):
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

// SaveConnectorRules sets the read and change rule of the session person's
// saved grant and records the connector_grant.set event in the same
// transaction; a nil rule keeps the stored one. A missing grant returns
// domain.ErrGrantMissing and writes nothing; equal values record no event.
func (p Passkeys) SaveConnectorRules(ctx context.Context, actorTokenHash []byte, connector string, reads, changes *domain.ChangePolicy) (domain.ChangePolicy, domain.ChangePolicy, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var written bool
	var oldReads, oldChanges, newReads, newChanges *string
	err = tx.QueryRow(ctx, `SELECT * FROM identity.connector_rules_save($1, $2, $3, $4)`,
		actorTokenHash, connector, policyText(reads), policyText(changes)).Scan(&written, &oldReads, &oldChanges, &newReads, &newChanges)
	if err != nil {
		return "", "", mapGrant(err)
	}
	if !written {
		return "", "", domain.ErrGrantMissing
	}
	if *oldReads == *newReads && *oldChanges == *newChanges {
		if err := tx.Commit(ctx); err != nil {
			return "", "", err
		}
		audit.NoChange(ctx)
		return domain.ChangePolicy(*newReads), domain.ChangePolicy(*newChanges), nil
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.ConnectorGrantSet,
		Outcome:  audit.Success,
		TargetID: connector,
		Changes: audit.Changes{
			Values: map[string]audit.Change{
				"reads":   {To: *newReads},
				"changes": {To: *newChanges},
			},
		},
	}); err != nil {
		return "", "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", err
	}
	return domain.ChangePolicy(*newReads), domain.ChangePolicy(*newChanges), nil
}

// policyText is a rule as a query argument; nil is NULL, which keeps the
// stored rule.
func policyText(policy *domain.ChangePolicy) *string {
	if policy == nil {
		return nil
	}
	text := string(*policy)
	return &text
}

// DeleteConnectorGrant removes the session person's saved grant and records
// the connector_grant.remove event in the same transaction. Missing is not an
// error, and the answer stays 204; with no grant saved nothing changed, so
// nothing is recorded.
func (p Passkeys) DeleteConnectorGrant(ctx context.Context, actorTokenHash []byte, connector string) error {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var removed bool
	if err := tx.QueryRow(ctx, `SELECT identity.connector_grant_delete($1, $2)`, actorTokenHash, connector).Scan(&removed); err != nil {
		return mapGrant(err)
	}
	if !removed {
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
		SELECT connector, resource_scope, resource_ids, changes, reads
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
	var scope, changes, reads string
	var ids []string
	if err := row.Scan(&grant.Connector, &scope, &ids, &changes, &reads); err != nil {
		return domain.ConnectorGrant{}, err
	}
	if ids == nil {
		ids = []string{}
	}
	grant.Scope = domain.ResourceScope(scope)
	grant.Resources = ids
	grant.Changes = domain.ChangePolicy(changes)
	grant.Reads = domain.ChangePolicy(reads)
	return grant, nil
}
