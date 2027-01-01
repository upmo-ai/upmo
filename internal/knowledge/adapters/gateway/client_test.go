package gateway

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

func TestCallEmbed(t *testing.T) {
	secret := serviceKey(t, 'k')
	var gotPath, gotUser, gotRoute string
	var gotInputs []string
	srv := httptest.NewServer(mustGateway(t, secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+svcsig.BearerPrefixV2+svcsig.AudienceGateway+".") {
			t.Fatalf("auth = %q", r.Header.Get("Authorization"))
		}
		gotPath = r.URL.Path
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		gotUser, _ = body["user_id"].(string)
		gotRoute, _ = body["route"].(string)
		if r.URL.Path != pathEmbed {
			http.NotFound(w, r)
			return
		}
		raw, _ := body["inputs"].([]any)
		for _, item := range raw {
			text, _ := item.(string)
			gotInputs = append(gotInputs, text)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "model-a",
			"vectors": [][]float64{{1, 0}, {0, 1}},
		})
	})))
	t.Cleanup(srv.Close)
	client, err := Open(srv.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	model, vectors, err := client.For("018f3b2c-7a10-7c4a-8e11-111111111111").Embed(
		context.Background(), []string{"Ada prefers tea", "Ada prefers coffee"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != pathEmbed || gotRoute != "" || gotUser == "" {
		t.Fatalf("path=%s route=%s user=%s", gotPath, gotRoute, gotUser)
	}
	if model != "model-a" || len(vectors) != 2 || len(vectors[0]) != 2 || vectors[1][1] != 1 || len(gotInputs) != 2 {
		t.Fatalf("model=%s vectors=%v inputs=%v", model, vectors, gotInputs)
	}
}

func TestCallEmbedGatewayError(t *testing.T) {
	secret := serviceKey(t, 'k')
	srv := httptest.NewServer(mustGateway(t, secret, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})))
	t.Cleanup(srv.Close)
	client, err := Open(srv.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.For("person").Embed(context.Background(), []string{"Ada prefers tea"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestTestUsesOnlyCandidateAndPerson(t *testing.T) {
	secret := serviceKey(t, 'k')
	const user = "018f3b2c-7a10-7c4a-8e11-111111111111"
	const account = "018f3b2c-7a10-7c4a-8e11-222222222222"
	srv := httptest.NewServer(mustGateway(t, secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		test, _ := body["test"].(map[string]any)
		if body["user_id"] != user || body["source"] != "system" || test["account_id"] != account || test["model"] != "candidate" || body["inputs"] != nil || body["route"] != nil || body["credential_ref"] != nil {
			t.Fatalf("test body = %#v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "candidate", "vectors": [][]float64{{1}}})
	})))
	t.Cleanup(srv.Close)
	client, err := Open(srv.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Test(context.Background(), user, account, "candidate"); err != nil {
		t.Fatal(err)
	}
}

func TestCallChat(t *testing.T) {
	const user = "018f3b2c-7a10-7c4a-8e11-111111111111"
	secret := serviceKey(t, 'k')
	var elsewhere atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(second.Close)
	reply := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}
	full := reply(`{"text":"T","model":"m","usage":{},"cost_usd":null,"cost_micro_usd":null,"context_window":8192,"estimated":false}`)
	for _, tc := range []struct {
		name         string
		user, prompt string
		reply        http.HandlerFunc
		want         string
		wantErr      bool
		wantStatus   int
		wantRequests int32
	}{
		{name: "answer", user: user, prompt: "P", reply: full, want: "T", wantRequests: 1},
		{name: "no text", user: user, prompt: "P", reply: reply(`{"model":"m"}`), wantErr: true, wantRequests: 1},
		{name: "null text", user: user, prompt: "P", reply: reply(`{"text":null}`), wantErr: true, wantRequests: 1},
		{name: "text not a string", user: user, prompt: "P", reply: reply(`{"text":1}`), wantErr: true, wantRequests: 1},
		{name: "body over 64 KiB", user: user, prompt: "P", reply: reply(`{"text":"` + strings.Repeat("a", 65536) + `"}`), wantErr: true, wantRequests: 1},
		{name: "no person", prompt: "P", reply: full, wantErr: true},
		{name: "no prompt", user: user, reply: full, wantErr: true},
		{
			name: "redirect", user: user, prompt: "P", wantErr: true, wantStatus: http.StatusTemporaryRedirect, wantRequests: 1,
			reply: http.RedirectHandler(second.URL+"/elsewhere", http.StatusTemporaryRedirect).ServeHTTP,
		},
		{
			name: "conflict", user: user, prompt: "P", wantErr: true, wantStatus: http.StatusConflict, wantRequests: 1,
			reply: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "conflict", http.StatusConflict) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			var path, body string
			srv := httptest.NewServer(mustGateway(t, secret, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				raw, _ := io.ReadAll(r.Body)
				path, body = r.URL.Path, string(raw)
				tc.reply(w, r)
			})))
			t.Cleanup(srv.Close)
			client, err := Open(srv.URL, secret, true, "")
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.Chat(t.Context(), tc.user, "S", tc.prompt)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("chat = %q, %v, want %q, error %v", got, err, tc.want, tc.wantErr)
			}
			if requests.Load() != tc.wantRequests || elsewhere.Load() != 0 {
				t.Fatalf("requests = %d, redirect target %d, want %d and 0", requests.Load(), elsewhere.Load(), tc.wantRequests)
			}
			var status HTTPError
			if errors.As(err, &status); status.Status != tc.wantStatus || errors.Is(err, app.ErrNoEmbeddingModel) {
				t.Fatalf("err = %v, want status %d", err, tc.wantStatus)
			}
			wantBody := `{"max_output_tokens":1024,"prompt":"P","route":"knowledge-distill","source":"knowledge","system":"S","user_id":"` + user + `"}`
			if tc.wantRequests == 1 && (path != "/upmo.gateway.v1.Gateway/Chat" || body != wantBody) {
				t.Fatalf("sent %s %s, want %s", path, body, wantBody)
			}
		})
	}
}

func TestOpenRejectsRelativeURL(t *testing.T) {
	if _, err := Open("gateway:8080", serviceKey(t, 'k'), true, ""); err == nil {
		t.Fatal("relative url")
	}
}

func mustGateway(t *testing.T, secret string, inner http.Handler) http.Handler {
	t.Helper()
	derived, err := svcsig.ParseAudienceKey(secret, svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	h, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceGateway, 1<<20, inner)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func serviceKey(t *testing.T, b byte) string {
	t.Helper()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = b
	}
	return svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString(raw)
}

// TestKnowledgeGatewayServiceTLS runs the client against real TLS listeners: only a certificate
// for the URL host from UPMO_TLS_CA_FILE reaches the handler.
func TestKnowledgeGatewayServiceTLS(t *testing.T) {
	secret := serviceKey(t, 'k')
	ca1, ca2 := servicetls.NewCA(t), servicetls.NewCA(t)
	for _, tc := range []struct {
		name    string
		cert    tls.Certificate
		wantErr string
	}{
		{"trusted", ca1.Leaf(t, "localhost"), ""},
		{"other CA", ca2.Leaf(t, "localhost"), "not trusted by UPMO_TLS_CA_FILE"},
		{"wrong name", ca1.Leaf(t, "other"), "not trusted by UPMO_TLS_CA_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, handled := servicetls.Serve(t, tc.cert, mustGateway(t, secret, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"model": "known-model", "vectors": [][]float64{{1, 0}}})
			})))
			client, err := Open(url, secret, false, ca1.File)
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := client.For("018f3b2c-7a10-7c4a-8e11-111111111111").Embed(t.Context(), []string{"Ada prefers tea"})
			if tc.wantErr == "" {
				if err != nil || got != "known-model" || handled.Load() != 1 {
					t.Fatalf("call = %q, %v, handler count %d", got, err, handled.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || handled.Load() != 0 {
				t.Fatalf("call err = %v, handler count %d, want %q before the handler", err, handled.Load(), tc.wantErr)
			}
		})
	}

	// A redirect is never followed: not to another origin, whose listener
	// never sees the signed request, and not on the service itself.
	for _, name := range []string{"redirect to http", "redirect same origin"} {
		t.Run(name, func(t *testing.T) {
			plain, reached := servicetls.Plain(t)
			target := "/moved"
			if name == "redirect to http" {
				target = plain + "/elsewhere"
			}
			url, handled := servicetls.Serve(t, ca1.Leaf(t, "localhost"), http.RedirectHandler(target, http.StatusTemporaryRedirect))
			client, err := Open(url, secret, false, ca1.File)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = client.For("018f3b2c-7a10-7c4a-8e11-111111111111").Embed(t.Context(), []string{"Ada prefers tea"})
			if err == nil || handled.Load() != 1 || reached.Load() != 0 {
				t.Fatalf("call err = %v, handler count %d, redirect target count %d; want an error, 1 and 0", err, handled.Load(), reached.Load())
			}
		})
	}
}

func TestGatewayStatusWithShortBody(t *testing.T) {
	for _, code := range []int{403, 409} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, "short")
		}))
		t.Cleanup(srv.Close)
		client, err := Open(srv.URL, serviceKey(t, 'k'), true, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Chat(t.Context(), "person", "S", "P")
		var status HTTPError
		if !errors.As(err, &status) || status.Status != code {
			t.Errorf("chat = %v, want HTTPError %d", err, code)
		}
		if code == 409 {
			_, _, err = client.For("person").Embed(t.Context(), []string{"tea"})
			if !errors.Is(err, app.ErrNoEmbeddingModel) {
				t.Errorf("embed = %v, want ErrNoEmbeddingModel", err)
			}
		}
	}
}
