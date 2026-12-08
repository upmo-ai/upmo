package brain

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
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

func TestNewRefusesPlaintextInjectedPoolsAndListenURLInProduction(t *testing.T) {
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

	ctx := context.Background()
	plainPool, err := pgxpool.New(ctx, "postgres://upmo_app:"+hex.EncodeToString(fresh(16))+"@127.0.0.1:1/upmo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer plainPool.Close()

	compliantPool := func(dsn string) *pgxpool.Pool {
		pcfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		pcfg.ConnConfig.TLSConfig.MinVersion = tls.VersionTLS13
		pcfg.ConnConfig.TLSConfig.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
		p, err := pgxpool.NewWithConfig(ctx, pcfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	goodAppPool := compliantPool(pgtls.URL(t, "upmo_app:"+hex.EncodeToString(fresh(16))))
	goodRunnerPool := compliantPool(pgtls.URL(t, "upmo_runner:"+hex.EncodeToString(fresh(16))))

	artifacts := filepath.Join(dir, "artifacts")
	cfg := Config{
		PublicURL:      "https://app.example.com",
		WorkerURL:      "https://worker.example.com",
		WorkerBrainKey: "upmo_svc_worker-brain_" + base64.StdEncoding.EncodeToString(fresh(32)),
		TLSCertFile:    certFile,
		TLSKeyFile:     keyFile,
		ArtifactsDir:   artifacts,
	}

	const wantVerifyFull = "config: UPMO_DATABASE_APP_URL must use sslmode=verify-full in production"
	if _, err := New(ctx, cfg, WithPools(plainPool, goodRunnerPool)); err == nil || err.Error() != wantVerifyFull {
		t.Fatalf("New with plaintext injected pool err = %v, want %q", err, wantVerifyFull)
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}

	cfg.DatabaseAppURL = "postgres://upmo_app:" + hex.EncodeToString(fresh(16)) + "@127.0.0.1:1/upmo?sslmode=disable"
	if _, err := New(ctx, cfg, WithPools(goodAppPool, goodRunnerPool)); err == nil || err.Error() != wantVerifyFull {
		t.Fatalf("New with plaintext LISTEN URL err = %v, want %q", err, wantVerifyFull)
	}
	if _, err := os.Stat(artifacts); !os.IsNotExist(err) {
		t.Fatalf("artifacts directory stat = %v, want it never created", err)
	}
}
