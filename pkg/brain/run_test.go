package brain

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/testutil/pgtls"
)

// In production Run refuses a missing TLS pair before New creates a storage
// directory, opens a pool or starts a worker.
func TestRunRefusesAMissingTLSPairInProduction(t *testing.T) {
	fresh := func(n int) []byte {
		raw := make([]byte, n)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	artifacts := filepath.Join(t.TempDir(), "artifacts")
	t.Setenv("UPMO_ENV", "")
	t.Setenv("UPMO_TLS_CERT_FILE", "")
	t.Setenv("UPMO_TLS_KEY_FILE", "")
	t.Setenv("UPMO_DATABASE_APP_URL", pgtls.URL(t, "upmo_app:"+hex.EncodeToString(fresh(16))))
	t.Setenv("UPMO_DATABASE_RUNNER_URL", pgtls.URL(t, "upmo_runner:"+hex.EncodeToString(fresh(16))))
	t.Setenv("UPMO_PUBLIC_URL", "http://localhost:5173")
	t.Setenv("UPMO_WORKER_URL", "https://worker.example.com")
	t.Setenv("UPMO_WORKER_BRAIN_KEY", "upmo_svc_worker-brain_"+base64.StdEncoding.EncodeToString(fresh(32)))
	t.Setenv("UPMO_ARTIFACTS_DIR", artifacts)

	const want = "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE are required in production"
	if err := Run(context.Background()); err == nil || err.Error() != want {
		t.Fatalf("Run err = %v, want %q", err, want)
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}
}

func TestNewRefusesMissingTLSPairInProductionBeforeSideEffects(t *testing.T) {
	fresh := func(n int) []byte {
		raw := make([]byte, n)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	root := t.TempDir()
	artifacts := filepath.Join(root, "artifacts")
	cfg := Config{
		DatabaseAppURL:    pgtls.URL(t, "upmo_app:"+hex.EncodeToString(fresh(16))),
		DatabaseRunnerURL: pgtls.URL(t, "upmo_runner:"+hex.EncodeToString(fresh(16))),
		PublicURL:         "https://app.example.com",
		WorkerURL:         "https://worker.example.com",
		WorkerBrainKey:    "upmo_svc_worker-brain_" + base64.StdEncoding.EncodeToString(fresh(32)),
		ArtifactsDir:      artifacts,
	}

	const want = "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE are required in production"
	if _, err := New(context.Background(), cfg); err == nil || err.Error() != want {
		t.Fatalf("New err = %v, want %q", err, want)
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}

	blocked := filepath.Join(root, "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.ArtifactsDir = filepath.Join(blocked, "artifacts")
	if _, err := New(context.Background(), cfg, WithHandlerOnly()); err == nil || !strings.Contains(err.Error(), "brain: create artifacts directory:") {
		t.Fatalf("New(WithHandlerOnly) err = %v, want artifacts error (skipping missing TLS pair)", err)
	}
	if err := (&App{handlerOnly: true}).Serve(context.Background()); err == nil || err.Error() != "brain: Serve cannot run an app created with WithHandlerOnly" {
		t.Fatalf("Serve(handlerOnly) err = %v", err)
	}
}

func TestNewRefusesPlaintextDatabaseURLInProduction(t *testing.T) {
	fresh := func(n int) []byte {
		raw := make([]byte, n)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "brain.crt")
	keyFile := filepath.Join(dir, "brain.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	artifacts := filepath.Join(dir, "artifacts")
	cfg := Config{
		DatabaseAppURL:    "postgres://upmo_app:" + hex.EncodeToString(fresh(16)) + "@db.example.com:5432/upmo?sslmode=disable",
		DatabaseRunnerURL: pgtls.URL(t, "upmo_runner:"+hex.EncodeToString(fresh(16))),
		PublicURL:         "https://app.example.com",
		WorkerURL:         "https://worker.example.com",
		WorkerBrainKey:    "upmo_svc_worker-brain_" + base64.StdEncoding.EncodeToString(fresh(32)),
		TLSCertFile:       certFile,
		TLSKeyFile:        keyFile,
		ArtifactsDir:      artifacts,
	}

	const want = "config: UPMO_DATABASE_APP_URL must use sslmode=verify-full in production"
	if _, err := New(context.Background(), cfg); err == nil || err.Error() != want {
		t.Fatalf("New err = %v, want %q", err, want)
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}
}

// Production brain dials Postgres only through pools it built from checked
// URLs, so it refuses injected pools before it creates a storage directory.
func TestNewRefusesInjectedPoolsInProduction(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	// pgxpool.New does not dial, so nothing listens on port 1.
	pool, err := pgxpool.New(context.Background(), "postgres://upmo_app@127.0.0.1:1/upmo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	artifacts := filepath.Join(t.TempDir(), "artifacts")
	cfg := Config{
		PublicURL:      "https://app.example.com",
		WorkerURL:      "https://worker.example.com",
		WorkerBrainKey: "upmo_svc_worker-brain_" + base64.StdEncoding.EncodeToString(key),
		ArtifactsDir:   artifacts,
	}
	const want = "brain: WithPools is not allowed in production"
	for name, opt := range map[string]Option{"app": WithPools(pool, nil), "runner": WithPools(nil, pool)} {
		if _, err := New(context.Background(), cfg, opt); err == nil || err.Error() != want {
			t.Fatalf("New with injected %s pool err = %v, want %q", name, err, want)
		}
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}
}

// An injected app pool does not skip the app URL check in development, since
// brain's LISTEN connections dial that URL.
func TestNewChecksAppURLWithInjectedPoolInDevelopment(t *testing.T) {
	// pgxpool.New does not dial, so nothing listens on port 1.
	pool, err := pgxpool.New(context.Background(), "postgres://upmo_app@127.0.0.1:1/upmo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	artifacts := filepath.Join(t.TempDir(), "artifacts")
	cfg := Config{
		Env:            "development",
		PublicURL:      "http://localhost:5173",
		DatabaseAppURL: "postgres://upmo_app@db.example.com:5432/upmo?sslmode=disable",
		ArtifactsDir:   artifacts,
	}
	const want = "config: UPMO_DATABASE_APP_URL must use sslmode=verify-full unless the host is loopback or one DNS label"
	if _, err := New(context.Background(), cfg, WithPools(pool, pool)); err == nil || err.Error() != want {
		t.Fatalf("New err = %v, want %q", err, want)
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}
}

// deploy/web/nginx.conf.template proxies to https://brain:8080.
func TestDefaultListenAddrMatchesWebUpstream(t *testing.T) {
	if DefaultListenAddr != ":8080" {
		t.Fatalf("DefaultListenAddr = %q, want \":8080\"", DefaultListenAddr)
	}
}
