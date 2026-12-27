package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/knowledge/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// ShareRow returns the folder row behind a share under row security. A
// folder this person cannot see is ErrGone.
func (s Store) ShareRow(ctx context.Context, access app.Access, folderID string) (app.FolderShare, error) {
	tx, err := s.begin(ctx, access)
	if err != nil {
		return app.FolderShare{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var row app.FolderShare
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id::text, visibility, COALESCE(visibility_team_id::text, '')
		FROM knowledge.folders
		WHERE id = $1::uuid`, folderID).Scan(&row.OwnerID, &row.Visibility, &row.TeamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.FolderShare{}, app.ErrGone
	}
	if err != nil {
		return app.FolderShare{}, fmt.Errorf("knowledge: share row: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return app.FolderShare{}, err
	}
	return row, nil
}

// SaveShare locks the folder row, replaces the identity.shares rows and the
// visibility through identity.share_set, which refuses anyone but the owner
// (42501), and seals folder.share in one transaction.
func (s Store) SaveShare(ctx context.Context, access app.Access, folderID, visibility, teamID string, grants []domain.ShareGrant, grantedBy string) error {
	if s.ReplaceFolderGrants == nil {
		return fmt.Errorf("knowledge: save share: grants not wired")
	}
	tx, err := s.begin(ctx, access)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The lock passes only the edit policy, so a viewer stops here: 403 when
	// the folder is visible, 404 when it is not.
	var priorVisibility, priorTeam string
	err = tx.QueryRow(ctx, `
		SELECT visibility, COALESCE(visibility_team_id::text, '')
		FROM knowledge.folders
		WHERE id = $1::uuid
		FOR NO KEY UPDATE`, folderID).Scan(&priorVisibility, &priorTeam)
	if errors.Is(err, pgx.ErrNoRows) {
		var visible bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM knowledge.folders WHERE id = $1::uuid)`, folderID).Scan(&visible); err != nil {
			return fmt.Errorf("knowledge: share visible: %w", err)
		}
		if visible {
			return app.ErrAccess
		}
		return app.ErrGone
	}
	if err != nil {
		return fmt.Errorf("knowledge: lock share: %w", err)
	}
	grantsBefore, err := readFolderShareGrants(ctx, tx, folderID)
	if err != nil {
		return err
	}
	if err := s.ReplaceFolderGrants(ctx, tx, folderID, visibility, teamID, grants, grantedBy); err != nil {
		return shareRefused(err)
	}
	changes := audit.Changes{
		Fields: []string{"grants"},
		Values: map[string]audit.Change{"grants": {From: folderShareGrants(grantsBefore), To: folderShareGrants(grants)}},
	}
	if priorVisibility != visibility || priorTeam != teamID {
		changes.Fields = append(changes.Fields, "visibility")
		changes.Values["visibility"] = audit.Change{From: priorVisibility, To: visibility}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:   audit.FolderShare,
		Outcome:  audit.Success,
		TargetID: folderID,
		Changes:  changes,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// shareRefused maps the definer's refusals: 42501 is not the owner, and a bad
// visibility, team or grantee is a refused share, never a server error.
func shareRefused(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "22023", "P0002", "23514":
			return domain.ShareRefusal{Text: "the share was refused"}
		}
	}
	return denied(err)
}

func readFolderShareGrants(ctx context.Context, tx pgx.Tx, folderID string) ([]domain.ShareGrant, error) {
	rows, err := tx.Query(ctx, `
		SELECT CASE WHEN share.user_id IS NOT NULL THEN 'person' ELSE 'team' END,
		       COALESCE(share.user_id::text, share.team_id::text),
		       share.level
		FROM identity.shares AS share
		WHERE share.object_type = 'folder'
		  AND share.object_id = $1::uuid
		  AND share.grantee_role_id IS NULL
		ORDER BY share.id`, folderID)
	if err != nil {
		return nil, fmt.Errorf("knowledge: read share grants: %w", err)
	}
	defer rows.Close()
	var out []domain.ShareGrant
	for rows.Next() {
		var grant domain.ShareGrant
		if err := rows.Scan(&grant.SubjectType, &grant.SubjectID, &grant.Role); err != nil {
			return nil, err
		}
		out = append(out, grant)
	}
	return out, rows.Err()
}

// folderShareGrants is the audit form of the grants: ids and levels, no names.
func folderShareGrants(grants []domain.ShareGrant) []map[string]string {
	out := make([]map[string]string, 0, len(grants))
	for _, grant := range grants {
		out = append(out, map[string]string{
			"subject_type": grant.SubjectType,
			"subject_id":   grant.SubjectID,
			"level":        grant.Role,
		})
	}
	return out
}
