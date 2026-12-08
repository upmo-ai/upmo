package httpserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/buildinfo"
	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

func TestClientIP(t *testing.T) {
	proxy := mustCIDR(t, "203.0.113.8/32")
	got := ClientIP("203.0.113.8:443", "198.51.100.4, 203.0.113.8", []*net.IPNet{proxy})
	if got != "198.51.100.4" {
		t.Fatalf("forwarded = %s", got)
	}
	got = ClientIP("198.51.100.9:443", "203.0.113.8", []*net.IPNet{proxy})
	if got != "198.51.100.9" {
		t.Fatalf("untrusted connection used the header: %s", got)
	}
}

func mustCIDR(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return network
}

func TestHealthHandlers(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, nil)

	for _, path := range []string{"/healthz", "/readyz"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if body := rec.Body.String(); body != "ok" {
				t.Fatalf("body = %q, want ok", body)
			}
		})
	}
}

func TestHealthRejectsPost(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestRunShutsDownOnCancel(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, nil)
	srv := New("127.0.0.1:0", mux)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, srv, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil))) }()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestReadyReportsTheCheck(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, func(context.Context) error { return context.DeadlineExceeded })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestCrossOriginDeleteIsRejected(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/session", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := New("127.0.0.1:0", mux)
	req := httptest.NewRequest(http.MethodDelete, "/api/session", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestWriteJSONAndNoContentAndFail(t *testing.T) {
	t.Run("writeJSON", func(t *testing.T) {
		rec := httptest.NewRecorder()
		WriteJSON(rec, http.StatusOK, map[string]string{"status": "ok"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("content-type = %q", rec.Header().Get("Content-Type"))
		}
		if rec.Body.String() != `{"status":"ok"}`+"\n" {
			t.Fatalf("body = %s", rec.Body.String())
		}
	})

	t.Run("noContent", func(t *testing.T) {
		rec := httptest.NewRecorder()
		NoContent(rec)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
	})

	t.Run("fail", func(t *testing.T) {
		rec := httptest.NewRecorder()
		Fail(rec, nil, "bad request", http.StatusBadRequest)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if rec.Body.String() != "bad request\n" {
			t.Fatalf("body = %q", rec.Body.String())
		}
	})
}

func TestReadyIncludesBuildHeadersAndJSON(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, nil)
	info := buildinfo.Info()

	plain := httptest.NewRecorder()
	mux.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if plain.Code != http.StatusOK || plain.Body.String() != "ok" {
		t.Fatalf("plain readyz = %d %q", plain.Code, plain.Body.String())
	}
	if got := plain.Header().Get("X-Upmo-Version"); got != info.Version {
		t.Fatalf("X-Upmo-Version = %q, want %q", got, info.Version)
	}
	if got := plain.Header().Get("X-Upmo-Commit"); got != info.Commit {
		t.Fatalf("X-Upmo-Commit = %q, want %q", got, info.Commit)
	}
	if got := plain.Header().Get("Vary"); got != "Accept" {
		t.Fatalf("Vary = %q, want %q", got, "Accept")
	}

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	req.Header.Set("Accept", "application/json")
	jsonRec := httptest.NewRecorder()
	mux.ServeHTTP(jsonRec, req)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("json readyz = %d", jsonRec.Code)
	}
	if got := jsonRec.Header().Get("Vary"); got != "Accept" {
		t.Fatalf("json Vary = %q, want %q", got, "Accept")
	}
	if ct := jsonRec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}
	var got readyResponse
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "ok" || got.Version != info.Version || got.Commit != info.Commit || got.BuildTime != info.BuildTime {
		t.Fatalf("json readyz = %+v, want info %+v", got, info)
	}
}

func TestVersionHandlers(t *testing.T) {
	info := buildinfo.Info()

	t.Run("with schemas", func(t *testing.T) {
		mux := http.NewServeMux()
		Version(mux, func(context.Context) (map[string]int64, error) {
			return map[string]int64{"audit": 2, "identity": 3}, nil
		})
		for _, path := range []string{"/version", "/api/version"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", path, rec.Code)
			}
			var got buildinfo.Response
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("%s decode: %v", path, err)
			}
			if got.Version != info.Version || got.Commit != info.Commit || got.BuildTime != info.BuildTime {
				t.Fatalf("%s info = %+v, want %+v", path, got, info)
			}
			if got.SchemaVersions["audit"] != 2 || got.SchemaVersions["identity"] != 3 {
				t.Fatalf("%s schema_versions = %v", path, got.SchemaVersions)
			}
		}
	})

	t.Run("nil schemas returns empty object", func(t *testing.T) {
		mux := http.NewServeMux()
		Version(mux, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/version", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"schema_versions":{}`) {
			t.Fatalf("body = %s, want empty schema_versions object", rec.Body.String())
		}
	})

	t.Run("error returns 503", func(t *testing.T) {
		mux := http.NewServeMux()
		Version(mux, func(context.Context) (map[string]int64, error) {
			return nil, errors.New("db down")
		})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/version", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("rejects post", func(t *testing.T) {
		mux := http.NewServeMux()
		Version(mux, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/version", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunLogsBuildInfo(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, nil)
	srv := New("127.0.0.1:0", mux)
	buf := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, srv, time.Second, log) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), "http server listening") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v", err)
	}
	logged := buf.String()
	if !strings.Contains(logged, "version=") || !strings.Contains(logged, "commit=") {
		t.Fatalf("listening log missing version/commit: %s", logged)
	}
}

// writeLeaf writes a localhost certificate signed by ca and its key to PEM
// files, the values a test passes as UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE.
func writeLeaf(t *testing.T, ca servicetls.CA) (string, string) {
	t.Helper()
	leaf := ca.Leaf(t, "localhost")
	keyDER, err := x509.MarshalPKCS8PrivateKey(leaf.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestConfigureTLSRefusesBadPairs(t *testing.T) {
	ca := servicetls.NewCA(t)
	certFile, keyFile := writeLeaf(t, ca)
	_, otherKey := writeLeaf(t, ca)
	const half = "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE must be set together"
	for name, c := range map[string]struct {
		cert, key string
		required  bool
		want      string
	}{
		"unset in production": {"", " ", true, "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE are required in production"},
		"cert only":           {certFile, "", false, half},
		"key only":            {"", keyFile, true, half},
		"missing cert":        {filepath.Join(t.TempDir(), "none.crt"), keyFile, false, "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE: open "},
		"mismatched key":      {certFile, otherKey, true, "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE: tls: private key does not match public key"},
	} {
		srv := New("127.0.0.1:0", http.NewServeMux())
		err := ConfigureTLS(srv, c.cert, c.key, c.required)
		if err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
		if srv.TLSConfig != nil {
			t.Errorf("%s: TLSConfig set on a refused pair", name)
		}
	}
}

// runOnFreePort starts Run for srv on a free loopback port and returns the
// address and the channel Run returns on.
func runOnFreePort(ctx context.Context, t *testing.T, srv *http.Server) (string, chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Addr = ln.Addr().String()
	_ = ln.Close()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, srv, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if conn, err := net.Dial("tcp", srv.Addr); err == nil {
			_ = conn.Close()
			return srv.Addr, done
		}
	}
	t.Fatal("Run did not listen")
	return "", nil
}

func TestRunServesTLS(t *testing.T) {
	ca := servicetls.NewCA(t)
	certFile, keyFile := writeLeaf(t, ca)
	mux := http.NewServeMux()
	Health(mux, nil)
	srv := New("", mux)
	if err := ConfigureTLS(srv, " "+certFile, keyFile+"\t", true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addr, done := runOnFreePort(ctx, t, srv)
	port := strings.TrimPrefix(addr, "127.0.0.1:")

	roots, err := tlscheck.RootCAs(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		transport *http.Transport
		proto     int
		alpn      string
	}{
		// ALPN offers h2 and http/1.1; each client gets the one it asks for over TLS 1.3.
		{"h2", &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"}}, ForceAttemptHTTP2: true}, 2, "h2"},
		{"http/1.1", &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}, 1, "http/1.1"},
	} {
		name := c.name
		res, err := (&http.Client{Transport: c.transport}).Get("https://localhost:" + port + "/healthz")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		c.transport.CloseIdleConnections()
		if res.StatusCode != http.StatusOK || string(body) != "ok" || res.TLS == nil {
			t.Fatalf("%s: https = %d %q %+v", name, res.StatusCode, body, res.TLS)
		}
		if res.ProtoMajor != c.proto {
			t.Errorf("%s: proto = %s, want HTTP/%d", name, res.Proto, c.proto)
		}
		if res.TLS.NegotiatedProtocol != c.alpn {
			t.Errorf("%s: ALPN = %q, want %q", name, res.TLS.NegotiatedProtocol, c.alpn)
		}
		if res.TLS.Version != tls.VersionTLS13 {
			t.Errorf("%s: TLS version = %#x, want TLS 1.3 (%#x)", name, res.TLS.Version, tls.VersionTLS13)
		}
		if res.TLS.CurveID != tls.X25519MLKEM768 {
			t.Errorf("%s: CurveID = %v, want X25519MLKEM768 (%v)", name, res.TLS.CurveID, tls.X25519MLKEM768)
		}
	}

	old := &tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12} // #nosec G402 -- the client a TLS 1.3 minimum must refuse
	if conn, err := tls.Dial("tcp", addr, old); err == nil {
		_ = conn.Close()
		t.Fatal("TLS 1.2 handshake succeeded")
	}
	classical := &tls.Config{
		RootCAs:          roots,
		ServerName:       "localhost",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	if conn, err := tls.Dial("tcp", addr, classical); err == nil {
		_ = conn.Close()
		t.Fatal("classical-only X25519 TLS 1.3 handshake succeeded")
	}
	plain, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = plain.Body.Close()
	if plain.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain HTTP = %d, want 400", plain.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestConfigureTLSOptionalKeepsPlainHTTP(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux, nil)
	srv := New("", mux)
	if err := ConfigureTLS(srv, "", "", false); err != nil || srv.TLSConfig != nil {
		t.Fatalf("ConfigureTLS = %v, TLSConfig = %v", err, srv.TLSConfig)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addr, done := runOnFreePort(ctx, t, srv)
	res, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("plain HTTP = %d %q", res.StatusCode, body)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// TestConfigureProxyTLS pins the proxy TLS config (TLS 1.3, X25519MLKEM768
// then X25519 then P-256, HTTP/1.1 only), refuses the pairs ConfigureTLS
// refuses, and serves through Run: a client asking for h2 gets HTTP/1.1, each
// group is accepted, TLS 1.2 is refused and a CONNECT handler can hijack.
func TestConfigureProxyTLS(t *testing.T) {
	ca := servicetls.NewCA(t)
	certFile, keyFile := writeLeaf(t, ca)

	off := New("", http.NewServeMux())
	if err := ConfigureProxyTLS(off, "", "", false); err != nil || off.TLSConfig != nil || off.TLSNextProto != nil {
		t.Fatalf("unset optional pair: err %v, TLSConfig %v, TLSNextProto %v; want plain HTTP", err, off.TLSConfig, off.TLSNextProto)
	}
	for name, c := range map[string]struct {
		cert, key string
		required  bool
	}{
		"unset in production": {"", "", true},
		"cert only":           {certFile, "", false},
		"missing cert":        {filepath.Join(t.TempDir(), "none.crt"), keyFile, true},
	} {
		srv := New("", http.NewServeMux())
		if err := ConfigureProxyTLS(srv, c.cert, c.key, c.required); err == nil || srv.TLSConfig != nil || srv.TLSNextProto != nil {
			t.Errorf("%s: err %v, TLSConfig %v, TLSNextProto %v; want a refusal and no TLS", name, err, srv.TLSConfig, srv.TLSNextProto)
		}
	}

	hijacked := make(chan bool, 1)
	srv := New("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			_, _ = w.Write([]byte(strconv.Itoa(r.ProtoMajor)))
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		hijacked <- err == nil
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n\r\ntunnel")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	if err := ConfigureProxyTLS(srv, certFile, keyFile, true); err != nil {
		t.Fatal(err)
	}
	cfg := srv.TLSConfig
	if cfg.MinVersion != tls.VersionTLS13 || !slices.Equal(cfg.CurvePreferences, []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}) ||
		!slices.Equal(cfg.NextProtos, []string{"http/1.1"}) || len(cfg.Certificates) != 1 || srv.TLSNextProto == nil || len(srv.TLSNextProto) != 0 {
		t.Fatalf("proxy TLS config = min %#x curves %v protos %v certs %d next %v", cfg.MinVersion, cfg.CurvePreferences, cfg.NextProtos, len(cfg.Certificates), srv.TLSNextProto)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addr, done := runOnFreePort(ctx, t, srv)
	roots, err := tlscheck.RootCAs(ca.File)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name   string
		curves []tls.CurveID
		want   tls.CurveID
	}{
		{"default", nil, tls.X25519MLKEM768},
		{"X25519 only", []tls.CurveID{tls.X25519}, tls.X25519},
		{"P-256 only", []tls.CurveID{tls.CurveP256}, tls.CurveP256},
	} {
		conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS13, CurvePreferences: c.curves, NextProtos: []string{"h2", "http/1.1"}})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		state := conn.ConnectionState()
		if state.Version != tls.VersionTLS13 || state.CurveID != c.want || state.NegotiatedProtocol != "http/1.1" {
			t.Errorf("%s: version %#x curve %v ALPN %q; want TLS 1.3, %v, http/1.1", c.name, state.Version, state.CurveID, state.NegotiatedProtocol, c.want)
		}
		_, _ = conn.Write([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n"))
		got, _ := io.ReadAll(conn)
		_ = conn.Close()
		if string(got) != "HTTP/1.1 200 OK\r\n\r\ntunnel" || !<-hijacked {
			t.Errorf("%s: CONNECT over TLS = %q; want the hijacked tunnel reply", c.name, got)
		}
	}

	h2 := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}, ForceAttemptHTTP2: true}
	res, err := (&http.Client{Transport: h2}).Get("https://localhost:" + strings.TrimPrefix(addr, "127.0.0.1:") + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	h2.CloseIdleConnections()
	if res.ProtoMajor != 1 || string(body) != "1" {
		t.Errorf("h2 client got %s, handler saw major %q; want HTTP/1.1", res.Proto, body)
	}

	old := &tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12} // #nosec G402 -- the client a TLS 1.3 minimum must refuse
	if conn, err := tls.Dial("tcp", addr, old); err == nil {
		_ = conn.Close()
		t.Fatal("TLS 1.2 handshake succeeded")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}
