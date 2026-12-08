//go:build integration

package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"maps"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/pgtls"
)

// The worker loads its TLS pair before it opens the owner pool, so a pair it
// cannot read leaves the database exactly as it was. Production refuses the
// plaintext test database URL first, so this runs in development, where the
// files are still loaded when both paths are set.
func TestWorkerRefusesAnUnreadableTLSPairBeforeMigrating(t *testing.T) {
	owner := pgtest.New(t)
	ctx := context.Background()
	before, err := migrate.SchemaVersions(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || before["identity"] != 1 {
		t.Fatalf("schemas before = %v, want identity=1 alone", before)
	}

	u, err := url.Parse(owner.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + owner.Config().ConnConfig.Database
	master := make([]byte, 32)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	_, keys := workerKeyConfig(t)
	dir := t.TempDir()
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_DATABASE_URL", u.String())
	t.Setenv("UPMO_PUBLIC_URL", "http://localhost:5173")
	t.Setenv("UPMO_MASTER_KEY", base64.StdEncoding.EncodeToString(master))
	t.Setenv("UPMO_WORKER_BRAIN_KEY", keys[svcsig.AudienceWorkerBrain])
	t.Setenv("UPMO_WORKER_GATEWAY_KEY", keys[svcsig.AudienceWorkerGateway])
	t.Setenv("UPMO_WORKER_SANDBOXD_KEY", keys[svcsig.AudienceWorkerSandboxd])
	t.Setenv("UPMO_TLS_CERT_FILE", filepath.Join(dir, "missing.crt"))
	t.Setenv("UPMO_TLS_KEY_FILE", filepath.Join(dir, "missing.key"))

	const want = "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE: open "
	if err := command("worker", nil); err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("worker err = %v, want prefix %q", err, want)
	}
	after, err := migrate.SchemaVersions(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(after, before) {
		t.Fatalf("schemas after = %v, want %v unchanged", after, before)
	}
}

func TestWorkerRefusesAMissingTLSPairInProduction(t *testing.T) {
	fresh := func(n int) []byte {
		raw := make([]byte, n)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	t.Setenv("UPMO_ENV", "")
	t.Setenv("UPMO_DATABASE_URL", pgtls.URL(t, "upmo:"+hex.EncodeToString(fresh(16))))
	t.Setenv("UPMO_PUBLIC_URL", "https://app.example.com")
	t.Setenv("UPMO_MASTER_KEY", base64.StdEncoding.EncodeToString(fresh(32)))
	t.Setenv("UPMO_WORKER_BRAIN_KEY", "upmo_svc_worker-brain_"+base64.StdEncoding.EncodeToString(fresh(32)))
	t.Setenv("UPMO_WORKER_GATEWAY_KEY", "upmo_svc_worker-gateway_"+base64.StdEncoding.EncodeToString(fresh(32)))
	t.Setenv("UPMO_WORKER_SANDBOXD_KEY", "upmo_svc_worker-sandboxd_"+base64.StdEncoding.EncodeToString(fresh(32)))
	t.Setenv("UPMO_TLS_CERT_FILE", "")
	t.Setenv("UPMO_TLS_KEY_FILE", "")

	const want = "httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE are required in production"
	if err := command("worker", nil); err == nil || err.Error() != want {
		t.Fatalf("worker err = %v, want %q", err, want)
	}
}
