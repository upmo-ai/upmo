package app

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/knowledge/domain"
)

// Share is the stored share of one folder: its visibility, the team a team
// visibility names, and the members with the names the server resolved.
type Share struct {
	Visibility string
	TeamID     string
	Members    []ShareMember
}

// ShareMember is one member of a folder share. The owner entry is first.
type ShareMember struct {
	SubjectType string
	SubjectID   string
	Name        string
	Role        string
}

// FolderShare is the folder row behind a share: the owner and the
// visibility with its team.
type FolderShare struct {
	OwnerID    string
	Visibility string
	TeamID     string
}

// ShareBook is the knowledge side of a share. ShareRow answers under row
// security, ErrGone for a folder this person cannot see. SaveShare replaces
// the grants and stores visibility through identity's owner-only definer and
// seals folder.share in one transaction.
type ShareBook interface {
	ShareRow(ctx context.Context, access Access, folderID string) (FolderShare, error)
	SaveShare(ctx context.Context, access Access, folderID, visibility, teamID string, grants []domain.ShareGrant, grantedBy string) error
}

// ShareGrants is the identity side of a folder share. The context owns none
// of this data, so it reads it through this port.
type ShareGrants interface {
	// FolderGrants returns the person and team grants of one folder with the
	// names of their subjects. Role grants are not listed.
	FolderGrants(ctx context.Context, folderID string) ([]ShareMember, error)
	// Names returns the display names of the enabled people in persons and the
	// names of the teams in teams. An id that is no enabled member, or no
	// team, is missing from the answer.
	Names(ctx context.Context, persons, teams []string) (personNames, teamNames map[string]string, err error)
	// TeamsOf returns the ids of the teams the person is on.
	TeamsOf(ctx context.Context, person string) ([]string, error)
}

// ReadShare returns the stored share of one folder: the owner entry first,
// then the person and team grants with names. Anyone who may view the folder
// may read it.
func ReadShare(ctx context.Context, book ShareBook, grants ShareGrants, access Access, folderID string) (Share, error) {
	if err := checkAccess(access); err != nil {
		return Share{}, err
	}
	id, err := uuid.Parse(folderID)
	if err != nil {
		return Share{}, ErrFolder
	}
	folderID = id.String()
	row, err := book.ShareRow(ctx, access, folderID)
	if err != nil {
		return Share{}, err
	}
	return storedShare(ctx, grants, row, folderID)
}

// WriteShare replaces the share of one folder. The update is validated here;
// the owner-only rule is identity's definer, which refuses anyone else inside
// the store's transaction, so a retry with the same body converges.
func WriteShare(ctx context.Context, book ShareBook, grants ShareGrants, access Access, folderID string, update domain.ShareUpdate) (Share, error) {
	if err := checkAccess(access); err != nil {
		return Share{}, err
	}
	id, err := uuid.Parse(folderID)
	if err != nil {
		return Share{}, ErrFolder
	}
	// One spelling of the id, so the per-object lock in the grants write is
	// the same lock whatever the letter case of the URL.
	folderID = id.String()
	row, err := book.ShareRow(ctx, access, folderID)
	if err != nil {
		return Share{}, err
	}
	stored, err := domain.ValidateShare(update, row.OwnerID)
	if err != nil {
		return Share{}, err
	}
	teamID, err := shareTeam(ctx, grants, update, row.OwnerID, stored)
	if err != nil {
		return Share{}, err
	}
	if err := book.SaveShare(ctx, access, folderID, update.Visibility, teamID, stored, access.UserID); err != nil {
		return Share{}, err
	}
	return storedShare(ctx, grants, FolderShare{OwnerID: row.OwnerID, Visibility: update.Visibility, TeamID: teamID}, folderID)
}

// shareTeam validates the people and teams the grants name and resolves the
// visibility team: team visibility needs the named team when there is one,
// else the owner's only team; private and everyone store none.
func shareTeam(ctx context.Context, grants ShareGrants, update domain.ShareUpdate, ownerID string, stored []domain.ShareGrant) (string, error) {
	var persons, teams []string
	for _, grant := range stored {
		if grant.SubjectType == domain.SharePerson {
			persons = append(persons, grant.SubjectID)
		} else {
			teams = append(teams, grant.SubjectID)
		}
	}
	personNames, teamNames, err := grants.Names(ctx, persons, teams)
	if err != nil {
		return "", err
	}
	for _, id := range persons {
		if _, ok := personNames[id]; !ok {
			return "", domain.ShareRefusal{Text: "that person is not a member"}
		}
	}
	for _, id := range teams {
		if _, ok := teamNames[id]; !ok {
			return "", domain.ShareRefusal{Text: "that team does not exist"}
		}
	}
	if update.Visibility != domain.VisibilityTeam {
		return "", nil
	}
	owned, err := grants.TeamsOf(ctx, ownerID)
	if err != nil {
		return "", err
	}
	if update.TeamID != "" {
		// The canonical text, so the same team in capitals still matches.
		id, err := uuid.Parse(update.TeamID)
		if err != nil {
			return "", domain.ShareRefusal{Text: "that team does not exist"}
		}
		if !slices.Contains(owned, id.String()) {
			return "", domain.ShareRefusal{Text: "the owner does not belong to that team"}
		}
		return id.String(), nil
	}
	switch len(owned) {
	case 1:
		return owned[0], nil
	case 0:
		return "", domain.ShareRefusal{Text: "the owner belongs to no team"}
	default:
		return "", domain.ShareRefusal{Text: "the owner belongs to more than one team"}
	}
}

// storedShare assembles the share of one folder: the owner entry first, with
// the name resolved, then the stored grants.
func storedShare(ctx context.Context, grants ShareGrants, row FolderShare, folderID string) (Share, error) {
	members, err := grants.FolderGrants(ctx, folderID)
	if err != nil {
		return Share{}, err
	}
	personNames, _, err := grants.Names(ctx, []string{row.OwnerID}, nil)
	if err != nil {
		return Share{}, err
	}
	name := personNames[row.OwnerID]
	if name == "" {
		name = row.OwnerID
	}
	share := Share{
		Visibility: row.Visibility,
		TeamID:     row.TeamID,
		Members: []ShareMember{{
			SubjectType: domain.SharePerson,
			SubjectID:   row.OwnerID,
			Name:        name,
			Role:        domain.ShareOwner,
		}},
	}
	share.Members = append(share.Members, members...)
	return share, nil
}
