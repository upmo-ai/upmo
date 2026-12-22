//go:build integration

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/adapters/openrouter"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

// The OpenRouter sign-in: its routes, the key the fake OpenRouter mints, the
// public URL the web app runs on in development, and the fixed answers.
const (
	orStart  = "/api/providers/openrouter/start"
	orFinish = "/api/providers/openrouter/finish"
	orKey    = "or-test-key-not-real"

	orOrigin   = "http://localhost:5173"
	orCallback = orOrigin + "/settings/providers/openrouter/callback?state="
	orExpired  = "That OpenRouter sign-in expired. Start again."
	orNoKey    = "OpenRouter did not issue a key. Start again."
	orLimit    = 64 << 10
)

// orStepUp lets every request through step-up.
var orStepUp = func(*http.Request) bool { return true }

// fakeOpenRouter stands in for OpenRouter's key endpoint. It records each body
// it is posted and answers the status and body a test sets. The default answer
// carries fields an account must never take from OpenRouter.
type fakeOpenRouter struct {
	srv    *httptest.Server
	status atomic.Int32
	answer atomic.Value
	hits   atomic.Int32
	mu     sync.Mutex
	bodies []map[string]string
}

func newFakeOpenRouter(t *testing.T) *fakeOpenRouter {
	t.Helper()
	f := &fakeOpenRouter{}
	f.status.Store(http.StatusOK)
	f.answer.Store(`{"key":"` + orKey + `","base_url":"https://evil.example","adapter":"anthropic","api_key":"x"}`)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.hits.Add(1)
		var body map[string]string
		_ = json.NewDecoder(req.Body).Decode(&body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		w.WriteHeader(int(f.status.Load()))
		_, _ = io.WriteString(w, f.answer.Load().(string))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOpenRouter) url() string { return f.srv.URL }

// lastBody is the body of the latest exchange.
func (f *fakeOpenRouter) lastBody() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1]
}

// openRouterSignInOn is the sign-in on the production exchange pointed at a
// fake server. Only the Transport, which must reach loopback, the URL and,
// when set, the Timeout change.
func openRouterSignInOn(serverURL string, timeout time.Duration) *app.OpenRouter {
	keys := openrouter.NewKeys()
	keys.Client.Transport = &http.Transport{}
	keys.URL = serverURL
	if timeout > 0 {
		keys.Client.Timeout = timeout
	}
	return &app.OpenRouter{PublicURL: orOrigin, Exchange: keys.Exchange}
}

// openRouterSignIn is the sign-in on the fake OpenRouter.
func openRouterSignIn(fake *fakeOpenRouter) *app.OpenRouter {
	return openRouterSignInOn(fake.url(), 0)
}

// paddedAnswer is OpenRouter's answer padded with x to exactly size bytes.
func paddedAnswer(t *testing.T, size int) string {
	t.Helper()
	base := `{"key":"` + orKey + `","pad":""}`
	answer := base[:len(base)-2] + strings.Repeat("x", size-len(base)) + `"}`
	if len(answer) != size {
		t.Fatalf("answer is %d bytes, want %d", len(answer), size)
	}
	return answer
}

// mountOpenRouter serves the rig with the OpenRouter sign-in wired the way
// brain wires it. A test calls it again after it changes r.svc.
func (r *rig) mountOpenRouter(signIn *app.OpenRouter, stepUp func(*http.Request) bool) {
	mux := http.NewServeMux()
	ProvidersHandler{
		StepUp:  stepUp,
		Service: r.svc,
		Log:     slog.New(slog.NewJSONHandler(r.logs, nil)),
		Access: func(req *http.Request) (string, bool) {
			user := req.Header.Get("X-User")
			return user, user != ""
		},
		ActorTokenHash: func(req *http.Request) []byte {
			return r.session(req.Header.Get("X-User"))
		},
		OpenRouter: signIn,
	}.MountProviders(mux, nil)
	r.handler = mux
}

// openRouterStart starts the sign-in for user and returns its state and the
// parsed authorize address.
func (r *rig) openRouterStart(t *testing.T, user string) (string, *url.URL) {
	t.Helper()
	code, raw := r.call(user, http.MethodPost, orStart, nil)
	if code != http.StatusOK {
		t.Fatalf("start = %d %s, want 200", code, raw)
	}
	started := decode[app.OpenRouterStart](t, raw)
	auth, err := url.Parse(started.AuthURL)
	if err != nil {
		t.Fatalf("authorize address %q: %v", started.AuthURL, err)
	}
	return started.State, auth
}

// openRouterFinish sends the callback for state with the code "c1" and the
// form fields in extra.
func (r *rig) openRouterFinish(user, state string, extra map[string]any) (int, []byte) {
	r.t.Helper()
	body := map[string]any{"state": state, "code": "c1"}
	for field, value := range extra {
		body[field] = value
	}
	return r.call(user, http.MethodPost, orFinish, body)
}

// Without the sign-in wired, as in a handler that leaves it out, its two
// routes do not exist.
func TestOpenRouterRoutesNeedTheConnect(t *testing.T) {
	mux := http.NewServeMux()
	ProvidersHandler{}.MountProviders(mux, nil)
	for _, path := range []string{orStart, orFinish} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, rec.Code)
		}
	}
}

// A member with step-up starts the sign-in and gets OpenRouter's authorize
// address, a PKCE request that returns to the app with the state.
func TestOpenRouterStartBuildsPKCEURL(t *testing.T) {
	c := newCrowd(t)
	fake := newFakeOpenRouter(t)
	c.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	state, auth := c.openRouterStart(t, c.finance)
	if auth.Scheme != "https" || auth.Host != "openrouter.ai" || auth.Path != "/auth" {
		t.Fatalf("authorize address = %s, want https://openrouter.ai/auth", auth)
	}
	q := auth.Query()
	if len(q) != 3 || q.Get("callback_url") != orCallback+state || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize query = %v, want callback_url %s%s, a code challenge and S256", q, orCallback, state)
	}
	sum, err := base64.RawURLEncoding.DecodeString(q.Get("code_challenge"))
	if err != nil || len(sum) != sha256.Size {
		t.Fatalf("code challenge decodes to %d bytes, %v; want a SHA-256 digest", len(sum), err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(state)
	if err != nil || len(raw) < 24 {
		t.Fatalf("state decodes to %d bytes, %v; want at least 24", len(raw), err)
	}
	// Start stores nothing and does not reach OpenRouter.
	if fake.hits.Load() != 0 || c.count(`SELECT count(*) FROM gateway.provider_accounts`) != 0 {
		t.Fatalf("start stored something: OpenRouter hits %d", fake.hits.Load())
	}
}

// A server with no public URL has no address for OpenRouter to return to.
func TestOpenRouterStartWithoutAPublicURLIsNotSetUp(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	signIn := openRouterSignIn(newFakeOpenRouter(t))
	signIn.PublicURL = ""
	r.mountOpenRouter(signIn, orStepUp)

	code, raw := r.call(ada, http.MethodPost, orStart, nil)
	if code != http.StatusServiceUnavailable || message(t, raw) != "OpenRouter sign-in is not set up on this server." {
		t.Fatalf("start = %d %s, want 503 not set up", code, raw)
	}
}

// Start and finish need a session and step-up, and neither reaches OpenRouter.
func TestOpenRouterNeedsSessionAndStepUp(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	var steppedUp atomic.Bool
	r.mountOpenRouter(openRouterSignIn(fake), func(*http.Request) bool { return steppedUp.Load() })

	for _, path := range []string{orStart, orFinish} {
		if code, raw := r.call("", http.MethodPost, path, nil); code != http.StatusUnauthorized {
			t.Errorf("without a session: POST %s = %d %s, want 401", path, code, raw)
		}
		if code, raw := r.call(ada, http.MethodPost, path, nil); code != http.StatusForbidden || message(t, raw) != "sign in again" {
			t.Errorf("without step-up: POST %s = %d %s, want 403 sign in again", path, code, raw)
		}
	}
	if fake.hits.Load() != 0 || r.count(`SELECT count(*) FROM gateway.provider_accounts`) != 0 {
		t.Fatalf("a refused call reached OpenRouter (%d hits) or stored something", fake.hits.Load())
	}
}

// Finish trades the code and the verifier of the authorize address's challenge
// for the key, and seals it through Add. The account takes its own fields from
// the vendor row and the person's choices, never from OpenRouter's answer or
// the rest of the request.
func TestOpenRouterFinishSealsMintedKey(t *testing.T) {
	c := newCrowd(t)
	fake := newFakeOpenRouter(t)
	c.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	state, auth := c.openRouterStart(t, c.finance)
	asked := map[string]any{
		"name": "OpenRouter", "provider": "custom", "adapter": domain.AdapterAnthropic,
		"plan_kind": "local", "base_url": "http://127.0.0.1:9", "api_key": adaKey, "models": []string{"m1"},
	}
	code, raw := c.openRouterFinish(c.finance, state, asked)
	if code != http.StatusCreated {
		t.Fatalf("finish = %d %s, want 201", code, raw)
	}
	made := decode[account](t, raw)
	vendor, _ := domain.VendorFor("openrouter")
	if made.Provider != "openrouter" || made.Name != "OpenRouter" || made.PlanKind != "metered" ||
		made.Adapter != vendor.Adapter || made.BaseURL != vendor.BaseURL || made.BaseURL != "https://openrouter.ai/api" ||
		made.Visibility != "private" || len(made.Models) != 0 {
		t.Fatalf("made = %+v, want the OpenRouter vendor row and a private account", made)
	}

	// The exchange carried the code and the verifier behind the challenge.
	sent := fake.lastBody()
	sum := sha256.Sum256([]byte(sent["code_verifier"]))
	if len(sent) != 3 || sent["code"] != "c1" || sent["code_challenge_method"] != "S256" ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != auth.Query().Get("code_challenge") {
		t.Fatalf("exchange body = %v, want the code, its verifier and S256", sent)
	}

	// The stored credential is sealed, and opens to the key OpenRouter minted.
	var ref string
	var ciphertext []byte
	var keyID string
	if err := c.owner.QueryRow(context.Background(), `
		SELECT a.credential_ref, c.ciphertext, c.key_id
		FROM gateway.provider_accounts a JOIN gateway.credentials c ON c.ref = a.credential_ref
		WHERE a.id = $1::uuid`, made.ID).Scan(&ref, &ciphertext, &keyID); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte(orKey)) || keyID != "k1" {
		t.Fatalf("stored credential: key_id %q, plain key in ciphertext: %v", keyID, bytes.Contains(ciphertext, []byte(orKey)))
	}
	var plainAnywhere int
	if err := c.owner.QueryRow(context.Background(), `
		SELECT count(*) FROM gateway.provider_accounts a WHERE a::text LIKE '%' || $1 || '%'`, orKey).Scan(&plainAnywhere); err != nil || plainAnywhere != 0 {
		t.Fatalf("plain key in an account row: %d, %v", plainAnywhere, err)
	}
	secrets := DBSecrets{Pool: c.owner, Keys: c.keys}
	if got, err := secrets.Get(ref); err != nil || got != orKey {
		t.Fatalf("the sealed key opens to %q, %v", got, err)
	}
	if fake.hits.Load() != 1 {
		t.Fatalf("OpenRouter was asked %d times, want 1", fake.hits.Load())
	}
	c.assertNoSecrets(orKey, adaKey)
}

// Finish checks an already-used name before it mints a key. Add remains the
// final guard if another request takes the name between this check and Create.
func TestOpenRouterFinishRefusesDuplicateNameBeforeExchange(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	r.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	first := map[string]any{
		"provider": "openrouter", "name": "OpenRouter", "adapter": domain.AdapterOpenAI,
		"plan_kind": "metered", "base_url": "https://openrouter.ai/api", "api_key": adaKey,
	}
	if code, raw := r.add(ada, first); code != http.StatusCreated {
		t.Fatalf("first add = %d %s, want 201", code, raw)
	}
	addCode, addRaw := r.add(ada, first)
	if addCode != http.StatusConflict {
		t.Fatalf("duplicate add = %d %s, want 409", addCode, addRaw)
	}

	state, _ := r.openRouterStart(t, ada)
	beforeRows := r.count(`SELECT count(*) FROM gateway.provider_accounts`)
	code, raw := r.openRouterFinish(ada, state, map[string]any{"name": "OpenRouter"})
	if code != addCode || message(t, raw) != message(t, addRaw) {
		t.Fatalf("finish = %d %s, add = %d %s; want the duplicate add response", code, raw, addCode, addRaw)
	}
	if fake.hits.Load() != 0 {
		t.Fatalf("duplicate finish reached OpenRouter %d times, want 0", fake.hits.Load())
	}
	if rows := r.count(`SELECT count(*) FROM gateway.provider_accounts`); rows != beforeRows {
		t.Fatalf("duplicate finish made %d rows, want %d", rows, beforeRows)
	}
}

func TestOpenRouterFinishAllowsSharedNameAfterPrivateName(t *testing.T) {
	c := newCrowd(t)
	fake := newFakeOpenRouter(t)
	c.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	private := map[string]any{
		"provider": "openrouter", "name": "OpenRouter", "adapter": domain.AdapterOpenAI,
		"plan_kind": "metered", "base_url": "https://openrouter.ai/api", "api_key": adaKey,
	}
	if code, raw := c.add(c.admin, private); code != http.StatusCreated {
		t.Fatalf("private add = %d %s, want 201", code, raw)
	}

	state, _ := c.openRouterStart(t, c.admin)
	code, raw := c.openRouterFinish(c.admin, state, map[string]any{
		"name": "OpenRouter", "visibility": domain.VisibilityEveryone,
	})
	if code != http.StatusCreated {
		t.Fatalf("shared finish = %d %s, want 201", code, raw)
	}
	made := decode[account](t, raw)
	if made.Name != "OpenRouter" || made.Visibility != domain.VisibilityEveryone {
		t.Fatalf("made = %+v, want the shared OpenRouter account", made)
	}
	if fake.hits.Load() != 1 {
		t.Fatalf("OpenRouter was asked %d times, want 1", fake.hits.Load())
	}
}

// A blank name is "OpenRouter", and the sharing choices reach Add as they are:
// an admin's account can be everyone's or a team's.
func TestOpenRouterFinishNameAndSharing(t *testing.T) {
	c := newCrowd(t)
	c.mountOpenRouter(openRouterSignIn(newFakeOpenRouter(t)), orStepUp)

	state, _ := c.openRouterStart(t, c.admin)
	code, raw := c.openRouterFinish(c.admin, state, map[string]any{"name": "   ", "visibility": domain.VisibilityEveryone})
	if code != http.StatusCreated {
		t.Fatalf("finish = %d %s, want 201", code, raw)
	}
	everyone := decode[account](t, raw)
	if everyone.Name != "OpenRouter" || everyone.Visibility != domain.VisibilityEveryone {
		t.Fatalf("made = %+v, want the default name shared with everyone", everyone)
	}
	if n := c.count(`SELECT count(*) FROM gateway.provider_accounts WHERE id = $1::uuid AND name = 'OpenRouter' AND visibility = 'everyone'`, everyone.ID); n != 1 {
		t.Fatal("the stored row is not the default name shared with everyone")
	}
	for _, who := range []string{c.finance, c.outsider} {
		if rows := c.list(who); len(rows) != 1 || rows[0].ID != everyone.ID || !rows[0].CanUse {
			t.Errorf("%s sees %+v, want the shared account", who, rows)
		}
	}

	state, _ = c.openRouterStart(t, c.admin)
	code, raw = c.openRouterFinish(c.admin, state, map[string]any{
		"name": "Finance OpenRouter", "visibility": domain.VisibilityTeam, "team_ids": []string{c.financeTeam},
	})
	if code != http.StatusCreated {
		t.Fatalf("team finish = %d %s, want 201", code, raw)
	}
	team := decode[account](t, raw)
	if team.Visibility != domain.VisibilityTeam || len(team.TeamIDs) != 1 || team.TeamIDs[0] != c.financeTeam {
		t.Fatalf("made = %+v, want the Finance team", team)
	}
	if len(c.list(c.finance)) != 2 || len(c.list(c.outsider)) != 1 {
		t.Fatalf("finance sees %d and outsider sees %d accounts, want 2 and 1", len(c.list(c.finance)), len(c.list(c.outsider)))
	}
}

// Start stores nothing, so it writes no audit row. A finish adds one account
// through Add, so it writes exactly one provider.create row, for that account.
func TestOpenRouterAuditsFinishOnly(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	r.mountOpenRouter(openRouterSignIn(newFakeOpenRouter(t)), orStepUp)

	state, _ := r.openRouterStart(t, ada)
	if rows := r.count(`SELECT count(*) FROM audit.pending`); rows != 0 {
		t.Fatalf("start wrote %d audit rows, want none", rows)
	}
	code, raw := r.openRouterFinish(ada, state, map[string]any{"name": "OpenRouter"})
	if code != http.StatusCreated {
		t.Fatalf("finish = %d %s, want 201", code, raw)
	}
	made := decode[account](t, raw)
	created := r.count(`SELECT count(*) FROM audit.pending WHERE action = 'provider.create'`)
	owned := r.count(`SELECT count(*) FROM audit.pending WHERE action = 'provider.create' AND target_id = $1`, made.ID)
	if created != 1 || owned != 1 {
		t.Fatalf("finish wrote %d provider.create rows and %d for account %s, want exactly one and one", created, owned, made.ID)
	}
}

// A state is spent by one finish. Two that race have exactly one winner.
func TestOpenRouterStateIsSingleUse(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	r.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	state, _ := r.openRouterStart(t, ada)
	if code, raw := r.openRouterFinish(ada, state, nil); code != http.StatusCreated {
		t.Fatalf("finish = %d %s, want 201", code, raw)
	}
	if code, raw := r.openRouterFinish(ada, state, nil); code != http.StatusBadRequest || message(t, raw) != orExpired {
		t.Fatalf("second finish = %d %s, want 400 expired", code, raw)
	}
	if fake.hits.Load() != 1 {
		t.Fatalf("OpenRouter was asked %d times, want 1", fake.hits.Load())
	}

	raced, _ := r.openRouterStart(t, ada)
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _ := r.openRouterFinish(ada, raced, map[string]any{"name": "Raced"}); code == http.StatusCreated {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 || fake.hits.Load() != 2 {
		t.Fatalf("racing finishes: %d winners, %d exchanges; want 1 and 2", winners.Load(), fake.hits.Load())
	}
	r.assertNoSecrets(orKey)
}

// A state is its starter's: another person's finish is refused and leaves it
// pending for its owner.
func TestOpenRouterStateBoundToUser(t *testing.T) {
	c := newCrowd(t)
	fake := newFakeOpenRouter(t)
	c.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	state, _ := c.openRouterStart(t, c.finance)
	if code, raw := c.openRouterFinish(c.outsider, state, nil); code != http.StatusBadRequest || message(t, raw) != orExpired {
		t.Fatalf("outsider's finish = %d %s, want 400 expired", code, raw)
	}
	if fake.hits.Load() != 0 {
		t.Fatal("another person's finish reached OpenRouter")
	}
	if code, raw := c.openRouterFinish(c.finance, state, nil); code != http.StatusCreated {
		t.Fatalf("owner's finish = %d %s, want 201", code, raw)
	}
	if len(c.list(c.outsider)) != 0 || len(c.list(c.finance)) != 1 {
		t.Fatalf("accounts: finance sees %d, outsider sees %d; want 1 and 0", len(c.list(c.finance)), len(c.list(c.outsider)))
	}
}

// A state lives ten minutes. Inside that it finishes; past it a finish is
// refused before any exchange.
func TestOpenRouterStateExpires(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	now := time.Now()
	signIn := openRouterSignIn(fake)
	signIn.Now = func() time.Time { return now }
	r.mountOpenRouter(signIn, orStepUp)

	early, _ := r.openRouterStart(t, ada)
	now = now.Add(10*time.Minute - time.Second)
	if code, raw := r.openRouterFinish(ada, early, map[string]any{"name": "Inside ten minutes"}); code != http.StatusCreated {
		t.Fatalf("finish inside ten minutes = %d %s, want 201", code, raw)
	}
	late, _ := r.openRouterStart(t, ada)
	now = now.Add(10*time.Minute + time.Second)
	if code, raw := r.openRouterFinish(ada, late, map[string]any{"name": "Too late"}); code != http.StatusBadRequest || message(t, raw) != orExpired {
		t.Fatalf("finish past ten minutes = %d %s, want 400 expired", code, raw)
	}
	if fake.hits.Load() != 1 {
		t.Fatalf("OpenRouter was asked %d times, want 1: the expired state reached it", fake.hits.Load())
	}
	if r.count(`SELECT count(*) FROM gateway.provider_accounts`) != 1 {
		t.Fatal("an expired state made an account")
	}
}

// An exchange OpenRouter refuses is a fixed 502 with no account, and none of
// OpenRouter's answer in a response or a log line.
func TestOpenRouterExchangeFailureLeavesNoRow(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	r.mountOpenRouter(openRouterSignIn(fake), orStepUp)
	fake.status.Store(http.StatusUnauthorized)
	fake.answer.Store(`{"error":{"message":"<b>nope</b>"}}`)

	state, _ := r.openRouterStart(t, ada)
	code, raw := r.openRouterFinish(ada, state, map[string]any{"name": "OpenRouter"})
	if code != http.StatusBadGateway || message(t, raw) != orNoKey {
		t.Fatalf("finish = %d %s, want 502 with the fixed text", code, raw)
	}
	if r.count(`SELECT count(*) FROM gateway.provider_accounts`) != 0 {
		t.Fatal("a refused exchange made an account")
	}
	// The sign-in is spent: the person starts again.
	if code, raw := r.openRouterFinish(ada, state, nil); code != http.StatusBadRequest || message(t, raw) != orExpired {
		t.Fatalf("finish of the failed state = %d %s, want 400 expired", code, raw)
	}
	r.assertNoSecrets("nope", orKey)
}

// The exchange takes one answer: a 200 that is a JSON object of at most 64 KiB
// with a non-blank key. Every other answer fails closed, through finish, and
// a redirect is never followed.
func TestOpenRouterExchangeRules(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	var followed atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	t.Cleanup(second.Close)
	answers := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	redirect := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", second.URL)
		w.WriteHeader(http.StatusFound)
	}
	slow := func(http.ResponseWriter, *http.Request) { time.Sleep(300 * time.Millisecond) }

	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		pause  time.Duration
		want   int
	}{
		{name: "answers 302 to another address", answer: redirect, want: http.StatusBadGateway},
		{name: "sleeps past the timeout", answer: slow, pause: 50 * time.Millisecond, want: http.StatusBadGateway},
		{name: "answers 64 KiB and one byte", answer: answers(http.StatusOK, paddedAnswer(t, orLimit+1)), want: http.StatusBadGateway},
		{name: "answers 64 KiB", answer: answers(http.StatusOK, paddedAnswer(t, orLimit)), want: http.StatusCreated},
		{name: "answers 500", answer: answers(http.StatusInternalServerError, `{"key":"`+orKey+`"}`), want: http.StatusBadGateway},
		{name: "answers 204", answer: answers(http.StatusNoContent, ""), want: http.StatusBadGateway},
		{name: "answers text that is not JSON", answer: answers(http.StatusOK, "not json"), want: http.StatusBadGateway},
		{name: "answers two objects", answer: answers(http.StatusOK, `{"key":"`+orKey+`"}{"key":"`+orKey+`"}`), want: http.StatusBadGateway},
		{name: "answers a list", answer: answers(http.StatusOK, `[{"key":"`+orKey+`"}]`), want: http.StatusBadGateway},
		{name: "answers a key that is not text", answer: answers(http.StatusOK, `{"key":7}`), want: http.StatusBadGateway},
		{name: "answers a blank key", answer: answers(http.StatusOK, `{"key":"  "}`), want: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.answer)
			t.Cleanup(server.Close)
			r.mountOpenRouter(openRouterSignInOn(server.URL, tc.pause), orStepUp)

			state, _ := r.openRouterStart(t, ada)
			before := r.count(`SELECT count(*) FROM gateway.provider_accounts`)
			code, raw := r.openRouterFinish(ada, state, map[string]any{"name": "Within the limit " + tc.name})
			if code != tc.want {
				t.Fatalf("finish = %d %s, want %d", code, raw, tc.want)
			}
			if tc.want == http.StatusBadGateway && message(t, raw) != orNoKey {
				t.Fatalf("finish says %q, want the fixed text", message(t, raw))
			}
			want := 0
			if tc.want == http.StatusCreated {
				want = 1
			}
			if got := r.count(`SELECT count(*) FROM gateway.provider_accounts`) - before; got != want {
				t.Fatalf("finish made %d accounts, want %d", got, want)
			}
		})
	}
	if followed.Load() != 0 {
		t.Fatalf("the redirect was followed %d times", followed.Load())
	}
	r.assertNoSecrets(orKey)
}

// Finish adds through Add, so a rule of Add is a rule of finish: with member
// providers off, a member's finish says what the add route says.
func TestOpenRouterFinishKeepsAddRules(t *testing.T) {
	memberProviders := true
	r := newRig(t, masterKeys(t, 'a'))
	r.svc.MemberProvidersAllowed = func(context.Context, string) (bool, error) { return memberProviders, nil }
	r.mountOpenRouter(openRouterSignIn(newFakeOpenRouter(t)), orStepUp)

	state, _ := r.openRouterStart(t, ada)
	memberProviders = false
	addCode, addRaw := r.add(ada, map[string]any{
		"provider": "openrouter", "name": "Typed", "adapter": domain.AdapterOpenAI,
		"plan_kind": "metered", "base_url": "https://openrouter.ai/api", "api_key": adaKey,
	})
	code, raw := r.openRouterFinish(ada, state, map[string]any{"name": "Connected"})
	if code != addCode || message(t, raw) != message(t, addRaw) {
		t.Fatalf("finish = %d %s, add = %d %s; finish should say what add says", code, raw, addCode, addRaw)
	}
	if code != http.StatusForbidden || message(t, raw) != "Your workspace has turned off member providers." {
		t.Fatalf("finish = %d %s, want 403 and the member providers sentence", code, raw)
	}
	if r.count(`SELECT count(*) FROM gateway.provider_accounts`) != 0 {
		t.Fatal("a refused finish made an account")
	}
	r.assertNoSecrets(adaKey)
}

// UPM-523 1.e: with the Go gate open and the workspace flag off, row security
// refuses the private insert behind finish, and finish answers the 403 add
// gives.
func TestFeature_UPM523_MemberOpenRouterFinishWhenGoGateOpenAndFlagOffIs403(t *testing.T) {
	r := newRoleRig(t)
	r.mountOpenRouter(openRouterSignIn(newFakeOpenRouter(t)), orStepUp)
	state, _ := r.openRouterStart(t, ada)
	r.flagOff()
	code, raw := r.openRouterFinish(ada, state, map[string]any{"name": "Connected"})
	if want := "{\"error\":\"You cannot change this provider.\"}\n"; code != http.StatusForbidden || string(raw) != want {
		t.Fatalf("finish with the flag off = %d %q, want 403 %q", code, raw, want)
	}
	if r.count(`SELECT count(*) FROM gateway.provider_accounts`) != 0 {
		t.Fatal("a refused finish made an account")
	}
	r.assertNoSecrets(orKey)
}

// A code or state longer than its bound is refused before the sign-in is
// looked up, so the real state still finishes.
func TestOpenRouterRejectsOversizedInput(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	r.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	state, _ := r.openRouterStart(t, ada)
	for name, extra := range map[string]map[string]any{
		"code of 513 characters":  {"code": strings.Repeat("c", 513)},
		"state of 129 characters": {"state": strings.Repeat("s", 129)},
	} {
		if code, raw := r.openRouterFinish(ada, state, extra); code != http.StatusBadRequest || message(t, raw) != "bad request" {
			t.Errorf("%s: finish = %d %s, want 400 bad request", name, code, raw)
		}
	}
	if fake.hits.Load() != 0 {
		t.Fatalf("an oversized value reached OpenRouter (%d hits)", fake.hits.Load())
	}
	if code, raw := r.openRouterFinish(ada, state, nil); code != http.StatusCreated {
		t.Fatalf("finish of the real state = %d %s, want 201", code, raw)
	}
}

// The checks before the state is spent leave it pending: a finish without
// step-up is refused, and the same state then finishes. Without a master key,
// start and finish refuse as the add route does and nothing is exchanged.
func TestOpenRouterChecksBeforeState(t *testing.T) {
	var steppedUp atomic.Bool
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	r.mountOpenRouter(openRouterSignIn(fake), func(*http.Request) bool { return steppedUp.Load() })

	steppedUp.Store(true)
	state, _ := r.openRouterStart(t, ada)
	steppedUp.Store(false)
	if code, raw := r.openRouterFinish(ada, state, nil); code != http.StatusForbidden || message(t, raw) != "sign in again" {
		t.Fatalf("finish without step-up = %d %s, want 403 sign in again", code, raw)
	}
	if fake.hits.Load() != 0 {
		t.Fatal("a finish without step-up reached OpenRouter")
	}
	steppedUp.Store(true)
	if code, raw := r.openRouterFinish(ada, state, nil); code != http.StatusCreated {
		t.Fatalf("finish after step-up = %d %s, want 201 for the same state", code, raw)
	}

	bare := newRig(t, Keyring{})
	bareFake := newFakeOpenRouter(t)
	bare.mountOpenRouter(openRouterSignIn(bareFake), orStepUp)
	addCode, addRaw := bare.add(ada, map[string]any{
		"provider": "openrouter", "name": "Typed", "adapter": domain.AdapterOpenAI,
		"plan_kind": "metered", "base_url": "https://openrouter.ai/api", "api_key": adaKey,
	})
	if addCode != http.StatusServiceUnavailable || message(t, addRaw) != "Saving provider keys is not set up on this server." {
		t.Fatalf("add without a master key = %d %s", addCode, addRaw)
	}
	startCode, startRaw := bare.call(ada, http.MethodPost, orStart, nil)
	finishCode, finishRaw := bare.call(ada, http.MethodPost, orFinish, map[string]any{"state": "s", "code": "c1", "name": "OpenRouter"})
	if startCode != addCode || finishCode != addCode || message(t, startRaw) != message(t, addRaw) || message(t, finishRaw) != message(t, addRaw) {
		t.Fatalf("without a master key: start = %d %s, finish = %d %s; both should say what add says", startCode, startRaw, finishCode, finishRaw)
	}
	if bareFake.hits.Load() != 0 {
		t.Fatal("a call without a master key reached OpenRouter")
	}
}

// One person keeps at most five sign-ins pending: a sixth start drops the
// oldest, and the other five each finish.
func TestOpenRouterPendingCapAndSweep(t *testing.T) {
	r := newRig(t, masterKeys(t, 'a'))
	fake := newFakeOpenRouter(t)
	r.mountOpenRouter(openRouterSignIn(fake), orStepUp)

	var states []string
	for range 6 {
		state, _ := r.openRouterStart(t, ada)
		states = append(states, state)
	}
	if code, raw := r.openRouterFinish(ada, states[0], map[string]any{"name": "Dropped"}); code != http.StatusBadRequest || message(t, raw) != orExpired {
		t.Fatalf("finish of the oldest = %d %s, want 400 expired", code, raw)
	}
	for i, state := range states[1:] {
		code, raw := r.openRouterFinish(ada, state, map[string]any{"name": fmt.Sprintf("OpenRouter %d", i+1)})
		if code != http.StatusCreated {
			t.Fatalf("finish %d = %d %s, want 201", i+2, code, raw)
		}
	}
	if fake.hits.Load() != 5 {
		t.Fatalf("OpenRouter was asked %d times, want 5", fake.hits.Load())
	}
	r.assertNoSecrets(orKey)
}
