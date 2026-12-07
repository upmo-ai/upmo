package convert_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/knowledge/adapters/convert"
	"github.com/upmo-ai/upmo/internal/knowledge/app"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/servicetls"
)

// TestOpenSidecarSignsForMarkitdown runs brain's sidecar client against a
// listener that verifies the markitdown v2 bearer over the body it gets.
func TestOpenSidecarSignsForMarkitdown(t *testing.T) {
	secret := svcsig.KeyPrefix + "markitdown_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'d'}, 32))
	key, err := svcsig.ParseAudienceKey(secret, svcsig.AudienceMarkitdown)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	h, err := svcsig.Handler([][]byte{key}, svcsig.AudienceMarkitdown, 32<<20, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"markdown":"# doc"}`))
	}))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	sidecar, err := convert.OpenSidecar(srv.URL, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	md, err := sidecar.ToMarkdown(context.Background(), "application/pdf", []byte("%PDF-1.7"))
	if err != nil || md != "# doc" || string(got) != "%PDF-1.7" {
		t.Fatalf("markdown = %q %v, body = %q", md, err, got)
	}
	if _, err := convert.OpenSidecar(srv.URL, svcsig.KeyPrefix+"gateway_"+base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'d'}, 32)), true, ""); err == nil {
		t.Fatal("opened the sidecar with a gateway key")
	}
}

// TestSidecarWithoutClientRefuses pins that a Sidecar not built by
// OpenSidecar never sends the document over a default client.
func TestSidecarWithoutClientRefuses(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"markdown":"# leaked"}`))
	}))
	t.Cleanup(srv.Close)
	bare := &convert.Sidecar{BaseURL: srv.URL}
	md, err := bare.ToMarkdown(context.Background(), "application/pdf", []byte("%PDF-1.7"))
	if !errors.Is(err, app.ErrConvert) || md != "" || calls != 0 {
		t.Fatalf("bare sidecar = %q, %v, handler count %d; want ErrConvert and 0", md, err, calls)
	}
}

// openSidecar builds the sidecar the way brain does, for a plaintext test
// listener in development.
func openSidecar(t *testing.T, url string) *convert.Sidecar {
	t.Helper()
	secret := svcsig.KeyPrefix + "markitdown_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'d'}, 32))
	sidecar, err := convert.OpenSidecar(url, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	return sidecar
}

func TestClientSkipsSidecarForMarkdown(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls++
	}))
	t.Cleanup(srv.Close)
	c := convert.Client{Sidecar: openSidecar(t, srv.URL)}
	got, err := c.ToMarkdown(context.Background(), "text/markdown", []byte("hello"))
	if err != nil || got != "hello" || calls != 0 {
		t.Fatalf("got %q err %v calls %d", got, err, calls)
	}
}

func TestClientCallsSidecarForPDF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/convert" || r.Header.Get("X-Mimetype") != "application/pdf" {
			t.Fatalf("path %s mime %s", r.URL.Path, r.Header.Get("X-Mimetype"))
		}
		_, _ = w.Write([]byte(`{"markdown":"From PDF"}`))
	}))
	t.Cleanup(srv.Close)
	c := convert.Client{Sidecar: openSidecar(t, srv.URL)}
	got, err := c.ToMarkdown(context.Background(), "application/pdf", []byte("%PDF"))
	if err != nil || got != "From PDF" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestClientFailsWhenSidecarDown(t *testing.T) {
	c := convert.Client{Sidecar: openSidecar(t, "http://127.0.0.1:1")}
	_, err := c.ToMarkdown(context.Background(), "application/pdf", []byte("%PDF"))
	if !errors.Is(err, app.ErrConvert) {
		t.Fatalf("err %v", err)
	}
}

func TestClientFailsWithoutSidecar(t *testing.T) {
	_, err := (convert.Client{}).ToMarkdown(context.Background(), "application/pdf", []byte("%PDF"))
	if !errors.Is(err, app.ErrConvert) {
		t.Fatalf("err %v", err)
	}
}

// TestMarkitdownServiceTLS runs the sidecar against real TLS listeners: only
// a certificate for the URL host from UPMO_TLS_CA_FILE reaches the handler.
func TestMarkitdownServiceTLS(t *testing.T) {
	secret := svcsig.KeyPrefix + "markitdown_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{'d'}, 32))
	key, err := svcsig.ParseAudienceKey(secret, svcsig.AudienceMarkitdown)
	if err != nil {
		t.Fatal(err)
	}
	ca1, ca2 := servicetls.NewCA(t), servicetls.NewCA(t)
	for _, tc := range []struct {
		name    string
		cert    tls.Certificate
		wantErr string
	}{
		{"trusted", ca1.Leaf(t, "localhost"), ""},
		{"other CA", ca2.Leaf(t, "localhost"), "not trusted by UPMO_TLS_CA_FILE"},
		{"wrong name", ca1.Leaf(t, "other"), "not trusted by UPMO_TLS_CA_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := svcsig.Handler([][]byte{key}, svcsig.AudienceMarkitdown, 32<<20, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"markdown":"# known"}`))
			}))
			if err != nil {
				t.Fatal(err)
			}
			url, handled := servicetls.Serve(t, tc.cert, h)
			sidecar, err := convert.OpenSidecar(url, secret, false, ca1.File)
			if err != nil {
				t.Fatal(err)
			}
			got, err := sidecar.ToMarkdown(t.Context(), "application/pdf", []byte("%PDF-1.7"))
			if tc.wantErr == "" {
				if err != nil || got != "# known" || handled.Load() != 1 {
					t.Fatalf("call = %q, %v, handler count %d", got, err, handled.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || handled.Load() != 0 {
				t.Fatalf("call err = %v, handler count %d, want %q before the handler", err, handled.Load(), tc.wantErr)
			}
		})
	}

	// A redirect is never followed: not to another origin, whose listener
	// never sees the signed request, and not on the service itself.
	for _, name := range []string{"redirect to http", "redirect same origin"} {
		t.Run(name, func(t *testing.T) {
			plain, reached := servicetls.Plain(t)
			target := "/moved"
			if name == "redirect to http" {
				target = plain + "/elsewhere"
			}
			url, handled := servicetls.Serve(t, ca1.Leaf(t, "localhost"), http.RedirectHandler(target, http.StatusTemporaryRedirect))
			client, err := convert.OpenSidecar(url, secret, false, ca1.File)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ToMarkdown(t.Context(), "application/pdf", []byte("%PDF-1.7"))
			if err == nil || handled.Load() != 1 || reached.Load() != 0 {
				t.Fatalf("call err = %v, handler count %d, redirect target count %d; want an error, 1 and 0", err, handled.Load(), reached.Load())
			}
		})
	}
}
