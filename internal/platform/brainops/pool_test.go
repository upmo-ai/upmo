package brainops

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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

func TestPostgresTLSHandshakeEnforcesTLS13PQC(t *testing.T) {
	dir := t.TempDir()
	genKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	writeKey := func(path string, k *ecdsa.PrivateKey) {
		der, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	caKey := genKey()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "pg-test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	srvKey := genKey()
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srvPair := tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}

	cliKey := genKey()
	cliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "upmo_app"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, &cliKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cliCertFile := filepath.Join(dir, "client.crt")
	cliKeyFile := filepath.Join(dir, "client.key")
	if err := os.WriteFile(cliCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	writeKey(cliKeyFile, cliKey)

	const marker = "stop after tls handshake"
	constructors := []struct {
		name string
		dial func(ctx context.Context, dsn string) error
	}{
		{
			name: "ParseListenConfig",
			dial: func(ctx context.Context, dsn string) error {
				cfg, err := ParseListenConfig("UPMO_DATABASE_APP_URL", dsn)
				if err != nil {
					return err
				}
				conn, err := pgx.ConnectConfig(ctx, cfg)
				if conn != nil {
					_ = conn.Close(ctx)
				}
				return err
			},
		},
		{
			name: "OpenOwnerPool",
			dial: func(ctx context.Context, dsn string) error {
				p, err := OpenOwnerPool(ctx, dsn)
				if p != nil {
					p.Close()
				}
				return err
			},
		},
		{
			name: "OpenCommandPool",
			dial: func(ctx context.Context, dsn string) error {
				p, err := OpenCommandPool(ctx, dsn)
				if p != nil {
					p.Close()
				}
				return err
			},
		},
		{
			name: "OpenServingPool",
			dial: func(ctx context.Context, dsn string) error {
				p, err := OpenServingPool(ctx, "UPMO_DATABASE_APP_URL", dsn, "upmo_app", "upmo_app")
				if p != nil {
					p.Close()
				}
				return err
			},
		},
		{
			name: "RequestPool",
			dial: func(ctx context.Context, dsn string) error {
				p, err := RequestPool(ctx, dsn)
				if err != nil {
					return err
				}
				defer p.Close()
				return p.Ping(ctx)
			},
		},
	}

	runProbe := func(dial func(context.Context, string) error, refuseSSL bool, srvTLS *tls.Config) (state tls.ConnectionState, srvErr, cliErr error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		var (
			once sync.Once
			wg   sync.WaitGroup
		)
		record := func(st tls.ConnectionState, e error) {
			once.Do(func() {
				state = st
				srvErr = e
			})
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				func() {
					defer func() { _ = c.Close() }()
					_ = c.SetDeadline(time.Now().Add(3 * time.Second))
					sslReq := make([]byte, 8)
					if _, err := io.ReadFull(c, sslReq); err != nil {
						record(tls.ConnectionState{}, err)
						return
					}
					if wantReq := []byte{0, 0, 0, 8, 4, 0xd2, 0x16, 0x2f}; !bytes.Equal(sslReq, wantReq) {
						record(tls.ConnectionState{}, fmt.Errorf("unexpected startup %x", sslReq))
						return
					}
					if refuseSSL {
						_, err := c.Write([]byte{'N'})
						record(tls.ConnectionState{}, err)
						return
					}
					if _, err := c.Write([]byte{'S'}); err != nil {
						record(tls.ConnectionState{}, err)
						return
					}
					tc := tls.Server(c, srvTLS)
					if err := tc.Handshake(); err != nil {
						record(tls.ConnectionState{}, err)
						return
					}
					record(tc.ConnectionState(), nil)
					var hdr [4]byte
					if _, err := io.ReadFull(tc, hdr[:]); err == nil {
						n := int(binary.BigEndian.Uint32(hdr[:])) - 4
						if n > 0 && n < 64*1024 {
							_, _ = io.ReadFull(tc, make([]byte, n))
						}
					}
					payload := append([]byte{'S'}, "FATAL\x00"...)
					payload = append(payload, 'C')
					payload = append(payload, "28000\x00"...)
					payload = append(payload, 'M')
					payload = append(payload, marker+"\x00"...)
					payload = append(payload, 0)
					msg := make([]byte, 5+len(payload))
					msg[0] = 'E'
					msg[4] = byte(4 + len(payload)) // #nosec G115 -- fixed short error payload (< 64 bytes)
					copy(msg[5:], payload)
					_, _ = tc.Write(msg)
				}()
			}
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		dsn := fmt.Sprintf("postgres://upmo_app:s3cret@localhost:%d/upmo?sslmode=verify-full&sslrootcert=%s&sslcert=%s&sslkey=%s",
			port, caFile, cliCertFile, cliKeyFile)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = dial(ctx, dsn)
		_ = ln.Close()
		wg.Wait()
		return state, srvErr, err
	}

	for _, ctor := range constructors {
		t.Run(ctor.name, func(t *testing.T) {
			state, srvErr, cliErr := runProbe(ctor.dial, false, &tls.Config{
				Certificates:     []tls.Certificate{srvPair},
				ClientCAs:        caPool,
				ClientAuth:       tls.RequireAndVerifyClientCert,
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
			})
			if srvErr != nil {
				t.Fatalf("tls13_pqc server err = %v", srvErr)
			}
			if state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519MLKEM768 {
				t.Fatalf("tls13_pqc negotiated (%#x, %v), want (TLS 1.3, X25519MLKEM768)", state.Version, state.CurveID)
			}
			if cliErr == nil {
				t.Fatal("tls13_pqc unexpectedly succeeded past mock FATAL")
			}

			state, srvErr, cliErr = runProbe(ctor.dial, false, &tls.Config{
				Certificates:     []tls.Certificate{srvPair},
				ClientCAs:        caPool,
				ClientAuth:       tls.RequireAndVerifyClientCert,
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.X25519},
			})
			if srvErr == nil || state.Version != 0 || cliErr == nil {
				t.Fatalf("classical_only unexpected result: version=%#x srvErr=%v cliErr=%v", state.Version, srvErr, cliErr)
			}

			state, srvErr, cliErr = runProbe(ctor.dial, false, &tls.Config{ // #nosec G402 -- verify TLS 1.2 server is refused
				Certificates: []tls.Certificate{srvPair},
				ClientCAs:    caPool,
				ClientAuth:   tls.RequireAndVerifyClientCert,
				MinVersion:   tls.VersionTLS12,
				MaxVersion:   tls.VersionTLS12,
			})
			if srvErr == nil || state.Version != 0 || cliErr == nil {
				t.Fatalf("tls12_only unexpected result: version=%#x srvErr=%v cliErr=%v", state.Version, srvErr, cliErr)
			}

			state, srvErr, cliErr = runProbe(ctor.dial, true, nil)
			if srvErr != nil || state.Version != 0 || cliErr == nil {
				t.Fatalf("plaintext_refused unexpected result: version=%#x srvErr=%v cliErr=%v", state.Version, srvErr, cliErr)
			}
		})
	}
}

// The RFC 7677 section 3 exchange: password "pencil" with its salt gives this
// verifier, and its ServerKey reproduces the RFC's server signature
// 6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4= for that exchange.
func TestSCRAMVerifierRFC7677(t *testing.T) {
	salt := []byte{0x5b, 0x6d, 0x99, 0x68, 0x9d, 0x12, 0x35, 0x8e, 0xec, 0xa0, 0x4b, 0x14, 0x12, 0x36, 0xfa, 0x81}
	got, err := scramVerifier("pencil", salt)
	if err != nil {
		t.Fatal(err)
	}
	const want = "SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$WG5d8oPm3OtcPnkdi4Uo7BkeZkBFzpcXkuLmtbsT4qY=:wfPLwcE6nTWhTAmQ7tl2KeoiWGPlZqQxSrmfPwDl2dU="
	if got != want {
		t.Fatalf("verifier = %q, want %q", got, want)
	}
}

// Every verifier gets a fresh 16-byte salt, so the same password never gives
// the same stored secret twice.
func TestSCRAMVerifierFreshSalt(t *testing.T) {
	a, err := newSCRAMVerifier("same-password")
	if err != nil {
		t.Fatal(err)
	}
	b, err := newSCRAMVerifier("same-password")
	if err != nil {
		t.Fatal(err)
	}
	saltOf := func(v string) string {
		parts := strings.Split(v, "$")
		if len(parts) != 3 || !strings.HasPrefix(parts[1], "4096:") || len(parts[1]) != len("4096:")+24 {
			t.Fatalf("verifier %q is not SCRAM-SHA-256$4096:<16-byte salt>$...", v)
		}
		return parts[1]
	}
	if saltOf(a) == saltOf(b) || a == b {
		t.Fatalf("two verifiers share a salt: %q and %q", a, b)
	}
}

// SASLprep the way PostgreSQL's src/common/saslprep.c does it: C.1.2 spaces
// become a space before B.1 is dropped, then NFKC; a prohibited, unassigned,
// bidi-breaking or invalid UTF-8 password is used as raw bytes.
func TestSASLprep(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"NFKC decomposed", "cafe\u0301", "caf\u00e9"},
		{"NFKC composed", "caf\u00e9", "caf\u00e9"},
		{"C.1.2 no-break space", "pass\u00a0word", "pass word"},
		{"U+200B is C.1.2 before B.1", "a\u200Bb", "a b"},
		{"B.1 soft hyphen", "pass\u00adword", "password"},
		{"C.3 private use", "\uE000", "\uE000"},
		{"C.2.1 control", "\x7f", "\x7f"},
		{"A.1 unassigned in Unicode 3.2", "\u0378", "\u0378"},
		{"invalid UTF-8", "\xff", "\xff"},
		{"bidi RTL mixed with LTR", "\u05D0a\u05D1", "\u05D0a\u05D1"},
		{"bidi RTL not last", "\u05D01", "\u05D01"},
		{"only B.1 maps to empty", "\u00ad", ""},
	} {
		if got := prepareSCRAMPassword(c.in); got != c.want {
			t.Errorf("%s: prepareSCRAMPassword(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	salt := make([]byte, 16)
	b1, err := scramVerifier("\u00ad", salt)
	if err != nil {
		t.Fatal(err)
	}
	if empty, err := scramVerifier("", salt); err != nil || b1 != empty {
		t.Errorf("only B.1: verifier = %q, want the empty-password verifier %q (%v)", b1, empty, err)
	}
}
