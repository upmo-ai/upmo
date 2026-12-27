package app

import (
	"context"
	"time"

	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

// AuthWorker is the worker's side of every write that proves who someone
// is: it mints sessions, freshens step-ups, saves WebAuthn challenges and
// replaces member links, each after it checks the proof itself. Brain's
// role holds no grant for those writes, so brain sets this on its use cases
// and they hand each such call to the worker. A session is named by the
// hash of its token.
type AuthWorker interface {
	PasswordSignIn(ctx context.Context, email, password, ip, agent string) (token string, offer bool, retry time.Duration, err error)
	PasswordStepUp(ctx context.Context, tokenHash []byte, email, password, ip string) (retry time.Duration, err error)
	BeginSignIn(ctx context.Context) (cookie string, options []byte, err error)
	FinishSignIn(ctx context.Context, cookie string, body []byte, agent string) (token string, err error)
	BeginLink(ctx context.Context, link string) (cookie string, options []byte, err error)
	FinishLink(ctx context.Context, cookie, link string, body []byte, agent string) (token string, err error)
	RedeemSSOLink(ctx context.Context, link, activeCookie, agent string) (token string, refreshed bool, err error)
	BeginStepUp(ctx context.Context, tokenHash []byte) (cookie string, options []byte, err error)
	FinishStepUp(ctx context.Context, tokenHash []byte, cookie string, body []byte) error
	BeginAdd(ctx context.Context, tokenHash []byte) (cookie string, options []byte, err error)
	FinishAdd(ctx context.Context, tokenHash []byte, cookie string, body []byte) error
	MemberLink(ctx context.Context, tokenHash []byte, target domain.UserID, purpose string) (link string, err error)
}

// Auth is the worker's AuthWorker: the use cases on the owner pool, none
// with a Worker of its own. Every call that acts for a session finds it
// live first and names it as the actor; a passkey add and a member link
// also need its step-up.
type Auth struct {
	Sessions  Service
	Passkeys  Passkeys
	Passwords Passwords
	Members   Members
}

var _ AuthWorker = Auth{}

func (a Auth) PasswordSignIn(ctx context.Context, email, password, ip, agent string) (string, bool, time.Duration, error) {
	return a.Passwords.SignIn(ctx, email, password, ip, agent)
}

func (a Auth) PasswordStepUp(ctx context.Context, tokenHash []byte, email, password, ip string) (time.Duration, error) {
	session, err := a.live(ctx, tokenHash)
	if err != nil {
		return 0, err
	}
	return a.Passwords.Verify(ctx, session.UserID, session.ID, tokenHash, email, password, ip)
}

func (a Auth) BeginSignIn(ctx context.Context) (string, []byte, error) {
	return a.Passkeys.BeginSignIn(ctx)
}

func (a Auth) FinishSignIn(ctx context.Context, cookie string, body []byte, agent string) (string, error) {
	return a.Passkeys.FinishSignIn(ctx, cookie, body, agent)
}

func (a Auth) BeginLink(ctx context.Context, link string) (string, []byte, error) {
	return a.Passkeys.BeginLink(ctx, link)
}

func (a Auth) FinishLink(ctx context.Context, cookie, link string, body []byte, agent string) (string, error) {
	return a.Passkeys.FinishLink(ctx, cookie, link, body, agent)
}

func (a Auth) RedeemSSOLink(ctx context.Context, link, activeCookie, agent string) (string, bool, error) {
	return a.Passkeys.RedeemSSOLink(ctx, link, activeCookie, agent)
}

func (a Auth) BeginStepUp(ctx context.Context, tokenHash []byte) (string, []byte, error) {
	session, err := a.live(ctx, tokenHash)
	if err != nil {
		return "", nil, err
	}
	return a.Passkeys.BeginStepUp(ctx, session.UserID, tokenHash)
}

func (a Auth) FinishStepUp(ctx context.Context, tokenHash []byte, cookie string, body []byte) error {
	session, err := a.live(ctx, tokenHash)
	if err != nil {
		return err
	}
	return a.Passkeys.FinishStepUp(ctx, session.UserID, session.ID, tokenHash, cookie, body)
}

func (a Auth) BeginAdd(ctx context.Context, tokenHash []byte) (string, []byte, error) {
	session, err := a.stepped(ctx, tokenHash)
	if err != nil {
		return "", nil, err
	}
	return a.Passkeys.BeginAdd(ctx, session.UserID, tokenHash)
}

// FinishAdd checks the session again: it may have ended or gone stale since
// its options were issued.
func (a Auth) FinishAdd(ctx context.Context, tokenHash []byte, cookie string, body []byte) error {
	session, err := a.stepped(ctx, tokenHash)
	if err != nil {
		return err
	}
	return a.Passkeys.FinishAdd(ctx, session.UserID, session.ID, tokenHash, cookie, body)
}

// MemberLink replaces target's invite or recover link; Members checks the
// step-up and, under the person's row lock, that the actor may manage them.
func (a Auth) MemberLink(ctx context.Context, tokenHash []byte, target domain.UserID, purpose string) (string, error) {
	session, err := a.live(ctx, tokenHash)
	if err != nil {
		return "", err
	}
	switch purpose {
	case "invite":
		return a.Members.InviteLink(ctx, session, target)
	case "recover":
		return a.Members.ResetLink(ctx, session, target)
	}
	return "", domain.ErrMemberInput
}

// live is the unexpired session behind tokenHash, named as the actor of the
// events the call records.
func (a Auth) live(ctx context.Context, tokenHash []byte) (Session, error) {
	session, err := a.Sessions.Live(ctx, tokenHash)
	if err != nil {
		return Session{}, err
	}
	audit.WithActor(ctx, audit.Actor{
		Type:           "user",
		ID:             session.UserID.String(),
		RoleID:         session.RoleID,
		CredentialType: "session",
		CredentialID:   session.ID,
	})
	return session, nil
}

// stepped is live, and ErrStale unless the session may make a sensitive
// change.
func (a Auth) stepped(ctx context.Context, tokenHash []byte) (Session, error) {
	session, err := a.live(ctx, tokenHash)
	if err != nil {
		return Session{}, err
	}
	if err := requireStepUp(ctx, a.Passkeys.Store, session, a.Passkeys.now()); err != nil {
		return Session{}, err
	}
	return session, nil
}
