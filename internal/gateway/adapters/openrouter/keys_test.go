package openrouter

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOpenRouterNewKeysUsesProductionClient(t *testing.T) {
	keys := NewKeys()
	if keys.Client.Timeout != 10*time.Second {
		t.Fatalf("Timeout = %s, want 10s", keys.Client.Timeout)
	}
	if keys.Client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil")
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Client.CheckRedirect(req, []*http.Request{req}); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v, want ErrUseLastResponse", err)
	}
	if keys.Client.Transport == nil || keys.Client.Transport == http.DefaultTransport {
		t.Fatal("Transport is the default transport")
	}

	var endpoint string
	keys.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		endpoint = req.URL.String()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"key":"or-test-key-not-real"}`)), Header: make(http.Header)}, nil
	})
	if _, err := keys.Exchange(context.Background(), "code", "verifier"); err != nil {
		t.Fatalf("Exchange = %v", err)
	}
	if endpoint != keysURL {
		t.Fatalf("empty URL endpoint = %q, want %q", endpoint, keysURL)
	}
}
