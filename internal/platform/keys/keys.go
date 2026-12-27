// Package keys is the client of the worker's key service. Brain, gateway and
// sandboxd hold no master key: brain asks the worker to wrap a new data key,
// and gateway and sandboxd ask it to unwrap the data key of one stored row.
// Each signs with its own worker audience key. Nothing here keeps a key
// after the call that asked for it returns.
package keys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
)

// The routes, on the worker's internal listener.
const (
	PathReady  = "/internal/keys/ready"
	PathWrap   = "/internal/keys/wrap"
	PathUnwrap = "/internal/keys/unwrap"
	// PathProviderTest probes a saved provider account with its saved key,
	// which only the worker opens.
	PathProviderTest = "/internal/keys/provider-test"
	// PathPasswordVerify checks a password against the stored hash, which
	// only the worker opens.
	PathPasswordVerify = "/internal/keys/password-verify"
	// PathIndexMAC computes an address's email index MACs, whose key only
	// the worker holds.
	PathIndexMAC = "/internal/keys/index-mac"
	// PathEmail opens one stored address, or every enabled person's, for
	// one op and its proof. Only the worker opens a stored address.
	PathEmail = "/internal/keys/email"
)

// The ops of PathEmail.
const (
	// EmailOwn is the address of the person behind a live session.
	EmailOwn = "own"
	// EmailLink is the address of the person an unspent sign-in link is for.
	EmailLink = "link"
	// EmailMember is the address of a person the session's person manages.
	EmailMember = "member"
	// EmailDirectory is every enabled person's address, for a joined person.
	EmailDirectory = "directory"
)

// KindCredential is the kind of a provider credential's data key. Only
// gateway and sandboxd unwrap it.
const KindCredential = "credential"

// KindPassword is the kind of a stored password hash's data key, with the
// person's lower-case uuid as ref. Brain wraps it; nobody unwraps it.
const KindPassword = "password"

// KindEmail is the kind of a stored email address's data key, with the 64
// lowercase hex characters of the address's index MAC as ref. Brain wraps
// it; nobody unwraps it.
const KindEmail = "email"

// MaxBody caps every request and response body of the key service.
const MaxBody = 4096

// MaxEmailBody caps an email answer, which for directory carries every
// enabled person's address.
const MaxEmailBody = 4 << 20

// Timeout bounds one call to the worker.
const Timeout = 2 * time.Second

// ProviderTestTimeout bounds one provider-test call: the worker's probe may
// take up to its own 10 s limit, so 2 s would cut every slow provider off.
const ProviderTestTimeout = 12 * time.Second

// MaxProviderTestBody caps a provider-test answer, which carries the model
// list a provider returned (up to 2,000 models).
const MaxProviderTestBody = 8 << 20

// AuthTimeout bounds one call to the worker's auth routes: the worker checks
// a password or a passkey and writes the session in one transaction.
const AuthTimeout = 10 * time.Second

// MaxAuthBody caps every auth request and answer: a WebAuthn response or
// options, and a session, challenge or link token.
const MaxAuthBody = 1 << 17

// ErrUnavailable is every failed call: a dial error, a timeout and any
// status other than 200. It carries no bytes from the worker.
var ErrUnavailable = errors.New("keys: worker unavailable")

// ErrLimited is a password check or an index MAC the worker refused with
// 429: too many for that address, or for brain, in the current window.
var ErrLimited = errors.New("keys: slow down")

// ErrRefused is an email op or a gateway unwrap the worker refused with
// 403: a proof or an access check that does not hold, or a body it does not
// take. It says nothing about which.
var ErrRefused = errors.New("keys: refused")

// WrapRequest is the body of POST /internal/keys/wrap.
type WrapRequest struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// WrapResponse is a new data key and its wrap under the current master.
type WrapResponse struct {
	KeyID      string `json:"key_id"`
	DataKey    []byte `json:"data_key"`
	WrapNonce  []byte `json:"wrap_nonce"`
	WrappedKey []byte `json:"wrapped_key"`
}

// UnwrapRequest is the body of POST /internal/keys/unwrap. Gateway sends an
// empty SandboxID, no ProxySecret and the dispatch fields the worker checks
// again in gateway.dispatch_may_open; sandboxd sends both and no dispatch
// field.
type UnwrapRequest struct {
	Kind        string `json:"kind"`
	Ref         string `json:"ref"`
	SandboxID   string `json:"sandbox_id"`
	ProxySecret []byte `json:"proxy_secret,omitempty"`
	AccountID   string `json:"account_id,omitempty"`
	Adapter     string `json:"adapter,omitempty"`
	BaseURL     string `json:"base_url,omitempty"`
	PlanKind    string `json:"plan_kind,omitempty"`
	Mode        string `json:"mode,omitempty"`
	Person      string `json:"person,omitempty"`
	Team        string `json:"team,omitempty"`
}

// GatewayUnwrap is what gateway names when it asks for a credential's data
// key: the same account, endpoint, mode, person and team it passed to
// gateway.credential_for_dispatch. Person and Team are empty outside person
// mode, and Team is empty for no team.
type GatewayUnwrap struct {
	AccountID string
	Ref       string
	Adapter   string
	BaseURL   string
	PlanKind  string
	Mode      string
	Person    string
	Team      string
}

// UnwrapResponse is the data key of one stored row.
type UnwrapResponse struct {
	DataKey []byte `json:"data_key"`
}

// ProviderTestRequest is the body of POST /internal/keys/provider-test:
// the account and the hash of the signed-in person's session or API token.
// The worker reads the adapter and base URL from the account, never from
// the caller.
type ProviderTestRequest struct {
	AccountID      string `json:"account_id"`
	ActorTokenHash []byte `json:"actor_token_hash"`
}

// ProviderTestResponse is the outcome of a provider-test. Error is the
// fixed probe message, empty when OK. Models are the listed models in the
// stored model list's JSON form. It never carries a key.
type ProviderTestResponse struct {
	OK     bool              `json:"ok"`
	Error  string            `json:"error"`
	Models []json.RawMessage `json:"models"`
}

// PasswordVerifyRequest is the body of POST /internal/keys/password-verify:
// either the address a person signs in with, or the hash of the signed-in
// person's session token, and the password to check.
type PasswordVerifyRequest struct {
	Email          string `json:"email,omitempty"`
	ActorTokenHash []byte `json:"actor_token_hash,omitempty"`
	Password       string `json:"password"`
}

// PasswordVerifyResponse is whether the password matched, and whether the
// stored hash uses older settings and should be replaced.
type PasswordVerifyResponse struct {
	Match  bool `json:"match"`
	Rehash bool `json:"rehash"`
}

// IndexMACRequest is the body of POST /internal/keys/index-mac: the address,
// 1 to 320 bytes, and whether to return the MAC under every loaded key.
type IndexMACRequest struct {
	Address string `json:"address"`
	All     bool   `json:"all"`
}

// IndexMACResponse is the current key's id and the address's index MACs:
// one, or with All the current key's first, then one per previous key in
// key-id order.
type IndexMACResponse struct {
	KeyID string   `json:"key_id"`
	MACs  [][]byte `json:"macs"`
}

// EmailRequest is the body of POST /internal/keys/email. Each op sends
// exactly its own fields: own and directory the session's token hash, link
// the link's token hash, member the session's token hash and the person.
type EmailRequest struct {
	Op             string `json:"op"`
	ActorTokenHash []byte `json:"actor_token_hash,omitempty"`
	LinkHash       []byte `json:"link_hash,omitempty"`
	UserID         string `json:"user_id,omitempty"`
}

// EmailAddress is one person's address in a directory answer.
type EmailAddress struct {
	ID      string `json:"id"`
	Address string `json:"address"`
}

// EmailResponse is an email op's answer: Address for own, link and member,
// Addresses, ordered by id, for directory.
type EmailResponse struct {
	Address   string         `json:"address"`
	Addresses []EmailAddress `json:"addresses"`
}

// Options configure a client.
type Options struct {
	// URL is UPMO_WORKER_URL: https, or http where tlscheck allows it.
	URL string
	// Key is this process's worker audience key, upmo_svc_<audience>_...
	Key string
	// Audience is the worker audience Key belongs to.
	Audience string
	// Development is UPMO_ENV=development.
	Development bool
	// CAFile is UPMO_TLS_CA_FILE, the roots an https worker is checked
	// against. Production requires it for https.
	CAFile string
}

// Client calls the worker's key routes for one audience.
type Client struct {
	base string
	http *http.Client
	// slow is http with the longer provider-test timeout.
	slow *http.Client
	// auth is http with the auth routes' timeout.
	auth *http.Client
}

// Open builds a client. A bad URL, key or CA file is an error, so a process
// cannot start with a client that will never reach the worker.
func Open(o Options) (Client, error) {
	u, err := url.Parse(strings.TrimSpace(o.URL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return Client{}, fmt.Errorf("config: UPMO_WORKER_URL must be https")
	}
	if u.Scheme == "http" && !tlscheck.PlaintextAllowed(o.Development, u.Hostname()) {
		return Client{}, fmt.Errorf("config: UPMO_WORKER_URL must be https")
	}
	derived, err := svcsig.ParseAudienceKey(o.Key, o.Audience)
	if err != nil {
		return Client{}, err
	}
	base, err := tlscheck.ServiceTransport(o.URL, "UPMO_WORKER_URL", o.Development, o.CAFile)
	if err != nil {
		return Client{}, err
	}
	transport, err := svcsig.Transport(base, derived, o.Audience)
	if err != nil {
		return Client{}, err
	}
	// A redirect is a refusal: a key never follows one.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return Client{
		base: u.Scheme + "://" + u.Host,
		http: &http.Client{Transport: transport, Timeout: Timeout, CheckRedirect: noRedirect},
		slow: &http.Client{Transport: transport, Timeout: ProviderTestTimeout, CheckRedirect: noRedirect},
		auth: &http.Client{Transport: transport, Timeout: AuthTimeout, CheckRedirect: noRedirect},
	}, nil
}

// Auth posts raw to one of the worker's /internal/auth/ routes, signed, and
// returns the body of a 200. Any other answer is ErrUnavailable.
func (c Client) Auth(ctx context.Context, path string, raw []byte) ([]byte, error) {
	return c.call(ctx, c.auth, http.MethodPost, path, raw, MaxAuthBody)
}

// Ready reports whether the worker's ring is ready and accepts this key.
func (c Client) Ready(ctx context.Context) error {
	body, err := c.call(ctx, c.http, http.MethodGet, PathReady, nil, MaxBody)
	if err != nil {
		return err
	}
	if string(body) != "ok" {
		return ErrUnavailable
	}
	return nil
}

// Wrap asks for a new data key for kind and ref. Only brain's audience may.
// The caller seals with DataKey and then wipes it.
func (c Client) Wrap(ctx context.Context, kind, ref string) (WrapResponse, error) {
	var out WrapResponse
	if err := c.post(ctx, PathWrap, WrapRequest{Kind: kind, Ref: ref}, &out); err != nil {
		return WrapResponse{}, err
	}
	return out, nil
}

// UnwrapCredential asks for the data key of the credential row in.Ref, as
// gateway. The worker answers only while gateway.dispatch_may_open holds for
// in. A 403 is ErrRefused; any other failure is ErrUnavailable. The caller
// opens the payload and then wipes the key.
func (c Client) UnwrapCredential(ctx context.Context, in GatewayUnwrap) ([]byte, error) {
	raw, err := json.Marshal(UnwrapRequest{Kind: KindCredential, Ref: in.Ref, AccountID: in.AccountID, Adapter: in.Adapter,
		BaseURL: in.BaseURL, PlanKind: in.PlanKind, Mode: in.Mode, Person: in.Person, Team: in.Team})
	if err != nil {
		return nil, ErrUnavailable
	}
	body, status, err := c.do(ctx, c.http, http.MethodPost, PathUnwrap, raw, MaxBody)
	if status == http.StatusForbidden {
		return nil, ErrRefused
	}
	if err != nil {
		return nil, err
	}
	defer clear(body)
	var out UnwrapResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, ErrUnavailable
	}
	return out.DataKey, nil
}

// UnwrapForSandbox asks for the data key of the credential row ref, as
// sandboxd for sandboxID, proving the sandbox with its 32-byte proxy secret.
// The worker answers only while the sandbox's task is live and the ref is
// bound to it. The caller opens the payload and then wipes the key.
func (c Client) UnwrapForSandbox(ctx context.Context, sandboxID, ref string, proxySecret []byte) ([]byte, error) {
	var out UnwrapResponse
	in := UnwrapRequest{Kind: KindCredential, Ref: ref, SandboxID: sandboxID, ProxySecret: proxySecret}
	if err := c.post(ctx, PathUnwrap, in, &out); err != nil {
		return nil, err
	}
	return out.DataKey, nil
}

// ProviderTest asks the worker to probe a saved account with its saved key,
// for the person whose session or API token hashes to actorTokenHash. A
// refusal, like any failure, is ErrUnavailable.
func (c Client) ProviderTest(ctx context.Context, accountID string, actorTokenHash []byte) (ProviderTestResponse, error) {
	raw, err := json.Marshal(ProviderTestRequest{AccountID: accountID, ActorTokenHash: actorTokenHash})
	if err != nil {
		return ProviderTestResponse{}, ErrUnavailable
	}
	body, err := c.call(ctx, c.slow, http.MethodPost, PathProviderTest, raw, MaxProviderTestBody)
	if err != nil {
		return ProviderTestResponse{}, err
	}
	var out ProviderTestResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return ProviderTestResponse{}, ErrUnavailable
	}
	return out, nil
}

// VerifyPassword asks the worker to check password for the person behind
// the address email. An unknown, disabled or password-less person is no
// match. A 429 is ErrLimited; any other failure is ErrUnavailable.
func (c Client) VerifyPassword(ctx context.Context, email, password string) (match, rehash bool, err error) {
	return c.verifyPassword(ctx, PasswordVerifyRequest{Email: email, Password: password})
}

// VerifyPasswordForSession asks the worker to check password for the
// enabled person whose unexpired session hashes to tokenHash.
func (c Client) VerifyPasswordForSession(ctx context.Context, tokenHash []byte, password string) (match, rehash bool, err error) {
	return c.verifyPassword(ctx, PasswordVerifyRequest{ActorTokenHash: tokenHash, Password: password})
}

func (c Client) verifyPassword(ctx context.Context, in PasswordVerifyRequest) (bool, bool, error) {
	// The password goes to the worker, which checks it; the body is wiped.
	raw, err := json.Marshal(in) // #nosec G117 -- the password is the payload this call exists to send
	if err != nil {
		return false, false, ErrUnavailable
	}
	defer clear(raw)
	body, status, err := c.do(ctx, c.http, http.MethodPost, PathPasswordVerify, raw, MaxBody)
	if status == http.StatusTooManyRequests {
		return false, false, ErrLimited
	}
	if err != nil {
		return false, false, err
	}
	var out PasswordVerifyResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return false, false, ErrUnavailable
	}
	return out.Match, out.Rehash, nil
}

// IndexMAC asks for the index MACs of address, as brain: the current key's
// alone, or with all every loaded key's, the current one first. A 429 is
// ErrLimited; any other failure is ErrUnavailable.
func (c Client) IndexMAC(ctx context.Context, address string, all bool) (keyID string, macs [][]byte, err error) {
	raw, err := json.Marshal(IndexMACRequest{Address: address, All: all})
	if err != nil {
		return "", nil, ErrUnavailable
	}
	body, status, err := c.do(ctx, c.http, http.MethodPost, PathIndexMAC, raw, MaxBody)
	if status == http.StatusTooManyRequests {
		return "", nil, ErrLimited
	}
	if err != nil {
		return "", nil, err
	}
	defer clear(body)
	var out IndexMACResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", nil, ErrUnavailable
	}
	return out.KeyID, out.MACs, nil
}

// Email asks the worker to open the address in, as brain. A 403 is
// ErrRefused, a 429 ErrLimited, and any other failure ErrUnavailable.
func (c Client) Email(ctx context.Context, in EmailRequest) (EmailResponse, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return EmailResponse{}, ErrUnavailable
	}
	body, status, err := c.do(ctx, c.http, http.MethodPost, PathEmail, raw, MaxEmailBody)
	switch {
	case status == http.StatusForbidden:
		return EmailResponse{}, ErrRefused
	case status == http.StatusTooManyRequests:
		return EmailResponse{}, ErrLimited
	case err != nil:
		return EmailResponse{}, err
	}
	defer clear(body)
	var out EmailResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return EmailResponse{}, ErrUnavailable
	}
	return out, nil
}

func (c Client) post(ctx context.Context, path string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return ErrUnavailable
	}
	body, err := c.call(ctx, c.http, http.MethodPost, path, raw, MaxBody)
	if err != nil {
		return err
	}
	defer clear(body)
	if err := json.Unmarshal(body, out); err != nil {
		return ErrUnavailable
	}
	return nil
}

// call sends one signed request and returns the body of a 200. Anything else
// is ErrUnavailable with no bytes.
func (c Client) call(ctx context.Context, client *http.Client, method, path string, raw []byte, limit int64) ([]byte, error) {
	body, _, err := c.do(ctx, client, method, path, raw, limit)
	return body, err
}

// do is call that also returns the status, 0 when there was no answer.
func (c Client) do(ctx context.Context, client *http.Client, method, path string, raw []byte, limit int64) ([]byte, int, error) {
	if client == nil {
		return nil, 0, ErrUnavailable
	}
	var reader io.Reader = http.NoBody
	if raw != nil {
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, 0, ErrUnavailable
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, ErrUnavailable
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || res.StatusCode != http.StatusOK || int64(len(body)) > limit {
		clear(body)
		return nil, res.StatusCode, ErrUnavailable
	}
	return body, res.StatusCode, nil
}
