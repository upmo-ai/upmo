//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	chatgateway "github.com/upmo-ai/upmo/internal/chat/adapters/gateway"
	chatapp "github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	openaiadapter "github.com/upmo-ai/upmo/internal/gateway/adapters/openai"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/kernel"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

// toolStreamAdapter records the request it got and streams text, then
// tool-call deltas, like the fake adapter but on the openai adapter key.
type toolStreamAdapter struct {
	calls int
	got   *domain.Request
}

func (a *toolStreamAdapter) ChatStream(ctx context.Context, attempt app.Attempt, req domain.Request, emit func(string) error) (domain.Usage, domain.FailureClass, error) {
	res, class, err := a.ChatStreamTools(ctx, attempt, req, app.StreamEvents{Text: emit})
	return res.Usage, class, err
}

func (a *toolStreamAdapter) ChatStreamTools(_ context.Context, _ app.Attempt, req domain.Request, events app.StreamEvents) (domain.ChatResult, domain.FailureClass, error) {
	a.calls++
	saved := req
	a.got = &saved
	for _, text := range []string{"a ", "b "} {
		if err := events.Text(text); err != nil {
			return domain.ChatResult{}, domain.ClassCanceled, err
		}
	}
	calls := []domain.ToolCall{
		{ID: "t1", Name: "lookup", Arguments: json.RawMessage(`{"q":1}`)},
		{ID: "t2", Name: "search", Arguments: json.RawMessage(`{"q":2}`)},
	}
	for i, call := range calls {
		if err := events.ToolCall(app.ToolCallDelta{Index: i, ID: call.ID, Name: call.Name}); err != nil {
			return domain.ChatResult{}, domain.ClassCanceled, err
		}
		if err := events.ToolCall(app.ToolCallDelta{Index: i, ArgumentsDelta: string(call.Arguments)}); err != nil {
			return domain.ChatResult{}, domain.ClassCanceled, err
		}
	}
	return domain.ChatResult{
		ToolCalls:  calls,
		StopReason: "tool_calls",
		Usage:      domain.Usage{Arrived: true, Input: 100, Output: 50, CacheRead: 25, CacheWrite: 10, Reasoning: 5},
		Model:      "m1",
	}, domain.ClassOK, nil
}

// chatTurnsWorld is a pin world whose stream adapter records what crosses the
// real gateway, with the chat Turns client wired to its HTTP handler.
func chatTurnsWorld(t *testing.T) (pinWorld, *toolStreamAdapter, chatgateway.Client) {
	t.Helper()
	w := newPinWorld(t, nil)
	seedFakeVendorRate(t, &w, 75.0)
	adapter := &toolStreamAdapter{}
	w.disp.Stream[domain.AdapterOpenAI] = adapter
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: w.disp}.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	client, err := chatgateway.Open(srv.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	return w, adapter, client
}

func TestFeature_UPM310a_ChatTurnsCrossTheRealGateway(t *testing.T) {
	w, adapter, client := chatTurnsWorld(t)
	const (
		agentID = "018f3b2c-7a10-7c4a-8e11-0000000000a1"
		runID   = "018f3b2c-7a10-7c4a-8e11-0000000000b2"
		chatID  = "018f3b2c-7a10-7c4a-8e11-0000000000c3"
	)
	var deltas []string
	model := chatgateway.Turns{Client: client}.Bind(chatapp.TurnRoute{Route: "pin-house", ChatID: chatID}, func(delta string) {
		deltas = append(deltas, delta)
	}, nil)
	resp, err := model.Complete(context.Background(), agentloop.PromptRequest{
		UserID:  pinAuthor,
		AgentID: agentID,
		RunID:   runID,
		Tools:   []agentloop.ToolDef{{Name: "lookup", Description: "find", Schema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []agentloop.Message{
			{Role: agentloop.RoleUser, Text: "q"},
			{Role: agentloop.RoleAssistant, ToolCalls: []agentloop.ToolCall{{ID: "c0", Name: "lookup", Arguments: json.RawMessage(`{"q":1}`), ThoughtSignature: "sig"}}},
			{Role: agentloop.RoleTool, ToolName: "lookup", ToolID: "c0", Text: "boom", IsError: true, Offload: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if adapter.calls != 1 || adapter.got == nil {
		t.Fatalf("adapter calls = %d", adapter.calls)
	}
	names := make([]string, 0, len(adapter.got.Tools))
	for _, tool := range adapter.got.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Equal(names, []string{"retrieve_output", "find_tool", "lookup"}) {
		t.Fatalf("tool names = %v", names)
	}
	wantCall := domain.ToolCall{ID: "c0", Name: "lookup", Arguments: json.RawMessage(`{"q":1}`), ThoughtSignature: "sig"}
	if !reflect.DeepEqual(adapter.got.Messages[1].ToolCalls[0], wantCall) {
		t.Fatalf("replayed call = %+v, want %+v", adapter.got.Messages[1].ToolCalls[0], wantCall)
	}
	wantMessage := domain.Message{Role: domain.RoleTool, Text: "boom", ToolName: "lookup", ToolID: "c0", IsError: true, Offload: true}
	if !reflect.DeepEqual(adapter.got.Messages[2], wantMessage) {
		t.Fatalf("replayed tool result = %+v, want %+v", adapter.got.Messages[2], wantMessage)
	}

	var gotAgent, gotRun, gotSource string
	var ledgerCost *int64
	if err := w.pool.QueryRow(context.Background(), `
		SELECT agent_id::text, run_id::text, source, cost_micro_usd
		FROM gateway.ledger WHERE run_id = $1::uuid`, runID).Scan(&gotAgent, &gotRun, &gotSource, &ledgerCost); err != nil {
		t.Fatal(err)
	}
	if gotAgent != agentID || gotRun != runID || gotSource != "chat" {
		t.Fatalf("ledger attribution = %s %s %s", gotAgent, gotRun, gotSource)
	}

	if !slices.Equal(deltas, []string{"a ", "b "}) || resp.Text != "a b " {
		t.Fatalf("deltas = %v text = %q", deltas, resp.Text)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID != "t1" || resp.ToolCalls[1].ID != "t2" {
		t.Fatalf("tool calls = %+v", resp.ToolCalls)
	}
	wantUsage := kernel.TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 25, CacheWriteTokens: 10, ReasoningTokens: 5}
	if resp.Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
	if resp.CostMicroUSD == nil || ledgerCost == nil || *resp.CostMicroUSD != *ledgerCost {
		t.Fatalf("cost = %v, ledger = %v", resp.CostMicroUSD, ledgerCost)
	}
}

func TestFeature_UPM310a_ChatTurnsRefusedBySpendLimitBeforeTheAdapter(t *testing.T) {
	w, adapter, client := chatTurnsWorld(t)
	setUsageLimit(t, w, domain.LimitPerson, pinAuthor, 10)
	model := chatgateway.Turns{Client: client}.Bind(chatapp.TurnRoute{Route: "pin-house", ChatID: "018f3b2c-7a10-7c4a-8e11-0000000000c3"}, nil, nil)
	_, err := model.Complete(context.Background(), agentloop.PromptRequest{
		UserID:   pinAuthor,
		Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "q"}},
	})
	var modelErr *chatapp.ModelError
	if !errors.As(err, &modelErr) {
		t.Fatalf("err = %v", err)
	}
	if modelErr.Class != "limit_reached" || modelErr.Model != "" {
		t.Fatalf("model error = %+v", modelErr)
	}
	if adapter.calls != 0 {
		t.Fatalf("adapter calls = %d, want 0", adapter.calls)
	}
}

func TestFeature_UPM414_CoreToolsSendRetrieveOutputPagingSchemaToProvider(t *testing.T) {
	w := newPinWorld(t, nil)
	seedFakeVendorRate(t, &w, 75.0)
	if _, err := w.pool.Exec(context.Background(), `UPDATE gateway.provider_accounts SET base_url = 'https://api.openai.com' WHERE id = $1::uuid`, pinHouse); err != nil {
		t.Fatal(err)
	}

	var providerBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
		providerBody = body
		rw.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(rw,
			"data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"+
				"data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"+
				"data: [DONE]\n\n",
		)
	}))
	t.Cleanup(upstream.Close)

	transport := endpointRoundTrip(func(req *http.Request) (*http.Response, error) {
		moved := req.Clone(req.Context())
		moved.URL.Scheme = "http"
		moved.URL.Host = strings.TrimPrefix(upstream.URL, "http://")
		moved.Host = ""
		return http.DefaultTransport.RoundTrip(moved)
	})
	w.disp.Stream[domain.AdapterOpenAI] = openaiadapter.Adapter{Client: &http.Client{Transport: transport}}

	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: w.disp}.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	secret := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	client, err := chatgateway.Open(srv.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	model := chatgateway.Turns{Client: client}.Bind(chatapp.TurnRoute{
		Route:  "pin-house",
		ChatID: "018f3b2c-7a10-7c4a-8e11-0000000000c4",
	}, nil, nil)
	if _, err := model.Complete(context.Background(), agentloop.PromptRequest{
		UserID:   pinAuthor,
		AgentID:  "018f3b2c-7a10-7c4a-8e11-0000000000a4",
		RunID:    "018f3b2c-7a10-7c4a-8e11-0000000000b4",
		Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "page it"}},
	}); err != nil {
		t.Fatal(err)
	}

	var payload struct {
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(providerBody, &payload); err != nil {
		t.Fatalf("unmarshal provider body: %v (%s)", err, providerBody)
	}
	wantCore := agentloop.CoreTools()
	if len(payload.Tools) != len(wantCore) {
		t.Fatalf("tools sent = %d, want %d (%s)", len(payload.Tools), len(wantCore), providerBody)
	}
	gotRetrieve := payload.Tools[0].Function
	if payload.Tools[0].Type != "function" || gotRetrieve.Name != "retrieve_output" || gotRetrieve.Description != wantCore[0].Description {
		t.Fatalf("retrieve_output tool = %+v", payload.Tools[0])
	}
	var params struct {
		Type       string         `json:"type"`
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(gotRetrieve.Parameters, &params); err != nil {
		t.Fatal(err)
	}
	wantProps := map[string]any{
		"id":     map[string]any{"type": "string"},
		"offset": map[string]any{"type": "integer", "minimum": float64(0)},
		"limit":  map[string]any{"type": "integer", "minimum": float64(1)},
	}
	if params.Type != "object" || !reflect.DeepEqual(params.Required, []string{"id"}) || !reflect.DeepEqual(params.Properties, wantProps) {
		t.Fatalf("retrieve_output parameters = %s", gotRetrieve.Parameters)
	}
}

// The fixture ids of the saved chat default cases.
const (
	stMember    = "00000000-0000-4000-8000-000000000001"
	stManager   = "00000000-0000-4000-8000-000000000002"
	stAdmin     = "00000000-0000-4000-8000-000000000003"
	stOwn       = "00000000-0000-4000-8000-000000000011"
	stTeam      = "00000000-0000-4000-8000-000000000012"
	stWorkspace = "00000000-0000-4000-8000-000000000013"
	stHouse     = "00000000-0000-4000-8000-000000000014"
	stOther     = "00000000-0000-4000-8000-000000000015"
	stGone      = "00000000-0000-4000-8000-000000000016"
	stRoute     = "00000000-0000-4000-8000-000000000021"
	stReplace   = "00000000-0000-4000-8000-000000000022"
	stTheirs    = "00000000-0000-4000-8000-000000000023"
	stStream    = "00000000-0000-4000-8000-000000000024"
	stRevoked   = "00000000-0000-4000-8000-000000000025"
	stUnlisted  = "00000000-0000-4000-8000-000000000026"
	stNoRoute   = "00000000-0000-4000-8000-000000000029"
	stTeamID    = "00000000-0000-4000-8000-000000000031"
)

// storedWorld is a real gateway database with the member (01) on a team, an
// account at every reach the member has (own 11, team 12, workspace 13,
// house 14), another person's account 15 shared with everyone, the
// installed chat route (team-1, then workspace-1) and the member's saved
// route 21 (own-1). The signed gateway handler serves it with the recording
// adapter.
type storedWorld struct {
	pool    *pgxpool.Pool
	store   postgres.Store
	disp    app.Dispatch
	adapter *pinAdapter
	sent    int
}

func newStoredWorld(t *testing.T) *storedWorld {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := migrate.Up(ctx, pool, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	w := &storedWorld{pool: pool, store: postgres.Store{Pool: pool}, adapter: &pinAdapter{}}
	for _, u := range []struct{ id, role string }{{stAdmin, "owner"}, {stMember, "member"}, {stManager, "admin"}} {
		w.exec(t, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, $3, sha256(convert_to($3, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $2), now())`, u.id, u.role, u.role+"@example.com")
	}
	w.exec(t, `INSERT INTO identity.teams (id, name) VALUES ($1::uuid, 'Chat team')`, stTeamID)
	w.exec(t, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, stTeamID, stMember)
	for _, a := range []struct{ id, owner, visibility, teams, name, model string }{
		{stOwn, stMember, "private", "{}", "own", "own-1"},
		{stTeam, stManager, "team", "{" + stTeamID + "}", "team", "team-1"},
		{stWorkspace, stAdmin, "everyone", "{}", "workspace", "workspace-1"},
		{stHouse, "", "everyone", "{}", "house", "house-1"},
		{stOther, stManager, "everyone", "{}", "other", "other-1"},
	} {
		w.exec(t, `
			INSERT INTO gateway.provider_accounts (id, owner_user_id, visibility, team_ids, name, provider, adapter, credential_ref, plan_kind, house, status)
			VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4::uuid[], $5, 'openai', 'fake', $6, 'subscription', $2 = '', 'Connected')`,
			a.id, a.owner, a.visibility, a.teams, a.name, "r"+a.id[len(a.id)-2:])
		w.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 1)`, a.id, a.model)
	}
	w.route(t, "", "", "everyone", "chat", "chat", [][2]string{{stTeam, "team-1"}, {stWorkspace, "workspace-1"}})
	w.route(t, stRoute, stMember, "private", "mine", "chat", [][2]string{{stOwn, "own-1"}})
	w.disp = app.Dispatch{
		Routes:   w.store,
		Pins:     w.store,
		Accounts: w.store,
		Teams:    w.store,
		Ledger:   w.store,
		Limits:   w.store,
		Secrets:  pinSecrets{"r11": "k11", "r12": "k12", "r13": "k13", "r14": "k14", "r15": "k15"},
		Chat:     map[string]app.Chatter{domain.AdapterFake: w.adapter},
		Stream:   map[string]app.StreamChatter{domain.AdapterFake: w.adapter},
	}
	return w
}

func (w *storedWorld) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// route adds a chat route with its hops, each with no retry. An empty id is
// a new one; an empty owner is an installed route.
func (w *storedWorld) route(t *testing.T, id, owner, visibility, name, capability string, hops [][2]string) {
	t.Helper()
	var routeID string
	if err := w.pool.QueryRow(context.Background(), `
		INSERT INTO gateway.routes (id, owner_user_id, visibility, installed, name, capability)
		VALUES (COALESCE(NULLIF($1, '')::uuid, uuidv7()), NULLIF($2, '')::uuid, $3, $2 = '', $4, $5)
		RETURNING id::text`, id, owner, visibility, name, capability).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	for i, hop := range hops {
		w.exec(t, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, $2, $3::uuid, $4, 0)`, routeID, i+1, hop[0], hop[1])
	}
}

// storedCall is what one signed stream call did: its status and frames, the
// provider calls it made, and the ledger rows it wrote.
type storedCall struct {
	status int
	frames string
	calls  string
	ledger []string
}

// send posts body, with a fresh source id, to path on the signed gateway and
// reads what the call did.
func (w *storedWorld) send(t *testing.T, path, body string) storedCall {
	t.Helper()
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: w.disp}.Mount(mux)
	derived, err := svcsig.ParseAudienceKey(svcsig.KeyPrefix+"gateway_"+base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceGateway, 1<<20, mux)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(signed)
	defer srv.Close()
	transport, err := svcsig.Transport(http.DefaultTransport, derived, svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	w.sent++
	source := fmt.Sprintf("00000000-0000-4000-8000-0000000009%02d", w.sent)
	body = strings.Replace(body, "{", `{"source_id":"`+source+`",`, 1)
	w.adapter.calls = nil
	resp, err := (&http.Client{Transport: transport}).Post(srv.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := storedCall{status: resp.StatusCode}
	if resp.Header.Get("Content-Type") == "application/x-ndjson" {
		out.frames = streamFrames(t, raw)
	} else {
		out.frames = string(raw)
	}
	var calls []string
	for _, c := range w.adapter.calls {
		calls = append(calls, c.Key+"/"+c.Model)
	}
	out.calls = strings.Join(calls, ",")
	rows, err := w.pool.Query(context.Background(), `
		SELECT route, right(provider_account_id::text, 2), model, link_position, right(COALESCE(user_id::text, ''), 2), failure_class
		FROM gateway.ledger WHERE source_id = $1::uuid ORDER BY at, id`, source)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var route, account, model, user, class string
		var position int
		if err := rows.Scan(&route, &account, &model, &position, &user, &class); err != nil {
			t.Fatal(err)
		}
		out.ledger = append(out.ledger, fmt.Sprintf("%s %s/%s@%d user %s %s", route, account, model, position, user, class))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// streamFrames writes each frame of a chat stream on one line of its own.
func streamFrames(t *testing.T, raw []byte) string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var f struct {
			Delta   *string `json:"delta"`
			Attempt *struct {
				FailedModel  string `json:"failed_model"`
				FailureClass string `json:"failure_class"`
				NextModel    string `json:"next_model"`
			} `json:"attempt"`
			Done *struct {
				Model string `json:"model"`
			} `json:"done"`
			Error *struct {
				FailureClass string `json:"failure_class"`
				Model        string `json:"model"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("frame %q: %v", line, err)
		}
		switch {
		case f.Delta != nil:
			out = append(out, "delta "+*f.Delta)
		case f.Attempt != nil:
			out = append(out, fmt.Sprintf("attempt %s/%s/%s", f.Attempt.FailedModel, f.Attempt.FailureClass, f.Attempt.NextModel))
		case f.Done != nil:
			out = append(out, "done "+f.Done.Model)
		case f.Error != nil:
			out = append(out, fmt.Sprintf("error %s %s", f.Error.FailureClass, f.Error.Model))
		default:
			out = append(out, "unknown "+line)
		}
	}
	return strings.Join(out, "; ")
}

func storedModelBody(account, model string) string {
	return fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"chat","user_id":%q,"default_route":true,"stored":true,"pin":{"account_id":%q,"model":%q}}`, stMember, account, model)
}

func storedRouteBody(id string) string {
	return fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"chat","user_id":%q,"default_route":true,"stored":true,"route_id":%q}`, stMember, id)
}

func requireStored(t *testing.T, name string, got, want storedCall) {
	t.Helper()
	if got.status != want.status || got.frames != want.frames || got.calls != want.calls || !slices.Equal(got.ledger, want.ledger) {
		t.Fatalf("%s:\n got  %d %q calls %q ledger %q\n want %d %q calls %q ledger %q",
			name, got.status, got.frames, got.calls, got.ledger, want.status, want.frames, want.calls, want.ledger)
	}
}

// staleToInstall is a stale saved choice: skipped with a notice that names
// no model, then served by the installed chat route's first hop.
var staleToInstall = storedCall{
	status: http.StatusOK,
	frames: "attempt /model_access/team-1; delta from team-1; done team-1",
	calls:  "k12/team-1",
	ledger: []string{"chat 12/team-1@1 user 01 "},
}

// TestStoredRouteUsesID: a saved route is found by its id. After a rename,
// and with a shared route published under the old name, only the saved
// route's own hop is called and billed. A saved route that is gone, that the
// member may not use, that is not a chat route or whose every hop's account
// was revoked is skipped, and the installed route serves the call; the
// replacement on account 15 is never called. Stored choices outside the
// accepted shapes are refused with 400 before any call.
func TestStoredRouteUsesID(t *testing.T) {
	w := newStoredWorld(t)
	w.exec(t, `UPDATE gateway.routes SET name = 'mine-renamed' WHERE id = $1::uuid`, stRoute)
	w.route(t, stReplace, stManager, "everyone", "mine", "chat", [][2]string{{stOther, "other-1"}})

	requireStored(t, "renamed saved route", w.send(t, httpapi.PathChatStream, storedRouteBody(stRoute)), storedCall{
		status: http.StatusOK,
		frames: "delta from own-1; done own-1",
		calls:  "k11/own-1",
		ledger: []string{"mine-renamed 11/own-1@1 user 01 "},
	})

	w.route(t, stTheirs, stManager, "private", "theirs", "chat", [][2]string{{stHouse, "house-1"}})
	w.route(t, stStream, stMember, "private", "mine-stream", "stream", [][2]string{{stOwn, "own-1"}})
	w.route(t, stRevoked, stMember, "private", "mine-other", "chat", [][2]string{{stOther, "other-1"}})
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)
	w.exec(t, `DELETE FROM gateway.routes WHERE id = $1::uuid`, stRoute)
	for _, tc := range []struct{ name, id string }{
		{"deleted", stRoute},
		{"another person's", stTheirs},
		{"not a chat route", stStream},
		{"every hop's account revoked", stRevoked},
		{"never saved", stNoRoute},
	} {
		requireStored(t, tc.name, w.send(t, httpapi.PathChatStream, storedRouteBody(tc.id)), staleToInstall)
	}

	const refused = "Use a valid stored chat choice.\n"
	who := fmt.Sprintf(`"prompt":"hi","user_id":%q`, stMember)
	for _, tc := range []struct{ name, path, body, want string }{
		{"route and pin", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"route_id":"` + stOwn + `","pin":{"account_id":"` + stOwn + `","model":"own-1"}}`, refused},
		{"route id without stored", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"route_id":"` + stOwn + `"}`, refused},
		{"route id with stored false", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":false,"route_id":"` + stOwn + `"}`, refused},
		{"stored null", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":null,"route_id":"` + stOwn + `"}`, refused},
		{"route id null", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"route_id":null}`, refused},
		{"empty route id", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"route_id":""}`, refused},
		{"route id not a uuid", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"route_id":"route-21"}`, refused},
		{"no choice", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true}`, refused},
		{"provider pin", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"pin":{"provider":"openai","model":"own-1"}}`, refused},
		{"not the default route", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","stored":true,"route_id":"` + stOwn + `"}`, refused},
		{"a task", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"task","default_route":true,"stored":true,"route_id":"` + stOwn + `"}`, refused},
		{"a credential ref", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","credential_ref":"r11","default_route":true,"stored":true,"route_id":"` + stOwn + `"}`, refused},
		{"unary chat", httpapi.PathChat, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"route_id":"` + stOwn + `"}`, refused},
		{"unary chat with stored false", httpapi.PathChat, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":false}`, refused},
		{"route id a number", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":true,"route_id":21}`, "bad request\n"},
		{"stored a string", httpapi.PathChatStream, `{"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":"yes","route_id":"` + stOwn + `"}`, "bad request\n"},
	} {
		requireStored(t, tc.name, w.send(t, tc.path, tc.body), storedCall{status: http.StatusBadRequest, frames: tc.want})
	}
}

// asTask makes a chat body a task's turn, under its run claim when claim is
// set.
func asTask(body string, claim bool) string {
	task := `"source":"task"`
	if claim {
		task += `,"claim_token":"00000000-0000-4000-8000-0000000008ff"`
	}
	return strings.Replace(body, `"source":"chat"`, task, 1)
}

// TestTaskStoredChoiceNeedsTheClaim: a task's turn under its run claim gets
// a saved choice by the same rules as chat. Its own saved route runs; a
// saved model on an account the owner may not use and another person's
// route are skipped and the installed route serves the call, so account 15
// is never called. The same requests without the claim token are refused
// with 400 before any call.
func TestTaskStoredChoiceNeedsTheClaim(t *testing.T) {
	w := newStoredWorld(t)
	w.route(t, stTheirs, stManager, "private", "theirs", "chat", [][2]string{{stOther, "other-1"}})
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)

	requireStored(t, "task's own saved route", w.send(t, httpapi.PathChatStream, asTask(storedRouteBody(stRoute), true)), storedCall{
		status: http.StatusOK,
		frames: "delta from own-1; done own-1",
		calls:  "k11/own-1",
		ledger: []string{"mine 11/own-1@1 user 01 "},
	})
	requireStored(t, "task's own saved model", w.send(t, httpapi.PathChatStream, asTask(storedModelBody(stOwn, "own-1"), true)), storedCall{
		status: http.StatusOK,
		frames: "delta from own-1; done own-1",
		calls:  "k11/own-1",
		ledger: []string{"chat 11/own-1@0 user 01 "},
	})
	for _, tc := range []struct{ name, body string }{
		{"saved model on an account the owner may not use", storedModelBody(stOther, "other-1")},
		{"another person's saved route", storedRouteBody(stTheirs)},
	} {
		requireStored(t, "task: "+tc.name, w.send(t, httpapi.PathChatStream, asTask(tc.body, true)), staleToInstall)
	}

	for _, tc := range []struct{ name, body, want string }{
		{"saved route", asTask(storedRouteBody(stRoute), false), "Use a valid stored chat choice.\n"},
		{"saved model on an account the owner may not use", asTask(storedModelBody(stOther, "other-1"), false), "Use a valid stored chat choice.\n"},
		{"default route", fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"task","user_id":%q,"default_route":true}`, stMember), "Use a valid task default route call.\n"},
	} {
		requireStored(t, "task without a claim: "+tc.name, w.send(t, httpapi.PathChatStream, tc.body), storedCall{status: http.StatusBadRequest, frames: tc.want})
	}
}

// TestStaleStoredChoiceFallsBack: a saved model on an account revoked after
// the save, on an account that is gone or on a retired model, and a saved
// route that does not exist, are each skipped with one model_access notice
// that names no model, then the installed route serves the call. Account 15
// is never called or billed. The same account pinned by the composer is
// still refused, a provider pin that no account of the member lists is still
// skipped by name, and with nothing to fall back on the call is no_model.
func TestStaleStoredChoiceFallsBack(t *testing.T) {
	w := newStoredWorld(t)
	w.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position, retired) VALUES ($1::uuid, 'own-old', 2, true)`, stOwn)
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)
	w.route(t, stUnlisted, stMember, "private", "mine-unlisted", "chat", [][2]string{{stOwn, "own-gone"}})
	for _, tc := range []struct{ name, body string }{
		{"revoked account", storedModelBody(stOther, "other-1")},
		{"deleted account", storedModelBody(stGone, "other-1")},
		{"retired model", storedModelBody(stOwn, "own-old")},
		{"missing route", storedRouteBody(stNoRoute)},
		{"route whose only model the account no longer lists", storedRouteBody(stUnlisted)},
	} {
		requireStored(t, tc.name, w.send(t, httpapi.PathChatStream, tc.body), staleToInstall)
	}

	composer := fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"chat","user_id":%q,"default_route":true,"pin":{"account_id":%q,"model":"other-1"}}`, stMember, stOther)
	requireStored(t, "composer pin", w.send(t, httpapi.PathChatStream, composer), storedCall{
		status: http.StatusBadRequest,
		frames: "gateway: the pinned account is not available\n",
	})
	agent := fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"chat","user_id":%q,"default_route":true,"pin":{"provider":"openai","model":"other-1"}}`, stMember)
	requireStored(t, "agent pin", w.send(t, httpapi.PathChatStream, agent), storedCall{
		status: http.StatusOK,
		frames: "attempt other-1/model_access/team-1; delta from team-1; done team-1",
		calls:  "k12/team-1",
		ledger: []string{"chat 12/team-1@1 user 01 "},
	})

	// The notice names the hop the walk calls next, past a cooling one.
	w.disp.Gates = app.NewGates()
	w.disp.Gates.Observe("r12", domain.ClassRateLimit, time.Minute)
	requireStored(t, "first install hop cooling", w.send(t, httpapi.PathChatStream, storedModelBody(stOther, "other-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt /model_access/workspace-1; delta from workspace-1; done workspace-1",
		calls:  "k13/workspace-1",
		ledger: []string{"chat 13/workspace-1@2 user 01 "},
	})
	w.disp.Gates = nil

	w.exec(t, `UPDATE gateway.provider_accounts SET enabled = false WHERE id <> $1::uuid`, stOther)
	requireStored(t, "every install hop account disabled", w.send(t, httpapi.PathChatStream, storedModelBody(stOther, "other-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt /model_access/; error no_model ",
	})

	w.exec(t, `DELETE FROM gateway.routes WHERE name = 'chat'`)
	requireStored(t, "nothing to fall back on", w.send(t, httpapi.PathChatStream, storedModelBody(stOther, "other-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt /model_access/; error no_model ",
	})
}

// TestStoredModelRunsWhenInstallRouteHasNoHop: with every hop of the
// installed chat route retired, a usable saved model still runs alone at
// position 0, and a stale saved model or route is told with a notice before
// the reply ends no_model.
func TestStoredModelRunsWhenInstallRouteHasNoHop(t *testing.T) {
	w := newStoredWorld(t)
	w.exec(t, `UPDATE gateway.provider_models SET retired = true WHERE model IN ('team-1', 'workspace-1')`)
	requireStored(t, "saved own model", w.send(t, httpapi.PathChatStream, storedModelBody(stOwn, "own-1")), storedCall{
		status: http.StatusOK,
		frames: "delta from own-1; done own-1",
		calls:  "k11/own-1",
		ledger: []string{"chat 11/own-1@0 user 01 "},
	})
	w.adapter.fail = map[string]domain.FailureClass{"own-1": domain.ClassOverloaded}
	// A pin on no route link keeps the default pin retry, then nothing follows.
	requireStored(t, "saved own model fails", w.send(t, httpapi.PathChatStream, storedModelBody(stOwn, "own-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/own-1; attempt own-1/overloaded/; error overloaded own-1",
		calls:  "k11/own-1,k11/own-1",
		ledger: []string{"chat 11/own-1@0 user 01 overloaded", "chat 11/own-1@0 user 01 overloaded"},
	})
	w.adapter.fail = nil
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)
	for _, tc := range []struct{ name, body string }{
		{"stale saved model", storedModelBody(stOther, "other-1")},
		{"stale saved route", storedRouteBody(stNoRoute)},
	} {
		requireStored(t, tc.name, w.send(t, httpapi.PathChatStream, tc.body), storedCall{
			status: http.StatusOK,
			frames: "attempt /model_access/; error no_model ",
		})
	}
}

// snapshotEdit runs edit once, just before the first hop query of a route
// load.
type snapshotEdit struct {
	once sync.Once
	edit func(context.Context)
}

func (s *snapshotEdit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "ORDER BY link.position") {
		s.once.Do(func() { s.edit(ctx) })
	}
	return ctx
}

func (*snapshotEdit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestStoredRouteReadsOneSnapshot: a shared saved route that its owner makes
// private and points at another account in one edit, committed between the
// route read and the hop read, is served wholly as it was: the old hop on
// account 13, never the new one on account 15.
func TestStoredRouteReadsOneSnapshot(t *testing.T) {
	w := newStoredWorld(t)
	w.route(t, stReplace, stManager, "everyone", "shared", "chat", [][2]string{{stWorkspace, "workspace-1"}})
	cfg := w.pool.Config()
	cfg.ConnConfig.Tracer = &snapshotEdit{edit: func(ctx context.Context) {
		tx, err := w.pool.Begin(ctx)
		if err != nil {
			t.Errorf("edit: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE gateway.routes SET visibility = 'private' WHERE id = $1::uuid`, stReplace); err != nil {
			t.Errorf("edit: %v", err)
			return
		}
		if _, err := tx.Exec(ctx, `UPDATE gateway.route_links SET provider_account_id = $2::uuid, model = 'other-1' WHERE route_id = $1::uuid`, stReplace, stOther); err != nil {
			t.Errorf("edit: %v", err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("edit: %v", err)
			return
		}
	}}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	w.disp.Routes = postgres.Store{Pool: pool}
	requireStored(t, "edited between reads", w.send(t, httpapi.PathChatStream, storedRouteBody(stReplace)), storedCall{
		status: http.StatusOK,
		frames: "delta from workspace-1; done workspace-1",
		calls:  "k13/workspace-1",
		ledger: []string{"shared 13/workspace-1@1 user 01 "},
	})
	var visibility string
	if err := w.pool.QueryRow(t.Context(), `SELECT visibility FROM gateway.routes WHERE id = $1::uuid`, stReplace).Scan(&visibility); err != nil || visibility != "private" {
		t.Fatalf("route after the edit = %q, %v", visibility, err)
	}
}

// TestStoredOwnModelKeepsFullFallback: with no configured chat route, a saved
// own model goes first at position 0 and the fallback is the member's whole
// order, own then team then workspace then house, all billed to the member.
// A cooled saved model is skipped with no charge and the team model serves.
// An ordinary pin to the member's own account still falls back only to
// their own links.
func TestStoredOwnModelKeepsFullFallback(t *testing.T) {
	w := newStoredWorld(t)
	w.exec(t, `DELETE FROM gateway.routes WHERE name = 'chat'`)
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)
	w.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'own-2', 2)`, stOwn)

	w.adapter.fail = map[string]domain.FailureClass{"own-1": domain.ClassOverloaded, "own-2": domain.ClassOverloaded, "team-1": domain.ClassOverloaded, "workspace-1": domain.ClassOverloaded}
	requireStored(t, "full order", w.send(t, httpapi.PathChatStream, storedModelBody(stOwn, "own-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/own-2; attempt own-2/overloaded/team-1; attempt team-1/overloaded/workspace-1; attempt workspace-1/overloaded/house-1; delta from house-1; done house-1",
		calls:  "k11/own-1,k11/own-2,k12/team-1,k13/workspace-1,k14/house-1",
		ledger: []string{
			"chat 11/own-1@0 user 01 overloaded",
			"chat 11/own-2@2 user 01 overloaded",
			"chat 12/team-1@3 user 01 overloaded",
			"chat 13/workspace-1@4 user 01 overloaded",
			"chat 14/house-1@5 user 01 ",
		},
	})

	ordinary := fmt.Sprintf(`{"route":"chat","prompt":"hi","source":"chat","user_id":%q,"default_route":true,"pin":{"account_id":%q,"model":"own-1"}}`, stMember, stOwn)
	requireStored(t, "ordinary own pin", w.send(t, httpapi.PathChatStream, ordinary), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/own-2; attempt own-2/overloaded/; error overloaded own-2",
		calls:  "k11/own-1,k11/own-2",
		ledger: []string{"chat 11/own-1@0 user 01 overloaded", "chat 11/own-2@2 user 01 overloaded"},
	})

	w.adapter.fail = nil
	w.disp.Gates = app.NewGates()
	w.disp.Gates.Observe("r11", domain.ClassRateLimit, time.Minute)
	requireStored(t, "cooled saved model", w.send(t, httpapi.PathChatStream, storedModelBody(stOwn, "own-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/model_access/team-1; delta from team-1; done team-1",
		calls:  "k12/team-1",
		ledger: []string{"chat 12/team-1@3 user 01 "},
	})
}

// nameRoutes is a route store that loads routes by name only.
type nameRoutes struct{ store postgres.Store }

func (r nameRoutes) ByName(ctx context.Context, name string) (domain.Route, error) {
	return r.store.ByName(ctx, name)
}

func (r nameRoutes) ByNameFor(ctx context.Context, name string, who domain.Principal) (domain.Route, error) {
	return r.store.ByNameFor(ctx, name, who)
}

// TestStoredChoiceRequiresGatewayDependencies: a stored call on a gateway
// missing what its path needs ends with the exact plain error before any
// frame, provider call or ledger row, though an automatic target is there.
func TestStoredChoiceRequiresGatewayDependencies(t *testing.T) {
	w := newStoredWorld(t)
	full := w.disp

	w.disp.Pins = nil
	requireStored(t, "no pin store", w.send(t, httpapi.PathChatStream, storedModelBody(stOwn, "own-1")), storedCall{
		status: http.StatusBadRequest,
		frames: "gateway: stored chat model requires a pin account store\n",
	})

	w.disp = full
	w.disp.Routes = nameRoutes{store: w.store}
	requireStored(t, "no ByIDFor", w.send(t, httpapi.PathChatStream, storedRouteBody(stRoute)), storedCall{
		status: http.StatusBadRequest,
		frames: "gateway: stored chat route requires a route store with ByIDFor\n",
	})

	w.disp = full
	w.disp.Accounts = nil
	w.exec(t, `DELETE FROM gateway.routes WHERE name = 'chat'`)
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)
	requireStored(t, "no account store", w.send(t, httpapi.PathChatStream, storedModelBody(stOther, "other-1")), storedCall{
		status: http.StatusBadRequest,
		frames: "gateway: stored chat fallback requires a chat account store\n",
	})

	// With every dependency there, the same calls reach a provider.
	w.disp = full
	requireStored(t, "all there", w.send(t, httpapi.PathChatStream, storedModelBody(stOther, "other-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt /model_access/own-1; delta from own-1; done own-1",
		calls:  "k11/own-1",
		ledger: []string{"chat 11/own-1@1 user 01 "},
	})
}

// downPins is a pin account store whose every lookup fails.
type downPins struct{}

func (downPins) PinAccount(context.Context, string, []string, string, string) (domain.Account, bool, error) {
	return domain.Account{}, false, errors.New("pin lookup down")
}

func (downPins) PinProvider(context.Context, string, []string, string, string) (domain.Account, bool, error) {
	return domain.Account{}, false, errors.New("pin lookup down")
}

// downIDRoutes is a route store that loads routes by name but fails every
// load by id.
type downIDRoutes struct{ nameRoutes }

func (downIDRoutes) ByIDFor(context.Context, string, domain.Principal) (domain.Route, error) {
	return domain.Route{}, errors.New("route lookup down")
}

// withNoFallback adds "no_fallback":value right after the opening brace.
func withNoFallback(body, value string) string {
	return strings.Replace(body, "{", `{"no_fallback":`+value+",", 1)
}

// TestStoredNoFallbackEndsTerminally: with "no_fallback":true a stored chat
// stream runs only the saved model or the saved route. A stale choice ends
// with one no_model or no_route frame and no provider call or charge; a
// usable one that fails ends the call on its own failure, and the installed
// route's team-1 is never called. A team model's charge names the team. Bad
// no_fallback input is a 400 before any frame, and an unexpected lookup
// error stays a plain 400.
func TestStoredNoFallbackEndsTerminally(t *testing.T) {
	w := newStoredWorld(t)
	w.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position, retired) VALUES ($1::uuid, 'own-old', 2, true)`, stOwn)
	w.route(t, stTheirs, stManager, "private", "theirs", "chat", [][2]string{{stHouse, "house-1"}})
	w.route(t, stStream, stMember, "private", "mine-stream", "stream", [][2]string{{stOwn, "own-1"}})
	w.route(t, stRevoked, stMember, "private", "mine-other", "chat", [][2]string{{stOther, "other-1"}})
	const stTwoHop = "00000000-0000-4000-8000-000000000027"
	w.route(t, stTwoHop, stMember, "private", "mine-two", "chat", [][2]string{{stOwn, "own-1"}, {stWorkspace, "workspace-1"}})
	w.exec(t, `UPDATE gateway.route_links SET retry_budget = 1 WHERE route_id = $1::uuid AND position = 1`, stTwoHop)
	w.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, stOther)
	model := func(account, name string) string { return withNoFallback(storedModelBody(account, name), "true") }
	saved := func(id string) string { return withNoFallback(storedRouteBody(id), "true") }
	noModel := storedCall{status: http.StatusOK, frames: "error no_model "}
	noRoute := storedCall{status: http.StatusOK, frames: "error no_route "}

	// A usable choice that fails ends on its own failure, though team-1 would answer.
	w.adapter.fail = map[string]domain.FailureClass{"own-1": domain.ClassOverloaded}
	requireStored(t, "own model fails", w.send(t, httpapi.PathChatStream, model(stOwn, "own-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/own-1; attempt own-1/overloaded/; error overloaded own-1",
		calls:  "k11/own-1,k11/own-1",
		ledger: []string{"chat 11/own-1@0 user 01 overloaded", "chat 11/own-1@0 user 01 overloaded"},
	})
	requireStored(t, "saved route fails", w.send(t, httpapi.PathChatStream, saved(stRoute)), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/; error overloaded own-1",
		calls:  "k11/own-1",
		ledger: []string{"mine 11/own-1@1 user 01 overloaded"},
	})
	ownTwice := []string{"mine-two 11/own-1@1 user 01 overloaded", "mine-two 11/own-1@1 user 01 overloaded"}
	requireStored(t, "two-hop route, first hop fails", w.send(t, httpapi.PathChatStream, saved(stTwoHop)), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/own-1; attempt own-1/overloaded/workspace-1; delta from workspace-1; done workspace-1",
		calls:  "k11/own-1,k11/own-1,k13/workspace-1",
		ledger: append(slices.Clone(ownTwice), "mine-two 13/workspace-1@2 user 01 "),
	})
	w.adapter.fail = map[string]domain.FailureClass{"own-1": domain.ClassOverloaded, "workspace-1": domain.ClassOverloaded}
	requireStored(t, "two-hop route, both hops fail", w.send(t, httpapi.PathChatStream, saved(stTwoHop)), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/overloaded/own-1; attempt own-1/overloaded/workspace-1; attempt workspace-1/overloaded/; error overloaded workspace-1",
		calls:  "k11/own-1,k11/own-1,k13/workspace-1",
		ledger: append(slices.Clone(ownTwice), "mine-two 13/workspace-1@2 user 01 overloaded"),
	})
	w.adapter.fail = nil

	// A usable team model runs alone and its charge names the team.
	team := w.send(t, httpapi.PathChatStream, model(stTeam, "team-1"))
	requireStored(t, "team model", team, storedCall{
		status: http.StatusOK,
		frames: "delta from team-1; done team-1",
		calls:  "k12/team-1",
		ledger: []string{"chat 12/team-1@0 user 01 "},
	})
	var ownerTeam string
	if err := w.pool.QueryRow(t.Context(), `
		SELECT COALESCE(owner_team_id::text, '') FROM gateway.ledger
		WHERE source_id = $1::uuid`, fmt.Sprintf("00000000-0000-4000-8000-0000000009%02d", w.sent)).Scan(&ownerTeam); err != nil || ownerTeam != stTeamID {
		t.Fatalf("team model owner_team_id = %q, %v; want %s", ownerTeam, err, stTeamID)
	}

	// A cooled saved model is skipped and nothing follows.
	w.disp.Gates = app.NewGates()
	w.disp.Gates.Observe("r11", domain.ClassRateLimit, time.Minute)
	requireStored(t, "cooled own model", w.send(t, httpapi.PathChatStream, model(stOwn, "own-1")), storedCall{
		status: http.StatusOK,
		frames: "attempt own-1/model_access/; error model_access own-1",
	})
	w.disp.Gates = nil

	// Stale choices end terminally.
	w.exec(t, `DELETE FROM gateway.routes WHERE id = $1::uuid`, stRoute)
	for _, tc := range []struct {
		name, body string
		want       storedCall
	}{
		{"revoked account", model(stOther, "other-1"), noModel},
		{"deleted account", model(stGone, "other-1"), noModel},
		{"retired model", model(stOwn, "own-old"), noModel},
		{"deleted route", saved(stRoute), noRoute},
		{"another person's route", saved(stTheirs), noRoute},
		{"stream route", saved(stStream), noRoute},
		{"every hop's account revoked", saved(stRevoked), noModel},
	} {
		requireStored(t, tc.name, w.send(t, httpapi.PathChatStream, tc.body), tc.want)
	}
	requireStored(t, "no_fallback false", w.send(t, httpapi.PathChatStream, withNoFallback(storedModelBody(stOther, "other-1"), "false")), staleToInstall)

	const refused = "Use a valid stored chat choice.\n"
	who := fmt.Sprintf(`"prompt":"hi","user_id":%q`, stMember)
	pin := `"pin":{"account_id":"` + stOwn + `","model":"own-1"}`
	for _, tc := range []struct{ name, path, body, want string }{
		{"null", httpapi.PathChatStream, withNoFallback(storedModelBody(stOwn, "own-1"), "null"), refused},
		{"a string", httpapi.PathChatStream, withNoFallback(storedModelBody(stOwn, "own-1"), `"yes"`), "bad request\n"},
		{"a number", httpapi.PathChatStream, withNoFallback(storedModelBody(stOwn, "own-1"), "1"), "bad request\n"},
		{"true without stored", httpapi.PathChatStream, `{"no_fallback":true,"route":"chat",` + who + `,"source":"chat","default_route":true,` + pin + `}`, refused},
		{"true with stored false", httpapi.PathChatStream, `{"no_fallback":true,"route":"chat",` + who + `,"source":"chat","default_route":true,"stored":false,` + pin + `}`, refused},
		{"false without stored", httpapi.PathChatStream, `{"no_fallback":false,"route":"chat",` + who + `,"source":"chat","default_route":true,` + pin + `}`, refused},
		{"unary chat", httpapi.PathChat, model(stOwn, "own-1"), refused},
		{"a task", httpapi.PathChatStream, `{"no_fallback":true,"route":"chat",` + who + `,"source":"task","default_route":true,"stored":true,` + pin + `}`, refused},
		{"a credential ref", httpapi.PathChatStream, `{"no_fallback":true,"route":"chat",` + who + `,"source":"chat","credential_ref":"r11","default_route":true,"stored":true,` + pin + `}`, refused},
	} {
		requireStored(t, tc.name, w.send(t, tc.path, tc.body), storedCall{status: http.StatusBadRequest, frames: tc.want})
	}

	full := w.disp
	w.disp.Pins = nil
	requireStored(t, "no pin store", w.send(t, httpapi.PathChatStream, model(stOwn, "own-1")), storedCall{
		status: http.StatusBadRequest,
		frames: "gateway: stored chat model requires a pin account store\n",
	})
	w.disp = full
	w.disp.Routes = nameRoutes{store: w.store}
	requireStored(t, "no ByIDFor", w.send(t, httpapi.PathChatStream, saved(stTwoHop)), storedCall{
		status: http.StatusBadRequest,
		frames: "gateway: stored chat route requires a route store with ByIDFor\n",
	})
	w.disp = full
	w.disp.Pins = downPins{}
	requireStored(t, "pin lookup down", w.send(t, httpapi.PathChatStream, model(stOwn, "own-1")), storedCall{
		status: http.StatusBadRequest,
		frames: "pin lookup down\n",
	})
	w.disp = full
	w.disp.Routes = downIDRoutes{nameRoutes{store: w.store}}
	requireStored(t, "route lookup down", w.send(t, httpapi.PathChatStream, saved(stTwoHop)), storedCall{
		status: http.StatusBadRequest,
		frames: "route lookup down\n",
	})

	// With no account store and no installed route, a stale model is still no_model.
	w.disp = full
	w.disp.Accounts = nil
	w.exec(t, `DELETE FROM gateway.routes WHERE name = 'chat'`)
	requireStored(t, "no account store", w.send(t, httpapi.PathChatStream, model(stOther, "other-1")), noModel)
}
