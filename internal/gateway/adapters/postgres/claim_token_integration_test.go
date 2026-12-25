//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	chatgateway "github.com/upmo-ai/upmo/internal/chat/adapters/gateway"
	httpapi "github.com/upmo-ai/upmo/internal/gateway/adapters/http"
	"github.com/upmo-ai/upmo/internal/gateway/domain"
	knowledgegateway "github.com/upmo-ai/upmo/internal/knowledge/adapters/gateway"
	memorygateway "github.com/upmo-ai/upmo/internal/memory/adapters/gateway"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const claimRefusal = "Use a valid claim token for a task source.\n"

type claimPath struct{ name, path, head string }

var claimPaths = []claimPath{
	{"chat", httpapi.PathChat, `"route":"pin-house","prompt":"hi"`},
	{"stream", httpapi.PathChatStream, `"route":"pin-house","prompt":"hi"`},
	{"decide", httpapi.PathDecide, `"route":"pin-decide","kind":"yesno","prompt":"hi"`},
	{"embed", httpapi.PathEmbed, `"route":"pin-ledger-embed","inputs":["hi"]`},
}

// claimWorld serves the real gateway handler on the pin world, with a decide
// route and an adapter that answers every capability.
func claimWorld(t *testing.T) (pinWorld, *limitAdapter, *http.ServeMux) {
	t.Helper()
	w := newPinWorld(t, nil)
	seedDecideRoute(t, w, "pin-decide")
	adapter := &limitAdapter{usage: domain.Usage{Arrived: true, Input: 1, Output: 1}}
	attachLimitAdapter(&w, adapter)
	mux := http.NewServeMux()
	httpapi.Handler{Dispatch: w.disp}.Mount(mux)
	return w, adapter, mux
}

func postClaim(mux *http.ServeMux, path, body string) (int, string) {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec.Code, rec.Body.String()
}

func ledgerCount(t *testing.T, w pinWorld) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM gateway.ledger`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestClaimTokenBodyKey(t *testing.T) {
	ctx := context.Background()
	w, adapter, mux := claimWorld(t)

	for _, p := range claimPaths {
		taskID := uuid.NewString()
		token := uuid.NewString()
		task := fmt.Sprintf(`"user_id":%q,"source":"task","source_id":%q`, pinAuthor, taskID)
		for _, bad := range []struct{ name, actor string }{
			{"null", task + `,"claim_token":null`},
			{"empty", task + `,"claim_token":""`},
			{"number", task + `,"claim_token":123`},
			{"not a uuid", task + `,"claim_token":"not-a-uuid"`},
			{"chat source", fmt.Sprintf(`"user_id":%q,"source":"chat","source_id":%q,"claim_token":%q`, pinAuthor, taskID, token)},
			{"no source id", fmt.Sprintf(`"user_id":%q,"source":"task","claim_token":%q`, pinAuthor, token)},
		} {
			calls, rows := adapter.callCount(), ledgerCount(t, w)
			status, body := postClaim(mux, p.path, "{"+p.head+","+bad.actor+"}")
			if status != http.StatusBadRequest || body != claimRefusal {
				t.Fatalf("%s %s = %d %q, want 400 %q", p.name, bad.name, status, body, claimRefusal)
			}
			if adapter.callCount() != calls || ledgerCount(t, w) != rows {
				t.Fatalf("%s %s reached the adapter or the ledger", p.name, bad.name)
			}
		}

		if status, body := postClaim(mux, p.path, "{"+p.head+","+task+"}"); status != http.StatusOK {
			t.Fatalf("%s omitted claim = %d %q, want 200", p.name, status, body)
		}
		upper := fmt.Sprintf(`,"claim_token":%q`, strings.ToUpper(token))
		if status, body := postClaim(mux, p.path, "{"+p.head+","+task+upper+"}"); status != http.StatusOK {
			t.Fatalf("%s upper-case claim = %d %q, want 200", p.name, status, body)
		}
		var total, tagged int
		var stored string
		if err := w.pool.QueryRow(ctx, `
			SELECT count(*), count(claim_token), COALESCE(min(claim_token::text), '')
			FROM gateway.ledger
			WHERE source = 'task' AND source_id = $1::uuid`, taskID).Scan(&total, &tagged, &stored); err != nil {
			t.Fatal(err)
		}
		if total != 2 || tagged != 1 || stored != token {
			t.Fatalf("%s ledger rows = %d, tagged = %d, token = %q, want 2, 1, %q", p.name, total, tagged, stored, token)
		}
	}

	// The chat, memory, scout and knowledge clients omit the key and keep working.
	pgtest.SetEmbeddingModel(t, w.pool, pinHouse, "m1")
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	serviceKey := "upmo_svc_gateway_" + base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	before := ledgerCount(t, w)
	chat, err := chatgateway.Open(srv.URL, serviceKey, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chat.ChatStream(ctx, chatgateway.Request{
		Route: "pin-house", ChatID: uuid.NewString(), UserID: pinAuthor, Prompt: "chat",
	}, nil, nil); err != nil {
		t.Fatalf("chat ChatStream = %v", err)
	}
	memory, err := memorygateway.Open(srv.URL, serviceKey, "pin-house", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memory.For(pinAuthor).Propose(ctx, "memory"); err != nil {
		t.Fatalf("memory Propose = %v", err)
	}
	if _, err := memory.ForTask(pinAuthor).Propose(ctx, "scout"); err != nil {
		t.Fatalf("scout Propose = %v", err)
	}
	knowledge, err := knowledgegateway.Open(srv.URL, serviceKey, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := knowledge.For(pinAuthor).Embed(ctx, []string{"knowledge"}); err != nil {
		t.Fatalf("knowledge Embed = %v", err)
	}
	var added, tagged int
	if err := w.pool.QueryRow(ctx, `
		SELECT count(*), count(claim_token)
		FROM gateway.ledger
		WHERE source IN ('chat', 'memory', 'knowledge') OR (source = 'task' AND source_id IS NULL)`).Scan(&added, &tagged); err != nil {
		t.Fatal(err)
	}
	if added != 4 || tagged != 0 || ledgerCount(t, w) != before+4 {
		t.Fatalf("client rows = %d, tagged = %d, want 4, 0", added, tagged)
	}
}

func TestLedgerClaimTokenColumn(t *testing.T) {
	ctx := context.Background()
	w, _, mux := claimWorld(t)
	// Without a limits store dispatch takes no hold, so the row comes from Store.Record.
	recordDisp := w.disp
	recordDisp.Limits = nil
	recordMux := http.NewServeMux()
	httpapi.Handler{Dispatch: recordDisp}.Mount(recordMux)
	stream := func(t *testing.T, mux *http.ServeMux, taskID, token string) {
		t.Helper()
		body := fmt.Sprintf(`{"route":"pin-house","prompt":"hi","user_id":%q,"source":"task","source_id":%q,"claim_token":%q}`, pinAuthor, taskID, token)
		if status, text := postClaim(mux, httpapi.PathChatStream, body); status != http.StatusOK {
			t.Fatalf("ChatStream = %d %q, want 200", status, text)
		}
	}
	row := func(t *testing.T, taskID string) (rows int, token string, held bool) {
		t.Helper()
		if err := w.pool.QueryRow(ctx, `
			SELECT count(*), COALESCE(min(claim_token::text), ''), COALESCE(bool_and(hold_id IS NOT NULL), false)
			FROM gateway.ledger WHERE source_id = $1::uuid`, taskID).Scan(&rows, &token, &held); err != nil {
			t.Fatal(err)
		}
		return rows, token, held
	}

	t.Run("record path", func(t *testing.T) {
		taskID, token := uuid.NewString(), uuid.NewString()
		stream(t, recordMux, taskID, token)
		if rows, got, held := row(t, taskID); rows != 1 || got != token || held {
			t.Fatalf("record rows = %d, token = %q, hold = %t, want 1, %q, false", rows, got, held, token)
		}
	})

	t.Run("hold settle path", func(t *testing.T) {
		setUsageLimit(t, w, domain.LimitWorkspace, "", 10_000_000)
		setUsageLimit(t, w, domain.LimitPerson, pinAuthor, 10_000_000)
		taskID, token := uuid.NewString(), uuid.NewString()
		stream(t, mux, taskID, token)
		if rows, got, held := row(t, taskID); rows != 1 || got != token || !held {
			t.Fatalf("settle rows = %d, token = %q, hold = %t, want 1, %q, true", rows, got, held, token)
		}
	})

	t.Run("check and index", func(t *testing.T) {
		insert := func(source string, sourceID any) error {
			_, err := w.pool.Exec(ctx, `
				INSERT INTO gateway.ledger (route, link_position, model, plan_kind, failure_class, user_id, source, source_id, claim_token)
				VALUES ('pin-house', 1, 'm1', 'subscription', '', $1::uuid, $2, $3::uuid, $4::uuid)`,
				pinAuthor, source, sourceID, uuid.NewString())
			return err
		}
		for _, bad := range []struct {
			name     string
			source   string
			sourceID any
		}{
			{"chat source", "chat", uuid.NewString()},
			{"task without source id", "task", nil},
		} {
			err := insert(bad.source, bad.sourceID)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "ledger_claim_token_check" {
				t.Fatalf("%s insert = %v, want 23514 ledger_claim_token_check", bad.name, err)
			}
		}
		if err := insert("task", uuid.NewString()); err != nil {
			t.Fatalf("task insert = %v", err)
		}
		var def string
		if err := w.pool.QueryRow(ctx, `
			SELECT indexdef FROM pg_indexes
			WHERE schemaname = 'gateway' AND indexname = 'ledger_task_claim'`).Scan(&def); err != nil {
			t.Fatal(err)
		}
		if want := "CREATE INDEX ledger_task_claim ON gateway.ledger USING btree (source_id, claim_token) WHERE (claim_token IS NOT NULL)"; def != want {
			t.Fatalf("index = %q, want %q", def, want)
		}
	})
}
