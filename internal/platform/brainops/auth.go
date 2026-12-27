package brainops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/keys"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
)

// The worker's auth routes. Only brain's audience may call them.
const (
	authPrefix               = "/internal/auth/"
	pathPasswordSignIn       = authPrefix + "password-signin"
	pathPasswordStepUp       = authPrefix + "password-stepup"
	pathPasskeySignInOptions = authPrefix + "passkey-signin-options"
	pathPasskeySignInFinish  = authPrefix + "passkey-signin-finish"
	pathPasskeyLinkOptions   = authPrefix + "passkey-link-options"
	pathPasskeyLinkFinish    = authPrefix + "passkey-link-finish"
	pathSSORedeem            = authPrefix + "sso-redeem"
	pathPasskeyStepUpOptions = authPrefix + "passkey-stepup-options"
	pathPasskeyStepUpFinish  = authPrefix + "passkey-stepup-finish"
	pathPasskeyAddOptions    = authPrefix + "passkey-add-options"
	pathPasskeyAddFinish     = authPrefix + "passkey-add-finish"
	pathMemberLink           = authPrefix + "member-link"
)

// authRequest is the body of every auth route; each route reads its own
// fields. Client is brain's request id and client details, which the worker
// records its events with. ActorTokenHash names the session a call acts for.
type authRequest struct {
	Client         audit.Forwarded `json:"client"`
	Email          string          `json:"email,omitempty"`
	Password       string          `json:"password,omitempty"`
	IP             string          `json:"ip,omitempty"`
	Agent          string          `json:"agent,omitempty"`
	ActorTokenHash []byte          `json:"actor_token_hash,omitempty"`
	Cookie         string          `json:"cookie,omitempty"`
	Link           string          `json:"link,omitempty"`
	ActiveCookie   string          `json:"active_cookie,omitempty"`
	Body           []byte          `json:"body,omitempty"`
	UserID         string          `json:"user_id,omitempty"`
	Purpose        string          `json:"purpose,omitempty"`
}

// authResponse is every auth route's answer, always a 200: Error is the
// refusal's code, empty on success, and Audit what the call left for
// brain's own denied or failed event.
type authResponse struct {
	Error     string       `json:"error,omitempty"`
	Token     string       `json:"token,omitempty"`
	Cookie    string       `json:"cookie,omitempty"`
	Options   []byte       `json:"options,omitempty"`
	Offer     bool         `json:"offer,omitempty"`
	Refreshed bool         `json:"refreshed,omitempty"`
	RetryMS   int64        `json:"retry_ms,omitempty"`
	Audit     audit.Result `json:"audit"`
}

type authOp func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error)

var authOps = map[string]authOp{
	pathPasswordSignIn: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		token, offer, retry, err := a.PasswordSignIn(ctx, in.Email, in.Password, in.IP, in.Agent)
		return authResponse{Token: token, Offer: offer, RetryMS: retry.Milliseconds()}, err
	},
	pathPasswordStepUp: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		retry, err := a.PasswordStepUp(ctx, in.ActorTokenHash, in.Email, in.Password, in.IP)
		return authResponse{RetryMS: retry.Milliseconds()}, err
	},
	pathPasskeySignInOptions: func(ctx context.Context, a identity.Auth, _ authRequest) (authResponse, error) {
		cookie, options, err := a.BeginSignIn(ctx)
		return authResponse{Cookie: cookie, Options: options}, err
	},
	pathPasskeySignInFinish: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		token, err := a.FinishSignIn(ctx, in.Cookie, in.Body, in.Agent)
		return authResponse{Token: token}, err
	},
	pathPasskeyLinkOptions: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		cookie, options, err := a.BeginLink(ctx, in.Link)
		return authResponse{Cookie: cookie, Options: options}, err
	},
	pathPasskeyLinkFinish: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		token, err := a.FinishLink(ctx, in.Cookie, in.Link, in.Body, in.Agent)
		return authResponse{Token: token}, err
	},
	pathSSORedeem: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		token, refreshed, err := a.RedeemSSOLink(ctx, in.Link, in.ActiveCookie, in.Agent)
		return authResponse{Token: token, Refreshed: refreshed}, err
	},
	pathPasskeyStepUpOptions: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		cookie, options, err := a.BeginStepUp(ctx, in.ActorTokenHash)
		return authResponse{Cookie: cookie, Options: options}, err
	},
	pathPasskeyStepUpFinish: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		return authResponse{}, a.FinishStepUp(ctx, in.ActorTokenHash, in.Cookie, in.Body)
	},
	pathPasskeyAddOptions: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		cookie, options, err := a.BeginAdd(ctx, in.ActorTokenHash)
		return authResponse{Cookie: cookie, Options: options}, err
	},
	pathPasskeyAddFinish: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		return authResponse{}, a.FinishAdd(ctx, in.ActorTokenHash, in.Cookie, in.Body)
	},
	pathMemberLink: func(ctx context.Context, a identity.Auth, in authRequest) (authResponse, error) {
		target, err := identity.ParseUserID(in.UserID)
		if err != nil {
			return authResponse{}, identity.ErrNoSuchMember
		}
		link, err := a.MemberLink(ctx, in.ActorTokenHash, target, in.Purpose)
		return authResponse{Token: link}, err
	},
}

// AuthHandler is the worker's /internal/auth/ routes on the owner pool, for
// brain's audience alone: an unsigned call or one for any other audience is
// 401. Each route runs identity's auth use case, which checks the password,
// the challenge and passkey, the link, or the live session and its step-up
// before it writes, and records its events in brain's request scope.
func AuthHandler(owner *pgxpool.Pool, ring gateway.Keyring, verify [][]byte, cfg identity.AuthConfig) (http.Handler, error) {
	if owner == nil {
		return nil, errors.New("brainops: auth needs the owner pool")
	}
	if !ring.Ready() {
		return nil, gateway.ErrNoMasterKey
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	emails := NewEmailSealer(ring)
	passwords := ringPasswords{check: passwordCheck{owner: owner, ring: ring, emails: emails}, gate: &passwordGate{}}
	auth, err := identity.WorkerAuth(owner, authEmails{RingEmails: emails, owner: owner}, passwords, cfg)
	if err != nil {
		return nil, err
	}
	return svcsig.Handler(verify, svcsig.AudienceWorkerBrain, keys.MaxAuthBody, authServer{auth: auth, log: cfg.Log})
}

type authServer struct {
	auth identity.Auth
	log  *slog.Logger
}

func (s authServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	op, ok := authOps[r.URL.Path]
	if !ok || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	raw, err := io.ReadAll(r.Body)
	defer clear(raw)
	var in authRequest
	if err != nil || json.Unmarshal(raw, &in) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ctx := audit.WithScope(r.Context(), "brain", in.Client)
	out, err := op(ctx, s.auth, in)
	out.Error = identity.AuthCode(err)
	if out.Error == "failed" {
		s.log.Info("auth: a call failed", "route", strings.TrimPrefix(r.URL.Path, authPrefix), "err", err)
	}
	out.Audit = audit.ResultOf(ctx)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// WorkerAuth is brain's AuthWorker over the worker's auth routes. A call
// the worker does not answer with 200 is identity.ErrBusy: brain never falls
// back to a write its role cannot make.
type WorkerAuth struct {
	Keys *keys.Client
}

var _ identity.AuthWorker = WorkerAuth{}

func (w WorkerAuth) PasswordSignIn(ctx context.Context, email, password, ip, agent string) (string, bool, time.Duration, error) {
	out, err := w.call(ctx, pathPasswordSignIn, authRequest{Email: email, Password: password, IP: ip, Agent: agent})
	return out.Token, out.Offer, time.Duration(out.RetryMS) * time.Millisecond, err
}

func (w WorkerAuth) PasswordStepUp(ctx context.Context, tokenHash []byte, email, password, ip string) (time.Duration, error) {
	out, err := w.call(ctx, pathPasswordStepUp, authRequest{ActorTokenHash: tokenHash, Email: email, Password: password, IP: ip})
	return time.Duration(out.RetryMS) * time.Millisecond, err
}

func (w WorkerAuth) BeginSignIn(ctx context.Context) (string, []byte, error) {
	out, err := w.call(ctx, pathPasskeySignInOptions, authRequest{})
	return out.Cookie, out.Options, err
}

func (w WorkerAuth) FinishSignIn(ctx context.Context, cookie string, body []byte, agent string) (string, error) {
	out, err := w.call(ctx, pathPasskeySignInFinish, authRequest{Cookie: cookie, Body: body, Agent: agent})
	return out.Token, err
}

func (w WorkerAuth) BeginLink(ctx context.Context, link string) (string, []byte, error) {
	out, err := w.call(ctx, pathPasskeyLinkOptions, authRequest{Link: link})
	return out.Cookie, out.Options, err
}

func (w WorkerAuth) FinishLink(ctx context.Context, cookie, link string, body []byte, agent string) (string, error) {
	out, err := w.call(ctx, pathPasskeyLinkFinish, authRequest{Cookie: cookie, Link: link, Body: body, Agent: agent})
	return out.Token, err
}

func (w WorkerAuth) RedeemSSOLink(ctx context.Context, link, activeCookie, agent string) (string, bool, error) {
	out, err := w.call(ctx, pathSSORedeem, authRequest{Link: link, ActiveCookie: activeCookie, Agent: agent})
	return out.Token, out.Refreshed, err
}

func (w WorkerAuth) BeginStepUp(ctx context.Context, tokenHash []byte) (string, []byte, error) {
	out, err := w.call(ctx, pathPasskeyStepUpOptions, authRequest{ActorTokenHash: tokenHash})
	return out.Cookie, out.Options, err
}

func (w WorkerAuth) FinishStepUp(ctx context.Context, tokenHash []byte, cookie string, body []byte) error {
	_, err := w.call(ctx, pathPasskeyStepUpFinish, authRequest{ActorTokenHash: tokenHash, Cookie: cookie, Body: body})
	return err
}

func (w WorkerAuth) BeginAdd(ctx context.Context, tokenHash []byte) (string, []byte, error) {
	out, err := w.call(ctx, pathPasskeyAddOptions, authRequest{ActorTokenHash: tokenHash})
	return out.Cookie, out.Options, err
}

func (w WorkerAuth) FinishAdd(ctx context.Context, tokenHash []byte, cookie string, body []byte) error {
	_, err := w.call(ctx, pathPasskeyAddFinish, authRequest{ActorTokenHash: tokenHash, Cookie: cookie, Body: body})
	return err
}

func (w WorkerAuth) MemberLink(ctx context.Context, tokenHash []byte, target identity.UserID, purpose string) (string, error) {
	out, err := w.call(ctx, pathMemberLink, authRequest{ActorTokenHash: tokenHash, UserID: target.String(), Purpose: purpose})
	return out.Token, err
}

// call sends one signed auth request with ctx's request details, hands the
// worker's annotation and recorded event to ctx's scope, and returns the
// error the answer's code names.
func (w WorkerAuth) call(ctx context.Context, path string, in authRequest) (authResponse, error) {
	if w.Keys == nil {
		return authResponse{}, identity.ErrBusy
	}
	in.Client = audit.Forward(ctx)
	raw, err := json.Marshal(in) // #nosec G117 -- a password is the payload a sign-in sends; the body is wiped
	if err != nil {
		return authResponse{}, identity.ErrBusy
	}
	defer clear(raw)
	body, err := w.Keys.Auth(ctx, path, raw)
	if err != nil {
		return authResponse{}, identity.ErrBusy
	}
	defer clear(body)
	var out authResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return authResponse{}, identity.ErrBusy
	}
	audit.Adopt(ctx, out.Audit)
	return out, identity.AuthErr(out.Error)
}

// ringPasswords is the worker's PasswordKeys for the auth routes: it checks
// a password in process as password-verify does, under the same
// per-address window and the same rate for brain, and seals a rehash with
// the ring. Any failure that is not an answer is identity.ErrBusy.
type ringPasswords struct {
	check passwordCheck
	gate  *passwordGate
}

func (p ringPasswords) Seal(_ context.Context, user identity.UserID, hash string) (string, error) {
	return sealPassword(p.check.ring, user, hash)
}

func (p ringPasswords) Verify(ctx context.Context, email, password string) (bool, bool, error) {
	if !p.gate.take(time.Now()) {
		return false, false, identity.ErrLimited
	}
	account, err := p.check.ByAddress(ctx, email)
	if err != nil {
		return false, false, identity.ErrBusy
	}
	return p.checked(ctx, account, password)
}

func (p ringPasswords) VerifySession(ctx context.Context, tokenHash []byte, password string) (bool, bool, error) {
	if !p.gate.take(time.Now()) {
		return false, false, identity.ErrLimited
	}
	account, ok, err := p.check.BySession(ctx, tokenHash)
	if err != nil {
		return false, false, identity.ErrBusy
	}
	if !ok {
		return false, false, identity.ErrNotSignedIn
	}
	return p.checked(ctx, account, password)
}

// checked counts one check in the address's window, then spends one hash.
func (p ringPasswords) checked(ctx context.Context, account gateway.KeysPasswordAccount, password string) (bool, bool, error) {
	attempts, err := p.check.Take(ctx, account.Subject)
	if err != nil {
		return false, false, identity.ErrBusy
	}
	if attempts > gateway.KeysPasswordAttempts {
		return false, false, identity.ErrLimited
	}
	match, rehash, err := p.check.Check(ctx, account, password)
	if err != nil {
		return false, false, identity.ErrBusy
	}
	return match, rehash, nil
}

// passwordGate counts the auth routes' password checks in this process's
// memory, at most gateway.KeysPasswordRate per gateway.KeysWindow.
type passwordGate struct {
	mu sync.Mutex
	at []time.Time
}

func (g *passwordGate) take(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	kept := g.at[:0]
	for _, at := range g.at {
		if now.Sub(at) < gateway.KeysWindow {
			kept = append(kept, at)
		}
	}
	g.at = kept
	if len(g.at) >= gateway.KeysPasswordRate {
		return false
	}
	g.at = append(g.at, now)
	return true
}

// authEmails is the ring's EmailSealer that also opens, on the owner pool,
// the address a passkey registration is named with: the live session's or
// the unspent link's person's.
type authEmails struct {
	RingEmails
	owner *pgxpool.Pool
}

func (e authEmails) OwnEmail(ctx context.Context, tokenHash []byte) (string, error) {
	row, ok, err := identity.StoredEmailOfSession(ctx, e.owner, tokenHash)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", identity.ErrNotSignedIn
	}
	return e.Open(row.Stored, row.Hash)
}

func (e authEmails) LinkEmail(ctx context.Context, linkHash []byte) (string, error) {
	row, ok, err := identity.StoredEmailOfLink(ctx, e.owner, linkHash)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", identity.ErrInvalidLink
	}
	return e.Open(row.Stored, row.Hash)
}
