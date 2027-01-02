// Package gateway is brain's knowledge client for the model gateway Embed and Chat RPCs.
// It signs each call with the service HMAC and does not import the gateway process.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	gatewayapi "github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
)

const (
	pathChat  = "/upmo.gateway.v1.Gateway/Chat"
	pathEmbed = "/upmo.gateway.v1.Gateway/Embed"

	maxEmbedReply    = 8 << 20
	maxChatReply     = 64 << 10
	chatOutputTokens = 1024
)

// Client embeds knowledge text with the workspace embedding model and asks the distill route.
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
type HTTPError struct {
	Status    int
	embedSize int
}

func (e HTTPError) EmbedSize() int { return e.embedSize }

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

// Chat asks the distill route for one answer in a person's name.
func (c Client) Chat(ctx context.Context, userID, system, prompt string) (string, error) {
	if userID == "" || prompt == "" {
		return "", fmt.Errorf("knowledge: chat input")
	}
	payload, err := c.send(ctx, pathChat, map[string]any{
		"route":             app.DistillRoute,
		"system":            system,
		"prompt":            prompt,
		"user_id":           userID,
		"source":            gatewayapi.SourceKnowledge,
		"max_output_tokens": chatOutputTokens,
	}, maxChatReply)
	if err != nil {
		return "", err
	}
	var out struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(payload, &out); err != nil || out.Text == nil {
		return "", fmt.Errorf("knowledge: gateway body")
	}
	return *out.Text, nil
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

// post is an embed call: there a 409 means no embedding model is set.
func (c Client) post(ctx context.Context, path string, body any, dest any) error {
	payload, err := c.send(ctx, path, body, maxEmbedReply)
	if err != nil {
		var refused HTTPError
		if errors.As(err, &refused) && refused.Status == http.StatusConflict {
			return app.ErrNoEmbeddingModel
		}
		return err
	}
	if err := json.Unmarshal(payload, dest); err != nil {
		return fmt.Errorf("knowledge: gateway body")
	}
	return nil
}

// send posts body and returns at most limit bytes of a 200 reply. Any other
// status, a redirect included, is an HTTPError.
func (c Client) send(ctx context.Context, path string, body any, limit int64) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("knowledge: gateway: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		refused := HTTPError{Status: res.StatusCode}
		if path == pathEmbed && res.StatusCode == http.StatusUnprocessableEntity {
			refused.embedSize, _ = strconv.Atoi(res.Header.Get(gatewayapi.EmbedSizeHeader))
		}
		return nil, refused
	}
	payload, err := io.ReadAll(io.LimitReader(res.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("knowledge: gateway: %w", err)
	}
	return payload, nil
}
