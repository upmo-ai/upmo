// Package gateway is brain's knowledge client for the model gateway Embed RPC.
// It signs each call with the service HMAC and does not import the gateway process.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	gatewayapi "github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
)

const pathEmbed = "/upmo.gateway.v1.Gateway/Embed"

// Client embeds knowledge text with the workspace embedding model.
type Client struct {
	base string
	http *http.Client
}

// Call is one person's embed calls (ledger attribution).
type Call struct {
	client Client
	userID string
}

// ReindexCall embeds text only for a running embedding reindex.
type ReindexCall struct{ client Client }

// HTTPError keeps the gateway status for worker jobs that have distinct
// failure handling for a refused reindex account.
type HTTPError struct{ Status int }

func (e HTTPError) Error() string { return fmt.Sprintf("knowledge: gateway %d", e.Status) }

func (e HTTPError) StatusCode() int { return e.Status }

// Open builds a client. baseURL is the install setting and serviceKey the
// gateway key (UPMO_GATEWAY_KEY).
// development and caFile (UPMO_TLS_CA_FILE) decide the TLS the gateway must offer.
func Open(baseURL, serviceKey string, development bool, caFile string) (Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return Client{}, fmt.Errorf("knowledge: gateway url")
	}
	derived, err := svcsig.ParseAudienceKey(serviceKey, svcsig.AudienceGateway)
	if err != nil {
		return Client{}, err
	}
	base, err := tlscheck.ServiceTransport(baseURL, "UPMO_GATEWAY_URL", development, caFile)
	if err != nil {
		return Client{}, err
	}
	transport, err := svcsig.Transport(base, derived, svcsig.AudienceGateway)
	if err != nil {
		return Client{}, err
	}
	return Client{
		base: strings.TrimRight(baseURL, "/"),
		http: &http.Client{Transport: transport, CheckRedirect: tlscheck.NoRedirect},
	}, nil
}

// For binds the client to one person. The gateway ledger records that id.
func (c Client) For(userID string) app.Embedder {
	return Call{client: c, userID: userID}
}

// Reindex binds the client to the system-only gateway reindex request.
func (c Client) Reindex() ReindexCall { return ReindexCall{client: c} }

// Test calls one candidate embedding account with the gateway's fixed input.
func (c Client) Test(ctx context.Context, userID, accountID, model string) error {
	if userID == "" || accountID == "" || model == "" {
		return fmt.Errorf("knowledge: test embed input")
	}
	return c.post(ctx, pathEmbed, map[string]any{
		"user_id": userID,
		"source":  gatewayapi.SourceSystem,
		"test":    map[string]string{"account_id": accountID, "model": model},
	}, &struct{}{})
}

// Embed implements app.Embedder for one person.
func (c Call) Embed(ctx context.Context, texts []string) (string, [][]float32, error) {
	if c.userID == "" || len(texts) == 0 {
		return "", nil, fmt.Errorf("knowledge: embed input")
	}
	var out struct {
		Model   string      `json:"model"`
		Vectors [][]float64 `json:"vectors"`
	}
	if err := c.client.post(ctx, pathEmbed, map[string]any{
		"inputs":  texts,
		"user_id": c.userID,
		"source":  gatewayapi.SourceKnowledge,
	}, &out); err != nil {
		return "", nil, err
	}
	return out.Model, floatVectors(out.Vectors), nil
}

// Embed implements an embedding worker's batch call.
func (c ReindexCall) Embed(ctx context.Context, texts []string) (string, [][]float32, error) {
	if len(texts) == 0 {
		return "", nil, fmt.Errorf("knowledge: embed input")
	}
	var out struct {
		Model   string      `json:"model"`
		Vectors [][]float64 `json:"vectors"`
	}
	if err := c.client.post(ctx, pathEmbed, map[string]any{
		"inputs": texts, "reindex": true, "source": gatewayapi.SourceSystem,
	}, &out); err != nil {
		return "", nil, err
	}
	return out.Model, floatVectors(out.Vectors), nil
}

func floatVectors(rows [][]float64) [][]float32 {
	vectors := make([][]float32, len(rows))
	for i, row := range rows {
		vectors[i] = make([]float32, len(row))
		for j, n := range row {
			vectors[i][j] = float32(n)
		}
	}
	return vectors
}

func (c Client) post(ctx context.Context, path string, body any, dest any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("knowledge: gateway: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("knowledge: gateway: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusConflict {
			return app.ErrNoEmbeddingModel
		}
		return HTTPError{Status: res.StatusCode}
	}
	if err := json.Unmarshal(payload, dest); err != nil {
		return fmt.Errorf("knowledge: gateway body")
	}
	return nil
}
