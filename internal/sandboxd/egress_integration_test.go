//go:build integration

package sandboxd

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/keyservice"
	gatewaydomain "github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
	workerkeys "github.com/upmo-ai/upmo/internal/platform/keys"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/runtime"
	runtimepg "github.com/upmo-ai/upmo/internal/runtime/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/sandboxd/adapters/docker"
	"github.com/upmo-ai/upmo/internal/sandboxd/egress"
	"github.com/upmo-ai/upmo/internal/sandboxd/inject"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

// TestEgressTunnelOverDocker starts a Docker sandbox on the internal sandbox
// network and drives the egress proxy from inside it: an allowed CONNECT
// tunnels to the upstream, an unlisted one is refused, and a direct
// connection has no route. The proxy runs in this test, so the test must run
// in a container it can attach to the sandbox network, as make
// test-integration does; anywhere else it skips. The upstream is a local
// echo server standing in for the allowed host, so no outside network is
// needed.
func TestEgressTunnelOverDocker(t *testing.T) {
	host := os.Getenv("UPMO_TEST_DOCKER_HOST")
	if host == "" {
		t.Skip("UPMO_TEST_DOCKER_HOST is not set; make test-integration sets it")
	}
	t.Setenv("DOCKER_HOST", host)
	ctx := context.Background()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	self, _ := os.Hostname()
	if _, err := cli.ContainerInspect(ctx, self, client.ContainerInspectOptions{}); err != nil {
		t.Skipf("the test is not in a container on this engine (%v), so a sandbox cannot reach its proxy", err)
	}
	// The upstream: answers each line with pong: and the line.
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = up.Close() })
	go func() {
		for {
			c, err := up.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					_, _ = fmt.Fprintf(c, "pong:%s\n", sc.Text())
				}
			}()
		}
	}()

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	_, proxyPort, _ := net.SplitHostPort(ln.Addr().String())
	proxyURL := "http://sandboxd:" + proxyPort
	netName := testNetwork()
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	driver, err := docker.Open(openCtx, docker.Options{Network: netName, ProxyURL: proxyURL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Close() })

	var (
		mu      sync.Mutex
		dialled []string
	)
	p := &egress.Proxy{
		Book:   driver,
		Inject: inject.Injector{Resolver: inject.Refuse{}},
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			dialled = append(dialled, address)
			mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, up.Addr().String())
		},
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	s := spec()
	s.Image = "debian:bookworm-slim"
	if v := os.Getenv("UPMO_TEST_SANDBOX_IMAGE"); v != "" {
		s.Image = v
	}
	box, err := driver.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Destroy(context.Background(), box.ID) })

	sh := func(line string) string {
		t.Helper()
		var out strings.Builder
		_, err := driver.Exec(ctx, box.ID, runtime.Command{Args: []string{"bash", "-c", line}, Timeout: 30 * time.Second},
			func(o runtime.Output) error {
				out.Write(o.Data)
				return nil
			})
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		return out.String()
	}

	proxyInspect, err := cli.ContainerInspect(ctx, self, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	proxyIP := proxyInspect.Container.NetworkSettings.Networks["upmo-sbx-"+box.ID].IPAddress.String()
	proxyEnv := strings.TrimSpace(sh(`echo "$HTTPS_PROXY"`))
	proxyParsed, err := url.Parse(proxyEnv)
	if err != nil {
		t.Fatal("proxy URL is invalid")
	}
	password, _ := proxyParsed.User.Password()
	proxySecret, err := base64.RawURLEncoding.DecodeString(password)
	if err != nil || len(proxySecret) != 32 || proxyParsed.User.Username() != "sandbox" || proxyParsed.Host != net.JoinHostPort(proxyIP, proxyPort) {
		clear(proxySecret)
		t.Fatal("proxy URL credentials or endpoint are invalid")
	}
	clear(proxySecret)

	// CONNECT through the proxy named in HTTPS_PROXY, with bash's /dev/tcp,
	// since the base image has no curl.
	connect := func(target string) string {
		return sh(fmt.Sprintf(`set -e
proxy=${HTTPS_PROXY#http://}; auth=$(printf '%%s' "${proxy%%@*}" | base64 -w0); hp=${proxy#*@}
exec 3<>/dev/tcp/${hp%%:*}/${hp##*:}
printf 'CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %%s\r\n\r\n' "$auth" >&3
IFS= read -r status <&3; echo "${status%%$'\r'}"
case "$status" in *" 200 "*) ;; *) exit 0 ;; esac
IFS= read -r _ <&3
printf 'ping\n' >&3
IFS= read -r reply <&3; echo "$reply"`, target, target))
	}

	if got := connect("github.com:443"); got != "HTTP/1.1 200 Connection Established\npong:ping\n" {
		t.Fatalf("allowed CONNECT = %q", got)
	}
	mu.Lock()
	got := append([]string(nil), dialled...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "github.com:443" {
		t.Fatalf("dialled %v", got)
	}
	if got := connect("example.com:443"); !strings.HasPrefix(got, "HTTP/1.1 403") {
		t.Fatalf("unlisted CONNECT = %q", got)
	}
	// No route but the proxy.
	if got := sh(`timeout 5 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443' 2>/dev/null && echo open || echo closed`); strings.TrimSpace(got) != "closed" {
		t.Fatalf("direct connection = %q", got)
	}
}

type tracerBook struct {
	principal egress.Principal
	secret    [32]byte
	source    netip.Addr
}

func (b *tracerBook) Authenticate(source netip.Addr, secret []byte) (egress.Principal, bool) {
	h := sha256.Sum256(secret)
	return b.principal, source == b.source && len(secret) == 32 && subtle.ConstantTimeCompare(h[:], b.secret[:]) == 1
}
func (b *tracerBook) Acquire(id string, token uint64) (func(), context.Context, bool) {
	return func() {}, context.Background(), id == b.principal.ID && token == b.principal.Lease
}

type tracerPasswords struct{}

func (tracerPasswords) ByAddress(context.Context, string) (keyservice.PasswordAccount, error) {
	return keyservice.PasswordAccount{}, nil
}
func (tracerPasswords) BySession(context.Context, []byte) (keyservice.PasswordAccount, bool, error) {
	return keyservice.PasswordAccount{}, false, nil
}
func (tracerPasswords) Take(context.Context, []byte) (int, error) { return 0, nil }
func (tracerPasswords) Check(context.Context, keyservice.PasswordAccount, string) (bool, bool, error) {
	return false, false, nil
}

type tracerEmails struct{}

func (tracerEmails) Own(context.Context, []byte) (keyservice.EmailRow, bool, error) {
	return keyservice.EmailRow{}, false, nil
}
func (tracerEmails) Link(context.Context, []byte) (keyservice.EmailRow, bool, error) {
	return keyservice.EmailRow{}, false, nil
}
func (tracerEmails) Member(context.Context, []byte, string) (keyservice.EmailRow, bool, error) {
	return keyservice.EmailRow{}, false, nil
}
func (tracerEmails) Directory(context.Context, []byte) ([]keyservice.EmailRow, bool, error) {
	return nil, false, nil
}
func (tracerEmails) Open(string, []byte) (string, error) { return "", nil }

// TestSandboxResolvesOneCredentialThroughWorker covers the database binding,
// worker unwrap and verified TLS proxy swap in one request.
func TestSandboxResolvesOneCredentialThroughWorker(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	const taskID = "018f3b2c-7a10-7c4a-8e11-111111111111"
	const sandboxID = "sb-tracer-406"
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.tasks (id, owner_user_id, goal, status) VALUES ($1, $2, 'credential tracer', 'Working')`, taskID, "018f3b2c-7a10-7c4a-8e11-111111111112"); err != nil {
		t.Fatal(err)
	}
	const refusalTaskID = "018f3b2c-7a10-7c4a-8e11-111111111115"
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.tasks (id, owner_user_id, goal, status) VALUES ($1, $2, 'credential refusal cases', 'Working')`, refusalTaskID, "018f3b2c-7a10-7c4a-8e11-111111111112"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	proxySecret := bytes.Repeat([]byte{'s'}, 32)
	secretHash := sha256.Sum256(proxySecret)
	appPool := pgtest.App(t, owner)
	if err := (runtimepg.TaskSandboxes{Pool: appPool}).Claim(ctx, taskID, time.Hour, secretHash[:]); err != nil {
		t.Fatal(err)
	}
	master := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'m'}, 32))
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		if name == gateway.EnvMasterKey {
			return master, true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const ref, liveSecret = "github_token", "sk_live_tracer_406"
	wrapped, err := ring.WrapNew(gatewaydomain.KindCredential, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wrapped.DataKey)
	sealed, err := gateway.SealWithDataKey(wrapped, ref, liveSecret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1,$2,$3,$4,$5,$6)`, ref, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		t.Fatal(err)
	}
	verify := keyservice.Verify{}
	tokens := map[string]string{}
	for _, audience := range []string{svcsig.AudienceWorkerBrain, svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		verify[audience] = [][]byte{raw}
		tokens[audience] = "upmo_svc_" + audience + "_" + base64.RawStdEncoding.EncodeToString(raw)
	}
	workerHandler, err := keyservice.New(owner, ring, verify, func(context.Context, string, []byte, func() error) (workerkeys.ProviderTestResponse, error) {
		return workerkeys.ProviderTestResponse{}, nil
	}, tracerPasswords{}, tracerEmails{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerServer := httptest.NewServer(workerHandler)
	t.Cleanup(workerServer.Close)
	keysClient, err := workerkeys.Open(workerkeys.Options{URL: workerServer.URL, Key: tokens[svcsig.AudienceWorkerSandboxd], Audience: svcsig.AudienceWorkerSandboxd, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	sandboxPool := pgtest.Login(t, owner, "upmo_sandbox")
	var current string
	if err := sandboxPool.QueryRow(ctx, `SELECT current_user`).Scan(&current); err != nil || current != "upmo_sandbox" {
		t.Fatalf("current_user=%q err=%v", current, err)
	}
	var serving bool
	if err := sandboxPool.QueryRow(ctx, `SELECT gateway.serving()`).Scan(&serving); err != nil || serving {
		t.Fatalf("gateway.serving()=%t err=%v", serving, err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT ciphertext FROM gateway.credentials WHERE ref=$1`, ref); !pgCodeIs(err, "42501") {
		t.Fatalf("direct credential read=%v, want 42501", err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.attach_sandbox_credential($1,$2,$3)`, taskID, sandboxID, secretHash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, sandboxID, ref, secretHash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, sandboxID, ref, secretHash[:]); !pgCodeIs(err, "42501") {
		t.Fatalf("duplicate credential binding=%v, want 42501", err)
	}
	wrongHash := sha256.Sum256([]byte("wrong proxy secret"))
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, sandboxID, ref, wrongHash[:]); !pgCodeIs(err, "42501") {
		t.Fatalf("wrong-hash binding=%v, want 42501", err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, sandboxID, "unknown_credential", secretHash[:]); !pgCodeIs(err, "42501") {
		t.Fatalf("unknown-ref binding=%v, want 42501", err)
	}
	if err := (runtimepg.TaskSandboxes{Pool: appPool}).Claim(ctx, refusalTaskID, time.Hour, secretHash[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.attach_sandbox_credential($1,$2,$3)`, refusalTaskID, "sb-tracer-refusal", secretHash[:]); err != nil {
		t.Fatal(err)
	}
	setStatus := func(id, status string) error {
		tx, err := owner.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks.tasks SET paused=false,pause_reason=NULL,status=$2 WHERE id=$1`, id, status); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	}
	if _, err := owner.Exec(ctx, `UPDATE tasks.tasks SET paused=true WHERE id=$1`, refusalTaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, "sb-tracer-refusal", ref, secretHash[:]); !pgCodeIs(err, "42501") {
		t.Fatalf("paused-task binding=%v, want 42501", err)
	}
	if err := setStatus(refusalTaskID, "Done"); err != nil {
		t.Fatal(err)
	}
	if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, "sb-tracer-refusal", ref, secretHash[:]); !pgCodeIs(err, "42501") {
		t.Fatalf("done-task binding=%v, want 42501", err)
	}
	var upstreamHits int
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if got := r.Header.Get("Authorization"); got != "Bearer "+liveSecret {
			t.Errorf("upstream Authorization=%q", got)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	rootCAs := upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	sentinel := "upmo_sentinel_" + strings.Repeat("a", 64)
	book := &tracerBook{principal: egress.Principal{ID: sandboxID, Allow: []string{"example.com"}, Creds: []runtime.Credential{{Sentinel: sentinel, Ref: ref, Host: "example.com", Methods: []string{"GET"}, Paths: []string{"/user"}}}, Lease: 1}, source: netip.MustParseAddr("203.0.113.9")}
	copy(book.secret[:], secretHash[:])
	p := &egress.Proxy{Book: book, Inject: inject.Injector{Sandbox: inject.WorkerResolver{DB: sandboxPool, Keys: &keysClient}}, TLSRootCAs: rootCAs, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, upstream.Listener.Addr().String())
	}}
	forward := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/user", nil)
		req.RemoteAddr = "203.0.113.9:1234"
		req.Header.Set("Authorization", "Bearer "+sentinel)
		authReq := &http.Request{Header: http.Header{}}
		authReq.SetBasicAuth("ignored", base64.RawURLEncoding.EncodeToString(proxySecret))
		req.Header.Set("Proxy-Authorization", authReq.Header.Get("Authorization"))
		_, pass, hasAuth := authReq.BasicAuth()
		decoded, decodeErr := base64.RawURLEncoding.DecodeString(pass)
		if !hasAuth || decodeErr != nil || len(decoded) != 32 {
			t.Fatalf("proxy authentication fixture malformed: auth=%t bytes=%d err=%v", hasAuth, len(decoded), decodeErr)
		}
		if _, ok := book.Authenticate(book.source, decoded); !ok {
			t.Fatal("proxy authentication fixture did not match the book")
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	rec := forward()
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("forward=%d %q", rec.Code, rec.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d", upstreamHits)
	}
	if err := setStatus(taskID, "Done"); err != nil {
		t.Fatal(err)
	}
	if rec := forward(); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "denied_credential_unresolved") || upstreamHits != 1 {
		t.Fatalf("done task forward=%d body=%q upstream hits=%d", rec.Code, rec.Body.String(), upstreamHits)
	}
	if err := setStatus(taskID, "Working"); err != nil {
		t.Fatal(err)
	}
	workerServer.Close()
	if rec := forward(); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "denied_credential_unresolved") || upstreamHits != 1 {
		t.Fatalf("stopped worker forward=%d body=%q upstream hits=%d", rec.Code, rec.Body.String(), upstreamHits)
	}
}

func TestEgressContainerCredentialSwap(t *testing.T) {
	host := os.Getenv("UPMO_TEST_DOCKER_HOST")
	if host == "" {
		t.Skip("UPMO_TEST_DOCKER_HOST is not set; make test-integration sets it")
	}
	t.Setenv("DOCKER_HOST", host)
	ctx := context.Background()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	self, _ := os.Hostname()
	if _, err := cli.ContainerInspect(ctx, self, client.ContainerInspectOptions{}); err != nil {
		t.Skipf("the test is not in a container on this engine (%v), so a sandbox cannot reach its proxy", err)
	}
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	const taskID = "018f3b2c-7a10-7c4a-8e11-111111111112"
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.tasks (id, owner_user_id, goal, status) VALUES ($1, $2, 'docker credential swap', 'Working')`, taskID, "018f3b2c-7a10-7c4a-8e11-111111111113"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	proxySecret := bytes.Repeat([]byte{'d'}, 32)
	defer clear(proxySecret)
	secretHash := sha256.Sum256(proxySecret)
	if err := (runtimepg.TaskSandboxes{Pool: pgtest.App(t, owner)}).Claim(ctx, taskID, time.Hour, secretHash[:]); err != nil {
		t.Fatal(err)
	}
	master := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'m'}, 32))
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		if name == gateway.EnvMasterKey {
			return master, true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const ref, liveSecret = "github_token", "sk_live_docker_406"
	wrapped, err := ring.WrapNew(gatewaydomain.KindCredential, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wrapped.DataKey)
	sealed, err := gateway.SealWithDataKey(wrapped, ref, liveSecret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1,$2,$3,$4,$5,$6)`, ref, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		t.Fatal(err)
	}
	verify := keyservice.Verify{}
	tokens := map[string]string{}
	for _, audience := range []string{svcsig.AudienceWorkerBrain, svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		verify[audience] = [][]byte{raw}
		tokens[audience] = "upmo_svc_" + audience + "_" + base64.RawStdEncoding.EncodeToString(raw)
	}
	workerHandler, err := keyservice.New(owner, ring, verify, func(context.Context, string, []byte, func() error) (workerkeys.ProviderTestResponse, error) {
		return workerkeys.ProviderTestResponse{}, nil
	}, tracerPasswords{}, tracerEmails{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerServer := httptest.NewServer(workerHandler)
	t.Cleanup(workerServer.Close)
	keysClient, err := workerkeys.Open(workerkeys.Options{URL: workerServer.URL, Key: tokens[svcsig.AudienceWorkerSandboxd], Audience: svcsig.AudienceWorkerSandboxd, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	sandboxPool := pgtest.Login(t, owner, "upmo_sandbox")
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	var upstreamHits int
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if got := r.Header.Get("Authorization"); got != "Bearer "+liveSecret {
			t.Errorf("upstream Authorization=%q", got)
		}
		_, _ = io.WriteString(w, liveSecret)
	}))
	t.Cleanup(upstream.Close)
	rootCAs := upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	forward := &egress.Proxy{Inject: inject.Injector{Sandbox: inject.WorkerResolver{DB: sandboxPool, Keys: &keysClient}}, TLSRootCAs: rootCAs, Log: logger, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, upstream.Listener.Addr().String())
	}}
	server := &http.Server{Handler: forward, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	driver, err := docker.Open(ctx, docker.Options{DB: sandboxPool, Log: logger, Network: testNetwork(), ProxyURL: "http://sandboxd:" + port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Close() })
	forward.Book = driver
	sentinel := "upmo_sentinel_" + strings.Repeat("a", 64)
	box, err := driver.Create(ctx, runtime.Spec{Task: taskID, Image: func() string {
		if v := os.Getenv("UPMO_TEST_SANDBOX_IMAGE"); v != "" {
			return v
		}
		return "debian:bookworm-slim"
	}(), Tier: runtime.TierContainer, TTL: time.Minute, Allow: []string{"example.com"}, Credentials: []runtime.Credential{{Sentinel: sentinel, Ref: ref, Host: "example.com", Methods: []string{"GET"}, Paths: []string{"/user"}}}, ProxySecret: proxySecret})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Destroy(context.Background(), box.ID) })
	line := `p="${HTTPS_PROXY#http://}"; auth=$(printf '%s' "${p%%@*}" | base64 -w0); hp=${p#*@}; exec 3<>/dev/tcp/${hp%%:*}/${hp##*:}; printf 'GET http://example.com/user HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer ` + sentinel + `\r\nProxy-Authorization: Basic %s\r\nConnection: close\r\n\r\n' "$auth" >&3; cat <&3`
	var output strings.Builder
	if _, err := driver.Exec(ctx, box.ID, runtime.Command{Args: []string{"bash", "-c", line}, Timeout: 30 * time.Second}, func(o runtime.Output) error { output.Write(o.Data); return nil }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), sentinel) || strings.Contains(output.String(), liveSecret) || upstreamHits != 1 {
		t.Fatalf("container swap output leaked or missed: hits=%d output=%q", upstreamHits, output.String())
	}
}

func TestSandboxCredentialResolveUnderRLSConcurrency(t *testing.T) {
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	proxySecret := bytes.Repeat([]byte{'c'}, 32)
	defer clear(proxySecret)
	secretHash := sha256.Sum256(proxySecret)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 100; n++ {
		taskID := fmt.Sprintf("018f3b2c-7a10-7c4a-8e11-%012d", n)
		if _, err := tx.Exec(ctx, `INSERT INTO tasks.tasks (id, owner_user_id, goal, status) VALUES ($1, $2, 'RLS concurrency', 'Working')`, taskID, "018f3b2c-7a10-7c4a-8e11-111111111114"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO runtime.task_sandboxes (task_id, expires_at, proxy_secret_hash) VALUES ($1, now()+interval '1 hour', $2)`, taskID, secretHash[:]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	for _, query := range []string{"SELECT count(*) FROM tasks.tasks", "SELECT count(*) FROM runtime.task_sandboxes"} {
		if err := owner.QueryRow(ctx, query).Scan(&count); err != nil || count != 100 {
			t.Fatalf("fixture count for %q = %d, err=%v", query, count, err)
		}
	}
	master := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'m'}, 32))
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		if name == gateway.EnvMasterKey {
			return master, true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	refs := make([]string, 20)
	live := make([]string, 20)
	for n := range refs {
		refs[n] = fmt.Sprintf("credential_%02d", n)
		live[n] = fmt.Sprintf("sk_live_rls_%02d_406", n)
		wrapped, err := ring.WrapNew(gatewaydomain.KindCredential, refs[n])
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := gateway.SealWithDataKey(wrapped, refs[n], live[n])
		clear(wrapped.DataKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1,$2,$3,$4,$5,$6)`, refs[n], sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
			t.Fatal(err)
		}
	}
	const selectedRef = "credential_00"
	sandboxPool := pgtest.Login(t, owner, "upmo_sandbox")
	for n := 1; n <= 100; n++ {
		taskID := fmt.Sprintf("018f3b2c-7a10-7c4a-8e11-%012d", n)
		sandboxID := fmt.Sprintf("sb-rls-%03d", n)
		if _, err := sandboxPool.Exec(ctx, `SELECT gateway.attach_sandbox_credential($1::uuid,$2,$3)`, taskID, sandboxID, secretHash[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := sandboxPool.Exec(ctx, `SELECT gateway.bind_sandbox_credential($1,$2,$3)`, sandboxID, refs[(n-1)%len(refs)], secretHash[:]); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]int{"SELECT count(*) FROM gateway.credentials": 20, "SELECT count(*) FROM gateway.sandbox_credential_refs": 100} {
		if err := owner.QueryRow(ctx, query).Scan(&count); err != nil || count != want {
			t.Fatalf("fixture count for %q = %d, want %d err=%v", query, count, want, err)
		}
	}
	verify := keyservice.Verify{}
	tokens := map[string]string{}
	for _, audience := range []string{svcsig.AudienceWorkerBrain, svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		verify[audience] = [][]byte{raw}
		tokens[audience] = "upmo_svc_" + audience + "_" + base64.RawStdEncoding.EncodeToString(raw)
	}
	workerHandler, err := keyservice.New(owner, ring, verify, func(context.Context, string, []byte, func() error) (workerkeys.ProviderTestResponse, error) {
		return workerkeys.ProviderTestResponse{}, nil
	}, tracerPasswords{}, tracerEmails{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerServer := httptest.NewServer(workerHandler)
	t.Cleanup(workerServer.Close)
	keysClient, err := workerkeys.Open(workerkeys.Options{URL: workerServer.URL, Key: tokens[svcsig.AudienceWorkerSandboxd], Audience: svcsig.AudienceWorkerSandboxd, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	const sandboxID = "sb-rls-001"
	var current string
	if err := sandboxPool.QueryRow(ctx, `SELECT current_user`).Scan(&current); err != nil || current != "upmo_sandbox" {
		t.Fatalf("RLS role=%q err=%v", current, err)
	}
	sentinel := "upmo_sentinel_" + strings.Repeat("a", 64)
	credential := runtime.Credential{Sentinel: sentinel, Ref: selectedRef, Host: "example.com", Methods: []string{"GET"}, Paths: []string{"/user"}}
	book := &tracerBook{principal: egress.Principal{ID: sandboxID, Allow: []string{"example.com"}, Creds: []runtime.Credential{credential}, Lease: 7}, source: netip.MustParseAddr("203.0.113.9")}
	copy(book.secret[:], secretHash[:])
	var callsMu sync.Mutex
	forCalls, dialCalls := 0, 0
	dialEntered := make(chan struct{}, egress.MaxConcurrentForwards)
	continueDial := make(chan struct{})
	park := false
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+live[0] {
			t.Errorf("upstream auth=%q", got)
		}
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, strings.Repeat("x", 1<<20)+live[0])
		_ = gz.Close()
	}))
	t.Cleanup(upstream.Close)
	proxy := &egress.Proxy{Book: book, TLSRootCAs: upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, Inject: inject.Injector{Sandbox: inject.WorkerResolver{DB: sandboxPool, Keys: &keysClient}}, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		callsMu.Lock()
		dialCalls++
		blocked := park
		if blocked {
			dialEntered <- struct{}{}
		}
		callsMu.Unlock()
		if blocked {
			select {
			case <-continueDial:
			case <-ctx.Done():
			}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, upstream.Listener.Addr().String())
	}}
	proxy.Inject = countingSandboxInjector{inner: proxy.Inject, calls: &forCalls, mu: &callsMu}
	makeRequest := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://example.com/user", nil)
		r.RemoteAddr = "203.0.113.9:1234"
		r.Header.Set("Authorization", "Bearer "+sentinel)
		auth := &http.Request{Header: http.Header{}}
		auth.SetBasicAuth("ignored", base64.RawURLEncoding.EncodeToString(proxySecret))
		r.Header.Set("Proxy-Authorization", auth.Header.Get("Authorization"))
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		return w
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	start := time.Now()
	results := make([]*httptest.ResponseRecorder, egress.MaxConcurrentForwards)
	latencies := make([]time.Duration, egress.MaxConcurrentForwards)
	done := make(chan struct{}, egress.MaxConcurrentForwards)
	for n := range results {
		go func(i int) {
			requestStart := time.Now()
			results[i] = makeRequest()
			latencies[i] = time.Since(requestStart)
			done <- struct{}{}
		}(n)
	}
	for range results {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent worker proxy request timed out")
		}
	}
	elapsed := time.Since(start)
	goruntime.GC()
	goruntime.ReadMemStats(&after)
	var heapDelta uint64
	if after.HeapAlloc > before.HeapAlloc {
		heapDelta = after.HeapAlloc - before.HeapAlloc
	}
	if elapsed >= 2*time.Second || heapDelta > 12<<20 || heapDelta > 256<<20 {
		t.Fatalf("concurrency budget elapsed=%s heap delta=%d", elapsed, heapDelta)
	}
	for i, result := range results {
		if latencies[i] >= 500*time.Millisecond {
			t.Errorf("request %d latency=%s", i, latencies[i])
		}
		if result.Code != http.StatusOK || strings.Contains(result.Body.String(), live[0]) || !strings.Contains(result.Body.String(), sentinel) {
			t.Fatalf("worker resolve status=%d leaked=%t", result.Code, strings.Contains(result.Body.String(), live[0]))
		}
	}
	callsMu.Lock()
	if forCalls != egress.MaxConcurrentForwards || dialCalls != egress.MaxConcurrentForwards {
		callsMu.Unlock()
		t.Fatalf("For=%d dial=%d", forCalls, dialCalls)
	}
	park = true
	callsMu.Unlock()
	parkedDone := make(chan *httptest.ResponseRecorder, egress.MaxConcurrentForwards)
	for range egress.MaxConcurrentForwards {
		go func() { parkedDone <- makeRequest() }()
	}
	for range egress.MaxConcurrentForwards {
		select {
		case <-dialEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("forward slot did not park in dial")
		}
	}
	callsMu.Lock()
	beforeFor, beforeDial := forCalls, dialCalls
	callsMu.Unlock()
	fifth := makeRequest()
	callsMu.Lock()
	afterFor, afterDial := forCalls, dialCalls
	callsMu.Unlock()
	if fifth.Code != http.StatusServiceUnavailable || !strings.Contains(fifth.Body.String(), "proxy_busy") || afterFor != beforeFor || afterDial != beforeDial {
		t.Fatalf("fifth status=%d For %d->%d dial %d->%d", fifth.Code, beforeFor, afterFor, beforeDial, afterDial)
	}
	close(continueDial)
	for range egress.MaxConcurrentForwards {
		select {
		case result := <-parkedDone:
			if result.Code != http.StatusOK || strings.Contains(result.Body.String(), live[0]) {
				t.Fatalf("parked forward status=%d leaked=%t", result.Code, strings.Contains(result.Body.String(), live[0]))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("parked forward did not finish")
		}
	}
}

type countingSandboxInjector struct {
	inner egress.Injector
	calls *int
	mu    *sync.Mutex
}

func (c countingSandboxInjector) For(ctx context.Context, sandboxID string, secret []byte, host string, creds []runtime.Credential) (inject.Rewrite, error) {
	c.mu.Lock()
	*c.calls++
	c.mu.Unlock()
	return c.inner.For(ctx, sandboxID, secret, host, creds)
}

func pgCodeIs(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

// httpsProbe is the sandbox side of TestEgressHTTPSProxyOverDocker: a static
// Go client that finds the proxy only through the environment
// (http.ProxyFromEnvironment) and its roots only through SSL_CERT_FILE, with
// HTTP/2 on the way a stock client would ask for it. It loads no CA itself.
// "dial host:port" reports whether a direct TCP connection opens.
const httpsProbe = `package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

func main() {
	if os.Args[1] == "serve" {
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Args[1] == "dial" {
		c, err := net.DialTimeout("tcp", os.Args[2], 5*time.Second)
		if err != nil {
			fmt.Println("closed")
			return
		}
		_ = c.Close()
		fmt.Println("open")
		return
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	req, err := http.NewRequest(http.MethodGet, os.Args[1], nil)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	if len(os.Args) > 2 {
		req.Header.Set("Authorization", os.Args[2])
	}
	res, err := (&http.Client{Transport: tr, Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		var verify *tls.CertificateVerificationError
		if errors.As(err, &verify) {
			fmt.Println("verify:", err)
			return
		}
		fmt.Println("error:", err)
		return
	}
	body, _ := io.ReadAll(res.Body)
	fmt.Printf("%d %s", res.StatusCode, body)
}
`

// buildHTTPSProbe compiles httpsProbe as a static linux binary for the
// engine's architecture and returns it.
func buildHTTPSProbe(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(httpsProbe), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", "probe", "main.go")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goruntime.GOARCH, "GOFLAGS=", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %v\n%s", err, out)
	}
	bin, err := os.ReadFile(filepath.Join(dir, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

// importEditorStandIn imports an image that holds only the probe, as
// /upmo-probe, and stays up the way OpenVSCode does, so an editor runs and
// is recreated without pulling OpenVSCode. It returns the image ref.
func importEditorStandIn(t *testing.T, cli *client.Client, probe []byte) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "etc/", Mode: 0o755},
		{Typeflag: tar.TypeDir, Name: "tmp/", Mode: 0o1777},
		{Typeflag: tar.TypeReg, Name: "upmo-probe", Mode: 0o755, Size: int64(len(probe))},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tw.Write(probe); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	ref := fmt.Sprintf("upmo-test/editor-stand-in:%d", time.Now().UnixNano())
	res, err := cli.ImageImport(context.Background(), client.ImageImportSource{Source: &buf, SourceName: "-"}, ref, client.ImageImportOptions{
		Changes: []string{`ENTRYPOINT ["/upmo-probe", "serve"]`},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, res)
	_ = res.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli.ImageRemove(context.Background(), ref, client.ImageRemoveOptions{Force: true}) })
	return ref
}

// execIn runs args in container name and returns its trimmed output.
func execIn(t *testing.T, cli *client.Client, name string, args ...string) string {
	t.Helper()
	ctx := context.Background()
	created, err := cli.ExecCreate(ctx, name, client.ExecCreateOptions{Cmd: args, AttachStdout: true, AttachStderr: true, TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	att, err := cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close()
	out, err := io.ReadAll(att.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// readFrom copies one file out of container name and returns its mode and
// content.
func readFrom(t *testing.T, cli *client.Client, name, p string) (os.FileMode, []byte) {
	t.Helper()
	res, err := cli.CopyFromContainer(context.Background(), name, client.CopyFromContainerOptions{SourcePath: p})
	if err != nil {
		t.Fatalf("%s in %s: %v", p, name, err)
	}
	defer func() { _ = res.Content.Close() }()
	tr := tar.NewReader(res.Content)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	return res.Stat.Mode.Perm(), data
}

// writeServerPair writes a certificate for name signed by ca, and its key.
func writeServerPair(t *testing.T, ca servicetls.CA, name string) (string, string) {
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

// sandboxCredentialWorker claims taskID with proxySecret, stores ref sealed
// as liveSecret and starts a real worker key service, so a Docker sandbox the
// returned upmo_sandbox pool binds can have ref swapped in by the proxy.
func sandboxCredentialWorker(t *testing.T, owner *pgxpool.Pool, taskID string, proxySecret []byte, ref, liveSecret string) (*pgxpool.Pool, *workerkeys.Client) {
	t.Helper()
	ctx := context.Background()
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tasks.tasks (id, owner_user_id, goal, status) VALUES ($1, $2, 'https egress proxy', 'Working')`, taskID, "018f3b2c-7a10-7c4a-8e11-111111111117"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	secretHash := sha256.Sum256(proxySecret)
	if err := (runtimepg.TaskSandboxes{Pool: pgtest.App(t, owner)}).Claim(ctx, taskID, time.Hour, secretHash[:]); err != nil {
		t.Fatal(err)
	}
	master := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'m'}, 32))
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		if name == gateway.EnvMasterKey {
			return master, true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := ring.WrapNew(gatewaydomain.KindCredential, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wrapped.DataKey)
	sealed, err := gateway.SealWithDataKey(wrapped, ref, liveSecret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1,$2,$3,$4,$5,$6)`, ref, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		t.Fatal(err)
	}
	verify := keyservice.Verify{}
	tokens := map[string]string{}
	for _, audience := range []string{svcsig.AudienceWorkerBrain, svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		verify[audience] = [][]byte{raw}
		tokens[audience] = "upmo_svc_" + audience + "_" + base64.RawStdEncoding.EncodeToString(raw)
	}
	workerHandler, err := keyservice.New(owner, ring, verify, func(context.Context, string, []byte, func() error) (workerkeys.ProviderTestResponse, error) {
		return workerkeys.ProviderTestResponse{}, nil
	}, tracerPasswords{}, tracerEmails{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	workerServer := httptest.NewServer(workerHandler)
	t.Cleanup(workerServer.Close)
	keysClient, err := workerkeys.Open(workerkeys.Options{URL: workerServer.URL, Key: tokens[svcsig.AudienceWorkerSandboxd], Audience: svcsig.AudienceWorkerSandboxd, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	return pgtest.Login(t, owner, "upmo_sandbox"), &keysClient
}

// TestEgressHTTPSProxyOverDocker runs the egress proxy the way production
// does (httpserver.ConfigureProxyTLS and httpserver.Run) on an https proxy
// URL, and drives it from Docker sandboxes with a stock Go client: sandboxd
// answers on the sandbox network as sandboxd, an allowed CONNECT tunnels
// over TLS, an unlisted host is refused, there is no direct route, and an
// absolute-form request has its credential swapped with the live secret
// only on the TLS hop. A sandbox given another CA, or a proxy certificate
// for another name, fails certificate verification and reaches no upstream.
// An editor (a stand-in image holding the probe) reaches the gallery through
// the proxy before and after TouchEditor recreates it, with its token, CA
// bundle and proxy identity carried over. With UPMO_TEST_SANDBOX_IMAGE set (the shipped image, with git), git
// ls-remote runs through the proxy with verification on.
func TestEgressHTTPSProxyOverDocker(t *testing.T) {
	host := os.Getenv("UPMO_TEST_DOCKER_HOST")
	if host == "" {
		t.Skip("UPMO_TEST_DOCKER_HOST is not set; make test-integration sets it")
	}
	t.Setenv("DOCKER_HOST", host)
	ctx := context.Background()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	self, _ := os.Hostname()
	if _, err := cli.ContainerInspect(ctx, self, client.ContainerInspectOptions{}); err != nil {
		t.Skipf("the test is not in a container on this engine (%v), so a sandbox cannot reach its proxy", err)
	}
	image := os.Getenv("UPMO_TEST_SANDBOX_IMAGE")
	shipped := image != ""
	if !shipped {
		image = "debian:bookworm-slim"
	}
	probe := buildHTTPSProbe(t)
	editorImage := importEditorStandIn(t, cli, probe)

	ca, otherCA := servicetls.NewCA(t), servicetls.NewCA(t)
	sentinel := "upmo_sentinel_" + strings.Repeat("a", 64)
	const ref, liveSecret = "github_token", "sk_live_https_466"
	const gitSHA = "0123456789abcdef0123456789abcdef01234567"

	// The CONNECT upstream stands in for github.com with a certificate the
	// private CA signed, so the sandbox verifies it with the same bundle.
	var connectHits atomic.Int32
	pkt := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	connectUp := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connectHits.Add(1)
		if r.URL.Path == "/upmo/probe.git/info/refs" && r.URL.Query().Get("service") == "git-upload-pack" {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = io.WriteString(w, pkt("# service=git-upload-pack\n")+"0000"+pkt(gitSHA+" HEAD\x00symref=HEAD:refs/heads/main agent=upmo-test\n")+pkt(gitSHA+" refs/heads/main\n")+"0000")
			return
		}
		_, _ = io.WriteString(w, "pong")
	}))
	connectUp.TLS = &tls.Config{Certificates: []tls.Certificate{ca.Leaf(t, "github.com"), ca.Leaf(t, runtime.GalleryHost)}, MinVersion: tls.VersionTLS12}
	connectUp.StartTLS()
	t.Cleanup(connectUp.Close)
	// The forward upstream stands in for example.com and checks the swap.
	var forwardHits atomic.Int32
	forwardUp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardHits.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+liveSecret {
			t.Errorf("upstream Authorization = %q", got)
		}
		_, _ = io.WriteString(w, liveSecret)
	}))
	t.Cleanup(forwardUp.Close)

	owner := pgtest.New(t)
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	const taskID = "018f3b2c-7a10-7c4a-8e11-111111111116"
	proxySecret := bytes.Repeat([]byte{'h'}, 32)
	defer clear(proxySecret)
	sandboxPool, keysClient := sandboxCredentialWorker(t, owner, taskID, proxySecret, ref, liveSecret)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// serve runs one egress proxy over TLS with the given pair through the
	// production server path, and a Docker driver whose sandboxes verify it
	// with caFile. It returns the driver.
	serve := func(t *testing.T, certFile, keyFile, caFile string, db *pgxpool.Pool) *docker.Driver {
		t.Helper()
		ln, err := net.Listen("tcp", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		_, port, _ := net.SplitHostPort(addr)
		p := &egress.Proxy{
			Inject:     inject.Injector{Sandbox: inject.WorkerResolver{DB: sandboxPool, Keys: keysClient}},
			TLSRootCAs: forwardUp.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
			Log:        logger,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				upstream := map[string]string{"github.com:443": connectUp.Listener.Addr().String(), runtime.GalleryHost + ":443": connectUp.Listener.Addr().String(), "example.com:443": forwardUp.Listener.Addr().String()}[address]
				if upstream == "" {
					return nil, fmt.Errorf("no test upstream for %s", address)
				}
				var d net.Dialer
				return d.DialContext(ctx, network, upstream)
			},
		}
		driver, err := docker.Open(ctx, docker.Options{DB: db, Log: logger, Network: testNetwork(), ProxyURL: "https://sandboxd:" + port, ProxyCAFile: caFile, EditorImage: editorImage})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = driver.Close() })
		p.Book = driver
		srv := httpserver.New(addr, p)
		if err := httpserver.ConfigureProxyTLS(srv, certFile, keyFile, true); err != nil {
			t.Fatal(err)
		}
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- httpserver.Run(runCtx, srv, time.Second, logger) }()
		t.Cleanup(func() { stop(); <-done })
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if c, err := net.Dial("tcp", addr); err == nil {
				_ = c.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the proxy did not listen")
			}
		}
		return driver
	}
	// start creates a sandbox on driver, writes the probe to /tmp and returns
	// a shell runner for it.
	start := func(t *testing.T, driver *docker.Driver, s runtime.Spec) (string, func(*testing.T, string) string) {
		t.Helper()
		box, err := driver.Create(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = driver.Destroy(context.Background(), box.ID) })
		if err := driver.WriteFile(ctx, box.ID, "/tmp/upmo-probe", probe); err != nil {
			t.Fatal(err)
		}
		sh := func(t *testing.T, line string) string {
			t.Helper()
			var out strings.Builder
			if _, err := driver.Exec(ctx, box.ID, runtime.Command{Args: []string{"sh", "-c", line}, Timeout: 60 * time.Second}, func(o runtime.Output) error {
				out.Write(o.Data)
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			return strings.TrimSpace(out.String())
		}
		sh(t, "chmod 0755 /tmp/upmo-probe")
		return box.ID, sh
	}
	allow := []string{"github.com", "example.com"}
	creds := []runtime.Credential{{Sentinel: sentinel, Ref: ref, Host: "example.com", Methods: []string{"GET"}, Paths: []string{"/user"}}}

	certFile, keyFile := writeServerPair(t, ca, "sandboxd")
	good := serve(t, certFile, keyFile, ca.File, sandboxPool)
	id, sh := start(t, good, runtime.Spec{Task: taskID, Image: image, Tier: runtime.TierContainer, TTL: 10 * time.Minute, Allow: allow, Credentials: creds, ProxySecret: proxySecret})

	t.Run("sandboxd alias and https proxy env", func(t *testing.T) {
		inspect, err := cli.ContainerInspect(ctx, self, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ep := inspect.Container.NetworkSettings.Networks["upmo-sbx-"+id]
		if ep == nil || !slices.Contains(ep.Aliases, "sandboxd") {
			t.Fatalf("sandboxd endpoint on upmo-sbx-%s = %+v; want the alias sandboxd", id, ep)
		}
		if got := sh(t, `getent hosts sandboxd | cut -d' ' -f1`); got != ep.IPAddress.String() {
			t.Fatalf("sandboxd resolves to %q in the sandbox; want %s", got, ep.IPAddress)
		}
		proxyURL, err := url.Parse(sh(t, `echo "$HTTPS_PROXY"`))
		if err != nil || proxyURL.Scheme != "https" || proxyURL.Hostname() != "sandboxd" || proxyURL.User.Username() != "sandbox" {
			t.Fatal("HTTPS_PROXY is not https://sandbox:<secret>@sandboxd:<port>")
		}
		if got := sh(t, `echo "$SSL_CERT_FILE $GIT_SSL_CAINFO"; head -c 27 /etc/upmo/ca-bundle.crt; echo; stat -c '%a %u' /etc/upmo/ca-bundle.crt`); !strings.HasPrefix(got, "/etc/upmo/ca-bundle.crt /etc/upmo/ca-bundle.crt\n-----BEGIN CERTIFICATE-----\n644 0") {
			t.Fatalf("CA bundle in the sandbox = %q", got)
		}
	})
	t.Run("allowed CONNECT over TLS", func(t *testing.T) {
		before := connectHits.Load()
		if got := sh(t, `/tmp/upmo-probe https://github.com/ping`); got != "200 pong" {
			t.Fatalf("allowed CONNECT = %q, want 200 pong", got)
		}
		if n := connectHits.Load() - before; n != 1 {
			t.Fatalf("upstream hits = %d, want 1", n)
		}
	})
	t.Run("unlisted host refused", func(t *testing.T) {
		before := connectHits.Load() + forwardHits.Load()
		if got := sh(t, `/tmp/upmo-probe https://gitlab.com/`); !strings.HasPrefix(got, "error: ") || !strings.HasSuffix(got, "Forbidden") {
			t.Fatalf("unlisted CONNECT = %q, want a 403 refusal", got)
		}
		if n := connectHits.Load() + forwardHits.Load() - before; n != 0 {
			t.Fatalf("upstream hits = %d, want 0", n)
		}
	})
	t.Run("no direct route", func(t *testing.T) {
		if got := sh(t, `/tmp/upmo-probe dial 1.1.1.1:443`); got != "closed" {
			t.Fatalf("direct connection = %q, want closed", got)
		}
	})
	t.Run("credential swap over TLS", func(t *testing.T) {
		before := forwardHits.Load()
		got := sh(t, `/tmp/upmo-probe http://example.com/user "Bearer `+sentinel+`"`)
		if got != "200 "+sentinel || strings.Contains(got, liveSecret) {
			t.Fatalf("absolute-form forward = %q, want 200 and the sentinel only", got)
		}
		if n := forwardHits.Load() - before; n != 1 {
			t.Fatalf("upstream hits = %d, want 1", n)
		}
	})
	t.Run("shipped git verifies the proxy", func(t *testing.T) {
		if !shipped {
			t.Skip("UPMO_TEST_SANDBOX_IMAGE is not set; set it to the shipped sandbox image to run git")
		}
		before := connectHits.Load()
		got := sh(t, `command -v git >/dev/null || { echo "no git in the image"; exit 0; }; git -c http.sslVerify=true ls-remote https://github.com/upmo/probe.git 2>&1`)
		if !strings.Contains(got, gitSHA+"\trefs/heads/main") {
			t.Fatalf("git ls-remote through the proxy = %q", got)
		}
		if connectHits.Load() == before {
			t.Fatal("git reached no upstream")
		}
	})

	t.Run("editor egress after touch", func(t *testing.T) {
		// A placeholder holds the next free address while the editor starts
		// and gives it back before the touch, so the recreated editor comes
		// back on another address.
		holder := "upmo-test-holder-" + id
		if _, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Name:       holder,
			Config:     &container.Config{Image: editorImage},
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("upmo-sbx-" + id)},
		}); err != nil {
			t.Fatal(err)
		}
		removeHolder := func() {
			_, _ = cli.ContainerRemove(context.Background(), holder, client.ContainerRemoveOptions{Force: true})
		}
		t.Cleanup(removeHolder)
		if _, err := cli.ContainerStart(ctx, holder, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := good.StartEditor(ctx, id, "Working"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = good.StopEditor(context.Background(), id) })
		name := "upmo-editor-" + id
		inspect := func() (string, string) {
			t.Helper()
			res, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ep := res.Container.NetworkSettings.Networks["upmo-sbx-"+id]
			if ep == nil {
				t.Fatalf("editor is not on upmo-sbx-%s", id)
			}
			return res.Container.ID, ep.IPAddress.String()
		}
		gallery := "https://" + runtime.GalleryHost + "/ping"
		if got := execIn(t, cli, name, "/upmo-probe", gallery); got != "200 pong" {
			t.Fatalf("editor gallery request before the touch = %q, want 200 pong", got)
		}
		oldID, oldIP := inspect()
		removeHolder()
		if err := good.TouchEditor(ctx, id); err != nil {
			t.Fatal(err)
		}
		newID, newIP := inspect()
		if newID == oldID || newIP == oldIP {
			t.Fatalf("editor after TouchEditor: id changed %t, address %s -> %s; want a recreated editor on a new address", newID != oldID, oldIP, newIP)
		}
		route, err := good.EditorRoute(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if route.Upstream.Hostname() != newIP || route.TaskID != taskID {
			t.Fatalf("route after the touch = %s task %q; want %s task %s", route.Upstream, route.TaskID, newIP, taskID)
		}
		if _, token := readFrom(t, cli, name, "/tmp/upmo-editor-token"); string(token) != route.ConnToken {
			t.Fatal("the recreated editor lost its connection token")
		}
		caPEM, err := os.ReadFile(ca.File)
		if err != nil {
			t.Fatal(err)
		}
		if mode, bundle := readFrom(t, cli, name, "/etc/upmo/ca-bundle.crt"); mode != 0o644 || !bytes.HasSuffix(bundle, caPEM) {
			t.Fatalf("CA bundle in the recreated editor: mode %v, ends with the private CA %t", mode, bytes.HasSuffix(bundle, caPEM))
		}
		before := connectHits.Load()
		if got := execIn(t, cli, name, "/upmo-probe", gallery); got != "200 pong" {
			t.Fatalf("editor gallery request after the touch = %q, want 200 pong", got)
		}
		if n := connectHits.Load() - before; n != 1 {
			t.Fatalf("upstream hits = %d, want 1", n)
		}
		if got := execIn(t, cli, name, "/upmo-probe", "https://github.com/ping"); !strings.HasPrefix(got, "error: ") || !strings.HasSuffix(got, "Forbidden") {
			t.Fatalf("editor request to a sandbox host = %q, want a 403 refusal", got)
		}
	})

	for _, tc := range []struct {
		name, certName, caFile string
	}{
		{"wrong CA", "sandboxd", otherCA.File},
		{"wrong SAN", "not-sandboxd", ca.File},
	} {
		t.Run(tc.name, func(t *testing.T) {
			certFile, keyFile := writeServerPair(t, ca, tc.certName)
			driver := serve(t, certFile, keyFile, tc.caFile, nil)
			_, sh := start(t, driver, runtime.Spec{Task: taskID, Image: image, Tier: runtime.TierContainer, TTL: 10 * time.Minute, Allow: allow, Credentials: creds})
			before := connectHits.Load() + forwardHits.Load()
			for _, line := range []string{
				`/tmp/upmo-probe https://github.com/ping`,
				`/tmp/upmo-probe http://example.com/user "Bearer ` + sentinel + `"`,
			} {
				if got := sh(t, line); !strings.HasPrefix(got, "verify: ") {
					t.Errorf("%s = %q, want a certificate verification failure", line, got)
				}
			}
			if shipped {
				if got := sh(t, `git -c http.sslVerify=true ls-remote https://github.com/upmo/probe.git >/dev/null 2>&1 && echo reached || echo refused`); got != "refused" {
					t.Errorf("git through the proxy = %q, want refused", got)
				}
			}
			if n := connectHits.Load() + forwardHits.Load() - before; n != 0 {
				t.Fatalf("upstream hits = %d, want 0", n)
			}
		})
	}
}
