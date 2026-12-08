//go:build integration

package brain

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/brainops"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

func ownerLoginURL(t *testing.T, owner *pgxpool.Pool) string {
	t.Helper()
	u, err := url.Parse(owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + owner.Config().ConnConfig.Database
	return u.String()
}

func roleTestConfig() Config {
	return Config{
		Env:             "development",
		SessionIdle:     identity.IdleTimeout,
		SessionMaxAge:   identity.MaxAge,
		PublicURL:       "http://localhost:5173",
		WebAuthnRPID:    "localhost",
		ShutdownTimeout: 2 * time.Second,
	}
}

// Brain refuses a superuser on either of its pools, whether it opens the pool
// from a URL or is handed one: a superuser ignores every row policy.
func TestBrainRefusesPrivilegedPools(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	quiet := WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, tc := range []struct {
		name, app, runner, want string
	}{
		{"superuser app URL", ownerLoginURL(t, owner), pgtest.LoginURL(t, owner, "upmo_runner"), "UPMO_DATABASE_APP_URL"},
		// The plant: the runner pool built from the owner URL.
		{"superuser runner URL", pgtest.AppLoginURL(t, owner), ownerLoginURL(t, owner), "UPMO_DATABASE_RUNNER_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := roleTestConfig()
			cfg.DatabaseAppURL, cfg.DatabaseRunnerURL = tc.app, tc.runner
			app, err := New(ctx, cfg, quiet)
			if app != nil {
				app.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want a refusal naming BYPASSRLS and %s", err, tc.want)
			}
		})
	}
	app, err := New(ctx, roleTestConfig(), quiet, WithPools(pgtest.AppLogin(t, owner), owner))
	if app != nil {
		app.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") {
		t.Fatalf("New with the owner as runner pool = %v, want a refusal naming BYPASSRLS", err)
	}
	app, err = New(ctx, roleTestConfig(), quiet, WithPools(pgtest.Login(t, owner, "upmo_runner"), pgtest.Login(t, owner, "upmo_runner")))
	if app != nil {
		app.Close()
	}
	if err == nil || err.Error() != "brain: UPMO_DATABASE_APP_URL must log in as upmo_app, not upmo_runner" {
		t.Fatalf("New with the runner as app pool = %v", err)
	}
}

// Brain HTTP never opens UPMO_DATABASE_URL: with it unset, brain loads its
// configuration, opens the app and runner logins and serves /readyz.
func TestBrainStartsWithoutOwnerURL(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	setStartEnv(t, owner)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig without UPMO_DATABASE_URL: %v", err)
	}
	app, err := New(ctx, cfg, WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("New without UPMO_DATABASE_URL: %v", err)
	}
	defer app.Close()
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("GET /readyz = %d %q", rec.Code, rec.Body.String())
	}
	var who string
	if err := app.Deps().App.QueryRow(ctx, `SELECT current_user`).Scan(&who); err != nil || who != "upmo_app" {
		t.Fatalf("app pool current_user = %q %v", who, err)
	}
}

// setStartEnv sets the environment brain loads to start in development on
// owner's database, without UPMO_DATABASE_URL.
func setStartEnv(t *testing.T, owner *pgxpool.Pool) {
	t.Helper()
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_DATABASE_URL", "")
	if err := os.Unsetenv("UPMO_DATABASE_URL"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UPMO_DATABASE_APP_URL", pgtest.AppLoginURL(t, owner))
	t.Setenv("UPMO_DATABASE_RUNNER_URL", pgtest.LoginURL(t, owner, "upmo_runner"))
	t.Setenv("UPMO_PUBLIC_URL", "http://localhost:5173")
	// Off the default volume roots, which other test packages read.
	for _, dir := range []string{"UPMO_ARTIFACTS_DIR", "UPMO_KNOWLEDGE_DIR", "UPMO_AVATARS_DIR"} {
		t.Setenv(dir, t.TempDir())
	}
	var worker Config
	w := withWorker(t, owner, &worker)
	t.Setenv("UPMO_WORKER_URL", w.URL)
	t.Setenv("UPMO_WORKER_BRAIN_KEY", worker.WorkerBrainKey)
}

// With a TLS pair set, App.Serve answers over TLS 1.3 with X25519MLKEM768
// and does not serve plain HTTP.
func TestBrainServesTLSWhenPairIsSet(t *testing.T) {
	owner := pgtest.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := brainops.MigrateAll(ctx, owner); err != nil {
		t.Fatal(err)
	}
	setStartEnv(t, owner)
	ca := servicetls.NewCA(t)
	leaf := ca.Leaf(t, "localhost")
	keyDER, err := x509.MarshalPKCS8PrivateKey(leaf.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "brain.crt"), filepath.Join(dir, "brain.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UPMO_TLS_CERT_FILE", certFile)
	t.Setenv("UPMO_TLS_KEY_FILE", keyFile)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cfg.ListenAddr = addr
	app, err := New(ctx, cfg, WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	served := make(chan error, 1)
	go func() { served <- app.Serve(ctx) }()

	caPEM, err := os.ReadFile(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "localhost"}}}
	var resp *http.Response
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if resp, err = client.Get("https://" + addr + "/readyz"); err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatalf("GET https /readyz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 || resp.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("https /readyz = %d, TLS %+v, want 200 over TLS 1.3 with X25519MLKEM768", resp.StatusCode, resp.TLS)
	}
	plain, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/readyz")
	if err == nil {
		plain.Body.Close()
		if plain.StatusCode == http.StatusOK {
			t.Fatal("plain http /readyz = 200, want no plaintext service")
		}
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}
