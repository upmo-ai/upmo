package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

func TestClientUsesTaskSourceAndRejectsInvalidIdentity(t *testing.T) {
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":1,"output_tokens":2,"cost_micro_usd":17}}`)
	}))
	defer server.Close()
	client, err := Open(server.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	request := Request{TaskID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01", ClaimToken: uuid.NewString(), RunID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03", UserID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04", TeamID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa05", Route: "work", PinProvider: "fake", PinModel: "model", Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}}}
	if _, err := client.Complete(t.Context(), request, nil); err != nil {
		t.Fatal(err)
	}
	if received["source"] != "task" || received["source_id"] != request.TaskID || received["run_id"] != request.RunID || received["agent_id"] != request.AgentID || received["user_id"] != request.UserID || received["team_id"] != request.TeamID || received["claim_token"] != request.ClaimToken {
		t.Fatalf("task gateway identity = %#v", received)
	}
	if _, ok := received["chat_id"]; ok {
		t.Fatalf("task request unexpectedly contains chat_id: %#v", received)
	}
	if received["route"] != request.Route || received["pin"] == nil {
		t.Fatalf("route/pin missing: %#v", received)
	}
	for _, token := range []string{"", "not-a-uuid"} {
		bad := request
		bad.ClaimToken = token
		received = nil
		if _, err := client.Complete(t.Context(), bad, nil); err == nil || received != nil {
			t.Fatalf("claim token %q: err = %v, request sent = %t", token, err, received != nil)
		}
	}
	request.AgentID = "not-a-uuid"
	if _, err := client.Complete(t.Context(), request, nil); err == nil {
		t.Fatal("invalid task identity accepted")
	}
}

// The stored-choice fields are written only when set: false and empty are
// absent, never null or "". The pin is an account and a model, or a provider
// and a model; both is refused before any call.
func TestClientBodyShapes(t *testing.T) {
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	var received map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":1,"output_tokens":2,"cost_micro_usd":17}}`)
	}))
	defer server.Close()
	client, err := Open(server.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	const routeID, account = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa06", "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa07"
	base := Request{TaskID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01", ClaimToken: uuid.NewString(), RunID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03", UserID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04", Route: "work", Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}}}
	for _, tc := range []struct {
		name string
		edit func(*Request)
		want map[string]string // key -> raw JSON; "" means absent
	}{
		{"agent route", func(*Request) {}, map[string]string{"route": `"work"`, "default_route": "", "stored": "", "route_id": "", "pin": ""}},
		{"default route", func(r *Request) { r.DefaultRoute = true }, map[string]string{"default_route": "true", "stored": "", "route_id": "", "pin": ""}},
		{"saved route", func(r *Request) { r.DefaultRoute, r.Stored, r.RouteID = true, true, routeID }, map[string]string{"default_route": "true", "stored": "true", "route_id": `"` + routeID + `"`, "pin": ""}},
		{"saved model", func(r *Request) { r.DefaultRoute, r.Stored, r.PinAccount, r.PinModel = true, true, account, "m" }, map[string]string{"default_route": "true", "stored": "true", "route_id": "", "pin": `{"account_id":"` + account + `","model":"m"}`}},
		{"agent model", func(r *Request) { r.DefaultRoute, r.PinProvider, r.PinModel = true, "openai", "m" }, map[string]string{"default_route": "true", "stored": "", "route_id": "", "pin": `{"model":"m","provider":"openai"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.edit(&req)
			received = nil
			if _, err := client.Complete(t.Context(), req, nil); err != nil {
				t.Fatal(err)
			}
			for key, want := range tc.want {
				raw, ok := received[key]
				if want == "" && ok {
					t.Errorf("%s = %s, want absent", key, raw)
				}
				if want != "" && string(raw) != want {
					t.Errorf("%s = %s, want %s", key, raw, want)
				}
			}
		})
	}
	both := base
	both.PinAccount, both.PinProvider, both.PinModel = account, "openai", "m"
	received = nil
	if _, err := client.Complete(t.Context(), both, nil); err == nil || received != nil {
		t.Fatalf("both pins: err = %v, request sent = %t", err, received != nil)
	}
}

func TestCompleteReportsDeltas(t *testing.T) {
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, `{"delta":"Hel"}`)
		_, _ = fmt.Fprintln(w, `{"delta":"lo"}`)
		_, _ = fmt.Fprintln(w, `{"done":{"model":"fake","input_tokens":1,"output_tokens":2,"cost_micro_usd":17}}`)
	}))
	defer server.Close()
	client, err := Open(server.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	request := Request{TaskID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01", ClaimToken: uuid.NewString(), RunID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03", UserID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04", Route: "work", Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}}}
	var deltas []string
	done, err := client.Complete(t.Context(), request, func(delta string) { deltas = append(deltas, delta) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(deltas, "|") != "Hel|lo" || len(deltas) != 2 {
		t.Fatalf("onDelta got %q, want [Hel lo]", deltas)
	}
	if done.Text != "Hello" {
		t.Fatalf("Text = %q, want Hello", done.Text)
	}
	// A nil callback is allowed.
	if done, err := client.Complete(t.Context(), request, nil); err != nil || done.Text != "Hello" {
		t.Fatalf("nil onDelta: Text = %q, err = %v", done.Text, err)
	}
}

func TestClientWrapsTransportError(t *testing.T) {
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client, err := Open(server.URL, secret, true, "")
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	server.Close()

	request := Request{
		TaskID:     "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01",
		ClaimToken: uuid.NewString(),
		RunID:      "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02",
		AgentID:    "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03",
		UserID:     "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04",
		Route:      "work",
		Messages:   []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}},
	}
	_, err = client.Complete(t.Context(), request, nil)
	if !errors.Is(err, ErrTransport) {
		t.Fatalf("closed server err = %v, want ErrTransport", err)
	}
}

func TestTasksGatewayServiceTLS(t *testing.T) {
	ca1, ca1Cert, ca1Key := writeGatewayCA(t)
	_, ca2Cert, ca2Key := writeGatewayCA(t)
	trusted := writeGatewayCertificate(t, ca1Cert, ca1Key, "localhost")
	otherCA := writeGatewayCertificate(t, ca2Cert, ca2Key, "localhost")
	wrongName := writeGatewayCertificate(t, ca1Cert, ca1Key, "other")
	secret := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	request := Request{TaskID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01", ClaimToken: uuid.NewString(), RunID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa03", UserID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa04", Route: "work", Messages: []agentloop.Message{{Role: agentloop.RoleUser, Text: "hello"}}}
	for _, tc := range []struct {
		name    string
		caFile  string
		cert    tls.Certificate
		wantErr string
	}{
		{name: "trusted", caFile: ca1, cert: trusted},
		{name: "wrong CA", caFile: ca1, cert: otherCA, wantErr: "not trusted by UPMO_TLS_CA_FILE"},
		{name: "wrong name", caFile: ca1, cert: wrongName, wantErr: "not trusted by UPMO_TLS_CA_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handled atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handled.Add(1)
				_, _ = fmt.Fprintln(w, `{"done":{"model":"known-model","input_tokens":1,"output_tokens":2,"cost_micro_usd":17}}`)
			}))
			server.TLS = &tls.Config{Certificates: []tls.Certificate{tc.cert}}
			server.StartTLS()
			defer server.Close()
			serviceURL := "https://localhost" + strings.TrimPrefix(server.URL, "https://127.0.0.1")
			client, err := Open(serviceURL, secret, false, tc.caFile)
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.Complete(t.Context(), request, nil)
			if tc.wantErr == "" {
				if err != nil || got.Model != "known-model" || handled.Load() != 1 {
					t.Fatalf("Complete = %#v, %v, handler count %d", got, err, handled.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || handled.Load() != 0 {
				t.Fatalf("Complete err=%v handler count=%d, want %q before handler", err, handled.Load(), tc.wantErr)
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
			url, handled := servicetls.Serve(t, trusted, http.RedirectHandler(target, http.StatusTemporaryRedirect))
			client, err := Open(url, secret, false, ca1)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Complete(t.Context(), request, nil)
			if err == nil || handled.Load() != 1 || reached.Load() != 0 {
				t.Fatalf("call err = %v, handler count %d, redirect target count %d; want an error, 1 and 0", err, handled.Load(), reached.Load())
			}
		})
	}
}

func writeGatewayCA(t *testing.T) (string, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(101), Subject: pkix.Name{CommonName: "gateway-test-ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	return path, parsed, caKey
}

func writeGatewayCertificate(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, host string) tls.Certificate {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(102), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	return cert
}
