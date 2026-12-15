//go:build integration

package gateway

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/vertex"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/gateway/snapshot"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func vertexTestKey(t *testing.T, email, keyID string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(map[string]string{ //nolint:gosec // ephemeral RSA test fixture generated in memory
		"type":           "service_account",
		"client_email":   email,
		"private_key_id": keyID,
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":      "https://evil.example/should-be-stripped",
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

type vertexRoundTrip func(*http.Request) (*http.Response, error)

func (f vertexRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type vertexStreamSink struct {
	text  strings.Builder
	tools []app.ToolCallDelta
	done  *app.StreamDone
	fail  *app.StreamFail
}

func (s *vertexStreamSink) Delta(text string) error       { s.text.WriteString(text); return nil }
func (s *vertexStreamSink) Notice(app.StreamNotice) error { return nil }
func (s *vertexStreamSink) Done(d app.StreamDone)         { s.done = &d }
func (s *vertexStreamSink) Fail(f app.StreamFail)         { s.fail = &f }
func (s *vertexStreamSink) ToolCallDelta(d app.ToolCallDelta) error {
	s.tools = append(s.tools, d)
	return nil
}

func TestFeature_UPM401_VertexProviderAddTestChangeAndSecretHygiene(t *testing.T) {
	r := newRig(t, masterKeys(t, 7))
	ctx := context.Background()
	saJSON := vertexTestKey(t, "ada-vertex@demo-proj.iam.gserviceaccount.com", "vertexkeyid0042")

	var tokenHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"test-probe-token","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)

	vAdapter := vertex.NewAdapter()
	vAdapter.Client = tokenSrv.Client()
	vAdapter.TokenURL = tokenSrv.URL
	r.svc.Probes[domain.AdapterVertex] = vAdapter

	regionalURL := "https://us-central1-aiplatform.googleapis.com/v1/projects/demo-proj/locations/us-central1/endpoints/openapi"

	// Reject malformed JSON and mismatched host/location.
	if _, err := r.svc.Add(ctx, ada, app.NewProvider{
		Provider: "vertex", Name: "Bad JSON", Adapter: domain.AdapterVertex, PlanKind: domain.PlanMetered,
		BaseURL: regionalURL, APIKey: "sk-not-json",
	}); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	if _, err := r.svc.Add(ctx, ada, app.NewProvider{
		Provider: "vertex", Name: "Bad Region", Adapter: domain.AdapterVertex, PlanKind: domain.PlanMetered,
		BaseURL: "https://us-central1-aiplatform.googleapis.com/v1/projects/demo-proj/locations/global/endpoints/openapi",
		APIKey:  saJSON,
	}); err == nil {
		t.Fatal("expected host/location mismatch error")
	}

	// Add valid Vertex account.
	created, err := r.svc.Add(ctx, ada, app.NewProvider{
		Provider: "vertex", Name: "Ada Vertex", Adapter: domain.AdapterVertex, PlanKind: domain.PlanMetered,
		BaseURL: regionalURL, APIKey: saJSON, Models: []string{"google/gemini-2.5-flash"},
	})
	if err != nil {
		t.Fatalf("Add vertex: %v", err)
	}
	if created.Adapter != domain.AdapterVertex || created.KeyHint != "0042" || !created.HasKey {
		t.Fatalf("created = %+v", created)
	}

	// Sealed credential opens cleanly and stripped token_uri.
	secrets := DBSecrets{Pool: r.owner, Keys: r.keys}
	opened, err := secrets.Get(created.CredentialRef)
	if err != nil {
		t.Fatalf("DBSecrets.Get: %v", err)
	}
	if strings.Contains(opened, "evil.example") || strings.Contains(opened, "token_uri") {
		t.Fatalf("stored credential retained token_uri")
	}

	// Test saved account: returns OK=true, Models=nil, updates status to Connected.
	testRes, err := r.svc.Test(ctx, ada, app.TestRequest{ID: created.ID, ActorTokenHash: r.session(ada)})
	if err != nil || !testRes.OK || testRes.Models != nil {
		t.Fatalf("Test = %+v err=%v", testRes, err)
	}
	if tokenHits.Load() != 1 {
		t.Fatalf("tokenHits = %d, want 1", tokenHits.Load())
	}

	// Change without APIKey keeps sealed key and hint.
	newName := "Ada Vertex Renamed"
	updated, err := r.svc.Change(ctx, ada, created.ID, app.ProviderChange{Name: &newName})
	if err != nil {
		t.Fatalf("Change: %v", err)
	}
	if updated.Name != newName || updated.KeyHint != "0042" || !updated.HasKey {
		t.Fatalf("updated = %+v", updated)
	}
	if strings.Contains(r.logs.String(), "PRIVATE KEY") || strings.Contains(r.logs.String(), "test-probe-token") {
		t.Fatalf("secret leaked into logs: %s", r.logs.String())
	}
}

func TestFeature_UPM401_VertexDispatchPricingCapabilitiesAndNoEmbed(t *testing.T) {
	r := newRig(t, masterKeys(t, 9))
	ctx := context.Background()

	// Seed the real embedded models.dev snapshot so google-vertex -> vertex is verified end-to-end.
	ver, asOf, snapRows, err := snapshot.Load()
	if err != nil {
		t.Fatalf("snapshot.Load: %v", err)
	}
	if _, err := postgres.SeedCatalog(ctx, r.owner, ver, asOf, snapRows); err != nil {
		t.Fatalf("SeedCatalog: %v", err)
	}

	// Confirm the real snapshot populated vertex rows for Gemini, exact Gemma, and MaaS.
	store := postgres.Store{Pool: r.owner}
	for _, wantModel := range []string{"gemini-2.5-flash", "google/gemma-4-26b-a4b-it-maas", "deepseek-ai/deepseek-v3.2-maas"} {
		row, ok, err := store.CatalogModel(ctx, "vertex", wantModel)
		if err != nil || !ok || row.Vendor != "vertex" {
			t.Fatalf("snapshot missing vertex/%s: ok=%v row=%+v err=%v", wantModel, ok, row, err)
		}
	}

	// Seed deterministic vertex tier & capability rows for exact pinned micro-USD assertions.
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.prices (vendor, model, version, kind, inputs, outputs, input_usd_per_mtok, output_usd_per_mtok, cache_read_usd_per_mtok, cache_write_usd_per_mtok, capabilities, context_window)
		VALUES
			('vertex', 'gemini-tier-test', 'test-v1', 'chat', '{text}', '{text}', 1.25, 10.0, 0.30, 0.0, '{tools}', 1000000),
			('vertex', 'google/gemma-exact-test', 'test-v1', 'chat', '{text}', '{text}', 0.20, 0.80, NULL, NULL, '{tools}', 128000),
			('vertex', 'gemma-exact-test', 'test-v1', 'chat', '{text}', '{text}', 99.0, 99.0, NULL, NULL, '{tools}', 128000),
			('', 'google/cap-vertex-model', 'test-v1', 'chat', '{text}', '{text}', 1.0, 1.0, NULL, NULL, '{}', 128000),
			('vertex', 'cap-vertex-model', 'test-v1', 'chat', '{text}', '{text}', 2.0, 4.0, NULL, NULL, '{tools}', 128000)
		ON CONFLICT (vendor, model) DO UPDATE SET
			input_usd_per_mtok = EXCLUDED.input_usd_per_mtok,
			output_usd_per_mtok = EXCLUDED.output_usd_per_mtok,
			capabilities = EXCLUDED.capabilities`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.price_tiers (vendor, model, context_min_tokens, input_usd_per_mtok, output_usd_per_mtok, cache_read_usd_per_mtok, cache_write_usd_per_mtok)
		VALUES ('vertex', 'gemini-tier-test', 200000, 2.50, 15.0, 0.60, 0.0)
		ON CONFLICT (vendor, model, context_min_tokens) DO UPDATE SET
			input_usd_per_mtok = EXCLUDED.input_usd_per_mtok,
			output_usd_per_mtok = EXCLUDED.output_usd_per_mtok`); err != nil {
		t.Fatal(err)
	}

	saJSON := vertexTestKey(t, "disp@demo-proj.iam.gserviceaccount.com", "dispkeyid123456")
	globalURL := "https://aiplatform.googleapis.com/v1/projects/demo-proj/locations/global/endpoints/openapi"
	acct, err := r.svc.Add(ctx, ada, app.NewProvider{
		Provider: "vertex", Name: "Dispatch Vertex", Adapter: domain.AdapterVertex, PlanKind: domain.PlanMetered,
		BaseURL: globalURL, APIKey: saJSON,
		Models: []string{
			"google/gemini-tier-test",
			"google/gemma-exact-test",
			"deepseek-ai/deepseek-v3.2-maas",
			"google/cap-vertex-model",
			"google/unknown-model-xyz",
		},
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	var mints atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := mints.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600}`, n)
	}))
	t.Cleanup(tokenSrv.Close)

	var apiCalls atomic.Int32
	var force401Once atomic.Bool
	var forceStream401Once atomic.Bool
	var nextPromptTokens atomic.Int64
	nextPromptTokens.Store(1_000_000)
	var nextCompletionTokens atomic.Int64
	nextCompletionTokens.Store(1_000_000)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		apiCalls.Add(1)
		if !strings.HasSuffix(req.URL.Path, "/v1/projects/demo-proj/locations/global/endpoints/openapi/chat/completions") {
			http.Error(w, "wrong path "+req.URL.Path, http.StatusNotFound)
			return
		}
		auth := req.Header.Get("Authorization")
		if force401Once.CompareAndSwap(true, false) && auth == "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if forceStream401Once.CompareAndSwap(true, false) && auth == "Bearer tok-2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if auth != "Bearer tok-1" && auth != "Bearer tok-2" && auth != "Bearer tok-3" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w,
				"data: {\"choices\":[{\"delta\":{\"content\":\"streamed\",\"tool_calls\":[{\"index\":0,\"id\":\"vc1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"v\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"+
					"data: {\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n"+
					"data: [DONE]\n\n",
				nextPromptTokens.Load(), nextCompletionTokens.Load(),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w,
			`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`,
			nextPromptTokens.Load(), nextCompletionTokens.Load(),
		)
	}))
	t.Cleanup(apiSrv.Close)

	transport := vertexRoundTrip(func(req *http.Request) (*http.Response, error) {
		moved := req.Clone(req.Context())
		if req.URL.Hostname() == "oauth2.googleapis.com" {
			moved.URL.Scheme = "http"
			moved.URL.Host = strings.TrimPrefix(tokenSrv.URL, "http://")
		} else {
			moved.URL.Scheme = "http"
			moved.URL.Host = strings.TrimPrefix(apiSrv.URL, "http://")
		}
		moved.Host = ""
		return http.DefaultTransport.RoundTrip(moved)
	})
	vAdapter := vertex.NewAdapter()
	vAdapter.Client = &http.Client{Transport: transport}

	disp := app.Dispatch{
		Routes:  store,
		Pins:    store,
		Secrets: chainKeys{DBSecrets{Pool: r.owner, Keys: r.keys}},
		Prices:  store,
		Ledger:  store,
		Limits:  store,
		Teams:   store,
		Chat:    map[string]app.Chatter{domain.AdapterVertex: vAdapter},
		Stream:  map[string]app.StreamChatter{domain.AdapterVertex: vAdapter},
		Embed:   map[string]app.Embedder{}, // vertex intentionally absent
		Gates:   app.NewGates(),
		VendorCaps: func(vendor, model string) ([]string, bool) {
			have, ok, cerr := store.CapabilitiesForVendor(ctx, vendor, model)
			if cerr != nil || !ok {
				return nil, false
			}
			return have, true
		},
	}

	makeRoute := func(routeName, capability, model string, need []string) {
		t.Helper()
		if need == nil {
			need = []string{}
		}
		var routeID string
		if err := r.owner.QueryRow(ctx, `
			INSERT INTO gateway.routes (name, capability, installed) VALUES ($1, $2, true) RETURNING id::text`,
			routeName, capability).Scan(&routeID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget, required_capabilities)
			VALUES ($1::uuid, 1, $2::uuid, $3, 0, $4)`,
			routeID, acct.ID, model, need); err != nil {
			t.Fatal(err)
		}
	}

	latestLedger := func(model string) (cost *int64, source string, estimated bool) {
		t.Helper()
		if err := r.owner.QueryRow(ctx, `
			SELECT cost_micro_usd, price_source, estimated
			FROM gateway.ledger
			WHERE provider_account_id = $1::uuid AND model = $2
			ORDER BY at DESC, id DESC LIMIT 1`, acct.ID, model).Scan(&cost, &source, &estimated); err != nil {
			t.Fatalf("ledger query %s: %v", model, err)
		}
		return cost, source, estimated
	}

	who := domain.Principal{User: ada, Source: domain.SourceChat}
	input := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Text: "hi"}}}

	// 1. Base tier (<=200k input) on google/gemini-tier-test -> resolves vertex/gemini-tier-test:
	//    100k * $1.25/MTok + 100k * $10/MTok = 125_000 + 1_000_000 = 1_125_000 micro-USD.
	makeRoute("v-tier", "chat", "google/gemini-tier-test", nil)
	nextPromptTokens.Store(100_000)
	nextCompletionTokens.Store(100_000)
	if _, err := disp.ChatCall(ctx, "v-tier", "", who, input); err != nil {
		t.Fatalf("base tier chat: %v", err)
	}
	cost, src, est := latestLedger("google/gemini-tier-test")
	if cost == nil || *cost != 1_125_000 || src != "models_dev" || est {
		t.Fatalf("base tier ledger = cost:%v src:%q est:%t, want 1125000 models_dev false", cost, src, est)
	}
	if mints.Load() != 1 {
		t.Fatalf("mints after call 1 = %d, want 1", mints.Load())
	}

	// 2. High tier (>200k input) uses cached token (mints still 1) and resolves vertex/gemini-tier-test >200k tier:
	//    300k * $2.50/MTok + 100k * $15/MTok = 750_000 + 1_500_000 = 2_250_000 micro-USD.
	nextPromptTokens.Store(300_000)
	nextCompletionTokens.Store(100_000)
	if _, err := disp.ChatCall(ctx, "v-tier", "", who, input); err != nil {
		t.Fatalf("high tier chat: %v", err)
	}
	cost, src, est = latestLedger("google/gemini-tier-test")
	if cost == nil || *cost != 2_250_000 || src != "models_dev" || est {
		t.Fatalf("high tier ledger = cost:%v src:%q est:%t, want 2250000 models_dev false", cost, src, est)
	}
	if mints.Load() != 1 {
		t.Fatalf("mints after cached call 2 = %d, want 1", mints.Load())
	}

	// 3. Exact match preserved for google/gemma-exact-test ($0.20 in, $0.80 out), NOT stripped to gemma-exact-test ($99/$99),
	//    AND exercises 401 cache eviction + single retry (mints becomes 2).
	makeRoute("v-gemma", "chat", "google/gemma-exact-test", nil)
	force401Once.Store(true)
	nextPromptTokens.Store(1_000_000)
	nextCompletionTokens.Store(1_000_000)
	if _, err := disp.ChatCall(ctx, "v-gemma", "", who, input); err != nil {
		t.Fatalf("gemma chat: %v", err)
	}
	cost, src, est = latestLedger("google/gemma-exact-test")
	if cost == nil || *cost != 1_000_000 || src != "models_dev" || est {
		t.Fatalf("gemma exact ledger = cost:%v src:%q est:%t, want 1000000 models_dev false", cost, src, est)
	}
	if mints.Load() != 2 {
		t.Fatalf("mints after 401 retry = %d, want 2", mints.Load())
	}

	// 4. Capability-gated dispatch resolves vertex/cap-vertex-model (with tools) instead of ''/google/cap-vertex-model (no tools).
	makeRoute("v-cap", "chat", "google/cap-vertex-model", []string{"tools"})
	nextPromptTokens.Store(1_000_000)
	nextCompletionTokens.Store(1_000_000)
	if _, err := disp.ChatCall(ctx, "v-cap", "", who, input); err != nil {
		t.Fatalf("capability-gated chat failed: %v", err)
	}
	cost, src, est = latestLedger("google/cap-vertex-model")
	if cost == nil || *cost != 6_000_000 || src != "models_dev" || est {
		t.Fatalf("cap model ledger = cost:%v src:%q est:%t, want 6000000 models_dev false", cost, src, est)
	}

	// 5. Partial per-account price override on google/gemini-tier-test (input override $5.00/MTok, output falls back to catalog $10.00/MTok):
	//    100k * $5 + 100k * $10 = 1_500_000 micro-USD.
	inOverride := int64(5_000_000)
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.price_overrides (account_id, model, input_micro_usd_per_mtok, updated_by)
		VALUES ($1::uuid, 'google/gemini-tier-test', $2, $3::uuid)`, acct.ID, inOverride, ada); err != nil {
		t.Fatal(err)
	}
	nextPromptTokens.Store(100_000)
	nextCompletionTokens.Store(100_000)
	if _, err := disp.ChatCall(ctx, "v-tier", "", who, input); err != nil {
		t.Fatalf("partial override chat: %v", err)
	}
	cost, src, est = latestLedger("google/gemini-tier-test")
	if cost == nil || *cost != 1_500_000 || src != "override" || est {
		t.Fatalf("partial override ledger = cost:%v src:%q est:%t, want 1500000 override false", cost, src, est)
	}

	// 6. pricing_models alias + pricing_provider override + unknown model (NULL cost when vendor has no catalog rows).
	if _, err := r.owner.Exec(ctx, `
		UPDATE gateway.provider_accounts
		SET pricing_models = '{"google/unknown-model-xyz":"gemini-tier-test"}'::jsonb
		WHERE id = $1::uuid`, acct.ID); err != nil {
		t.Fatal(err)
	}
	makeRoute("v-alias", "chat", "google/unknown-model-xyz", nil)
	nextPromptTokens.Store(100_000)
	nextCompletionTokens.Store(100_000)
	if _, err := disp.ChatCall(ctx, "v-alias", "", who, input); err != nil {
		t.Fatalf("pricing_models alias chat: %v", err)
	}
	cost, src, est = latestLedger("google/unknown-model-xyz")
	if cost == nil || *cost != 1_125_000 || src != "models_dev" || est {
		t.Fatalf("pricing_models alias ledger = cost:%v src:%q est:%t, want 1125000 models_dev false", cost, src, est)
	}

	// Clear pricing_models on the Vertex host -> unknown model falls back to Vertex's vendor estimate rate.
	if _, err := r.owner.Exec(ctx, `
		UPDATE gateway.provider_accounts
		SET pricing_models = '{}'::jsonb
		WHERE id = $1::uuid`, acct.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := disp.ChatCall(ctx, "v-alias", "", who, input); err != nil {
		t.Fatalf("vertex estimate unknown model chat: %v", err)
	}
	cost, src, est = latestLedger("google/unknown-model-xyz")
	if cost == nil || *cost <= 0 || src != "estimate" || !est {
		t.Fatalf("vertex unknown model ledger = cost:%v src:%q est:%t, want positive estimate true", cost, src, est)
	}

	// Pointing at a custom proxy host (no PricingVendor, no pricing_provider) -> unknown model records NULL cost (never 0).
	if _, err := r.owner.Exec(ctx, `
		UPDATE gateway.provider_accounts
		SET base_url = 'https://vertex-proxy.example.com/v1/projects/demo-proj/locations/global/endpoints/openapi',
		    pricing_provider = ''
		WHERE id = $1::uuid`, acct.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := disp.ChatCall(ctx, "v-alias", "", who, input); err != nil {
		t.Fatalf("proxy unknown model chat: %v", err)
	}
	cost, src, est = latestLedger("google/unknown-model-xyz")
	if cost != nil || src != "unknown" || est {
		t.Fatalf("unknown model ledger = cost:%v src:%q est:%t, want nil unknown false", cost, src, est)
	}

	// Setting pricing_provider = 'vertex' on a custom proxy host restores exact Vertex alias pricing.
	if _, err := r.owner.Exec(ctx, `
		UPDATE gateway.provider_accounts
		SET pricing_provider = 'vertex'
		WHERE id = $1::uuid`, acct.ID); err != nil {
		t.Fatal(err)
	}
	nextPromptTokens.Store(100_000)
	nextCompletionTokens.Store(100_000)
	if _, err := disp.ChatCall(ctx, "v-tier", "", who, input); err != nil {
		t.Fatalf("proxy with pricing_provider=vertex chat: %v", err)
	}
	cost, src, est = latestLedger("google/gemini-tier-test")
	if cost == nil || *cost != 1_500_000 || src != "override" || est {
		t.Fatalf("proxy pricing_provider=vertex ledger = cost:%v src:%q est:%t, want 1500000 override false", cost, src, est)
	}

	// 7. Streamed chat with tool-call deltas + cached-token 401 recovery + exact new ledger rows.
	var beforeStreamRows int
	if err := r.owner.QueryRow(ctx, `
		SELECT count(*) FROM gateway.ledger
		WHERE provider_account_id = $1::uuid AND model = 'google/gemini-tier-test'`, acct.ID).Scan(&beforeStreamRows); err != nil {
		t.Fatal(err)
	}
	forceStream401Once.Store(true)
	nextPromptTokens.Store(120_000)
	nextCompletionTokens.Store(80_000)
	sink := &vertexStreamSink{}
	if err := disp.ChatStreamCall(ctx, "v-tier", "", who, input, 0, sink); err != nil {
		t.Fatalf("ChatStreamCall: %v", err)
	}
	if sink.fail != nil || sink.done == nil || sink.text.String() != "streamed" {
		t.Fatalf("stream sink = text:%q done:%+v fail:%+v", sink.text.String(), sink.done, sink.fail)
	}
	if len(sink.tools) != 1 || sink.tools[0].ID != "vc1" || sink.tools[0].Name != "lookup" {
		t.Fatalf("stream tool deltas = %+v", sink.tools)
	}
	// 120k * $5.00 override + 80k * $10.00 catalog = 600_000 + 800_000 = 1_400_000 micro-USD.
	if sink.done.CostMicroUSD == nil || *sink.done.CostMicroUSD != 1_400_000 {
		t.Fatalf("stream done cost = %v, want 1400000", sink.done.CostMicroUSD)
	}
	if mints.Load() != 3 {
		t.Fatalf("mints after streamed 401 retry = %d, want 3", mints.Load())
	}
	var afterStreamRows, gotIn, gotOut int
	if err := r.owner.QueryRow(ctx, `
		SELECT count(*) FROM gateway.ledger
		WHERE provider_account_id = $1::uuid AND model = 'google/gemini-tier-test'`, acct.ID).Scan(&afterStreamRows); err != nil {
		t.Fatal(err)
	}
	// The cached token's 401 is its own request and row; the retry is the next.
	if afterStreamRows != beforeStreamRows+2 {
		t.Fatalf("streamed ledger rows = %d, want %d", afterStreamRows, beforeStreamRows+2)
	}
	if err := r.owner.QueryRow(ctx, `
		SELECT input_tokens, output_tokens, cost_micro_usd, price_source, estimated
		FROM gateway.ledger
		WHERE provider_account_id = $1::uuid AND model = 'google/gemini-tier-test'
		ORDER BY at DESC, id DESC LIMIT 1`, acct.ID).Scan(&gotIn, &gotOut, &cost, &src, &est); err != nil {
		t.Fatal(err)
	}
	if gotIn != 120_000 || gotOut != 80_000 || cost == nil || *cost != 1_400_000 || src != "override" || est {
		t.Fatalf("streamed ledger = in:%d out:%d cost:%v src:%q est:%t, want 120000 80000 1400000 override false", gotIn, gotOut, cost, src, est)
	}

	// 8. Embed route reaching a Vertex-only link is refused without calling Vertex or writing a ledger row.
	makeRoute("v-embed", "embed", "google/gemini-tier-test", nil)
	beforeCalls := apiCalls.Load()
	_, _, err = disp.EmbedCall(ctx, "v-embed", "", who, []string{"hello"})
	if err == nil {
		t.Fatal("expected embed on Vertex-only route to fail")
	}
	if apiCalls.Load() != beforeCalls {
		t.Fatalf("Vertex API called during embed: before=%d after=%d", beforeCalls, apiCalls.Load())
	}
}

func TestFeature_UPM401_VertexDailyCheckPreservesModelsAndCatchesRevokedKey(t *testing.T) {
	r := newRig(t, masterKeys(t, 11))
	ctx := context.Background()
	saJSON := vertexTestKey(t, "check@demo-proj.iam.gserviceaccount.com", "checkkeyid0099")
	acct, err := r.svc.Add(ctx, ada, app.NewProvider{
		Provider: "vertex", Name: "Daily Vertex", Adapter: domain.AdapterVertex, PlanKind: domain.PlanMetered,
		BaseURL: "https://aiplatform.googleapis.com/v1/projects/demo-proj/locations/global/endpoints/openapi",
		APIKey:  saJSON,
		Models:  []string{"google/gemini-2.5-flash"},
	})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	var revoked atomic.Bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if revoked.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"key disabled"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"tok-daily","expires_in":3600}`)
	}))
	t.Cleanup(tokenSrv.Close)

	vAdapter := vertex.NewAdapter()
	vAdapter.Client = tokenSrv.Client()
	vAdapter.TokenURL = tokenSrv.URL

	var notified []string
	deps := ProviderCheckDeps{
		Owner:   r.owner,
		App:     r.app,
		Secrets: DBSecrets{Pool: r.owner, Keys: r.keys},
		Probes:  map[string]app.Prober{domain.AdapterVertex: vAdapter},
		ActiveUser: func(context.Context, string) (bool, error) {
			return true, nil
		},
		Notify: func(_ context.Context, _ pgx.Tx, _ string, title string) error {
			notified = append(notified, title)
			return nil
		},
	}

	// Run 3 consecutive healthy daily checks: manually added model must never accrue misses or retire.
	for i := range 3 {
		if err := CheckAccountOnce(ctx, deps, acct.ID); err != nil {
			t.Fatalf("CheckAccountOnce %d: %v", i, err)
		}
	}
	var status string
	var misses int
	var retired bool
	if err := r.owner.QueryRow(ctx, `
		SELECT a.status, pm.misses, pm.retired
		FROM gateway.provider_accounts a
		JOIN gateway.provider_models pm ON pm.account_id = a.id
		WHERE a.id = $1::uuid`, acct.ID).Scan(&status, &misses, &retired); err != nil {
		t.Fatal(err)
	}
	if status != domain.StatusConnected || misses != 0 || retired {
		t.Fatalf("after 3 checks: status=%q misses=%d retired=%t", status, misses, retired)
	}

	// Revoke key (400 invalid_grant): daily check bypasses cache, marks Key rejected, and notifies owner.
	revoked.Store(true)
	if err := CheckAccountOnce(ctx, deps, acct.ID); err != nil {
		t.Fatalf("CheckAccountOnce revoked: %v", err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT status FROM gateway.provider_accounts WHERE id = $1::uuid`, acct.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != domain.StatusKeyRejected || len(notified) != 1 || !strings.Contains(notified[0], "API key was rejected") {
		t.Fatalf("after revoke: status=%q notified=%v", status, notified)
	}
}

// vertexStaleRig is app.Dispatch wired as Mount wires it, on the
// upmo_gateway login with the real DispatchKeys and a worker, and one
// Vertex adapter whose token and API servers the test controls. Every
// account is a metered house account on the global Vertex URL.
type vertexStaleRig struct {
	r       *rig
	disp    app.Dispatch
	adapter *vertex.Adapter

	mu        sync.Mutex
	tokenHits int
	apiHits   int
	minted    string
	seeded    map[string]bool
	uses      map[string]int
	// answer is the status for one completion request with token, its use
	// n (1 for the first); 0 is a reply.
	answer func(token string, seeded bool, n int) int
}

const vertexGlobalURL = "https://aiplatform.googleapis.com/v1/projects/demo-proj/locations/global/endpoints/openapi"

func newVertexStaleRig(t *testing.T) *vertexStaleRig {
	t.Helper()
	v := &vertexStaleRig{r: newRig(t, masterKeys(t, 13)), seeded: map[string]bool{}, uses: map[string]int{}}
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		v.mu.Lock()
		v.tokenHits++
		v.minted = fmt.Sprintf("tok-%d", v.tokenHits)
		tok := v.minted
		v.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, tok)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		v.mu.Lock()
		v.apiHits++
		v.uses[tok]++
		seeded, n, answer := v.seeded[tok], v.uses[tok], v.answer
		v.mu.Unlock()
		if status := answer(tok, seeded, n); status != 0 {
			w.WriteHeader(status)
			return
		}
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"streamed\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"yes"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	}))
	t.Cleanup(apiSrv.Close)
	v.adapter = vertex.NewAdapter()
	v.adapter.Client = &http.Client{Transport: vertexRoundTrip(func(req *http.Request) (*http.Response, error) {
		moved := req.Clone(req.Context())
		moved.URL.Scheme = "http"
		if req.URL.Hostname() == "oauth2.googleapis.com" {
			moved.URL.Host = strings.TrimPrefix(tokenSrv.URL, "http://")
		} else {
			moved.URL.Host = strings.TrimPrefix(apiSrv.URL, "http://")
		}
		moved.Host = ""
		return http.DefaultTransport.RoundTrip(moved)
	})}
	gw := pgtest.Login(t, v.r.owner, "upmo_gateway")
	store := postgres.Store{Pool: gw}
	status := app.NewStatusRecorder(store.RecordStatus)
	t.Cleanup(status.Stop)
	v.disp = app.Dispatch{
		Routes:   store,
		Pins:     store,
		Accounts: store,
		Secrets:  DispatchKeys{Pool: gw, Env: EnvSecrets{}, Unwrap: v.r.worker.client(t, svcsig.AudienceWorkerGateway)},
		Prices:   store,
		Ledger:   store,
		Limits:   store,
		Teams:    store,
		Decide:   map[string]app.Decider{domain.AdapterVertex: v.adapter},
		Chat:     map[string]app.Chatter{domain.AdapterVertex: v.adapter},
		Stream:   map[string]app.StreamChatter{domain.AdapterVertex: v.adapter},
		Gates:    app.NewGates(),
		Status:   status,
	}
	return v
}

// account adds a house Vertex account with its own sealed service account
// key, seeds the adapter's token cache for it, and returns its id.
func (v *vertexStaleRig) account(t *testing.T, name, status, model string) string {
	t.Helper()
	ctx := t.Context()
	sa := vertexTestKey(t, name+"@demo-proj.iam.gserviceaccount.com", "keyid"+name)
	sealed, err := v.r.keys.SealCredential(ctx, name, sa)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.r.owner.Exec(ctx, `
		INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1, $2, $3, $4, $5, $6)`,
		name, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := v.r.owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility, base_url, status)
		VALUES ($1, 'vertex', $1, 'metered', true, 'everyone', $2, $3) RETURNING id::text`, name, vertexGlobalURL, status).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := v.r.owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 1)`, id, model); err != nil {
		t.Fatal(err)
	}
	if _, class, err := v.adapter.Probe(ctx, app.Attempt{Adapter: domain.AdapterVertex, BaseURL: vertexGlobalURL, PlanKind: domain.PlanMetered, Secret: sa}); err != nil || class != domain.ClassOK {
		t.Fatalf("seed %s: %s %v", name, class, err)
	}
	v.mu.Lock()
	v.seeded[v.minted] = true
	v.mu.Unlock()
	return id
}

func (v *vertexStaleRig) route(t *testing.T, name, capability, decision string, retries int, accounts map[string]string) {
	t.Helper()
	ctx := t.Context()
	var route string
	if err := v.r.owner.QueryRow(ctx, `INSERT INTO gateway.routes (name, capability, decision, installed) VALUES ($1, $2, $3, true) RETURNING id::text`,
		name, capability, decision).Scan(&route); err != nil {
		t.Fatal(err)
	}
	for id, model := range accounts {
		if _, err := v.r.owner.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, 1, $2::uuid, $3, $4)`, route, id, model, retries); err != nil {
			t.Fatal(err)
		}
	}
}

func (v *vertexStaleRig) hits() (api, tokens int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.apiHits, v.tokenHits
}

// ledger returns the rows of account in id order as "<class> latency=<bool>".
func (v *vertexStaleRig) ledger(t *testing.T, account string) []string {
	t.Helper()
	rows, err := v.r.owner.Query(t.Context(), `
		SELECT failure_class, latency_ms IS NOT NULL FROM gateway.ledger
		WHERE provider_account_id = $1::uuid ORDER BY id`, account)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var class string
		var latency bool
		err := row.Scan(&class, &latency)
		return fmt.Sprintf("%s latency=%t", class, latency), err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// connected waits for the status recorder to mark account Connected and
// fails at once if it marks it Key rejected.
func (v *vertexStaleRig) connected(t *testing.T, account string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status string
		if err := v.r.owner.QueryRow(t.Context(), `SELECT status FROM gateway.provider_accounts WHERE id = $1::uuid`, account).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == domain.StatusKeyRejected {
			t.Fatal("a stale token marked the account Key rejected")
		}
		if status == domain.StatusConnected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("account status = %q, want Connected", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// noticeSink records a stream's notices as well as its end.
type noticeSink struct {
	vertexStreamSink
	notices []app.StreamNotice
}

func (s *noticeSink) Notice(n app.StreamNotice) error { s.notices = append(s.notices, n); return nil }

// Invariants 12 and 13: a cached token's 401 is one adapter call and one
// ledger row; dispatch reads the key again and sends a new request, with no
// cooling, no Key rejected and no notice.
func TestFeature_UPM484_VertexStaleTokenRetryIsItsOwnRequest(t *testing.T) {
	v := newVertexStaleRig(t)
	ctx := t.Context()
	house := domain.Principal{Source: domain.SourceSystem}
	input := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Text: "hi"}}}
	v.answer = func(_ string, seeded bool, _ int) int {
		if seeded {
			return http.StatusUnauthorized
		}
		return 0
	}
	stale := []string{"credential latency=true", " latency=true"}

	calls := []struct {
		name string
		call func(route string) error
	}{
		{"decide", func(route string) error {
			_, err := v.disp.DecideCall(ctx, route, "", house, domain.DecideRequest{Kind: domain.DecisionYesNo, Prompt: "ok?"})
			return err
		}},
		{"chat", func(route string) error {
			_, err := v.disp.ChatCall(ctx, route, "", house, input)
			return err
		}},
		{"stream", func(route string) error {
			sink := &noticeSink{}
			if err := v.disp.ChatStreamCall(ctx, route, "", house, input, 0, sink); err != nil {
				return err
			}
			if sink.done == nil || sink.fail != nil || len(sink.notices) != 0 {
				return fmt.Errorf("stream done=%+v fail=%+v notices=%+v, want done and no notice", sink.done, sink.fail, sink.notices)
			}
			return nil
		}},
	}
	for _, c := range calls {
		capability := "chat"
		decision := ""
		if c.name == "decide" {
			capability, decision = "decide", string(domain.DecisionYesNo)
		}
		// Not connected until the recorder hears the reply.
		id := v.account(t, "v"+c.name, domain.StatusNotConnected, "google/gemini-2.5-flash")
		v.route(t, "r-"+c.name, capability, decision, 0, map[string]string{id: "google/gemini-2.5-flash"})
		api, tokens := v.hits()
		if err := c.call("r-" + c.name); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if a, tk := v.hits(); a-api != 2 || tk-tokens != 1 {
			t.Fatalf("%s: completion hits %d, token hits %d, want 2 and 1", c.name, a-api, tk-tokens)
		}
		if got := v.ledger(t, id); !slices.Equal(got, stale) {
			t.Fatalf("%s ledger = %q, want %q", c.name, got, stale)
		}
		v.connected(t, id)
		if c.name == "chat" {
			// No cooling gate: the next call goes straight to the provider.
			api, _ := v.hits()
			if err := c.call("r-chat"); err != nil {
				t.Fatalf("second chat: %v", err)
			}
			if a, _ := v.hits(); a-api != 1 {
				t.Fatalf("second chat completion hits = %d, want 1", a-api)
			}
		}
	}

	// A second 401 on the retry is a plain credential failure: the turn
	// moves on, with no third request on the link.
	v.answer = func(string, bool, int) int { return http.StatusUnauthorized }
	twice := v.account(t, "vtwice", domain.StatusConnected, "google/gemini-2.5-flash")
	v.route(t, "r-twice", "chat", "", 0, map[string]string{twice: "google/gemini-2.5-flash"})
	api, _ := v.hits()
	if _, err := v.disp.ChatCall(ctx, "r-twice", "", house, input); err == nil {
		t.Fatal("chat with every token rejected = nil, want an error")
	}
	if a, _ := v.hits(); a-api != 2 {
		t.Fatalf("completion hits = %d, want 2", a-api)
	}
	if got := v.ledger(t, twice); !slices.Equal(got, []string{"credential latency=true", "credential latency=true"}) {
		t.Fatalf("ledger = %q, want two credential rows", got)
	}

	// The account is disabled before the cached token's 401 returns: the
	// retry reads the key again and is refused, so no token is exchanged and
	// no second completion is sent. Neither row opens a cooling gate.
	var disabled string
	v.answer = func(_ string, seeded bool, _ int) int {
		if seeded {
			if _, err := v.r.owner.Exec(context.Background(), `UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, disabled); err != nil {
				t.Error(err)
			}
			return http.StatusUnauthorized
		}
		return 0
	}
	disabled = v.account(t, "vdisabled", domain.StatusConnected, "google/gemini-2.5-flash")
	v.route(t, "r-disabled", "chat", "", 0, map[string]string{disabled: "google/gemini-2.5-flash"})
	api, tokens := v.hits()
	if _, err := v.disp.ChatCall(ctx, "r-disabled", "", house, input); err == nil {
		t.Fatal("chat with the account disabled mid-turn = nil, want an error")
	}
	if a, tk := v.hits(); a-api != 1 || tk-tokens != 0 {
		t.Fatalf("disabled: completion hits %d, token hits %d, want 1 and 0", a-api, tk-tokens)
	}
	if got := v.ledger(t, disabled); !slices.Equal(got, []string{"credential latency=true", "model_access latency=false"}) {
		t.Fatalf("disabled ledger = %q, want credential then model_access", got)
	}
	if _, err := v.r.owner.Exec(ctx, `UPDATE gateway.provider_accounts SET enabled = true WHERE id = $1::uuid`, disabled); err != nil {
		t.Fatal(err)
	}
	api, _ = v.hits()
	if _, err := v.disp.ChatCall(ctx, "r-disabled", "", house, input); err != nil {
		t.Fatalf("chat after re-enable: %v", err)
	}
	if a, _ := v.hits(); a-api != 1 {
		t.Fatalf("chat after re-enable completion hits = %d, want 1", a-api)
	}

	// Stale, then 500 on the fresh token: the turn fails as transient, and
	// the stale result opened no cooling gate for the next call.
	v.answer = func(_ string, seeded bool, n int) int {
		switch {
		case seeded:
			return http.StatusUnauthorized
		case n == 1:
			return http.StatusInternalServerError
		}
		return 0
	}
	then500 := v.account(t, "vthen500", domain.StatusNotConnected, "google/gemini-2.5-flash")
	v.route(t, "r-then500", "chat", "", 0, map[string]string{then500: "google/gemini-2.5-flash"})
	api, _ = v.hits()
	if _, err := v.disp.ChatCall(ctx, "r-then500", "", house, input); err == nil {
		t.Fatal("stale then 500 = nil, want an error")
	}
	if got := v.ledger(t, then500); !slices.Equal(got, []string{"credential latency=true", "transient latency=true"}) {
		t.Fatalf("ledger = %q, want credential then transient", got)
	}
	if _, err := v.disp.ChatCall(ctx, "r-then500", "", house, input); err != nil {
		t.Fatalf("chat after stale then 500: %v", err)
	}
	if a, _ := v.hits(); a-api != 3 {
		t.Fatalf("completion hits = %d, want 3", a-api)
	}
	v.connected(t, then500)
}

// Invariant 14: an implicit turn sends at most 12 completion requests, a
// stale retry included; token exchanges are not counted.
func TestFeature_UPM484_ImplicitTurnSendsAtMostTwelveVertexCompletions(t *testing.T) {
	v := newVertexStaleRig(t)
	ctx := t.Context()
	v.r.session(ada) // ada is a person
	// A seeded token is rejected, a fresh one fails with 500 on its first use
	// and is rejected on its second.
	v.answer = func(_ string, seeded bool, n int) int {
		if !seeded && n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusUnauthorized
	}
	// The pin's account is Not connected, so the pin keeps the default budget.
	pin := v.account(t, "vpin", domain.StatusNotConnected, "p-model")
	for i := 1; i <= 10; i++ {
		v.account(t, fmt.Sprintf("v%02d", i), domain.StatusConnected, fmt.Sprintf("m%d", i))
	}
	api, tokens := v.hits()
	sink := &noticeSink{}
	who := domain.Principal{User: ada, Source: domain.SourceChat}
	if err := v.disp.ChatStreamDefault(ctx, "chat", "", who, domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Text: "hi"}}},
		domain.Pin{AccountID: pin, Model: "p-model"}, 0, sink); err != nil {
		t.Fatal(err)
	}
	a, tk := v.hits()
	if a-api != 12 || tk-tokens == 0 {
		t.Fatalf("completion hits = %d, token hits = %d, want 12 and some", a-api, tk-tokens)
	}
	var classes []string
	rows, err := v.r.owner.Query(ctx, `SELECT failure_class FROM gateway.ledger ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	if classes, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if len(classes) != 12 || classes[11] != string(domain.ClassCredential) {
		t.Fatalf("ledger classes = %q, want 12 ending in credential", classes)
	}
	n := len(sink.notices)
	if n == 0 || sink.notices[n-1] != (app.StreamNotice{FailedModel: "m5", Class: domain.ClassCredential, NextModel: ""}) {
		t.Fatalf("notices = %+v, want the last {m5 credential \"\"}", sink.notices)
	}
	if sink.fail == nil || sink.fail.Class != domain.ClassCredential || sink.fail.Model != "m5" || sink.done != nil {
		t.Fatalf("fail = %+v done = %+v, want Fail {credential m5}", sink.fail, sink.done)
	}
}

type retryBillingChatter struct {
	hits  int
	onHit func(attempt app.Attempt, n int) (domain.ChatResult, domain.FailureClass, error)
}

func (c *retryBillingChatter) Chat(_ context.Context, attempt app.Attempt, _ domain.Request) (domain.ChatResult, domain.FailureClass, error) {
	c.hits++
	return c.onHit(attempt, c.hits)
}

// TestFeature_UPM484_RetryBilledByKeyReadVisibility proves a private metered
// account shared mid-turn is reserved and booked by the visibility that
// authorized the retry: under a spent limit the retry is refused, under room
// it holds and is charged.
func TestFeature_UPM484_RetryBilledByKeyReadVisibility(t *testing.T) {
	ctx := t.Context()
	r := newRig(t, masterKeys(t, 11))
	r.person("founder", "owner")
	person := r.person("alice", "member")

	sealed, err := r.keys.SealCredential(ctx, "own_p", "sk-p")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		"own_p", sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		t.Fatal(err)
	}
	var accountID string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, name, adapter, credential_ref, plan_kind, house, base_url, status)
		VALUES ($1::uuid, 'private', 'own_p', 'openai_compat', 'own_p', 'metered', false, 'https://example.invalid/v1', 'Connected')
		RETURNING id::text`, person).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	var routeID string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO gateway.routes (name, capability, decision, installed)
		VALUES ('mine', 'chat', '', true) RETURNING id::text`).Scan(&routeID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
		VALUES ($1::uuid, 1, $2::uuid, 'm-p', 1)`, routeID, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd)
		VALUES ('person', $1::uuid, 0)`, person); err != nil {
		t.Fatal(err)
	}

	chatter := &retryBillingChatter{}
	gw := pgtest.Login(t, r.owner, "upmo_gateway")
	store := postgres.Store{Pool: gw}
	disp := app.Dispatch{
		Routes:   store,
		Pins:     store,
		Accounts: store,
		Secrets:  DispatchKeys{Pool: gw, Env: EnvSecrets{}, Unwrap: r.worker.client(t, svcsig.AudienceWorkerGateway)},
		Prices:   store,
		Ledger:   store,
		Limits:   store,
		Teams:    store,
		Chat:     map[string]app.Chatter{domain.AdapterOpenAI: chatter},
		Gates:    app.NewGates(),
	}

	chargedRows := func(t *testing.T) []string {
		t.Helper()
		rows, err := r.owner.Query(ctx, `
			SELECT charged_to_limit, hold_id IS NOT NULL FROM gateway.ledger
			WHERE provider_account_id = $1::uuid ORDER BY id`, accountID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var charged, hold bool
			if err := rows.Scan(&charged, &hold); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("charged=%t hold=%t", charged, hold))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	chatter.onHit = func(attempt app.Attempt, n int) (domain.ChatResult, domain.FailureClass, error) {
		if n <= 2 {
			if _, err := r.owner.Exec(ctx, `UPDATE gateway.provider_accounts SET visibility = 'everyone' WHERE id = $1::uuid`, accountID); err != nil {
				return domain.ChatResult{}, "", err
			}
			return domain.ChatResult{}, domain.ClassTransient, fmt.Errorf("planned failure")
		}
		return domain.ChatResult{
			Text:  "from " + attempt.Secret,
			Model: attempt.Model,
			Usage: domain.Usage{Arrived: true, Input: 10, Output: 5},
		}, domain.ClassOK, nil
	}

	who := domain.Principal{User: person, Source: domain.SourceChat}
	input := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Text: "hello"}}}

	_, err = disp.ChatCall(ctx, "mine", "", who, input)
	var limitErr domain.LimitReached
	if !errors.As(err, &limitErr) {
		t.Fatalf("chat under a spent limit err = %v, want domain.LimitReached", err)
	}
	if chatter.hits != 1 {
		t.Fatalf("hits = %d, want 1", chatter.hits)
	}
	if got, want := chargedRows(t), []string{"charged=false hold=false"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}

	if _, err := r.owner.Exec(ctx, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE gateway.usage_limits SET amount_micro_usd = 1000000000 WHERE kind = 'person' AND subject_id = $1::uuid`, person); err != nil {
		t.Fatal(err)
	}

	res, err := disp.ChatCall(ctx, "mine", "", who, input)
	if err != nil || res.Text != "from sk-p" {
		t.Fatalf("chat with room = %+v %v, want from sk-p", res, err)
	}
	if chatter.hits != 3 {
		t.Fatalf("hits = %d, want 3", chatter.hits)
	}
	want := []string{"charged=false hold=false", "charged=false hold=false", "charged=true hold=true"}
	if got := chargedRows(t); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}
