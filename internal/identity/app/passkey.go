package app

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"time"

	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/audit"
)

var (
	// ErrInvalidLink is the one answer for an unknown, used, expired or disabled link.
	ErrInvalidLink = errors.New("identity: invalid link")
	// ErrStale is a sensitive change without a passkey step-up.
	ErrStale = errors.New("identity: sign in again")
	// ErrLastPasskey refuses removal of the only way to sign in.
	ErrLastPasskey = domain.ErrLastPasskey
	// ErrChallenge is a missing, used or expired challenge.
	ErrChallenge = errors.New("identity: challenge")
	// ErrNoPasskey is a step-up asked for an account that has no passkey.
	ErrNoPasskey = errors.New("identity: no passkey")
	// ErrExists refuses a second bootstrap.
	ErrExists = errors.New("identity: someone already exists")
)

// Ceremonies is the WebAuthn relying party.
type Ceremonies interface {
	BeginDiscoverable(allow [][]byte) (options, session []byte, err error)
	FinishDiscoverable(session, body []byte, lookup func(credentialID, userHandle []byte) (domain.Account, error)) (domain.Account, domain.Credential, error)
	BeginRegistration(account domain.Account) (options, session []byte, err error)
	FinishRegistration(account domain.Account, session, body []byte) (domain.Credential, error)
}

// PassStore is the passkey tables.
type PassStore interface {
	SweepChallenges(ctx context.Context, now time.Time) error
	SweepLinks(ctx context.Context, now time.Time) error
	SaveChallenge(ctx context.Context, hash, session []byte, purpose string, user *domain.UserID, expires time.Time) error
	TakeChallenge(ctx context.Context, hash []byte, now time.Time) (session []byte, purpose string, user domain.UserID, ok bool, err error)
	InsertLink(ctx context.Context, hash []byte, user domain.UserID, purpose string, expires time.Time) error
	FindLink(ctx context.Context, hash []byte, now time.Time) (user domain.UserID, purpose string, ok bool, err error)
	SpendLink(ctx context.Context, hash []byte, now time.Time) error
	Handle(ctx context.Context, user domain.UserID, fresh []byte) ([]byte, error)
	// Account is the person's WebAuthn account with no Name.
	Account(ctx context.Context, user domain.UserID) (domain.Account, error)
	// OwnEmail and LinkEmail are the address registration start names the
	// passkey with, from the worker for a live session or an unspent link.
	OwnEmail(ctx context.Context, tokenHash []byte) (string, error)
	LinkEmail(ctx context.Context, linkHash []byte) (string, error)
	AccountByCredential(ctx context.Context, credentialID, userHandle []byte) (domain.Account, error)
	AddPasskey(ctx context.Context, user domain.UserID, keep string, actorTokenHash []byte, item domain.Credential, name string, now time.Time) (string, error)
	RedeemLink(ctx context.Context, user domain.UserID, linkHash []byte, credential domain.Credential, name string, now time.Time) error
	TouchPasskey(ctx context.Context, challengeHash, credentialID []byte, count uint32, now time.Time) error
	Join(ctx context.Context, user domain.UserID, now time.Time) error
	Take(ctx context.Context, key string, now time.Time, burst, perSecond float64) (bool, time.Duration, error)
	UserByEmail(ctx context.Context, email string) (domain.UserID, bool, error)
	Bootstrap(ctx context.Context, email, name string, hash []byte, now, expires time.Time) (domain.UserID, error)
	SignInPolicy(ctx context.Context, user domain.UserID) (ssoRequired bool, roleKey string, err error)
	ListPasskeys(ctx context.Context, user domain.UserID) ([]PasskeyRecord, error)
	RenamePasskey(ctx context.Context, actorTokenHash []byte, id, name string) error
	RemovePasskey(ctx context.Context, user domain.UserID, keep string, actorTokenHash []byte, id string) ([]byte, error)
}

// PasskeyRecord is one passkey a person can see.
type PasskeyRecord struct {
	ID           string
	Name         string
	CredentialID []byte
	Added        time.Time
	LastUsed     *time.Time
}

// Passkeys runs sign-in, links and passkey changes.
type Passkeys struct {
	Sessions  Service
	Store     PassStore
	Ceremony  Ceremonies
	Now       func() time.Time
	Log       *slog.Logger
	PublicURL string
	// Worker, when set, runs every ceremony that saves a challenge, opens a
	// session or freshens one; brain sets it and the worker does not.
	Worker AuthWorker
}

func (p Passkeys) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// BeginSignIn starts a discoverable passkey sign-in. The cookie text is new.
func (p Passkeys) BeginSignIn(ctx context.Context) (cookie string, options []byte, err error) {
	if p.Worker != nil {
		return p.Worker.BeginSignIn(ctx)
	}
	return p.begin(ctx, "sign-in", nil, "")
}

// FinishSignIn opens a session when the passkey checks out.
func (p Passkeys) FinishSignIn(ctx context.Context, cookie string, body []byte, agent string) (text string, err error) {
	if p.Worker != nil {
		return p.Worker.FinishSignIn(ctx, cookie, body, agent)
	}
	challengeHash, session, _, _, err := p.take(ctx, cookie, "sign-in")
	if err != nil {
		audit.Annotate(ctx, audit.Event{Reason: "bad_credential"})
		return "", err
	}
	account, credential, err := p.Ceremony.FinishDiscoverable(session, body, func(credentialID, userHandle []byte) (domain.Account, error) {
		return p.Store.AccountByCredential(ctx, credentialID, userHandle)
	})
	if err != nil {
		p.annotateAttempt(ctx, err)
		return "", err
	}
	if err := checkSSOSignIn(ctx, p.Store, account.ID, false); err != nil {
		return "", err
	}
	p.noteClone(credential)
	if err := p.Store.TouchPasskey(ctx, challengeHash, credential.ID, credential.SignCount, p.now()); err != nil {
		return "", err
	}
	text, _, err = p.Sessions.Start(ctx, account.ID, "passkey", agent)
	return text, err
}

// BeginLink starts passkey registration for a one-time link.
func (p Passkeys) BeginLink(ctx context.Context, token string) (cookie string, options []byte, err error) {
	if p.Worker != nil {
		return p.Worker.BeginLink(ctx, token)
	}
	raw, err := domain.ParseLinkToken(token)
	if err != nil {
		return "", nil, ErrInvalidLink
	}
	linkHash := domain.Hash(raw)
	user, _, ok, err := p.Store.FindLink(ctx, linkHash, p.now())
	if err != nil || !ok {
		if err != nil {
			return "", nil, err
		}
		return "", nil, ErrInvalidLink
	}
	name, err := p.Store.LinkEmail(ctx, linkHash)
	if err != nil {
		return "", nil, err
	}
	return p.begin(ctx, "link", &user, name)
}

// FinishLink spends the link, keeps the passkey and opens a session.
func (p Passkeys) FinishLink(ctx context.Context, cookie, token string, body []byte, agent string) (text string, err error) {
	if p.Worker != nil {
		return p.Worker.FinishLink(ctx, cookie, token, body, agent)
	}
	raw, err := domain.ParseLinkToken(token)
	if err != nil {
		return "", ErrInvalidLink
	}
	now := p.now()
	user, purpose, ok, err := p.Store.FindLink(ctx, domain.Hash(raw), now)
	if err != nil || !ok {
		if err != nil {
			return "", err
		}
		return "", ErrInvalidLink
	}
	_, ceremony, _, owner, err := p.take(ctx, cookie, "link")
	if err != nil {
		return "", err
	}
	if owner != user {
		return "", ErrInvalidLink
	}
	isSSO := purpose == "sso" || purpose == "sso_stepup"
	if err := checkSSOSignIn(ctx, p.Store, user, isSSO); err != nil {
		return "", err
	}
	account, err := p.account(ctx, user)
	if err != nil {
		return "", ErrInvalidLink
	}
	credential, err := p.Ceremony.FinishRegistration(account, ceremony, body)
	if err != nil {
		return "", err
	}
	if err := p.Store.RedeemLink(ctx, user, domain.Hash(raw), credential, domain.PasskeyName(credential.AAGUID), now); err != nil {
		return "", err
	}
	method := "link"
	if isSSO {
		method = "sso"
	}
	text, _, err = p.Sessions.Start(ctx, user, method, agent)
	return text, err
}

// RedeemSSOLink redeems an 'sso' or 'sso_stepup' one-time link without a
// passkey ceremony. For 'sso_stepup', when activeCookie identifies a live
// session belonging to the link's user, that session's signed_in_at is
// refreshed (and sign_in_method set to 'sso') so step-up succeeds for an
// account with no passkey.
// Otherwise a new 'sso' session is created and its cookie token is returned.
func (p Passkeys) RedeemSSOLink(ctx context.Context, token, activeCookie, agent string) (newCookie string, refreshed bool, err error) {
	if p.Worker != nil {
		return p.Worker.RedeemSSOLink(ctx, token, activeCookie, agent)
	}
	raw, err := domain.ParseLinkToken(token)
	if err != nil {
		return "", false, ErrInvalidLink
	}
	now := p.now()
	linkHash := domain.Hash(raw)
	if r, ok := p.Store.(interface {
		RedeemSSOLink(ctx context.Context, linkHash, activeSessionTokenHash, newSessionTokenHash []byte, now time.Time, idle, maxAge time.Duration, agent string) (bool, error)
	}); ok {
		var activeHash []byte
		if activeCookie != "" {
			if tok, parseErr := domain.ParseToken(activeCookie); parseErr == nil {
				activeHash = domain.Hash(tok)
			}
		}
		newToken, newText, err := domain.NewToken()
		if err != nil {
			return "", false, err
		}
		refreshed, err := r.RedeemSSOLink(ctx, linkHash, activeHash, domain.Hash(newToken), now, p.Sessions.Idle, p.Sessions.MaxAge, agent)
		if err != nil {
			return "", false, err
		}
		if refreshed {
			return "", true, nil
		}
		return newText, false, nil
	}
	user, purpose, ok, err := p.Store.FindLink(ctx, linkHash, now)
	if err != nil {
		return "", false, err
	}
	if !ok || (purpose != "sso" && purpose != "sso_stepup") {
		return "", false, ErrInvalidLink
	}
	if err := checkSSOSignIn(ctx, p.Store, user, true); err != nil {
		return "", false, err
	}
	if err := p.Store.SpendLink(ctx, linkHash, now); err != nil {
		return "", false, ErrInvalidLink
	}
	if err := p.Store.Join(ctx, user, now); err != nil {
		return "", false, err
	}
	if purpose == "sso_stepup" && activeCookie != "" {
		if sess, lookupErr := p.Sessions.Lookup(ctx, activeCookie); lookupErr == nil && sess.UserID == user {
			audit.WithActor(ctx, audit.Actor{
				Type:           "user",
				ID:             sess.UserID.String(),
				RoleID:         sess.RoleID,
				CredentialType: "session",
				CredentialID:   sess.ID,
			})
			if err := p.Sessions.Refresh(ctx, sess.ID, "sso", now); err != nil {
				return "", false, err
			}
			return "", true, nil
		}
	}
	text, _, err := p.Sessions.Start(ctx, user, "sso", agent)
	if err != nil {
		return "", false, err
	}
	return text, false, nil
}

func checkSSOSignIn(ctx context.Context, store interface {
	SignInPolicy(ctx context.Context, user domain.UserID) (bool, string, error)
}, user domain.UserID, isSSO bool) error {
	ssoRequired, roleKey, err := store.SignInPolicy(ctx, user)
	if err != nil {
		return err
	}
	if _, err := domain.CheckSSOSignIn(ssoRequired, roleKey, isSSO); err != nil {
		audit.Annotate(ctx, audit.Event{Reason: "sso_required", TargetType: "user", TargetID: user.String()})
		return err
	}
	return nil
}

// BeginAdd starts another passkey for the person behind the session
// tokenHash. The caller has already checked step-up.
func (p Passkeys) BeginAdd(ctx context.Context, user domain.UserID, tokenHash []byte) (cookie string, options []byte, err error) {
	if p.Worker != nil {
		return p.Worker.BeginAdd(ctx, tokenHash)
	}
	account, err := p.account(ctx, user)
	if err != nil {
		return "", nil, err
	}
	if account.Name, err = p.Store.OwnEmail(ctx, tokenHash); err != nil {
		return "", nil, err
	}
	options, session, err := p.Ceremony.BeginRegistration(account)
	if err != nil {
		return "", nil, err
	}
	cookie, err = p.save(ctx, session, "add", &user)
	return cookie, options, err
}

// FinishAdd stores the passkey and ends the person's other sessions.
func (p Passkeys) FinishAdd(ctx context.Context, user domain.UserID, keep string, actorTokenHash []byte, cookie string, body []byte) error {
	if p.Worker != nil {
		return p.Worker.FinishAdd(ctx, actorTokenHash, cookie, body)
	}
	_, session, _, owner, err := p.take(ctx, cookie, "add")
	if err != nil {
		return err
	}
	if owner != user {
		return ErrChallenge
	}
	account, err := p.account(ctx, user)
	if err != nil {
		return err
	}
	credential, err := p.Ceremony.FinishRegistration(account, session, body)
	if err != nil {
		return err
	}
	_, err = p.Store.AddPasskey(ctx, user, keep, actorTokenHash, credential, domain.PasskeyName(credential.AAGUID), p.now())
	return err
}

// RemovePasskey removes one passkey and ends other sessions.
func (p Passkeys) RemovePasskey(ctx context.Context, user domain.UserID, keep string, actorTokenHash []byte, id string) ([]byte, error) {
	return p.Store.RemovePasskey(ctx, user, keep, actorTokenHash, id)
}

// BeginStepUp asks for one of the person's own passkeys again. The challenge
// is bound to the person and lists only their passkeys.
func (p Passkeys) BeginStepUp(ctx context.Context, user domain.UserID, tokenHash []byte) (cookie string, options []byte, err error) {
	if p.Worker != nil {
		return p.Worker.BeginStepUp(ctx, tokenHash)
	}
	if _, err := p.Store.Account(ctx, user); err != nil {
		return "", nil, err
	}
	rows, err := p.Store.ListPasskeys(ctx, user)
	if err != nil {
		return "", nil, err
	}
	// An empty allow list would let any passkey through, so no passkey is no ceremony.
	if len(rows) == 0 {
		return "", nil, ErrNoPasskey
	}
	allow := make([][]byte, 0, len(rows))
	for _, row := range rows {
		allow = append(allow, row.CredentialID)
	}
	options, session, err := p.Ceremony.BeginDiscoverable(allow)
	if err != nil {
		return "", nil, err
	}
	cookie, err = p.save(ctx, session, "step-up", &user)
	return cookie, options, err
}

// FinishStepUp refreshes the session that asked. Only a missing or disabled
// person signs out: a passkey the server does not know is a wrong passkey.
func (p Passkeys) FinishStepUp(ctx context.Context, user domain.UserID, sessionID string, tokenHash []byte, cookie string, body []byte) error {
	if p.Worker != nil {
		return p.Worker.FinishStepUp(ctx, tokenHash, cookie, body)
	}
	if _, err := p.Store.Account(ctx, user); err != nil {
		return err
	}
	challengeHash, session, _, owner, err := p.take(ctx, cookie, "step-up")
	if err != nil {
		audit.Annotate(ctx, audit.Event{Reason: "bad_credential"})
		return err
	}
	if owner != user {
		audit.Annotate(ctx, audit.Event{Reason: "bad_credential", TargetType: "user", TargetID: user.String()})
		return ErrChallenge
	}
	account, credential, err := p.Ceremony.FinishDiscoverable(session, body, func(credentialID, userHandle []byte) (domain.Account, error) {
		return p.Store.AccountByCredential(ctx, credentialID, userHandle)
	})
	if err != nil {
		p.annotateAttempt(ctx, err)
		if errors.Is(err, ErrNotSignedIn) {
			return ErrChallenge
		}
		return err
	}
	if account.ID != user {
		audit.Annotate(ctx, audit.Event{Reason: "bad_credential", TargetType: "user", TargetID: user.String()})
		return ErrChallenge
	}
	p.noteClone(credential)
	if err := p.Store.TouchPasskey(ctx, challengeHash, credential.ID, credential.SignCount, p.now()); err != nil {
		return err
	}
	return p.Sessions.Refresh(ctx, sessionID, "passkey", p.now())
}

// StepUp reports whether the session may make a sensitive change. A failed
// passkey lookup refuses.
func (p Passkeys) StepUp(ctx context.Context, session Session) (bool, error) {
	return stepUp(ctx, p.Store, session, p.now())
}

// Fresh reports whether the session's sign-in is still inside the step-up
// window now. It is the part of StepUp that needs no database.
func (p Passkeys) Fresh(session Session) bool {
	return domain.Fresh(session.SignedIn, p.now())
}

// passkeyLister reads a person's passkeys, for the step-up rule.
type passkeyLister interface {
	ListPasskeys(ctx context.Context, user domain.UserID) ([]PasskeyRecord, error)
}

// stepUp is the one step-up rule every sensitive change runs.
func stepUp(ctx context.Context, store passkeyLister, session Session, now time.Time) (bool, error) {
	rows, err := store.ListPasskeys(ctx, session.UserID)
	if err != nil {
		return false, err
	}
	return domain.StepUp(session.SignedIn, now, session.Method, len(rows) > 0), nil
}

// requireStepUp is ErrStale unless the session may make a sensitive change.
// A failed passkey lookup refuses.
func requireStepUp(ctx context.Context, store passkeyLister, session Session, now time.Time) error {
	if ok, err := stepUp(ctx, store, session, now); err != nil || !ok {
		return ErrStale
	}
	return nil
}

// IssueLink creates a one-time link and returns its URL text, without the public prefix.
func (p Passkeys) IssueLink(ctx context.Context, user domain.UserID, purpose string) (string, error) {
	life, ok := domain.LinkLifetime(purpose)
	if !ok {
		return "", ErrInvalidLink
	}
	token, text, err := domain.NewToken()
	if err != nil {
		return "", err
	}
	if err := p.Store.InsertLink(ctx, domain.Hash(token), user, purpose, p.now().Add(life)); err != nil {
		return "", err
	}
	return text, nil
}

// LinkURL is the page a person opens. The token stays in the fragment.
func (p Passkeys) LinkURL(token string) string {
	return linkURL(p.PublicURL, token)
}

func linkURL(publicURL, token string) string {
	return publicURL + "/login/link#" + token
}

// Bootstrap creates the first owner and returns the link token text.
func (p Passkeys) Bootstrap(ctx context.Context, email, name string) (string, error) {
	token, text, err := domain.NewToken()
	if err != nil {
		return "", err
	}
	now := p.now()
	if _, err := p.Store.Bootstrap(ctx, email, name, domain.Hash(token), now, now.Add(domain.RecoverLifetime)); err != nil {
		return "", err
	}
	return text, nil
}

// begin starts a ceremony. A registration names the passkey with name, the
// address only BeginRegistration reads.
func (p Passkeys) begin(ctx context.Context, purpose string, user *domain.UserID, name string) (string, []byte, error) {
	var options, session []byte
	var err error
	if purpose == "sign-in" {
		options, session, err = p.Ceremony.BeginDiscoverable(nil)
	} else {
		account, accountErr := p.account(ctx, *user)
		if accountErr != nil {
			return "", nil, ErrInvalidLink
		}
		account.Name = name
		options, session, err = p.Ceremony.BeginRegistration(account)
	}
	if err != nil {
		return "", nil, err
	}
	cookie, err := p.save(ctx, session, purpose, user)
	return cookie, options, err
}

func (p Passkeys) save(ctx context.Context, session []byte, purpose string, user *domain.UserID) (string, error) {
	if err := p.Store.SweepChallenges(ctx, p.now()); err != nil {
		return "", err
	}
	if err := p.Store.SweepLinks(ctx, p.now()); err != nil {
		return "", err
	}
	token, text, err := domain.NewToken()
	if err != nil {
		return "", err
	}
	err = p.Store.SaveChallenge(ctx, domain.Hash(token), session, purpose, user, p.now().Add(domain.ChallengeLifetime))
	return text, err
}

func (p Passkeys) take(ctx context.Context, cookie, purpose string) ([]byte, []byte, string, domain.UserID, error) {
	token, err := domain.ParseChallengeID(cookie)
	if err != nil {
		return nil, nil, "", domain.UserID{}, ErrChallenge
	}
	hash := domain.Hash(token)
	session, got, user, ok, err := p.Store.TakeChallenge(ctx, hash, p.now())
	if err != nil || !ok || got != purpose {
		if err != nil {
			return nil, nil, "", domain.UserID{}, err
		}
		return nil, nil, "", domain.UserID{}, ErrChallenge
	}
	return hash, session, got, user, nil
}

func (p Passkeys) account(ctx context.Context, user domain.UserID) (domain.Account, error) {
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return domain.Account{}, err
	}
	if _, err := p.Store.Handle(ctx, user, fresh); err != nil {
		return domain.Account{}, err
	}
	return p.Store.Account(ctx, user)
}

// annotateAttempt names why a ceremony failed, for the denied event the
// middleware writes: unknown account or bad credential.
func (p Passkeys) annotateAttempt(ctx context.Context, err error) {
	if errors.Is(err, ErrNotSignedIn) {
		audit.Annotate(ctx, audit.Event{Reason: "unknown_account"})
		return
	}
	audit.Annotate(ctx, audit.Event{Reason: "bad_credential"})
}

func (p Passkeys) noteClone(credential domain.Credential) {
	if credential.CloneWarning && p.Log != nil {
		p.Log.Warn("passkey sign count did not grow")
	}
}
