package app

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/mail"
)

// AvatarBlobs stores re-encoded user avatar PNG bytes.
type AvatarBlobs interface {
	Put(ctx context.Context, key string, body []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	Remove(ctx context.Context, key string) error
}

// MemberStore is the members tables and the task share rows.
type MemberStore interface {
	passkeyLister
	ListRoles(ctx context.Context, actorTokenHash []byte) ([]domain.MemberRole, error)
	// ListMembers lists the enabled people, with their addresses from the
	// worker for the session tokenHash.
	ListMembers(ctx context.Context, tokenHash []byte) ([]domain.Member, error)
	MemberActor(ctx context.Context, id domain.UserID) (domain.RoleID, string, bool, []string, error)
	MemberTeams(ctx context.Context, id domain.UserID) ([]string, error)
	SharedObjects(ctx context.Context, objectType domain.ObjectType, user domain.UserID, teams []string, role domain.RoleID) ([]ObjectShare, error)
	TaskGrants(ctx context.Context, actorTokenHash []byte, taskID string) ([]TaskGrant, error)
	ReplaceTaskGrants(ctx context.Context, actorTokenHash []byte, taskID string, grants []GrantWrite) error
	ReplaceTaskGrantsTx(ctx context.Context, actorTokenHash []byte, tx pgx.Tx, taskID string, grants []GrantWrite) error
	ChatGrants(ctx context.Context, actorTokenHash []byte, chatID string) ([]TaskGrant, error)
	ReplaceChatGrants(ctx context.Context, actorTokenHash []byte, chatID string, grants []GrantWrite) error
	ReplaceChatGrantsTx(ctx context.Context, actorTokenHash []byte, tx pgx.Tx, chatID string, grants []GrantWrite) error
	FolderGrants(ctx context.Context, actorTokenHash []byte, folderID string) ([]TaskGrant, error)
	ReplaceFolderGrantsTx(ctx context.Context, actorTokenHash []byte, tx pgx.Tx, folderID, visibility, teamID string, grants []GrantWrite) error
	NamesOf(ctx context.Context, actorTokenHash []byte, persons, teams []string) (personNames, teamNames map[string]string, err error)
	RoleSystem(ctx context.Context, id domain.RoleID) (string, error)
	UserByEmail(ctx context.Context, email string) (domain.UserID, bool, error)
	InviteMember(ctx context.Context, actorTokenHash []byte, email, name string, role domain.RoleID, handle, hash []byte, now, expires time.Time) (domain.Member, error)
	RemoveMember(ctx context.Context, actorTokenHash []byte, id domain.UserID, now time.Time, rule func(system string) error) error
	ReplaceMemberLink(ctx context.Context, id domain.UserID, purpose string, hash []byte, expires time.Time, rule func(system string, invited bool) error) error
	// MemberEmail is user's address from the worker, for the session
	// tokenHash whose person manages user.
	MemberEmail(ctx context.Context, tokenHash []byte, user domain.UserID) (string, error)
	SetAvatar(ctx context.Context, actorTokenHash []byte, user domain.UserID, avatarKey string) (oldKey string, err error)
	ClearAvatar(ctx context.Context, actorTokenHash []byte, user domain.UserID) (oldKey string, err error)
	LookupAvatarKey(ctx context.Context, user domain.UserID) (string, error)
}

// Members is who may manage the people in an install.
type Members struct {
	Store MemberStore
	Blobs AvatarBlobs
	Now   func() time.Time
	// Mail emails each invite and recover link. Nil sends nothing; the
	// token text is returned either way so the link can still be copied.
	Mail mail.Sender
	// PublicURL is the browser origin the emailed link opens.
	PublicURL string
	Log       *slog.Logger
	// Worker, when set, replaces invite and recover links, which brain's
	// role cannot write; brain then mails the link it returns.
	Worker AuthWorker
}

func (m Members) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Roles lists the roles an invite may name.
func (m Members) Roles(ctx context.Context, session Session) ([]domain.MemberRole, error) {
	if _, err := m.actor(ctx, session.UserID); err != nil {
		return nil, err
	}
	return m.Store.ListRoles(ctx, session.TokenHash)
}

// List returns the enabled people.
func (m Members) List(ctx context.Context, session Session) ([]domain.Member, error) {
	if _, err := m.actor(ctx, session.UserID); err != nil {
		return nil, err
	}
	return m.Store.ListMembers(ctx, session.TokenHash)
}

// Invite creates or restores a person and returns the invite token text.
func (m Members) Invite(ctx context.Context, session Session, email, name string, role domain.RoleID) (domain.Member, string, error) {
	if err := requireStepUp(ctx, m.Store, session, m.now()); err != nil {
		return domain.Member{}, "", err
	}
	email = strings.TrimSpace(email)
	name = strings.TrimSpace(name)
	if email == "" || !strings.Contains(email, "@") || name == "" || role == (domain.RoleID{}) {
		return domain.Member{}, "", domain.ErrMemberInput
	}
	actor, err := m.actor(ctx, session.UserID)
	if err != nil {
		return domain.Member{}, "", err
	}
	system, err := m.Store.RoleSystem(ctx, role)
	if err != nil {
		return domain.Member{}, "", err
	}
	if err := domain.MayManage(actor, system); err != nil {
		return domain.Member{}, "", err
	}
	text, hash, handle, err := newLink()
	if err != nil {
		return domain.Member{}, "", err
	}
	now := m.now()
	member, err := m.Store.InviteMember(ctx, session.TokenHash, email, name, role, handle, hash, now, now.Add(domain.InviteLifetime))
	if err != nil {
		return domain.Member{}, "", err
	}
	m.send(ctx, "invite", member.ID, member.Email, text)
	return member, text, nil
}

// InviteLink replaces the invite link for someone who has not joined.
func (m Members) InviteLink(ctx context.Context, session Session, target domain.UserID) (string, error) {
	return m.replace(ctx, session, target, "invite")
}

// ResetLink replaces the recover link for someone who has joined.
func (m Members) ResetLink(ctx context.Context, session Session, target domain.UserID) (string, error) {
	return m.replace(ctx, session, target, "recover")
}

// Remove disables a person other than the actor.
func (m Members) Remove(ctx context.Context, session Session, target domain.UserID) error {
	if err := requireStepUp(ctx, m.Store, session, m.now()); err != nil {
		return err
	}
	if session.UserID == target {
		return domain.ErrSelf
	}
	actor, err := m.actor(ctx, session.UserID)
	if err != nil {
		return err
	}
	return m.Store.RemoveMember(ctx, session.TokenHash, target, m.now(), func(system string) error {
		return domain.MayManage(actor, system)
	})
}

// Recover issues a recover link for an enabled person and mails it to the
// address it was given, trimmed. An unknown email and a disabled person are
// the same answer.
func (m Members) Recover(ctx context.Context, email string) (string, error) {
	email = strings.TrimSpace(email)
	id, ok, err := m.Store.UserByEmail(ctx, email)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", domain.ErrNoSuchMember
	}
	text, hash, _, err := newLink()
	if err != nil {
		return "", err
	}
	now := m.now()
	err = m.Store.ReplaceMemberLink(ctx, id, "recover", hash, now.Add(domain.RecoverLifetime), nil)
	if err != nil {
		return "", err
	}
	m.send(ctx, "recover", id, email, text)
	return text, nil
}

func (m Members) replace(ctx context.Context, session Session, target domain.UserID, purpose string) (string, error) {
	if m.Worker != nil {
		text, err := m.Worker.MemberLink(ctx, session.TokenHash, target, purpose)
		if err != nil {
			return "", err
		}
		m.sendTo(ctx, purpose, session, target, text)
		return text, nil
	}
	if err := requireStepUp(ctx, m.Store, session, m.now()); err != nil {
		return "", err
	}
	if session.UserID == target {
		return "", domain.ErrSelf
	}
	actor, err := m.actor(ctx, session.UserID)
	if err != nil {
		return "", err
	}
	text, hash, _, err := newLink()
	if err != nil {
		return "", err
	}
	life, ok := domain.LinkLifetime(purpose)
	if !ok {
		return "", domain.ErrMemberInput
	}
	err = m.Store.ReplaceMemberLink(ctx, target, purpose, hash, m.now().Add(life), func(system string, invited bool) error {
		if err := domain.MayManage(actor, system); err != nil {
			return err
		}
		if purpose == "invite" && !invited {
			return domain.ErrAlreadyJoined
		}
		if purpose == "recover" && invited {
			return domain.ErrNotJoined
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	m.sendTo(ctx, purpose, session, target, text)
	return text, nil
}

// sendTo emails the link to target's stored address, which the worker opens
// for the session whose person manages target.
func (m Members) sendTo(ctx context.Context, purpose string, session Session, id domain.UserID, token string) {
	if m.Mail == nil {
		return
	}
	email, err := m.Store.MemberEmail(ctx, session.TokenHash, id)
	if err != nil {
		m.warn(purpose, id, err)
		return
	}
	m.send(ctx, purpose, id, email, token)
}

// send emails the link. A failed send is logged and never fails the request:
// the caller still returns the token text for copying. The token is never
// logged.
func (m Members) send(ctx context.Context, purpose string, id domain.UserID, email, token string) {
	if m.Mail == nil {
		return
	}
	link := linkURL(m.PublicURL, token)
	var err error
	if purpose == "invite" {
		err = m.Mail.SendInvite(ctx, email, link)
	} else {
		err = m.Mail.SendRecover(ctx, email, link)
	}
	if err != nil {
		m.warn(purpose, id, errors.New(strings.ReplaceAll(err.Error(), token, "[token]")))
	}
}

func (m Members) warn(purpose string, id domain.UserID, err error) {
	if m.Log != nil {
		m.Log.Warn("link email not sent", "purpose", purpose, "member", id.String(), "err", err.Error())
	}
}

// TaskAllow is the task permissions a joined person holds, comma-separated.
// The task writer stores that list on the row and checks it on every call.
func (m Members) TaskAllow(ctx context.Context, id domain.UserID) (string, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return "", err
	}
	var names []string
	for _, permission := range subject.Permissions {
		name := string(permission)
		if strings.HasPrefix(name, "task:") {
			names = append(names, name)
		}
	}
	return strings.Join(names, ","), nil
}

// ArtifactAllow is the artifact permissions a joined person holds, comma-separated.
func (m Members) ArtifactAllow(ctx context.Context, id domain.UserID) (string, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return "", err
	}
	var names []string
	for _, permission := range subject.Permissions {
		name := string(permission)
		if strings.HasPrefix(name, "artifact:") {
			names = append(names, name)
		}
	}
	return strings.Join(names, ","), nil
}

// ChatAllow is the chat permissions a joined person holds, comma-separated.
func (m Members) ChatAllow(ctx context.Context, id domain.UserID) (string, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return "", err
	}
	var names []string
	for _, permission := range subject.Permissions {
		name := string(permission)
		if strings.HasPrefix(name, "chat:") {
			names = append(names, name)
		}
	}
	return strings.Join(names, ","), nil
}

// FolderAllow is the folder permissions a joined person holds, comma-separated.
func (m Members) FolderAllow(ctx context.Context, id domain.UserID) (string, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return "", err
	}
	var names []string
	for _, permission := range subject.Permissions {
		name := string(permission)
		if strings.HasPrefix(name, "folder:") {
			names = append(names, name)
		}
	}
	return strings.Join(names, ","), nil
}

// EffectiveAllow is every permission a joined person holds, comma-separated.
func (m Members) EffectiveAllow(ctx context.Context, id domain.UserID) (string, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return "", err
	}
	var names []string
	for _, permission := range domain.EffectivePermissions(subject) {
		names = append(names, string(permission))
	}
	return strings.Join(names, ","), nil
}

// SettingsAllow is settings:manage when the person holds it, otherwise empty.
func (m Members) SettingsAllow(ctx context.Context, id domain.UserID) (string, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return "", err
	}
	for _, permission := range subject.Permissions {
		if permission == domain.PermSettingsManage {
			return string(domain.PermSettingsManage), nil
		}
	}
	return "", nil
}

// ObjectShare is one row from SharedObjectsSQL.
type ObjectShare struct {
	ObjectID string
	Level    domain.Level
}

// Shares is a joined person's teams and the objects of one type shared with
// them, as Postgres uuid array literals for upmo.teams, upmo.shared_view and
// upmo.shared_edit. Any level can view; only editor can edit.
type Shares struct {
	Teams      string
	SharedView string
	SharedEdit string
}

// ShareAccess loads the person's teams and shares for one object type. The
// object stores write the result into each transaction.
func (m Members) ShareAccess(ctx context.Context, id domain.UserID, objectType domain.ObjectType) (Shares, error) {
	subject, err := m.actor(ctx, id)
	if err != nil {
		return Shares{}, err
	}
	teams, err := m.Store.MemberTeams(ctx, id)
	if err != nil {
		return Shares{}, err
	}
	rows, err := m.Store.SharedObjects(ctx, objectType, id, teams, subject.RoleID)
	if err != nil {
		return Shares{}, err
	}
	var view, edit []string
	for _, row := range rows {
		view = append(view, row.ObjectID)
		if row.Level == domain.LevelEditor {
			edit = append(edit, row.ObjectID)
		}
	}
	return Shares{
		Teams:      domain.UUIDArray(teams),
		SharedView: domain.UUIDArray(view),
		SharedEdit: domain.UUIDArray(edit),
	}, nil
}

// Joined is nil when id is a joined, enabled person, and
// domain.ErrNoSuchMember otherwise.
func (m Members) Joined(ctx context.Context, id domain.UserID) error {
	_, err := m.actor(ctx, id)
	return err
}

// MayManagePerson is nil when the joined, enabled person actor may invite,
// re-link or remove the enabled person target, by target's system role. An
// unknown or disabled target is domain.ErrNoSuchMember.
func (m Members) MayManagePerson(ctx context.Context, actor, target domain.UserID) error {
	subject, err := m.actor(ctx, actor)
	if err != nil {
		return err
	}
	_, system, _, _, err := m.Store.MemberActor(ctx, target)
	if err != nil {
		return err
	}
	return domain.MayManage(subject, system)
}

func (m Members) actor(ctx context.Context, id domain.UserID) (domain.Subject, error) {
	roleID, system, joined, raw, err := m.Store.MemberActor(ctx, id)
	if err != nil {
		return domain.Subject{}, err
	}
	if !joined {
		return domain.Subject{}, domain.ErrNoSuchMember
	}
	permissions, err := permissionsFor(system, raw)
	if err != nil {
		return domain.Subject{}, err
	}
	return domain.Subject{
		Kind:        domain.KindUser,
		UserID:      id,
		RoleID:      roleID,
		Joined:      true,
		Permissions: permissions,
	}, nil
}

func permissionsFor(system string, raw []string) ([]domain.Permission, error) {
	if system != "" {
		return domain.SystemPermissions(domain.Role(system))
	}
	var out []domain.Permission
	for _, name := range raw {
		permission, err := domain.ParsePermission(name)
		if err != nil {
			continue
		}
		out = append(out, permission)
	}
	return out, nil
}

// SetAvatar validates and normalizes raw image bytes into a clean PNG, stores
// the blob under a new UUIDv7 key, atomically updates the caller's avatar_key
// via the identity.avatar_set definer function, and deletes the replaced blob
// after commit. If the DB update fails, the newly written blob is deleted.
func (m Members) SetAvatar(ctx context.Context, session Session, raw []byte) (string, error) {
	if len(session.TokenHash) == 0 || session.UserID == (domain.UserID{}) {
		return "", ErrNotSignedIn
	}
	if m.Blobs == nil {
		return "", errors.New("identity: avatar storage is not configured")
	}
	pngBytes, err := domain.NormalizeAvatar(raw)
	if err != nil {
		return "", err
	}
	newID, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	newKey := newID.String()
	if err := m.Blobs.Put(ctx, newKey, pngBytes); err != nil {
		return "", err
	}
	oldKey, err := m.Store.SetAvatar(ctx, session.TokenHash, session.UserID, newKey)
	if err != nil {
		_ = m.Blobs.Remove(ctx, newKey)
		return "", err
	}
	if oldKey != "" && oldKey != newKey {
		_ = m.Blobs.Remove(ctx, oldKey)
	}
	return *domain.AvatarURL(session.UserID, newKey), nil
}

// RemoveAvatar clears the caller's avatar_key to NULL and removes the stored
// blob after commit.
func (m Members) RemoveAvatar(ctx context.Context, session Session) error {
	if len(session.TokenHash) == 0 || session.UserID == (domain.UserID{}) {
		return ErrNotSignedIn
	}
	oldKey, err := m.Store.ClearAvatar(ctx, session.TokenHash, session.UserID)
	if err != nil {
		return err
	}
	if oldKey != "" && m.Blobs != nil {
		_ = m.Blobs.Remove(ctx, oldKey)
	}
	return nil
}

// ReadAvatar returns the current avatar key and PNG bytes for an active user.
func (m Members) ReadAvatar(ctx context.Context, userID domain.UserID) (string, []byte, error) {
	if userID == (domain.UserID{}) || m.Blobs == nil {
		return "", nil, domain.ErrAvatarNotFound
	}
	key, err := m.Store.LookupAvatarKey(ctx, userID)
	if err != nil || key == "" {
		return "", nil, domain.ErrAvatarNotFound
	}
	data, err := m.Blobs.Get(ctx, key)
	if err != nil {
		return "", nil, err
	}
	return key, data, nil
}

func newLink() (string, []byte, []byte, error) {
	token, text, err := domain.NewToken()
	if err != nil {
		return "", nil, nil, err
	}
	handle := make([]byte, 32)
	if _, err := rand.Read(handle); err != nil {
		return "", nil, nil, err
	}
	return text, domain.Hash(token), handle, nil
}
