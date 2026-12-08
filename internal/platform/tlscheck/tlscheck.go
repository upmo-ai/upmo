// Package tlscheck decides which targets may be reached without TLS: loopback
// hosts and single DNS labels (the Compose service names). Every other host
// refuses to load unless the connection is TLS with a verified certificate.
// No setting turns this off.
package tlscheck

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// errCAFile is the one refusal every missing or unusable UPMO_TLS_CA_FILE
// becomes, so a dial that needs a CA fails closed with a name the operator
// can act on.
var errCAFile = errors.New("tlscheck: UPMO_TLS_CA_FILE must name a readable PEM CA file")

// dnsLabel is one DNS label: letters, digits and hyphens, nothing else. A
// colon (any IPv6 literal) or a dot never matches.
var dnsLabel = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// ExemptHost reports whether host may be reached in plaintext: loopback
// (localhost, 127.0.0.1, ::1, in brackets or with a trailing dot) or one DNS
// label. Anything else — a dotted name, another IPv4 address, any non-loopback
// IPv6 literal — requires TLS, postgres.default.svc included.
func ExemptHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	switch h {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return dnsLabel.MatchString(h)
}

// PlaintextAllowed reports whether host may be reached without TLS in the
// given environment: development keeps the loopback and single-label
// exemption. Production never allows plaintext, not even on one label.
func PlaintextAllowed(development bool, host string) bool {
	return development && ExemptHost(host)
}

// RootCAs returns a new pool holding only the PEM certificates in path, never
// the system roots. An empty path, an unreadable file or a file with no PEM
// certificate fails closed.
func RootCAs(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, errCAFile
	}
	pem, err := os.ReadFile(path) // #nosec G304 -- path is UPMO_TLS_CA_FILE, the operator's own CA bundle
	if err != nil {
		return nil, errCAFile
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errCAFile
	}
	return pool, nil
}

// errPublicCA is the one refusal a CA file that must hold only public
// certificates gets, whatever is wrong with it.
var errPublicCA = errors.New("tlscheck: UPMO_TLS_CA_FILE must name a readable PEM file of public certificates only")

// PublicCABytes returns the bytes of the CA file at path when the file holds
// one or more PEM CERTIFICATE blocks and nothing else but whitespace. Those
// bytes are copied into sandboxes, so a private key or any other text beside
// the certificates fails closed rather than leave the host.
func PublicCABytes(path string) ([]byte, error) {
	if path == "" {
		return nil, errPublicCA
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- path is UPMO_TLS_CA_FILE, the operator's own CA bundle
	if err != nil {
		return nil, errPublicCA
	}
	rest := trimBlankLines(raw)
	if len(rest) == 0 {
		return nil, errPublicCA
	}
	certs := 0
	for len(rest) > 0 {
		// Parse each certificate block up to its own END marker so pem.Decode
		// never skips an unclosed or malformed block between valid certs.
		const beginCert = "-----BEGIN CERTIFICATE-----"
		const endCert = "-----END CERTIFICATE-----"
		if !bytes.HasPrefix(rest, []byte(beginCert)) {
			return nil, errPublicCA
		}
		endIdx := bytes.Index(rest, []byte(endCert))
		if endIdx < 0 {
			return nil, errPublicCA
		}
		afterEnd := endIdx + len(endCert)
		if afterEnd < len(rest) && rest[afterEnd] != '\n' && (rest[afterEnd] != '\r' || afterEnd+1 >= len(rest) || rest[afterEnd+1] != '\n') {
			return nil, errPublicCA
		}
		chunk := rest[:afterEnd]
		if bytes.Count(chunk, []byte("-----BEGIN ")) != 1 {
			return nil, errPublicCA
		}
		block, rem := pem.Decode(chunk)
		if block == nil || len(bytes.TrimSpace(rem)) != 0 || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, errPublicCA
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, errPublicCA
		}
		certs++
		rest = trimBlankLines(rest[afterEnd:])
	}
	dec := raw
	decoded := 0
	for {
		b, next := pem.Decode(dec)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" || len(b.Headers) != 0 {
			return nil, errPublicCA
		}
		decoded++
		dec = next
	}
	if decoded != certs || len(bytes.TrimSpace(dec)) != 0 {
		return nil, errPublicCA
	}
	return raw, nil
}

// trimBlankLines drops leading and trailing whitespace-only lines without
// stripping indentation from any line that contains non-whitespace bytes.
func trimBlankLines(b []byte) []byte {
	for len(b) > 0 {
		nl := bytes.IndexByte(b, '\n')
		var line []byte
		if nl < 0 {
			line = b
		} else {
			line = b[:nl]
		}
		if len(bytes.TrimSpace(line)) != 0 {
			break
		}
		if nl < 0 {
			return nil
		}
		b = b[nl+1:]
	}
	for len(b) > 0 {
		nl := bytes.LastIndexByte(b, '\n')
		if nl < 0 {
			if len(bytes.TrimSpace(b)) == 0 {
				return nil
			}
			break
		}
		if len(bytes.TrimSpace(b[nl+1:])) != 0 {
			break
		}
		prevNL := bytes.LastIndexByte(b[:nl], '\n')
		if len(bytes.TrimSpace(b[prevNL+1:nl])) != 0 {
			b = b[:nl+1]
			break
		}
		b = b[:prevNL+1]
	}
	return b
}

// ServiceTransport builds the isolated TLS transport used for calls between
// Upmo services. Production service certificates must chain to the configured
// CA file; a CA file that is named must load in every environment. No system
// roots or proxy are inherited, and the transport sends only to rawURL's
// scheme and host.
func ServiceTransport(rawURL, name string, development bool, caFile string) (http.RoundTripper, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("config: %s must be https", name)
	}
	if u.Scheme == "http" && !PlaintextAllowed(development, u.Hostname()) {
		return nil, fmt.Errorf("config: %s must be https", name)
	}
	caFile = strings.TrimSpace(caFile)
	var roots *x509.CertPool
	if caFile != "" || (u.Scheme == "https" && !development) {
		if roots, err = RootCAs(caFile); err != nil {
			return nil, err
		}
	}
	// A fresh transport, never a clone of http.DefaultTransport: a host that
	// embeds brain and swaps the global transport or its TLS dialer cannot
	// replace the CA pool or the TLS minimum. The limits are net/http's defaults.
	base := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}},
	}
	return serviceRoundTripper{base: base, scheme: u.Scheme, host: u.Host}, nil
}

// serviceRoundTripper sends only to the scheme and host it was built for, so
// a redirect elsewhere never carries a signed request or its body.
// NoRedirect is the CheckRedirect of every service client: a redirect is
// returned as the response, never followed.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

type serviceRoundTripper struct {
	base         *http.Transport
	scheme, host string
}

func (t serviceRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.scheme || !strings.EqualFold(req.URL.Host, t.host) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("service: request to %s://%s refused, the service is %s://%s", req.URL.Scheme, req.URL.Host, t.scheme, t.host)
	}
	res, err := t.base.RoundTrip(req)
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return nil, fmt.Errorf("service: certificate is not trusted by UPMO_TLS_CA_FILE: %w", err)
	}
	return res, err
}

// PostgresURL refuses a Postgres connection string unless every target pgx
// would dial is allowed. pgx itself parses the string — keyword DSN quirks,
// the host= parameter, comma lists, the PG* environment and the service file —
// so the hosts checked are the hosts pgx resolves at connect time, and a
// string pgx cannot parse (or a CA or key file it cannot read) fails closed.
// The dial targets are the main config and each fallback; a host that starts
// with / is a Unix socket directory pgx never wraps in TLS, so production
// refuses it and development allows it.
//
// In development an exempt host (loopback, one DNS label) may use any TLS
// state. Every other host, and in production every host, must land on
// sslmode verify-full, which is exactly the tls.Config with TLS on, the
// certificate verified and the server name checked; require and verify-ca
// skip the name check, prefer and allow keep a plaintext fallback, and
// disable has no TLS at all. Production also needs the private CA in
// sslrootcert and the client certificate in sslcert and sslkey, so the
// database checks who is connecting as well as the password. envName names
// the environment variable in the error.
func PostgresURL(envName, dsn string, development bool) error {
	config, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("config: %s must be a Postgres URL", envName)
	}
	clientCert := clientCertNamed(dsn)
	if err := checkDialTarget(envName, config.Host, config.TLSConfig, development, clientCert); err != nil {
		return err
	}
	for _, fallback := range config.Fallbacks {
		if err := checkDialTarget(envName, fallback.Host, fallback.TLSConfig, development, clientCert); err != nil {
			return err
		}
	}
	return nil
}

// keywordSetting finds one key=value pair in a keyword DSN.
func keywordSetting(dsn, key string) string {
	m := regexp.MustCompile(`(?:^|\s)` + key + `\s*=\s*('[^']*'|\S+)`).FindStringSubmatch(dsn)
	if m == nil {
		return ""
	}
	return strings.Trim(m[1], "'")
}

// clientCertNamed reports whether the string, or PGSSLCERT and PGSSLKEY,
// name a client certificate and key. pgx loads them while parsing but keeps
// them private, so the names are read here; pgx has already refused a pair
// that does not load. A certificate only a service file names is not seen,
// which refuses it in production rather than accept a missing one.
func clientCertNamed(dsn string) bool {
	var cert, key string
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		if u, err := url.Parse(dsn); err == nil {
			cert, key = u.Query().Get("sslcert"), u.Query().Get("sslkey")
		}
	} else {
		cert, key = keywordSetting(dsn, "sslcert"), keywordSetting(dsn, "sslkey")
	}
	if cert == "" {
		cert = os.Getenv("PGSSLCERT")
	}
	if key == "" {
		key = os.Getenv("PGSSLKEY")
	}
	return cert != "" && key != ""
}

// checkDialTarget applies the rule to one host pgx may dial.
func checkDialTarget(envName, host string, tlsConfig *tls.Config, development, clientCert bool) error {
	if strings.HasPrefix(host, "/") {
		// Postgres has no TLS over a Unix socket.
		if development {
			return nil
		}
		return fmt.Errorf("config: %s must not use a Unix socket in production", envName)
	}
	if PlaintextAllowed(development, host) {
		return nil
	}
	if tlsConfig == nil || tlsConfig.InsecureSkipVerify || tlsConfig.ServerName != host {
		if development {
			return fmt.Errorf("config: %s must use sslmode=verify-full unless the host is loopback or one DNS label", envName)
		}
		return fmt.Errorf("config: %s must use sslmode=verify-full in production", envName)
	}
	if development {
		return nil
	}
	if tlsConfig.RootCAs == nil {
		return fmt.Errorf("config: %s must name the database CA in sslrootcert in production", envName)
	}
	if !clientCert {
		return fmt.Errorf("config: %s must name a client certificate in sslcert and sslkey in production", envName)
	}
	return nil
}
