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
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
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
	boxes, err := taskSandboxes(config.Config{Env: config.EnvDevelopment, SandboxdURL: "http://sandboxd:8083", SandboxdKey: key, SandboxImage: "upmo/sandbox:base"}, nil, nil)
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
	if _, err := taskSandboxes(config.Config{Env: config.EnvDevelopment, SandboxdURL: "http://sandboxd:8083"}, nil, nil); err == nil {
		t.Fatal("opened sandboxd with no service key")
	}
	gatewayKey := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	if _, err := taskSandboxes(config.Config{Env: config.EnvDevelopment, SandboxdURL: "http://sandboxd:8083", SandboxdKey: gatewayKey}, nil, nil); err == nil {
		t.Fatal("opened sandboxd with a gateway key")
	}
}

func noSavedDefault(context.Context, string) (*tasks.SavedChoice, error) { return nil, nil }

func TestBrainTaskGatewayWiring(t *testing.T) {
	key := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"production HTTP", config.Config{Env: config.EnvProduction, GatewayURL: "http://gateway:8082", GatewayKey: key}, "config: UPMO_GATEWAY_URL must be https"},
		{"unset env HTTP", config.Config{GatewayURL: "http://gateway:8082", GatewayKey: key}, "config: UPMO_GATEWAY_URL must be https"},
		{"production without CA", config.Config{Env: config.EnvProduction, GatewayURL: "https://gateway:8443", GatewayKey: key}, "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := openTaskRunWorker(tc.cfg, tasks.Store{}, nil, noSavedDefault, nil); err == nil || err.Error() != tc.want {
				t.Fatalf("openTaskRunWorker error = %v, want %q", err, tc.want)
			}
		})
	}
	dev := config.Config{Env: config.EnvDevelopment, GatewayURL: "http://gateway:8082", GatewayKey: key}
	if worker, err := openTaskRunWorker(dev, tasks.Store{}, nil, noSavedDefault, nil); err != nil || worker == nil {
		t.Fatalf("development worker = %v, %v", worker, err)
	}
	if worker, err := openTaskRunWorker(dev, tasks.Store{}, nil, nil, nil); err == nil || err.Error() != "tasks: saved default reader required" || worker != nil {
		t.Fatalf("nil saved default reader: worker = %v, err = %v, want %q", worker, err, "tasks: saved default reader required")
	}
}

// Brain passes the environment and UPMO_TLS_CA_FILE to the sandboxd and
// markitdown clients, so production refuses http and a missing CA at startup.
func TestBrainServiceTLSWiring(t *testing.T) {
	sandboxdKey := svcsig.KeyPrefix + "sandboxd_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	markitdownKey := svcsig.KeyPrefix + "markitdown_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	const noCA = "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file"
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"sandboxd production HTTP", config.Config{Env: config.EnvProduction, SandboxdURL: "http://sandboxd:8083", SandboxdKey: sandboxdKey}, "brain: sandboxd: config: UPMO_SANDBOXD_URL must be https"},
		{"sandboxd unset env HTTP", config.Config{SandboxdURL: "http://sandboxd:8083", SandboxdKey: sandboxdKey}, "brain: sandboxd: config: UPMO_SANDBOXD_URL must be https"},
		{"sandboxd production without CA", config.Config{Env: config.EnvProduction, SandboxdURL: "https://sandboxd:8443", SandboxdKey: sandboxdKey}, "brain: sandboxd: " + noCA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := taskSandboxes(tc.cfg, nil, nil); err == nil || err.Error() != tc.want {
				t.Fatalf("taskSandboxes error = %v, want %q", err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"markitdown production HTTP", config.Config{Env: config.EnvProduction, MarkitdownURL: "http://markitdown:8000", MarkitdownKey: markitdownKey}, "brain: markitdown: config: UPMO_MARKITDOWN_URL must be https"},
		{"markitdown unset env HTTP", config.Config{MarkitdownURL: "http://markitdown:8000", MarkitdownKey: markitdownKey}, "brain: markitdown: config: UPMO_MARKITDOWN_URL must be https"},
		{"markitdown production without CA", config.Config{Env: config.EnvProduction, MarkitdownURL: "https://markitdown:8443", MarkitdownKey: markitdownKey}, "brain: markitdown: " + noCA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := openConverter(tc.cfg); err == nil || err.Error() != tc.want {
				t.Fatalf("openConverter error = %v, want %q", err, tc.want)
			}
		})
	}
	converter, err := openConverter(config.Config{Env: config.EnvDevelopment, MarkitdownURL: "http://markitdown:8000", MarkitdownKey: markitdownKey})
	if err != nil || converter.Sidecar == nil || converter.Sidecar.BaseURL != "http://markitdown:8000" {
		t.Fatalf("development converter = %+v, %v", converter, err)
	}
}

// Brain forwards UPMO_TLS_CA_FILE to the task gateway, sandboxd and markitdown
// clients: production https opens with the CA file and fails with the pinned
// CA error once the same config drops it.
func TestBrainServiceTLSWiringForwardsCAFile(t *testing.T) {
	ca := servicetls.NewCA(t)
	gatewayKey := svcsig.KeyPrefix + "gateway_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	sandboxdKey := svcsig.KeyPrefix + "sandboxd_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	markitdownKey := svcsig.KeyPrefix + "markitdown_" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	const noCA = "tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file"
	for _, tc := range []struct {
		name string
		cfg  config.Config
		open func(config.Config) error
		want string
	}{
		{
			"task gateway",
			config.Config{Env: config.EnvProduction, GatewayURL: "https://gateway:8443", GatewayKey: gatewayKey},
			func(cfg config.Config) error {
				_, err := openTaskRunWorker(cfg, tasks.Store{}, nil, noSavedDefault, nil)
				return err
			},
			noCA,
		},
		{
			"sandboxd",
			config.Config{Env: config.EnvProduction, SandboxdURL: "https://sandboxd:8443", SandboxdKey: sandboxdKey},
			func(cfg config.Config) error {
				boxes, err := taskSandboxes(cfg, nil, nil)
				if err == nil && !boxes.Ready() {
					return errors.New("sandboxd provider not set")
				}
				return err
			},
			"brain: sandboxd: " + noCA,
		},
		{
			"markitdown",
			config.Config{Env: config.EnvProduction, MarkitdownURL: "https://markitdown:8443", MarkitdownKey: markitdownKey},
			func(cfg config.Config) error {
				converter, err := openConverter(cfg)
				if err == nil && converter.Sidecar == nil {
					return errors.New("markitdown sidecar not set")
				}
				return err
			},
			"brain: markitdown: " + noCA,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCA := tc.cfg
			withCA.TLSCAFile = ca.File
			if err := tc.open(withCA); err != nil {
				t.Fatalf("production https with UPMO_TLS_CA_FILE: %v", err)
			}
			if err := tc.open(tc.cfg); err == nil || err.Error() != tc.want {
				t.Fatalf("production https without UPMO_TLS_CA_FILE error = %v, want %q", err, tc.want)
			}
		})
	}
}
