package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// SeedEmbeddingModel fills the empty workspace setting from the first usable
// house hop of the route Store.ByName would pick. A concurrent worker can win the conditional update;
// only that worker records the matching audit event.
func SeedEmbeddingModel(ctx context.Context, owner *pgxpool.Pool, route string, embeds func(adapter, baseURL string) bool) (bool, error) {
	tx, err := owner.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		WITH r AS (
			SELECT id, capability FROM gateway.routes
			WHERE name = $1 AND (installed OR visibility <> 'private')
			ORDER BY installed DESC, (visibility <> 'private') DESC, id
			LIMIT 1
		)
		SELECT a.id::text, a.adapter, a.base_url, l.model
		FROM r
		JOIN gateway.route_links AS l ON l.route_id = r.id
		JOIN gateway.provider_accounts AS a ON a.id = l.provider_account_id
		WHERE r.capability = 'embed'
		  AND a.house AND a.enabled
		  AND NOT EXISTS (
			SELECT 1 FROM gateway.provider_models AS pm
			WHERE pm.account_id = a.id AND pm.model = l.model AND pm.retired
		  )
		ORDER BY l.position`, route)
	if err != nil {
		return false, fmt.Errorf("gateway: seed embedding route: %w", err)
	}
	defer rows.Close()
	var account, model string
	for rows.Next() {
		var adapter, baseURL, candidate string
		if err := rows.Scan(&account, &adapter, &baseURL, &candidate); err != nil {
			return false, err
		}
		if embeds(adapter, baseURL) {
			model = candidate
			break
		}
	}
	// The update below runs on the same connection.
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if model == "" {
		return false, tx.Commit(ctx)
	}
	var changed bool
	err = tx.QueryRow(ctx, `
		UPDATE identity.workspace
		SET embed_account_id = $1::uuid, embed_model = $2
		WHERE id AND embed_account_id IS NULL AND embed_model = ''
		RETURNING true`, account, model).Scan(&changed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if !changed {
		return false, tx.Commit(ctx)
	}
	if err := audit.Record(audit.WithRunner(ctx, audit.CredentialService), tx, audit.Event{
		Action: audit.EmbeddingUpdate, Outcome: audit.Success, TargetID: "workspace",
		Changes: audit.Changes{Values: map[string]audit.Change{
			"account_id": {From: nil, To: account}, "model": {From: nil, To: model},
		}},
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
