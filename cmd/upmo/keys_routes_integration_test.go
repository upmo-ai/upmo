//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/config"
	"github.com/upmo-ai/upmo/internal/platform/keys"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/provision"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const allowedKey = "sk-test-allowed"

// workerKeyConfig is a worker config with one fresh key per worker audience,
// and those keys by audience.
func workerKeyConfig(t *testing.T) (config.Config, map[string]string) {
	t.Helper()
	keys := map[string]string{}
	for _, audience := range []string{svcsig.AudienceWorkerBrain, svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		keys[audience] = "upmo_svc_" + audience + "_" + base64.RawStdEncoding.EncodeToString(raw)
	}
	return config.Config{
		WorkerBrainKey:    keys[svcsig.AudienceWorkerBrain],
		WorkerGatewayKey:  keys[svcsig.AudienceWorkerGateway],
		WorkerSandboxdKey: keys[svcsig.AudienceWorkerSandboxd],
		WebAuthnRPID:      "localhost",
		SessionIdle:       identity.IdleTimeout,
		SessionMaxAge:     identity.MaxAge,
	}, keys
}

// workerMaster is the raw master key workerRing uses.
var workerMaster = bytes.Repeat([]byte{0x4b}, 32)

// workerRing is a ring over workerMaster, current id id.
func workerRing(t *testing.T, id string) gateway.Keyring {
	t.Helper()
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		switch name {
		case gateway.EnvMasterKey:
			return base64.StdEncoding.EncodeToString(workerMaster), true
		case gateway.EnvMasterKeyID:
			return id, true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

// keyWorker is the real worker listener: workerHandler as the worker serves it.
type keyWorker struct {
	t     *testing.T
	owner *pgxpool.Pool
	ring  gateway.Keyring
	keys  map[string]string
	srv   *httptest.Server
}

func startKeyWorker(t *testing.T) *keyWorker {
	t.Helper()
	return startKeyWorkerOn(t, workerRing(t, "k1"))
}

// startKeyWorkerOn is startKeyWorker over ring.
func startKeyWorkerOn(t *testing.T, ring gateway.Keyring) *keyWorker {
	t.Helper()
	owner := migrated(t)
	cfg, keyByAudience := workerKeyConfig(t)
	cfg.PublicURL, cfg.AvatarsDir = "http://localhost:5173", t.TempDir()
	h, err := workerHandler(owner, cfg, ring, []provision.Key{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &keyWorker{t: t, owner: owner, ring: ring, keys: keyByAudience, srv: srv}
}

func (w *keyWorker) client(audience string) keys.Client {
	w.t.Helper()
	c, err := keys.Open(keys.Options{URL: w.srv.URL, Key: w.keys[audience], Audience: audience, Development: true})
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

// signed is one bearer for audience over method, path and body.
func (w *keyWorker) signed(audience, method, path, body string) string {
	w.t.Helper()
	raw, err := svcsig.ParseAudienceKey(w.keys[audience], audience)
	if err != nil {
		w.t.Fatal(err)
	}
	token, err := svcsig.SignRequest(raw, audience, method, path, "", []byte(body), time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	return token
}

// send posts body with bearer, or none when bearer is empty.
func (w *keyWorker) send(method, path, bearer, body string) (int, string) {
	w.t.Helper()
	req, err := http.NewRequest(method, w.srv.URL+path, strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	got, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(got)
}

// call signs for audience and sends.
func (w *keyWorker) call(audience, method, path, body string) (int, string) {
	w.t.Helper()
	return w.send(method, path, w.signed(audience, method, path, body), body)
}

// seed stores ref with plaintext the way brain does: a data key wrapped by
// the worker, the payload sealed with it in the caller.
func (w *keyWorker) seed(ref, plaintext string) gateway.Sealed {
	w.t.Helper()
	brain := w.client(svcsig.AudienceWorkerBrain)
	sealed, err := gateway.WorkerSealer{Keys: &brain}.SealCredential(context.Background(), ref, plaintext)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.owner.Exec(context.Background(), `
		INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce)
		VALUES ($1, $2, $3, $4, $5, $6)`, ref, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		w.t.Fatal(err)
	}
	return sealed
}

// auditRows returns the outcomes of the pending rows for action, and their
// changes as one flat object of each value's "to", which is every value the
// row holds: the worker stores no "from".
func (w *keyWorker) auditRows(action string) (changes []string, outcomes []string) {
	w.t.Helper()
	rows, err := w.owner.Query(context.Background(), `
		SELECT COALESCE((SELECT jsonb_object_agg(k, v->'to') FROM jsonb_each(changes->'values') AS e(k, v)), '{}'::jsonb)::text,
		       outcome, service, actor_type, credential_type
		FROM audit.pending WHERE action = $1 ORDER BY occurred_at, id`, action)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var c, o, service, actor, credential string
		if err := rows.Scan(&c, &o, &service, &actor, &credential); err != nil {
			w.t.Fatal(err)
		}
		if actor != "system" || credential != "service" {
			w.t.Fatalf("%s row actor %q credential %q", action, actor, credential)
		}
		changes = append(changes, c)
		outcomes = append(outcomes, o)
	}
	return changes, outcomes
}

// houseAccount saves a house account that holds ref, and returns what
// gateway names to unwrap its key in house mode.
func (w *keyWorker) houseAccount(ref string) keys.GatewayUnwrap {
	w.t.Helper()
	var id string
	if err := w.owner.QueryRow(context.Background(), `
		INSERT INTO gateway.provider_accounts (name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ($1, 'openai_compat', $1, 'metered', true, 'everyone') RETURNING id::text`, ref).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return keys.GatewayUnwrap{AccountID: id, Ref: ref, Adapter: "openai_compat", PlanKind: "metered", Mode: "house"}
}

// unwrapRequest is the body gateway's client sends for in.
func unwrapRequest(in keys.GatewayUnwrap) keys.UnwrapRequest {
	return keys.UnwrapRequest{Kind: keys.KindCredential, Ref: in.Ref, AccountID: in.AccountID, Adapter: in.Adapter,
		BaseURL: in.BaseURL, PlanKind: in.PlanKind, Mode: in.Mode, Person: in.Person, Team: in.Team}
}

// jsonBody is v as a request body.
func jsonBody(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Invariant 1: the payload is sealed under its own data key, bound to the
// ref, and the data key is wrapped for v1:credential:<ref>.
func TestKeysPayloadUnderItsOwnDataKey(t *testing.T) {
	w := startKeyWorker(t)
	sealed := w.seed("GITHUB", allowedKey)
	if bytes.Contains(sealed.Ciphertext, []byte(allowedKey)) {
		t.Fatal("the ciphertext holds the plaintext")
	}
	if sealed.KeyID != "k1" || len(sealed.WrapNonce) != 12 || len(sealed.WrappedKey) != 48 {
		t.Fatalf("wrap = key %q nonce %d wrapped %d", sealed.KeyID, len(sealed.WrapNonce), len(sealed.WrappedKey))
	}
	// The master is not the payload key.
	if _, err := domain.OpenData(workerMaster, "GITHUB", sealed.Ciphertext, sealed.Nonce); err == nil || err.Error() != "gateway: cannot open credential" {
		t.Fatalf("open with the master as payload key = %v", err)
	}
	gw := w.client(svcsig.AudienceWorkerGateway)
	dataKey, err := gw.UnwrapCredential(context.Background(), w.houseAccount("GITHUB"))
	if err != nil || len(dataKey) != 32 {
		t.Fatalf("unwrap GITHUB = %d bytes %v", len(dataKey), err)
	}
	plain, err := domain.OpenData(dataKey, "GITHUB", sealed.Ciphertext, sealed.Nonce)
	if err != nil || plain != allowedKey {
		t.Fatalf("open with the unwrapped key = %q %v", plain, err)
	}
	// The payload is bound to its ref, and the wrap to v1:credential:<ref>.
	if _, err := domain.OpenData(dataKey, "OTHER", sealed.Ciphertext, sealed.Nonce); !errors.Is(err, domain.ErrUnseal) {
		t.Fatalf("open the payload for OTHER = %v", err)
	}
	if _, err := w.ring.Unwrap(domain.KindCredential, "OTHER", sealed.KeyID, sealed.WrapNonce, sealed.WrappedKey); !errors.Is(err, domain.ErrUnseal) {
		t.Fatalf("unwrap with v1:credential:OTHER = %v", err)
	}
	if got, err := w.ring.Unwrap(domain.KindCredential, "GITHUB", sealed.KeyID, sealed.WrapNonce, sealed.WrappedKey); err != nil || !bytes.Equal(got, dataKey) {
		t.Fatalf("unwrap with v1:credential:GITHUB = %v", err)
	}
}

// Invariant 3: only a fresh v2 bearer of a worker audience gets in.
func TestKeysRoutesNeedAWorkerAudienceBearer(t *testing.T) {
	w := startKeyWorker(t)
	w.seed("GITHUB", allowedKey)
	unwrapGITHUB := jsonBody(t, unwrapRequest(w.houseAccount("GITHUB")))
	wrapBody := `{"kind":"credential","ref":"GITHUB"}`
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, keys.PathReady, ""},
		{http.MethodPost, keys.PathWrap, wrapBody},
		{http.MethodPost, keys.PathUnwrap, unwrapGITHUB},
		{http.MethodPost, keys.PathProviderTest, `{"account_id":"018f3b2c-7a10-7c4a-8e11-777777777777","actor_token_hash":"AAAA"}`},
	} {
		if code, _ := w.send(route.method, route.path, "", route.body); code != http.StatusUnauthorized {
			t.Errorf("unsigned %s = %d, want 401", route.path, code)
		}
		// A provision bearer, and a bearer of the gateway service audience,
		// each signed correctly for their own audience.
		provisionRaw := bytes.Repeat([]byte{'p'}, 32)
		derived, err := svcsig.Derive(provisionRaw, svcsig.AudienceProvision)
		if err != nil {
			t.Fatal(err)
		}
		gatewayRaw := bytes.Repeat([]byte{'g'}, 32)
		// The worker-gateway key itself, signing for the gateway service
		// audience: a key never crosses audiences.
		workerGatewayRaw, err := svcsig.ParseAudienceKey(w.keys[svcsig.AudienceWorkerGateway], svcsig.AudienceWorkerGateway)
		if err != nil {
			t.Fatal(err)
		}
		for name, bearer := range map[string]struct {
			key      []byte
			audience string
		}{
			"provision":                         {derived, svcsig.AudienceProvision},
			"gateway service":                   {gatewayRaw, svcsig.AudienceGateway},
			"gateway service with a worker key": {workerGatewayRaw, svcsig.AudienceGateway},
		} {
			token, err := svcsig.SignRequest(bearer.key, bearer.audience, route.method, route.path, "", []byte(route.body), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if code, _ := w.send(route.method, route.path, token, route.body); code != http.StatusUnauthorized {
				t.Errorf("%s bearer on %s = %d, want 401", name, route.path, code)
			}
		}
		// A worker bearer signed with a key the worker does not hold.
		stranger := bytes.Repeat([]byte{'z'}, 32)
		token, err := svcsig.SignRequest(stranger, svcsig.AudienceWorkerGateway, route.method, route.path, "", []byte(route.body), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := w.send(route.method, route.path, token, route.body); code != http.StatusUnauthorized {
			t.Errorf("unknown worker-gateway key on %s = %d, want 401", route.path, code)
		}
	}
	// A replayed bearer is 401 the second time.
	token := w.signed(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, unwrapGITHUB)
	if code, _ := w.send(http.MethodPost, keys.PathUnwrap, token, unwrapGITHUB); code != http.StatusOK {
		t.Fatalf("first use = %d", code)
	}
	if code, body := w.send(http.MethodPost, keys.PathUnwrap, token, unwrapGITHUB); code != http.StatusUnauthorized || strings.Contains(body, "data_key") {
		t.Fatalf("replay = %d %s, want 401", code, body)
	}
	// Ready answers each worker audience, with no key bytes.
	for _, audience := range []string{svcsig.AudienceWorkerBrain, svcsig.AudienceWorkerGateway, svcsig.AudienceWorkerSandboxd} {
		if code, body := w.call(audience, http.MethodGet, keys.PathReady, ""); code != http.StatusOK || body != "ok" {
			t.Errorf("ready as %s = %d %q", audience, code, body)
		}
	}
	// The compose healthcheck still reads /readyz unsigned.
	if code, _ := w.send(http.MethodGet, "/readyz", "", ""); code != http.StatusOK {
		t.Fatalf("unsigned /readyz = %d", code)
	}
}

// Invariant 4, the gateway part: brain wraps, gateway unwraps, and every
// other combination is 403 keys: refused with no key bytes. Sandboxd's live
// sandbox cases are TestKeysSandboxSecretAndLiveness.
func TestKeysRoutesRefuseEveryOtherCaller(t *testing.T) {
	w := startKeyWorker(t)
	ctx := context.Background()
	w.seed("GITHUB", allowedKey)
	house := w.houseAccount("GITHUB")
	unwrapGITHUB := jsonBody(t, unwrapRequest(house))
	// NOPE has an account and no stored row; OWN is a member's own account.
	nope := w.houseAccount("NOPE")
	person(t, w, sandboxOwner, "owner")
	person(t, w, otherPerson, "member")
	w.seed("OWN", allowedKey)
	own := keys.GatewayUnwrap{Ref: "OWN", Adapter: "openai_compat", PlanKind: "metered", Mode: "person", Person: otherPerson}
	if err := w.owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, name, adapter, credential_ref, plan_kind, house, visibility)
		VALUES ($1::uuid, 'Own', 'openai_compat', 'OWN', 'metered', false, 'private') RETURNING id::text`, otherPerson).Scan(&own.AccountID); err != nil {
		t.Fatal(err)
	}
	secret := bytes.Repeat([]byte{0x61}, 32)
	// Each refused body is a served one with one thing changed, so only the
	// rule it names can refuse it.
	with := func(base keys.GatewayUnwrap, change func(*keys.UnwrapRequest)) string {
		req := unwrapRequest(base)
		change(&req)
		return jsonBody(t, req)
	}
	wrapBody := `{"kind":"credential","ref":"GITHUB"}`
	for _, tc := range []struct {
		name, audience, path, body string
	}{
		{"wrap from gateway", svcsig.AudienceWorkerGateway, keys.PathWrap, wrapBody},
		{"wrap from sandboxd", svcsig.AudienceWorkerSandboxd, keys.PathWrap, wrapBody},
		{"wrap of a password", svcsig.AudienceWorkerBrain, keys.PathWrap, `{"kind":"password","ref":"GITHUB"}`},
		{"wrap with no ref", svcsig.AudienceWorkerBrain, keys.PathWrap, `{"kind":"credential"}`},
		{"unwrap from brain", svcsig.AudienceWorkerBrain, keys.PathUnwrap, unwrapGITHUB},
		{"unwrap of a password", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.Kind = keys.KindPassword })},
		{"unwrap with no ref", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.Ref = "" })},
		{"unwrap of a missing row", svcsig.AudienceWorkerGateway, keys.PathUnwrap, jsonBody(t, unwrapRequest(nope))},
		{"gateway naming a sandbox", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.SandboxID = "sb-1" })},
		{"gateway with a proxy secret", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.ProxySecret = secret })},
		{"gateway with a person in house mode", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.Person = otherPerson })},
		{"gateway with a team in house mode", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.Team = sandboxTask })},
		{"gateway with no account", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.AccountID = "" })},
		{"gateway with no mode", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(house, func(r *keys.UnwrapRequest) { r.Mode = "" })},
		{"gateway with no person in person mode", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(own, func(r *keys.UnwrapRequest) { r.Person = "" })},
		{"gateway with a team that is not a uuid", svcsig.AudienceWorkerGateway, keys.PathUnwrap, with(own, func(r *keys.UnwrapRequest) { r.Team = "not-a-uuid" })},
		{"gateway sending a wrapped key", svcsig.AudienceWorkerGateway, keys.PathUnwrap, strings.TrimSuffix(unwrapGITHUB, "}") + `,"wrapped_key":"AAAA"}`},
		{"sandboxd with no live sandbox", svcsig.AudienceWorkerSandboxd, keys.PathUnwrap, `{"kind":"credential","ref":"GITHUB","sandbox_id":"sb-1","proxy_secret":"` + base64.StdEncoding.EncodeToString(secret) + `"}`},
		{"two objects", svcsig.AudienceWorkerGateway, keys.PathUnwrap, unwrapGITHUB + unwrapGITHUB},
		{"an object then junk", svcsig.AudienceWorkerGateway, keys.PathUnwrap, unwrapGITHUB + " junk"},
	} {
		code, body := w.call(tc.audience, http.MethodPost, tc.path, tc.body)
		if code != http.StatusForbidden || body != "keys: refused" {
			t.Errorf("%s = %d %q, want 403 keys: refused", tc.name, code, body)
		}
	}
	// The member's own account in person mode is served, so the person
	// cases above were refused for the one field they changed.
	if code, body := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, jsonBody(t, unwrapRequest(own))); code != http.StatusOK || !strings.Contains(body, "data_key") {
		t.Fatalf("unwrap of the member's own account = %d %s", code, body)
	}
	// Brain gets a fresh 32-byte key; gateway gets the stored row's key.
	code, body := w.call(svcsig.AudienceWorkerBrain, http.MethodPost, keys.PathWrap, wrapBody)
	var made keys.WrapResponse
	if err := json.Unmarshal([]byte(body), &made); code != http.StatusOK || err != nil || len(made.DataKey) != 32 || made.KeyID != "k1" || len(made.WrapNonce) != 12 {
		t.Fatalf("wrap from brain = %d %s", code, body)
	}
	code, body = w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, unwrapGITHUB)
	var got map[string][]byte
	if err := json.Unmarshal([]byte(body), &got); code != http.StatusOK || err != nil || len(got) != 1 || len(got["data_key"]) != 32 {
		t.Fatalf("unwrap from gateway = %d %s", code, body)
	}
}

// Invariant 6: every call writes one audit row through audit.record_keys
// before a key leaves, and the row never holds key material or a raw ref
// that missed its pattern.
func TestKeysAuditRowsComeFirst(t *testing.T) {
	w := startKeyWorker(t)
	ctx := context.Background()
	w.seed("GITHUB", allowedKey)
	house := w.houseAccount("GITHUB")
	unwrapGITHUB := jsonBody(t, unwrapRequest(house))

	// KeysAuditAllowList: the definer is the allow list.
	var before int
	if err := w.owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := w.owner.Exec(ctx, `SELECT audit.record_keys('keys.unwrap', 'success', 'sandboxd', '{"fields":["audience","kind","ref"],"values":{"audience":{"from":null,"to":"worker-sandboxd"},"kind":{"from":null,"to":"credential"},"ref":{"from":null,"to":"GITHUB"}}}')`); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`SELECT audit.record_keys('auth.sign_in', 'success', 'brain', '{}')`,
		`SELECT audit.record_keys('keys.unwrap', 'failure', 'gateway', '{}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'worker', '{}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', '{"fields":["data_key"],"values":{"data_key":{"from":null,"to":"x"}}}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', '{"fields":["proxy_secret"],"values":{"proxy_secret":{"from":null,"to":"x"}}}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', '{"fields":["secret"],"values":{}}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', '[]')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', '{"audience":"worker-gateway"}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', '{"fields":[],"values":{},"ref":"GITHUB"}')`,
		`SELECT audit.record_keys('keys.unwrap', 'success', 'gateway', jsonb_build_object('fields', '["ref"]'::jsonb, 'values', jsonb_build_object('ref', jsonb_build_object('from', null, 'to', repeat('a', 1100)))))`,
	} {
		if _, err := w.owner.Exec(ctx, bad); err == nil {
			t.Errorf("%s inserted", bad)
		}
	}
	var after int
	if err := w.owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending`).Scan(&after); err != nil || after != before+1 {
		t.Fatalf("pending rows %d -> %d, want one more", before, after)
	}
	var public bool
	if err := w.owner.QueryRow(ctx, `SELECT has_function_privilege('upmo_app', 'audit.record_keys(text, text, text, jsonb)', 'EXECUTE')`).Scan(&public); err != nil || public {
		t.Fatalf("upmo_app may execute audit.record_keys = %t %v", public, err)
	}
	if _, err := w.owner.Exec(ctx, `DELETE FROM audit.pending`); err != nil {
		t.Fatal(err)
	}

	// A served unwrap: one success row, no key bytes in it.
	code, body := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, unwrapGITHUB)
	if code != http.StatusOK {
		t.Fatalf("unwrap = %d %s", code, body)
	}
	var got keys.UnwrapResponse
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	changes, outcomes := w.auditRows("keys.unwrap")
	if len(changes) != 1 || outcomes[0] != "success" ||
		changes[0] != `{"ref": "GITHUB", "kind": "credential", "mode": "house", "audience": "worker-gateway", "account_id": "`+house.AccountID+`"}` {
		t.Fatalf("unwrap audit = %v %v", changes, outcomes)
	}
	if strings.Contains(changes[0], base64.StdEncoding.EncodeToString(got.DataKey)) || strings.Contains(changes[0], allowedKey) {
		t.Fatalf("the audit row holds key material: %s", changes[0])
	}

	// KeysAuditDigest: a ref that misses its pattern is stored as a digest.
	bad := `{"kind":"credential","ref":"not a ref","sandbox_id":""}`
	for range 2 {
		if code, body := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, bad); code != http.StatusForbidden || body != "keys: refused" {
			t.Fatalf("unwrap of not a ref = %d %q", code, body)
		}
	}
	changes, outcomes = w.auditRows("keys.unwrap")
	if len(changes) != 3 || outcomes[1] != "denied" || outcomes[2] != "denied" {
		t.Fatalf("audit after two bad refs = %v %v", changes, outcomes)
	}
	digest := regexp.MustCompile(`"ref_digest": "([0-9a-f]{64})"`)
	first, second := digest.FindStringSubmatch(changes[1]), digest.FindStringSubmatch(changes[2])
	if first == nil || second == nil || first[1] != second[1] || strings.Contains(changes[1], "not a ref") || strings.Contains(changes[1], `"ref":`) {
		t.Fatalf("bad ref audit = %s / %s", changes[1], changes[2])
	}

	// An account id that is not a uuid and a mode that is not one of the
	// five are refused, and neither raw string reaches the row.
	evil := unwrapRequest(house)
	evil.AccountID, evil.Mode = "not-a-uuid", "evil"
	if code, body := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, jsonBody(t, evil)); code != http.StatusForbidden || body != "keys: refused" {
		t.Fatalf("unwrap with a bad account and mode = %d %q", code, body)
	}
	changes, outcomes = w.auditRows("keys.unwrap")
	if len(changes) != 4 || outcomes[3] != "denied" ||
		changes[3] != `{"ref": "GITHUB", "kind": "credential", "audience": "worker-gateway"}` {
		t.Fatalf("bad account and mode audit = %v %v", changes, outcomes)
	}

	// Sealed, the served row keeps its account and mode.
	if _, err := audit.SealOnce(ctx, w.owner, io.Discard); err != nil {
		t.Fatal(err)
	}
	var sealedAccount, sealedMode string
	if err := w.owner.QueryRow(ctx, `
		SELECT changes #>> '{values,account_id,to}', changes #>> '{values,mode,to}' FROM audit.events
		WHERE action = 'keys.unwrap' AND outcome = 'success' ORDER BY position LIMIT 1`).Scan(&sealedAccount, &sealedMode); err != nil ||
		sealedAccount != house.AccountID || sealedMode != "house" {
		t.Fatalf("sealed unwrap row account %q mode %q %v, want %s house", sealedAccount, sealedMode, err, house.AccountID)
	}
	if _, err := w.owner.Exec(ctx, `DELETE FROM audit.pending`); err != nil {
		t.Fatal(err)
	}

	// A wrap writes its row too.
	if code, _ := w.call(svcsig.AudienceWorkerBrain, http.MethodPost, keys.PathWrap, `{"kind":"credential","ref":"GITHUB"}`); code != http.StatusOK {
		t.Fatalf("wrap = %d", code)
	}
	if changes, outcomes := w.auditRows("keys.wrap"); len(changes) != 1 || outcomes[0] != "success" ||
		changes[0] != `{"ref": "GITHUB", "kind": "credential", "audience": "worker-brain"}` {
		t.Fatalf("wrap audit = %v %v", changes, outcomes)
	}

	// The audit insert fails for real: nothing is unwrapped.
	if _, err := w.owner.Exec(ctx, `ALTER TABLE audit.pending ADD CONSTRAINT test_no_unwrap CHECK (action <> 'keys.unwrap') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if code, body := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, unwrapGITHUB); code != http.StatusForbidden || body != "keys: refused" {
		t.Fatalf("unwrap with the audit refusing = %d %q, want 403 keys: refused", code, body)
	}
}

// Invariant 7: 100 calls per audience per 10 seconds across the key routes.
func TestKeysRateIsPerAudienceAcrossRoutes(t *testing.T) {
	w := startKeyWorker(t)
	w.seed("GITHUB", allowedKey)
	unwrapGITHUB := jsonBody(t, unwrapRequest(w.houseAccount("GITHUB")))
	wrapBody := `{"kind":"credential","ref":"GITHUB"}`
	// Gateway's refused wraps count against it like its unwraps do.
	for i := range 50 {
		if code, _ := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathWrap, wrapBody); code != http.StatusForbidden {
			t.Fatalf("gateway wrap %d = %d", i+1, code)
		}
	}
	for i := range 50 {
		if code, _ := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, unwrapGITHUB); code != http.StatusOK {
			t.Fatalf("unwrap %d = %d", i+1, code)
		}
	}
	code, body := w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, unwrapGITHUB)
	if code != http.StatusTooManyRequests || body != "keys: refused" {
		t.Fatalf("call 101 = %d %q, want 429 keys: refused", code, body)
	}
	changes, outcomes := w.auditRows("keys.unwrap")
	if len(changes) != 51 || outcomes[50] != "denied" || strings.Contains(changes[50], "data_key") {
		t.Fatalf("audit of call 101 = %d rows, last %v %v", len(changes), changes[len(changes)-1], outcomes[len(outcomes)-1])
	}
	// Ready is not counted, and brain's count is its own.
	if code, _ := w.call(svcsig.AudienceWorkerGateway, http.MethodGet, keys.PathReady, ""); code != http.StatusOK {
		t.Fatalf("ready after the limit = %d", code)
	}
	if code, _ := w.call(svcsig.AudienceWorkerBrain, http.MethodPost, keys.PathWrap, wrapBody); code != http.StatusOK {
		t.Fatalf("brain wrap while gateway is limited = %d", code)
	}
}

// Invariant 8: no cache, and a worker that is gone is one plain error.
func TestKeysClientFailsClosedWhenTheWorkerStops(t *testing.T) {
	w := startKeyWorker(t)
	sealed := w.seed("GITHUB", allowedKey)
	house := w.houseAccount("GITHUB")
	gw := w.client(svcsig.AudienceWorkerGateway)
	ctx := context.Background()
	dataKey, err := gw.UnwrapCredential(ctx, house)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := domain.OpenData(dataKey, "GITHUB", sealed.Ciphertext, sealed.Nonce); err != nil || plain != allowedKey {
		t.Fatalf("open = %q %v", plain, err)
	}
	if err := gw.Ready(ctx); err != nil {
		t.Fatalf("ready = %v", err)
	}
	w.srv.Close()
	for name, call := range map[string]func() error{
		"unwrap": func() error { _, err := gw.UnwrapCredential(ctx, house); return err },
		"ready":  func() error { return gw.Ready(ctx) },
	} {
		if err := call(); !errors.Is(err, keys.ErrUnavailable) || err.Error() != "keys: worker unavailable" {
			t.Errorf("%s with the worker stopped = %v", name, err)
		}
	}
}

// UPM-485: gateway gets a credential's data key only while
// gateway.dispatch_may_open holds for the account, endpoint, mode, person
// and team it names. Each refused body is a served one with one rule off.
func TestKeysGatewayUnwrapChecksAccess(t *testing.T) {
	w := startKeyWorker(t)
	ctx := context.Background()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := w.owner.Exec(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	person(t, w, sandboxOwner, "owner")
	person(t, w, otherPerson, "member")
	person(t, w, bobID, "member")
	team := func(name string, members ...string) string {
		t.Helper()
		var id string
		if err := w.owner.QueryRow(ctx, `INSERT INTO identity.teams (name) VALUES ($1) RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			exec(`INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, id, m)
		}
		return id
	}
	t1, t2 := team("T1", otherPerson), team("T2", otherPerson)
	sealed := map[string]gateway.Sealed{}
	// account saves an openai_compat account on ref with its sealed key; an
	// empty owner is a house account.
	account := func(owner, visibility string, teams []string, ref, mode string) keys.GatewayUnwrap {
		t.Helper()
		sealed[ref] = w.seed(ref, "sk-"+ref)
		in := keys.GatewayUnwrap{Ref: ref, Adapter: "openai_compat", BaseURL: "https://api.example.test", PlanKind: "metered", Mode: mode}
		if err := w.owner.QueryRow(ctx, `
			INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, adapter, credential_ref, plan_kind, house, base_url)
			VALUES (NULLIF($1, '')::uuid, $2, COALESCE($3::uuid[], '{}'), $4, $5, $4, $6, $1 = '', $7)
			RETURNING id::text`, owner, visibility, teams, ref, in.Adapter, in.PlanKind, in.BaseURL).Scan(&in.AccountID); err != nil {
			t.Fatal(err)
		}
		return in
	}
	priv := account(otherPerson, "private", nil, "own_priv", "person")
	priv.Person = otherPerson
	shared := account(sandboxOwner, "team", []string{t1}, "team_acct", "person")
	shared.Person = otherPerson
	house := account("", "everyone", nil, "house_acct", "house")
	embed := account("", "everyone", nil, "embed_acct", "workspace")
	reindex := account("", "everyone", nil, "reindex_acct", "reindex")
	pgtest.SetEmbeddingModel(t, w.owner, embed.AccountID, "emb")
	exec(`
		INSERT INTO gateway.embedding_reindex (run_id, account_id, model, state, started_by, started_at, progress_at)
		VALUES (uuidv7(), $1::uuid, 'emb2', 'running', $2::uuid, now(), now())`, reindex.AccountID, sandboxOwner)
	exec(`UPDATE identity.workspace SET allow_member_providers = true WHERE id`)
	exec(`DELETE FROM audit.pending`)

	unwrap := func(in keys.GatewayUnwrap) (int, string) {
		t.Helper()
		return w.call(svcsig.AudienceWorkerGateway, http.MethodPost, keys.PathUnwrap, jsonBody(t, unwrapRequest(in)))
	}
	served := func(name string, in keys.GatewayUnwrap) {
		t.Helper()
		code, body := unwrap(in)
		var got keys.UnwrapResponse
		if err := json.Unmarshal([]byte(body), &got); code != http.StatusOK || err != nil || len(got.DataKey) != 32 {
			t.Fatalf("%s = %d %s, want 32 key bytes", name, code, body)
		}
		if plain, err := domain.OpenData(got.DataKey, in.Ref, sealed[in.Ref].Ciphertext, sealed[in.Ref].Nonce); err != nil || plain != "sk-"+in.Ref {
			t.Fatalf("%s opens %q %v", name, plain, err)
		}
	}
	refused := func(name string, in keys.GatewayUnwrap) {
		t.Helper()
		if code, body := unwrap(in); code != http.StatusForbidden || body != "keys: refused" {
			t.Errorf("%s = %d %q, want 403 keys: refused", name, code, body)
		}
	}
	change := func(in keys.GatewayUnwrap, edit func(*keys.GatewayUnwrap)) keys.GatewayUnwrap {
		edit(&in)
		return in
	}

	// 1.a: a member's own private account in person mode, with one success
	// row naming the account and the mode.
	served("the member's own account", priv)
	changes, outcomes := w.auditRows("keys.unwrap")
	if len(changes) != 1 || outcomes[0] != "success" ||
		changes[0] != `{"ref": "own_priv", "kind": "credential", "mode": "person", "audience": "worker-gateway", "account_id": "`+priv.AccountID+`"}` {
		t.Errorf("person unwrap audit = %v %v", changes, outcomes)
	}
	// 1.b: a stored row no account holds.
	w.seed("ORPHAN", allowedKey)
	refused("a row no account holds", change(house, func(in *keys.GatewayUnwrap) { in.Ref = "ORPHAN" }))
	changes, outcomes = w.auditRows("keys.unwrap")
	if len(changes) != 2 || outcomes[1] != "denied" ||
		changes[1] != `{"ref": "ORPHAN", "kind": "credential", "mode": "house", "audience": "worker-gateway", "account_id": "`+house.AccountID+`"}` {
		t.Errorf("orphan unwrap audit = %v %v", changes, outcomes)
	}
	// The client reads a refusal as ErrRefused.
	gw := w.client(svcsig.AudienceWorkerGateway)
	if key, err := gw.UnwrapCredential(ctx, change(house, func(in *keys.GatewayUnwrap) { in.Ref = "ORPHAN" })); !errors.Is(err, keys.ErrRefused) || key != nil {
		t.Errorf("client unwrap of the orphan = %d bytes %v, want ErrRefused", len(key), err)
	}

	// 2.a, one rule at a time.
	exec(`UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, priv.AccountID)
	refused("(i) a disabled account", priv)
	exec(`UPDATE gateway.provider_accounts SET enabled = true WHERE id = $1::uuid`, priv.AccountID)
	refused("(ii) another account's id", change(priv, func(in *keys.GatewayUnwrap) { in.AccountID = shared.AccountID }))
	refused("(iii) another adapter", change(priv, func(in *keys.GatewayUnwrap) { in.Adapter = "anthropic" }))
	refused("(iv) another base url", change(priv, func(in *keys.GatewayUnwrap) { in.BaseURL = "https://other.example.test" }))
	refused("(v) another plan", change(priv, func(in *keys.GatewayUnwrap) { in.PlanKind = "subscription" }))
	refused("(vi) another member on a private account", change(priv, func(in *keys.GatewayUnwrap) { in.Person = bobID }))
	exec(`UPDATE identity.workspace SET allow_member_providers = false WHERE id`)
	refused("(vii) the owner with member providers off", priv)
	exec(`UPDATE identity.workspace SET allow_member_providers = true WHERE id`)
	served("the member's own account with member providers on", priv)
	served("a team account for a member of the team", shared)
	served("a team account narrowed to the person's team on it", change(shared, func(in *keys.GatewayUnwrap) { in.Team = t1 }))
	refused("(viii) a team account for a person not on the team", change(shared, func(in *keys.GatewayUnwrap) { in.Person = bobID }))
	refused("(ix) a team account narrowed to a team not on it", change(shared, func(in *keys.GatewayUnwrap) { in.Team = t2 }))
	refused("(x) house mode on a person's account", change(priv, func(in *keys.GatewayUnwrap) { in.Mode, in.Person = "house", "" }))
	refused("(xi) byo mode on a house account", change(house, func(in *keys.GatewayUnwrap) { in.Mode = "byo" }))
	refused("(xii) workspace mode on an account that is not the setting", change(house, func(in *keys.GatewayUnwrap) { in.Mode = "workspace" }))

	// 2.b: each other mode is served on its own account.
	served("house mode on a house account", house)
	served("byo mode on a person's account", change(priv, func(in *keys.GatewayUnwrap) { in.Mode, in.Person = "byo", "" }))
	served("workspace mode on the setting's account", embed)
	served("reindex mode on the running reindex's account", reindex)

	exec(`INSERT INTO gateway.provider_models (account_id, model, position, retired) VALUES ($1::uuid, 'emb', 1, true)`, embed.AccountID)
	refused("(xii) workspace mode with the setting's model retired", embed)
	exec(`UPDATE gateway.embedding_reindex SET state = 'done' WHERE id`)
	refused("(xiii) reindex mode with no reindex running", reindex)
	exec(`UPDATE gateway.embedding_reindex SET state = 'running' WHERE id`)
	served("reindex mode with the reindex running again", reindex)
	exec(`INSERT INTO gateway.provider_models (account_id, model, position, retired) VALUES ($1::uuid, 'emb2', 1, true)`, reindex.AccountID)
	refused("(xiv) reindex mode with the reindex's model retired", reindex)
}

// The worker refuses to start without each of its three audience keys.
func TestWorkerNeedsEveryWorkerKey(t *testing.T) {
	cfg, _ := workerKeyConfig(t)
	if _, err := workerVerifyKeys(cfg); err != nil {
		t.Fatal(err)
	}
	for name, drop := range map[string]func(*config.Config){
		"UPMO_WORKER_BRAIN_KEY":    func(c *config.Config) { c.WorkerBrainKey = "" },
		"UPMO_WORKER_GATEWAY_KEY":  func(c *config.Config) { c.WorkerGatewayKey = "" },
		"UPMO_WORKER_SANDBOXD_KEY": func(c *config.Config) { c.WorkerSandboxdKey = "" },
	} {
		c := cfg
		drop(&c)
		if _, err := workerVerifyKeys(c); err == nil || err.Error() != "config: "+name+" is required" {
			t.Errorf("without %s = %v", name, err)
		}
	}
}
