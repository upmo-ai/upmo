//go:build integration

package chat_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
)

// limit writes the gateway's frame for a call a spend limit refused.
func (s *frames) limit(model, kind, resetsOn string) {
	s.line(map[string]any{"error": map[string]string{
		"failure_class": "limit_reached", "model": model, "message": "gateway: " + kind + " monthly spend limit reached",
		"limit_kind": kind, "resets_on": resetsOn,
	}})
}

// readAttempts is the attempts JSON of each line GET /api/chats/{id} answers, by line id.
func readAttempts(t *testing.T, mux *http.ServeMux, chatID string) (map[string]string, map[string]string) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/chats/"+chatID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET chat = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Lines []struct {
			ID       string          `json:"id"`
			Body     string          `json:"body"`
			Attempts json.RawMessage `json:"attempts"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	attempts, bodies := map[string]string{}, map[string]string{}
	for _, line := range body.Lines {
		attempts[line.ID] = string(line.Attempts)
		bodies[line.ID] = line.Body
	}
	return attempts, bodies
}

func TestLimitReachedLineKeepsTheLimit(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	mux := r.httpMux(ownerAccess)

	// A call refused before any frame.
	chatID := r.open()
	r.say(chatID, "how much is left?", "")
	r.stub.reply(func(_ int, s *frames) { s.limit("", "person", "2027-01-01") })
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 2 || lines[0].Role != "user" || lines[0].Body != "how much is left?" || lines[1].Status != "failed" {
		t.Fatalf("lines = %+v", lines)
	}
	var stored bool
	if err := r.owner.QueryRow(ctx, `SELECT attempts = $2::jsonb FROM chat.lines WHERE id = $1::uuid`, lines[1].ID,
		`[{"model":"","class":"limit_reached","limit":"person","resets_on":"2027-01-01"}]`).Scan(&stored); err != nil || !stored {
		t.Fatalf("stored attempts = %+v (%v)", lines[1].Attempts, err)
	}
	attempts, bodies := readAttempts(t, mux, chatID)
	if got := attempts[lines[1].ID]; got != `[{"model":"","reason":"spend limit reached","limit":"person","resets_on":"2027-01-01"}]` {
		t.Fatalf("GET attempts = %s", got)
	}
	if bodies[lines[0].ID] != "how much is left?" {
		t.Fatalf("GET user line = %q", bodies[lines[0].ID])
	}

	// A fallback notice, then the limit on the next model.
	second := r.open()
	r.say(second, "q", "")
	r.stub.reply(func(_ int, s *frames) {
		s.attempt("m1", "timeout", "m2")
		s.limit("", "workspace", "2027-01-01")
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	reply := r.lines(second)[1]
	want := []domain.Attempt{{Model: "m1", Class: "timeout"}, {Model: "m2", Class: "limit_reached", Limit: "workspace", ResetsOn: "2027-01-01"}}
	if !reflect.DeepEqual(reply.Attempts, want) {
		t.Fatalf("attempts = %+v, want %+v", reply.Attempts, want)
	}
	attempts, _ = readAttempts(t, mux, second)
	if got := attempts[reply.ID]; got != `[{"model":"m1","reason":"timed out"},{"model":"m2","reason":"spend limit reached","limit":"workspace","resets_on":"2027-01-01"}]` {
		t.Fatalf("GET attempts = %s", got)
	}

	// A row stored before limit facts existed reads with no new keys.
	old := r.open()
	var userLine, failed string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO chat.lines (chat_id, seq, role, body, author_id) VALUES ($1::uuid, 1, 'user', 'q', $2::uuid)
		RETURNING id::text`, old, ownerUser).Scan(&userLine); err != nil {
		t.Fatal(err)
	}
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO chat.lines (chat_id, seq, role, body, model, status, reply_to, attempts)
		VALUES ($1::uuid, 2, 'assistant', '', 'm1', 'failed', $2::uuid, '[{"model":"m1","class":"limit_reached"}]')
		RETURNING id::text`, old, userLine).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	attempts, _ = readAttempts(t, mux, old)
	if got := attempts[failed]; got != `[{"model":"m1","reason":"spend limit reached"}]` {
		t.Fatalf("old row attempts = %s", got)
	}
}

func TestLimitFactsOnlyForTheAsker(t *testing.T) {
	rows := &pausedRows{}
	r := newStreamRigRows(t, quiet(), app.ReplyConfig{}, func(store app.StreamRows) app.StreamRows {
		rows.StreamRows = store
		return rows
	})
	ctx := context.Background()
	chatID := r.open()
	editor := otherAccess
	editor.SharedView, editor.SharedEdit = "{"+chatID+"}", "{"+chatID+"}"
	r.setAccess(otherUser, editor)
	if err := app.Say(ctx, r.store, editor, chatID, "q", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) { s.limit("", "person", "2027-01-01") })
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	replyID := job.Args.ReplyID

	reason := map[string]any{"model": "", "reason": "spend limit reached"}
	facts := map[string]any{"model": "", "reason": "spend limit reached", "limit": "person", "resets_on": "2027-01-01"}
	want := map[string][]any{"other": {facts}, "owner": {reason}}
	get := func(user string) []any {
		t.Helper()
		resp, cancel := r.get(user, "/api/chats/"+chatID, nil)
		defer cancel()
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Lines []map[string]any `json:"lines"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
			t.Fatalf("GET chat as %s = %d", user, resp.StatusCode)
		}
		for _, line := range body.Lines {
			if line["id"] == replyID {
				attempts, _ := line["attempts"].([]any)
				return attempts
			}
		}
		t.Fatalf("GET chat as %s has no reply", user)
		return nil
	}
	streamed := func(s *sse) []any {
		t.Helper()
		for {
			f := s.expect()
			var line map[string]any
			if f.event == "line" && json.Unmarshal([]byte(f.data), &line) == nil && line["id"] == replyID {
				attempts, _ := line["attempts"].([]any)
				return attempts
			}
		}
	}
	for _, user := range []string{"owner", "other"} {
		if got := get(user); !reflect.DeepEqual(got, want[user]) {
			t.Fatalf("GET as %s attempts = %v, want %v", user, got, want[user])
		}
	}

	for _, order := range [][2]string{{"owner", "other"}, {"other", "owner"}} {
		reader, attacher := order[0], order[1]
		entered, release := rows.arm()
		first := r.stream(reader, chatID, nil, zeroCursor)
		select {
		case <-entered:
		case <-time.After(wait):
			t.Fatalf("%s: the hub never read", reader)
		}
		// One read made with the first viewer's access fans out to both.
		second := r.stream(attacher, chatID, nil, zeroCursor)
		close(release)
		for user, s := range map[string]*sse{reader: first, attacher: second} {
			if got := streamed(s); !reflect.DeepEqual(got, want[user]) {
				t.Fatalf("%s first, SSE as %s attempts = %v, want %v", reader, user, got, want[user])
			}
		}
		for _, s := range []*sse{first, second} {
			s.cancel()
			_ = s.resp.Body.Close()
		}
		deadline := time.Now().Add(wait)
		for r.hub.Open() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%d streams still open", r.hub.Open())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestBranchDropsLimitFacts(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	for _, user := range []struct{ id, email, role string }{
		{ownerUser, "limit-owner@example.com", "owner"},
		{otherUser, "limit-reader@example.com", "member"},
	} {
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
			VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now())
			ON CONFLICT (id) DO NOTHING`, user.id, user.email, user.role); err != nil {
			t.Fatal(err)
		}
	}
	chatID := r.open()
	r.say(chatID, "q", "")
	r.stub.reply(func(_ int, s *frames) {
		s.attempt("m1", "timeout", "m2")
		s.limit("", "person", "2027-01-01")
	})
	job := r.lastJob()
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('chat', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	reader := chat.Access{UserID: otherUser, Allow: "chat:create,chat:view,chat:edit", SharedView: "{" + chatID + "}"}
	rec := postBranch(t, r.httpMux(reader), chatID, job.Args.ReplyID, false)
	if rec.Code != http.StatusCreated {
		t.Fatalf("branch = %d %s", rec.Code, rec.Body.String())
	}
	branched := decodeSummary(t, rec.Body.Bytes()).ID
	lines := r.lines(branched)
	want := []domain.Attempt{{Model: "m1", Class: "timeout"}, {Model: "m2", Class: "limit_reached"}}
	if len(lines) != 2 || !reflect.DeepEqual(lines[1].Attempts, want) {
		t.Fatalf("branched lines = %+v", lines)
	}
	attempts, _ := readAttempts(t, r.httpMux(reader), branched)
	if got := attempts[lines[1].ID]; got != `[{"model":"m1","reason":"timed out"},{"model":"m2","reason":"spend limit reached"}]` {
		t.Fatalf("GET branched attempts = %s", got)
	}
}
