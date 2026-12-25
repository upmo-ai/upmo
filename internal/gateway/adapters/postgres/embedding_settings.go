package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// EmbeddingSettings stores the workspace embedding setting under row security.
type EmbeddingSettings struct {
	Pool     *pgxpool.Pool
	CanEmbed func(adapter, baseURL string) bool
}

var _ app.EmbeddingSettingsStore = EmbeddingSettings{}

func (s EmbeddingSettings) begin(ctx context.Context, who app.Caller) (pgx.Tx, error) {
	return (Providers{Pool: s.Pool}).begin(ctx, who)
}

func (s EmbeddingSettings) EmbeddingSetting(ctx context.Context, who app.Caller) (app.EmbeddingSetting, error) {
	tx, err := s.begin(ctx, who)
	if err != nil {
		return app.EmbeddingSetting{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	setting, err := s.setting(ctx, tx, who.MayManage())
	if err != nil {
		return app.EmbeddingSetting{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.EmbeddingSetting{}, err
	}
	return setting, nil
}

func (s EmbeddingSettings) setting(ctx context.Context, q querier, includeRun bool) (app.EmbeddingSetting, error) {
	var accountID, model string
	if err := q.QueryRow(ctx, `SELECT COALESCE(account_id::text, ''), model FROM identity.embedding_model()`).Scan(&accountID, &model); err != nil {
		return app.EmbeddingSetting{}, err
	}
	out := app.EmbeddingSetting{Model: model, CanChange: includeRun}
	if accountID != "" {
		account, err := embeddingAccount(ctx, q, accountID)
		if err == nil {
			out.Account = &account
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return app.EmbeddingSetting{}, err
		}
	}
	if !includeRun {
		return out, nil
	}
	var row struct {
		State, AccountID, Model, Error string
		Total, Done                    int64
		StartedAt                      time.Time
		FinishedAt                     *time.Time
	}
	err := q.QueryRow(ctx, `SELECT state, account_id::text, model, total, done, error, started_at, finished_at FROM gateway.embedding_reindex WHERE id`).Scan(&row.State, &row.AccountID, &row.Model, &row.Total, &row.Done, &row.Error, &row.StartedAt, &row.FinishedAt)
	if err == nil {
		out.Reindex = map[string]any{"state": row.State, "account_id": row.AccountID, "model": row.Model, "total": row.Total, "done": row.Done, "error": row.Error, "started_at": row.StartedAt, "finished_at": row.FinishedAt}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return app.EmbeddingSetting{}, err
	}
	return out, nil
}

func embeddingAccount(ctx context.Context, q querier, id string) (app.EmbeddingAccount, error) {
	var account app.EmbeddingAccount
	err := q.QueryRow(ctx, `SELECT id::text, name, house, plan_kind, adapter, base_url FROM gateway.provider_accounts WHERE id = $1::uuid`, id).Scan(&account.ID, &account.Label, &account.House, &account.PlanKind, &account.Adapter, &account.BaseURL)
	return account, err
}

func (s EmbeddingSettings) EmbeddingRunning(ctx context.Context, who app.Caller) (bool, error) {
	tx, err := s.begin(ctx, who)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var running bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gateway.embedding_reindex WHERE id AND state = 'running')`).Scan(&running)
	return running, err
}

func (s EmbeddingSettings) EmbeddingCandidate(ctx context.Context, who app.Caller, in app.EmbeddingInput) (app.EmbeddingAccount, error) {
	tx, err := s.begin(ctx, who)
	if err != nil {
		return app.EmbeddingAccount{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return s.candidate(ctx, tx, in)
}

func (s EmbeddingSettings) candidate(ctx context.Context, q querier, in app.EmbeddingInput) (app.EmbeddingAccount, error) {
	var account app.EmbeddingAccount
	var adapter, baseURL string
	err := q.QueryRow(ctx, `
		SELECT id::text, name, house, plan_kind, adapter, base_url
		FROM gateway.provider_accounts AS a
		WHERE a.id = $1::uuid AND a.enabled AND (a.house OR a.visibility = 'everyone')
		  AND NOT EXISTS (SELECT 1 FROM gateway.provider_models AS pm WHERE pm.account_id = a.id AND pm.model = $2 AND pm.retired)`, in.AccountID, in.Model).Scan(&account.ID, &account.Label, &account.House, &account.PlanKind, &adapter, &baseURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.EmbeddingAccount{}, app.ErrEmbeddingAccount
	}
	if err != nil {
		return app.EmbeddingAccount{}, err
	}
	if s.CanEmbed == nil || !s.CanEmbed(adapter, baseURL) {
		return app.EmbeddingAccount{}, app.ErrEmbeddingAccount
	}
	account.Adapter = adapter
	account.BaseURL = baseURL
	return account, nil
}

func (s EmbeddingSettings) EmbeddingEstimate(ctx context.Context, who app.Caller, in app.EmbeddingInput) (app.EmbeddingEstimate, error) {
	tx, err := s.begin(ctx, who)
	if err != nil {
		return app.EmbeddingEstimate{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	account, err := s.candidate(ctx, tx, in)
	if err != nil {
		return app.EmbeddingEstimate{}, err
	}
	var out app.EmbeddingEstimate
	out.Account = account
	if err := tx.QueryRow(ctx, `SELECT chunks, facts, bytes FROM gateway.embedding_reindex_size()`).Scan(&out.Chunks, &out.Facts, &out.Bytes); err != nil {
		return app.EmbeddingEstimate{}, err
	}
	out.Pricing, err = (Store{Pool: s.Pool}).lookupCallPricing(ctx, tx, in.AccountID, domain.PricingVendor(domain.Account{Adapter: account.Adapter, BaseURL: account.BaseURL}), in.Model)
	if err != nil {
		return app.EmbeddingEstimate{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return app.EmbeddingEstimate{}, err
	}
	return out, nil
}

func (s EmbeddingSettings) StartEmbeddingReindex(ctx context.Context, who app.Caller, in app.EmbeddingInput) error {
	tx, err := s.begin(ctx, who)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.candidate(ctx, tx, in); err != nil {
		return err
	}
	var beforeAccount, beforeModel string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(account_id::text, ''), model FROM identity.embedding_model()`).Scan(&beforeAccount, &beforeModel); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT gateway.start_embedding_reindex($1::uuid, $2)`, in.AccountID, in.Model); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.ConstraintName {
			case "embedding_reindex_running":
				return app.ErrEmbeddingRunning
			case "embedding_reindex_account":
				return app.ErrEmbeddingAccount
			}
		}
		return err
	}
	fromAccount := any(beforeAccount)
	if beforeAccount == "" {
		fromAccount = nil
	}
	fromModel := any(beforeModel)
	if beforeModel == "" {
		fromModel = nil
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.EmbeddingUpdate, Outcome: audit.Success, TargetID: "workspace", Changes: audit.Changes{Values: map[string]audit.Change{"account_id": {From: fromAccount, To: in.AccountID}, "model": {From: fromModel, To: in.Model}}}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
