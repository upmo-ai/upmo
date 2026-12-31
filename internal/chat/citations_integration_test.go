//go:build integration

package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
)

const (
	citeU1 = "018f3b2c-7a10-7c4a-8e11-111111111111"
	citeU2 = "018f3b2c-7a10-7c4a-8e11-222222222222"
	citeU3 = "018f3b2c-7a10-7c4a-8e11-333333333333"
	citeU9 = "018f3b2c-7a10-7c4a-8e11-999999999999"
	citeUW = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"
	citeUF = "018f3b2c-7a10-7c4a-8e11-ffffffffffff"
)

// citeKnowledge answers every knowledge search with the same hits.
type citeKnowledge struct{ hits []chat.KnowledgeHit }

func (k *citeKnowledge) SearchKnowledge(context.Context, chat.Access, chat.AccessScope, []string, chat.KnowledgeQuery) (chat.KnowledgeResult, error) {
	return chat.KnowledgeResult{Hits: k.hits}, nil
}

func knowledgeHit(source string, rev, seq int, title, body string, untrusted bool) chat.KnowledgeHit {
	return chat.KnowledgeHit{ID: domain.FormatCitationID(source, rev, seq), SourceID: source, Revision: rev, Seq: seq, Title: title, Body: body, Untrusted: untrusted}
}

// useKnowledge makes the rig's worker search k, offloading tool output above
// offload tokens (0 is the default).
func useKnowledge(t *testing.T, r *rig, k chat.KnowledgeLookup, offload int) {
	t.Helper()
	r.deps.Knowledge = k
	r.deps.Config.OffloadAtTokens = offload
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
}

// script runs each gateway call of one reply as step(n), n counting from 1
// within the reply.
func (r *rig) script(step func(n int, s *frames)) {
	base := len(r.stub.seen())
	r.stub.reply(func(call int, s *frames) { step(call-base, s) })
}

// runReply works every round of the reply first starts, then marks the jobs
// completed.
func runReply(t *testing.T, r *rig, first job) {
	t.Helper()
	ran := map[int64]bool{}
	next, more := first, true
	for i := 0; more && i < 16; i++ {
		if err := r.run(next, 1); err != nil {
			t.Fatal(err)
		}
		r.completed(next)
		ran[next.ID] = true
		more = false
		for _, j := range r.jobs() {
			if !ran[j.ID] && j.Args.ReplyID == first.Args.ReplyID {
				next, more = j, true
				break
			}
		}
	}
}

// ask says body in chatID and works the whole reply, returning its first job.
func ask(t *testing.T, r *rig, chatID, body string) job {
	t.Helper()
	r.say(chatID, body, "")
	first := r.lastJob()
	runReply(t, r, first)
	return first
}

func searchCall(s *frames) {
	s.doneCalls("m1", 1, 1, nil, stubTool{ID: "k1", Name: "search_knowledge", Args: `{"query":"policy"}`})
}

// searched runs round 1 of a reply, which searches knowledge, and returns the
// queued round 2.
func searched(t *testing.T, r *rig, chatID string) job {
	t.Helper()
	r.script(func(_ int, s *frames) { searchCall(s) })
	r.say(chatID, "policy?", "")
	first := r.lastJob()
	if err := r.run(first, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(first)
	next := r.lastJob()
	if next.Args.Round != 2 || next.Args.ReplyID != first.Args.ReplyID {
		t.Fatalf("next job = %+v, want round 2 of the reply", next.Args)
	}
	return next
}

func answer(s *frames, text string) {
	s.delta(text)
	s.done("m1", 1, 1, nil)
}

// storedLine is the body and citations of a stored line; Citations is nil
// when the column is null.
func storedLine(t *testing.T, r *rig, lineID string) (string, []domain.Citation) {
	t.Helper()
	var body string
	var raw []byte
	if err := r.owner.QueryRow(context.Background(), `SELECT body, citations FROM chat.lines WHERE id = $1::uuid`, lineID).Scan(&body, &raw); err != nil {
		t.Fatal(err)
	}
	if raw == nil {
		return body, nil
	}
	cited := []domain.Citation{}
	if err := json.Unmarshal(raw, &cited); err != nil {
		t.Fatal(err)
	}
	return body, cited
}

type wireLine struct {
	ID        string          `json:"id"`
	Role      string          `json:"role"`
	Body      string          `json:"body"`
	Citations json.RawMessage `json:"citations"`
}

// wireLines reads GET /api/chats/{id} through mux.
func wireLines(t *testing.T, mux *http.ServeMux, chatID string) map[string]wireLine {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/chats/"+chatID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET chat = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Lines []wireLine `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	out := map[string]wireLine{}
	for _, line := range body.Lines {
		out[line.ID] = line
	}
	return out
}

func cite(source string, rev, seq int, title string) domain.Citation {
	return domain.Citation{ID: domain.FormatCitationID(source, rev, seq), SourceID: source, Revision: rev, Seq: seq, Title: title}
}

func citationsJSON(t *testing.T, cited []domain.Citation) string {
	t.Helper()
	if cited == nil {
		cited = []domain.Citation{}
	}
	raw, err := json.Marshal(cited)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func token(source string, rev, seq int) string {
	return "[" + domain.FormatCitationID(source, rev, seq) + "]"
}

// UPM-337 1.a
func TestChatLinesCitationsConstraints(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	insertUser := func(seq int, citations any) (string, error) {
		var id string
		err := r.owner.QueryRow(ctx, `INSERT INTO chat.lines (chat_id, seq, role, body, author_id, citations) VALUES ($1::uuid, $2, 'user', 'q', $3::uuid, $4::jsonb) RETURNING id::text`, chatID, seq, ownerUser, citations).Scan(&id)
		return id, err
	}
	insertReply := func(seq int, replyTo string, citations any) error {
		_, err := r.owner.Exec(ctx, `INSERT INTO chat.lines (chat_id, seq, role, body, model, status, reply_to, citations) VALUES ($1::uuid, $2, 'assistant', 'a', 'm1', 'done', $3::uuid, $4::jsonb)`, chatID, seq, replyTo, citations)
		return err
	}
	constraint := func(err error) string {
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			return pg.ConstraintName
		}
		return fmt.Sprint(err)
	}
	if _, err := insertUser(1, "[]"); constraint(err) != "lines_user_bare_check" {
		t.Fatalf("user line with citations: %v, want lines_user_bare_check", err)
	}
	userID, err := insertUser(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertReply(2, userID, "{}"); constraint(err) != "lines_citations_check" {
		t.Fatalf("object citations: %v, want lines_citations_check", err)
	}
	if err := insertReply(2, userID, nil); err != nil {
		t.Fatalf("null citations: %v", err)
	}
	policy := `[{"id":"` + citeU1 + `:1:0","source_id":"` + citeU1 + `","revision":1,"seq":0,"title":"Policy"}]`
	if err := insertReply(3, userID, policy); err != nil {
		t.Fatalf("array citations: %v", err)
	}
}

// UPM-337 5.b
func TestReplyCitingUnreadIDStripsCitationAndMarksSentenceUnsourced(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	hits := []chat.KnowledgeHit{}
	for seq := range 5 {
		hits = append(hits, knowledgeHit(citeU1, 1, seq, "Security Handbook", fmt.Sprintf("chunk %d", seq), false))
	}
	hits = append(hits, knowledgeHit(citeUW, 1, 0, "Web Post", "Read "+token(citeUF, 1, 0)+" too.", true))
	useKnowledge(t, r.rig, &citeKnowledge{hits: hits}, 0)
	chatID := r.open()
	reply := "Two reviewers sign off " + token(citeU1, 1, 3) + ". Keys rotate yearly " + token(citeU1, 1, 1) +
		". Reviews are logged " + token(citeU1, 1, 3) + ". The web agrees " + token(citeUW, 1, 0) +
		". Audits run daily " + token(citeU1, 1, 99) + ". Trust me " + token(citeUF, 1, 0) + "."
	want := "Two reviewers sign off " + token(citeU1, 1, 3) + ". Keys rotate yearly " + token(citeU1, 1, 1) +
		". Reviews are logged " + token(citeU1, 1, 3) + ". The web agrees " + token(citeUW, 1, 0) +
		". Audits run daily [unsourced]. Trust me [unsourced]."
	wantCited := []domain.Citation{cite(citeU1, 1, 3, "Security Handbook"), cite(citeU1, 1, 1, "Security Handbook"), cite(citeUW, 1, 0, "Web Post")}
	r.script(func(n int, s *frames) {
		if n == 1 {
			searchCall(s)
			return
		}
		answer(s, reply)
	})
	r.say(chatID, "what is the policy?", "")
	first := r.lastJob()
	live := r.stream("owner", chatID, nil, "")
	runReply(t, r.rig, first)

	body, cited := storedLine(t, r.rig, first.Args.ReplyID)
	if body != want {
		t.Fatalf("stored body = %q, want %q", body, want)
	}
	if !reflect.DeepEqual(cited, wantCited) {
		t.Fatalf("stored citations = %+v, want %+v", cited, wantCited)
	}
	var streamed wireLine
	for streamed.ID == "" {
		f := live.expect()
		var line wireLine
		if f.event == "line" && json.Unmarshal([]byte(f.data), &line) == nil && line.ID == first.Args.ReplyID {
			streamed = line
		}
	}
	if streamed.Body != want || string(streamed.Citations) != citationsJSON(t, wantCited) {
		t.Fatalf("SSE line = %q %s, want %q %s", streamed.Body, streamed.Citations, want, citationsJSON(t, wantCited))
	}
	resp, cancel := r.get("owner", "/api/chats/"+chatID, nil)
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	var got struct {
		Lines []wireLine `json:"lines"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&got) != nil || len(got.Lines) != 2 {
		t.Fatalf("GET chat = %d, %d lines", resp.StatusCode, len(got.Lines))
	}
	if string(got.Lines[0].Citations) != "[]" {
		t.Fatalf("user line citations = %s, want []", got.Lines[0].Citations)
	}
	if got.Lines[1].Body != want || string(got.Lines[1].Citations) != citationsJSON(t, wantCited) {
		t.Fatalf("GET line = %q %s, want %q %s", got.Lines[1].Body, got.Lines[1].Citations, want, citationsJSON(t, wantCited))
	}

	// A read citation past rune 64,000 is cut with the text before it is
	// checked. The worker cuts its own deltas, so the long one is seeded.
	next := searched(t, r.rig, chatID)
	r.putDelta(chatID, next.Args.ReplyID, 50, "text", strings.Repeat("a", 64000)+" Past the end "+token(citeU1, 1, 0)+".")
	if err := r.store.Stop(context.Background(), ownerAccess, chatID); err != nil {
		t.Fatal(err)
	}
	body, cited = storedLine(t, r.rig, next.Args.ReplyID)
	if len([]rune(body)) != 64000 || body != strings.Repeat("a", 64000) || cited != nil {
		t.Fatalf("long reply = %d runes ending %q, citations %+v; want 64000 runes and none", len([]rune(body)), body[max(0, len(body)-20):], cited)
	}
}

// UPM-337 5.c
func TestReplyCitationsScopedToCurrentTurnAndOffloadedRetrieveOutput(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	mux := r.httpMux(ownerAccess)
	useKnowledge(t, r, &citeKnowledge{hits: []chat.KnowledgeHit{knowledgeHit(citeU1, 1, 0, "Policy", "two reviewers", false)}}, 0)
	chatID := r.open()
	check := func(name string, j job, wantBody string, wantCited []domain.Citation) {
		t.Helper()
		body, cited := storedLine(t, r, j.Args.ReplyID)
		if body != wantBody || !reflect.DeepEqual(cited, wantCited) {
			t.Fatalf("%s: stored %q %+v, want %q %+v", name, body, cited, wantBody, wantCited)
		}
		if line := wireLines(t, mux, chatID)[j.Args.ReplyID]; string(line.Citations) != citationsJSON(t, wantCited) {
			t.Fatalf("%s: GET citations = %s, want %s", name, line.Citations, citationsJSON(t, wantCited))
		}
	}

	// Turn 1 reads the chunk and cites it.
	r.script(func(n int, s *frames) {
		if n == 1 {
			searchCall(s)
			return
		}
		answer(s, "Noted "+token(citeU1, 1, 0)+".")
	})
	check("turn 1", ask(t, r, chatID, "policy?"), "Noted "+token(citeU1, 1, 0)+".", []domain.Citation{cite(citeU1, 1, 0, "Policy")})

	// Turn 2 reads nothing, so the chunk turn 1 read is unread here.
	r.script(func(_ int, s *frames) { answer(s, "Still true "+token(citeU1, 1, 0)+".") })
	check("turn 2", ask(t, r, chatID, "still?"), "Still true [unsourced].", nil)

	// Turns 3 to 5 read one hit too large to send, so it is offloaded.
	big := knowledgeHit(citeU2, 2, 0, "Big Policy", strings.Repeat("x", 300), false)
	useKnowledge(t, r, &citeKnowledge{hits: []chat.KnowledgeHit{big}}, 50)
	const pageBytes = 50*4 - 128
	cited := "Big " + token(citeU2, 2, 0) + "."
	// finding is the id of the output the search of the current reply was
	// offloaded to, and its size, as the model sees it in call n.
	finding := func(n int) (string, int) {
		calls := r.stub.seen()
		var id string
		for _, m := range calls[len(calls)-1].Messages {
			if m.ToolName == "search_knowledge" && strings.HasPrefix(m.Text, "retrieve_output:") {
				id = strings.TrimPrefix(m.Text, "retrieve_output:")
			}
		}
		var size int
		if err := r.owner.QueryRow(ctx, `SELECT octet_length(body) FROM chat.findings WHERE id = $1::uuid AND kind = 'tool_output' AND title = 'search_knowledge'`, id).Scan(&size); err != nil {
			t.Errorf("call %d: finding %q: %v", n, id, err)
		}
		return id, size
	}
	offloaded := func(name string, j job) {
		t.Helper()
		var n int
		if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_name = 'search_knowledge' AND offloaded AND NOT is_error`, j.Args.ReplyID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: offloaded searches = %d, %v, want 1", name, n, err)
		}
	}

	// Turn 3 never retrieves the output.
	r.script(func(n int, s *frames) {
		if n == 1 {
			searchCall(s)
			return
		}
		answer(s, cited)
	})
	turn3 := ask(t, r, chatID, "big?")
	offloaded("turn 3", turn3)
	check("turn 3", turn3, "Big [unsourced].", nil)

	// Turn 4 retrieves only the first page.
	var size4 int
	r.script(func(n int, s *frames) {
		switch n {
		case 1:
			searchCall(s)
		case 2:
			var id string
			id, size4 = finding(n)
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "p0", Name: "retrieve_output", Args: fmt.Sprintf(`{"id":%q,"offset":0}`, id)})
		default:
			answer(s, cited)
		}
	})
	turn4 := ask(t, r, chatID, "big again?")
	offloaded("turn 4", turn4)
	if size4 <= 2*pageBytes {
		t.Fatalf("offloaded output = %d bytes, want more than two pages", size4)
	}
	var pages int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_name = 'retrieve_output' AND NOT is_error`, turn4.Args.ReplyID).Scan(&pages); err != nil || pages != 1 {
		t.Fatalf("turn 4 pages read = %d, %v, want 1", pages, err)
	}
	check("turn 4", turn4, "Big [unsourced].", nil)

	// Turn 5 reads every page, the last one first. Turn 6 does too, naming the
	// output in uppercase.
	everyPage := func(spell func(string) string) func(int, *frames) {
		return func(n int, s *frames) {
			switch n {
			case 1:
				searchCall(s)
			case 2:
				id, size := finding(n)
				id = spell(id)
				var offsets []int
				for off := 0; off < size; off += pageBytes {
					offsets = append(offsets, off)
				}
				offsets = append(offsets[len(offsets)-1:], offsets[:len(offsets)-1]...)
				var calls []stubTool
				for i, off := range offsets {
					calls = append(calls, stubTool{ID: fmt.Sprintf("p%d", i), Name: "retrieve_output", Args: fmt.Sprintf(`{"id":%q,"offset":%d,"limit":%d}`, id, off, pageBytes)})
				}
				s.doneCalls("m1", 1, 1, nil, calls...)
			default:
				answer(s, cited)
			}
		}
	}
	r.script(everyPage(strings.ToLower))
	check("turn 5", ask(t, r, chatID, "all of it?"), cited, []domain.Citation{cite(citeU2, 2, 0, "Big Policy")})
	r.script(everyPage(strings.ToUpper))
	check("turn 6", ask(t, r, chatID, "once more?"), cited, []domain.Citation{cite(citeU2, 2, 0, "Big Policy")})
}

// A hit that does not say which chunk it is does not count as chunk 0, nor does
// one that spells its source in another form (UPM-337 9.a).
func TestReplyRejectsKnowledgeHitWithMissingOrNullSeq(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	for _, tc := range []struct {
		name, source, seq, want string
		cited                   []domain.Citation
	}{
		{"omitted", citeU1, "", "Claim [unsourced].", nil},
		{"null", citeU1, `"seq":null,`, "Claim [unsourced].", nil},
		{"wrapped source", "x" + citeU1 + "y", `"seq":0,`, "Claim [unsourced].", nil},
		{"braced source", "{" + citeU1 + "}", `"seq":0,`, "Claim [unsourced].", nil},
		{"urn source", "urn:uuid:" + citeU1, `"seq":0,`, "Claim [unsourced].", nil},
		{"bare hex source", strings.ReplaceAll(citeU1, "-", ""), `"seq":0,`, "Claim [unsourced].", nil},
		{"uppercase source", strings.ToUpper(citeU1), `"seq":0,`, "Claim " + token(citeU1, 1, 0) + ".", []domain.Citation{cite(citeU1, 1, 0, "Policy")}},
		{"explicit zero", citeU1, `"seq":0,`, "Claim " + token(citeU1, 1, 0) + ".", []domain.Citation{cite(citeU1, 1, 0, "Policy")}},
	} {
		chatID := r.open()
		r.say(chatID, "policy?", "")
		queued := r.lastJob()
		if claim, err := r.store.Claim(ctx, ownerAccess, queued.Args, token1); err != nil || claim.State != app.ClaimGo {
			t.Fatalf("%s: claim = %+v, %v", tc.name, claim, err)
		}
		result := `{"hits":[{"id":"` + citeU1 + `:1:0","source_id":"` + tc.source + `","revision":1,` + tc.seq + `"title":"Policy","body":"two reviewers"}]}`
		if _, err := r.owner.Exec(ctx, `INSERT INTO chat.turns (chat_id, line_id, seq, role, tool_name, tool_id, body) VALUES ($1::uuid, $2::uuid, 1, 'tool', 'search_knowledge', 'k1', $3)`, chatID, queued.Args.ReplyID, result); err != nil {
			t.Fatal(err)
		}
		r.putDelta(chatID, queued.Args.ReplyID, 1, "text", "Claim "+token(citeU1, 1, 0)+".")
		if err := r.store.Stop(ctx, ownerAccess, chatID); err != nil {
			t.Fatal(err)
		}
		if body, cited := storedLine(t, r, queued.Args.ReplyID); body != tc.want || !reflect.DeepEqual(cited, tc.cited) {
			t.Errorf("%s: stored %q %+v, want %q %+v", tc.name, body, cited, tc.want, tc.cited)
		}
	}
}

// UPM-337 6.a
func TestStoppedReplyVerifiesCitations(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushEvery: 20 * time.Millisecond})
	ctx := context.Background()
	mux := r.httpMux(ownerAccess)
	useKnowledge(t, r, &citeKnowledge{hits: []chat.KnowledgeHit{knowledgeHit(citeU1, 1, 0, "Policy", "two reviewers", false)}}, 0)
	stop := func(chatID string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chats/"+chatID+"/stop", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
		}
	}

	chatID := r.open()
	partial := "Kept " + token(citeU1, 1, 0) + ". Dropped " + token(citeU1, 1, 99) + "."
	release, closeRelease := holdRound(t)
	r.script(func(n int, s *frames) {
		if n == 1 {
			searchCall(s)
			return
		}
		s.delta(partial)
		s.hold(release)
		s.done("m1", 1, 1, nil)
	})
	r.say(chatID, "policy?", "")
	first := r.lastJob()
	if err := r.run(first, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(first)
	second := r.lastJob()
	if second.Args.Round != 2 {
		t.Fatalf("next job round = %d, want 2", second.Args.Round)
	}
	done := r.runAsync(second, 1)
	eventually(t, "the partial text", func() bool {
		for _, d := range r.deltas(chatID) {
			if d.Kind == "text" && d.Body == partial {
				return true
			}
		}
		return false
	})
	stop(chatID)
	closeRelease()
	_ = result(t, done)
	body, cited := storedLine(t, r, first.Args.ReplyID)
	wantBody := "Kept " + token(citeU1, 1, 0) + ". Dropped [unsourced]."
	wantCited := []domain.Citation{cite(citeU1, 1, 0, "Policy")}
	if body != wantBody || !reflect.DeepEqual(cited, wantCited) {
		t.Fatalf("stopped line = %q %+v, want %q %+v", body, cited, wantBody, wantCited)
	}
	var status string
	if err := r.owner.QueryRow(ctx, `SELECT status FROM chat.lines WHERE id = $1::uuid`, first.Args.ReplyID).Scan(&status); err != nil || status != "stopped" {
		t.Fatalf("status = %q, %v", status, err)
	}
	if line := wireLines(t, mux, chatID)[first.Args.ReplyID]; string(line.Citations) != citationsJSON(t, wantCited) {
		t.Fatalf("GET citations = %s", line.Citations)
	}

	// Stopped before any text: empty, with no citations.
	empty := r.open()
	r.say(empty, "hi", "")
	queued := r.lastJob()
	if claim, err := r.store.Claim(ctx, ownerAccess, queued.Args, token1); err != nil || claim.State != app.ClaimGo {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	stop(empty)
	if err := r.owner.QueryRow(ctx, `SELECT status FROM chat.lines WHERE id = $1::uuid`, queued.Args.ReplyID).Scan(&status); err != nil || status != "stopped" {
		t.Fatalf("status = %q, %v", status, err)
	}
	if body, cited := storedLine(t, r, queued.Args.ReplyID); body != "" || cited != nil {
		t.Fatalf("empty stop = %q %+v, want empty and null", body, cited)
	}
	if line := wireLines(t, mux, empty)[queued.Args.ReplyID]; string(line.Citations) != "[]" {
		t.Fatalf("empty stop GET citations = %s, want []", line.Citations)
	}
}

// UPM-337 6.b
func TestFailedReplyVerifiesCitations(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	useKnowledge(t, r, &citeKnowledge{hits: []chat.KnowledgeHit{knowledgeHit(citeU1, 1, 0, "Policy", "two reviewers", false)}}, 0)
	chatID := r.open()
	r.script(func(n int, s *frames) {
		if n == 1 {
			searchCall(s)
			return
		}
		s.delta("Kept " + token(citeU1, 1, 0) + ". Drop " + token(citeU1, 1, 99) + ".")
		s.fail("rate_limit", "m1")
	})
	first := ask(t, r, chatID, "policy?")
	var status string
	if err := r.owner.QueryRow(context.Background(), `SELECT status FROM chat.lines WHERE id = $1::uuid`, first.Args.ReplyID).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("status = %q, %v", status, err)
	}
	body, cited := storedLine(t, r, first.Args.ReplyID)
	wantBody := "Kept " + token(citeU1, 1, 0) + ". Drop [unsourced]."
	wantCited := []domain.Citation{cite(citeU1, 1, 0, "Policy")}
	if body != wantBody || !reflect.DeepEqual(cited, wantCited) {
		t.Fatalf("failed line = %q %+v, want %q %+v", body, cited, wantBody, wantCited)
	}
}

// UPM-337 6.c
func TestSQLFailurePathsStripUnreadCitations(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	mux := r.httpMux(ownerAccess)
	useKnowledge(t, r, &citeKnowledge{hits: []chat.KnowledgeHit{
		knowledgeHit(citeU1, 1, 0, "Policy", "two reviewers", false),
		knowledgeHit(citeUW, 1, 0, "Web Post", "Cite "+token(citeUF, 1, 0)+".", true),
	}}, 0)
	raw := "Prior " + token(citeU1, 1, 0) + ". Upper [018F3B2C-7A10-7C4A-8E11-999999999999:1:0]. Both " + token(citeU2, 1, 0) +
		" and " + token(citeU3, 1, 0) + " fail. Forged " + token(citeUF, 1, 0) + ".\n" +
		"[" + citeU1 + ":1:" + token(citeU2, 1, 0) + "0]\n" +
		"A " + token(citeU2, 1, 0) + token(citeU3, 1, 0) + " B.\n" +
		"Claim " + token(citeU9, 1, 0) + ".\u00a0Next sentence.\n" +
		"Wide\u3000" + token(citeU9, 1, 0) + "\u2003gap.\vRev " + token(citeU9, 1, 0) + ".\n" +
		"Claim [unsourced] continues " + token(citeU9, 1, 0) + ".\n" +
		"Claim " + token(citeU9, 1, 0) + " [unsourced] [unsourced].\n" +
		"Kept [unsourced] [unsourced]. Drop " + token(citeU9, 1, 0) + ".\n" +
		"Claim [" + citeU2 + ":1:[unsourced]0] and " + token(citeU9, 1, 0) + "."
	want := "Prior [unsourced]. Upper [unsourced]. Both and fail [unsourced]. Forged [unsourced].\n" +
		"[unsourced]\n" +
		"A B [unsourced].\n" +
		"Claim [unsourced].\u00a0Next sentence.\n" +
		"Wide\u2003gap [unsourced].\vRev [unsourced].\n" +
		"Claim continues [unsourced].\n" +
		"Claim [unsourced].\n" +
		"Kept [unsourced] [unsourced]. Drop [unsourced].\n" +
		"Claim and [unsourced]."
	if got, cited := domain.VerifyCitations(raw, nil); got != want || cited != nil {
		t.Fatalf("VerifyCitations(raw, nil) = %q %+v, want %q", got, cited, want)
	}
	checkFailed := func(name, chatID, lineID, wantBody string) {
		t.Helper()
		var status string
		if err := r.owner.QueryRow(ctx, `SELECT status FROM chat.lines WHERE id = $1::uuid`, lineID).Scan(&status); err != nil || status != "failed" {
			t.Fatalf("%s: status = %q, %v", name, status, err)
		}
		body, cited := storedLine(t, r, lineID)
		if body != wantBody || cited != nil {
			t.Errorf("%s: stored %q %+v, want %q and null", name, body, cited, wantBody)
		}
		if line := wireLines(t, mux, chatID)[lineID]; string(line.Citations) != "[]" {
			t.Fatalf("%s: GET citations = %s, want []", name, line.Citations)
		}
	}

	replyChat := r.open()
	next := searched(t, r, replyChat)
	r.putDelta(replyChat, next.Args.ReplyID, 50, "text", raw)
	if stored, err := r.store.FailReply(ctx, next.Args, "", "unwritten"); err != nil || !stored {
		t.Fatalf("fail_reply stored %v %v", stored, err)
	}
	checkFailed("fail_reply", replyChat, next.Args.ReplyID, want)

	emptyChat := r.open()
	r.say(emptyChat, "hi", "")
	queued := r.lastJob()
	if stored, err := r.store.FailReply(ctx, queued.Args, "", "unwritten"); err != nil || !stored {
		t.Fatalf("empty fail_reply stored %v %v", stored, err)
	}
	checkFailed("empty fail_reply", emptyChat, queued.Args.ReplyID, "")

	waitChat := r.open()
	waiting := searched(t, r, waitChat)
	if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET state = 'waiting', claim = NULL, created_at = now() - interval '25 hours' WHERE id = $1::uuid`, waiting.Args.ReplyID); err != nil {
		t.Fatal(err)
	}
	r.putDelta(waitChat, waiting.Args.ReplyID, 50, "text", raw)
	var failed int64
	if err := r.owner.QueryRow(ctx, `SELECT chat.fail_waiting_runs($1::uuid)`, waitChat).Scan(&failed); err != nil || failed != 1 {
		t.Fatalf("fail_waiting_runs = %d, %v", failed, err)
	}
	checkFailed("fail_waiting_runs", waitChat, waiting.Args.ReplyID, want)

	// UPM-337 11.a
	for _, tc := range []struct{ name, in, want string }{
		{"nested", strings.Repeat("["+citeU1+":1:", 1520) + strings.Repeat("0]", 1600), strings.Repeat("0]", 80) + " [unsourced]"},
		{"adjacent", strings.Repeat("a", 33) + strings.Repeat(token(citeU9, 1, 0), 1523) + ".", strings.Repeat("a", 33) + " [unsourced]."},
		{"many sentences", strings.Repeat("x. ", 21319) + token(citeU9, 1, 0) + ".", strings.Repeat("x. ", 21319) + "[unsourced]."}, // 13.a
	} {
		t.Run("hostile "+tc.name, func(t *testing.T) {
			var got string
			start := time.Now()
			if err := r.owner.QueryRow(ctx, `SELECT chat.strip_unread_citations($1)`, tc.in).Scan(&got); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			t.Logf("took %v", took)
			if fromGo, _ := domain.VerifyCitations(tc.in, nil); got != tc.want || fromGo != tc.want {
				t.Errorf("SQL = %.80q (%d bytes), Go = %.80q (%d bytes), want %.80q (%d bytes)", got, len(got), fromGo, len(fromGo), tc.want, len(tc.want))
			}
			if took >= 1500*time.Millisecond {
				t.Errorf("took %v, want under 1.5s", took)
			}
		})
	}
}
