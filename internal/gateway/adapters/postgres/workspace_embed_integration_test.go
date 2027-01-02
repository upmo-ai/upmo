//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	"github.com/upmo-ai/upmo/internal/gateway/adapters/postgres"
	"github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/secretchain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	wsPerson = "018f3b2c-7a10-7c4a-8e11-a0000000000a"
	wsHouse  = "018f3b2c-7a10-7c4a-8e11-a00000000001" // house account H, model m1
	wsShared = "018f3b2c-7a10-7c4a-8e11-a00000000002" // a person's account shared with everyone, model m1
	wsOther  = "018f3b2c-7a10-7c4a-8e11-a00000000003" // another house account, model m-other
)

// wsWorld is the gateway as it runs: the store and the key read on a real
// upmo_gateway login, the HTTP handler in front, and a recording adapter
// behind it.
type wsWorld struct {
	owner   *pgxpool.Pool
	gw      *pgxpool.Pool
	mux     *http.ServeMux
	adapter *pinAdapter
}

func newWSWorld(t *testing.T) wsWorld {
	t.Helper()
	t.Setenv("UPMO_CREDENTIAL_ws_house", "sk-house")
	t.Setenv("UPMO_CREDENTIAL_ws_shared", "sk-shared")
	t.Setenv("UPMO_CREDENTIAL_ws_other", "sk-other")
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := migrate.Up(ctx, owner, gateway.Schema, gateway.Migrations()); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct{ id, owner, name, ref, model string }{
		{wsHouse, "", "ws-house", "ws_house", "m1"},
		{wsShared, wsPerson, "ws-shared", "ws_shared", "m1"},
		{wsOther, "", "ws-other", "ws_other", "m-other"},
	} {
		if _, err := owner.Exec(ctx, `
			INSERT INTO gateway.provider_accounts (id, owner_user_id, name, adapter, credential_ref, plan_kind, house, visibility)
			VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, 'fake', $4, 'local', $2 = '', 'everyone')`,
			a.id, a.owner, a.name, a.ref); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `
			INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, $2, 1)`, a.id, a.model); err != nil {
			t.Fatal(err)
		}
	}
	gw := pgtest.Login(t, owner, "upmo_gateway")
	store := postgres.Store{Pool: gw}
	adapter := &pinAdapter{}
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: app.Dispatch{
		Routes:    store,
		Workspace: store,
		Ledger:    store,
		Limits:    store,
		Secrets:   gateway.DispatchKeys{Pool: gw, Env: secretchain.EnvSecrets{}},
		Embed:     map[string]app.Embedder{domain.AdapterFake: adapter},
	}}.Mount(mux)
	return wsWorld{owner: owner, gw: gw, mux: mux, adapter: adapter}
}

func (w wsWorld) embed(t *testing.T, body string) (int, string, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	w.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, httpapi.PathEmbed, strings.NewReader(body)))
	var out map[string]any
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, strings.TrimSpace(rec.Body.String()), out
}

type wsLedgerRow struct{ route, account, user, source, model string }

func (w wsWorld) ledger(t *testing.T) []wsLedgerRow {
	t.Helper()
	rows, err := w.owner.Query(context.Background(), `
		SELECT route || '#' || link_position, COALESCE(provider_account_id::text, ''), COALESCE(user_id::text, ''), source, model
		FROM gateway.ledger ORDER BY at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []wsLedgerRow
	for rows.Next() {
		var r wsLedgerRow
		if err := rows.Scan(&r.route, &r.account, &r.user, &r.source, &r.model); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func vectorCount(out map[string]any) int {
	vectors, _ := out["vectors"].([]any)
	return len(vectors)
}

// UPM-338 3.a, 3.b and 3.d: a call without a route embeds with the
// workspace's account and model, and books it under route
// workspace:embedding at position 0 for its person and source.
func TestEmbedUsesWorkspaceModel(t *testing.T) {
	w := newWSWorld(t)
	pgtest.SetEmbeddingModel(t, w.owner, wsHouse, "m1")

	status, body, out := w.embed(t, `{"inputs":["Ada prefers tea","Lee prefers coffee"],"user_id":"`+wsPerson+`","source":"knowledge"}`)
	if status != http.StatusOK || out["model"] != "m1" || vectorCount(out) != 2 {
		t.Fatalf("person call = %d %q model=%v vectors=%d, want 200 m1 2", status, body, out["model"], vectorCount(out))
	}
	status, body, out = w.embed(t, `{"inputs":["system text"],"source":"system"}`)
	if status != http.StatusOK || out["model"] != "m1" || vectorCount(out) != 1 {
		t.Fatalf("system call = %d %q model=%v vectors=%d, want 200 m1 1", status, body, out["model"], vectorCount(out))
	}
	status, body, out = w.embed(t, `{"inputs":["named"],"user_id":"`+wsPerson+`","source":"memory","account_id":"`+wsOther+`","model":"m-other"}`)
	if status != http.StatusOK || out["model"] != "m1" || vectorCount(out) != 1 {
		t.Fatalf("call naming another account = %d %q model=%v vectors=%d, want 200 m1 1", status, body, out["model"], vectorCount(out))
	}
	if got := w.adapter.models() + " " + w.adapter.keysSpent(); got != "m1,m1,m1 sk-house,sk-house,sk-house" {
		t.Fatalf("adapter calls = %s, want m1 three times on sk-house", got)
	}
	want := []wsLedgerRow{
		{"workspace:embedding#0", wsHouse, wsPerson, "knowledge", "m1"},
		{"workspace:embedding#0", wsHouse, "", "system", "m1"},
		{"workspace:embedding#0", wsHouse, wsPerson, "memory", "m1"},
	}
	got := w.ledger(t)
	if len(got) != len(want) {
		t.Fatalf("ledger = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ledger = %+v, want %+v", got, want)
		}
	}
}

// UPM-338 3.a through the real mount: the gateway process wires the
// workspace model into its own dispatch.
func TestMountedEmbedUsesWorkspaceModel(t *testing.T) {
	w := newWSWorld(t)
	pgtest.SetEmbeddingModel(t, w.owner, wsHouse, "m1")
	w.mux = http.NewServeMux()
	gateway.Mount(w.mux, w.gw, gateway.DispatchKeys{Pool: w.gw, Env: secretchain.EnvSecrets{}}, nil)
	status, body, out := w.embed(t, `{"inputs":["Ada prefers tea"],"user_id":"`+wsPerson+`","source":"knowledge"}`)
	if status != http.StatusOK || out["model"] != "m1" || vectorCount(out) != 1 {
		t.Fatalf("mounted embed = %d %q model=%v vectors=%d, want 200 m1 1", status, body, out["model"], vectorCount(out))
	}
	want := wsLedgerRow{"workspace:embedding#0", wsHouse, wsPerson, "knowledge", "m1"}
	if got := w.ledger(t); len(got) != 1 || got[0] != want {
		t.Fatalf("ledger = %+v, want %+v", got, want)
	}
}

// UPM-338 3.c: with no setting the call is 409 and nothing is called or booked.
func TestEmbedWithoutWorkspaceModel(t *testing.T) {
	w := newWSWorld(t)
	status, body, _ := w.embed(t, `{"inputs":["Ada prefers tea"],"user_id":"`+wsPerson+`","source":"knowledge"}`)
	if status != http.StatusConflict || body != "No embedding model is set." {
		t.Fatalf("embed = %d %q, want 409 No embedding model is set.", status, body)
	}
	if len(w.adapter.calls) != 0 || len(w.ledger(t)) != 0 {
		t.Fatalf("adapter calls = %d, ledger rows = %d, want 0 0", len(w.adapter.calls), len(w.ledger(t)))
	}
}

// UPM-338 3.e: a call without a route cannot name a credential.
func TestEmbedWithoutRouteRefusesACredential(t *testing.T) {
	w := newWSWorld(t)
	pgtest.SetEmbeddingModel(t, w.owner, wsHouse, "m1")
	status, body, _ := w.embed(t, `{"inputs":["Ada prefers tea"],"credential_ref":"x","user_id":"`+wsPerson+`","source":"knowledge"}`)
	if status != http.StatusBadRequest || body != "An embed call without a route takes no credential." {
		t.Fatalf("embed = %d %q, want 400 An embed call without a route takes no credential.", status, body)
	}
	if len(w.adapter.calls) != 0 || len(w.ledger(t)) != 0 {
		t.Fatalf("adapter calls = %d, ledger rows = %d, want 0 0", len(w.adapter.calls), len(w.ledger(t)))
	}
}

// UPM-366 5.a and 5.b: a test embeds exactly the fixed text through a
// candidate account, bills it as system work for the requesting person, and
// records provider failures too.
func TestEmbedTestCall(t *testing.T) {
	w := newWSWorld(t)
	good := `{"user_id":"` + wsPerson + `","source":"system","test":{"account_id":"` + wsShared + `","model":"m1"}}`
	status, body, _ := w.embed(t, good)
	if status != http.StatusOK || body == "" || len(w.adapter.calls) != 1 || len(w.adapter.calls[0].Inputs) != 1 || w.adapter.calls[0].Inputs[0] != domain.TestEmbeddingText {
		t.Fatalf("test = %d %q calls=%+v, want 200 and fixed input", status, body, w.adapter.calls)
	}
	w.adapter.fail = map[string]domain.FailureClass{"m1": domain.ClassInternal}
	status, _, _ = w.embed(t, good)
	if status != http.StatusBadRequest || len(w.adapter.calls) != 2 {
		t.Fatalf("failed test = %d calls=%d, want 400 and 2", status, len(w.adapter.calls))
	}
	want := []wsLedgerRow{
		{domain.TestEmbeddingRoute + "#0", wsShared, wsPerson, "system", "m1"},
		{domain.TestEmbeddingRoute + "#0", wsShared, wsPerson, "system", "m1"},
	}
	if got := w.ledger(t); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ledger = %+v, want %+v", got, want)
	}
	wrong := newWSWorld(t)
	wrong.adapter.badDimensions = map[string]int{"m1": 1536}
	status, body, _ = wrong.embed(t, good)
	if status != http.StatusUnprocessableEntity || body != domain.ErrTestEmbedding.Error() || len(wrong.ledger(t)) != 1 {
		t.Fatalf("wrong vector = %d %q ledger=%+v, want 422 %q and one row", status, body, wrong.ledger(t), domain.ErrTestEmbedding)
	}
	for _, body := range []string{
		`{"route":"x","user_id":"` + wsPerson + `","source":"system","test":{"account_id":"` + wsShared + `","model":"m1"}}`,
		`{"credential_ref":"x","user_id":"` + wsPerson + `","source":"system","test":{"account_id":"` + wsShared + `","model":"m1"}}`,
		`{"inputs":["caller text"],"user_id":"` + wsPerson + `","source":"system","test":{"account_id":"` + wsShared + `","model":"m1"}}`,
		`{"reindex":true,"user_id":"` + wsPerson + `","source":"system","test":{"account_id":"` + wsShared + `","model":"m1"}}`,
		`{"source":"system","test":{"account_id":"` + wsShared + `","model":"m1"}}`,
		`{"user_id":"` + wsPerson + `","source":"knowledge","test":{"account_id":"` + wsShared + `","model":"m1"}}`,
	} {
		status, body, _ := w.embed(t, body)
		if status != http.StatusBadRequest || body != domain.ErrTestEmbedBody.Error() {
			t.Fatalf("bad test body = %d %q, want 400 %q", status, body, domain.ErrTestEmbedBody)
		}
	}
	for _, change := range []string{
		`UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`,
		`UPDATE gateway.provider_accounts SET visibility = 'team', team_ids = ARRAY[gen_random_uuid()] WHERE id = $1::uuid`,
	} {
		if _, err := w.owner.Exec(context.Background(), change, wsShared); err != nil {
			t.Fatal(err)
		}
		status, _, _ = w.embed(t, good)
		if status != http.StatusBadRequest || len(w.adapter.calls) != 2 {
			t.Fatalf("%s: test = %d calls=%d, want 400 and 2", change, status, len(w.adapter.calls))
		}
	}

	// The workspace limit holds for a test call too.
	limited := newWSWorld(t)
	for _, change := range []string{
		`UPDATE gateway.provider_accounts SET plan_kind = 'metered'`,
		`INSERT INTO gateway.usage_limits (kind, amount_micro_usd) VALUES ('workspace', 0)`,
	} {
		if _, err := limited.owner.Exec(context.Background(), change); err != nil {
			t.Fatal(err)
		}
	}
	status, _, _ = limited.embed(t, good)
	if status != http.StatusTooManyRequests || len(limited.adapter.calls) != 0 {
		t.Fatalf("test over the limit = %d calls=%d, want 429 and 0", status, len(limited.adapter.calls))
	}
}

// UPM-565 2.b, 2.c, 9.a and 9.b: a reindex call is system-only, bills the
// workspace route, and its account is checked both before and during key use.
func TestReindexKeyMode(t *testing.T) {
	w := newWSWorld(t)
	if _, err := w.owner.Exec(context.Background(), `
		INSERT INTO gateway.embedding_reindex (run_id, account_id, model, state, started_by, started_at, progress_at)
		VALUES (uuidv7(), $1::uuid, 'm1', 'running', $2::uuid, now(), now())`, wsShared, wsPerson); err != nil {
		t.Fatal(err)
	}
	status, body, out := w.embed(t, `{"reindex":true,"inputs":["Ada prefers tea"],"source":"system"}`)
	if status != http.StatusOK || out["model"] != "m1" || vectorCount(out) != 1 {
		t.Fatalf("reindex = %d %q %+v, want 200 m1 one vector", status, body, out)
	}
	want := wsLedgerRow{"workspace:embedding#0", wsShared, "", "system", "m1"}
	if got := w.ledger(t); len(got) != 1 || got[0] != want {
		t.Fatalf("ledger = %+v, want %+v", got, want)
	}
	if _, err := w.owner.Exec(context.Background(), `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = $1::uuid`, wsShared); err != nil {
		t.Fatal(err)
	}
	status, body, _ = w.embed(t, `{"reindex":true,"inputs":["still private"],"source":"system"}`)
	if status != http.StatusForbidden || body != "The workspace embedding model cannot be used." || len(w.adapter.calls) != 1 {
		t.Fatalf("private reindex = %d %q calls=%d, want 403 refusal and one call", status, body, len(w.adapter.calls))
	}
	_, err := w.gw.Exec(context.Background(), `
		SELECT * FROM gateway.credential_for_dispatch($1::uuid, 'ws_shared', 'fake', '', 'local', 'reindex', NULL, NULL)`, wsShared)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.ConstraintName != "credential_for_dispatch" {
		t.Fatalf("private target key read = %v, want marked 42501", err)
	}
	for _, body := range []string{
		`{"reindex":true,"route":"x","inputs":["x"],"source":"system"}`,
		`{"reindex":true,"credential_ref":"x","inputs":["x"],"source":"system"}`,
		`{"reindex":true,"inputs":["x"],"source":"knowledge"}`,
		`{"reindex":true,"inputs":["x"],"source":"system","user_id":"` + wsPerson + `"}`,
	} {
		status, body, _ = w.embed(t, body)
		if status != http.StatusBadRequest || body != "A reindex embed call takes no route, credential or person." {
			t.Fatalf("invalid reindex = %d %q", status, body)
		}
	}
	if _, err := w.owner.Exec(context.Background(), `UPDATE gateway.provider_accounts SET visibility = 'everyone' WHERE id = $1::uuid`, wsShared); err != nil {
		t.Fatal(err)
	}
	pgtest.SetEmbeddingModel(t, w.owner, wsHouse, "m1")
	if _, err := w.owner.Exec(context.Background(), `UPDATE gateway.provider_models SET retired = true WHERE account_id = $1::uuid AND model = 'm1'`, wsShared); err != nil {
		t.Fatal(err)
	}
	_, err = w.gw.Exec(context.Background(), `
		SELECT * FROM gateway.credential_for_dispatch($1::uuid, 'ws_shared', 'fake', '', 'local', 'reindex', NULL, NULL)`, wsShared)
	pgErr = nil
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.ConstraintName != "credential_for_dispatch" {
		t.Fatalf("retired target key read = %v, want marked 42501", err)
	}
}

type refusedKeys struct{}

func (refusedKeys) Read(context.Context, app.KeyRequest) (app.Key, error) {
	return app.Key{}, app.ErrKeyRefused
}

// UPM-565 2.b: an account refused at the key read, after the target was read,
// is the same 403.
func TestReindexKeyRefusedIsForbidden(t *testing.T) {
	w := newWSWorld(t)
	if _, err := w.owner.Exec(context.Background(), `
		INSERT INTO gateway.embedding_reindex (run_id, account_id, model, state, started_by, started_at, progress_at)
		VALUES (uuidv7(), $1::uuid, 'm1', 'running', $2::uuid, now(), now())`, wsShared, wsPerson); err != nil {
		t.Fatal(err)
	}
	store := postgres.Store{Pool: w.gw}
	w.mux = http.NewServeMux()
	httpapi.Handler{Dispatch: app.Dispatch{
		Routes: store, Workspace: store, Ledger: store, Limits: store, Secrets: refusedKeys{},
		Embed: map[string]app.Embedder{domain.AdapterFake: w.adapter},
	}}.Mount(w.mux)
	status, body, _ := w.embed(t, `{"reindex":true,"inputs":["Ada prefers tea"],"source":"system"}`)
	if status != http.StatusForbidden || body != "The workspace embedding model cannot be used." || len(w.adapter.calls) != 0 {
		t.Fatalf("reindex = %d %q calls=%d, want 403 and no call", status, body, len(w.adapter.calls))
	}
}

func TestReindexEmbedWithoutARun(t *testing.T) {
	w := newWSWorld(t)
	_, err := w.gw.Exec(context.Background(), `
		SELECT * FROM gateway.credential_for_dispatch($1::uuid, 'ws_shared', 'fake', '', 'local', 'reindex', NULL, NULL)`, wsShared)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.ConstraintName != "credential_for_dispatch" {
		t.Fatalf("reindex key read without a run = %v, want marked 42501", err)
	}
	status, body, _ := w.embed(t, `{"reindex":true,"inputs":["Ada prefers tea"],"source":"system"}`)
	if status != http.StatusConflict || body != "No reindex is running." || len(w.adapter.calls) != 0 {
		t.Fatalf("reindex = %d %q calls=%d, want 409 and no call", status, body, len(w.adapter.calls))
	}
}

// UPM-338 4.c and 4.d: once the setting's account is private, disabled or
// deleted, or its model is retired, the call is 400 with no provider call
// and no ledger row.
func TestEmbedRefusesAnUnusableWorkspaceAccount(t *testing.T) {
	for _, tc := range []struct {
		name, account, change string
	}{
		{"made private", wsShared, `UPDATE gateway.provider_accounts SET visibility = 'private' WHERE id = '` + wsShared + `'`},
		{"disabled", wsShared, `UPDATE gateway.provider_accounts SET enabled = false WHERE id = '` + wsShared + `'`},
		{"deleted", wsShared, `DELETE FROM gateway.provider_accounts WHERE id = '` + wsShared + `'`},
		{"m1 retired", wsHouse, `UPDATE gateway.provider_models SET retired = true WHERE account_id = '` + wsHouse + `' AND model = 'm1'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWSWorld(t)
			pgtest.SetEmbeddingModel(t, w.owner, tc.account, "m1")
			if _, err := w.owner.Exec(context.Background(), tc.change); err != nil {
				t.Fatal(err)
			}
			status, body, _ := w.embed(t, `{"inputs":["Ada prefers tea"],"user_id":"`+wsPerson+`","source":"knowledge"}`)
			if status != http.StatusBadRequest || body != "The workspace embedding model cannot be used." {
				t.Fatalf("embed = %d %q, want 400 The workspace embedding model cannot be used.", status, body)
			}
			if len(w.adapter.calls) != 0 || len(w.ledger(t)) != 0 {
				t.Fatalf("adapter calls = %d, ledger rows = %d, want 0 0", len(w.adapter.calls), len(w.ledger(t)))
			}
		})
	}
}
