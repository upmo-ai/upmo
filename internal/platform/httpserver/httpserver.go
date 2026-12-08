// Package httpserver builds the HTTP server with fixed timeouts, health
// handlers and graceful shutdown.
package httpserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/buildinfo"
)

// ClientIP returns the client address, trusting forwarded hops only from a
// configured proxy.
func ClientIP(remote, forwarded string, trusted []*net.IPNet) string {
	host := hostOnly(remote)
	ip := net.ParseIP(host)
	if ip == nil || !trustedIP(ip, trusted) {
		return host
	}
	for hops := strings.Split(forwarded, ","); len(hops) > 0; hops = hops[:len(hops)-1] {
		hop := hostOnly(strings.TrimSpace(hops[len(hops)-1]))
		parsed := net.ParseIP(hop)
		if parsed != nil && !trustedIP(parsed, trusted) {
			return hop
		}
	}
	return host
}

func hostOnly(value string) string {
	if host, _, err := net.SplitHostPort(value); err == nil {
		return host
	}
	return value
}

func trustedIP(ip net.IP, trusted []*net.IPNet) bool {
	for _, network := range trusted {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// New returns an http.Server on addr with conservative timeouts. Every route
// sits behind the cross-origin guard.
func New(addr string, h http.Handler) *http.Server {
	return newServer(addr, Protect(h))
}

// NewGuarded is New for a handler that already carries its cross-origin guard
// inside, the way brain wraps Protect with the audit middleware so a refused
// request is still recorded.
func NewGuarded(addr string, h http.Handler) *http.Server {
	return newServer(addr, h)
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// Protect rejects cross-origin POST, PUT, PATCH and DELETE.
func Protect(h http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(h)
}

type readyResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
}

// Health registers /healthz and /readyz on mux. ready is the readiness check;
// a nil check reports ready.
func Health(mux *http.ServeMux, ready func(context.Context) error) {
	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		info := buildinfo.Info()
		w.Header().Set("X-Upmo-Version", info.Version)
		w.Header().Set("X-Upmo-Commit", info.Commit)
		w.Header().Add("Vary", "Accept")
		if ready != nil {
			if err := ready(r.Context()); err != nil {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") {
			WriteJSON(w, http.StatusOK, readyResponse{
				Status:    "ok",
				Version:   info.Version,
				Commit:    info.Commit,
				BuildTime: info.BuildTime,
			})
			return
		}
		writeOK(w)
	})
}

// Version registers GET /version and GET /api/version on mux. schemas may be
// nil when the service has no schema version source.
func Version(mux *http.ServeMux, schemas func(context.Context) (map[string]int64, error)) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		versions := map[string]int64{}
		if schemas != nil {
			loaded, err := schemas(r.Context())
			if err != nil {
				Fail(w, nil, "unavailable", http.StatusServiceUnavailable)
				return
			}
			if loaded != nil {
				versions = loaded
			}
		}
		info := buildinfo.Info()
		WriteJSON(w, http.StatusOK, buildinfo.Response{
			Version:        info.Version,
			Commit:         info.Commit,
			BuildTime:      info.BuildTime,
			SchemaVersions: versions,
		})
	}
	mux.HandleFunc("GET /version", handler)
	mux.HandleFunc("GET /api/version", handler)
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	writeOK(w)
}

func writeOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// WriteJSON writes body encoded as JSON with the given status code.
func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// NoContent writes status 204 No Content.
func NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// Fail writes a plain text error and logs err when log is non-nil.
func Fail(w http.ResponseWriter, log *slog.Logger, msg string, status int, err ...error) {
	if log != nil && len(err) > 0 && err[0] != nil {
		log.Error(msg, "err", err[0])
	}
	http.Error(w, msg, status)
}

// LoadTLSConfig loads the certificate and key for TLS 1.3 with hybrid
// post-quantum key exchange (X25519MLKEM768). Both empty returns nil, nil
// unless required.
func LoadTLSConfig(certFile, keyFile string, required bool) (*tls.Config, error) {
	certFile, keyFile = strings.TrimSpace(certFile), strings.TrimSpace(keyFile)
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE must be set together")
	}
	if certFile == "" {
		if required {
			return nil, errors.New("httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE are required in production")
		}
		return nil, nil
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("httpserver: UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE: %w", err)
	}
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{pair},
	}, nil
}

// ConfigureTLS loads the certificate and key srv serves with TLS 1.3 and
// hybrid post-quantum key exchange (X25519MLKEM768). Both empty leaves srv on
// plain HTTP, unless required.
func ConfigureTLS(srv *http.Server, certFile, keyFile string, required bool) error {
	cfg, err := LoadTLSConfig(certFile, keyFile, required)
	if err != nil {
		return err
	}
	srv.TLSConfig = cfg
	return nil
}

// LoadProxyTLSConfig is LoadTLSConfig for the sandbox egress proxy: TLS 1.3
// over HTTP/1.1 only, preferring X25519MLKEM768 with X25519 and P-256 as
// fallbacks for the tools in a sandbox that have no post-quantum group.
func LoadProxyTLSConfig(certFile, keyFile string, required bool) (*tls.Config, error) {
	cfg, err := LoadTLSConfig(certFile, keyFile, required)
	if cfg == nil || err != nil {
		return nil, err
	}
	cfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256}
	cfg.NextProtos = []string{"http/1.1"}
	return cfg, nil
}

// ConfigureProxyTLS loads the proxy certificate and key into srv. With TLS on,
// HTTP/2 is turned off so every connection stays HTTP/1.1 and CONNECT can
// hijack it.
func ConfigureProxyTLS(srv *http.Server, certFile, keyFile string, required bool) error {
	cfg, err := LoadProxyTLSConfig(certFile, keyFile, required)
	if err != nil {
		return err
	}
	srv.TLSConfig = cfg
	if cfg != nil {
		// A non-nil empty map stops ServeTLS from adding h2.
		srv.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	}
	return nil
}

// Run serves srv until ctx is canceled, then shuts down within timeout.
func Run(ctx context.Context, srv *http.Server, timeout time.Duration, log *slog.Logger) error {
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		info := buildinfo.Info()
		if srv.TLSConfig != nil {
			log.Info("http server listening", "addr", ln.Addr().String(), "version", info.Version, "commit", info.Commit, "tls", true)
			errc <- srv.ServeTLS(ln, "", "")
			return
		}
		log.Info("http server listening", "addr", ln.Addr().String(), "version", info.Version, "commit", info.Commit)
		errc <- srv.Serve(ln)
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	log.Info("http server shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
