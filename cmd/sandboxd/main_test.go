package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/tlscheck"
	"github.com/upmo-ai/upmo/internal/testutil/pgtls"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

func repeated(prefix string, b byte) string {
	return prefix + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func TestRunRequiresWorkerWithSandboxDatabase(t *testing.T) {
	keys(t)
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_DATABASE_SANDBOX_URL", pgtls.URL(t, "upmo_sandbox"))
	err := run()
	if err == nil || !strings.Contains(err.Error(), "UPMO_WORKER_URL") || !strings.Contains(err.Error(), "UPMO_WORKER_SANDBOXD_KEY") {
		t.Fatalf("run err = %v, want worker configuration refusal", err)
	}
}

// keys sets a fresh-looking sandboxd and editor key, so each case changes
// one variable. The values are not uniform, so the production guard passes.
func keys(t *testing.T) {
	t.Helper()
	t.Setenv("UPMO_ENV", "")
	t.Setenv("UPMO_SANDBOXD_KEY", "upmo_svc_sandboxd_"+base64.RawStdEncoding.EncodeToString([]byte("sandboxd-key-for-the-main-test!!")))
	t.Setenv("UPMO_EDITOR_KEY", "upmo_edk_"+base64.RawStdEncoding.EncodeToString([]byte("editor-key-for-the-main-test!!!!")))
}

// run() reads the real environment, so its guard runs on t.Setenv values. The
// refusal lands in LoadSandboxd, before any driver or listener opens. An
// empty UPMO_ENV is production, like an unset one.
func TestRunRefusesDevelopmentKeysInProduction(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"UPMO_SANDBOXD_KEY", repeated("upmo_svc_sandboxd_", 's')},
		{"UPMO_EDITOR_KEY", repeated("upmo_edk_", 'e')},
		{"UPMO_METRICS_TOKEN", repeated("upmo_mtr_", 't')},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys(t)
			t.Setenv(tc.name, tc.value)
			err := run()
			if err == nil || !strings.Contains(err.Error(), tc.name+" uses a development or weak key") {
				t.Fatalf("run err = %v", err)
			}
			if strings.Contains(err.Error(), tc.value) {
				t.Fatalf("run err holds the key: %v", err)
			}
		})
	}
}

func TestRunRefusesBadKeys(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   map[string]string
		unset string
		want  string
	}{
		{
			name:  "service master set, editor key unset",
			env:   map[string]string{"UPMO_SERVICE_KEY": repeated("upmo_svc_", 'k')},
			unset: "UPMO_EDITOR_KEY",
			want:  "config: UPMO_SERVICE_KEY is not read; set UPMO_SANDBOXD_KEY and UPMO_EDITOR_KEY",
		},
		{
			name: "previous service master set empty",
			env:  map[string]string{"UPMO_SERVICE_KEY_PREVIOUS": ""},
			want: "config: UPMO_SERVICE_KEY is not read; set UPMO_SANDBOXD_KEY and UPMO_EDITOR_KEY",
		},
		{
			name:  "editor key unset",
			unset: "UPMO_EDITOR_KEY",
			want:  "config: UPMO_EDITOR_KEY is required",
		},
		{
			name: "sandboxd key unset",
			env:  map[string]string{"UPMO_SANDBOXD_KEY": ""},
			want: "config: UPMO_SANDBOXD_KEY is required",
		},
		{
			name: "gateway key as sandboxd key",
			env:  map[string]string{"UPMO_SANDBOXD_KEY": repeated("upmo_svc_gateway_", 'q')},
			want: "config: UPMO_SANDBOXD_KEY: svcsig: key is not a sandboxd key",
		},
		{
			name: "raw master as sandboxd key",
			env:  map[string]string{"UPMO_SANDBOXD_KEY": repeated("upmo_svc_", 'q')},
			want: "config: UPMO_SANDBOXD_KEY: svcsig: a raw service master is not accepted; give the derived sandboxd key",
		},
		{
			name: "service master as editor key",
			env:  map[string]string{"UPMO_EDITOR_KEY": repeated("upmo_svc_", 'q')},
			want: "config: UPMO_EDITOR_KEY: editorjwt: key is not upmo_edk_ followed by base64 of 32 bytes",
		},
		{
			name: "metrics without token",
			env:  map[string]string{"UPMO_METRICS_ADDR": "127.0.0.1:9091"},
			want: "config: UPMO_METRICS_TOKEN is required when UPMO_METRICS_ADDR is set",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.unset != "" {
				_ = os.Unsetenv(tc.unset) // keys(t) set it, so t.Setenv restores it after
			}
			if err := run(); err == nil || err.Error() != tc.want {
				t.Fatalf("run err = %v, want %q", err, tc.want)
			}
		})
	}
}

// Sandboxd never holds the privileged role: with UPMO_DATABASE_URL set it
// stops before any driver, listener or pool opens, and the error names it.
func TestRunRefusesTheOwnerDatabaseURL(t *testing.T) {
	keys(t)
	t.Setenv("UPMO_DATABASE_URL", "postgres://upmo:owner-secret@/upmo?host=/var/run/postgresql")
	err := run()
	if err == nil || !strings.Contains(err.Error(), "UPMO_DATABASE_URL") || strings.Contains(err.Error(), "owner-secret") {
		t.Fatalf("run err = %v, want a refusal naming UPMO_DATABASE_URL", err)
	}
}

// Invariant 2 and 3 through the real entry point: sandboxd stops on a master
// key, current or previous, even empty, and on another caller's worker key,
// before any driver, listener or pool opens.
func TestRunRefusesTheMasterKeyAndForeignWorkerKeys(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"UPMO_MASTER_KEY", repeated("", 'm'), "config: UPMO_MASTER_KEY is refused"},
		{"UPMO_MASTER_KEY", "", "config: UPMO_MASTER_KEY is refused"},
		{"UPMO_MASTER_KEY_PREVIOUS_k0", repeated("", 'm'), "config: UPMO_MASTER_KEY is refused"},
		{"UPMO_MASTER_KEY_PREVIOUS_k0", "", "config: UPMO_MASTER_KEY is refused"},
		{"UPMO_WORKER_BRAIN_KEY", repeated("upmo_svc_worker-brain_", 'b'), "config: UPMO_WORKER_BRAIN_KEY must not be set for sandboxd"},
		{"UPMO_WORKER_GATEWAY_KEY", repeated("upmo_svc_worker-gateway_", 'g'), "config: UPMO_WORKER_GATEWAY_KEY must not be set for sandboxd"},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			keys(t)
			t.Setenv(tc.name, tc.value)
			if err := run(); err == nil || err.Error() != tc.want {
				t.Fatalf("run err = %v, want %q", err, tc.want)
			}
		})
	}
}

// Sandboxd checks the worker, signed, at start when it is configured, and
// stops when it does not answer.
func TestRunNeedsAReadyWorkerWhenConfigured(t *testing.T) {
	keys(t)
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_WORKER_URL", "http://127.0.0.1:1")
	t.Setenv("UPMO_WORKER_SANDBOXD_KEY", "upmo_svc_worker-sandboxd_"+base64.RawStdEncoding.EncodeToString([]byte("worker-sandboxd-key-for-the-test")))
	if err := run(); err == nil || err.Error() != "config: worker is not ready" {
		t.Fatalf("run err = %v, want config: worker is not ready", err)
	}
}

// In production sandboxd refuses a missing TLS pair before it checks the
// worker, opens a pool or the driver, or binds a listener.
func TestRunRefusesAMissingTLSPairInProduction(t *testing.T) {
	keys(t)
	t.Setenv("UPMO_TLS_CERT_FILE", "")
	t.Setenv("UPMO_TLS_KEY_FILE", "")
	t.Setenv("UPMO_WORKER_URL", "https://127.0.0.1:1")
	t.Setenv("UPMO_WORKER_SANDBOXD_KEY", "upmo_svc_worker-sandboxd_"+base64.RawStdEncoding.EncodeToString([]byte("worker-sandboxd-key-for-the-test")))
	const want = "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE are required in production"
	if err := run(); err == nil || err.Error() != want {
		t.Fatalf("run err = %v, want %q", err, want)
	}
}

// serverPair writes a certificate for the names, signed by ca, and its key,
// the values a test passes as UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE.
func serverPair(t *testing.T, ca servicetls.CA, name string) (string, string) {
	t.Helper()
	leaf := ca.Leaf(t, name)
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

// TestRunProxyTLSRequirements: in production the egress proxy URL must be
// https and UPMO_TLS_CA_FILE must hold public certificates only. Each
// refusal stops run before the worker, a pool, the driver or a listener
// opens (the stub driver and a closed worker port would otherwise start).
func TestRunProxyTLSRequirements(t *testing.T) {
	ca := servicetls.NewCA(t)
	certFile, keyFile := serverPair(t, ca, "sandboxd")
	good, err := os.ReadFile(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(keyFile) // #nosec G304 -- the test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	write := func(content []byte) string {
		p := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(p, content, 0o600); err != nil { // #nosec G703 -- a path under t.TempDir
			t.Fatal(err)
		}
		return p
	}
	const caRefusal = "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM file of public certificates only"
	for _, tc := range []struct {
		name, proxy, caFile, want string
	}{
		{"http proxy", "http://sandboxd:3128", ca.File, "config: UPMO_EGRESS_PROXY_URL must be https://host[:port] in production"},
		{"CA unset", "", "", caRefusal},
		{"CA missing", "", filepath.Join(t.TempDir(), "none.pem"), caRefusal},
		{"CA leading junk", "https://sandboxd:3128", write(append([]byte("junk\n"), good...)), caRefusal},
		{"CA not a certificate", "", write(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("k")})), caRefusal},
		{"CA with the private key", "", write(append(append([]byte{}, good...), key...)), caRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys(t)
			t.Setenv("UPMO_SANDBOX_DRIVER", "stub")
			t.Setenv("UPMO_TLS_CERT_FILE", certFile)
			t.Setenv("UPMO_TLS_KEY_FILE", keyFile)
			t.Setenv("UPMO_EGRESS_PROXY_URL", tc.proxy)
			t.Setenv("UPMO_TLS_CA_FILE", tc.caFile)
			t.Setenv("UPMO_WORKER_URL", "https://127.0.0.1:1")
			t.Setenv("UPMO_WORKER_SANDBOXD_KEY", "upmo_svc_worker-sandboxd_"+base64.RawStdEncoding.EncodeToString([]byte("worker-sandboxd-key-for-the-test")))
			if err := run(); err == nil || err.Error() != tc.want {
				t.Fatalf("run err = %v, want %q", err, tc.want)
			}
		})
	}
}

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// startRun runs run() with the stub driver on free ports and returns the
// proxy and API addresses and the channel run returns on. The test stops it
// with SIGINT, which run's own signal context catches.
func startRun(t *testing.T) (proxy, api string, done chan error) {
	t.Helper()
	proxy, api = freeAddr(t), freeAddr(t)
	t.Setenv("UPMO_SANDBOX_DRIVER", "stub")
	t.Setenv("UPMO_PROXY_ADDR", proxy)
	t.Setenv("UPMO_LISTEN_ADDR", api)
	t.Setenv("UPMO_EDITOR_ADDR", freeAddr(t))
	done = make(chan error, 1)
	go func() { done <- run() }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		p, perr := net.Dial("tcp", proxy)
		a, aerr := net.Dial("tcp", api)
		if perr == nil && aerr == nil {
			_ = p.Close()
			_ = a.Close()
			break
		}
		if p != nil {
			_ = p.Close()
		}
		if a != nil {
			_ = a.Close()
		}
		select {
		case err := <-done:
			t.Fatalf("run returned before listening: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("run did not listen")
		}
	}
	return proxy, api, done
}

func stopRun(t *testing.T, done chan error) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not stop")
	}
}

// proxyStatus sends a CONNECT with no proxy credentials over conn and
// returns the status line, or "" when the connection closes first.
func proxyStatus(t *testing.T, conn net.Conn) string {
	t.Helper()
	if _, err := conn.Write([]byte("CONNECT github.com:443 HTTP/1.1\r\nHost: github.com:443\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return strings.TrimSpace(line)
}

// TestRunServesTheHTTPSProxy: with an https proxy URL (the production
// default) the proxy on its own port serves TLS 1.3 over HTTP/1.1 with the
// proxy certificate, refuses plain HTTP and asks a caller with no
// credentials for them.
func TestRunServesTheHTTPSProxy(t *testing.T) {
	ca := servicetls.NewCA(t)
	certFile, keyFile := serverPair(t, ca, "sandboxd")
	keys(t)
	t.Setenv("UPMO_TLS_CERT_FILE", certFile)
	t.Setenv("UPMO_TLS_KEY_FILE", keyFile)
	t.Setenv("UPMO_TLS_CA_FILE", ca.File)
	t.Setenv("UPMO_EGRESS_PROXY_URL", "")
	proxy, _, done := startRun(t)
	defer stopRun(t, done)

	roots, err := tlscheck.RootCAs(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.Dial("tcp", proxy, &tls.Config{RootCAs: roots, ServerName: "sandboxd", MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatalf("TLS to the proxy: %v", err)
	}
	state := conn.ConnectionState()
	if state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != "http/1.1" || state.CurveID != tls.X25519MLKEM768 {
		t.Errorf("proxy TLS = version %#x ALPN %q curve %v", state.Version, state.NegotiatedProtocol, state.CurveID)
	}
	if got := proxyStatus(t, conn); got != "HTTP/1.1 407 Proxy Authentication Required" {
		t.Errorf("CONNECT over TLS = %q", got)
	}
	_ = conn.Close()
	plain, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	if got := proxyStatus(t, plain); got != "" {
		t.Errorf("plain CONNECT to the TLS proxy = %q, want the connection closed", got)
	}
	_ = plain.Close()
}

// TestRunDevHTTPProxyWithAPITLS: a development http proxy stays plain HTTP
// even when the API listener has a certificate, so a sandbox told http://
// is not met by a TLS handshake.
func TestRunDevHTTPProxyWithAPITLS(t *testing.T) {
	ca := servicetls.NewCA(t)
	certFile, keyFile := serverPair(t, ca, "localhost")
	keys(t)
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_TLS_CERT_FILE", certFile)
	t.Setenv("UPMO_TLS_KEY_FILE", keyFile)
	t.Setenv("UPMO_TLS_CA_FILE", "")
	t.Setenv("UPMO_EGRESS_PROXY_URL", "http://sandboxd:3128")
	proxy, api, done := startRun(t)
	defer stopRun(t, done)

	plain, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	if got := proxyStatus(t, plain); got != "HTTP/1.1 407 Proxy Authentication Required" {
		t.Errorf("plain CONNECT to the development proxy = %q", got)
	}
	_ = plain.Close()

	roots, err := tlscheck.RootCAs(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}}
	res, err := client.Get("https://localhost:" + strings.TrimPrefix(api, "127.0.0.1:") + "/healthz")
	if err != nil {
		t.Fatalf("API over TLS: %v", err)
	}
	_ = res.Body.Close()
	client.CloseIdleConnections()
	if res.StatusCode != http.StatusOK || res.TLS == nil {
		t.Errorf("API = %d TLS %v; want 200 over TLS", res.StatusCode, res.TLS != nil)
	}
}
