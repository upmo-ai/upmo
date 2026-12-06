package brain

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/upmo-ai/upmo/internal/platform/config"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks"
)

func TestTaskSandboxesWithoutURLHasNoProvider(t *testing.T) {
	boxes, err := taskSandboxes(config.Config{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if boxes.Ready() {
		t.Fatal("ready with UPMO_SANDBOXD_URL unset")
	}
	if boxes.Store == nil {
		t.Fatal("no task sandbox store")
	}
	ctx := context.Background()
	if _, err := boxes.Provision(ctx, "018f3b2c-7a10-7c4a-8e11-111111111111", "org/name", nil, nil); !errors.Is(err, runtime.ErrSandboxdUnset) {
		t.Fatalf("provision = %v", err)
	}
	// With no sandboxd there is nothing to destroy, so the task sandbox store is not read.
	if err := boxes.Release(ctx, "018f3b2c-7a10-7c4a-8e11-111111111111"); err != nil {
		t.Fatalf("release = %v", err)
	}
}

func TestTaskSandboxesWithURLOpensTheClient(t *testing.T) {
	raw := make([]byte, 32)
	key := svcsig.KeyPrefix + "sandboxd_" + base64.RawStdEncoding.EncodeToString(raw)
	boxes, err := taskSandboxes(config.Config{SandboxdURL: "http://sandboxd:8083", SandboxdKey: key, SandboxImage: "upmo/sandbox:base"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !boxes.Ready() {
		t.Fatal("not ready with UPMO_SANDBOXD_URL set")
	}
	if boxes.Image != "upmo/sandbox:base" {
		t.Fatalf("image = %q", boxes.Image)
	}
}

func TestTaskSandboxesWithURLNeedsTheSandboxdKey(t *testing.T) {
	if _, err := taskSandboxes(config.Config{SandboxdURL: "http://sandboxd:8083"}, nil, nil); err == nil {
		t.Fatal("opened sandboxd with no service key")
	}
	gatewayKey := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	if _, err := taskSandboxes(config.Config{SandboxdURL: "http://sandboxd:8083", SandboxdKey: gatewayKey}, nil, nil); err == nil {
		t.Fatal("opened sandboxd with a gateway key")
	}
}

func TestBrainTaskGatewayWiring(t *testing.T) {
	key := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"production HTTP", config.Config{Env: config.EnvProduction, GatewayURL: "http://gateway:8082", GatewayKey: key}, "config: UPMO_GATEWAY_URL must be https"},
		{"production without CA", config.Config{Env: config.EnvProduction, GatewayURL: "https://gateway:8443", GatewayKey: key}, "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := openTaskRunWorker(tc.cfg, tasks.Store{}, nil); err == nil || err.Error() != tc.want {
				t.Fatalf("openTaskRunWorker error = %v, want %q", err, tc.want)
			}
		})
	}
}
