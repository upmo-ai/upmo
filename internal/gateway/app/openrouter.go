package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// OpenRouter's sign-in: where the browser authorizes, where it returns to, how
// long one started sign-in may be finished, and how many one person keeps.
const (
	// openRouterAuthURL is where the browser authorizes.
	openRouterAuthURL = "https://openrouter.ai/auth"
	// openRouterStateTTL is how long a started sign-in may be finished.
	openRouterStateTTL = 10 * time.Minute

	// openRouterCallback is the page OpenRouter returns the browser to.
	openRouterCallback = "/settings/providers/openrouter/callback"
	// openRouterPendingMost is how many sign-ins one person may keep pending.
	openRouterPendingMost = 5
)

// Why an OpenRouter sign-in was refused. Each has a fixed plain message in the
// HTTP layer; none carries a key or text from OpenRouter.
var (
	// ErrOpenRouterNotSetUp is a server with no public URL, so no address for
	// OpenRouter to return the browser to.
	ErrOpenRouterNotSetUp = errors.New("gateway: openrouter sign-in is not set up")
	// ErrOpenRouterExpired is a sign-in that is unknown, spent, expired, or
	// another person's.
	ErrOpenRouterExpired = errors.New("gateway: openrouter sign-in expired")
	// ErrOpenRouterNoKey is a sign-in OpenRouter issued no key for.
	ErrOpenRouterNoKey = errors.New("gateway: openrouter issued no key")
)

// OpenRouter is the OpenRouter sign-in behind the provider routes. Start keeps
// one pending sign-in per state; Finish spends it.
// shortcut: pending sign-ins live in one brain's memory, so a restart or a
// second replica loses them and the person starts again; keep them in a shared
// store once the brain runs as more than one replica.
type OpenRouter struct {
	// PublicURL is the browser origin OpenRouter returns the browser to.
	PublicURL string
	// Exchange trades a code and the verifier of its challenge for the key
	// OpenRouter minted.
	Exchange func(ctx context.Context, code, verifier string) (string, error)
	// Now is the clock. Nil is time.Now. Tests set it.
	Now func() time.Time

	mu      sync.Mutex
	pending map[string]openRouterSignIn
}

// openRouterSignIn is one pending sign-in: who started it, the verifier its
// code is traded with, and when it stops being usable.
type openRouterSignIn struct {
	user, verifier string
	expires        time.Time
}

// OpenRouterStart is the answer to Start: the address the browser opens and
// the state its callback carries back.
type OpenRouterStart struct {
	AuthURL string `json:"auth_url"`
	State   string `json:"state"`
}

// OpenRouterFinish is what the callback page sends: the state and code
// OpenRouter returned, and the name and sharing chosen on the form.
type OpenRouterFinish struct {
	State      string
	Code       string
	Name       string
	Visibility string
	TeamIDs    []string
}

func (o *OpenRouter) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Start begins a sign-in for user and returns the address the browser opens
// and the state its callback carries back.
func (o *OpenRouter) Start(user string) (OpenRouterStart, error) {
	if o.PublicURL == "" {
		return OpenRouterStart{}, ErrOpenRouterNotSetUp
	}
	verifier, err := openRouterToken()
	if err != nil {
		return OpenRouterStart{}, err
	}
	state, err := openRouterToken()
	if err != nil {
		return OpenRouterStart{}, err
	}
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pending == nil {
		o.pending = map[string]openRouterSignIn{}
	}
	// Every start forgets the sign-ins that expired, whoever started them,
	// and keeps each person to a few: the oldest goes when there are too many.
	oldest, mine := "", 0
	for s, sign := range o.pending {
		switch {
		case now.After(sign.expires):
			delete(o.pending, s)
		case sign.user == user:
			mine++
			if oldest == "" || sign.expires.Before(o.pending[oldest].expires) {
				oldest = s
			}
		}
	}
	if mine >= openRouterPendingMost {
		delete(o.pending, oldest)
	}
	o.pending[state] = openRouterSignIn{user: user, verifier: verifier, expires: now.Add(openRouterStateTTL)}

	q := url.Values{}
	q.Set("callback_url", o.PublicURL+openRouterCallback+"?"+url.Values{"state": {state}}.Encode())
	q.Set("code_challenge", openRouterChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	address := openRouterAuthURL + "?" + q.Encode()
	return OpenRouterStart{AuthURL: address, State: state}, nil
}

// Finish spends the sign-in state began for user. It trades the code for the
// key OpenRouter minted and adds the account through providers, so every rule
// of Add holds and the key is sealed there. Provider, adapter and base URL are
// the vendor row's and the plan is metered; none comes from the request. A
// blank name is "OpenRouter".
func (o *OpenRouter) Finish(ctx context.Context, user string, in OpenRouterFinish, providers Providers) (domain.Provider, error) {
	sign, err := o.take(user, in.State)
	if err != nil {
		return domain.Provider{}, err
	}
	// A missing row fails closed: Add refuses an unknown adapter.
	vendor, _ := domain.VendorFor("openrouter")
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "OpenRouter"
	}
	if in.Visibility == "" || in.Visibility == domain.VisibilityPrivate {
		accounts, err := providers.List(ctx, user)
		if err != nil {
			return domain.Provider{}, err
		}
		for _, account := range accounts {
			if account.Name == name && account.OwnerUserID == user && visibilityOf(account) == domain.VisibilityPrivate {
				// shortcut: a race between the check and Add can still orphan one key; shared names are left to Add.
				return domain.Provider{}, ErrDuplicate
			}
		}
	}
	key, err := o.Exchange(ctx, in.Code, sign.verifier)
	if err != nil {
		return domain.Provider{}, ErrOpenRouterNoKey
	}
	return providers.Add(ctx, user, NewProvider{
		Provider:   vendor.Key,
		Name:       name,
		Adapter:    vendor.Adapter,
		PlanKind:   domain.PlanMetered,
		BaseURL:    vendor.BaseURL,
		APIKey:     key,
		Visibility: in.Visibility,
		TeamIDs:    in.TeamIDs,
	})
}

// take removes and returns the pending sign-in state began for user. An
// unknown state, or one another person began, is refused and left as it is. A
// spent state is unknown, and one that expired is refused and removed.
func (o *OpenRouter) take(user, state string) (openRouterSignIn, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	sign, ok := o.pending[state]
	if !ok || sign.user != user {
		return openRouterSignIn{}, ErrOpenRouterExpired
	}
	delete(o.pending, state)
	if o.now().After(sign.expires) {
		return openRouterSignIn{}, ErrOpenRouterExpired
	}
	return sign, nil
}

// openRouterToken is 32 random bytes as base64url, which needs no padding.
func openRouterToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("gateway: openrouter random token")
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// openRouterChallenge is the S256 code challenge of a verifier.
func openRouterChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
