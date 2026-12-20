// Package openrouter is OpenRouter's PKCE key exchange: the one call that
// trades a sign-in code for the key OpenRouter minted for a person.
package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/wire"
	"github.com/upmo-ai/upmo/internal/platform/netguard"
)

const (
	// keysURL is where OpenRouter trades a sign-in code for a key.
	keysURL = "https://openrouter.ai/api/v1/auth/keys"

	// maxKeyBody caps how many bytes of OpenRouter's answer are read.
	maxKeyBody = 64 << 10
)

// errNoKey is every failed exchange. It carries no text from OpenRouter.
var errNoKey = errors.New("openrouter: no key issued")

// Keys trades a sign-in code for the key OpenRouter minted.
type Keys struct {
	// Client carries the exchange: the strict netguard transport, no redirect
	// followed, and a timeout on the whole call. Tests swap its Transport to
	// reach a fake server and may shorten its Timeout.
	Client *http.Client
	// URL overrides keysURL for tests. Production leaves it empty.
	URL string
}

// NewKeys returns the exchange on the production client. It is its own client,
// not the shared strict one, which has no timeout.
func NewKeys() *Keys {
	refuseRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Keys{Client: &http.Client{
		Transport:     (&netguard.Guard{}).Transport(),
		Timeout:       10 * time.Second,
		CheckRedirect: refuseRedirect,
	}}
}

// Exchange posts the code and the verifier of its challenge and returns the
// key OpenRouter minted. Only a 200 that is a JSON object of at most 64 KiB
// with a non-blank "key" succeeds; every other answer is errNoKey.
func (k *Keys) Exchange(ctx context.Context, code, verifier string) (string, error) {
	body, err := json.Marshal(map[string]string{"code": code, "code_verifier": verifier, "code_challenge_method": "S256"})
	if err != nil {
		return "", errNoKey
	}
	endpoint := keysURL
	if k.URL != "" {
		endpoint = k.URL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errNoKey
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := k.Client.Do(req)
	if err != nil {
		return "", errNoKey
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", errNoKey
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxKeyBody+1))
	if err != nil {
		return "", errNoKey
	}
	var answer struct {
		Key string `json:"key"`
	}
	if len(raw) > maxKeyBody || wire.DecodeStrictObject(raw, &answer) != nil || strings.TrimSpace(answer.Key) == "" {
		return "", errNoKey
	}
	return answer.Key, nil
}
