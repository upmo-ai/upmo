package brainops

import (
	"context"
	"crypto/tls"
	"slices"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/testutil/pgtls"
)

func TestDatabaseURLErrorScrubsPassword(t *testing.T) {
	const marker = "owner-secret-marker"

	cases := []struct {
		name     string
		rawURL   string
		wantHost string
	}{
		{
			name:   "malformed port",
			rawURL: "postgres://upmo:" + marker + "@127.0.0.1:notaport/upmo",
		},
		{
			name:   "invalid scheme without host",
			rawURL: "://upmo:" + marker + "@",
		},
		{
			name:   "empty host with userinfo and invalid param",
			rawURL: "postgres://upmo:" + marker + "@?connect_timeout=notanint",
		},
		{
			name:   "keyword DSN without host",
			rawURL: "host=127.0.0.1 user=upmo password=" + marker + " port=notaport",
		},
		{
			name:     "valid host with invalid param",
			rawURL:   "postgres://upmo:" + marker + "@127.0.0.1:5432/upmo?sslmode=bogus",
			wantHost: "127.0.0.1:5432",
		},
	}

	sites := []struct {
		name    string
		envName string
		open    func(string) error
	}{
		{
			name:    "openOwnerPool",
			envName: "UPMO_DATABASE_URL",
			open: func(rawURL string) error {
				pool, err := OpenOwnerPool(context.Background(), rawURL)
				if pool != nil {
					pool.Close()
				}
				return err
			},
		},
		{
			name:    "parseListenConfig",
			envName: "UPMO_DATABASE_APP_URL",
			open: func(rawURL string) error {
				_, err := ParseListenConfig("UPMO_DATABASE_APP_URL", rawURL)
				return err
			},
		},
		{
			name:    "openServingPool",
			envName: "UPMO_DATABASE_GATEWAY_URL",
			open: func(rawURL string) error {
				pool, err := OpenServingPool(context.Background(), "UPMO_DATABASE_GATEWAY_URL", rawURL, "", "upmo_gateway")
				if pool != nil {
					pool.Close()
				}
				return err
			},
		},
		{
			name:    "openCommandPool",
			envName: "UPMO_DATABASE_URL",
			open: func(rawURL string) error {
				pool, err := OpenCommandPool(context.Background(), rawURL)
				if pool != nil {
					pool.Close()
				}
				return err
			},
		},
		{
			name:    "requestPool",
			envName: "UPMO_DATABASE_APP_URL",
			open: func(rawURL string) error {
				pool, err := RequestPool(context.Background(), rawURL)
				if pool != nil {
					pool.Close()
				}
				return err
			},
		},
		{
			name:    "appPoolError",
			envName: "UPMO_DATABASE_APP_URL",
			open:    AppPoolError,
		},
	}

	for _, site := range sites {
		for _, tc := range cases {
			t.Run(site.name+"/"+tc.name, func(t *testing.T) {
				err := site.open(tc.rawURL)
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				msg := err.Error()
				if strings.Contains(msg, marker) {
					t.Fatalf("error leaked password marker: %q", msg)
				}
				if strings.Contains(msg, "upmo:") {
					t.Fatalf("error leaked userinfo: %q", msg)
				}
				wantPrefix := "brain: " + site.envName + " could not be opened"
				if !strings.Contains(msg, wantPrefix) {
					t.Fatalf("error = %q, want prefix %q", msg, wantPrefix)
				}
				if tc.wantHost != "" {
					if !strings.Contains(msg, "(host "+tc.wantHost+")") {
						t.Fatalf("error = %q, want host %q", msg, tc.wantHost)
					}
				} else if strings.Contains(msg, "(host ") {
					t.Fatalf("error = %q, did not expect host", msg)
				}
			})
		}
	}
}

func TestPoolURLErrorKeepsOnlyHostOnClosedPortURL(t *testing.T) {
	const marker = "owner-secret-marker"
	closedPortURL := "postgres://upmo:" + marker + "@127.0.0.1:59999/upmo"

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "owner",
			err:  PoolURLError("UPMO_DATABASE_URL", closedPortURL),
			want: "brain: UPMO_DATABASE_URL could not be opened (host 127.0.0.1:59999)",
		},
		{
			name: "app",
			err:  AppPoolError(closedPortURL),
			want: "brain: UPMO_DATABASE_APP_URL could not be opened (host 127.0.0.1:59999)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := tc.err.Error()
			if strings.Contains(msg, marker) || strings.Contains(msg, "upmo:") {
				t.Fatalf("error leaked credentials: %q", msg)
			}
			if msg != tc.want {
				t.Fatalf("error = %q, want %q", msg, tc.want)
			}
		})
	}
}

// A serving pool that parses but cannot connect names neither the user nor
// the host: pgx puts both in its connect error, so the error is replaced.
func TestOpenServingPoolScrubsUserAndHostOnConnectFailure(t *testing.T) {
	const user = "connect-user-marker"
	pool, err := OpenServingPool(context.Background(), "UPMO_DATABASE_GATEWAY_URL",
		"postgres://"+user+":pw-marker@127.0.0.1:1/upmo?connect_timeout=2", "", "upmo_gateway")
	if pool != nil {
		pool.Close()
	}
	const want = "brain: UPMO_DATABASE_GATEWAY_URL could not be opened"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestPostgresTLSEnforcesTLS13PQC(t *testing.T) {
	cfg, err := ParseListenConfig("UPMO_DATABASE_APP_URL", pgtls.URL(t, "upmo_app:s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSConfig == nil {
		t.Fatal("TLSConfig = nil, want TLS 1.3 + X25519MLKEM768 config")
	}
	if cfg.TLSConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %#x, want TLS 1.3 (%#x)", cfg.TLSConfig.MinVersion, tls.VersionTLS13)
	}
	if !slices.Equal(cfg.TLSConfig.CurvePreferences, []tls.CurveID{tls.X25519MLKEM768}) {
		t.Fatalf("CurvePreferences = %v, want [X25519MLKEM768]", cfg.TLSConfig.CurvePreferences)
	}

	plainCfg, err := ParseListenConfig("UPMO_DATABASE_APP_URL", "postgres://upmo_app:s3cret@127.0.0.1:5432/upmo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if plainCfg.TLSConfig != nil {
		t.Fatalf("TLSConfig = %+v for sslmode=disable, want nil", plainCfg.TLSConfig)
	}
}
