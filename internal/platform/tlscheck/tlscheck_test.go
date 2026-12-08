package tlscheck

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// systemCA is the CA the test process treats as a system root, so a service
// certificate the system roots verify is still refused when UPMO_TLS_CA_FILE
// names another CA. TestMain points SSL_CERT_FILE at it before any test runs,
// because crypto/x509 reads the system roots once per process.
var systemCA = func() serviceCA {
	ca, err := newServiceCA("localhost")
	if err != nil {
		panic(err)
	}
	return ca
}()

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tlscheck-roots")
	if err != nil {
		panic(err)
	}
	path := filepath.Join(dir, "system-roots.pem")
	if err := os.WriteFile(path, systemCA.pem, 0o600); err != nil {
		panic(err)
	}
	if err := os.Setenv("SSL_CERT_FILE", path); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestExemptHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"LOCALHOST", true},
		{"localhost.", true},
		{"127.0.0.1", true},
		{"127.0.0.1.", true},
		{"::1", true},
		{"[::1]", true},
		{"postgres", true},
		{"gateway", true},
		{"sandboxd", true},
		{"markitdown", true},
		{"mailpit", true},
		{"vault", true},
		{"db-1", true},
		{"db.example.com", false},
		{"postgres.default.svc", false},
		{"localhost.example.com", false},
		{"127.0.0.2", false},
		{"::1.2", false},
		{"localhost..", false},
		{"2001:db8::1", false},
		{"fe80::1", false},
		{"::ffff:808:808", false},
		{"[2001:db8::1]", false},
		{"post_gres", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := ExemptHost(tc.host); got != tc.want {
			t.Errorf("ExemptHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// Only development on an exempt host may skip TLS. Production never allows
// plaintext, whatever the host.
func TestPlaintextAllowed(t *testing.T) {
	cases := []struct {
		development bool
		host        string
		want        bool
	}{
		{true, "vault", true},
		{true, "localhost", true},
		{true, "127.0.0.1", true},
		{true, "vault.example", false},
		{false, "vault", false},
		{false, "localhost", false},
		{false, "127.0.0.1", false},
		{false, "vault.example", false},
	}
	for _, tc := range cases {
		if got := PlaintextAllowed(tc.development, tc.host); got != tc.want {
			t.Errorf("PlaintextAllowed(development %v, %q) = %v, want %v", tc.development, tc.host, got, tc.want)
		}
	}
}

// TestRootCAs builds a pool that verifies a certificate the CA file signed,
// and answers an empty path, a missing path and a file with no certificate
// with the one error that names the variable.
func TestRootCAs(t *testing.T) {
	caFile, leaf := writeCAWithLeaf(t)
	pool, err := RootCAs(caFile)
	if err != nil {
		t.Fatalf("RootCAs(%q): %v", caFile, err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("the pool does not verify a certificate the CA file signed: %v", err)
	}

	plain := filepath.Join(t.TempDir(), "not-a-certificate.pem")
	if err := os.WriteFile(plain, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file"
	for name, path := range map[string]string{
		"empty path":   "",
		"missing path": filepath.Join(t.TempDir(), "missing.pem"),
		"non-PEM file": plain,
	} {
		pool, err := RootCAs(path)
		if err == nil || err.Error() != want || pool != nil {
			t.Errorf("%s: RootCAs = pool %v, err %v; want no pool and err %q", name, pool, err, want)
		}
	}
}

// TestPublicCABytes returns a file of PEM certificates byte for byte and
// refuses everything else with the one error: an empty or missing file, text
// before, between or after the certificates, a non-certificate block, a
// private key beside a certificate, a block with headers and a block that is
// not a certificate, including certificate bytes under another label.
func TestPublicCABytes(t *testing.T) {
	caFile, _ := writeCAWithLeaf(t)
	cert, err := os.ReadFile(caFile) // #nosec G304 -- the test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(writeTestCA(t))
	if err != nil {
		t.Fatal(err)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("secret key bytes")})
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	write := func(content []byte) string {
		path := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(path, content, 0o600); err != nil { // #nosec G703 -- a path under t.TempDir
			t.Fatal(err)
		}
		return path
	}

	for name, content := range map[string][]byte{
		"one certificate":               cert,
		"two certificates":              join(cert, second),
		"whitespace around and between": join([]byte("\n \t\n"), cert, []byte("\n\n"), second, []byte("\n  \n")),
		"crlf":                          bytes.ReplaceAll(cert, []byte("\n"), []byte("\r\n")),
	} {
		got, err := PublicCABytes(write(content))
		if err != nil || string(got) != string(content) {
			t.Errorf("%s: PublicCABytes = %q, %v; want the file bytes and no error", name, got, err)
		}
	}

	want := "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM file of public certificates only"
	withHeader := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: map[string]string{"Proc-Type": "4,ENCRYPTED"}, Bytes: []byte("x")})
	notACert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not der")})
	block, _ := pem.Decode(cert)
	relabeled := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: block.Bytes})
	for name, path := range map[string]string{
		"empty path":           "",
		"missing file":         filepath.Join(t.TempDir(), "missing.pem"),
		"empty file":           write(nil),
		"whitespace only":      write([]byte(" \n\t\n")),
		"leading junk":         write(join([]byte("junk\n"), cert)),
		"interleaved junk":     write(join(cert, []byte("junk\n"), second)),
		"trailing junk":        write(join(cert, []byte("junk\n"))),
		"non-certificate PEM":  write(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("k")})),
		"private key only":     write(key),
		"certificate then key": write(join(cert, key)),
		"key then certificate": write(join(key, cert)),
		"block with headers":   write(withHeader),
		"certificate as a key": write(relabeled),
		"unparsable DER":       write(notACert),
		"truncated block":      write(cert[:len(cert)-10]),
		"unclosed key prefix":  write(join([]byte("-----BEGIN PRIVATE KEY-----\nsecret\n"), cert)),
		"unclosed note prefix": write(join([]byte("-----BEGIN note\nsecret\n"), cert)),
		"unclosed cert prefix": write(join([]byte("-----BEGIN CERTIFICATE-----\nbad\n"), cert)),
		"trailing text on end": write(bytes.Replace(cert, []byte("-----END CERTIFICATE-----"), []byte("-----END CERTIFICATE-----extra"), 1)),
		"indented begin":       write(join([]byte(" "), cert)),
		"indented second cert": write(join(cert, []byte("  "), second)),
		"bare cr at eof":       write(append(bytes.TrimSuffix(cert, []byte("\n")), '\r')),
	} {
		got, err := PublicCABytes(path)
		if err == nil || err.Error() != want || got != nil {
			t.Errorf("%s: PublicCABytes = %q, %v; want nil and %q", name, got, err, want)
		}
	}
}

func TestServiceTransportCAFile(t *testing.T) {
	const want = "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file"
	plain := filepath.Join(t.TempDir(), "plain.pem")
	if err := os.WriteFile(plain, []byte("no certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"unset": "", "missing": filepath.Join(t.TempDir(), "missing.pem"), "whitespace": " \t", "no PEM": plain} {
		if _, err := ServiceTransport("https://gateway", "UPMO_GATEWAY_URL", false, path); err == nil || err.Error() != want {
			t.Errorf("%s CA path error = %v, want %q", name, err, want)
		}
	}
	dev, err := ServiceTransport("https://gateway", "UPMO_GATEWAY_URL", true, "")
	if err != nil || dev.(serviceRoundTripper).base.TLSClientConfig.RootCAs != nil {
		t.Fatalf("development without CA = %v, %v; want nil roots", dev, err)
	}
	caFile, leaf := writeCAWithLeaf(t)
	withCA, err := ServiceTransport("https://gateway", "UPMO_GATEWAY_URL", true, caFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := withCA.(serviceRoundTripper).base.TLSClientConfig.RootCAs
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("configured pool does not trust the CA file: %v", err)
	}
	if _, err := ServiceTransport("https://gateway", "UPMO_GATEWAY_URL", true, filepath.Join(t.TempDir(), "missing.pem")); err == nil || err.Error() != want {
		t.Fatalf("development missing CA error = %v, want %q", err, want)
	}
	// A named CA file must load even where development allows plaintext.
	if _, err := ServiceTransport("http://gateway:8082", "UPMO_GATEWAY_URL", true, filepath.Join(t.TempDir(), "missing.pem")); err == nil || err.Error() != want {
		t.Fatalf("development http missing CA error = %v, want %q", err, want)
	}
	if _, err := ServiceTransport("http://gateway:8082", "UPMO_GATEWAY_URL", true, " \t"); err != nil {
		t.Fatalf("development http with a blank CA path = %v, want it to open", err)
	}
}

// A redirect to another scheme or host never leaves the transport, so the
// signed request and its body never reach the redirect target.
func TestServiceTransportRefusesOtherOrigin(t *testing.T) {
	var reached atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer plain.Close()
	caFile, cert := writeServiceCA(t, "localhost")
	var handled atomic.Int32
	var target atomic.Value
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handled.Add(1)
		http.Redirect(w, r, target.Load().(string), http.StatusTemporaryRedirect)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	defer server.Close()
	port := strings.TrimPrefix(server.URL, "https://127.0.0.1")
	serviceURL := "https://localhost" + port
	transport, err := ServiceTransport(serviceURL, "UPMO_GATEWAY_URL", false, caFile)
	if err != nil {
		t.Fatal(err)
	}
	// The default CheckRedirect follows redirects, so only the transport stops them.
	client := &http.Client{Transport: transport}
	for name, origin := range map[string]string{"other host over http": plain.URL, "http on the service host": "http://localhost" + port} {
		t.Run(name, func(t *testing.T) {
			handled.Store(0)
			reached.Store(0)
			target.Store(origin + "/elsewhere")
			res, err := client.Post(serviceURL, "application/json", strings.NewReader(`{"prompt":"signed body"}`))
			if err == nil {
				_ = res.Body.Close()
			}
			want := "service: request to " + origin + " refused, the service is " + serviceURL
			if err == nil || !strings.Contains(err.Error(), want) || handled.Load() != 1 || reached.Load() != 0 {
				t.Fatalf("err = %v, handler count %d, redirect target count %d; want %q, 1 and 0", err, handled.Load(), reached.Load(), want)
			}
		})
	}
}

// A certificate the system roots trust is still refused when it does not
// chain to UPMO_TLS_CA_FILE, and the handler never runs.
func TestServiceTransportRejectsOtherSystemRoot(t *testing.T) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := systemCA.leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "localhost"}); err != nil {
		t.Fatalf("precondition: the system roots do not trust the server certificate: %v", err)
	}
	caFile, _ := writeServiceCA(t, "localhost")
	var handled atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handled.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{systemCA.cert}}
	server.StartTLS()
	defer server.Close()
	serviceURL := "https://localhost" + strings.TrimPrefix(server.URL, "https://127.0.0.1")
	transport, err := ServiceTransport(serviceURL, "UPMO_GATEWAY_URL", false, caFile)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: transport}
	_, err = client.Get(serviceURL)
	if err == nil || !strings.Contains(err.Error(), "not trusted by UPMO_TLS_CA_FILE") || handled.Load() != 0 {
		t.Fatalf("request err=%v handler count=%d; want CA refusal before handler", err, handled.Load())
	}
}

func TestServiceTransportNoProxy(t *testing.T) {
	rt, err := ServiceTransport("https://gateway", "UPMO_GATEWAY_URL", false, writeTestCA(t))
	if err != nil {
		t.Fatal(err)
	}
	base := rt.(serviceRoundTripper).base
	if base.Proxy != nil {
		t.Fatal("Proxy is set, want nil")
	}
	if base.TLSClientConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %d, want TLS 1.3", base.TLSClientConfig.MinVersion)
	}
	if !slices.Equal(base.TLSClientConfig.CurvePreferences, []tls.CurveID{tls.X25519MLKEM768}) {
		t.Fatalf("CurvePreferences = %v, want [X25519MLKEM768]", base.TLSClientConfig.CurvePreferences)
	}
}

// The service transport never inherits the process-wide http.DefaultTransport:
// a TLS dialer a host installs there is never used, so the CA pool still
// decides, and a DefaultTransport that is not an *http.Transport is no panic.
func TestServiceTransportIgnoresDefaultTransport(t *testing.T) {
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })
	var hooked atomic.Int32
	global := saved.(*http.Transport).Clone()
	global.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		hooked.Add(1)
		return (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(ctx, network, addr) // #nosec G402 -- the host's hook the service transport must ignore
	}
	http.DefaultTransport = global

	caFile, cert := writeServiceCA(t, "localhost")
	_, otherCert := writeServiceCA(t, "localhost")
	for _, tc := range []struct {
		name    string
		cert    tls.Certificate
		wantErr string
	}{
		{"trusted", cert, ""},
		{"wrong CA", otherCert, "not trusted by UPMO_TLS_CA_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooked.Store(0)
			var handled atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handled.Add(1)
				_, _ = w.Write([]byte("ok"))
			}))
			server.TLS = &tls.Config{Certificates: []tls.Certificate{tc.cert}}
			server.StartTLS()
			defer server.Close()
			serviceURL := "https://localhost" + strings.TrimPrefix(server.URL, "https://127.0.0.1")
			transport, err := ServiceTransport(serviceURL, "UPMO_GATEWAY_URL", false, caFile)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: transport}
			res, err := client.Get(serviceURL)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("trusted call: %v", err)
				}
				body, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if string(body) != "ok" || handled.Load() != 1 || hooked.Load() != 0 {
					t.Fatalf("trusted call = %q, handler count %d, global TLS dialer calls %d; want ok, 1 and 0", body, handled.Load(), hooked.Load())
				}
				return
			}
			if err == nil {
				_ = res.Body.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || handled.Load() != 0 || hooked.Load() != 0 {
				t.Fatalf("call err = %v, handler count %d, global TLS dialer calls %d; want %q, 0 and 0", err, handled.Load(), hooked.Load(), tc.wantErr)
			}
		})
	}

	http.DefaultTransport = roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("wrapped") })
	if _, err := ServiceTransport("https://gateway", "UPMO_GATEWAY_URL", false, caFile); err != nil {
		t.Fatalf("wrapped DefaultTransport: %v", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestPostgresURLTableRefusesThePlantedRequireRow is the rule table for the
// Postgres URL check. The planted bug for this ticket accepts sslmode=require
// on a dotted host: if require is ever accepted, that row fails here.
func TestPostgresURLTableRefusesThePlantedRequireRow(t *testing.T) {
	clearPostgresEnv(t)
	caFile := writeTestCA(t)
	serviceDisable := writeTestServiceFile(t, "disable")
	serviceVerifyFull := writeTestServiceFile(t, "verify-full")
	cases := []struct {
		name    string
		envName string
		url     string
		env     map[string]string
		wantErr string // empty means the URL loads
	}{
		{"verify-full on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=verify-full", nil, ""},
		{"verify-full with a private CA", "UPMO_DATABASE_URL", "postgres://upmo@db.example.com/upmo?sslmode=verify-full&sslrootcert=" + caFile, nil, ""},
		{"verify-full on a non-loopback IPv6 host", "UPMO_DATABASE_URL", "postgres://[2001:db8::1]/upmo?sslmode=verify-full", nil, ""},
		{"disable on a non-loopback IPv6 host", "UPMO_DATABASE_URL", "postgres://[2001:db8::1]/upmo?sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"missing sslmode on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo", nil, "config: UPMO_DATABASE_URL"},
		{"disable on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"allow on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=allow", nil, "config: UPMO_DATABASE_URL"},
		{"prefer on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=prefer", nil, "config: UPMO_DATABASE_URL"},
		{"planted bug: require on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example/upmo?sslmode=require", nil, "config: UPMO_DATABASE_URL"},
		{"verify-ca on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=verify-ca", nil, "config: UPMO_DATABASE_URL"},
		{"app URL names its own variable", "UPMO_DATABASE_APP_URL", "postgres://db.example.com/upmo?sslmode=require", nil, "config: UPMO_DATABASE_APP_URL"},
		{"disable on a single label", "UPMO_DATABASE_URL", "postgres://postgres:5432/upmo?sslmode=disable", nil, ""},
		{"disable on loopback", "UPMO_DATABASE_URL", "postgres://upmo@127.0.0.1:5432/upmo?sslmode=disable", nil, ""},
		{"no sslmode on localhost", "UPMO_DATABASE_URL", "postgres://upmo@localhost./upmo", nil, ""},
		{"missing sslmode on a keyword string", "UPMO_DATABASE_URL", "host=db.example.com user=upmo", nil, "config: UPMO_DATABASE_URL"},
		{"neither a URL nor a keyword string", "UPMO_DATABASE_URL", "db.example.com", nil, "config: UPMO_DATABASE_URL"},

		{"the host query parameter cannot smuggle a dotted host past loopback", "UPMO_DATABASE_URL", "postgres://127.0.0.1/upmo?sslmode=disable&host=db.example.com", nil, "config: UPMO_DATABASE_URL"},
		{"the host query parameter may stay on one label", "UPMO_DATABASE_URL", "postgres://127.0.0.1/upmo?sslmode=disable&host=postgres", nil, ""},
		{"a comma authority list is every host", "UPMO_DATABASE_URL", "postgres://127.0.0.1,db.example.com/upmo?sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"a comma authority list of exempt hosts loads", "UPMO_DATABASE_URL", "postgres://127.0.0.1,postgres/upmo?sslmode=disable", nil, ""},
		{"a local socket host is allowed in development", "UPMO_DATABASE_URL", "postgres:///upmo?host=/var/run/postgresql&sslmode=disable", nil, ""},
		{"a repeated sslmode must all be verify-full", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=verify-full&sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"a repeated keyword sslmode must all be verify-full", "UPMO_DATABASE_URL", "host=db.example.com sslmode=verify-full sslmode=disable", nil, "config: UPMO_DATABASE_URL"},

		{"verify-full on a dotted host in a keyword DSN", "UPMO_DATABASE_URL", "host=db.example.com sslmode=verify-full", nil, ""},
		{"disable on loopback in a keyword DSN", "UPMO_DATABASE_URL", "host=127.0.0.1 sslmode=disable", nil, ""},
		{"disable on a dotted host in a keyword DSN", "UPMO_DATABASE_URL", "host=db.example.com sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"a quoted keyword host", "UPMO_DATABASE_URL", "host='db.example.com' sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"a comma list in a keyword DSN", "UPMO_DATABASE_URL", "host=127.0.0.1,db.example.com sslmode=disable", nil, "config: UPMO_DATABASE_URL"},
		{"whitespace after = is not an empty host", "UPMO_DATABASE_URL", "host= db.example.com dbname=upmo", nil, "config: UPMO_DATABASE_URL"},
		{"whitespace after = before a quoted host", "UPMO_DATABASE_URL", "host= 'db.example.com' user=upmo", nil, "config: UPMO_DATABASE_URL"},

		{"PGHOST names the host when the string does not", "UPMO_DATABASE_URL", "postgres:///upmo", map[string]string{"PGHOST": "db.example.com"}, "config: UPMO_DATABASE_URL"},
		{"PGHOST on loopback", "UPMO_DATABASE_URL", "postgres:///upmo", map[string]string{"PGHOST": "127.0.0.1"}, ""},
		{"PGHOST is a comma list", "UPMO_DATABASE_URL", "postgres:///upmo", map[string]string{"PGHOST": "127.0.0.1,db.example.com"}, "config: UPMO_DATABASE_URL"},
		{"PGSSLMODE verify-full satisfies a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo", map[string]string{"PGSSLMODE": "verify-full"}, ""},
		{"PGSSLMODE disable on a dotted host", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo", map[string]string{"PGSSLMODE": "disable"}, "config: UPMO_DATABASE_URL"},
		{"the sslmode in the string wins over PGSSLMODE", "UPMO_DATABASE_URL", "postgres://db.example.com/upmo?sslmode=verify-full", map[string]string{"PGSSLMODE": "disable"}, ""},
		{"the host in the string wins over PGHOST", "UPMO_DATABASE_URL", "postgres://127.0.0.1/upmo?sslmode=disable", map[string]string{"PGHOST": "db.example.com"}, ""},

		{"a service file may not move the dial to a dotted host in plaintext", "UPMO_DATABASE_URL", "postgres:///upmo?service=prod", map[string]string{"PGSERVICEFILE": serviceDisable}, "config: UPMO_DATABASE_URL"},
		{"a service file with sslmode=verify-full loads", "UPMO_DATABASE_URL", "postgres:///upmo?service=prod", map[string]string{"PGSERVICEFILE": serviceVerifyFull}, ""},
		{"PGSERVICE names the service when the string does not", "UPMO_DATABASE_URL", "postgres:///upmo", map[string]string{"PGSERVICE": "prod", "PGSERVICEFILE": serviceDisable}, "config: UPMO_DATABASE_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			err := PostgresURL(tc.envName, tc.url, true)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to say %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), tc.url) {
				t.Fatalf("err names the URL: %v", err)
			}
		})
	}
}

// TestPostgresURLProductionNeedsVerifyFullAndClientCertificates is the
// production rule: one DNS label is no longer exempt, and verify-full needs
// the database CA and a client certificate and key. The same single-label
// disable URL still loads in development.
func TestPostgresURLProductionNeedsVerifyFullAndClientCertificates(t *testing.T) {
	clearPostgresEnv(t)
	caFile := writeTestCA(t)
	certFile, keyFile := writeTestClientCert(t)
	full := "postgres://upmo@postgres:5432/upmo?sslmode=verify-full&sslrootcert=" + caFile + "&sslcert=" + certFile + "&sslkey=" + keyFile
	cases := []struct {
		name    string
		url     string
		wantErr string
	}{
		{"disable on one label", "postgres://upmo@postgres:5432/upmo?sslmode=disable", "config: UPMO_DATABASE_URL must use sslmode=verify-full in production"},
		{"disable on loopback", "postgres://upmo@127.0.0.1:5432/upmo?sslmode=disable", "config: UPMO_DATABASE_URL must use sslmode=verify-full in production"},
		{"require on one label", "postgres://upmo@postgres:5432/upmo?sslmode=require", "config: UPMO_DATABASE_URL must use sslmode=verify-full in production"},
		{"verify-ca on one label", "postgres://upmo@postgres:5432/upmo?sslmode=verify-ca&sslrootcert=" + caFile, "config: UPMO_DATABASE_URL must use sslmode=verify-full in production"},
		{"verify-full without sslrootcert", "postgres://upmo@postgres:5432/upmo?sslmode=verify-full", "config: UPMO_DATABASE_URL must name the database CA in sslrootcert in production"},
		{"verify-full without a client certificate", "postgres://upmo@postgres:5432/upmo?sslmode=verify-full&sslrootcert=" + caFile, "config: UPMO_DATABASE_URL must name a client certificate in sslcert and sslkey in production"},
		{"verify-full with the CA and a client certificate", full, ""},
		{"a Unix socket host", "postgres://upmo@/upmo?host=/var/run/postgresql", "config: UPMO_DATABASE_URL must not use a Unix socket in production"},
		{"a Unix socket host with verify-full and certificates", "postgres://upmo@/upmo?host=/var/run/postgresql&sslmode=verify-full&sslrootcert=" + caFile + "&sslcert=" + certFile + "&sslkey=" + keyFile, "config: UPMO_DATABASE_URL must not use a Unix socket in production"},
		{"a Unix socket as a fallback host", "host=db.example.com,/var/run/postgresql user=upmo sslmode=verify-full sslrootcert=" + caFile + " sslcert=" + certFile + " sslkey=" + keyFile, "config: UPMO_DATABASE_URL must not use a Unix socket in production"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := PostgresURL("UPMO_DATABASE_URL", tc.url, false)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
	if err := PostgresURL("UPMO_DATABASE_URL", "postgres://upmo@postgres:5432/upmo?sslmode=disable", true); err != nil {
		t.Fatalf("development single-label disable = %v, want none", err)
	}
}

// writeTestClientCert writes a throwaway self-signed client certificate and
// its key and returns both paths: pgconn loads them while parsing.
func writeTestClientCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "upmo"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.crt")
	keyPath := filepath.Join(dir, "client.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// clearPostgresEnv unsets every PG* variable pgconn.ParseConfig reads, so a
// row sees only the environment it sets: ParseConfig, not the caller, reads
// the process environment now.
func clearPostgresEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"PGAPPNAME", "PGCHANNELBINDING", "PGCONNECT_TIMEOUT", "PGDATABASE",
		"PGHOST", "PGMAXPROTOCOLVERSION", "PGMINPROTOCOLVERSION", "PGOPTIONS",
		"PGPASSFILE", "PGPASSWORD", "PGPORT", "PGREQUIREAUTH", "PGSERVICE",
		"PGSERVICEFILE", "PGSSLCERT", "PGSSLCERTMODE", "PGSSLKEY",
		"PGSSLMODE", "PGSSLNEGOTIATION", "PGSSLPASSWORD", "PGSSLROOTCERT",
		"PGSSLSNI", "PGTARGETSESSIONATTRS", "PGTZ", "PGUSER",
	} {
		value, present := os.LookupEnv(name)
		if !present {
			continue
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Setenv(name, value); err != nil {
				t.Errorf("restore %s: %v", name, err)
			}
		})
	}
}

// writeTestCA writes a throwaway self-signed CA certificate and returns its
// path: pgconn reads the sslrootcert file while parsing, so a row naming a
// private CA needs one that exists.
func writeTestCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "upmo-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeCAWithLeaf writes a throwaway CA certificate and returns its path and
// a server certificate the CA signed, so a test can check what a pool built
// from the file verifies.
func writeCAWithLeaf(t *testing.T) (string, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "upmo-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	file := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		DNSNames:     []string{"vault"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	signed, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(signed)
	if err != nil {
		t.Fatal(err)
	}
	return path, parsed
}

// serviceCA is a throwaway CA's PEM certificate and a server certificate it
// signed for one host.
type serviceCA struct {
	pem  []byte
	cert tls.Certificate
	leaf *x509.Certificate
}

func newServiceCA(host string) (serviceCA, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return serviceCA{}, err
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(11), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return serviceCA{}, err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return serviceCA{}, err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(12), DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		return serviceCA{}, err
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return serviceCA{}, err
	}
	return serviceCA{
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		cert: tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey, Leaf: leaf},
		leaf: leaf,
	}, nil
}

func writeServiceCA(t *testing.T, host string) (string, tls.Certificate) {
	t.Helper()
	ca, err := newServiceCA(host)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	return caPath, ca.cert
}

// writeTestServiceFile writes a Postgres service file whose prod service
// names the dotted host db.example.com with the given sslmode, and returns
// its path.
func writeTestServiceFile(t *testing.T, sslmode string) string {
	t.Helper()
	content := "[prod]\nhost=db.example.com\nuser=upmo\nsslmode=" + sslmode + "\n"
	path := filepath.Join(t.TempDir(), "pg_service.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
