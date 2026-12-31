//go:build integration

package chat_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
	"github.com/upmo-ai/upmo/internal/platform/metrics"
)

// streamRig is the stream route over the rig's store, a hub and a listener.
// Requests name the person in the X-User header.
type streamRig struct {
	*rig
	hub     *chat.StreamHub
	srv     *httptest.Server
	metrics *metrics.Registry
	mu      sync.Mutex
	// gone lists the people whose access is lost for good.
	gone map[string]bool
}

func newStreamRig(t *testing.T, cfg chat.StreamConfig, reply app.ReplyConfig) *streamRig {
	t.Helper()
	return newStreamRigRows(t, cfg, reply, nil)
}

// newStreamRigRows is newStreamRig with a hub that reads through wrap of the
// rig's store and hears of no notifications. A nil wrap is newStreamRig.
func newStreamRigRows(t *testing.T, cfg chat.StreamConfig, reply app.ReplyConfig, wrap func(app.StreamRows) app.StreamRows) *streamRig {
	t.Helper()
	return mountStream(t, newRig(t, reply), cfg, wrap)
}

// mountStream is the stream route, a hub and a listener over base.
func mountStream(t *testing.T, base *rig, cfg chat.StreamConfig, wrap func(app.StreamRows) app.StreamRows) *streamRig {
	t.Helper()
	r := &streamRig{rig: base, metrics: metrics.NewRegistry(), gone: map[string]bool{}}
	if wrap == nil {
		r.hub = chat.NewStreamHub(r.pool, r.owner.Config().ConnConfig, nil, cfg)
	} else {
		r.hub = app.NewStreamHub(wrap(r.store), nil, nil, cfg)
	}
	r.hub.Start(context.Background())

	mux := http.NewServeMux()
	chat.Handler{
		Book:    r.store,
		Stream:  r.hub,
		Metrics: r.metrics,
		Access: func(req *http.Request) (chat.Access, bool) {
			r.rig.mu.Lock()
			defer r.rig.mu.Unlock()
			access, ok := r.people[names[req.Header.Get("X-User")]]
			return access, ok
		},
		Renew: func(_ context.Context, req *http.Request) (chat.Access, bool, error) {
			user := req.Header.Get("X-User")
			r.mu.Lock()
			defer r.mu.Unlock()
			r.rig.mu.Lock()
			defer r.rig.mu.Unlock()
			return r.people[names[user]], !r.gone[user], nil
		},
	}.Mount(mux, nil)
	// The server's own write timeout is short, so a stream that outlives it
	// shows that every write extends its deadline.
	r.srv = httptest.NewUnstartedServer(httpserver.Protect(mux))
	r.srv.Config.WriteTimeout = time.Second
	r.srv.Start()
	t.Cleanup(func() {
		r.hub.Close()
		r.srv.Close()
	})
	return r
}

// names are the people a request can name in X-User.
var names = map[string]string{"owner": ownerUser, "other": otherUser}

// quiet is a config with nothing but notifications driving the hub.
func quiet() chat.StreamConfig {
	return chat.StreamConfig{Replay: time.Hour, Refresh: time.Hour, Heartbeat: time.Hour}
}

type frame struct {
	comment, event, id, data, retry string
}

func (f frame) String() string {
	return fmt.Sprintf("{comment:%q event:%q id:%q data:%s}", f.comment, f.event, f.id, f.data)
}

type sse struct {
	t      *testing.T
	resp   *http.Response
	frames chan frame
	cancel context.CancelFunc
}

// stream opens a stream as user and expects it to start. The ok comment and the
// retry that open every stream are read.
func (r *streamRig) stream(user, chatID string, header http.Header, query string) *sse {
	r.t.Helper()
	resp, cancel := r.get(user, "/api/chats/"+chatID+"/stream"+query, header)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		cancel()
		r.t.Fatalf("GET stream = %d %s", resp.StatusCode, body)
	}
	frames := make(chan frame, 4096)
	go readFrames(resp.Body, frames)
	s := &sse{t: r.t, resp: resp, frames: frames, cancel: cancel}
	r.t.Cleanup(func() { s.cancel(); _ = s.resp.Body.Close() })
	if f := s.expect(); f.comment != "ok" {
		r.t.Fatalf("first frame = %s", f)
	}
	if f := s.expect(); f.retry != "3000" {
		r.t.Fatalf("second frame = %s", f)
	}
	return s
}

func (r *streamRig) get(user, path string, header http.Header) (*http.Response, context.CancelFunc) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.srv.URL+path, nil)
	if err != nil {
		cancel()
		r.t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("X-User", user)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		r.t.Fatal(err)
	}
	return resp, cancel
}

func readFrames(body io.Reader, out chan<- frame) {
	defer close(out)
	rd := bufio.NewReader(body)
	var f frame
	has := false
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if has {
				out <- f
				f, has = frame{}, false
			}
		case strings.HasPrefix(line, ":"):
			f.comment, has = strings.TrimSpace(line[1:]), true
		default:
			name, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch name {
			case "event":
				f.event = value
			case "id":
				f.id = value
			case "data":
				f.data = value
			case "retry":
				f.retry = value
			}
			has = true
		}
	}
}

// expect returns the next frame that is not a heartbeat.
func (s *sse) expect() frame {
	s.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				s.t.Fatal("the stream ended")
			}
			if f.comment == "hb" {
				continue
			}
			return f
		case <-time.After(time.Until(deadline)):
			s.t.Fatalf("no frame in %s", wait)
		}
	}
}

// expectQuiet fails on any frame but a heartbeat within d.
func (s *sse) expectQuiet(d time.Duration) {
	s.t.Helper()
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				s.t.Fatal("the stream ended")
			}
			if f.comment != "hb" {
				s.t.Fatalf("unexpected frame %s", f)
			}
		case <-deadline:
			return
		}
	}
}

func (s *sse) expectDelta(lineID string, seq int, body string) frame {
	s.t.Helper()
	f := s.expect()
	want := fmt.Sprintf(`{"line_id":%q,"seq":%d,"body":%q}`, lineID, seq, body)
	if f.event != "delta" || f.data != want {
		s.t.Fatalf("frame = %s, want delta %s", f, want)
	}
	return f
}

func (s *sse) expectLine(lineID string) (frame, map[string]any) {
	s.t.Helper()
	f := s.expect()
	var line map[string]any
	if f.event != "line" || json.Unmarshal([]byte(f.data), &line) != nil || line["id"] != lineID {
		s.t.Fatalf("frame = %s, want line %s", f, lineID)
	}
	return f, line
}

// put writes one delta of a reply the way the job does, as the owner.
func (r *streamRig) put(chatID, replyID string, seq int, kind, body string) {
	r.t.Helper()
	r.putDelta(chatID, replyID, seq, kind, body)
}

const replyID = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"

func TestStreamSendsDeltasAsTheyAreWrittenThenTheLine(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{FlushBytes: 5})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	release, closeRelease := holdRound(t)
	releaseDone, closeDone := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.delta("Hello ")
		s.hold(release)
		s.delta("world")
		s.hold(releaseDone)
		s.done("m1", 1, 1, nil)
	})

	// With no cursor the client has the lines stored now, so the stream is
	// quiet until the reply starts.
	live := r.stream("owner", chatID, nil, "")
	live.expectQuiet(100 * time.Millisecond)
	done := r.runAsync(queued, 1)
	live.expectDelta(queued.Args.ReplyID, 0, "")
	live.expectDelta(queued.Args.ReplyID, 1, "Hello ")
	live.expectQuiet(100 * time.Millisecond)
	closeRelease()
	live.expectDelta(queued.Args.ReplyID, 2, "world")
	closeDone()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	_, line := live.expectLine(queued.Args.ReplyID)
	if line["body"] != "Hello world" {
		t.Fatalf("line = %v", line)
	}
}

func TestStreamLineEventFollowsTheLastDeltaItsClientHolds(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{FlushBytes: 5})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	release, closeRelease := holdRound(t)
	r.stub.reply(func(_ int, s *frames) {
		s.delta("Hello")
		s.hold(release)
		s.done("m1", 3, 4, i64(500000))
	})

	live := r.stream("owner", chatID, nil, "")
	done := r.runAsync(queued, 1)
	marker := live.expectDelta(queued.Args.ReplyID, 0, "")
	text := live.expectDelta(queued.Args.ReplyID, 1, "Hello")
	closeRelease()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	frame, line := live.expectLine(queued.Args.ReplyID)
	if frame.id <= text.id || text.id <= marker.id {
		t.Fatalf("ids %q %q %q do not rise", marker.id, text.id, frame.id)
	}
	if line["status"] != "done" || line["body"] != "Hello" || line["role"] != "assistant" ||
		line["reply_to"] != r.lines(chatID)[0].ID || line["tokens"] != float64(7) || line["cost_usd"] != 0.5 {
		t.Fatalf("line = %v", line)
	}

	// A client that came back holding the last delta receives the line and
	// nothing else: the deltas of a finished line are gone.
	again := r.stream("owner", chatID, http.Header{"Last-Event-Id": {text.id}}, "")
	again.expectLine(queued.Args.ReplyID)
	again.expectQuiet(150 * time.Millisecond)

	// With no cursor at all the client has the thread already: nothing.
	fresh := r.stream("owner", chatID, nil, "")
	fresh.expectQuiet(150 * time.Millisecond)
}

func TestStreamResumesMidLineByLastEventIDAndAfter(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{FlushBytes: 5})
	chatID := r.open()
	r.say(chatID, "hi", "")
	for i, body := range []string{"", "one ", "two ", "three"} {
		r.put(chatID, replyID, i, "text", body)
	}
	ids := make([]string, 0, 4)
	for _, d := range r.deltas(chatID) {
		ids = append(ids, d.ID)
	}

	s := r.stream("owner", chatID, http.Header{"Last-Event-Id": {ids[1]}}, "")
	two := s.expectDelta(replyID, 2, "two ")
	s.expectDelta(replyID, 3, "three")
	if two.id != ids[2] {
		t.Fatalf("event id = %q, want the row id %q", two.id, ids[2])
	}
	s.expectQuiet(100 * time.Millisecond)

	// The after query does the same, and the header wins over it.
	q := r.stream("owner", chatID, nil, "?after="+ids[2])
	q.expectDelta(replyID, 3, "three")
	both := r.stream("owner", chatID, http.Header{"Last-Event-Id": {ids[2]}}, "?after="+ids[0])
	both.expectDelta(replyID, 3, "three")

	// And a row written after the stream opened arrives live.
	r.put(chatID, replyID, 4, "text", "!")
	for _, sub := range []*sse{s, q, both} {
		sub.expectDelta(replyID, 4, "!")
	}
	r.seedList(chatID)
	body := "one two three! [" + marker317 + "]"
	r.finishLine(chatID, replyID, body, cited317)
	for _, sub := range []*sse{s, q, both} {
		line := r.checkLine(sub, "owner", chatID, replyID, []any{listRow(2, "Two tasks")})
		want := []any{map[string]any{"id": marker317, "source_id": source317, "revision": float64(2), "seq": float64(0), "title": "Price list"}}
		if line["body"] != body || !reflect.DeepEqual(line["citations"], want) {
			t.Fatalf("terminal line = %v", line)
		}
		sub.expectQuiet(100 * time.Millisecond)
	}

	status, _ := r.get("owner", "/api/chats/"+chatID+"/stream?after=nope", nil)
	defer func() { _ = status.Body.Close() }()
	if status.StatusCode != http.StatusBadRequest {
		t.Fatalf("a bad cursor = %d", status.StatusCode)
	}
}

func TestStreamReplaysAttemptNoticesToAClientThatReconnects(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{FlushBytes: 5})
	chatID := r.open()
	r.say(chatID, "hi", "")
	r.put(chatID, replyID, 0, "text", "")
	r.put(chatID, replyID, 1, "status", `{"failed_model":"m1","class":"rate_limit","next_model":"m2"}`)
	r.put(chatID, replyID, 2, "text", "going")

	// A new stream with no cursor replays the reply under way from its start,
	// notice included, with the reason as a phrase and never the class.
	s := r.stream("owner", chatID, nil, "")
	s.expectDelta(replyID, 0, "")
	f := s.expect()
	want := fmt.Sprintf(`{"line_id":%q,"failed_model":"m1","reason":"rate limited","next_model":"m2"}`, replyID)
	if f.event != "status" || f.id == "" || f.data != want {
		t.Fatalf("frame = %s, want status %s", f, want)
	}
	s.expectDelta(replyID, 2, "going")
}

func TestStreamRefusesAChatThePersonCannotSee(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{FlushBytes: 5})
	chatID := r.open()
	for _, user := range []string{"other", "nobody"} {
		resp, cancel := r.get(user, "/api/chats/"+chatID+"/stream", nil)
		_ = resp.Body.Close()
		cancel()
		want := http.StatusNotFound
		if user == "nobody" {
			want = http.StatusUnauthorized
		}
		if resp.StatusCode != want {
			t.Fatalf("%s: status %d, want %d", user, resp.StatusCode, want)
		}
	}
	resp, cancel := r.get("owner", "/api/chats/not-a-chat/stream", nil)
	defer cancel()
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a bad chat id = %d", resp.StatusCode)
	}
}

func TestStreamEndsWhenAccessIsLost(t *testing.T) {
	r := newStreamRig(t, chat.StreamConfig{Replay: time.Hour, Refresh: 50 * time.Millisecond, Heartbeat: time.Hour}, app.ReplyConfig{})
	chatID := r.open()
	s := r.stream("owner", chatID, nil, "")
	s.expectQuiet(150 * time.Millisecond)
	r.mu.Lock()
	r.gone["owner"] = true
	r.mu.Unlock()
	f := s.expect()
	if f.event != "end" || f.data != `{"reason":"access"}` {
		t.Fatalf("frame = %s", f)
	}
}

func TestStreamWithNoCursorSeesAReplyUnderWayFromItsStartEvenAfterANewerUserLine(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "first", "")
	r.put(chatID, replyID, 0, "text", "")
	r.put(chatID, replyID, 1, "status", `{"failed_model":"m1","class":"timeout","next_model":"m2"}`)
	r.put(chatID, replyID, 2, "text", "going")
	// A follow-up is sent after the reply began: its line sorts after the deltas.
	r.settle(chatID)
	r.say(chatID, "second", "")
	second := r.lines(chatID)[1]

	s := r.stream("owner", chatID, nil, "")
	s.expectDelta(replyID, 0, "")
	if f := s.expect(); f.event != "status" {
		t.Fatalf("frame = %s, want the notice", f)
	}
	s.expectDelta(replyID, 2, "going")
	s.expectLine(second.ID)
	s.expectQuiet(100 * time.Millisecond)
}

func TestStreamMetricsGauge(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	chatID := r.open()
	s := r.stream("owner", chatID, nil, "")

	scrape := func() string {
		rec := httptest.NewRecorder()
		r.metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}

	if body := scrape(); !strings.Contains(body, `upmo_sse_streams_active{kind="chat"} 1`) {
		t.Fatalf("expected active chat stream = 1:\n%s", body)
	}
	s.cancel()
	_ = s.resp.Body.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(scrape(), `upmo_sse_streams_active{kind="chat"} 0`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected active chat stream = 0 after close:\n%s", scrape())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pausedRows reads through the store, and holds the next Tail once armed until
// it is released or its context ends, noting whose access it read with.
type pausedRows struct {
	app.StreamRows
	mu      sync.Mutex
	armed   bool
	reader  string
	entered chan struct{}
	release chan struct{}
}

// arm holds the next Tail. entered closes when it starts; closing release lets
// it read.
func (p *pausedRows) arm() (entered, release chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed, p.reader = true, ""
	p.entered, p.release = make(chan struct{}), make(chan struct{})
	return p.entered, p.release
}

func (p *pausedRows) held() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reader
}

func (p *pausedRows) Tail(ctx context.Context, access app.Access, chatID, after string, limit int) (app.Tail, error) {
	p.mu.Lock()
	armed := p.armed
	p.armed = false
	entered, release := p.entered, p.release
	if armed {
		p.reader = access.UserID
	}
	p.mu.Unlock()
	if armed {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return app.Tail{}, ctx.Err()
		}
	}
	return p.StreamRows.Tail(ctx, access, chatID, after, limit)
}

const (
	ownerPinAccount = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb01"
	otherPinAccount = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb02"
	ownerAgentID    = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb03"
	otherAgentID    = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb04"
	failedReplyID   = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb11"
	stoppedReplyID  = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb12"
	doneReplyID     = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbb13"
	zeroCursor      = "?after=00000000-0000-0000-0000-000000000000"
)

func TestStreamMasksPicksPerViewerInBothReaderOrders(t *testing.T) {
	rows := &pausedRows{}
	r := newStreamRigRows(t, quiet(), app.ReplyConfig{}, func(store app.StreamRows) app.StreamRows {
		rows.StreamRows = store
		return rows
	})
	ctx := context.Background()
	chatID := r.open()
	other := otherAccess
	other.SharedView, other.SharedEdit = "{"+chatID+"}", "{"+chatID+"}"
	r.setAccess(otherUser, other)
	say := func(access app.Access, body string, picks app.Picks) {
		t.Helper()
		if err := app.Say(ctx, r.store, access, chatID, body, picks); err != nil {
			t.Fatal(err)
		}
		r.settle(chatID)
	}
	say(ownerAccess, "pinned", app.Picks{Route: "fast", PinAccount: ownerPinAccount, PinModel: "gpt-x", AgentID: ownerAgentID})
	say(other, "theirs", app.Picks{PinAccount: otherPinAccount, PinModel: "theirs-m", AgentID: otherAgentID})
	say(ownerAccess, "unpinned", app.Picks{AgentID: ownerAgentID})
	stored := r.lines(chatID)
	l1, l2, l3 := stored[0].ID, stored[1].ID, stored[2].ID
	// A failed, a stopped and a later done reply to line 1: the first two are
	// replaced, so GET hides them while the stream still replays them.
	for _, reply := range []struct{ id, status, body, attempts string }{
		{failedReplyID, "failed", "", "'[]'::jsonb"},
		{stoppedReplyID, "stopped", "", "NULL"},
		{doneReplyID, "done", "ok", "NULL"},
	} {
		if _, err := r.owner.Exec(ctx, `
			INSERT INTO chat.lines (id, chat_id, seq, role, body, model, status, reply_to, attempts)
			SELECT $1::uuid, $2::uuid, MAX(seq) + 1, 'assistant', $3, 'm1', $4, $5::uuid, `+reply.attempts+`
			FROM chat.lines WHERE chat_id = $2::uuid`, reply.id, chatID, reply.body, reply.status, l1); err != nil {
			t.Fatal(err)
		}
	}
	r.settle(chatID)

	// want is the exact route, pin and agent_id each viewer gets on each user line.
	type wire struct {
		route, pin, agent any
	}
	want := map[string]map[string]wire{
		"owner": {
			l1: {"fast", map[string]any{"account_id": ownerPinAccount, "model": "gpt-x"}, ownerAgentID},
			l2: {nil, map[string]any{"model": "theirs-m"}, nil},
			l3: {nil, nil, ownerAgentID},
		},
		"other": {
			l1: {"fast", map[string]any{"model": "gpt-x"}, nil},
			l2: {nil, map[string]any{"account_id": otherPinAccount, "model": "theirs-m"}, otherAgentID},
			l3: {nil, nil, nil},
		},
	}
	thread := func(user string) map[string]any {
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
		byID := map[string]any{}
		ids := make([]any, 0, len(body.Lines))
		for _, line := range body.Lines {
			byID[line["id"].(string)] = line
			ids = append(ids, line["id"])
		}
		if !reflect.DeepEqual(ids, []any{l1, l2, l3, doneReplyID}) {
			t.Fatalf("GET chat as %s lines = %v", user, ids)
		}
		return byID
	}
	check := func(user string, s *sse) {
		t.Helper()
		got := map[string]map[string]any{}
		for _, id := range []string{l1, l2, l3, failedReplyID, stoppedReplyID, doneReplyID} {
			_, line := s.expectLine(id)
			got[id] = line
		}
		for id, p := range want[user] {
			line := got[id]
			for key, value := range map[string]any{"route": p.route, "pin": p.pin, "agent_id": p.agent} {
				v, ok := line[key]
				if !ok || !reflect.DeepEqual(v, value) {
					t.Fatalf("%s: line %s %s = %v (present %v), want %v", user, id, key, v, ok, value)
				}
			}
		}
		for id, status := range map[string]string{failedReplyID: "failed", stoppedReplyID: "stopped", doneReplyID: "done"} {
			if got[id]["status"] != status {
				t.Fatalf("%s: reply %s status = %v, want %s", user, id, got[id]["status"], status)
			}
		}
		for id, line := range thread(user) {
			if !reflect.DeepEqual(got[id], line) {
				t.Fatalf("%s: stream line %s = %v, GET = %v", user, id, got[id], line)
			}
		}
		s.expectQuiet(100 * time.Millisecond)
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
		if got := rows.held(); got != names[reader] {
			t.Fatalf("Tail read as %q, want %s", got, reader)
		}
		// The second stream joins the chat while the one read is held, so the
		// read made with the first viewer's access fans out to both.
		second := r.stream(attacher, chatID, nil, zeroCursor)
		close(release)
		check(reader, first)
		check(attacher, second)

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

func TestStreamSendsAnEmptyHoldEventToEveryViewerOfAHeldReply(t *testing.T) {
	for _, order := range [][2]string{{"owner", "other"}, {"other", "owner"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			base, _ := newToolsRigWith(t, app.ReplyConfig{FlushBytes: 5})
			seedToolsIdentity(t, base)
			r := mountStream(t, base, quiet(), nil)
			ctx := context.Background()
			owner := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
			r.setAccess(ownerUser, owner)
			chatID := r.open()
			if _, err := r.owner.Exec(ctx, `INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by) VALUES ('chat', $1::uuid, $2::uuid, 'editor', $3::uuid)`, chatID, otherUser, ownerUser); err != nil {
				t.Fatal(err)
			}
			other := chat.Access{UserID: otherUser, Allow: "chat:view,chat:edit", SharedView: "{" + chatID + "}", SharedEdit: "{" + chatID + "}"}
			r.setAccess(otherUser, other)
			if err := app.Say(ctx, r.store, owner, chatID, "open a task", app.Picks{}); err != nil {
				t.Fatal(err)
			}
			r.stub.reply(func(_ int, s *frames) {
				s.delta("Checking first")
				s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"Prepare Q4 deck"}`})
			})
			streams := map[string]*sse{}
			for _, user := range order {
				streams[user] = r.stream(user, chatID, nil, "")
			}
			job := r.lastJob()
			if err := r.run(job, 1); err != nil {
				t.Fatal(err)
			}
			if row := r.runRow(job.Args.ReplyID); row.State != "waiting" {
				t.Fatalf("run = %+v", row)
			}
			reply := job.Args.ReplyID
			got := r.deltas(chatID)
			want := []deltaRow{
				{LineID: reply, Seq: 0, Kind: "text", Body: ""},
				{LineID: reply, Seq: 1, Kind: "text", Body: "Checking first"},
				{LineID: reply, Seq: 2, Kind: "hold", Body: ""},
			}
			if len(got) != len(want) {
				t.Fatalf("deltas = %+v", got)
			}
			for i := range want {
				want[i].ID = got[i].ID
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("deltas = %+v, want %+v", got, want)
			}
			holdRowID := got[2].ID
			for _, user := range order {
				s := streams[user]
				s.expectDelta(reply, 0, "")
				s.expectDelta(reply, 1, "Checking first")
				if f := s.expect(); f.event != "hold" || f.id != holdRowID || f.data != "{}" {
					t.Fatalf("%s: frame = %s, want hold %s {}", user, f, holdRowID)
				}
				s.expectQuiet(100 * time.Millisecond)
			}
			get := func(access chat.Access) string {
				t.Helper()
				rec := httptest.NewRecorder()
				r.httpMux(access).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/chats/"+chatID, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET chat = %d %s", rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}
			if body := get(owner); !strings.Contains(body, `"tool_name":"open_task"`) {
				t.Fatalf("author view = %s", body)
			}
			if body := get(other); !strings.Contains(body, `"hold":null`) {
				t.Fatalf("other view = %s", body)
			}
		})
	}
}

func TestAHoldRoundThatRollsBackLeavesNoHoldEvent(t *testing.T) {
	base, _ := newToolsRigWith(t, app.ReplyConfig{FlushBytes: 5})
	seedToolsIdentity(t, base)
	r := mountStream(t, base, quiet(), nil)
	ctx := context.Background()
	owner := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit", Teams: "{" + toolsTeamA + "}"}
	r.setAccess(ownerUser, owner)
	chatID := r.open()
	if err := app.Say(ctx, r.store, owner, chatID, "open a task", app.Picks{}); err != nil {
		t.Fatal(err)
	}
	// A pending hold for another line makes the round's hold insert hit
	// holds_one_pending, so the round's transaction rolls back.
	if _, err := r.owner.Exec(ctx, `
		INSERT INTO chat.holds (chat_id, line_id, user_id, reason, action, preview, state, hold_turn_seq, calls)
		VALUES ($1::uuid, uuidv7(), $2::uuid, 'ask', 'open_task', 'preview', 'pending', 1, ARRAY['{}'::jsonb])`,
		chatID, ownerUser); err != nil {
		t.Fatal(err)
	}
	r.stub.reply(func(_ int, s *frames) {
		s.delta("Checking first")
		s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "open_task", Args: `{"goal":"Prepare Q4 deck"}`})
	})
	s := r.stream("owner", chatID, nil, "")
	job := r.lastJob()
	_ = r.run(job, 1)
	if row := r.runRow(job.Args.ReplyID); row.State == "waiting" {
		t.Fatalf("run = %+v, want the round rolled back", row)
	}
	var pending int
	if err := r.owner.QueryRow(ctx, `SELECT count(*) FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending holds = %d, want only the seeded one", pending)
	}
	for _, d := range r.deltas(chatID) {
		if d.Kind == "hold" {
			t.Fatalf("deltas has a hold row %+v", d)
		}
	}
	deadline := time.After(time.Second)
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				t.Fatal("the stream ended")
			}
			if f.event == "hold" {
				t.Fatalf("stream got %s after a rolled-back hold round", f)
			}
		case <-deadline:
			return
		}
	}
}

// UPM-316 4.a: the live line event and a reload of the chat carry the same
// line, byte for byte, token detail, cost and window included.
func TestChatSSELineMatchesReloadTokenDetail(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	chatID := r.open()
	r.say(chatID, "hi", "")
	queued := r.lastJob()
	r.stub.reply(func(_ int, s *frames) {
		s.delta("Hello")
		s.doneUsage(usage{Model: "m1", In: 100, Out: 50, CacheRead: 25, CacheWrite: 10, Reason: 15, Arrived: true,
			Cost: i64(42), PriceSource: "estimate", Estimated: true, Window: 200000})
	})
	live := r.stream("owner", chatID, nil, "")
	if err := result(t, r.runAsync(queued, 1)); err != nil {
		t.Fatal(err)
	}
	var streamed string
	for streamed == "" {
		f := live.expect()
		var line struct {
			ID string `json:"id"`
		}
		if f.event == "line" && json.Unmarshal([]byte(f.data), &line) == nil && line.ID == queued.Args.ReplyID {
			streamed = f.data
		}
	}
	resp, cancel := r.get("owner", "/api/chats/"+chatID, nil)
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Lines []json.RawMessage `json:"lines"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil || len(body.Lines) != 2 {
		t.Fatalf("GET chat = %d, %d lines", resp.StatusCode, len(body.Lines))
	}
	reloaded := string(body.Lines[1])
	want := `tokens=185 input_tokens=100 output_tokens=50 cache_read=25 cache_write=10 reasoning=15 cost_micro_usd=42 cost_usd=0.000042 price_source="estimate" estimated=true context_window=200000 context_tokens=185`
	if got := detailOf(t, []byte(streamed)); got != want {
		t.Errorf("SSE line =\n%s\nwant\n%s", got, want)
	}
	if reloaded != streamed {
		t.Errorf("reload line =\n%s\nSSE line =\n%s", reloaded, streamed)
	}
}

const (
	source317 = "01990000-0000-7000-8000-0000000000ab"
	marker317 = source317 + ":2:0"
	cited317  = `[{"id":"` + marker317 + `","source_id":"` + source317 + `","revision":2,"seq":0,"title":"Price list"}]`
)

func (r *streamRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.owner.Exec(context.Background(), query, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *streamRig) seedList(chatID string) {
	r.exec(`INSERT INTO chat.turns (chat_id, line_id, seq, role, tool_calls, tool_name, tool_id, body) VALUES
		($1, $2, 1, 'assistant', '[{"id":"c1","name":"list_tasks","arguments":{"limit":2},"thought_signature":"SIGN317"}]', '', '', 'CALL317'),
		($1, $2, 2, 'tool', NULL, 'list_tasks', 'c1', 'Two tasks')`, chatID, replyID)
}

func (r *streamRig) finishLine(chatID, id, body, citations string) {
	r.exec(`WITH cleared AS (DELETE FROM chat.deltas WHERE chat_id = $1 AND line_id = $2)
		INSERT INTO chat.lines (chat_id, id, seq, role, model, body, citations)
		SELECT $1, $2, COALESCE(max(seq), 0) + 1, 'assistant', 'm1', $3, $4
		FROM chat.lines WHERE chat_id = $1`, chatID, id, body, citations)
}

func turnRow(seq int, role, name, output string) map[string]any {
	return map[string]any{
		"seq": float64(seq), "role": role, "tool_name": name, "action": name, "preview": "",
		"output": output, "output_hidden": false, "offloaded": false, "is_error": false, "reason": "", "tainted": false,
	}
}

func listRow(seq int, output string) map[string]any {
	row := turnRow(seq, "tool", "list_tasks", output)
	row["action"], row["preview"] = "read list_tasks (limit=2)", "read list_tasks(limit=2)"
	return row
}

func (r *streamRig) response(user, path string, status int) string {
	r.t.Helper()
	resp, cancel := r.get(user, path, nil)
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status {
		r.t.Fatalf("GET %s as %s = %d %s (%v)", path, user, resp.StatusCode, body, err)
	}
	return strings.TrimSpace(string(body))
}

func (r *streamRig) checkLine(s *sse, user, chatID, id string, turns []any, forbidden ...string) map[string]any {
	r.t.Helper()
	f, line := s.expectLine(id)
	raw := r.response(user, "/api/chats/"+chatID, 200)
	for _, token := range append(forbidden, `"tool_calls"`, `"arguments"`, `"thought_signature"`, `"tool_id"`, "SIGN317", "CALL317", "REF317", "awaiting approval") {
		if strings.Contains(raw, token) || strings.Contains(f.data, token) {
			r.t.Fatalf("%s: exposed %q", user, token)
		}
	}
	var detail struct{ Lines []map[string]any }
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		r.t.Fatal(err)
	}
	var stored map[string]any
	for _, l := range detail.Lines {
		if l["id"] == id {
			stored = l
		}
	}
	if f.id != r.text("SELECT feed_id::text FROM chat.lines WHERE id = $1", id) || !reflect.DeepEqual(stored, line) {
		r.t.Fatalf("%s: stream %s differs from GET %v or stored cursor", user, f, stored)
	}
	if !reflect.DeepEqual(line["turns"], turns) {
		r.t.Errorf("%s line %s turns = %.500v, want %.500v", user, id, line["turns"], turns)
	}
	return line
}

func TestChatLineTurnWire(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	id := r.open()
	r.say(id, "hi", "")
	r.settle(id)
	user := r.lines(id)[0].ID
	r.seedList(id)
	r.exec(`INSERT INTO chat.turns (chat_id, line_id, seq, role, body) VALUES
		($1, $2, 3, 'user', 'USER317'), ($1, NULL, 4, 'tool', 'ORPHAN317'),
		($3, $2, 1, 'tool', 'OTHER317'), ($1, $4, 5, 'tool', 'USER317')`, id, replyID, r.open(), user)
	r.finishLine(id, replyID, "a", "[]")
	r.finishLine(id, doneReplyID, "b", "[]")
	s := r.stream("owner", id, nil, zeroCursor)
	for _, line := range []map[string]any{
		r.checkLine(s, "owner", id, user, []any{}),
		r.checkLine(s, "owner", id, replyID, []any{listRow(2, "Two tasks")}, "USER317", "ORPHAN317", "OTHER317"),
		r.checkLine(s, "owner", id, doneReplyID, []any{}),
	} {
		if !reflect.DeepEqual(line["citations"], []any{}) {
			t.Fatalf("unexpected citations %v", line["citations"])
		}
	}
	rec := postBranch(t, r.httpMux(ownerAccess), id, replyID, false)
	if rec.Code != http.StatusCreated {
		t.Fatalf("branch = %d %s", rec.Code, rec.Body.String())
	}
	branch := decodeSummary(t, rec.Body.Bytes()).ID
	copyStream := r.stream("owner", branch, nil, zeroCursor)
	copyLines := r.lines(branch)
	if len(copyLines) != 2 || copyLines[1].Body != "a" {
		t.Fatalf("branched lines = %v", copyLines)
	}
	for _, l := range copyLines {
		r.checkLine(copyStream, "owner", branch, l.ID, []any{})
	}
}

func (r *streamRig) seedPrivate(id string) {
	seedToolsIdentity(r.t, r.rig)
	r.seedList(id)
	r.exec(`INSERT INTO chat.turns (chat_id, line_id, author_id, private_read, seq, role, tool_calls, tool_id, tool_name, body, offloaded, is_error, tainted) VALUES
		($1,$2,$3,true,3,'assistant','[{"id":"p","name":"search_memory","arguments":{"query":"ARG317"}},{"id":"q","name":"search_memory","arguments":{"query":"ARG317"}}]','','','',false,false,false),
		($1,$2,$3,true,4,'tool',NULL,'p','search_memory','BODY317',false,false,false),
		($1,$2,$3,true,5,'simulated',NULL,'p','search_memory','REF317',true,false,false),
		($1,$2,$3,true,6,'blocked',NULL,'q','search_memory','WHY317',false,true,true)`, id, replyID, ownerUser)
}

func privateTurns(hidden bool) []any {
	tool := turnRow(4, "tool", "search_memory", "")
	reused := turnRow(5, "simulated", "search_memory", "")
	block := turnRow(6, "blocked", "search_memory", "")
	reused["offloaded"], block["is_error"], block["tainted"] = true, true, true
	for _, row := range []map[string]any{tool, reused, block} {
		row["output_hidden"] = hidden
		if !hidden {
			row["action"], row["preview"] = `read search_memory (query="ARG317")`, `read search_memory(query="ARG317")`
		}
	}
	if !hidden {
		tool["output"], reused["output"], block["reason"] = "BODY317", "Output stored separately", "WHY317"
	}
	return []any{listRow(2, "Two tasks"), tool, reused, block}
}

func (r *streamRig) shareChat(id string) {
	r.exec(`INSERT INTO identity.shares (object_type, object_id, user_id, level, granted_by)
		VALUES ('chat', $1, $2, 'editor', $3)`, id, otherUser, ownerUser)
}

func (r *streamRig) checkPrivate(s *sse, user, id string, hidden bool, extra ...any) {
	r.t.Helper()
	forbidden := []string{"PAIR317", "OTHER317", "NULL317"}
	if hidden {
		forbidden = append(forbidden, "BODY317", "ARG317", "WHY317")
	}
	r.checkLine(s, user, id, replyID, append(privateTurns(hidden), extra...), forbidden...)
}

func TestChatPrivateTurnWire(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	id := r.open()
	r.seedPrivate(id)
	r.exec(`INSERT INTO chat.turns (chat_id,line_id,seq,role,tool_calls,tool_id,tool_name,body,private_read,author_id) VALUES
		($1,$2,7,'assistant','[{"id":"n","name":"list_tasks","arguments":{"limit":"PAIR317"}}]','','','',false,NULL),
		($1,$2,8,'tool',NULL,'n','list_tasks','NULL317',true,NULL),
		($1,$2,9,'tool',NULL,'n','list_tasks','OTHER317',true,$3),
		($1,$2,10,'assistant','[{"id":"c1","name":"list_tasks","arguments":{"limit":"PAIR317"}}]','','','',true,$3),
		($1,$2,11,'tool',NULL,'c1','list_tasks','ok',false,NULL),
		($1,$2,12,'tool',NULL,'','list_tasks','',false,NULL)`, id, replyID, otherUser)
	r.finishLine(id, replyID, "ok", "[]")
	for _, suffix := range []string{"", "/stream"} {
		if got := r.response("other", "/api/chats/"+id+suffix, 404); got != `{"error":"no such chat"}` {
			t.Fatalf("denied = %s", got)
		}
	}
	check := func(user string, hidden bool) {
		a, b := turnRow(8, "tool", "list_tasks", ""), turnRow(9, "tool", "list_tasks", "")
		a["output_hidden"], b["output_hidden"] = true, true
		s := r.stream(user, id, nil, zeroCursor)
		defer s.cancel()
		r.checkPrivate(s, user, id, hidden, a, b, turnRow(11, "tool", "list_tasks", "ok"), turnRow(12, "tool", "list_tasks", ""))
	}
	check("owner", false)
	r.shareChat(id)
	r.setAccess(otherUser, chat.Access{UserID: otherUser, Allow: "chat:view", SharedView: "{" + id + "}"})
	check("owner", true)
	check("other", true)
	r.exec("UPDATE chat.chats SET visibility = 'everyone' WHERE id = $1", id)
	r.exec("DELETE FROM identity.shares WHERE object_id = $1", id)
	r.setAccess(otherUser, otherAccess)
	check("owner", true)
	check("other", true)
}

func TestStreamPrivateTurnsPerViewerInBothReaderOrders(t *testing.T) {
	for _, first := range []string{"owner", "other"} {
		t.Run(first, func(t *testing.T) {
			rows := &pausedRows{}
			r := newStreamRigRows(t, quiet(), app.ReplyConfig{}, func(store app.StreamRows) app.StreamRows {
				rows.StreamRows = store
				return rows
			})
			id := r.open()
			r.seedPrivate(id)
			second := "other"
			if first == "other" {
				second = "owner"
			}
			for i, allow := range []string{"chat:view", "chat:view,chat:edit", "chat:create,chat:view,chat:edit,chat:share,chat:delete"} {
				other := chat.Access{UserID: otherUser, Allow: allow, SharedView: "{" + id + "}"}
				if i == 1 {
					r.shareChat(id)
				}
				if i > 0 {
					other.SharedEdit = other.SharedView
				}
				r.setAccess(otherUser, other)
				entered, release := rows.arm()
				a := r.stream(first, id, nil, zeroCursor)
				select {
				case <-entered:
				case <-time.After(wait):
					t.Fatal("no feed read")
				}
				if rows.held() != names[first] {
					t.Fatalf("reader = %s, want %s", rows.held(), first)
				}
				b := r.stream(second, id, nil, zeroCursor)
				if i == 0 {
					r.finishLine(id, replyID, "answer", "[]")
				}
				close(release)
				r.checkPrivate(a, first, id, first != "owner" || i > 0)
				r.checkPrivate(b, second, id, second != "owner" || i > 0)
				a.cancel()
				b.cancel()
				eventually(t, "both readers detached", func() bool { return r.hub.Open() == 0 })
			}
		})
	}
}

func TestChatTurnReadFailureClosesTheStream(t *testing.T) {
	for _, cause := range []string{"permission", "visibility"} {
		t.Run(cause, func(t *testing.T) {
			cfg := quiet()
			cfg.Refresh = 50 * time.Millisecond
			r := newStreamRig(t, cfg, app.ReplyConfig{})
			id := r.open()
			seedToolsIdentity(t, r.rig)
			user := "owner"
			if cause == "visibility" {
				user = "other"
				r.exec("UPDATE chat.chats SET visibility = 'everyone' WHERE id = $1", id)
			}
			r.say(id, "hi", "")
			s := r.stream(user, id, nil, zeroCursor)
			prev, _ := s.expectLine(r.lines(id)[0].ID)
			if cause == "permission" {
				r.exec("REVOKE SELECT ON chat.turns FROM upmo_app")
				r.response(user, "/api/chats/"+id, 200)
			} else {
				r.shareChat(id)
				r.setAccess(otherUser, chat.Access{UserID: otherUser, Allow: "chat:view", SharedView: "{" + id + "}"})
				r.exec("UPDATE chat.chats SET visibility = 'private' WHERE id = $1", id)
			}
			r.seedList(id)
			r.finishLine(id, replyID, "answer", "[]")
			select {
			case f, ok := <-s.frames:
				if ok {
					t.Errorf("want closed stream, got %s", f)
				}
			case <-time.After(wait):
				t.Fatal("stream remained open")
			}
			if cause == "permission" {
				if got := r.response(user, "/api/chats/"+id, 403); got != `{"error":"unauthorized"}` {
					t.Fatalf("denied = %s", got)
				}
				r.exec("GRANT SELECT ON chat.turns TO upmo_app")
			}
			again := r.stream(user, id, nil, "?after="+prev.id)
			r.checkLine(again, user, id, replyID, []any{listRow(2, "Two tasks")})
			again.expectQuiet(100 * time.Millisecond)
		})
	}
}

func TestChatTurnPresentation(t *testing.T) {
	r := newStreamRig(t, quiet(), app.ReplyConfig{})
	id := r.open()
	r.exec(`INSERT INTO chat.turns (chat_id,line_id,seq,role,tool_calls) VALUES
		($1,$2,1,'assistant','[{"id":"a","name":"list_tasks","arguments":{"limit":2}},{"id":"b","name":"open_task","arguments":{"goal":"Plan"}}]'),
		($1,$2,4,'assistant','[{"id":"a","name":"list_tasks","arguments":{"limit":5}}]'),
		($1,$2,7,'assistant','[
			{"id":"c","name":"list_agents","arguments":{}},
			{"id":"u","name":"unknown317","arguments":{"x":"BAD317"}},
			{"id":"","name":"list_tasks","arguments":{"limit":"BAD317"}},
			{"id":"x","name":"open_task","arguments":{"goal":"BAD317"}},
			{"id":"d","name":"list_tasks","arguments":{"limit":"BAD317"}},
			{"id":"d","name":"list_tasks","arguments":{}},
			{"id":"n","name":"list_tasks","arguments":["BAD317"]}]')`, id, replyID)
	r.exec(`INSERT INTO chat.turns (chat_id,line_id,seq,role,tool_id,tool_name,body,is_error,tainted,offloaded) VALUES
		($1,$2,2,'simulated','b','open_task','planned',false,false,false),
		($1,$2,3,'tool','a','list_tasks','Two tasks',false,false,false),
		($1,$2,5,'tool','a','list_tasks','blocked: policy',true,false,false),
		($1,$2,6,'blocked','a','list_tasks','policy',true,true,false),
		($1,$2,8,'tool','c','list_agents','',false,false,false),
		($1,$2,9,'tool','u','unknown317',repeat('猫',4000),false,false,false),
		($1,$2,10,'simulated','','list_tasks',repeat('猫',4000),false,false,false),
		($1,$2,11,'tool','x','list_tasks',repeat('猫',4000)||'x',true,false,false),
		($1,$2,12,'simulated','d','list_tasks',repeat('猫',4000)||'x',false,false,false),
		($1,$2,13,'tool','n','list_tasks','REF317',false,false,true),
		($1,$2,14,'tool','',repeat('n',121),'',false,false,false),
		($1,$2,15,'tool','','','',false,false,false)`, id, replyID)
	r.finishLine(id, replyID, "answer", "[]")
	plan := turnRow(2, "simulated", "open_task", "planned")
	plan["action"], plan["preview"] = `change open_task (goal="Plan")`, `change open_task(goal="Plan")`
	failed := turnRow(5, "tool", "list_tasks", "blocked: policy")
	block := turnRow(6, "blocked", "list_tasks", "")
	for _, row := range []map[string]any{failed, block} {
		row["action"], row["preview"], row["is_error"] = "read list_tasks (limit=5)", "read list_tasks(limit=5)", true
	}
	block["reason"], block["tainted"] = "policy", true
	agents := turnRow(8, "tool", "list_agents", "")
	agents["action"], agents["preview"] = "read list_agents", "read list_agents()"
	cats := strings.Repeat("猫", 4000)
	long := turnRow(11, "tool", "list_tasks", cats+"…")
	long["is_error"] = true
	offload := turnRow(13, "tool", "list_tasks", "Output stored separately")
	offload["offloaded"] = true
	r.checkLine(r.stream("owner", id, nil, zeroCursor), "owner", id, replyID, []any{
		plan, listRow(3, "Two tasks"), failed, block, agents, turnRow(9, "tool", "unknown317", cats),
		turnRow(10, "simulated", "list_tasks", cats), long, turnRow(12, "simulated", "list_tasks", cats+"…"),
		offload, turnRow(14, "tool", strings.Repeat("n", 120)+"…", ""), turnRow(15, "tool", "tool", ""),
	}, "BAD317")
}
