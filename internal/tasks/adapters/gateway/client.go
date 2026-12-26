package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	gatewayapi "github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
)

const pathChatStream = "/upmo.gateway.v1.Gateway/ChatStream"

var ErrCut = errors.New("tasks: gateway stream was cut")
var ErrTransport = errors.New("tasks: gateway transport failed")

const ClassLimitReached = "limit_reached"

type GatewayError struct {
	Class      string
	StatusCode int
	Model      string
	Message    string
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("tasks: gateway %s (%d)", e.Class, e.StatusCode)
}

type Client struct {
	base string
	http *http.Client
}

func Open(baseURL, serviceKey string, development bool, caFile string) (Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return Client{}, fmt.Errorf("tasks: gateway url")
	}
	key, err := svcsig.ParseAudienceKey(serviceKey, svcsig.AudienceGateway)
	if err != nil {
		return Client{}, err
	}
	base, err := tlscheck.ServiceTransport(baseURL, "UPMO_GATEWAY_URL", development, caFile)
	if err != nil {
		return Client{}, err
	}
	transport, err := svcsig.Transport(base, key, svcsig.AudienceGateway)
	if err != nil {
		return Client{}, err
	}
	return Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{Transport: transport, CheckRedirect: tlscheck.NoRedirect}}, nil
}

type Request struct {
	TaskID, RunID, AgentID, UserID, TeamID string
	ClaimToken                             string
	Route, System                          string
	PinProvider, PinModel                  string
	PinAccount, RouteID                    string
	DefaultRoute, Stored                   bool
	Tools                                  []agentloop.ToolDef
	Messages                               []agentloop.Message
	MaxOutputTokens                        int
}

type Done struct {
	Text          string               `json:"-"`
	Model         string               `json:"model"`
	InputTokens   int                  `json:"input_tokens"`
	OutputTokens  int                  `json:"output_tokens"`
	CacheRead     int                  `json:"cache_read"`
	CacheWrite    int                  `json:"cache_write"`
	Reasoning     int                  `json:"reasoning"`
	CostMicroUSD  *int64               `json:"cost_micro_usd"`
	ContextWindow int                  `json:"context_window"`
	StopReason    string               `json:"stop_reason"`
	ToolCalls     []agentloop.ToolCall `json:"tool_calls"`
}

type Attempt struct {
	FailedModel  string `json:"failed_model"`
	FailureClass string `json:"failure_class"`
	NextModel    string `json:"next_model"`
}

func validID(v string) bool {
	_, err := uuid.Parse(v)
	return err == nil && len(v) == 36
}

// Complete runs one model call. onDelta, when not nil, is called with each
// text delta as it arrives, on the calling goroutine.
func (c Client) Complete(ctx context.Context, req Request, onDelta func(string)) (Done, error) {
	if !validID(req.TaskID) || !validID(req.ClaimToken) || !validID(req.RunID) || !validID(req.AgentID) || !validID(req.UserID) || (req.TeamID != "" && !validID(req.TeamID)) || strings.TrimSpace(req.Route) == "" || strings.TrimSpace(req.Route) != req.Route || (req.PinAccount != "" && req.PinProvider != "") {
		return Done{}, fmt.Errorf("tasks: invalid gateway request")
	}
	if req.MaxOutputTokens <= 0 {
		req.MaxOutputTokens = 4096
	}
	tools := make([]map[string]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "schema": t.Schema})
	}
	body := map[string]any{
		"route": req.Route, "source": gatewayapi.SourceTask, "source_id": req.TaskID,
		"claim_token": req.ClaimToken, "run_id": req.RunID, "agent_id": req.AgentID, "user_id": req.UserID,
		"system": req.System, "tools": tools, "messages": req.Messages,
		"max_output_tokens": req.MaxOutputTokens,
	}
	if req.TeamID != "" {
		body["team_id"] = req.TeamID
	}
	if req.DefaultRoute {
		body["default_route"] = true
	}
	if req.Stored {
		body["stored"] = true
	}
	if req.RouteID != "" {
		body["route_id"] = req.RouteID
	}
	switch {
	case req.PinAccount != "" && req.PinModel != "":
		body["pin"] = map[string]string{"account_id": req.PinAccount, "model": req.PinModel}
	case req.PinProvider != "" && req.PinModel != "":
		body["pin"] = map[string]string{"provider": req.PinProvider, "model": req.PinModel}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Done{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+pathChatStream, bytes.NewReader(raw))
	if err != nil {
		return Done{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(httpReq)
	if err != nil {
		return Done{}, fmt.Errorf("%w: %w", ErrTransport, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		class := "caller"
		if res.StatusCode == http.StatusTooManyRequests {
			class = ClassLimitReached
		} else if res.StatusCode >= 500 {
			class = "transient"
		}
		return Done{}, &GatewayError{Class: class, StatusCode: res.StatusCode, Message: strings.TrimSpace(string(message))}
	}
	r := bufio.NewReader(res.Body)
	var text strings.Builder
	for {
		line, readErr := r.ReadString('\n')
		if value := strings.TrimSpace(line); value != "" {
			var frame struct {
				Delta   *string  `json:"delta"`
				Attempt *Attempt `json:"attempt"`
				Done    *Done    `json:"done"`
				Error   *struct {
					Class   string `json:"failure_class"`
					Model   string `json:"model"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(value), &frame); err != nil {
				return Done{}, &GatewayError{Class: "internal", StatusCode: res.StatusCode, Message: "invalid gateway frame"}
			}
			switch {
			case frame.Delta != nil:
				text.WriteString(*frame.Delta)
				if onDelta != nil {
					onDelta(*frame.Delta)
				}
			case frame.Done != nil:
				frame.Done.Text = text.String()
				return *frame.Done, nil
			case frame.Error != nil:
				return Done{}, &GatewayError{Class: frame.Error.Class, StatusCode: res.StatusCode, Model: frame.Error.Model, Message: frame.Error.Message}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if text.Len() > 0 {
					return Done{}, ErrCut
				}
			}
			return Done{}, ErrCut
		}
	}
}
