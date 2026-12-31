//go:build integration

package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/gateway"
	gatewayapp "github.com/upmo-ai/upmo/internal/gateway/app"
	"github.com/upmo-ai/upmo/internal/platform/svcsig"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

func TestSayQueuesNoReplyWhenRepliesAreOff(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.store.ReplyRoute = ""
	chatID := r.open()
	r.say(chatID, "hello", "")
	if got := r.jobs(); len(got) != 0 {
		t.Fatalf("jobs = %+v", got)
	}
	if err := app.Retry(context.Background(), r.store, ownerAccess, chatID, chatID, nil); !errors.Is(err, app.ErrReplies) {
		t.Fatalf("retry error = %v", err)
	}
}

// imagePart is the data of each image part of each message of one gateway call.
func imageParts(call stubCall) []string {
	var data []string
	for _, message := range call.Messages {
		for _, part := range message.Parts {
			data = append(data, part.Kind+" "+part.MIMEType+" "+part.Data)
		}
	}
	return data
}

func sayImage(t *testing.T, r *rig, access app.Access, chatID string) {
	t.Helper()
	if err := app.Say(context.Background(), r.store, access, chatID, "see image", app.Picks{Attachments: []domain.Attachment{{
		Name: "photo.png", Mime: "image/png", SizeBytes: 3, Bytes: []byte("png"),
	}}}); err != nil {
		t.Fatal(err)
	}
}

func TestReplySendsImages(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	sayImage(t, r, ownerAccess, chatID)
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("vision", 1, 1, nil, stubTool{ID: "c1", Name: "no_such_tool", Args: `{}`})
			return
		}
		s.delta("seen")
		s.done("vision", 1, 1, nil)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	// Between rounds the run keeps the history, by image id only.
	var imageID string
	if err := r.owner.QueryRow(context.Background(), `SELECT id::text FROM chat.images WHERE chat_id = $1::uuid`, chatID).Scan(&imageID); err != nil {
		t.Fatal(err)
	}
	var history string
	if err := r.owner.QueryRow(context.Background(), `SELECT history::text FROM chat.runs WHERE chat_id = $1::uuid`, chatID).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(history, imageID) || strings.Contains(history, "cG5n") {
		t.Fatalf("run history = %q, want the image id %s and no image data", history, imageID)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	r.completed(r.lastJob())
	r.say(chatID, "and now?", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	calls := r.stub.seen()
	if len(calls) != 3 {
		t.Fatalf("gateway calls = %d, want round 1, round 2 and the follow-up", len(calls))
	}
	for i, call := range calls {
		if got := imageParts(call); len(got) != 1 || got[0] != "image image/png cG5n" {
			t.Fatalf("call %d image parts = %v, want one image/png cG5n", i+1, got)
		}
	}
}

func TestReplyStreamsDeltasThenStoresTheLineAndDropsTheDeltas(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushEvery: 20 * time.Millisecond})
	release, closeRelease := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.delta("Hello ")
		s.hold(release)
		s.delta("world")
		s.done("m1", 3, 4, i64(12500))
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	done := r.runAsync(queued, 1)

	// While the model writes, the chat holds the reply as deltas: a start
	// marker and the text so far, under the id the line will get.
	eventually(t, "the first text delta", func() bool { return len(r.deltas(chatID)) == 2 })
	got := r.deltas(chatID)
	if got[0].Seq != 0 || got[0].Kind != "text" || got[0].Body != "" || got[1].Seq != 1 || got[1].Body != "Hello " {
		t.Fatalf("deltas = %+v", got)
	}
	for _, d := range got {
		if d.LineID != queued.Args.ReplyID {
			t.Fatalf("delta line = %s, want %s", d.LineID, queued.Args.ReplyID)
		}
	}
	if lines := r.lines(chatID); len(lines) != 1 {
		t.Fatalf("lines while streaming = %+v", lines)
	}

	closeRelease()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 2 {
		t.Fatalf("lines = %+v", lines)
	}
	reply := lines[1]
	if reply.ID != queued.Args.ReplyID || reply.Role != "assistant" || reply.Status != "done" || reply.Body != "Hello world" {
		t.Fatalf("reply = %+v", reply)
	}
	if reply.Model == nil || *reply.Model != "m1" || reply.Tokens != 7 || reply.Cost == nil || *reply.Cost != 12500 {
		t.Fatalf("reply cost = %+v", reply)
	}
	if reply.ReplyTo == nil || *reply.ReplyTo != lines[0].ID || reply.Attempts != nil {
		t.Fatalf("reply links = %+v", reply)
	}
	if left := r.deltas(chatID); len(left) != 0 {
		t.Fatalf("deltas after the line = %+v", left)
	}
}

func TestStopStoresPartialTextFencesWorkerAndCanRetry(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	claim, err := r.store.Claim(context.Background(), ownerAccess, queued.Args, token1)
	if err != nil || claim.State != app.ClaimGo {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	r.putDelta(chatID, queued.Args.ReplyID, 1, "text", "Hello ")
	if err := r.store.Stop(context.Background(), ownerAccess, chatID); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 2 || lines[1].Status != "stopped" || lines[1].Body != "Hello " {
		t.Fatalf("lines = %+v", lines)
	}
	if err := r.store.PutDelta(context.Background(), ownerAccess, claim, 2, "text", "late"); !errors.Is(err, app.ErrFenced) {
		t.Fatalf("late delta error = %v", err)
	}
	if got := r.deltas(chatID); len(got) != 0 {
		t.Fatalf("deltas = %+v", got)
	}
	if err := r.store.Stop(context.Background(), ownerAccess, chatID); err != nil {
		t.Fatal(err)
	}
	if err := app.Retry(context.Background(), r.store, ownerAccess, chatID, queued.Args.ReplyID, nil); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) { s.delta("Again"); s.done("m1", 1, 1, nil) })
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	got, err := app.Read(context.Background(), r.store, ownerAccess, chatID)
	if err != nil || len(got.Lines) != 2 || got.Lines[1].Status != "done" || got.Lines[1].Body != "Again" {
		t.Fatalf("read after retry = %+v, %v", got.Lines, err)
	}
}

func TestStopBeforeTextIsEmptyAndIdempotent(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	if claim, err := r.store.Claim(ctx, ownerAccess, queued.Args, token1); err != nil || claim.State != app.ClaimGo {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if err := app.Stop(ctx, r.store, ownerAccess, chatID); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 2 || lines[1].Status != "stopped" || lines[1].Body != "" {
		t.Fatalf("lines = %+v", lines)
	}
	var count int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'chat.stop'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("stop audit count = %d, %v", count, err)
	}
	if err := app.Stop(ctx, r.store, ownerAccess, chatID); err != nil {
		t.Fatal(err)
	}
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM audit.pending WHERE action = 'chat.stop'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("idempotent stop audit count = %d, %v", count, err)
	}
}

type replyMemory struct{}

func (replyMemory) SearchMemory(context.Context, chat.Access, string) (string, bool, bool, error) {
	return strings.Repeat("private fact ", 30), false, true, nil
}

type replyKnowledge struct{}

func (replyKnowledge) SearchKnowledge(context.Context, chat.Access, chat.AccessScope, []string, chat.KnowledgeQuery) (chat.KnowledgeResult, error) {
	return chat.KnowledgeResult{Hits: []chat.KnowledgeHit{{SourceID: "source", Seq: 1, Body: "curated knowledge"}}}, nil
}

type countingReplyMemory struct{ calls int }

func (m *countingReplyMemory) SearchMemory(context.Context, chat.Access, string) (string, bool, bool, error) {
	m.calls++
	return "private memory", false, true, nil
}

type countingReplyKnowledge struct {
	calls   int
	folders [][]string
	queries []chat.KnowledgeQuery
}

func (k *countingReplyKnowledge) SearchKnowledge(_ context.Context, _ chat.Access, _ chat.AccessScope, agentFolders []string, q chat.KnowledgeQuery) (chat.KnowledgeResult, error) {
	k.calls++
	k.folders, k.queries = append(k.folders, agentFolders), append(k.queries, q)
	return chat.KnowledgeResult{Hits: []chat.KnowledgeHit{{SourceID: "source", Seq: 1, Body: "private knowledge"}}}, nil
}

// UPM-328 7.e: the lookup gets the reply agent's folders, and none without an agent.
func TestAgentFoldersReachTheKnowledgeLookup(t *testing.T) {
	const folderA = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"
	r := newRig(t, app.ReplyConfig{})
	knowledge := &countingReplyKnowledge{}
	r.deps.Knowledge = knowledge
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "knowledge", Name: "search_knowledge", Args: `{"query":"notes","folders":["f1"],"from":"2026-12-25","to":"2026-12-26"}`})
	})
	agent := r.agent(ownerAccess, agents.AgentFields{Name: "Research", Instructions: "Look it up.", Enabled: true, KnowledgeFolderIDs: []string{folderA}})

	r.sayWith(r.open(), app.Picks{AgentID: agent.ID})
	r.sayWith(r.open(), app.Picks{})

	if want := [][]string{{folderA}, nil}; !reflect.DeepEqual(knowledge.folders, want) {
		t.Fatalf("agent folders = %#v, want %#v", knowledge.folders, want)
	}
	want := chat.KnowledgeQuery{Query: "notes", Folders: []string{"f1"}, From: "2026-12-25", To: "2026-12-26"}
	if !reflect.DeepEqual(knowledge.queries, []chat.KnowledgeQuery{want, want}) {
		t.Fatalf("queries = %+v, want %+v twice", knowledge.queries, want)
	}
}

func TestPrivateSearchToolsRunOnlyInPrivateChatAndPersistPrivateEvidence(t *testing.T) {
	r := newRig(t, app.ReplyConfig{OffloadAtTokens: 10})
	r.deps.Memory, r.deps.Knowledge = replyMemory{}, replyKnowledge{}
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "find facts", "")
	firstJob := r.lastJob()
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "memory", Name: "search_memory", Args: `{"query":"facts"}`}, stubTool{ID: "knowledge", Name: "search_knowledge", Args: `{"query":"notes"}`})
			return
		}
		s.delta("done")
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(firstJob, 1); err != nil {
		t.Fatal(err)
	}
	seen := r.stub.seen()
	if len(seen) < 1 {
		t.Fatal("gateway was not called")
	}
	tools := map[string]bool{}
	for _, tool := range seen[0].Tools {
		tools[tool.Name] = true
	}
	if !tools["search_memory"] || !tools["search_knowledge"] {
		t.Fatalf("private tools = %v", tools)
	}
	var next job
	for _, queued := range r.jobs() {
		if queued.Args.Round == 2 {
			next = queued
			break
		}
	}
	if next.Args.Round != 2 {
		t.Fatal("round 2 was not queued")
	}
	if err := r.run(next, 1); err != nil {
		t.Fatal(err)
	}
	var privateTurns, authoredTurns int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE private_read), count(*) FILTER (WHERE author_id = $2::uuid AND private_read) FROM chat.turns WHERE chat_id = $1::uuid`, chatID, ownerUser).Scan(&privateTurns, &authoredTurns); err != nil {
		t.Fatal(err)
	}
	if privateTurns == 0 || authoredTurns != privateTurns {
		t.Fatalf("turn privacy count=%d author count=%d", privateTurns, authoredTurns)
	}
	var privateOutputs int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.findings WHERE chat_id = $1::uuid AND kind = 'tool_output' AND private_read AND author_id = $2::uuid`, chatID, ownerUser).Scan(&privateOutputs); err != nil {
		t.Fatal(err)
	}
	if privateOutputs != 2 {
		t.Fatalf("private output count = %d", privateOutputs)
	}
}

func TestPrivateSearchToolsRefuseAfterChatIsShared(t *testing.T) {
	r := newRig(t, app.ReplyConfig{OffloadAtTokens: 10})
	memory := &countingReplyMemory{}
	knowledge := &countingReplyKnowledge{}
	r.deps.Memory, r.deps.Knowledge = memory, knowledge
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "find private facts", "")
	firstJob := r.lastJob()
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			for _, user := range []struct{ id, email, role string }{
				{ownerUser, "search-owner@example.com", "owner"},
				{otherUser, "search-sharer@example.com", "member"},
			} {
				if _, err := r.owner.Exec(ctx, `INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at) VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now()) ON CONFLICT (id) DO NOTHING`, user.id, user.email, user.role); err != nil {
					t.Error(err)
					return
				}
			}
			if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
				t.Error(err)
				return
			}
			s.doneCalls("m1", 1, 1, nil,
				stubTool{ID: "memory", Name: "search_memory", Args: `{"query":"facts"}`},
				stubTool{ID: "knowledge", Name: "search_knowledge", Args: `{"query":"notes"}`},
			)
			return
		}
		s.done("m1", 1, 1, nil)
	})
	if err := r.run(firstJob, 1); err != nil {
		t.Fatal(err)
	}
	rows, err := r.owner.Query(ctx, `SELECT tool_name, body, is_error, private_read FROM chat.turns WHERE chat_id = $1::uuid AND role = 'tool' ORDER BY seq`, chatID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	refused := map[string]bool{}
	for rows.Next() {
		var name, body string
		var isError, private bool
		if err := rows.Scan(&name, &body, &isError, &private); err != nil {
			t.Fatal(err)
		}
		refused[name] = isError && !private && body == "private tool unavailable in shared chat"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !refused["search_memory"] || !refused["search_knowledge"] {
		t.Fatalf("refused tool results = %v", refused)
	}
	if memory.calls != 0 || knowledge.calls != 0 {
		t.Fatalf("private lookup calls: memory=%d knowledge=%d", memory.calls, knowledge.calls)
	}
	var privateEvidence int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.findings WHERE chat_id = $1::uuid AND private_read`, chatID).Scan(&privateEvidence); err != nil || privateEvidence != 0 {
		t.Fatalf("private evidence=%d err=%v", privateEvidence, err)
	}
}

func TestDeleteChatCascadesAndKeepsDirectLineDeleteBlocked(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	claim, err := r.store.Claim(ctx, ownerAccess, queued.Args, token1)
	if err != nil || claim.State != app.ClaimGo {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	r.putDelta(chatID, queued.Args.ReplyID, 1, "text", "partial")
	outs := r.store.Outputs(chatID, queued.Args.ReplyID, func() (app.Access, error) { return ownerAccess, nil })
	if _, err := outs.SaveOutput(ctx, nil, "output", "body", false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `INSERT INTO chat.turns (chat_id, line_id, seq, role, body) VALUES ($1::uuid, $2::uuid, 1, 'assistant', 'turn')`, chatID, queued.Args.ReplyID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.ledger (route, link_position, model, plan_kind, failure_class, user_id, run_id, source, source_id) VALUES ('chat', 0, 'm1', 'local', '', $1::uuid, $2::uuid, 'chat', $3::uuid)`, ownerUser, queued.Args.ReplyID, chatID); err != nil {
		t.Fatal(err)
	}
	deleteAccess := ownerAccess
	deleteAccess.Allow += ",chat:delete"
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, ownerUser, deleteAccess.Allow); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chat.lines WHERE chat_id = $1::uuid`, chatID); err == nil {
		t.Fatal("direct line delete succeeded")
	}
	_ = tx.Rollback(ctx)
	if err := app.Delete(ctx, r.store, deleteAccess, chatID); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := r.owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat.chats WHERE id = $1::uuid)`, chatID).Scan(&exists); err != nil || exists {
		t.Fatalf("chat exists=%v err=%v", exists, err)
	}
	for _, table := range []string{"chat.lines", "chat.runs", "chat.deltas", "chat.findings", "chat.images", "chat.turns"} {
		var count int
		if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE chat_id = $1::uuid`, chatID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s count=%d err=%v", table, count, err)
		}
	}
	var ledger int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM gateway.ledger WHERE source = 'chat' AND source_id = $1::uuid`, chatID).Scan(&ledger); err != nil || ledger != 1 {
		t.Fatalf("ledger count=%d err=%v", ledger, err)
	}
}

func TestDeleteRejectsSharedEditorEvenWithDeletePermission(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	users, err := r.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []struct{ id, email, key string }{{ownerUser, "delete-owner@example.com", "owner"}, {otherUser, "delete-other@example.com", "member"}} {
		if _, err := users.Exec(ctx, `INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at) VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = $3), now()) ON CONFLICT (id) DO NOTHING`, user.id, user.email, user.key); err != nil {
			t.Fatal(err)
		}
	}
	if err := users.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
		t.Fatal(err)
	}
	other := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit,chat:delete", SharedView: "{" + chatID + "}", SharedEdit: "{" + chatID + "}"}
	if err := app.Delete(ctx, r.store, other, chatID); !errors.Is(err, app.ErrAccess) {
		t.Fatalf("shared editor delete = %v", err)
	}
	var exists bool
	if err := r.owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat.chats WHERE id = $1::uuid)`, chatID).Scan(&exists); err != nil || !exists {
		t.Fatalf("chat exists=%v err=%v", exists, err)
	}
}

func TestFinishRollsBackTheLineAndTheDeltaDeleteTogether(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	ctx := context.Background()
	c, err := r.store.Claim(ctx, ownerAccess, queued.Args, token1)
	if err != nil || c.State != app.ClaimGo {
		t.Fatalf("claim = %+v %v", c, err)
	}

	// A line with the reply id already stored in another chat fails the insert;
	// the delete must not stand alone.
	other := r.open()
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO chat.lines (id, chat_id, seq, role, body, model)
		SELECT $1::uuid, $2::uuid, COALESCE(MAX(seq), 0) + 1, 'assistant', 'x', 'm1'
		FROM chat.lines WHERE chat_id = $2::uuid`, queued.Args.ReplyID, other); err != nil {
		t.Fatal(err)
	}
	err = r.store.Finish(ctx, ownerAccess, c, app.ReplyEnd{Model: "m1"})
	if err == nil {
		t.Fatal("a finish over an existing line was stored")
	}
	if got := r.deltas(chatID); len(got) != 1 {
		t.Fatalf("deltas after a failed finish = %+v", got)
	}
	if got := r.lines(chatID); len(got) != 1 {
		t.Fatalf("lines after a failed finish = %+v", got)
	}
	if row := r.runRow(queued.Args.ReplyID); row.State != "running" {
		t.Fatalf("run row = %+v", row)
	}
}

func TestReplyWritesOneDeltaRowAndOneNotifyPerBatch(t *testing.T) {
	// The time flush is out of reach, so only the size flush runs.
	r := newRig(t, app.ReplyConfig{FlushEvery: time.Hour})
	release, closeRelease := holdRound(t)
	piece := strings.Repeat("p", 100)
	r.stub.reply(func(_ int, s *frames) {
		for i := 0; i < 100; i++ {
			s.delta(piece)
		}
		s.hold(release)
		s.done("m1", 1, 1, nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()

	listener, err := pgx.ConnectConfig(context.Background(), r.owner.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listener.Exec(context.Background(), "LISTEN chat_stream"); err != nil {
		t.Fatal(err)
	}
	listening, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		stop()
		<-stopped
		_ = listener.Close(context.Background())
	})
	var mu sync.Mutex
	notes := 0
	go func() {
		defer close(stopped)
		for {
			if _, err := listener.WaitForNotification(listening); err != nil {
				return
			}
			mu.Lock()
			notes++
			mu.Unlock()
		}
	}()
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return notes
	}

	done := r.runAsync(queued, 1)
	// 10,000 bytes at 2 KB: four rows of 2,100 bytes, and 1,600 bytes pending.
	eventually(t, "four text rows and the marker", func() bool { return len(r.deltas(chatID)) == 5 })
	rows := r.deltas(chatID)
	for i, row := range rows {
		want := 2100
		if i == 0 {
			want = 0
		}
		if row.Seq != i || len(row.Body) != want {
			t.Fatalf("row %d = seq %d, %d bytes", i, row.Seq, len(row.Body))
		}
	}
	closeRelease()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	// One notification each for the marker, the four batches and the line.
	eventually(t, "six notifications", func() bool { return count() >= 6 })
	time.Sleep(200 * time.Millisecond)
	if got := count(); got != 6 {
		t.Fatalf("notifications = %d, want 6", got)
	}
	lines := r.lines(chatID)
	if got := lines[1].Body; len(got) != 10000 {
		t.Fatalf("reply = %d bytes", len(got))
	}
}

func TestReplyFlushesAPendingBatchAfterTheInterval(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushEvery: 50 * time.Millisecond, FlushBytes: 1 << 20})
	release, closeRelease := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.delta("abc")
		s.hold(release)
		s.delta("def")
		s.done("m1", 1, 1, nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	done := r.runAsync(r.lastJob(), 1)

	eventually(t, "the first batch", func() bool {
		d := r.deltas(chatID)
		return len(d) == 2 && d[1].Body == "abc"
	})
	closeRelease()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	if got := r.lines(chatID)[1].Body; got != "abcdef" {
		t.Fatalf("reply = %q", got)
	}
}

func TestReplyKeepsThePartialTextWhenTheStreamFails(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.stub.reply(func(_ int, s *frames) {
		s.delta("part of ")
		s.delta("an answer")
		s.fail("rate_limit", "m1")
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	if err := r.run(queued, 1); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	reply := lines[1]
	if reply.Status != "failed" || reply.Body != "part of an answer" || reply.ID != queued.Args.ReplyID {
		t.Fatalf("reply = %+v", reply)
	}
	if reply.Model == nil || *reply.Model != "m1" || reply.ReplyTo == nil || *reply.ReplyTo != lines[0].ID {
		t.Fatalf("reply = %+v", reply)
	}
	if len(reply.Attempts) != 1 || reply.Attempts[0] != (domain.Attempt{Model: "m1", Class: "rate_limit"}) {
		t.Fatalf("attempts = %+v", reply.Attempts)
	}
	if left := r.deltas(chatID); len(left) != 0 {
		t.Fatalf("deltas = %+v", left)
	}
}

func TestAFailedReplyLogsItsClassWithoutTheError(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.stub.reply(func(_ int, s *frames) { s.fail("no_model", "") })
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	if err := r.run(queued, 1); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 2 || lines[1].ID != queued.Args.ReplyID || lines[1].Status != "failed" ||
		len(lines[1].Attempts) != 1 || lines[1].Attempts[0] != (domain.Attempt{Class: "no_model"}) {
		t.Fatalf("stored lines = %+v", lines)
	}
	logs := r.logs.String()
	if strings.Contains(logs, "chat: model no_model on ") {
		t.Fatalf("log includes error text: %s", logs)
	}
	decoder := json.NewDecoder(strings.NewReader(logs))
	count := 0
	for {
		var record map[string]any
		if err := decoder.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		if record["msg"] != "chat reply failed" {
			continue
		}
		count++
		if len(record) != 6 || record["time"] == nil || record["level"] != "WARN" ||
			record["chat"] != chatID || record["line"] != queued.Args.ReplyID || record["class"] != "no_model" {
			t.Fatalf("reply failure log = %v", record)
		}
	}
	if count != 1 {
		t.Fatalf("expected one reply failure log, got %d: %s", count, logs)
	}
}

func TestReplyOfAllFailedLinksListsEveryModelAndWritesNoticesAsStatusRows(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	release, closeRelease := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.attempt("m1", "rate_limit", "m2")
		s.attempt("m2", "transient", "")
		s.hold(release)
		s.fail("transient", "m2")
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	done := r.runAsync(r.lastJob(), 1)

	eventually(t, "both notices", func() bool { return len(r.deltas(chatID)) == 3 })
	rows := r.deltas(chatID)
	if rows[1].Kind != "status" || rows[1].Seq != 1 ||
		rows[1].Body != `{"failed_model":"m1","class":"rate_limit","next_model":"m2"}` ||
		rows[2].Kind != "status" || rows[2].Body != `{"failed_model":"m2","class":"transient","next_model":""}` {
		t.Fatalf("deltas = %+v", rows)
	}
	closeRelease()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	reply := r.lines(chatID)[1]
	if reply.Status != "failed" || reply.Body != "" {
		t.Fatalf("reply = %+v", reply)
	}
	want := []domain.Attempt{{Model: "m1", Class: "rate_limit"}, {Model: "m2", Class: "transient"}}
	if len(reply.Attempts) != 2 || reply.Attempts[0] != want[0] || reply.Attempts[1] != want[1] {
		t.Fatalf("attempts = %+v", reply.Attempts)
	}
}

func TestReplyAsksTheRouteOfTheLineAndNoOtherKey(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.stub.reply(func(_ int, s *frames) { s.delta("ok"); s.done("m1", 1, 1, nil) })
	chatID := r.open()

	r.say(chatID, "one", "draft")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	r.say(chatID, "two", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}

	calls := r.stub.seen()
	if len(calls) != 2 || calls[0].Route != "draft" || calls[1].Route != "chat" {
		t.Fatalf("routes = %+v", calls)
	}
	for _, call := range calls {
		if call.UserID != ownerUser || call.CredentialRef != "" || call.MaxOutputTokens != 4096 {
			t.Fatalf("call = %+v", call)
		}
	}
}

func TestHistoryLeavesOutFailedAndReplacedLines(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	ctx := context.Background()

	// 1: the first try fails.
	r.stub.reply(func(_ int, s *frames) { s.delta("broken"); s.fail("transient", "m1") })
	r.say(chatID, "q1", "")
	first := r.lastJob()
	if err := r.run(first, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(first)
	failed := r.lines(chatID)[1]

	// 2: a retry succeeds.
	r.stub.reply(func(_ int, s *frames) { s.delta("a1"); s.done("m1", 1, 1, nil) })
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, failed.ID, &app.Picks{Route: "other"}); err != nil {
		t.Fatal(err)
	}
	retry := r.lastJob()
	if retry.Args.LineID != first.Args.LineID || retry.Args.ReplyID == first.Args.ReplyID || retry.Args.Route != "other" {
		t.Fatalf("retry args = %+v", retry.Args)
	}
	if err := r.run(retry, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(retry)
	if calls := r.stub.seen(); calls[len(calls)-1].Route != "other" {
		t.Fatalf("retry route = %+v", calls[len(calls)-1])
	}

	// 3: the next question sees the question and its good answer only.
	r.say(chatID, "q2", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	calls := r.stub.seen()
	sent := calls[len(calls)-1].Messages
	want := []struct{ role, text string }{{"user", "q1"}, {"assistant", "a1"}, {"user", "q2"}}
	if len(sent) != len(want) {
		t.Fatalf("history = %+v", sent)
	}
	for i := range want {
		if sent[i].Role != want[i].role || sent[i].Text != want[i].text {
			t.Fatalf("history[%d] = %+v", i, sent[i])
		}
	}

	// The failed line is still stored.
	if got := r.lines(chatID); len(got) != 5 || got[1].Status != "failed" {
		t.Fatalf("lines = %+v", got)
	}
}

func TestHistoryDropsADoneReplyAReplacementSuperseded(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "q1", "")
	user := r.lines(chatID)[0]
	for _, body := range []string{"old answer", "new answer"} {
		if _, err := r.owner.Exec(context.Background(), `
			INSERT INTO chat.lines (chat_id, seq, role, body, model, reply_to)
			SELECT $1::uuid, max(seq) + 1, 'assistant', $2, 'm1', $3::uuid FROM chat.lines WHERE chat_id = $1::uuid`,
			chatID, body, user.ID); err != nil {
			t.Fatal(err)
		}
	}
	r.stub.reply(func(_ int, s *frames) { s.delta("ok"); s.done("m1", 1, 1, nil) })
	r.settle(chatID)
	r.say(chatID, "q2", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	sent := r.stub.seen()[0].Messages
	if len(sent) != 3 || sent[1].Text != "new answer" {
		t.Fatalf("history = %+v", sent)
	}
}

func TestReplyHistoryKeepsEarlierLinesBeforeRollingSummaryThreshold(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.stub.reply(func(_ int, s *frames) { s.delta("ok"); s.done("m1", 1, 1, nil) })
	chatID := r.open()
	for _, body := range []string{"aaaaaaaa", "bbbb", "cc"} {
		r.say(chatID, body, "")
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
	}
	// The round keeps the full transcript until token-based compaction is needed.
	calls := r.stub.seen()
	sent := calls[2].Messages
	if len(sent) != 5 || sent[0].Text != "aaaaaaaa" || sent[1].Text != "ok" || sent[2].Text != "bbbb" || sent[3].Text != "ok" || sent[4].Text != "cc" {
		t.Fatalf("history = %+v", sent)
	}
}

func TestRetryHidesTheFailedLineOnceItSucceeds(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.stub.reply(func(_ int, s *frames) { s.fail("credential", "m1") })
	r.say(chatID, "q", "")
	first := r.lastJob()
	if err := r.run(first, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(first)

	read := func() []app.Line {
		got, err := app.Read(ctx, r.store, ownerAccess, chatID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Lines
	}
	shown := read()
	if len(shown) != 2 || shown[1].Status != "failed" || shown[1].ReplyTo == nil || *shown[1].ReplyTo != shown[0].ID {
		t.Fatalf("thread before the retry = %+v", shown)
	}
	failed := shown[1]

	// A line that is not a failed reply, an unknown line and a stranger are refused.
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, shown[0].ID, nil); !errors.Is(err, app.ErrRetry) {
		t.Fatalf("retry of a user line = %v", err)
	}
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, "018f3b2c-7a10-7c4a-8e11-999999999999", nil); !errors.Is(err, app.ErrNoLine) {
		t.Fatalf("retry of no line = %v", err)
	}
	if err := app.Retry(ctx, r.store, otherAccess, chatID, failed.ID, nil); !errors.Is(err, app.ErrGone) {
		t.Fatalf("retry by a stranger = %v", err)
	}

	if err := app.Retry(ctx, r.store, ownerAccess, chatID, failed.ID, nil); err != nil {
		t.Fatal(err)
	}
	// One reply at a time per line: a second click is refused while the first waits.
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, failed.ID, nil); !errors.Is(err, app.ErrBusy) {
		t.Fatalf("second retry = %v", err)
	}
	if got := read(); len(got) != 2 {
		t.Fatalf("thread while the retry waits = %+v", got)
	}

	r.stub.reply(func(_ int, s *frames) { s.delta("fixed"); s.done("m1", 1, 1, nil) })
	retry := r.lastJob()
	if err := r.run(retry, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(retry)
	got := read()
	if len(got) != 2 || got[1].Body != "fixed" || got[1].Status != "done" {
		t.Fatalf("thread after the retry = %+v", got)
	}
	if stored := r.lines(chatID); len(stored) != 3 || stored[1].Status != "failed" {
		t.Fatalf("stored lines = %+v", stored)
	}
	// Answered now, the failed line cannot be retried again.
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, failed.ID, nil); !errors.Is(err, app.ErrRetry) {
		t.Fatalf("retry after success = %v", err)
	}
}

func TestDeltasAreUnderRowSecurity(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.putDelta(chatID, "018f3b2c-7a10-7c4a-8e11-999999999999", 1, "text", "secret")

	as := func(access app.Access) pgx.Tx {
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		if _, err := tx.Exec(ctx, `
			SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true),
			       set_config('upmo.teams', '{}', true), set_config('upmo.shared_view', $3, true),
			       set_config('upmo.shared_edit', '{}', true)`,
			access.UserID, access.Allow, nonEmpty(access.SharedView)); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	count := func(tx pgx.Tx) int {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM chat.deltas`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Another person sees nothing and deletes nothing.
	stranger := as(otherAccess)
	if n := count(stranger); n != 0 {
		t.Fatalf("a stranger reads %d deltas", n)
	}
	if tag, err := stranger.Exec(ctx, `DELETE FROM chat.deltas`); err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("a stranger deleted %d deltas: %v", tag.RowsAffected(), err)
	}
	if _, err := stranger.Exec(ctx, `
		INSERT INTO chat.deltas (chat_id, line_id, seq, body) VALUES ($1::uuid, $1::uuid, 9, 'x')`, chatID); err == nil {
		t.Fatal("a stranger wrote a delta")
	}

	// A person who may only view the chat reads its deltas and still cannot
	// write or delete them.
	viewer := as(chat.Access{UserID: viewerUser, Allow: "chat:view", SharedView: "{" + chatID + "}"})
	if n := count(viewer); n != 1 {
		t.Fatalf("a viewer reads %d deltas", n)
	}
	if tag, err := viewer.Exec(ctx, `DELETE FROM chat.deltas`); err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("a viewer deleted %d deltas: %v", tag.RowsAffected(), err)
	}

	// The owner reads and deletes their own.
	owner := as(ownerAccess)
	if n := count(owner); n != 1 {
		t.Fatalf("the owner reads %d deltas", n)
	}
	if tag, err := owner.Exec(ctx, `DELETE FROM chat.deltas`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("the owner deleted %d deltas: %v", tag.RowsAffected(), err)
	}
}

func TestSweepDeletesOnlyDeltasOlderThanTwoHours(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")

	put := func(line string, seq int) {
		r.putDelta(chatID, line, seq, "text", "x")
	}
	const stale, hourOld, fresh = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb", "018f3b2c-7a10-7c4a-8e11-cccccccccccc"
	put(stale, 1)
	put(hourOld, 1)
	put(fresh, 1)
	if _, err := r.owner.Exec(ctx, `UPDATE chat.deltas SET at = now() - interval '3 hours' WHERE line_id = $1::uuid`, stale); err != nil {
		t.Fatal(err)
	}
	// A rescued job may be an hour late and still needs its deltas.
	if _, err := r.owner.Exec(ctx, `UPDATE chat.deltas SET at = now() - interval '1 hour' WHERE line_id = $1::uuid`, hourOld); err != nil {
		t.Fatal(err)
	}

	swept, err := r.store.Sweep(ctx)
	if err != nil || swept != 1 {
		t.Fatalf("swept %d: %v", swept, err)
	}
	left := r.deltas(chatID)
	if len(left) != 2 {
		t.Fatalf("deltas = %+v", left)
	}
	for _, d := range left {
		if d.LineID == stale {
			t.Fatalf("the stale delta survived: %+v", left)
		}
	}

	// A finding and a run are not deltas: the sweep leaves both alone.
	var findingID string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO chat.findings (chat_id, line_id, kind, title, body)
		VALUES ($1::uuid, $2::uuid, 'tool_output', 'T', 'x') RETURNING id::text`,
		chatID, r.lastJob().Args.ReplyID).Scan(&findingID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.findings SET created_at = now() - interval '3 hours' WHERE id = $1::uuid`, findingID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET created_at = now() - interval '3 hours' WHERE id = $1::uuid`, r.lastJob().Args.ReplyID); err != nil {
		t.Fatal(err)
	}
	swept, err = r.store.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var runs int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.runs WHERE id = $1::uuid`, r.lastJob().Args.ReplyID).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("runs = %d %v", runs, err)
	}
	var findings int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.findings WHERE id = $1::uuid`, findingID).Scan(&findings); err != nil || findings != 1 {
		t.Fatalf("findings = %d %v", findings, err)
	}
}

func TestSweepTakesNoAgeSoACallerCannotWidenIt(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")
	r.putDelta(chatID, replyID, 1, "text", "live")
	// The request role may call the function, with no argument and only so.
	for _, call := range []string{
		`SELECT chat.sweep_deltas(interval '-1 year')`,
		`SELECT chat.sweep_deltas(interval '0')`,
	} {
		if _, err := r.pool.Exec(ctx, call); err == nil {
			t.Fatalf("%s was accepted", call)
		}
	}
	if got := r.deltas(chatID); len(got) != 1 {
		t.Fatalf("a live delta was swept: %+v", got)
	}
}

func TestSweepWorksForAnOwnerThatIsNeitherSuperuserNorBypassRLS(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")
	const role = "chat_sweep_owner"
	if _, err := r.owner.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			_, _ = r.owner.Exec(context.Background(), stmt)
		}
	})
	// The table and the function belong to a role with no privilege of its own.
	for _, stmt := range []string{
		`ALTER TABLE chat.deltas OWNER TO ` + role,
		`ALTER FUNCTION chat.sweep_deltas() OWNER TO ` + role,
		`GRANT USAGE ON SCHEMA chat TO ` + role,
		// What the policies of the table look at, which a real owner has.
		`GRANT SELECT ON chat.chats TO ` + role,
		`GRANT USAGE ON SCHEMA identity TO ` + role,
		`GRANT EXECUTE ON FUNCTION identity.may(text, text, uuid, text, uuid, uuid) TO ` + role,
		`GRANT EXECUTE ON FUNCTION chat.fail_waiting_runs(uuid) TO ` + role,
		`GRANT SELECT ON chat.runs TO ` + role,
	} {
		if _, err := r.owner.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var super, bypass, forced bool
	if err := r.owner.QueryRow(ctx, `
		SELECT rolsuper, rolbypassrls, (SELECT relforcerowsecurity FROM pg_class WHERE oid = 'chat.deltas'::regclass)
		FROM pg_roles WHERE rolname = $1`, role).Scan(&super, &bypass, &forced); err != nil || super || bypass || !forced {
		t.Fatalf("owner super %v bypass %v forced %v: %v", super, bypass, forced, err)
	}

	for i, age := range []string{"3 hours", "1 hour"} {
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO chat.deltas (chat_id, line_id, seq, body, at)
			SELECT $1::uuid, gen_random_uuid(), $2, 'x', now() - $3::interval`, chatID, i+1, age); err != nil {
			t.Fatal(err)
		}
	}
	// The request role cannot read or delete them itself.
	var visible int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM chat.deltas`).Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("the request role sees %d deltas: %v", visible, err)
	}
	swept, err := r.store.Sweep(ctx)
	if err != nil || swept != 1 {
		t.Fatalf("swept %d: %v", swept, err)
	}
	if got := r.deltas(chatID); len(got) != 1 {
		t.Fatalf("deltas = %+v", got)
	}
}

func nonEmpty(literal string) string {
	if literal == "" {
		return "{}"
	}
	return literal
}

// failedReply returns the one failed reply of a chat and fails if it is not.
func failedReply(t *testing.T, r *rig, chatID string) lineRow {
	t.Helper()
	lines := r.lines(chatID)
	if len(lines) != 2 || lines[1].Role != "assistant" || lines[1].Status != "failed" ||
		lines[1].ReplyTo == nil || *lines[1].ReplyTo != lines[0].ID {
		t.Fatalf("lines = %+v", lines)
	}
	return lines[1]
}

func reasonOf(l lineRow) string { return domain.Reason(l.Attempts[len(l.Attempts)-1].Class) }

func TestAnAuthorWhoLostAccessBeforeTheJobStartedStillGetsAFailedReply(t *testing.T) {
	for name, lose := range map[string]func(r *rig){
		"edit taken away": func(r *rig) { r.setAccess(ownerUser, chat.Access{UserID: ownerUser, Allow: "chat:view"}) },
		"no chat access":  func(r *rig) { r.dropAccess(ownerUser) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, app.ReplyConfig{})
			chatID := r.open()
			r.say(chatID, "hi", "")
			lose(r)
			if err := r.run(r.lastJob(), 1); err != nil {
				t.Fatal(err)
			}
			reply := failedReply(t, r, chatID)
			if reasonOf(reply) != "you no longer have access to this chat" || reply.Body != "" {
				t.Fatalf("reply = %+v", reply)
			}
			if calls := r.stub.seen(); len(calls) != 0 {
				t.Fatalf("the model was asked: %+v", calls)
			}
		})
	}
}

// revokingDefaults takes the author's access away after the reply was claimed.
type revokingDefaults struct {
	app.DefaultLookup
	revoke func()
}

func (d revokingDefaults) PersonalDefaults(ctx context.Context, access app.Access) (chatRow, summarize *domain.PersonalDefault, err error) {
	defer d.revoke()
	return d.DefaultLookup.PersonalDefaults(ctx, access)
}

func TestReplySendsNoImageWhenAccessEndsBeforeTheCall(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.deps.Defaults = revokingDefaults{DefaultLookup: r.store, revoke: func() { r.dropAccess(ownerUser) }}
	worker, err := app.NewReplyWorker(r.deps)
	if err != nil {
		t.Fatal(err)
	}
	r.worker = worker
	chatID := r.open()
	sayImage(t, r, ownerAccess, chatID)
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if reply := failedReply(t, r, chatID); reasonOf(reply) != "you no longer have access to this chat" {
		t.Fatalf("reply = %+v, want access failure", reply)
	}
	if calls := r.stub.seen(); len(calls) != 0 {
		t.Fatalf("gateway calls = %d, want none", len(calls))
	}
}

func TestReplyImagesAfterRevokedApproval(t *testing.T) {
	r, _ := newToolsRig(t)
	seedToolsIdentity(t, r)
	ctx := context.Background()
	ownerFull := chat.Access{
		UserID: ownerUser,
		Allow:  "chat:create,chat:view,chat:edit,task:create,task:view,task:edit",
		Teams:  "{" + toolsTeamA + "}",
	}
	r.setAccess(ownerUser, ownerFull)
	chatID := r.open()
	sayImage(t, r, ownerFull, chatID)
	r.stub.reply(func(_ int, s *frames) {
		s.doneCalls("vision", 1, 1, nil, stubTool{ID: "open1", Name: "open_task", Args: `{"goal":"Bug"}`})
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if calls := r.stub.seen(); len(calls) != 1 || len(imageParts(calls[0])) != 1 {
		t.Fatalf("calls before the approval = %+v, want one with the image", calls)
	}
	var holdID string
	if err := r.owner.QueryRow(ctx, `SELECT id::text FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	if err := app.ApproveHold(ctx, r.store, ownerFull, chatID, holdID, false); err != nil {
		t.Fatal(err)
	}
	r.setAccess(ownerUser, chat.Access{UserID: ownerUser, Allow: "chat:view"})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if reply := failedReply(t, r, chatID); reasonOf(reply) != "you no longer have access to this chat" {
		t.Fatalf("reply after revoked access = %+v, want access failure", reply)
	}
	if calls := r.stub.seen(); len(calls) != 1 {
		t.Fatalf("gateway calls after revoked access = %d, want no call after the approval", len(calls))
	}
}

func TestAnErrorBeforeTheReplyBeginsFailsItOnTheLastAttempt(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	r.failLookups(errors.New("identity is down"))

	if err := r.run(queued, 1); err == nil {
		t.Fatal("the first attempt hid the error")
	}
	if got := r.lines(chatID); len(got) != 1 {
		t.Fatalf("a reply was stored on the first attempt: %+v", got)
	}
	if err := r.run(queued, 2); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reasonOf(reply) != "the reply could not be written" || reply.ID != queued.Args.ReplyID {
		t.Fatalf("reply = %+v", reply)
	}
}

func TestFailReplyIsNarrow(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	user := r.lines(chatID)[0]
	r.putDelta(chatID, queued.Args.ReplyID, 1, "text", "partial")
	// An unrelated reply's delta must survive.
	r.putDelta(chatID, replyID, 1, "text", "other")

	if _, err := r.store.FailReply(ctx, queued.Args, "", "anything"); err == nil {
		t.Fatal("a free reason was accepted")
	}
	if stored, err := r.store.FailReply(ctx, app.ReplyJobArgs{ChatID: chatID, LineID: user.ID, ReplyID: "018f3b2c-7a10-7c4a-8e11-777777777777", Round: 1}, "", "access"); err != nil || stored {
		t.Fatalf("a reply id with no run: stored %v %v", stored, err)
	}
	// A round that is not the run's next round is fenced out.
	if stored, err := r.store.FailReply(ctx, app.ReplyJobArgs{ChatID: chatID, LineID: user.ID, ReplyID: queued.Args.ReplyID, Round: 2}, "", "access"); err != nil || stored {
		t.Fatalf("a wrong round: stored %v %v", stored, err)
	}
	if got := r.lines(chatID); len(got) != 1 {
		t.Fatalf("a refused call stored a line: %+v", got)
	}
	if stored, err := r.store.FailReply(ctx, queued.Args, "", "access"); err != nil || !stored {
		t.Fatalf("stored %v %v", stored, err)
	}
	reply := failedReply(t, r, chatID)
	if reply.Body != "partial" {
		t.Fatalf("reply = %+v", reply)
	}
	if left := r.deltas(chatID); len(left) != 1 || left[0].LineID != replyID {
		t.Fatalf("deltas = %+v", left)
	}
	if stored, err := r.store.FailReply(ctx, queued.Args, "", "access"); err != nil || stored {
		t.Fatalf("again: stored %v %v", stored, err)
	}
	r.completed(queued)
	r.stub.reply(func(_ int, s *frames) { s.delta("ok"); s.done("m1", 1, 1, nil) })
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, reply.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `DELETE FROM chat.deltas`); err != nil {
		t.Fatal(err)
	}
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if stored, err := r.store.FailReply(ctx, r.lastJob().Args, "", "unwritten"); err != nil || stored {
		t.Fatalf("a done line was failed: stored %v %v", stored, err)
	}
}

func TestEditAccessRevokedMidStreamStopsTheWritesAndFailsTheReply(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushBytes: 4, AccessEvery: 40 * time.Millisecond})
	release, _ := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.delta("seen")
		s.hold(release)
		s.delta("unseen")
		s.done("m1", 1, 1, nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	done := r.runAsync(r.lastJob(), 1)
	eventually(t, "the first text", func() bool { return len(r.deltas(chatID)) == 2 })

	// The share is withdrawn while the model is still writing.
	r.setAccess(ownerUser, chat.Access{UserID: ownerUser, Allow: "chat:view"})
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reply.Body != "seen" || reasonOf(reply) != "you no longer have access to this chat" {
		t.Fatalf("reply = %+v", reply)
	}
	if left := r.deltas(chatID); len(left) != 0 {
		t.Fatalf("deltas = %+v", left)
	}
}

func TestEditAccessRevokedJustBeforeTheLineIsStoredFailsTheReply(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.stub.reply(func(_ int, s *frames) {
		s.delta("whole answer")
		r.setAccess(ownerUser, chat.Access{UserID: ownerUser, Allow: "chat:view"})
		s.done("m1", 1, 1, nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reasonOf(reply) != "you no longer have access to this chat" {
		t.Fatalf("reply = %+v", reply)
	}
}

// failingRows is the real store with a delta write that fails from the nth on.
type failingRows struct {
	app.ReplyRows
	mu     sync.Mutex
	writes int
	from   int
	commit bool // write to the store, then fail
}

func (f *failingRows) PutDelta(ctx context.Context, access app.Access, claim app.Claim, seq int, kind, body string) error {
	f.mu.Lock()
	f.writes++
	n := f.writes
	f.mu.Unlock()
	if n >= f.from {
		if f.commit {
			_ = f.ReplyRows.PutDelta(ctx, access, claim, seq, kind, body)
		}
		return errors.New("the database went away")
	}
	return f.ReplyRows.PutDelta(ctx, access, claim, seq, kind, body)
}

func TestAFailedDeltaWriteEndsInAFailedLineWithTheTextSoFar(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushBytes: 3})
	// "abc" is written; "def" cannot be, and the text of that batch is kept.
	deps := r.deps
	deps.Rows = &failingRows{ReplyRows: r.store, from: 2}
	var err error
	if r.worker, err = app.NewReplyWorker(deps); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) { s.delta("abc"); s.delta("def"); s.delta("ghi"); s.done("m1", 1, 1, nil) })
	chatID := r.open()
	r.say(chatID, "hi", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reply.Body != "abcdef" || reasonOf(reply) != "the reply could not be written" {
		t.Fatalf("reply = %+v", reply)
	}
	if left := r.deltas(chatID); len(left) != 0 {
		t.Fatalf("deltas = %+v", left)
	}

	// A batch that committed before its error is not doubled.
	t.Run("a committed batch is not doubled", func(t *testing.T) {
		r := newRig(t, app.ReplyConfig{FlushBytes: 3})
		deps := r.deps
		deps.Rows = &failingRows{ReplyRows: r.store, from: 2, commit: true}
		var err error
		if r.worker, err = app.NewReplyWorker(deps); err != nil {
			t.Fatal(err)
		}
		r.stub.reply(func(_ int, s *frames) { s.delta("abc"); s.delta("def"); s.done("m1", 1, 1, nil) })
		chatID := r.open()
		r.say(chatID, "hi", "")
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
		if reply := failedReply(t, r, chatID); reply.Body != "abcdef" {
			t.Fatalf("reply = %+v", reply)
		}
	})
}

func TestAJobTimeoutEndsInAFailedLineThatKeepsTheText(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushEvery: time.Hour})
	r.stub.reply(func(_ int, s *frames) {
		s.delta("so far")
		s.hold(nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := r.runCtx(ctx, r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reply.Body != "so far" || reasonOf(reply) != "timed out" {
		t.Fatalf("reply = %+v", reply)
	}
}

func TestAGracefulShutdownEndsInAFailedLineThatKeepsTheText(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushEvery: time.Hour})
	r.stub.reply(func(_ int, s *frames) {
		s.delta("so far")
		s.hold(nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- r.runCtx(ctx, r.lastJob(), 1) }()
	eventually(t, "the model to be asked", func() bool { return len(r.stub.seen()) == 1 })
	time.Sleep(100 * time.Millisecond)
	stop()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reply.Body != "so far" || reasonOf(reply) != "stopped" {
		t.Fatalf("reply = %+v", reply)
	}
}

func TestAnAccessLookupThatFailsMidStreamCountsAsAccessLost(t *testing.T) {
	r := newRig(t, app.ReplyConfig{FlushBytes: 4, AccessEvery: 40 * time.Millisecond})
	release, _ := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.delta("seen")
		s.hold(release)
		s.delta("unseen")
		s.done("m1", 1, 1, nil)
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	done := r.runAsync(r.lastJob(), 1)
	eventually(t, "the first text", func() bool { return len(r.deltas(chatID)) == 2 })
	r.failLookups(errors.New("identity is down"))
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	if reply.Body != "seen" || reasonOf(reply) != "you no longer have access to this chat" {
		t.Fatalf("reply = %+v", reply)
	}
}

func TestAFailedReplyIsStoredOnlyUnderAccessThatIsStillThere(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	r.stub.reply(func(_ int, s *frames) {
		s.delta("partial")
		r.failLookups(errors.New("identity is down"))
		s.fail("transient", "m1")
	})
	chatID := r.open()
	r.say(chatID, "hi", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	reply := failedReply(t, r, chatID)
	// The reply failed on its own; with the lookup down it is stored as an
	// access failure, through fail_reply, not under the old snapshot.
	if reasonOf(reply) != "you no longer have access to this chat" || reply.Body != "" {
		t.Fatalf("reply = %+v", reply)
	}
}

func TestAReplyIdWhoseDeltasBelongToAnotherChatIsNeitherAdoptedNorDeleted(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	other := r.open()
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	r.putDelta(other, queued.Args.ReplyID, 5, "text", "b-secret")
	r.stub.reply(func(_ int, s *frames) { s.delta("mine"); s.done("m1", 1, 1, nil) })
	if err := r.run(queued, 1); err != nil {
		t.Fatal(err)
	}
	lines := r.lines(chatID)
	if len(lines) != 2 || lines[1].Status != "done" || lines[1].Body != "mine" {
		t.Fatalf("lines = %+v", lines)
	}
	if left := r.deltas(other); len(left) != 1 || left[0].Body != "b-secret" {
		t.Fatalf("the other chat's deltas = %+v", left)
	}

	// The same through fail_reply: it neither reads nor deletes them.
	third := r.open()
	r.say(third, "again", "")
	j := r.lastJob()
	r.putDelta(other, j.Args.ReplyID, 6, "text", "c-secret")
	if stored, err := r.store.FailReply(ctx, j.Args, "", "access"); err != nil || !stored {
		t.Fatalf("stored %v %v", stored, err)
	}
	if got := r.lines(third)[1]; got.Body != "" {
		t.Fatalf("fail_reply adopted another chat's text: %+v", got)
	}
	if left := r.deltas(other); len(left) != 2 {
		t.Fatalf("the other chat's deltas = %+v", left)
	}
}

func TestAWorkerWithNoRunReturnsCleanly(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	// A missing run is a clean no-op, including when deletion removed it.
	queued.Args.ReplyID = "018f3b2c-7a10-7c4a-8e11-999999999999"
	r.dropAccess(ownerUser)
	if err := r.run(queued, 1); err != nil {
		t.Fatalf("missing run returned an error: %v", err)
	}
}

func TestFailReplyWithNoRunIsClean(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "hi", "")
	if stored, err := r.store.FailReply(context.Background(), app.ReplyJobArgs{ChatID: chatID, ReplyID: replyID, Round: 1}, "", "access"); err != nil || stored {
		t.Fatalf("stored %v %v", stored, err)
	}
	if got := r.lines(chatID); len(got) != 1 {
		t.Fatalf("lines = %+v", got)
	}
}

func TestThePinGoesFromTheLineToTheGatewayAndARetryReusesItUnlessOverridden(t *testing.T) {
	const (
		accountA = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01"
	)
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	ctx := context.Background()
	agent := r.agent(ownerAccess, agents.AgentFields{Name: "Research", Enabled: true}).ID
	pin := func(call stubCall) string {
		if call.Pin == nil {
			return ""
		}
		return call.Pin.AccountID + "/" + call.Pin.Model
	}

	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.fail("transient", "m1")
			return
		}
		s.delta("ok")
		s.done("m1", 1, 1, nil)
	})
	if err := app.Say(ctx, r.store, ownerAccess, chatID, "q", app.Picks{Route: "fast", PinAccount: accountA, PinModel: "gpt-x", AgentID: agent}); err != nil {
		t.Fatal(err)
	}
	first := r.lastJob()
	if first.Args.PinAccount != accountA || first.Args.PinModel != "gpt-x" || first.Args.AgentID != agent {
		t.Fatalf("job args = %+v", first.Args)
	}
	if err := r.run(first, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(first)
	if got := r.stub.seen(); len(got) != 1 || pin(got[0]) != accountA+"/gpt-x" || got[0].Route != "fast" {
		t.Fatalf("first call = %+v", got)
	}
	failed := r.lines(chatID)[1]

	// A retry with nothing given asks again with the stored picks.
	if err := app.Retry(ctx, r.store, ownerAccess, chatID, failed.ID, nil); err != nil {
		t.Fatal(err)
	}
	again := r.lastJob()
	if again.Args.PinAccount != accountA || again.Args.PinModel != "gpt-x" || again.Args.AgentID != agent || again.Args.Route != "fast" {
		t.Fatalf("reused args = %+v", again.Args)
	}
	if err := r.run(again, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(again)
	if got := r.stub.seen(); len(got) != 2 || pin(got[1]) != accountA+"/gpt-x" || got[1].Route != "fast" {
		t.Fatalf("reused call = %+v", got)
	}
}

func TestARetryWithPicksOverridesTheStoredOnesAsAWhole(t *testing.T) {
	const (
		accountA = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa01"
		accountB = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa02"
	)
	r := newRig(t, app.ReplyConfig{})
	chatID := r.open()
	ctx := context.Background()
	r.stub.reply(func(_ int, s *frames) { s.fail("transient", "m1") })
	if err := app.Say(ctx, r.store, ownerAccess, chatID, "q", app.Picks{Route: "fast", PinAccount: accountA, PinModel: "gpt-x"}); err != nil {
		t.Fatal(err)
	}
	first := r.lastJob()
	if err := r.run(first, 1); err != nil {
		t.Fatal(err)
	}
	r.completed(first)
	failed := r.lines(chatID)[1]

	if err := app.Retry(ctx, r.store, ownerAccess, chatID, failed.ID, &app.Picks{PinAccount: accountB, PinModel: "other-m"}); err != nil {
		t.Fatal(err)
	}
	retry := r.lastJob()
	if retry.Args.PinAccount != accountB || retry.Args.PinModel != "other-m" || retry.Args.Route != "chat" {
		t.Fatalf("override args = %+v", retry.Args)
	}
	if err := r.run(retry, 1); err != nil {
		t.Fatal(err)
	}
	got := r.stub.seen()
	if last := got[len(got)-1]; last.Pin == nil || last.Pin.AccountID != accountB || last.Pin.Model != "other-m" || last.Route != "chat" {
		t.Fatalf("override call = %+v", last)
	}
	var stored string
	if err := r.owner.QueryRow(ctx, `SELECT pin_account_id::text || '/' || pin_model FROM chat.lines WHERE chat_id = $1::uuid AND seq = 1`, chatID).Scan(&stored); err != nil || stored != accountA+"/gpt-x" {
		t.Fatalf("the user line's stored pin = %q %v", stored, err)
	}
}

func TestFailReply_UPM252_WorksForAnOwnerThatIsNeitherSuperuserNorBypassRLS(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	r.putDelta(chatID, queued.Args.ReplyID, 1, "text", "partial")
	const role = "chat_fail_owner"
	if _, err := r.owner.Exec(ctx, `DROP ROLE IF EXISTS `+role); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `CREATE ROLE `+role+` NOSUPERUSER NOBYPASSRLS NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`REASSIGN OWNED BY ` + role + ` TO CURRENT_USER`, `DROP OWNED BY ` + role, `DROP ROLE ` + role} {
			_, _ = r.owner.Exec(context.Background(), stmt)
		}
	})
	// The tables and the function belong to a role with no privilege of its own.
	for _, stmt := range []string{
		`ALTER TABLE chat.chats OWNER TO ` + role,
		`ALTER TABLE chat.lines OWNER TO ` + role,
		`ALTER TABLE chat.deltas OWNER TO ` + role,
		`ALTER TABLE chat.runs OWNER TO ` + role,
		`ALTER FUNCTION chat.fail_reply(uuid, int, uuid, text) OWNER TO ` + role,
		`ALTER FUNCTION chat.strip_unread_citations(text) OWNER TO ` + role,
		`GRANT USAGE ON SCHEMA chat, identity, platform TO ` + role,
		`GRANT EXECUTE ON FUNCTION identity.may(text, text, uuid, text, uuid, uuid) TO ` + role,
		`GRANT SELECT ON platform.river_job TO ` + role,
	} {
		if _, err := r.owner.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// The request role has no access to the chat's rows itself.
	if stored, err := r.store.FailReply(ctx, queued.Args, "", "access"); err != nil || !stored {
		t.Fatalf("stored %v %v", stored, err)
	}
	if reply := failedReply(t, r, chatID); reply.Body != "partial" {
		t.Fatalf("reply = %+v", reply)
	}
	if left := r.deltas(chatID); len(left) != 0 {
		t.Fatalf("deltas = %+v", left)
	}
}

// ownSecrets hands the production gateway the key behind a credential ref.
type ownSecrets map[string]string

func (s ownSecrets) Get(ref string) (string, error) {
	if v, ok := s[ref]; ok {
		return v, nil
	}
	return "", errors.New("no secret")
}

func (s ownSecrets) Read(_ context.Context, req gatewayapp.KeyRequest) (gatewayapp.Key, error) {
	v, err := s.Get(req.Link.Account.CredentialRef)
	return gatewayapp.Key{Secret: v, ViaTeam: req.Link.ViaTeam}, err
}

func TestAFirstChatWithNoRouteRepliesFromTheOwnAccount(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	if _, err := r.owner.Exec(ctx, `INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at) VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = 'owner'), now()) ON CONFLICT (id) DO NOTHING`, ownerUser, "first-chat@example.com"); err != nil {
		t.Fatal(err)
	}
	var account string
	if err := r.owner.QueryRow(ctx, `
		INSERT INTO gateway.provider_accounts (owner_user_id, visibility, name, adapter, credential_ref, plan_kind, house, status)
		VALUES ($1::uuid, 'private', 'mine', 'fake', 'ref_own', 'local', false, 'Connected')
		RETURNING id::text`, ownerUser).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `INSERT INTO gateway.provider_models (account_id, model, position) VALUES ($1::uuid, 'fake-ok', 1)`, account); err != nil {
		t.Fatal(err)
	}
	var routes int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM gateway.routes`).Scan(&routes); err != nil || routes != 0 {
		t.Fatalf("routes=%d err=%v", routes, err)
	}

	mux := http.NewServeMux()
	gateway.Mount(mux, pgtest.Login(t, r.owner, "upmo_gateway"), ownSecrets{"ref_own": "k"}, nil)
	derived, err := svcsig.ParseAudienceKey(serviceKey('k'), svcsig.AudienceGateway)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := svcsig.Handler([][]byte{derived}, svcsig.AudienceGateway, 1<<20, mux)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(signed)
	t.Cleanup(srv.Close)
	if r.deps.Turns, err = chat.OpenTurns(srv.URL, serviceKey('k'), true, ""); err != nil {
		t.Fatal(err)
	}
	if r.worker, err = app.NewReplyWorker(r.deps); err != nil {
		t.Fatal(err)
	}

	chatID := r.open()
	r.say(chatID, "hi", "")
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	// The fake adapter streams each word with a space after it.
	var reply *lineRow
	for _, l := range r.lines(chatID) {
		if l.Role == "assistant" {
			reply = &l
		}
	}
	if reply == nil || strings.TrimSpace(reply.Body) != "fake-ok says: this reply is scripted so the browser checks can read it whole." || reply.Model == nil || *reply.Model != "fake-ok" {
		t.Fatalf("reply = %+v", reply)
	}
	var route, accountID, class string
	var position, rows int
	if err := r.owner.QueryRow(ctx, `
		SELECT count(*) OVER (), route, link_position, COALESCE(provider_account_id::text, ''), failure_class
		FROM gateway.ledger WHERE source = 'chat' AND source_id = $1::uuid`, chatID).Scan(&rows, &route, &position, &accountID, &class); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || route != "chat" || position != 1 || accountID != account || class != "" {
		t.Fatalf("ledger rows=%d route=%q position=%d account=%q class=%q", rows, route, position, accountID, class)
	}
}

// detailKeys are the token, cost and window fields of a line on the wire.
var detailKeys = []string{"tokens", "input_tokens", "output_tokens", "cache_read", "cache_write", "reasoning",
	"cost_micro_usd", "cost_usd", "price_source", "estimated", "context_window", "context_tokens"}

// detailOf writes the detailKeys of a line's JSON as key=raw, or key absent.
func detailOf(t *testing.T, raw []byte) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	parts := make([]string, 0, len(detailKeys))
	for _, key := range detailKeys {
		if v, ok := fields[key]; ok {
			parts = append(parts, key+"="+string(v))
		} else {
			parts = append(parts, key+" absent")
		}
	}
	return strings.Join(parts, " ")
}

// readLine is the raw JSON of one line GET /api/chats/{id} answers.
func readLine(t *testing.T, mux *http.ServeMux, chatID, lineID string) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/chats/"+chatID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET chat = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Lines []json.RawMessage `json:"lines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, raw := range body.Lines {
		var line struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatal(err)
		}
		if line.ID == lineID {
			return raw
		}
	}
	t.Fatalf("GET chat has no line %s: %s", lineID, rec.Body.String())
	return nil
}

// replyOnce says q in a new chat, answers it with u and returns the chat and
// the reply line.
func replyOnce(t *testing.T, r *rig, u usage) (string, string) {
	t.Helper()
	chatID := r.open()
	r.say(chatID, "q", "")
	job := r.lastJob()
	r.stub.reply(func(_ int, s *frames) {
		s.delta("answer")
		s.doneUsage(u)
	})
	if err := r.run(job, 1); err != nil {
		t.Fatal(err)
	}
	return chatID, job.Args.ReplyID
}

// UPM-316 1.a, 1.b, 2.a: a reply stores its full token breakdown, its cost
// state and its window on the line and on its turns; usage that never
// arrived stays null, and the cost is exact micro-USD in each of the four
// states.
func TestChatReplyTokenDetailAndCostStates(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	mux := r.httpMux(ownerAccess)

	// 1.a: the full breakdown. Reasoning is part of the output and not added again.
	chatID, replyID := replyOnce(t, r, usage{Model: "m1", In: 100, Out: 50, CacheRead: 25, CacheWrite: 10, Reason: 15, Arrived: true,
		Cost: i64(17), PriceSource: "provider", Window: 200000})
	want := `tokens=185 input_tokens=100 output_tokens=50 cache_read=25 cache_write=10 reasoning=15 cost_micro_usd=17 cost_usd=0.000017 price_source="provider" estimated=false context_window=200000 context_tokens=185`
	if got := detailOf(t, readLine(t, mux, chatID, replyID)); got != want {
		t.Errorf("1.a line =\n%s\nwant\n%s", got, want)
	}
	var in, out, cacheRead, cacheWrite, reasoning, window int
	var arrived, estimated bool
	var source *string
	var cost *int64
	if err := r.owner.QueryRow(ctx, `
		SELECT input_tokens, output_tokens, cache_read, cache_write, reasoning, usage_arrived, price_source, estimated, context_window, cost_micro_usd
		FROM chat.turns WHERE line_id = $1::uuid AND role = 'assistant'`, replyID).Scan(
		&in, &out, &cacheRead, &cacheWrite, &reasoning, &arrived, &source, &estimated, &window, &cost); err != nil {
		t.Errorf("1.a turn: %v", err)
	} else if in != 100 || out != 50 || cacheRead != 25 || cacheWrite != 10 || reasoning != 15 || !arrived ||
		source == nil || *source != "provider" || estimated || window != 200000 || cost == nil || *cost != 17 {
		t.Errorf("1.a turn = %d %d %d %d %d arrived %v source %v estimated %v window %d cost %v",
			in, out, cacheRead, cacheWrite, reasoning, arrived, source, estimated, window, cost)
	}

	// A branch copies the line's detail as it is.
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		ON CONFLICT (id) DO NOTHING`, ownerUser, "detail-owner@example.com"); err != nil {
		t.Fatal(err)
	}
	rec := postBranch(t, mux, chatID, replyID, false)
	if rec.Code != http.StatusCreated {
		t.Fatalf("branch = %d %s", rec.Code, rec.Body.String())
	}
	branched := decodeSummary(t, rec.Body.Bytes()).ID
	if lines := r.lines(branched); len(lines) != 2 {
		t.Errorf("branched lines = %+v", lines)
	} else if got := detailOf(t, readLine(t, mux, branched, lines[1].ID)); got != want {
		t.Errorf("branched line =\n%s\nwant\n%s", got, want)
	}

	// 1.b: usage that never arrived is null in the store and absent on the wire, never 0.
	chatID, replyID = replyOnce(t, r, usage{Model: "m1", Arrived: false, PriceSource: "unknown", Window: 128000})
	want = `tokens=0 input_tokens absent output_tokens absent cache_read absent cache_write absent reasoning absent cost_micro_usd=null cost_usd=null price_source=null estimated=false context_window=128000 context_tokens absent`
	if got := detailOf(t, readLine(t, mux, chatID, replyID)); got != want {
		t.Errorf("1.b line =\n%s\nwant\n%s", got, want)
	}
	var allNull bool
	if err := r.owner.QueryRow(ctx, `
		SELECT input_tokens IS NULL AND output_tokens IS NULL AND cache_read IS NULL AND cache_write IS NULL AND reasoning IS NULL
		FROM chat.lines WHERE id = $1::uuid`, replyID).Scan(&allNull); err != nil || !allNull {
		t.Errorf("1.b stored usage all null = %v, %v", allNull, err)
	}

	// 2.a: the four cost states.
	for _, tc := range []struct {
		name string
		u    usage
		want string
	}{
		{"exact", usage{Model: "m1", In: 3, Out: 4, Arrived: true, Cost: i64(17), PriceSource: "models_dev"},
			`cost_micro_usd=17 cost_usd=0.000017 price_source="models_dev" estimated=false`},
		{"estimated", usage{Model: "m1", In: 3, Out: 4, Arrived: true, Cost: i64(42), PriceSource: "estimate", Estimated: true},
			`cost_micro_usd=42 cost_usd=0.000042 price_source="estimate" estimated=true`},
		{"not billed", usage{Model: "m1", In: 3, Out: 4, Arrived: true, Cost: i64(0), PriceSource: "not_billed"},
			`cost_micro_usd=0 cost_usd=0 price_source="not_billed" estimated=false`},
		{"unknown", usage{Model: "m1", In: 3, Out: 4, Arrived: true, PriceSource: "unknown"},
			`cost_micro_usd=null cost_usd=null price_source=null estimated=false`},
	} {
		chatID, replyID := replyOnce(t, r, tc.u)
		want := `tokens=7 input_tokens=3 output_tokens=4 cache_read=0 cache_write=0 reasoning=0 ` + tc.want + ` context_window absent context_tokens=7`
		if got := detailOf(t, readLine(t, mux, chatID, replyID)); got != want {
			t.Errorf("2.a %s line =\n%s\nwant\n%s", tc.name, got, want)
		}
	}

	// The store refuses a line whose usage or cost facts disagree.
	for name, insert := range map[string]string{
		"partial usage":       `INSERT INTO chat.lines (chat_id, seq, body, role, model, tokens, input_tokens, output_tokens) VALUES ($1::uuid, 90, 'x', 'assistant', 'm', 2, 1, 1)`,
		"tokens off the sum":  `INSERT INTO chat.lines (chat_id, seq, body, role, model, tokens, input_tokens, output_tokens, cache_read, cache_write, reasoning) VALUES ($1::uuid, 91, 'x', 'assistant', 'm', 3, 1, 1, 0, 0, 1)`,
		"estimated no source": `INSERT INTO chat.lines (chat_id, seq, body, role, model, cost_micro_usd, price_source, estimated) VALUES ($1::uuid, 92, 'x', 'assistant', 'm', 5, 'models_dev', true)`,
		"not billed nonzero":  `INSERT INTO chat.lines (chat_id, seq, body, role, model, cost_micro_usd, price_source) VALUES ($1::uuid, 93, 'x', 'assistant', 'm', 5, 'not_billed')`,
		"source no cost":      `INSERT INTO chat.lines (chat_id, seq, body, role, model, price_source) VALUES ($1::uuid, 94, 'x', 'assistant', 'm', 'provider')`,
		"zero window":         `INSERT INTO chat.lines (chat_id, seq, body, role, model, context_window) VALUES ($1::uuid, 95, 'x', 'assistant', 'm', 0)`,
		"user with window":    `INSERT INTO chat.lines (chat_id, seq, body, role, context_window) VALUES ($1::uuid, 96, 'x', 'user', 1000)`,
		"negative context":    `INSERT INTO chat.lines (chat_id, seq, body, role, model, context_tokens) VALUES ($1::uuid, 97, 'x', 'assistant', 'm', -1)`,
		"user with context":   `INSERT INTO chat.lines (chat_id, seq, body, role, context_tokens) VALUES ($1::uuid, 98, 'x', 'user', 0)`,
		"negative run":        `UPDATE chat.runs SET context_tokens = -1 WHERE chat_id = $1::uuid`,
	} {
		_, err := r.owner.Exec(ctx, insert, chatID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Errorf("%s: insert err = %v, want check violation", name, err)
		}
	}
}

// chatStatements records every statement a pool sends.
type chatStatements struct {
	mu    sync.Mutex
	stmts []chatStatement
}

type chatStatement struct {
	sql  string
	args []any
}

func (l *chatStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	l.mu.Lock()
	l.stmts = append(l.stmts, chatStatement{sql: data.SQL, args: data.Args})
	l.mu.Unlock()
	return ctx
}

func (l *chatStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (l *chatStatements) take() []chatStatement {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.stmts
	l.stmts = nil
	return out
}

// planReads collects every relation an EXPLAIN (FORMAT JSON) plan reads.
func planReads(node any, out map[string]bool) {
	switch v := node.(type) {
	case map[string]any:
		if name, ok := v["Relation Name"].(string); ok {
			out[name] = true
		}
		for _, child := range v {
			planReads(child, out)
		}
	case []any:
		for _, child := range v {
			planReads(child, out)
		}
	}
}

// UPM-316 6.a (chat side): every statement GET /api/chats/{id} sends plans
// and runs without reading gateway.ledger, with ledger rows of the reader
// present.
func TestUsageLimitsAndChatReadNeverScanLedger(t *testing.T) {
	r := newRig(t, app.ReplyConfig{})
	ctx := context.Background()
	chatID, replyID := replyOnce(t, r, usage{Model: "m1", In: 100, Out: 50, CacheRead: 25, CacheWrite: 10, Reason: 15, Arrived: true,
		Cost: i64(17), PriceSource: "provider", Window: 200000})
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO gateway.ledger (route, link_position, model, plan_kind, failure_class, user_id, cost_micro_usd, source, source_id, price_source)
		SELECT 'r', 1, 'm', 'metered', '', $1::uuid, 25, 'chat', $2::uuid, 'models_dev' FROM generate_series(1, 50)`, ownerUser, chatID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(ctx, `ANALYZE gateway.ledger`); err != nil {
		t.Fatal(err)
	}

	log := &chatStatements{}
	cfg := r.pool.Config()
	cfg.ConnConfig.Tracer = log
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	mux := http.NewServeMux()
	chat.Handler{Book: chat.NewStore(traced, r.work), Access: func(*http.Request) (chat.Access, bool) { return ownerAccess, true }}.Mount(mux, nil)
	want := `tokens=185 input_tokens=100 output_tokens=50 cache_read=25 cache_write=10 reasoning=15 cost_micro_usd=17 cost_usd=0.000017 price_source="provider" estimated=false context_window=200000 context_tokens=185`
	if got := detailOf(t, readLine(t, mux, chatID, replyID)); got != want {
		t.Fatalf("line =\n%s\nwant\n%s", got, want)
	}
	stmts := log.take()

	// Pending backend stats can hold earlier transactions on the same
	// connection, so the check compares the counter within one transaction.
	ledgerReads := func(tx pgx.Tx) int64 {
		t.Helper()
		var n int64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(sum(seq_scan + COALESCE(idx_scan, 0)), 0)::bigint
			FROM pg_stat_xact_user_tables WHERE schemaname = 'gateway' AND relname = 'ledger'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sawLines := false
	for _, st := range stmts {
		if strings.Contains(st.sql, "set_config(") {
			if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
				t.Fatalf("run %q: %v", st.sql, err)
			}
		}
	}
	// The control: the reader can see the ledger rows, and reading them shows.
	before := ledgerReads(tx)
	var seen int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM gateway.ledger`).Scan(&seen); err != nil || seen != 50 {
		t.Fatalf("control ledger count = %d, %v, want 50", seen, err)
	}
	if ledgerReads(tx) == before {
		t.Fatal("control: pg_stat_xact_user_tables shows no ledger read after reading it")
	}
	before = ledgerReads(tx)
	for _, st := range stmts {
		if strings.Contains(st.sql, "set_config(") || !strings.Contains(strings.ToUpper(st.sql), "SELECT") {
			continue
		}
		if strings.Contains(st.sql, "FROM chat.lines AS line") {
			sawLines = true
		}
		var raw []byte
		if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+st.sql, st.args...).Scan(&raw); err != nil {
			t.Fatalf("explain %q: %v", st.sql, err)
		}
		var plan any
		if err := json.Unmarshal(raw, &plan); err != nil {
			t.Fatal(err)
		}
		rels := map[string]bool{}
		planReads(plan, rels)
		if rels["ledger"] {
			t.Fatalf("plan of %q reads gateway.ledger:\n%s", st.sql, raw)
		}
		rows, err := tx.Query(ctx, st.sql, st.args...)
		if err != nil {
			t.Fatalf("run %q: %v", st.sql, err)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("run %q: %v", st.sql, err)
		}
	}
	if n := ledgerReads(tx) - before; n != 0 {
		t.Fatalf("GET /api/chats/{id} statements read gateway.ledger %d times", n)
	}
	if !sawLines {
		t.Fatalf("GET /api/chats/{id} sent no chat.lines read; statements: %v", stmts)
	}
}
