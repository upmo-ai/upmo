package brain

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/knowledge"
)

// folderGrants is the identity side of a folder share. The knowledge context
// owns the port and identity owns the rows, so brain joins them.
type folderGrants struct {
	members identity.MemberService
}

var _ knowledge.ShareGrants = folderGrants{}

func (g folderGrants) FolderGrants(ctx context.Context, folderID string) ([]knowledge.ShareMember, error) {
	hash, err := actorTokenHash(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := g.members.FolderGrants(ctx, hash, folderID)
	if err != nil {
		return nil, err
	}
	out := make([]knowledge.ShareMember, 0, len(rows))
	for _, row := range rows {
		out = append(out, knowledge.ShareMember{
			SubjectType: row.SubjectType,
			SubjectID:   row.SubjectID,
			Name:        row.Name,
			Role:        row.Level,
		})
	}
	return out, nil
}

// ReplaceFolderGrantsTx writes the grants and the visibility through the
// owner-only definer on the knowledge store's transaction.
func (g folderGrants) ReplaceFolderGrantsTx(ctx context.Context, tx pgx.Tx, folderID, visibility, teamID string, grants []knowledge.ShareGrant, grantedBy string) error {
	hash, err := grantorTokenHash(ctx, grantedBy)
	if err != nil {
		return err
	}
	writes := make([]identity.GrantWrite, 0, len(grants))
	for _, grant := range grants {
		writes = append(writes, identity.GrantWrite{
			SubjectType: grant.SubjectType,
			SubjectID:   grant.SubjectID,
			Level:       grant.Role,
		})
	}
	return g.members.ReplaceFolderGrantsTx(ctx, hash, tx, folderID, visibility, teamID, writes)
}

func (g folderGrants) Names(ctx context.Context, persons, teams []string) (map[string]string, map[string]string, error) {
	hash, err := actorTokenHash(ctx)
	if err != nil {
		return nil, nil, err
	}
	return g.members.NamesOf(ctx, hash, persons, teams)
}

func (g folderGrants) TeamsOf(ctx context.Context, person string) ([]string, error) {
	id, err := identity.ParseUserID(person)
	if err != nil {
		return nil, err
	}
	return g.members.TeamsOf(ctx, id)
}
