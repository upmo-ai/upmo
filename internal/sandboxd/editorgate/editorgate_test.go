package editorgate

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/platform/editorjwt"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/runtime"
)

// TestGateUpstreamDialFailureReturns502 ensures a proxy dial failure to a
// recreated or unlistening editor returns 502 Bad Gateway, never an empty 200.
func TestGateUpstreamDialFailureReturns502(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	closed, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	task := uuid.NewString()
	book := &fakeBook{route: Route{Upstream: closed, ConnToken: "x", TaskID: task}}
	rec := serveGate(t, book, task)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %q; want 502", rec.Code, rec.Body.String())
	}
}

type fakeBook struct {
	route     Route
	routeErr  error
	touchErr  error
	touchCall int
	// touched, when set, is the route once TouchEditor has run, the way a
	// recreated editor comes back on a new address.
	touched *Route
}

func (f *fakeBook) EditorRoute(context.Context, string) (Route, error) {
	if f.touched != nil && f.touchCall > 0 {
		return *f.touched, f.routeErr
	}
	return f.route, f.routeErr
}

func (f *fakeBook) TouchEditor(context.Context, string) error {
	f.touchCall++
	return f.touchErr
}

func testKeys(t *testing.T) editorjwt.Keys {
	t.Helper()
	keys, err := editorjwt.ParseKeys(editorjwt.KeyPrefix+base64.RawStdEncoding.EncodeToString(bytes32('e')), "")
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func signEditor(t *testing.T, keys editorjwt.Keys, user, task, session string, now time.Time) string {
	t.Helper()
	tok, err := keys.Sign(user, task, session, now)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestGateProxiesValidJWT(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tkn") != "opaque" {
			t.Fatalf("tkn = %q", r.URL.Query().Get("tkn"))
		}
		if r.Header.Get("Authorization") != "" {
			t.Fatal("authorization forwarded")
		}
		if r.URL.Path != "/ws" || r.Host != "example.com" {
			t.Fatalf("path = %q host = %q", r.URL.Path, r.Host)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer up.Close()
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	keys := testKeys(t)
	now := time.Unix(1_700_000_000, 0)
	user := uuid.NewString()
	task := uuid.NewString()
	session := uuid.NewString()
	book := &fakeBook{route: Route{Upstream: u, ConnToken: "opaque", TaskID: task}}
	token := signEditor(t, keys, user, task, session, now)
	req := httptest.NewRequest(http.MethodGet, "/e/sandbox-1/ws", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	Handler{Book: book, Keys: keys, Now: func() time.Time { return now }}.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("status = %d body = %q", rec.Code, rec.Body.String())
	}
	if book.touchCall != 1 {
		t.Fatalf("touch calls = %d", book.touchCall)
	}
}

func TestGateUnauthorized(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:9")
	book := &fakeBook{route: Route{Upstream: u, ConnToken: "x"}}
	keys := testKeys(t)
	now := time.Unix(1_700_000_000, 0)
	user := uuid.NewString()
	task := uuid.NewString()
	session := uuid.NewString()
	token := signEditor(t, keys, user, task, session, now)
	cases := []struct {
		name string
		req  *http.Request
	}{
		{"missing", httptest.NewRequest(http.MethodGet, "/e/sandbox-1/", nil)},
		{"bad", httptest.NewRequest(http.MethodGet, "/e/sandbox-1/?token=nope", nil)},
		{"expired", func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/e/sandbox-1/", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			return r
		}()},
	}
	h := Handler{Book: book, Keys: keys, Now: func() time.Time { return now.Add(runtime.EditorIdle + time.Minute) }}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, c.req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d", rec.Code)
			}
		})
	}
}

func TestGateTaskMismatch(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:9")
	book := &fakeBook{route: Route{Upstream: u, ConnToken: "x", TaskID: uuid.NewString()}}
	keys := testKeys(t)
	now := time.Unix(1_700_000_000, 0)
	task := uuid.NewString()
	token := signEditor(t, keys, uuid.NewString(), task, uuid.NewString(), now)
	req := httptest.NewRequest(http.MethodGet, "/e/sb/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	Handler{Book: book, Keys: keys, Now: func() time.Time { return now }}.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rec.Code)
	}
}

// countingUpstream is an editor upstream that counts the requests it gets.
func countingUpstream(t *testing.T, body string) (*url.URL, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u, &hits
}

// serveGate sends one request for sandbox sb with a token for task through
// the gate.
func serveGate(t *testing.T, book Book, task string) *httptest.ResponseRecorder {
	t.Helper()
	keys := testKeys(t)
	now := time.Unix(1_700_000_000, 0)
	req := httptest.NewRequest(http.MethodGet, "/e/sb/", nil)
	req.Header.Set("Authorization", "Bearer "+signEditor(t, keys, uuid.NewString(), task, uuid.NewString(), now))
	rec := httptest.NewRecorder()
	Handler{Book: book, Keys: keys, Now: func() time.Time { return now }}.ServeHTTP(rec, req)
	return rec
}

// TestGateUnauthorizedBeforeTouch refuses a token for another task, an
// editor with no task and a failed route lookup before the touch, so the
// editor is neither recreated nor reached.
func TestGateUnauthorizedBeforeTouch(t *testing.T) {
	u, hits := countingUpstream(t, "ok")
	task := uuid.NewString()
	for _, c := range []struct {
		name string
		book *fakeBook
		want int
	}{
		{"task mismatch", &fakeBook{route: Route{Upstream: u, ConnToken: "x", TaskID: uuid.NewString()}}, http.StatusUnauthorized},
		{"empty task", &fakeBook{route: Route{Upstream: u, ConnToken: "x"}}, http.StatusUnauthorized},
		{"lookup error", &fakeBook{route: Route{Upstream: u, ConnToken: "x", TaskID: task}, routeErr: errors.New("docker: inspect sandbox: engine down")}, http.StatusBadGateway},
		{"no editor", &fakeBook{routeErr: runtime.ErrNotFound}, http.StatusNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := hits.Load()
			rec := serveGate(t, c.book, task)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d", rec.Code, c.want)
			}
			if c.book.touchCall != 0 {
				t.Fatalf("touch calls = %d, want 0", c.book.touchCall)
			}
			if n := hits.Load() - before; n != 0 {
				t.Fatalf("upstream hits = %d, want 0", n)
			}
		})
	}
}

// TestGateTouchFailureReturns502 answers 502 and never proxies when the
// touch fails.
func TestGateTouchFailureReturns502(t *testing.T) {
	u, hits := countingUpstream(t, "ok")
	task := uuid.NewString()
	book := &fakeBook{route: Route{Upstream: u, ConnToken: "x", TaskID: task}, touchErr: errors.New("docker: copy editor token: no such file")}
	rec := serveGate(t, book, task)
	if rec.Code != http.StatusBadGateway || book.touchCall != 1 || hits.Load() != 0 {
		t.Fatalf("status = %d touches = %d upstream hits = %d; want 502, 1, 0", rec.Code, book.touchCall, hits.Load())
	}
}

// TestGateRefreshesRouteAfterTouch proxies to the address the touch left,
// not the one before it, and authorizes the task again on that route.
func TestGateRefreshesRouteAfterTouch(t *testing.T) {
	old, oldHits := countingUpstream(t, "old")
	fresh, freshHits := countingUpstream(t, "new")
	task := uuid.NewString()
	book := &fakeBook{route: Route{Upstream: old, ConnToken: "x", TaskID: task}, touched: &Route{Upstream: fresh, ConnToken: "x", TaskID: task}}
	rec := serveGate(t, book, task)
	if rec.Code != http.StatusOK || rec.Body.String() != "new" || oldHits.Load() != 0 || freshHits.Load() != 1 {
		t.Fatalf("status = %d body = %q old hits = %d new hits = %d; want 200 new 0 1", rec.Code, rec.Body.String(), oldHits.Load(), freshHits.Load())
	}

	for name, touched := range map[string]Route{
		"task changed": {Upstream: fresh, ConnToken: "x", TaskID: uuid.NewString()},
		"task gone":    {Upstream: fresh, ConnToken: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			before := freshHits.Load()
			book := &fakeBook{route: Route{Upstream: old, ConnToken: "x", TaskID: task}, touched: &touched}
			if rec := serveGate(t, book, task); rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			if n := freshHits.Load() - before; n != 0 || oldHits.Load() != 0 {
				t.Fatalf("upstream hits = %d old = %d, want 0", n, oldHits.Load())
			}
		})
	}
}

func TestPublicURL(t *testing.T) {
	if got := PublicURL("http://127.0.0.1:8084/", "abc"); got != "http://127.0.0.1:8084/e/abc/" {
		t.Fatalf("got %q", got)
	}
}

func TestValidateBaseURL(t *testing.T) {
	if _, err := ValidateBaseURL("https://x"); err == nil {
		t.Fatal("expected error")
	}
	got, err := ValidateBaseURL("")
	if err != nil || got != DefaultBaseURL {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestParsePathRedirect(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:9")
	book := &fakeBook{route: Route{Upstream: u, ConnToken: "x"}}
	keys := testKeys(t)
	now := time.Unix(1_700_000_000, 0)
	token := signEditor(t, keys, uuid.NewString(), uuid.NewString(), uuid.NewString(), now)
	req := httptest.NewRequest(http.MethodGet, "/e/sandbox-1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	Handler{Book: book, Keys: keys, Now: func() time.Time { return now }}.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("status = %d", rec.Code)
	}
}

// A token signed with a key derived from the retired service master does not
// open the gate, and the master itself is not an editor key.
func TestGateRefusesTheServiceMaster(t *testing.T) {
	master := svcsig.KeyPrefix + base64.RawStdEncoding.EncodeToString(bytes32('e'))
	if _, err := editorjwt.ParseKeys(master, ""); err == nil {
		t.Fatal("a service master was accepted as the editor key")
	}
}

func bytes32(b byte) []byte {
	out := make([]byte, 32)
	for i := range out {
		out[i] = b
	}
	return out
}
