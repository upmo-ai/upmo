//go:build integration

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/config"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
	"github.com/upmo-ai/upmo/internal/platform/keys"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/secretchain"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
	"github.com/upmo-ai/upmo/internal/testutil/workerkeys"
)

// recheckRig is the signed gateway on the upmo_gateway login, with saved
// keys opened through a real worker, and one openai_compat provider that
// tells keys apart by the Authorization header.
type recheckRig struct {
	owner   *pgxpool.Pool
	ring    gateway.Keyring
	srv     *httptest.Server
	derived []byte
	worker  *workerkeys.Worker // nil for a gateway with no worker client

	mu   sync.Mutex
	hits map[string]int
	// sent is every provider request as "<provider URL> <key>", in order.
	sent []string
	// onHit runs before the provider answers a key's request; it returns the
	// status to answer, or 0 for a streamed reply.
	onHit func(key string, n int) int
}

func newRecheckRig(t *testing.T) *recheckRig { return newRecheckRigWith(t, true) }

// newRecheckRigWith builds the rig with or without the worker's key service.
func newRecheckRigWith(t *testing.T, withWorker bool) *recheckRig {
	t.Helper()
	owner := pgtest.New(t)
	if err := migrate.Up(t.Context(), owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	ring, err := gateway.KeyringFromEnv(func(name string) (string, bool) {
		if name == gateway.EnvMasterKey {
			return base64.StdEncoding.EncodeToString(bytes32('r')), true
		}
		return "", false
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &recheckRig{owner: owner, ring: ring, hits: map[string]int{}}
	var client *keys.Client
	if withWorker {
		r.worker = workerkeys.Start(t, owner, ring)
		client = r.worker.Client(t, svcsig.AudienceWorkerGateway)
	}
	master := mustMaster(t)
	r.derived = mustDerived(t, master)
	handler, err := routes(dispatchPool(t, owner), config.Config{GatewayKey: master}, client, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = httptest.NewServer(httpserver.Protect(handler))
	t.Cleanup(r.srv.Close)
	return r
}

// provider starts the controlled provider and returns its base URL.
func (r *recheckRig) provider(t *testing.T) string {
	t.Helper()
	var p *httptest.Server
	p = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		raw, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.hits[key]++
		r.sent = append(r.sent, p.URL+" "+key)
		n := r.hits[key]
		r.mu.Unlock()
		status := 0
		if r.onHit != nil {
			status = r.onHit(key, n)
		}
		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"planned failure"}}`)
			return
		}
		if !bytes.Contains(raw, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":"from %s"}}]}`, key)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from %s\"}}]}\n\n", key)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(p.Close)
	return p.URL
}

func (r *recheckRig) hitsOf(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hits[key]
}

// account adds a saved openai_compat account on plan local with its sealed
// key and returns its id.
func (r *recheckRig) account(t *testing.T, owner, visibility string, teams []string, ref, key, baseURL string) string {
	t.Helper()
	return r.add(t, recheckAccount{owner: owner, visibility: visibility, teams: teams, ref: ref, sealed: key, url: baseURL})
}

// recheckAccount is one openai_compat account. An empty owner is a house
// account shared with everyone; an empty sealed key saves no credentials
// row; plan defaults to local and status to the table's default.
type recheckAccount struct {
	owner, visibility string
	teams             []string
	ref, sealed, url  string
	plan, status      string
	models            []string
}

func (r *recheckRig) add(t *testing.T, a recheckAccount) string {
	t.Helper()
	ctx := t.Context()
	if a.sealed != "" {
		r.reseal(t, a.ref, a.sealed)
	}
	if a.plan == "" {
		a.plan = "local"
	}
	if a.owner == "" {
		a.visibility = "everyone"
	}
	var id string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, adapter, credential_ref, plan_kind, house, base_url, status)
		VALUES (NULLIF($1, '')::uuid, $2, COALESCE($3::uuid[], '{}'), $4, 'openai_compat', $4, $5, $1 = '', $6, COALESCE(NULLIF($7, ''), 'Not connected'))
		RETURNING id::text`, a.owner, a.visibility, a.teams, a.ref, a.plan, a.url, a.status).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i, m := range a.models {
		r.exec(t, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, $3)`, id, m, i+1)
	}
	return id
}

// reseal saves key as ref's sealed credential, replacing any older one, as
// a key change does.
func (r *recheckRig) reseal(t *testing.T, ref, key string) {
	t.Helper()
	sealed, err := r.ring.SealCredential(context.Background(), ref, key)
	if err != nil {
		t.Error(err)
		return
	}
	r.exec(t, `
		INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (ref) DO UPDATE SET ciphertext = EXCLUDED.ciphertext, nonce = EXCLUDED.nonce, key_id = EXCLUDED.key_id,
		  wrapped_key = EXCLUDED.wrapped_key, wrap_nonce = EXCLUDED.wrap_nonce`,
		ref, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce)
}

// exec runs one statement as the owner. It may run inside a provider
// handler, so it reports with t.Error.
func (r *recheckRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.owner.Exec(context.Background(), sql, args...); err != nil {
		t.Error(err)
	}
}

// chat sends one signed Chat and returns the status and the body.
func (r *recheckRig) chat(t *testing.T, body map[string]any) (int, string) {
	t.Helper()
	const path = "/upmo.gateway.v1.Gateway/Chat"
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, r.srv.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := svcsig.SignRequest(r.derived, svcsig.AudienceGateway, http.MethodPost, path, "", raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

func (r *recheckRig) sentList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent)
}

type recheckLink struct {
	account, model string
	retries        int
}

func (r *recheckRig) route(t *testing.T, name string, links ...recheckLink) {
	t.Helper()
	ctx := t.Context()
	var route string
	if err := r.owner.QueryRow(ctx, `INSERT INTO gateway.routes (name, capability, installed) VALUES ($1, 'chat', true) RETURNING id::text`, name).Scan(&route); err != nil {
		t.Fatal(err)
	}
	for i, l := range links {
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO gateway.route_links (route_id, position, provider_account_id, model, retry_budget)
			VALUES ($1::uuid, $2, $3::uuid, $4, $5)`, route, i+1, l.account, l.model, l.retries); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *recheckRig) team(t *testing.T, name string, members ...string) string {
	t.Helper()
	var id string
	if err := r.owner.QueryRow(t.Context(), `INSERT INTO identity.teams (name) VALUES ($1) RETURNING id::text`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		r.join(t, id, m)
	}
	return id
}

func (r *recheckRig) join(t *testing.T, team, person string) {
	t.Helper()
	if _, err := r.owner.Exec(context.Background(), `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, team, person); err != nil {
		t.Error(err)
	}
}

func (r *recheckRig) leave(t *testing.T, team, person string) {
	t.Helper()
	if _, err := r.owner.Exec(context.Background(), `DELETE FROM identity.team_members WHERE team_id = $1::uuid AND user_id = $2::uuid`, team, person); err != nil {
		t.Error(err)
	}
}

// stream sends one signed ChatStream and returns its frames, one line per
// frame: "attempt <failed> <class> <next>", "delta", "done <model>" or
// "error <class> <model>". Consecutive deltas are one line.
func (r *recheckRig) stream(t *testing.T, body map[string]any) []string {
	t.Helper()
	const path = "/upmo.gateway.v1.Gateway/ChatStream"
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, r.srv.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := svcsig.SignRequest(r.derived, svcsig.AudienceGateway, http.MethodPost, path, "", raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("stream = %d %s", res.StatusCode, b)
	}
	var frames []string
	scan := bufio.NewScanner(res.Body)
	for scan.Scan() {
		var line struct {
			Attempt *struct {
				FailedModel  string `json:"failed_model"`
				FailureClass string `json:"failure_class"`
				NextModel    string `json:"next_model"`
			} `json:"attempt"`
			Delta *string `json:"delta"`
			Done  *struct {
				Model string `json:"model"`
			} `json:"done"`
			Error *struct {
				FailureClass string `json:"failure_class"`
				Model        string `json:"model"`
			} `json:"error"`
		}
		if err := json.Unmarshal(scan.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		var f string
		switch {
		case line.Attempt != nil:
			f = fmt.Sprintf("attempt %s %s %s", line.Attempt.FailedModel, line.Attempt.FailureClass, line.Attempt.NextModel)
		case line.Delta != nil:
			f = "delta"
		case line.Done != nil:
			f = "done " + line.Done.Model
		case line.Error != nil:
			f = fmt.Sprintf("error %s %s", line.Error.FailureClass, line.Error.Model)
		default:
			f = "other " + scan.Text()
		}
		if f == "delta" && len(frames) > 0 && frames[len(frames)-1] == "delta" {
			continue
		}
		frames = append(frames, f)
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return frames
}

// ledger returns every ledger row in id order as
// "<account> <class> latency=<bool> team=<id>".
func (r *recheckRig) ledger(t *testing.T) []string {
	t.Helper()
	rows, err := r.owner.Query(t.Context(), `
		SELECT provider_account_id::text, failure_class, latency_ms IS NOT NULL, COALESCE(owner_team_id::text, '')
		FROM gateway.ledger ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var account, class, team string
		var latency bool
		if err := rows.Scan(&account, &class, &latency, &team); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s latency=%t team=%s", account, class, latency, team))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// assertRefusalRow checks the one refusal row of account: model_access, no
// latency, no usage, no hold, no team, not charged.
func (r *recheckRig) assertRefusalRow(t *testing.T, account, model string) {
	t.Helper()
	var n int
	if err := r.owner.QueryRow(t.Context(), `
		SELECT count(*) FROM gateway.ledger
		WHERE provider_account_id = $1::uuid AND model = $2 AND failure_class = 'model_access'
		  AND latency_ms IS NULL
		  AND input_tokens = 0 AND output_tokens = 0 AND cache_read = 0 AND cache_write = 0 AND reasoning = 0
		  AND NOT usage_arrived AND hold_id IS NULL AND owner_team_id IS NULL AND NOT charged_to_limit`,
		account, model).Scan(&n); err != nil || n != 1 {
		t.Fatalf("refusal rows of %s = %d %v, want 1", account, n, err)
	}
}

// Invariants 1, 7 and 8: a person who loses the team mid-turn has the key
// read refused before the retry; the refusal books one model_access row,
// the walk moves on, and the account is neither cooled nor marked.
func TestGatewayRechecksTeamAccessBeforeEveryRequest(t *testing.T) {
	r := newRecheckRig(t)
	founder := chatAccountsPerson(t, r.owner, "founder", "owner")
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	t1 := r.team(t, "T1", person)
	url := r.provider(t)
	a := r.account(t, founder, "team", []string{t1}, "acct_a", "sk-a", url)
	b := r.account(t, founder, "everyone", nil, "acct_b", "sk-b", url)
	r.route(t, "draft", recheckLink{a, "m-a", 1}, recheckLink{b, "m-b", 0})
	r.onHit = func(key string, n int) int {
		if key == "sk-a" && n == 1 {
			r.leave(t, t1, person)
			return http.StatusInternalServerError
		}
		return 0
	}
	body := map[string]any{"route": "draft", "prompt": "hello", "user_id": person, "source": "chat"}

	frames := r.stream(t, body)
	if want := []string{"attempt m-a transient m-a", "attempt m-a model_access m-b", "delta", "done m-b"}; !slices.Equal(frames, want) {
		t.Fatalf("frames = %q, want %q", frames, want)
	}
	if r.hitsOf("sk-a") != 1 || r.hitsOf("sk-b") != 1 {
		t.Fatalf("hits sk-a=%d sk-b=%d, want 1 and 1", r.hitsOf("sk-a"), r.hitsOf("sk-b"))
	}
	want := []string{
		a + " transient latency=true team=" + t1,
		a + " model_access latency=false team=",
		b + "  latency=true team=",
	}
	if got := r.ledger(t); !slices.Equal(got, want) {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
	r.assertRefusalRow(t, a, "m-a")

	// Back on the team, the same turn reaches the account again: the refusal
	// opened no cooling gate.
	r.join(t, t1, person)
	if frames := r.stream(t, body); !slices.Equal(frames, []string{"delta", "done m-a"}) {
		t.Fatalf("second turn frames = %q", frames)
	}
	if r.hitsOf("sk-a") != 2 {
		t.Fatalf("sk-a hits = %d, want 2", r.hitsOf("sk-a"))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status string
		if err := r.owner.QueryRow(t.Context(), `SELECT status FROM gateway.provider_accounts WHERE id = $1::uuid`, a).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "Key rejected" {
			t.Fatal("the refusal marked the account Key rejected")
		}
		if status == "Connected" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("account status = %q, want Connected", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
// keyLink is the link a direct DispatchKeys.Read is for: account id on the
// rig's openai_compat provider at url, plan local unless given.
func keyLink(id, ref, url, plan string) domain.Link {
	if plan == "" {
		plan = "local"
	}
	return domain.Link{Account: domain.Account{ID: id, CredentialRef: ref, Adapter: "openai_compat", BaseURL: url, PlanKind: plan}}
}

// dispatchKeys is the production key read on the upmo_gateway login, with
// the rig's worker when it has one.
func (r *recheckRig) dispatchKeys(t *testing.T) gateway.DispatchKeys {
	t.Helper()
	k := gateway.DispatchKeys{Pool: dispatchPool(t, r.owner), Env: secretchain.EnvSecrets{}}
	if r.worker != nil {
		k.Unwrap = r.worker.Client(t, svcsig.AudienceWorkerGateway)
	}
	return k
}

// Invariant 2: teams are read fresh on every request and narrowed by the
// caller's team; the ledger row names the team that authorized it.
func TestGatewayLedgerCreditsTheTeamThatAuthorizedTheRequest(t *testing.T) {
	setup := func(t *testing.T) (r *recheckRig, person, t1, t2, a, url string) {
		r = newRecheckRig(t)
		founder := chatAccountsPerson(t, r.owner, "founder", "owner")
		person = chatAccountsPerson(t, r.owner, "alice", "member")
		t1, t2 = r.team(t, "T1", person), r.team(t, "T2", person)
		if t2 < t1 {
			t1, t2 = t2, t1
		}
		url = r.provider(t)
		a = r.account(t, founder, "team", []string{t1, t2}, "acct_a", "sk-a", url)
		r.route(t, "draft", recheckLink{a, "m-a", 1})
		return r, person, t1, t2, a, url
	}

	t.Run("fresh teams", func(t *testing.T) {
		r, person, t1, t2, a, _ := setup(t)
		r.onHit = func(key string, n int) int {
			if key == "sk-a" && n == 1 {
				r.leave(t, t1, person)
				return http.StatusInternalServerError
			}
			return 0
		}
		if code, out := r.chat(t, map[string]any{"route": "draft", "prompt": "hello", "user_id": person, "source": "chat"}); code != http.StatusOK || !strings.Contains(out, "from sk-a") {
			t.Fatalf("chat = %d %s", code, out)
		}
		if r.hitsOf("sk-a") != 2 {
			t.Fatalf("sk-a hits = %d, want 2", r.hitsOf("sk-a"))
		}
		want := []string{a + " transient latency=true team=" + t1, a + "  latency=true team=" + t2}
		if got := r.ledger(t); !slices.Equal(got, want) {
			t.Fatalf("ledger = %q, want %q", got, want)
		}
	})

	t.Run("narrowed team lost mid-turn", func(t *testing.T) {
		r, person, t1, t2, a, url := setup(t)
		r.onHit = func(key string, n int) int {
			if key == "sk-a" && n == 1 {
				r.leave(t, t2, person)
				return http.StatusInternalServerError
			}
			return 0
		}
		if code, out := r.chat(t, map[string]any{"route": "draft", "prompt": "hello", "user_id": person, "team_id": t2, "source": "chat"}); code == http.StatusOK {
			t.Fatalf("chat = %d %s, want a failure", code, out)
		}
		if r.hitsOf("sk-a") != 1 {
			t.Fatalf("sk-a hits = %d, want 1", r.hitsOf("sk-a"))
		}
		want := []string{a + " transient latency=true team=" + t2, a + " model_access latency=false team="}
		if got := r.ledger(t); !slices.Equal(got, want) {
			t.Fatalf("ledger = %q, want %q", got, want)
		}
		r.assertRefusalRow(t, a, "m-a")

		// A team id that is not a UUID narrows to no team: refused, though
		// the person is still on T1. With no team the key opens via T1.
		reader := r.dispatchKeys(t)
		link := keyLink(a, "acct_a", url, "")
		if _, err := reader.Read(t.Context(), gatewayapp.KeyRequest{Mode: gatewayapp.KeyPerson, Link: link, Person: person, TeamID: "not-a-uuid"}); !errors.Is(err, gatewayapp.ErrKeyRefused) {
			t.Fatalf("Read with team not-a-uuid = %v, want ErrKeyRefused", err)
		}
		got, err := reader.Read(t.Context(), gatewayapp.KeyRequest{Mode: gatewayapp.KeyPerson, Link: link, Person: person})
		if err != nil || got.Secret != "sk-a" || got.ViaTeam != t1 {
			t.Fatalf("Read with no team = %+v %v, want sk-a via %s", got, err, t1)
		}
	})
}

// setMemberProviders turns the workspace's member providers on or off.
func (r *recheckRig) setMemberProviders(t *testing.T, allow bool) {
	t.Helper()
	r.exec(t, `
		INSERT INTO identity.workspace (allow_member_providers) VALUES ($1)
		ON CONFLICT (id) DO UPDATE SET allow_member_providers = EXCLUDED.allow_member_providers`, allow)
}

// Invariant 3: the private-account rule is judged for the person the call
// is for: a member loses their own account when member providers turn off,
// a settings manager keeps theirs, by the admin role or a custom role.
func TestGatewayRefusesAPrivateAccountWhenMemberProvidersTurnOff(t *testing.T) {
	r := newRecheckRig(t)
	chatAccountsPerson(t, r.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	manager := chatAccountsPerson(t, r.owner, "maria", "admin")
	var custom string
	if err := r.owner.QueryRow(t.Context(), `
		WITH role AS (INSERT INTO identity.roles (name, permissions) VALUES ('Settings', ARRAY['settings:manage']) RETURNING id)
		INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
		SELECT 'carla@example.com', sha256(convert_to('carla@example.com', 'UTF8')), 'k1', 'carla', id, now() FROM role
		RETURNING id::text`).Scan(&custom); err != nil {
		t.Fatal(err)
	}
	url := r.provider(t)
	p := r.account(t, person, "private", nil, "own_p", "sk-p", url)
	m := r.account(t, manager, "private", nil, "own_m", "sk-m", url)
	c := r.account(t, custom, "private", nil, "own_c", "sk-c", url)
	r.route(t, "mine-p", recheckLink{p, "m-p", 1})
	r.route(t, "mine-m", recheckLink{m, "m-m", 1})
	r.route(t, "mine-c", recheckLink{c, "m-c", 1})
	r.onHit = func(key string, n int) int {
		if n == 1 {
			r.setMemberProviders(t, false)
			return http.StatusInternalServerError
		}
		return 0
	}

	if code, out := r.chat(t, map[string]any{"route": "mine-p", "prompt": "hello", "user_id": person, "source": "chat"}); code == http.StatusOK {
		t.Fatalf("member chat = %d %s, want a failure", code, out)
	}
	if code, out := r.chat(t, map[string]any{"route": "mine-m", "prompt": "hello", "user_id": manager, "source": "chat"}); code != http.StatusOK || !strings.Contains(out, "from sk-m") {
		t.Fatalf("manager chat = %d %s", code, out)
	}
	if code, out := r.chat(t, map[string]any{"route": "mine-c", "prompt": "hello", "user_id": custom, "source": "chat"}); code != http.StatusOK || !strings.Contains(out, "from sk-c") {
		t.Fatalf("custom role chat = %d %s", code, out)
	}
	if r.hitsOf("sk-p") != 1 || r.hitsOf("sk-m") != 2 || r.hitsOf("sk-c") != 2 {
		t.Fatalf("hits sk-p=%d sk-m=%d sk-c=%d, want 1, 2 and 2", r.hitsOf("sk-p"), r.hitsOf("sk-m"), r.hitsOf("sk-c"))
	}
	want := []string{
		p + " transient latency=true team=",
		p + " model_access latency=false team=",
		m + " transient latency=true team=",
		m + "  latency=true team=",
		c + " transient latency=true team=",
		c + "  latency=true team=",
	}
	if got := r.ledger(t); !slices.Equal(got, want) {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
	r.assertRefusalRow(t, p, "m-p")
}

// Invariant 4: a BYO read needs the account's id, ref, enabled and not
// house; a house read needs id, ref, enabled and house; both before any
// key backend.
func TestGatewayRechecksByoAndHouseAccounts(t *testing.T) {
	t.Setenv("UPMO_CREDENTIAL_house_one", "sk-h1")
	t.Setenv("UPMO_CREDENTIAL_house_two", "sk-h2")
	r := newRecheckRig(t)
	chatAccountsPerson(t, r.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	url := r.provider(t)
	byo := r.account(t, person, "private", nil, "byo_p", "sk-p", url)
	h1 := r.add(t, recheckAccount{ref: "house_one", url: url})
	h2 := r.add(t, recheckAccount{ref: "house_two", url: url})
	r.route(t, "byo", recheckLink{byo, "m-p", 1})
	r.route(t, "house", recheckLink{h1, "m-h1", 1}, recheckLink{h2, "m-h2", 0})
	r.onHit = func(key string, n int) int {
		switch {
		case key == "sk-p" && n == 1:
			r.exec(t, `UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, byo)
			return http.StatusInternalServerError
		case key == "sk-h1" && n == 1:
			r.exec(t, `UPDATE gateway.provider_accounts SET credential_ref = 'house_two' WHERE id = $1::uuid`, h1)
			return http.StatusInternalServerError
		}
		return 0
	}

	if code, out := r.chat(t, map[string]any{"route": "byo", "prompt": "hello", "credential_ref": "byo_p", "user_id": person, "source": "chat"}); code == http.StatusOK {
		t.Fatalf("byo chat = %d %s, want a failure", code, out)
	}
	if code, out := r.chat(t, map[string]any{"route": "house", "prompt": "hello", "source": "system"}); code != http.StatusOK || !strings.Contains(out, "from sk-h2") {
		t.Fatalf("house chat = %d %s", code, out)
	}
	if r.hitsOf("sk-p") != 1 || r.hitsOf("sk-h1") != 1 || r.hitsOf("sk-h2") != 1 {
		t.Fatalf("hits sk-p=%d sk-h1=%d sk-h2=%d, want 1, 1, 1", r.hitsOf("sk-p"), r.hitsOf("sk-h1"), r.hitsOf("sk-h2"))
	}
	want := []string{
		byo + " transient latency=true team=",
		byo + " model_access latency=false team=",
		h1 + " transient latency=true team=",
		h1 + " model_access latency=false team=",
		h2 + "  latency=true team=",
	}
	if got := r.ledger(t); !slices.Equal(got, want) {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
	r.assertRefusalRow(t, byo, "m-p")
	r.assertRefusalRow(t, h1, "m-h1")

	// Direct: a mode must match the account's house flag.
	r.exec(t, `UPDATE gateway.provider_accounts SET enabled = true WHERE id = $1::uuid`, byo)
	reader := r.dispatchKeys(t)
	read := func(mode gatewayapp.KeyMode, id, ref string) (string, error) {
		got, err := reader.Read(t.Context(), gatewayapp.KeyRequest{Mode: mode, Link: keyLink(id, ref, url, "")})
		return got.Secret, err
	}
	if _, err := read(gatewayapp.KeyBYO, h2, "house_two"); !errors.Is(err, gatewayapp.ErrKeyRefused) {
		t.Fatalf("BYO read of house account = %v, want ErrKeyRefused", err)
	}
	if _, err := read(gatewayapp.KeyHouse, byo, "byo_p"); !errors.Is(err, gatewayapp.ErrKeyRefused) {
		t.Fatalf("house read of a person's account = %v, want ErrKeyRefused", err)
	}
	if got, err := read(gatewayapp.KeyHouse, h2, "house_two"); err != nil || got != "sk-h2" {
		t.Fatalf("house read of house account = %q %v", got, err)
	}
	if got, err := read(gatewayapp.KeyBYO, byo, "byo_p"); err != nil || got != "sk-p" {
		t.Fatalf("BYO read of a person's account = %q %v", got, err)
	}
	// A ref longer than 64 characters is as valid here as in storage and
	// the env and Vault backends.
	long := strings.Repeat("h", 65)
	hl := r.add(t, recheckAccount{ref: long, sealed: "sk-long", url: url})
	if got, err := read(gatewayapp.KeyHouse, hl, long); err != nil || got != "sk-long" {
		t.Fatalf("house read with a 65-character ref = %q %v", got, err)
	}
}

// Invariant 6: access, endpoint and payload come from one commit, so a key
// resealed together with an endpoint move never goes to the old endpoint.
func TestGatewayNeverSendsARotatedKeyToAMovedEndpoint(t *testing.T) {
	r := newRecheckRig(t)
	chatAccountsPerson(t, r.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	u1, u2 := r.provider(t), r.provider(t)
	a := r.account(t, person, "private", nil, "own_p", "sk-old", u1)
	r.route(t, "mine", recheckLink{a, "m-p", 1})
	sealed, err := r.ring.SealCredential(t.Context(), "own_p", "sk-new")
	if err != nil {
		t.Fatal(err)
	}
	r.onHit = func(key string, n int) int {
		if key == "sk-old" && n == 1 {
			ctx := context.Background()
			tx, err := r.owner.Begin(ctx)
			if err != nil {
				t.Error(err)
				return http.StatusInternalServerError
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `UPDATE gateway.provider_accounts SET base_url = $2 WHERE id = $1::uuid`, a, u2); err != nil {
				t.Error(err)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE gateway.credentials SET ciphertext = $2, nonce = $3, key_id = $4, wrapped_key = $5, wrap_nonce = $6 WHERE ref = $1`,
				"own_p", sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
				t.Error(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Error(err)
			}
			return http.StatusInternalServerError
		}
		return 0
	}

	if code, out := r.chat(t, map[string]any{"route": "mine", "prompt": "hello", "user_id": person, "source": "chat"}); code == http.StatusOK {
		t.Fatalf("chat = %d %s, want a failure", code, out)
	}
	if got := r.sentList(); !slices.Equal(got, []string{u1 + " sk-old"}) {
		t.Fatalf("provider requests = %q, want only %s sk-old", got, u1)
	}
	want := []string{a + " transient latency=true team=", a + " model_access latency=false team="}
	if got := r.ledger(t); !slices.Equal(got, want) {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
	r.assertRefusalRow(t, a, "m-p")
}

// Invariant 7: the key is read before the hold is reserved, so a refused
// account never meets the person's spent limit.
func TestGatewayReadsTheKeyBeforeReserve(t *testing.T) {
	r := newRecheckRig(t)
	founder := chatAccountsPerson(t, r.owner, "founder", "owner")
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	t1 := r.team(t, "T1", person)
	url := r.provider(t)
	l := r.account(t, person, "private", nil, "own_l", "sk-l", url)
	a := r.add(t, recheckAccount{owner: founder, visibility: "team", teams: []string{t1}, ref: "team_a", sealed: "sk-a", url: url, plan: "metered"})
	c := r.add(t, recheckAccount{ref: "house_c", sealed: "sk-c", url: url})
	r.route(t, "draft", recheckLink{l, "m-l", 0}, recheckLink{a, "m-a", 0}, recheckLink{c, "m-c", 0})
	r.exec(t, `INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('person', $1::uuid, 0)`, person)
	r.onHit = func(key string, _ int) int {
		if key == "sk-l" {
			r.leave(t, t1, person)
			return http.StatusInternalServerError
		}
		return 0
	}

	frames := r.stream(t, map[string]any{"route": "draft", "prompt": "hello", "user_id": person, "source": "chat"})
	if want := []string{"attempt m-l transient m-a", "attempt m-a model_access m-c", "delta", "done m-c"}; !slices.Equal(frames, want) {
		t.Fatalf("frames = %q, want %q", frames, want)
	}
	if r.hitsOf("sk-a") != 0 || r.hitsOf("sk-c") != 1 {
		t.Fatalf("hits sk-a=%d sk-c=%d, want 0 and 1", r.hitsOf("sk-a"), r.hitsOf("sk-c"))
	}
	r.assertRefusalRow(t, a, "m-a")
}

// Invariant 9: while access holds, the next request reads the key again and
// sends a key that was rotated in between.
func TestGatewayUsesARotatedKeyOnTheNextRequest(t *testing.T) {
	r := newRecheckRig(t)
	chatAccountsPerson(t, r.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	url := r.provider(t)
	a := r.account(t, person, "private", nil, "own_p", "sk-old", url)
	r.route(t, "mine", recheckLink{a, "m-p", 1})
	r.onHit = func(key string, n int) int {
		if key == "sk-old" && n == 1 {
			r.reseal(t, "own_p", "sk-new")
			return http.StatusInternalServerError
		}
		return 0
	}

	if code, out := r.chat(t, map[string]any{"route": "mine", "prompt": "hello", "user_id": person, "source": "chat"}); code != http.StatusOK || !strings.Contains(out, "from sk-new") {
		t.Fatalf("chat = %d %s", code, out)
	}
	if got := r.sentList(); !slices.Equal(got, []string{url + " sk-old", url + " sk-new"}) {
		t.Fatalf("provider requests = %q, want sk-old then sk-new", got)
	}
	want := []string{a + " transient latency=true team=", a + "  latency=true team="}
	if got := r.ledger(t); !slices.Equal(got, want) {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
}

// Invariant 10: the key backends run only after the access check allows,
// in order environment, sealed row through the worker, Vault; an allowed
// account with no sealed row still works.
func TestGatewayKeyBackendsRunOnlyAfterTheCheck(t *testing.T) {
	var vaultMu sync.Mutex
	vaultHits := map[string]int{}
	vaultValues := map[string]string{"vault_only": "sk-vault", "own_p": "sk-p-vault", "house_sealed": "sk-sealed-vault"}
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ref := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		vaultMu.Lock()
		vaultHits[ref]++
		vaultMu.Unlock()
		v, ok := vaultValues[ref]
		if !ok {
			http.NotFound(w, req)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]any{"value": v}}})
	}))
	t.Cleanup(vault.Close)
	hitsOfVault := func(ref string) int {
		vaultMu.Lock()
		defer vaultMu.Unlock()
		return vaultHits[ref]
	}
	t.Setenv("UPMO_ENV", "development")
	t.Setenv("UPMO_VAULT_ADDR", vault.URL)
	t.Setenv("UPMO_VAULT_TOKEN", "vault-test-token")
	t.Setenv("UPMO_CREDENTIAL_env_only", "sk-env")
	t.Setenv("UPMO_CREDENTIAL_env_h", "sk-env-h")

	// A gateway with no worker client.
	r := newRecheckRigWith(t, false)
	url := r.provider(t)
	envOnly := r.add(t, recheckAccount{ref: "env_only", url: url})
	vaultOnly := r.add(t, recheckAccount{ref: "vault_only", url: url})
	h := r.add(t, recheckAccount{ref: "env_h", url: url})
	sealedHouse := r.add(t, recheckAccount{ref: "house_sealed", sealed: "sk-sealed", url: url})
	r.route(t, "env", recheckLink{envOnly, "m-env", 0})
	r.route(t, "vault", recheckLink{vaultOnly, "m-vault", 0})
	r.route(t, "env-h", recheckLink{h, "m-h", 1})
	r.route(t, "sealed", recheckLink{sealedHouse, "m-sealed", 0})
	r.onHit = func(key string, n int) int {
		if key == "sk-env-h" && n == 1 {
			r.exec(t, `UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, h)
			return http.StatusInternalServerError
		}
		return 0
	}
	house := func(route string) (int, string) {
		return r.chat(t, map[string]any{"route": route, "prompt": "hello", "source": "system"})
	}

	// (a) An environment key with no sealed row.
	if code, out := house("env"); code != http.StatusOK || !strings.Contains(out, "from sk-env") {
		t.Fatalf("env chat = %d %s", code, out)
	}
	// (b) A Vault key with no environment value and no sealed row.
	if code, out := house("vault"); code != http.StatusOK || !strings.Contains(out, "from sk-vault") || hitsOfVault("vault_only") != 1 {
		t.Fatalf("vault chat = %d %s, vault hits %d", code, out, hitsOfVault("vault_only"))
	}
	// (c) An environment key is not read once the account is disabled.
	if code, out := house("env-h"); code == http.StatusOK {
		t.Fatalf("env-h chat = %d %s, want a failure", code, out)
	}
	if r.hitsOf("sk-env-h") != 1 {
		t.Fatalf("sk-env-h hits = %d, want 1", r.hitsOf("sk-env-h"))
	}
	r.assertRefusalRow(t, h, "m-h")
	// (e) With no worker client a sealed row is skipped and Vault answers.
	if code, out := house("sealed"); code != http.StatusOK || !strings.Contains(out, "from sk-sealed-vault") {
		t.Fatalf("sealed chat with no worker = %d %s", code, out)
	}

	// (d) A sealed row the worker cannot open fails closed: Vault is not
	// tried and the provider is not called.
	w := newRecheckRig(t)
	chatAccountsPerson(t, w.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, w.owner, "alice", "member")
	wurl := w.provider(t)
	p := w.account(t, person, "private", nil, "own_p", "sk-p", wurl)
	w.route(t, "mine", recheckLink{p, "m-p", 0})
	w.worker.Stop()
	if code, out := w.chat(t, map[string]any{"route": "mine", "prompt": "hello", "user_id": person, "source": "chat"}); code == http.StatusOK {
		t.Fatalf("chat with the worker stopped = %d %s, want a failure", code, out)
	}
	if got := w.sentList(); len(got) != 0 || hitsOfVault("own_p") != 0 {
		t.Fatalf("provider requests %q, vault hits %d, want none", got, hitsOfVault("own_p"))
	}
	if got := w.ledger(t); !slices.Equal(got, []string{p + " credential latency=false team="}) {
		t.Fatalf("ledger = %q, want one credential row", got)
	}
}

// Invariant 14: an implicit turn sends at most 12 completion requests, the
// pin's included.
func TestGatewayImplicitTurnSendsAtMostTwelveCompletions(t *testing.T) {
	r := newRecheckRig(t)
	founder := chatAccountsPerson(t, r.owner, "founder", "owner")
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	url := r.provider(t)
	// The pin's account is Not connected: the pin still resolves it, the
	// implicit route leaves it out, so the pin keeps the default budget.
	pin := r.add(t, recheckAccount{owner: founder, visibility: "everyone", ref: "pin_acct", sealed: "sk-pin", url: url, models: []string{"m-pin"}})
	for i := 1; i <= 11; i++ {
		r.add(t, recheckAccount{owner: founder, visibility: "everyone", ref: fmt.Sprintf("e%02d", i), sealed: fmt.Sprintf("sk-%02d", i),
			url: url, status: "Connected", models: []string{fmt.Sprintf("m-%02d", i)}})
	}
	r.onHit = func(string, int) int { return http.StatusInternalServerError }

	frames := r.stream(t, map[string]any{
		"route": "chat", "default_route": true, "prompt": "hello", "user_id": person, "source": "chat",
		"pin": map[string]any{"account_id": pin, "model": "m-pin"},
	})
	if got := len(r.sentList()); got != 12 {
		t.Fatalf("completion requests = %d, want 12", got)
	}
	if got := len(r.ledger(t)); got != 12 {
		t.Fatalf("ledger rows = %d, want 12", got)
	}
	if r.hitsOf("sk-pin") != 2 || r.hitsOf("sk-10") != 1 || r.hitsOf("sk-11") != 0 {
		t.Fatalf("hits pin=%d sk-10=%d sk-11=%d, want 2, 1, 0", r.hitsOf("sk-pin"), r.hitsOf("sk-10"), r.hitsOf("sk-11"))
	}
	if n := len(frames); n < 2 || frames[n-2] != "attempt m-10 transient " || frames[n-1] != "error transient m-10" {
		t.Fatalf("frames = %q, want the last attempt to name no next model", frames)
	}
}

// chargedRows returns account's ledger rows in id order as
// "charged=<bool> hold=<bool>".
func (r *recheckRig) chargedRows(t *testing.T, account string) []string {
	t.Helper()
	rows, err := r.owner.Query(t.Context(), `
		SELECT charged_to_limit, hold_id IS NOT NULL FROM gateway.ledger
		WHERE provider_account_id = $1::uuid ORDER BY id`, account)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var charged, hold bool
		if err := rows.Scan(&charged, &hold); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("charged=%t hold=%t", charged, hold))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A private metered account shared mid-turn is reserved and booked by the
// visibility of the key read that authorized the retry: under a spent limit
// the retry is refused, under room it holds and is charged.
func TestGatewayBillsARetryByTheVisibilityItsKeyReadSaw(t *testing.T) {
	r := newRecheckRig(t)
	chatAccountsPerson(t, r.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	url := r.provider(t)
	p := r.add(t, recheckAccount{owner: person, visibility: "private", ref: "own_p", sealed: "sk-p", url: url, plan: "metered"})
	r.route(t, "mine", recheckLink{p, "m-p", 1})
	r.exec(t, `INSERT INTO gateway.usage_limits (kind, subject_id, amount_micro_usd) VALUES ('person', $1::uuid, 0)`, person)
	r.onHit = func(key string, n int) int {
		if key == "sk-p" && n <= 2 {
			r.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'everyone' WHERE id = $1::uuid`, p)
			return http.StatusInternalServerError
		}
		return 0
	}
	body := map[string]any{"route": "mine", "prompt": "hello", "user_id": person, "source": "chat"}

	if code, out := r.chat(t, body); code != http.StatusTooManyRequests {
		t.Fatalf("chat under a spent limit = %d %s, want 429", code, out)
	}
	if r.hitsOf("sk-p") != 1 {
		t.Fatalf("sk-p hits = %d, want 1", r.hitsOf("sk-p"))
	}
	if got, want := r.chargedRows(t, p), []string{"charged=false hold=false"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}

	r.exec(t, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, p)
	r.exec(t, `UPDATE gateway.usage_limits SET amount_micro_usd = 1000000000 WHERE kind = 'person' AND subject_id = $1::uuid`, person)
	if code, out := r.chat(t, body); code != http.StatusOK || !strings.Contains(out, "from sk-p") {
		t.Fatalf("chat with room = %d %s", code, out)
	}
	if r.hitsOf("sk-p") != 3 {
		t.Fatalf("sk-p hits = %d, want 3", r.hitsOf("sk-p"))
	}
	want := []string{"charged=false hold=false", "charged=false hold=false", "charged=true hold=true"}
	if got := r.chargedRows(t, p); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

// rotatingKeys runs before ahead of the first unwrap, so a rotation commits
// between the SQL read and the unwrap.
type rotatingKeys struct {
	gateway.DataKeys
	before func()
	calls  int
}

func (k *rotatingKeys) UnwrapCredential(ctx context.Context, ref string) ([]byte, error) {
	k.calls++
	if k.calls == 1 {
		k.before()
	}
	return k.DataKeys.UnwrapCredential(ctx, ref)
}

// A payload that does not open with its data key is read again once, with
// access checked again: a rotation in between serves the new key, a
// revocation in between is a refusal.
func TestGatewayRereadsAKeyRotatedBeforeItsUnwrap(t *testing.T) {
	r := newRecheckRig(t)
	chatAccountsPerson(t, r.owner, "founder", "owner") // an install needs a joined owner
	person := chatAccountsPerson(t, r.owner, "alice", "member")
	url := r.provider(t)
	a := r.account(t, person, "private", nil, "own_a", "sk-old", url)
	b := r.account(t, person, "private", nil, "own_b", "sk-b", url)
	reader := r.dispatchKeys(t)
	worker := reader.Unwrap

	rotate := &rotatingKeys{DataKeys: worker, before: func() { r.reseal(t, "own_a", "sk-new") }}
	reader.Unwrap = rotate
	got, err := reader.Read(t.Context(), gatewayapp.KeyRequest{Mode: gatewayapp.KeyPerson, Link: keyLink(a, "own_a", url, ""), Person: person})
	if err != nil || got.Secret != "sk-new" || got.Visibility != "private" || rotate.calls != 2 {
		t.Fatalf("Read across a rotation = %+v %v, unwraps %d, want sk-new, private and 2", got, err, rotate.calls)
	}

	revoke := &rotatingKeys{DataKeys: worker, before: func() {
		r.reseal(t, "own_b", "sk-b2")
		r.exec(t, `UPDATE gateway.provider_accounts SET enabled = false WHERE id = $1::uuid`, b)
	}}
	reader.Unwrap = revoke
	if _, err := reader.Read(t.Context(), gatewayapp.KeyRequest{Mode: gatewayapp.KeyPerson, Link: keyLink(b, "own_b", url, ""), Person: person}); !errors.Is(err, gatewayapp.ErrKeyRefused) || revoke.calls != 1 {
		t.Fatalf("Read across a revocation = %v, unwraps %d, want ErrKeyRefused and 1", err, revoke.calls)
	}
}
