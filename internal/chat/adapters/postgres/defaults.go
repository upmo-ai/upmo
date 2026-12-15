package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// defaultRole is the one role a saved default has today.
const defaultRole = "chat"

// ChatDefault reads the person's own saved chat default under row security.
// nil with no error means none is saved.
func (s Store) ChatDefault(ctx context.Context, access app.Access) (*domain.PersonalDefault, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var routeID, accountID, modelID *string
	err = tx.QueryRow(ctx, `
		SELECT route_id::text, account_id::text, model_id
		FROM chat.defaults
		WHERE user_id = $1::uuid AND role = $2`, access.UserID, defaultRole).Scan(&routeID, &accountID, &modelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, tx.Commit(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := &domain.PersonalDefault{}
	if routeID != nil {
		out.RouteID = *routeID
	}
	if accountID != nil {
		out.AccountID = *accountID
	}
	if modelID != nil {
		out.ModelID = *modelID
	}
	return out, tx.Commit(ctx)
}

// SetChatDefault replaces the person's own chat default with choice, which is
// a route id, or an account and a model, already checked. The change and its
// audit event commit together; the same value again records no change.
func (s Store) SetChatDefault(ctx context.Context, access app.Access, choice domain.PersonalDefault) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var changed bool
	err = tx.QueryRow(ctx, `
		INSERT INTO chat.defaults AS d (user_id, role, route_id, account_id, model_id)
		VALUES ($1::uuid, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, NULLIF($5, ''))
		ON CONFLICT (user_id, role) DO UPDATE
		SET route_id = EXCLUDED.route_id, account_id = EXCLUDED.account_id, model_id = EXCLUDED.model_id
		WHERE (d.route_id, d.account_id, d.model_id) IS DISTINCT FROM (EXCLUDED.route_id, EXCLUDED.account_id, EXCLUDED.model_id)
		RETURNING true`,
		access.UserID, defaultRole, choice.RouteID, choice.AccountID, choice.ModelID).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		audit.NoChange(ctx)
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	fields := []string{"role"}
	values := map[string]audit.Change{"role": {To: defaultRole}}
	if choice.RouteID != "" {
		fields = append(fields, "route_id")
		values["route_id"] = audit.Change{To: choice.RouteID}
	} else {
		fields = append(fields, "account_id", "model_id")
		values["account_id"] = audit.Change{To: choice.AccountID}
		values["model_id"] = audit.Change{To: choice.ModelID}
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.ChatDefaultSet, Outcome: audit.Success, TargetID: access.UserID, Changes: audit.Changes{Fields: fields, Values: values}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ClearChatDefault removes the person's own chat default. With no row saved
// it records no change.
func (s Store) ClearChatDefault(ctx context.Context, access app.Access) error {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `DELETE FROM chat.defaults WHERE user_id = $1::uuid AND role = $2`, access.UserID, defaultRole)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		audit.NoChange(ctx)
		return tx.Commit(ctx)
	}
	if err := audit.Record(ctx, tx, audit.Event{Action: audit.ChatDefaultClear, Outcome: audit.Success, TargetID: access.UserID, Changes: audit.Changes{Fields: []string{"role"}, Values: map[string]audit.Change{"role": {To: defaultRole}}}}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
