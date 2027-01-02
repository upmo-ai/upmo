//go:build integration

package identity_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	httpapi "github.com/upmo-ai/upmo/internal/identity/adapters/http"
	"github.com/upmo-ai/upmo/internal/identity/adapters/webauthn"
	"github.com/upmo-ai/upmo/internal/identity/domain"
	"github.com/upmo-ai/upmo/internal/platform/runjwt"
	"github.com/upmo-ai/upmo/internal/testutil/sealer"
	"github.com/upmo-ai/upmo/internal/testutil/workerkeys"
)

func TestConnectorGrants(t *testing.T) {
	owner, pool, ctx := upBoth(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := identity.Sessions(pool, time.Hour, 24*time.Hour)
	worker := workerkeys.Start(t, owner, sealer.Ring(t))
	passkeys, err := identity.Passkeys(pool, sealer.WorkerEmailOn(t, worker), sessions, "http://localhost:5173", "localhost", log)
	if err != nil {
		t.Fatal(err)
	}
	passkeys.Worker = worker.Auth(t)
	mux := http.NewServeMux()
	identity.MountAPITokens(mux, sessions, identity.APITokens(pool, log), log, nil, pool, nil)
	identity.MountConnectorGrants(mux, identity.ConnectorGrants(pool), passkeys)
	httpapi.Passkeys{Pass: passkeys}.Mount(mux)

	token, err := passkeys.Bootstrap(ctx, "ada@example.com", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	soft, err := webauthn.NewSoft()
	if err != nil {
		t.Fatal(err)
	}
	cookie := finishLink(t, mux, soft, token)
	passkeyStepUp(t, mux, soft, cookie, handleOf(t, ctx, pool))

	listed := call(mux, http.MethodGet, "/api/connector-grants", cookie, nil)
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), "[]") {
		t.Fatalf("empty list = %d %s", listed.Code, listed.Body.String())
	}

	saved := call(mux, http.MethodPut, "/api/connector-grants/github", cookie, []byte(`{"resource_scope":"these","resource_ids":["upmo-ai/upmo"],"changes":"allow"}`))
	if want := "{\"changes\":\"allow\",\"connector\":\"github\",\"resource_ids\":[\"upmo-ai/upmo\"],\"resource_scope\":\"these\",\"scope\":\"own\"}\n"; saved.Code != http.StatusOK || saved.Body.String() != want {
		t.Fatalf("put = %d %q, want 200 %q", saved.Code, saved.Body.String(), want)
	}

	again := call(mux, http.MethodGet, "/api/connector-grants", cookie, nil)
	if want := "[{\"changes\":\"allow\",\"connector\":\"github\",\"resource_ids\":[\"upmo-ai/upmo\"],\"resource_scope\":\"these\",\"scope\":\"own\"}]\n"; again.Code != http.StatusOK || again.Body.String() != want {
		t.Fatalf("list = %d %q, want 200 %q", again.Code, again.Body.String(), want)
	}

	grants := identity.ConnectorGrants(pool)
	userID := userByEmail(t, pool, ctx, "ada@example.com")
	uid, err := identity.ParseUserID(userID)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := grants.Decide(ctx, uid, "github", domain.ConnectorDelete, "upmo-ai/upmo")
	if err != nil || verdict != domain.ConnectorAsk {
		t.Fatalf("delete = %s %v", verdict, err)
	}
	verdict, err = grants.Decide(ctx, uid, "github", domain.ConnectorChange, "other")
	if err != nil || verdict != domain.ConnectorBlock {
		t.Fatalf("outside = %s %v", verdict, err)
	}
	// No slack row: every action is blocked.
	for _, action := range []domain.ConnectorAction{domain.ConnectorRead, domain.ConnectorChange, domain.ConnectorDelete} {
		verdict, err = grants.Decide(ctx, uid, "slack", action, "c")
		if err != nil || verdict != domain.ConnectorBlock {
			t.Fatalf("missing slack %s = %s %v, want block", action, verdict, err)
		}
	}

	bad := call(mux, http.MethodPut, "/api/connector-grants/GitHub", cookie, []byte(`{"resource_scope":"all"}`))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("slug = %d %s", bad.Code, bad.Body.String())
	}

	removed := call(mux, http.MethodDelete, "/api/connector-grants/github", cookie, nil)
	if removed.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", removed.Code, removed.Body.String())
	}

	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = 'k'
	}
	tokens, err := identity.NewRunTokens(runjwt.KeyPrefix+base64.RawStdEncoding.EncodeToString(raw), "")
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := tokens.Mint(identity.AudienceConnectors, uid, "33333333-3333-3333-3333-333333333333", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got, err := tokens.Verify(identity.AudienceConnectors, jwt, time.Now())
	if err != nil || got.User != uid.String() {
		t.Fatalf("jwt = %+v %v", got, err)
	}
}

const (
	grantAdded    = "{\"error\":\"connector already added\"}\n"
	grantNotAdded = "{\"error\":\"connector not added\"}\n"
)

// grantCall is call with one If-Match header per value; none sends no header.
func grantCall(mux http.Handler, method, path, session string, body []byte, ifMatch ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.9:1000"
	req.AddCookie(&http.Cookie{Name: httpapi.CookieName, Value: session})
	for _, value := range ifMatch {
		req.Header.Add("If-Match", value)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// storedGrant is a person's saved row for connector as the owner reads it,
// "scope [ids] changes", or "" for none.
func storedGrant(t *testing.T, ctx context.Context, owner *pgxpool.Pool, user domain.UserID, connector string) string {
	t.Helper()
	var out string
	if err := owner.QueryRow(ctx, `
		SELECT coalesce((SELECT resource_scope || ' ' || array_to_string(resource_ids, ',') || ' ' || changes
		FROM identity.connector_grants WHERE user_id = $1 AND connector = $2), '')`, user, connector).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConnectorGrantDisconnectBlocks(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	if saved := call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(grantBody)); saved.Code != http.StatusOK {
		t.Fatalf("put = %d %s", saved.Code, saved.Body.String())
	}
	if removed := call(r.mux, http.MethodDelete, "/api/connector-grants/github", r.cookie, nil); removed.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", removed.Code, removed.Body.String())
	}
	verdict, err := identity.ConnectorGrants(r.pool).Decide(r.ctx, r.ada, "github", domain.ConnectorRead, "upmo-ai/upmo")
	if err != nil || verdict != domain.ConnectorBlock {
		t.Fatalf("read after disconnect = %s %v, want block", verdict, err)
	}
}

// UPM-219 7.a: Decide answers the stored read rule; change follows the
// grant, delete asks, and out of scope blocks.
func TestConnectorGrantDecideHonorsReads(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	if saved := call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(grantBody)); saved.Code != http.StatusOK {
		t.Fatalf("put = %d %s", saved.Code, saved.Body.String())
	}
	grants := identity.ConnectorGrants(r.pool)
	decide := func(step string, action domain.ConnectorAction, resource string, want domain.ConnectorVerdict) {
		t.Helper()
		verdict, err := grants.Decide(r.ctx, r.ada, "github", action, resource)
		if err != nil || verdict != want {
			t.Fatalf("%s: %s %q = %s %v, want %s", step, action, resource, verdict, err, want)
		}
	}
	rules := func(body string) {
		t.Helper()
		if saved := call(r.mux, http.MethodPut, "/api/connectors/github/rules", r.cookie, []byte(body)); saved.Code != http.StatusOK {
			t.Fatalf("rules PUT %s = %d %s", body, saved.Code, saved.Body.String())
		}
	}
	rules(`{"read":"ask","change":"block"}`)
	decide("reads ask", domain.ConnectorRead, "upmo-ai/upmo", domain.ConnectorAsk)
	decide("reads ask", domain.ConnectorChange, "upmo-ai/upmo", domain.ConnectorBlock)
	decide("reads ask", domain.ConnectorDelete, "upmo-ai/upmo", domain.ConnectorAsk)
	rules(`{"read":"block"}`)
	decide("reads block", domain.ConnectorRead, "upmo-ai/upmo", domain.ConnectorBlock)
	rules(`{"read":"allow"}`)
	decide("reads allow", domain.ConnectorRead, "upmo-ai/upmo", domain.ConnectorAllow)
	decide("out of scope", domain.ConnectorRead, "other", domain.ConnectorBlock)
}

func TestConnectorGrantDecideCanceledCtxBlocks(t *testing.T) {
	_, pool, _ := upBoth(t)
	user, err := domain.ParseUserID("11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	verdict, err := identity.ConnectorGrants(pool).Decide(ctx, user, "github", domain.ConnectorRead, "")
	if err == nil || verdict != domain.ConnectorBlock {
		t.Fatalf("canceled decide = %q %v, want block and an error", verdict, err)
	}
}

func TestConnectorGrantCreateNeverOverwrites(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	if saved := call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(grantBody)); saved.Code != http.StatusOK {
		t.Fatalf("create = %d %s", saved.Code, saved.Body.String())
	}
	again := call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(`{"resource_scope":"all","resource_ids":[],"changes":"ask"}`))
	if again.Code != http.StatusConflict || again.Body.String() != grantAdded {
		t.Fatalf("second create = %d %q, want 409 %q", again.Code, again.Body.String(), grantAdded)
	}
	if got := r.grant(t, r.ada); got != "allow" {
		t.Fatalf("stored changes = %q, want allow", got)
	}
}

func TestConnectorGrantEdit(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	put := func(connector, body string, ifMatch ...string) *httptest.ResponseRecorder {
		return grantCall(r.mux, http.MethodPut, "/api/connector-grants/"+connector, r.cookie, []byte(body), ifMatch...)
	}
	if saved := put("github", grantBody); saved.Code != http.StatusOK {
		t.Fatalf("create = %d %s", saved.Code, saved.Body.String())
	}

	edited := put("github", `{"resource_scope":"all","resource_ids":[],"changes":"block"}`, "*")
	if want := "{\"changes\":\"block\",\"connector\":\"github\",\"resource_ids\":[],\"resource_scope\":\"all\",\"scope\":\"own\"}\n"; edited.Code != http.StatusOK || edited.Body.String() != want {
		t.Fatalf("edit = %d %q, want 200 %q", edited.Code, edited.Body.String(), want)
	}
	if got := storedGrant(t, r.ctx, r.owner, r.ada, "github"); got != "all  block" {
		t.Fatalf("stored after edit = %q, want all  block", got)
	}

	if missing := put("slack", grantBody, "*"); missing.Code != http.StatusPreconditionFailed || missing.Body.String() != grantNotAdded {
		t.Fatalf("edit of a missing slack = %d %q, want 412 %q", missing.Code, missing.Body.String(), grantNotAdded)
	}
	if got := storedGrant(t, r.ctx, r.owner, r.ada, "slack"); got != "" {
		t.Fatalf("slack after a refused edit = %q, want none", got)
	}

	for name, tags := range map[string][]string{
		"a tag":        {`"abc"`},
		"an empty tag": {""},
		"two stars":    {"*", "*"},
		"a star list":  {`*, "x"`},
	} {
		if rec := put("github", grantBody, tags...); rec.Code != http.StatusPreconditionFailed || rec.Body.String() != grantNotAdded {
			t.Fatalf("If-Match %s = %d %q, want 412 %q", name, rec.Code, rec.Body.String(), grantNotAdded)
		}
		if got := storedGrant(t, r.ctx, r.owner, r.ada, "github"); got != "all  block" {
			t.Fatalf("stored after If-Match %s = %q, want all  block", name, got)
		}
	}

	if removed := call(r.mux, http.MethodDelete, "/api/connector-grants/github", r.cookie, nil); removed.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", removed.Code, removed.Body.String())
	}
	if back := put("github", grantBody, "*"); back.Code != http.StatusPreconditionFailed || back.Body.String() != grantNotAdded {
		t.Fatalf("edit after disconnect = %d %q, want 412 %q", back.Code, back.Body.String(), grantNotAdded)
	}
	if got := storedGrant(t, r.ctx, r.owner, r.ada, "github"); got != "" {
		t.Fatalf("github after an edit of a disconnected grant = %q, want none", got)
	}
}

func TestConnectorGrantConcurrentCreate(t *testing.T) {
	r := newStepUpRig(t)
	r.stepUp(t)
	start := make(chan struct{})
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			codes <- call(r.mux, http.MethodPut, "/api/connector-grants/github", r.cookie, []byte(grantBody)).Code
		})
	}
	close(start)
	wg.Wait()
	close(codes)
	var got []int
	for code := range codes {
		got = append(got, code)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{http.StatusOK, http.StatusConflict}) {
		t.Fatalf("concurrent creates = %v, want [200 409]", got)
	}
	var rows int
	if err := r.owner.QueryRow(r.ctx, `SELECT count(*) FROM identity.connector_grants WHERE user_id = $1`, r.ada).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("rows after concurrent creates = %d, want 1", rows)
	}
}
