package identity

import (
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity/app"
	"github.com/upmo-ai/upmo/internal/identity/domain"
)

// AuthWorker is the worker's side of every write that proves who someone
// is. Brain sets it on its passkey, password and member use cases.
type AuthWorker = app.AuthWorker

// Auth is the worker's AuthWorker, on the owner pool.
type Auth = app.Auth

// AuthConfig is what the worker's auth use cases need from its config:
// brain's public URL and WebAuthn relying party, and the session timeouts.
// Now is the clock; nil is time.Now.
type AuthConfig struct {
	PublicURL string
	RPID      string
	Idle      time.Duration
	MaxAge    time.Duration
	Now       func() time.Time
	Log       *slog.Logger
}

// WorkerAuth builds the worker's auth use cases on the owner pool. emails
// must open the address of a live session or an unspent link, and keys
// checks a password in process.
func WorkerAuth(owner *pgxpool.Pool, emails EmailSealer, keys PasswordKeys, cfg AuthConfig) (Auth, error) {
	sessions := Sessions(owner, cfg.Idle, cfg.MaxAge)
	sessions.Now = cfg.Now
	passkeys, err := Passkeys(owner, emails, sessions, cfg.PublicURL, cfg.RPID, cfg.Log)
	if err != nil {
		return Auth{}, err
	}
	passkeys.Now = cfg.Now
	passwords := Passwords(owner, emails, sessions)
	passwords.Keys = keys
	passwords.Now = cfg.Now
	members := Members(owner, emails, cfg.PublicURL, nil, cfg.Log)
	members.Now = cfg.Now
	return Auth{Sessions: sessions, Passkeys: passkeys, Passwords: passwords, Members: members}, nil
}

// ErrAuthFailed is a worker auth call that failed for a reason with no code
// of its own, like a refused ceremony or a database error.
var ErrAuthFailed = errors.New("identity: the worker could not finish")

// authCodes names each answer a worker auth call may give, as it travels
// between the worker and brain.
var authCodes = []struct {
	code string
	err  error
}{
	{"wrong", app.ErrWrong},
	{"use_passkey", app.ErrUsePasskey},
	{"limited", app.ErrLimited},
	{"busy", domain.ErrBusy},
	{"no_sealer", app.ErrNoSealer},
	{"not_signed_in", app.ErrNotSignedIn},
	{"invalid_link", app.ErrInvalidLink},
	{"challenge", app.ErrChallenge},
	{"stale", app.ErrStale},
	{"no_passkey", app.ErrNoPasskey},
	{"last_passkey", app.ErrLastPasskey},
	{"sso_required", domain.ErrSSORequired},
	{"not_permitted", domain.ErrNotPermitted},
	{"owners_only", domain.ErrOwnersOnly},
	{"no_such_member", domain.ErrNoSuchMember},
	{"self", domain.ErrSelf},
	{"already_joined", domain.ErrAlreadyJoined},
	{"not_joined", domain.ErrNotJoined},
	{"member_input", domain.ErrMemberInput},
}

// AuthCode is the code of err for the wire: "" for nil, "failed" for an
// error with no code.
func AuthCode(err error) string {
	if err == nil {
		return ""
	}
	for _, c := range authCodes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return "failed"
}

// AuthErr is the error a code names: nil for "", ErrAuthFailed for one
// with no error of its own.
func AuthErr(code string) error {
	if code == "" {
		return nil
	}
	for _, c := range authCodes {
		if c.code == code {
			return c.err
		}
	}
	return ErrAuthFailed
}
