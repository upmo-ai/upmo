package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
)

const (
	PathChat       = "/upmo.gateway.v1.Gateway/Chat"
	PathChatStream = "/upmo.gateway.v1.Gateway/ChatStream"
	PathDecide     = "/upmo.gateway.v1.Gateway/Decide"
	PathEmbed      = "/upmo.gateway.v1.Gateway/Embed"
	PathModels     = "/upmo.gateway.v1.Gateway/Models"
)

// Handler serves the JSON debug surface on the Connect paths.
type Handler struct {
	Dispatch app.Dispatch
	Names    func(r *http.Request) ([]string, error)
	// Log records stream failures. It never receives a key.
	Log *slog.Logger
}

type actorBody struct {
	UserID       string `json:"user_id"`
	AgentID      string `json:"agent_id"`
	RunID        string `json:"run_id"`
	ParentRunID  string `json:"parent_run_id"`
	TeamID       string `json:"team_id"`
	Source       string `json:"source"`
	SourceID     string `json:"source_id"`
	AutomationID string `json:"automation_id"`

	// ClaimToken stays raw so an omitted key, null, "" and a non-string differ.
	ClaimToken json.RawMessage `json:"claim_token"`
}

// claimToken is the canonical task claim token, or "" when the key is absent
// or not a UUID string.
func (a actorBody) claimToken() string {
	var token string
	if json.Unmarshal(a.ClaimToken, &token) != nil {
		return ""
	}
	parsed, err := uuid.Parse(token)
	if err != nil {
		return ""
	}
	return parsed.String()
}

func canonicalUUID(id string) string {
	if parsed, err := uuid.Parse(id); err == nil {
		return parsed.String()
	}
	return id
}

func (a actorBody) principal() domain.Principal {
	return domain.Principal{
		User:         canonicalUUID(a.UserID),
		Agent:        a.AgentID,
		Run:          a.RunID,
		Parent:       a.ParentRunID,
		TeamID:       canonicalUUID(a.TeamID),
		Source:       a.Source,
		SourceID:     a.SourceID,
		AutomationID: a.AutomationID,
		ClaimToken:   a.claimToken(),
	}
}

func (a actorBody) check() error {
	if a.Source == "" || (a.UserID == "" && a.Source != domain.SourceSystem) {
		return domain.Invalid("A source and payer are required unless the source is system.")
	}
	if !domain.ValidSource(a.Source) {
		return domain.Invalid("Choose a valid source.")
	}
	for _, id := range []string{a.UserID, a.SourceID, a.AutomationID} {
		if id != "" {
			if _, err := uuid.Parse(id); err != nil {
				return domain.Invalid("Use valid IDs for the payer and source.")
			}
		}
	}
	if a.Source == domain.SourceAutomation && a.AutomationID == "" {
		return domain.Invalid("An automation source needs an automation ID.")
	}
	if a.ClaimToken != nil && (a.claimToken() == "" || a.Source != domain.SourceTask || a.SourceID == "") {
		return domain.Invalid("Use a valid claim token for a task source.")
	}
	return nil
}

type decideBody struct {
	Route         string   `json:"route"`
	Kind          string   `json:"kind"`
	Prompt        string   `json:"prompt"`
	Options       []string `json:"options"`
	CredentialRef string   `json:"credential_ref"`
	actorBody
}

type embedBody struct {
	Route         string   `json:"route"`
	Inputs        []string `json:"inputs"`
	CredentialRef string   `json:"credential_ref"`
	Reindex       bool     `json:"reindex"`
	Test          *struct {
		AccountID string `json:"account_id"`
		Model     string `json:"model"`
	} `json:"test"`
	actorBody
}

func (b embedBody) check() error {
	if b.Test != nil {
		if b.Route != "" || b.CredentialRef != "" || b.Reindex || len(b.Inputs) != 0 || b.UserID == "" || b.Source != domain.SourceSystem ||
			b.Test.AccountID == "" || b.Test.Model == "" {
			return domain.ErrTestEmbedBody
		}
		if err := b.actorBody.check(); err != nil {
			return domain.ErrTestEmbedBody
		}
		return nil
	}
	if b.Reindex {
		if b.Route != "" || b.CredentialRef != "" || b.UserID != "" || b.Source != domain.SourceSystem {
			return domain.ErrReindexEmbedBody
		}
	}
	return b.actorBody.check()
}

type chatBody struct {
	Route           string            `json:"route"`
	Prompt          string            `json:"prompt"`
	System          string            `json:"system"`
	Tools           []domain.Tool     `json:"tools"`
	AllowTools      []string          `json:"allow_tools"`
	CoreTools       bool              `json:"core_tools"`
	Bundle          string            `json:"bundle"`
	Messages        []domain.Message  `json:"messages"`
	ToolChoice      domain.ToolChoice `json:"tool_choice"`
	CredentialRef   string            `json:"credential_ref"`
	MaxOutputTokens int               `json:"max_output_tokens"`
	// Pin, on a stream, is the account and model tried before the route.
	Pin *pinBody `json:"pin"`
	// DefaultRoute, on a chat stream, says Route is the install's default, so
	// a missing route is served from the person's own accounts.
	DefaultRoute bool `json:"default_route"`
	// Stored, on a chat stream, says the pin or RouteID is the person's saved
	// default: a stale one is skipped instead of refused. Only the chat worker
	// sets it. Both stay raw so an explicit null is told from an absent field.
	Stored  json.RawMessage `json:"stored"`
	RouteID json.RawMessage `json:"route_id"`
	// NoFallback, on a stored chat stream, says a stale or used-up saved
	// choice ends the call instead of falling back. Raw like Stored.
	NoFallback json.RawMessage `json:"no_fallback"`
	actorBody
}

// errStoredChoice is a stored chat choice outside the accepted shapes.
var errStoredChoice = domain.Invalid("Use a valid stored chat choice.")

// errBadBody is a body that does not decode, answered as "bad request".
var errBadBody = errors.New("bad request")

// storedChoice reads the stored choice of a chat body: whether it is stored,
// the saved route id, and whether it may fall back. A field of the wrong JSON
// type is errBadBody; a shape outside the stored rules, any stored choice off
// a chat stream, and no_fallback without a stored choice are errStoredChoice.
func (b chatBody) storedChoice(stream bool) (stored bool, routeID string, noFallback bool, err error) {
	if b.Stored == nil && b.RouteID == nil && b.NoFallback == nil {
		return false, "", false, nil
	}
	if !stream {
		return false, "", false, errStoredChoice
	}
	if isNull(b.Stored) || isNull(b.RouteID) || isNull(b.NoFallback) {
		return false, "", false, errStoredChoice
	}
	if b.Stored != nil {
		if json.Unmarshal(b.Stored, &stored) != nil {
			return false, "", false, errBadBody
		}
	}
	if b.RouteID != nil {
		if json.Unmarshal(b.RouteID, &routeID) != nil {
			return false, "", false, errBadBody
		}
	}
	if b.NoFallback != nil {
		if json.Unmarshal(b.NoFallback, &noFallback) != nil {
			return false, "", false, errBadBody
		}
	}
	if !stored {
		if b.RouteID != nil || b.NoFallback != nil {
			return false, "", false, errStoredChoice
		}
		return false, "", false, nil
	}
	if !stream || (b.Source != domain.SourceChat && !b.taskClaim()) || !isUUID(b.UserID) || b.CredentialRef != "" || !b.DefaultRoute {
		return false, "", false, errStoredChoice
	}
	if _, err := domain.CleanRouteName(b.Route); err != nil {
		return false, "", false, errStoredChoice
	}
	pin := b.pin()
	switch {
	case b.RouteID != nil:
		// A saved route is sent by id with no pin.
		if !pin.IsZero() || b.Pin != nil || !isUUID(routeID) {
			return false, "", false, errStoredChoice
		}
		return true, canonicalUUID(routeID), noFallback, nil
	default:
		// A saved model is an account and a model, never a provider name.
		if b.Pin == nil || pin.Provider != "" || pin.AccountID == "" || pin.Check() != nil {
			return false, "", false, errStoredChoice
		}
		return true, "", noFallback, nil
	}
}

// taskClaim says a body is a task's turn under its run claim: source task
// with a source id and a claim token. Only such a task call gets what a chat
// call gets on the default route.
func (b chatBody) taskClaim() bool {
	return b.Source == domain.SourceTask && b.SourceID != "" && b.claimToken() != ""
}

// errTaskDefault is a task's default-route call without its run claim, a
// user ID or with a credential ref.
var errTaskDefault = domain.Invalid("Use a valid task default route call.")

// taskDefault refuses a task's default-route call that is not under its run
// claim, for a person, with no credential ref.
func (b chatBody) taskDefault() error {
	if b.Source == domain.SourceTask && b.DefaultRoute && (!b.taskClaim() || !isUUID(b.UserID) || b.CredentialRef != "") {
		return errTaskDefault
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return raw != nil && strings.TrimSpace(string(raw)) == "null"
}

func isUUID(id string) bool {
	_, err := uuid.Parse(id)
	return err == nil && len(id) == 36
}

func chatInput(body chatBody) domain.Input {
	in := domain.Input{
		Tools:           body.Tools,
		AllowTools:      body.AllowTools,
		CoreTools:       body.CoreTools,
		Bundle:          body.Bundle,
		System:          body.System,
		Messages:        body.Messages,
		ToolChoice:      body.ToolChoice,
		MaxOutputTokens: body.MaxOutputTokens,
	}
	if len(in.Messages) == 0 && body.Prompt != "" {
		in.Messages = []domain.Message{{Role: domain.RoleUser, Text: body.Prompt}}
	}
	return in
}

// pinBody is the optional pin of a chat stream: a model on an account, or on
// a provider the gateway resolves for the person.
type pinBody struct {
	AccountID string `json:"account_id"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
}

func (b chatBody) pin() domain.Pin {
	if b.Pin == nil {
		return domain.Pin{}
	}
	return domain.Pin{AccountID: b.Pin.AccountID, Provider: b.Pin.Provider, Model: b.Pin.Model}
}

func (h Handler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("POST "+PathChat, h.chat)
	mux.HandleFunc("POST "+PathChatStream, h.chatStream)
	mux.HandleFunc("POST "+PathDecide, h.decide)
	mux.HandleFunc("POST "+PathEmbed, h.embed)
	mux.HandleFunc("GET "+PathModels, h.models)
}

type usageSummary struct {
	InputTokens   int      `json:"input_tokens"`
	OutputTokens  int      `json:"output_tokens"`
	CacheRead     int      `json:"cache_read"`
	CacheWrite    int      `json:"cache_write"`
	Reasoning     int      `json:"reasoning"`
	Arrived       bool     `json:"arrived"`
	CostUSD       *float64 `json:"cost_usd"`
	CostMicroUSD  *int64   `json:"cost_micro_usd"`
	ContextWindow int      `json:"context_window"`
}

func toUsageSummary(u domain.Usage, costUSD *float64, costMicroUSD *int64, ctxWindow int) usageSummary {
	return usageSummary{
		InputTokens:   u.Input,
		OutputTokens:  u.Output,
		CacheRead:     u.CacheRead,
		CacheWrite:    u.CacheWrite,
		Reasoning:     u.Reasoning,
		Arrived:       u.Arrived,
		CostUSD:       costUSD,
		CostMicroUSD:  costMicroUSD,
		ContextWindow: ctxWindow,
	}
}

type decideResponse struct {
	YesNo  bool         `json:"yes"`
	Choice string       `json:"choice"`
	Usage  usageSummary `json:"usage"`
}

type chatResponse struct {
	Text          string            `json:"text"`
	ToolCalls     []domain.ToolCall `json:"tool_calls,omitempty"`
	StopReason    string            `json:"stop_reason,omitempty"`
	Model         string            `json:"model"`
	Usage         domain.Usage      `json:"usage"`
	CostUSD       *float64          `json:"cost_usd"`
	CostMicroUSD  *int64            `json:"cost_micro_usd"`
	ContextWindow int               `json:"context_window"`
	PriceSource   string            `json:"price_source,omitempty"`
	Estimated     bool              `json:"estimated"`
}

func (h Handler) decide(w http.ResponseWriter, r *http.Request) {
	var body decideBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpserver.Fail(w, nil, "bad request", http.StatusBadRequest, err)
		return
	}
	if err := body.check(); err != nil {
		httpserver.Fail(w, nil, err.Error(), http.StatusBadRequest, err)
		return
	}
	result, err := h.Dispatch.DecideCall(r.Context(), body.Route, body.CredentialRef, body.principal(), domain.DecideRequest{
		Kind:    domain.Decision(body.Kind),
		Prompt:  body.Prompt,
		Options: body.Options,
	})
	if err != nil {
		h.failDispatch(w, body.principal(), err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, decideResponse{
		YesNo:  result.YesNo,
		Choice: result.Choice,
		Usage:  toUsageSummary(result.Usage, result.CostUSD, result.CostMicroUSD, result.ContextWindow),
	})
}

func (h Handler) chat(w http.ResponseWriter, r *http.Request) {
	var body chatBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpserver.Fail(w, nil, "bad request", http.StatusBadRequest, err)
		return
	}
	if err := body.check(); err != nil {
		httpserver.Fail(w, nil, err.Error(), http.StatusBadRequest, err)
		return
	}
	if _, _, _, err := body.storedChoice(false); err != nil {
		failStored(w, err)
		return
	}
	if err := body.taskDefault(); err != nil {
		failStored(w, err)
		return
	}
	res, err := h.Dispatch.ChatCall(r.Context(), body.Route, body.CredentialRef, body.principal(), chatInput(body))
	if err != nil {
		h.failDispatch(w, body.principal(), err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, chatResponse{
		Text:          res.Text,
		ToolCalls:     res.ToolCalls,
		StopReason:    res.StopReason,
		Model:         res.Model,
		Usage:         res.Usage,
		CostUSD:       res.CostUSD,
		CostMicroUSD:  res.CostMicroUSD,
		ContextWindow: res.ContextWindow,
		PriceSource:   res.PriceSource,
		Estimated:     res.Estimated,
	})
}

// writeDeadline is how long one frame of a chat stream may take to write.
// The server's WriteTimeout counts from the request header and would cut a
// long reply off, so every frame sets a new deadline.
const writeDeadline = 30 * time.Second

// chatStream serves one streamed chat reply as application/x-ndjson: one
// JSON object per line, flushed as written:
//
//	{"delta":"..."}
//	{"tool_call":{"index":0,"id":"...","name":"...","arguments_delta":"..."}}
//	{"attempt":{"failed_model":"...","failure_class":"...","next_model":"..."}}
//	{"done":{"model":"...","input_tokens":n,"output_tokens":n,"cache_read":n,"cache_write":n,"reasoning":n,"arrived":true,"cost_usd":x|null,"cost_micro_usd":n|null,"context_window":n}}
//	{"error":{"failure_class":"...","model":"...","message":"...","limit_kind":"...","resets_on":"YYYY-MM-DD"}}
//
// Exactly one done or error frame ends the stream. The error message is a
// fixed phrase by failure class. For chat without a credential ref, a missing
// route or usable model, or a spend limit, ends the stream with an error
// frame. Other refusals before the first frame use a plain HTTP error as for Chat.
func (h Handler) chatStream(w http.ResponseWriter, r *http.Request) {
	var body chatBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpserver.Fail(w, nil, "bad request", http.StatusBadRequest, err)
		return
	}
	if err := body.check(); err != nil {
		httpserver.Fail(w, nil, err.Error(), http.StatusBadRequest, err)
		return
	}
	if _, _, _, err := body.storedChoice(true); err != nil {
		failStored(w, err)
		return
	}
	if err := body.taskDefault(); err != nil {
		failStored(w, err)
		return
	}
	in := chatInput(body)
	who := body.principal()
	out := &chatStreamOut{w: w, rc: http.NewResponseController(w), log: h.Log, who: who}
	if err := h.streamReply(r.Context(), w, body, in, out); err != nil {
		chatSource := who.Source == domain.SourceChat
		chat := chatSource && body.CredentialRef == ""
		var limitErr domain.LimitReached
		var unsupported domain.UnsupportedInputError
		limited := errors.As(err, &limitErr)
		unsupportedInput := errors.As(err, &unsupported)
		switch {
		case chatSource && unsupportedInput && !out.started:
			out.Fail(app.StreamFail{Class: domain.FailureClass("unsupported_input"), Model: unsupported.Model, Err: err})
		case chat && errors.Is(err, domain.ErrNoLink):
			out.Fail(app.StreamFail{Class: domain.ClassNoModel, Err: domain.ErrNoLink})
		case chat && errors.Is(err, domain.ErrNoRoute):
			out.Fail(app.StreamFail{Class: domain.ClassNoRoute, Err: domain.ErrNoRoute})
		case chat && limited && !out.ended:
			out.limitFailure(limitErr)
		case !out.started:
			h.failDispatch(w, who, err)
		case !out.ended:
			if limited {
				out.limitFailure(limitErr)
			} else {
				// The call stopped between frames; the stream still needs its end.
				out.internalFailure(err)
			}
		}
	}
}

// streamReply runs the dispatch behind one stream. A panic in the stream is
// recovered and logged: with frames already sent the stream still ends with
// one error frame; before any frame it is a plain 500.
func (h Handler) streamReply(ctx context.Context, w http.ResponseWriter, body chatBody, in domain.Input, out *chatStreamOut) error {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		err := fmt.Errorf("gateway: stream panic: %v", rec)
		switch {
		case out.started && !out.ended:
			out.internalFailure(err)
		case !out.started:
			httpserver.Fail(w, h.Log, "internal", http.StatusInternalServerError, err)
		}
	}()
	if stored, routeID, noFallback, _ := body.storedChoice(true); stored {
		if routeID != "" {
			return h.Dispatch.ChatStreamStoredRoute(ctx, body.Route, routeID, body.principal(), in, body.MaxOutputTokens, noFallback, out)
		}
		return h.Dispatch.ChatStreamStored(ctx, body.Route, body.principal(), in, body.pin(), body.MaxOutputTokens, noFallback, out)
	}
	if body.DefaultRoute && (body.Source == domain.SourceChat || body.taskClaim()) && body.CredentialRef == "" {
		return h.Dispatch.ChatStreamDefault(ctx, body.Route, body.CredentialRef, body.principal(), in, body.pin(), body.MaxOutputTokens, out)
	}
	return h.Dispatch.ChatStreamPinned(ctx, body.Route, body.CredentialRef, body.principal(), in, body.pin(), body.MaxOutputTokens, out)
}

type (
	chatStreamDelta struct {
		Delta string `json:"delta"`
	}
	chatStreamToolCall struct {
		ToolCall app.ToolCallDelta `json:"tool_call"`
	}
	chatStreamAttempt struct {
		Attempt chatStreamNotice `json:"attempt"`
	}
	chatStreamNotice struct {
		FailedModel  string `json:"failed_model"`
		FailureClass string `json:"failure_class"`
		NextModel    string `json:"next_model"`
	}
	chatStreamDone struct {
		Done chatStreamResult `json:"done"`
	}
	chatStreamResult struct {
		Model         string            `json:"model"`
		InputTokens   int               `json:"input_tokens"`
		OutputTokens  int               `json:"output_tokens"`
		CacheRead     int               `json:"cache_read"`
		CacheWrite    int               `json:"cache_write"`
		Reasoning     int               `json:"reasoning"`
		Arrived       bool              `json:"arrived"`
		CostUSD       *float64          `json:"cost_usd"`
		CostMicroUSD  *int64            `json:"cost_micro_usd"`
		ContextWindow int               `json:"context_window"`
		PriceSource   string            `json:"price_source,omitempty"`
		Estimated     bool              `json:"estimated"`
		ToolCalls     []domain.ToolCall `json:"tool_calls,omitempty"`
		StopReason    string            `json:"stop_reason,omitempty"`
	}
	chatStreamError struct {
		Error chatStreamFailure `json:"error"`
	}
	chatStreamFailure struct {
		FailureClass string `json:"failure_class"`
		Model        string `json:"model"`
		Message      string `json:"message"`
		// LimitKind and ResetsOn are set on a limit_reached frame only.
		LimitKind string `json:"limit_kind,omitempty"`
		ResetsOn  string `json:"resets_on,omitempty"`
	}
)

// chatStreamOut is the StreamSink that writes one chat stream to the wire.
// The status line waits for the first frame, so a refusal before any frame
// can still answer with a plain status. A client disconnect shows up as a
// write error, which stops the provider call through Delta or Notice.
type chatStreamOut struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	enc     *json.Encoder
	log     *slog.Logger
	who     domain.Principal
	started bool
	ended   bool
}

func (s *chatStreamOut) frame(v any) error {
	if !s.started {
		s.started = true
		header := s.w.Header()
		header.Set("Content-Type", "application/x-ndjson")
		header.Set("Cache-Control", "no-store")
		s.w.WriteHeader(http.StatusOK)
		s.enc = json.NewEncoder(s.w)
	}
	if err := s.rc.SetWriteDeadline(time.Now().Add(writeDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	if err := s.enc.Encode(v); err != nil {
		return err
	}
	return s.rc.Flush()
}

func (s *chatStreamOut) Delta(text string) error {
	return s.frame(chatStreamDelta{Delta: text})
}

func (s *chatStreamOut) ToolCallDelta(delta app.ToolCallDelta) error {
	return s.frame(chatStreamToolCall{ToolCall: delta})
}

func (s *chatStreamOut) Notice(notice app.StreamNotice) error {
	return s.frame(chatStreamAttempt{Attempt: chatStreamNotice{
		FailedModel:  notice.FailedModel,
		FailureClass: string(notice.Class),
		NextModel:    notice.NextModel,
	}})
}

func (s *chatStreamOut) Done(done app.StreamDone) {
	s.ended = true
	_ = s.frame(chatStreamDone{Done: chatStreamResult{
		Model:         done.Model,
		InputTokens:   done.Usage.Input,
		OutputTokens:  done.Usage.Output,
		CacheRead:     done.Usage.CacheRead,
		CacheWrite:    done.Usage.CacheWrite,
		Reasoning:     done.Usage.Reasoning,
		Arrived:       done.Usage.Arrived,
		CostUSD:       done.CostUSD,
		CostMicroUSD:  done.CostMicroUSD,
		ContextWindow: done.ContextWindow,
		PriceSource:   done.PriceSource,
		Estimated:     done.Estimated,
		ToolCalls:     done.ToolCalls,
		StopReason:    done.StopReason,
	}})
}

func (s *chatStreamOut) Fail(fail app.StreamFail) {
	s.ended = true
	s.logStream("chat stream failed", fail.Class, fail.Model, fail.Err)
	_ = s.frame(chatStreamError{Error: chatStreamFailure{
		FailureClass: string(fail.Class),
		Model:        fail.Model,
		Message:      wireMessage(fail.Class),
	}})
}

// internalFailure ends a stream that broke on the gateway side. The original
// error is logged; the frame carries the fixed internal phrase.
func (s *chatStreamOut) internalFailure(err error) {
	s.ended = true
	s.logStream("chat stream broke", domain.ClassInternal, "", err)
	_ = s.frame(chatStreamError{Error: chatStreamFailure{
		FailureClass: string(domain.ClassInternal),
		Message:      "the gateway failed",
	}})
}

func (s *chatStreamOut) limitFailure(err domain.LimitReached) {
	s.ended = true
	logLimitReached(s.log, s.who, err)
	kind := err.Kind
	if err.Ceiling {
		kind = domain.LimitCeiling
	}
	var resetsOn string
	if !err.PeriodStart.IsZero() {
		resetsOn = err.PeriodStart.AddDate(0, 1, 0).Format(time.DateOnly)
	}
	_ = s.frame(chatStreamError{Error: chatStreamFailure{
		FailureClass: "limit_reached",
		Message:      err.Error(),
		LimitKind:    kind,
		ResetsOn:     resetsOn,
	}})
}

// failStored refuses a body whose stored choice is wrong before any frame.
func failStored(w http.ResponseWriter, err error) {
	if errors.Is(err, errBadBody) {
		httpserver.Fail(w, nil, "bad request", http.StatusBadRequest, err)
		return
	}
	httpserver.Fail(w, nil, err.Error(), http.StatusBadRequest, err)
}

func (h Handler) failDispatch(w http.ResponseWriter, who domain.Principal, err error) {
	var limitErr domain.LimitReached
	switch {
	case errors.Is(err, domain.ErrNoEmbeddingModel):
		httpserver.Fail(w, nil, err.Error(), http.StatusConflict, err)
	case errors.Is(err, domain.ErrNoReindex):
		httpserver.Fail(w, nil, err.Error(), http.StatusConflict, err)
	case errors.Is(err, domain.ErrReindexEmbeddingAccount):
		httpserver.Fail(w, nil, domain.ErrEmbeddingAccount.Error(), http.StatusForbidden, err)
	case errors.As(err, &limitErr):
		logLimitReached(h.Log, who, limitErr)
		httpserver.Fail(w, nil, limitErr.Error(), http.StatusTooManyRequests, err)
	default:
		logRefused(h.Log, who, http.StatusBadRequest, err)
		httpserver.Fail(w, nil, err.Error(), http.StatusBadRequest, err)
	}
}

func logRefused(log *slog.Logger, who domain.Principal, status int, err error) {
	if log == nil {
		return
	}
	cause := "other"
	switch {
	case errors.Is(err, domain.ErrNoRoute):
		cause = "no_route"
	case errors.Is(err, domain.ErrNoLink):
		cause = "no_link"
	}
	log.Warn("gateway call refused", "source", who.Source, "status", status, "cause", cause)
}

func logLimitReached(log *slog.Logger, who domain.Principal, err domain.LimitReached) {
	if log == nil {
		return
	}
	log.Warn("gateway spend limit reached",
		"kind", err.Kind,
		"subject_id", limitSubject(err.Kind, who),
		"limit_micro_usd", err.Limit,
		"spent_micro_usd", err.Spent,
		"held_micro_usd", err.Held,
	)
}

func limitSubject(kind string, who domain.Principal) string {
	switch kind {
	case domain.LimitPerson, domain.LimitPersonDefault:
		return who.User
	case domain.LimitAutomation:
		return who.AutomationID
	default:
		return ""
	}
}

// logStream records the real error server-side; it never reaches the wire.
func (s *chatStreamOut) logStream(msg string, class domain.FailureClass, model string, err error) {
	if s.log != nil {
		s.log.Error(msg, "class", class, "model", model, "err", err)
	}
}

// wireMessage is the fixed public message for a failed stream, by class. It
// never carries a prompt, a key or a provider body; the real error is
// logged server-side instead.
func wireMessage(class domain.FailureClass) string {
	switch class {
	case "unsupported_input":
		return "the model cannot read the input"
	case domain.ClassRateLimit:
		return "the provider rate limited the request"
	case domain.ClassOverloaded:
		return "the provider was overloaded"
	case domain.ClassTimeout:
		return "the provider timed out"
	case domain.ClassCredential:
		return "the account credential was refused"
	case domain.ClassModelAccess:
		return "the model was not available"
	case domain.ClassNoModel:
		return "no usable model yet"
	case domain.ClassNoRoute:
		return "the chosen route does not exist"
	case domain.ClassCaller:
		return "the provider refused the request"
	case domain.ClassCanceled:
		return "the request was canceled"
	case domain.ClassInternal:
		return "the gateway failed"
	default:
		return "the provider failed"
	}
}

func (h Handler) embed(w http.ResponseWriter, r *http.Request) {
	var body embedBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpserver.Fail(w, nil, "bad request", http.StatusBadRequest, err)
		return
	}
	if err := body.check(); err != nil {
		httpserver.Fail(w, nil, err.Error(), http.StatusBadRequest, err)
		return
	}
	var model string
	var vectors [][]float32
	var err error
	if body.Test != nil {
		model, vectors, err = h.Dispatch.TestEmbedCall(r.Context(), body.principal(), body.Test.AccountID, body.Test.Model)
	} else if body.Reindex {
		model, vectors, err = h.Dispatch.ReindexEmbedCall(r.Context(), body.principal(), body.Inputs)
	} else {
		model, vectors, err = h.Dispatch.EmbedCall(r.Context(), body.Route, body.CredentialRef, body.principal(), body.Inputs)
	}
	if err != nil {
		if body.Test != nil && errors.Is(err, domain.ErrTestEmbedding) {
			if h.Log != nil {
				h.Log.Warn("gateway embedding test failed", "status", http.StatusUnprocessableEntity)
			}
			var wide domain.EmbedTooWide
			if errors.As(err, &wide) {
				w.Header().Set(EmbedSizeHeader, fmt.Sprint(int(wide)))
			}
			httpserver.Fail(w, nil, domain.ErrTestEmbedding.Error(), http.StatusUnprocessableEntity, err)
			return
		}
		if body.Test != nil && h.Log != nil {
			h.Log.Warn("gateway embedding test failed", "status", dispatchStatus(err))
		}
		h.failDispatch(w, body.principal(), err)
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, map[string]any{"model": model, "vectors": vectors})
}

func dispatchStatus(err error) int {
	var limitErr domain.LimitReached
	if errors.As(err, &limitErr) {
		return http.StatusTooManyRequests
	}
	return http.StatusBadRequest
}

func (h Handler) models(w http.ResponseWriter, r *http.Request) {
	if h.Names == nil {
		httpserver.WriteJSON(w, http.StatusOK, map[string]any{"routes": []string{}})
		return
	}
	names, err := h.Names(r)
	if err != nil {
		httpserver.Fail(w, nil, "unavailable", http.StatusInternalServerError, err)
		return
	}
	if names == nil {
		names = []string{}
	}
	httpserver.WriteJSON(w, http.StatusOK, map[string]any{"routes": names})
}
