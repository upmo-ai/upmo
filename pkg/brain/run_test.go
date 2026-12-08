package brain

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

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
