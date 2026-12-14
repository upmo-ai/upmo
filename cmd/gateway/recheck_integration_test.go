//go:build integration

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	"github.com/upmo-ai/upmo/internal/platform/config"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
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

	mu   sync.Mutex
	hits map[string]int
	// onHit runs before the provider answers a key's request; it returns the
	// status to answer, or 0 for a streamed reply.
	onHit func(key string, n int) int
}

func newRecheckRig(t *testing.T) *recheckRig {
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
	worker := workerkeys.Start(t, owner, ring)
	master := mustMaster(t)
	r.derived = mustDerived(t, master)
	handler, err := routes(dispatchPool(t, owner), config.Config{GatewayKey: master}, worker.Client(t, svcsig.AudienceWorkerGateway), nil, nil, nil)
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
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		r.mu.Lock()
		r.hits[key]++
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
	ctx := t.Context()
	sealed, err := r.ring.SealCredential(ctx, ref, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.credentials (ref, ciphertext, nonce, key_id, wrapped_key, wrap_nonce) VALUES ($1, $2, $3, $4, $5, $6)`,
		ref, sealed.Ciphertext, sealed.Nonce, sealed.KeyID, sealed.WrappedKey, sealed.WrapNonce); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, team_ids, name, adapter, credential_ref, plan_kind, house, base_url)
		VALUES ($1::uuid, $2, COALESCE($3::uuid[], '{}'), $4, 'openai_compat', $4, 'local', false, $5)
		RETURNING id::text`, owner, visibility, teams, ref, baseURL).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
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
