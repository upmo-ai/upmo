//go:build integration

package brain

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/config"
	"github.com/upmo-ai/upmo/internal/platform/jobs"
	"github.com/upmo-ai/upmo/internal/platform/migrate"
	"github.com/upmo-ai/upmo/internal/platform/notices"
	"github.com/upmo-ai/upmo/internal/platform/stream"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
	"github.com/upmo-ai/upmo/internal/testutil/pgtest"
)

const (
	accountWait  = 5 * time.Second
	accountQuiet = 300 * time.Millisecond
	taskAllow    = "task:create,task:view,task:edit"
)

// accountRig is the real brain handler over identity, tasks and notices,
// with an account stream hub on a real listener. Ann is an owner, Ben a
// member and Noa holds a role with no permission at all.
type accountRig struct {
	t        *testing.T
	ctx      context.Context
	owner    *pgxpool.Pool
	app      *pgxpool.Pool
	runner   *pgxpool.Pool
	store    tasks.Store
	notices  notices.Store
	srv      *httptest.Server
	ids      map[string]string
	tokens   map[string]string
	sessions map[string]string
	end      func(sessionID string) error
}

// quietAccount drives the hub by notifications alone.
func quietAccount() stream.Config {
	return stream.Config{Replay: time.Hour, Refresh: time.Hour, Heartbeat: time.Hour}
}

func newAccountRig(t *testing.T, cfg stream.Config) *accountRig {
	t.Helper()
	ctx := context.Background()
	owner := pgtest.New(t)
	if err := audit.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, identity.Schema, identity.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Up(ctx, owner, tasks.Schema, tasks.Migrations()); err != nil {
		t.Fatal(err)
	}
	if err := notices.Up(ctx, owner); err != nil {
		t.Fatal(err)
	}
	return accountRigOn(t, cfg, owner)
}

// accountRigOn builds the rig on a migrated database; opts go to its jobs client.
func accountRigOn(t *testing.T, cfg stream.Config, owner *pgxpool.Pool, opts ...jobs.Option) *accountRig {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.App(t, owner)
	runner := pgtest.Runner(t, owner)
	r := &accountRig{
		t: t, ctx: ctx, owner: owner, app: pool, runner: runner,
		store:    tasks.NewStore(pool, runner, nil),
		notices:  notices.Store{Pool: pool},
		ids:      map[string]string{},
		tokens:   map[string]string{},
		sessions: map[string]string{},
	}
	conf := config.Config{SessionIdle: identity.IdleTimeout, SessionMaxAge: identity.MaxAge, PublicURL: "http://localhost:5173", WebAuthnRPID: "localhost"}
	sessions := identity.Sessions(pool, conf.SessionIdle, conf.SessionMaxAge)
	r.end = func(id string) error { return sessions.End(ctx, id) }
	var noRole string
	if err := owner.QueryRow(ctx, `INSERT INTO identity.roles (name, permissions) VALUES ('No permissions', ARRAY[]::text[]) RETURNING id::text`).Scan(&noRole); err != nil {
		t.Fatal(err)
	}
	// The owner joins first: the install refuses people before one.
	for _, person := range [][2]string{{"ann", "owner"}, {"ben", "member"}, {"noa", ""}} {
		name, role := person[0], person[1]
		var id string
		if err := owner.QueryRow(ctx, `
			INSERT INTO identity.users (email, email_hash, email_hash_key_id, name, role_id, joined_at)
			SELECT $1::text || '@example.com', sha256(convert_to($1::text || '@example.com', 'UTF8')), 'k1', $1::text,
			       COALESCE((SELECT id FROM identity.roles WHERE key = $2::text), $3::uuid), now()
			RETURNING id::text`, name, role, noRole).Scan(&id); err != nil {
			t.Fatal(err)
		}
		uid, err := identity.ParseUserID(id)
		if err != nil {
			t.Fatal(err)
		}
		token, session, err := identity.Sessions(owner, conf.SessionIdle, conf.SessionMaxAge).Start(ctx, uid, "passkey", "")
		if err != nil {
			t.Fatal(err)
		}
		r.ids[name], r.tokens[name], r.sessions[name] = id, token, session.ID
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	boxes, err := taskSandboxes(conf, pool, log)
	if err != nil {
		t.Fatal(err)
	}
	work, err := jobs.Open(pool, opts...)
	if err != nil {
		t.Fatal(err)
	}
	withWorkerAt(t, owner, &conf)
	listener := stream.Listener{
		Config: owner.Config().ConnConfig, Log: log, Channel: "account_stream", Subject: "person",
		ApplicationName: "upmo-account-stream", MinBackoff: 50 * time.Millisecond,
	}
	hub := newAccountHub(pool, runner, identity.Members(pool, nil, conf.PublicURL, nil, log), r.notices, listener, log, cfg)
	hub.Start(ctx)
	handler, err := routesWith(nil, hub, pool, conf, log, boxes, work, r.notices, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = httptest.NewServer(handler)
	t.Cleanup(func() {
		hub.Close()
		r.srv.Close()
	})
	deadline := time.Now().Add(accountWait)
	for {
		var n int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE application_name = 'upmo-account-stream' AND datname = current_database()
			  AND query = 'LISTEN account_stream' AND state = 'idle'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatal("the account listener never listened")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// get asks for the stream as name; "" sends no cookie. header is added.
func (r *accountRig) get(name string, header map[string]string) (*http.Response, context.CancelFunc) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(r.ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.srv.URL+"/api/stream", nil)
	if err != nil {
		cancel()
		r.t.Fatal(err)
	}
	if name != "" {
		req.AddCookie(&http.Cookie{Name: "__Host-upmo_session", Value: r.tokens[name]})
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() {
		cancel()
		_ = resp.Body.Close()
	})
	return resp, cancel
}

// open opens a stream as name and expects it to start.
func (r *accountRig) open(name string) *accountSSE {
	r.t.Helper()
	resp, _ := r.get(name, nil)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		r.t.Fatalf("GET /api/stream as %s = %d %s", name, resp.StatusCode, body)
	}
	frames := make(chan string, 256)
	go func() {
		defer close(frames)
		reader := bufio.NewReader(resp.Body)
		var b strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			b.WriteString(line)
			if line == "\n" {
				frames <- b.String()
				b.Reset()
			}
		}
	}()
	return &accountSSE{t: r.t, frames: frames}
}

// accountSSE is one open stream. frames holds whole raw frames.
type accountSSE struct {
	t      *testing.T
	frames chan string
}

// frame is the next frame that is no comment and no retry line. ok is false
// when none came within d; ended reports the stream closed.
func (s *accountSSE) frame(d time.Duration) (raw string, ok, ended bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case f, open := <-s.frames:
			if !open {
				return "", false, true
			}
			if strings.HasPrefix(f, ":") || strings.HasPrefix(f, "retry:") {
				continue
			}
			return f, true, false
		case <-timer.C:
			return "", false, false
		}
	}
}

// changed waits for the next changed event and returns its list.
func (s *accountSSE) changed() string {
	s.t.Helper()
	raw, ok, ended := s.frame(accountWait)
	if !ok {
		s.t.Fatalf("no changed event (stream ended: %v)", ended)
	}
	body, found := strings.CutPrefix(raw, "event: changed\ndata: ")
	var event map[string]string
	if !found || json.Unmarshal([]byte(body), &event) != nil || len(event) != 1 {
		s.t.Fatalf("frame = %q, want one changed event that names a list", raw)
	}
	return event["list"]
}

// want waits for exactly these lists, in this order.
func (s *accountSSE) want(lists ...string) {
	s.t.Helper()
	got := make([]string, 0, len(lists))
	for range lists {
		got = append(got, s.changed())
	}
	if !reflect.DeepEqual(got, lists) {
		s.t.Fatalf("lists = %v, want %v", got, lists)
	}
}

// none expects no event and no end within d.
func (s *accountSSE) none(d time.Duration) {
	s.t.Helper()
	if raw, ok, ended := s.frame(d); ok || ended {
		s.t.Fatalf("got frame %q (ended %v), want none within %s", raw, ended, d)
	}
}

func (r *accountRig) access(name string) tasks.Access {
	return tasks.Access{UserID: r.ids[name], Allow: taskAllow}
}

// openTask opens a private task of name's through the store, as upmo_app.
func (r *accountRig) openTask(name, goal string) string {
	r.t.Helper()
	task, err := tasks.ApplyTransition(r.ctx, r.store, r.access(name), "", tasks.Input{Kind: domain.Open, Goal: goal})
	if err != nil {
		r.t.Fatal(err)
	}
	return task.ID
}

// exec runs sql on pool in one transaction with name's settings.
func (r *accountRig) exec(pool *pgxpool.Pool, name, sql string, args ...any) {
	r.t.Helper()
	err := pgx.BeginFunc(r.ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.ctx, `SELECT set_config('upmo.user_id', $1, true), set_config('upmo.allow', $2, true)`, r.ids[name], taskAllow); err != nil {
			return err
		}
		_, err := tx.Exec(r.ctx, sql, args...)
		return err
	})
	if err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
}

func (r *accountRig) notice(name, title string) uuid.UUID {
	r.t.Helper()
	id, err := r.notices.Insert(r.ctx, uuid.MustParse(r.ids[name]), notices.KindQuestion, title, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

// 1.a Ann and Ben each have a stream; a private task of Ann's changes: Ann
// gets changed tasks, Ben gets none within one replay.
func TestAccountStreamOwnPersonOnly(t *testing.T) {
	replay := 300 * time.Millisecond
	r := newAccountRig(t, stream.Config{Replay: replay, Refresh: time.Hour, Heartbeat: time.Hour})
	ann, ben := r.open("ann"), r.open("ben")
	ann.want("tasks", "approvals", "notifications")
	ben.want("tasks", "approvals", "notifications")

	r.openTask("ann", "Ann's own work")
	ann.want("tasks")
	ben.none(replay + accountQuiet)
}

// 1.b no session: 401. A bearer token without a session: 401.
func TestAccountStreamNeedsSession(t *testing.T) {
	r := newAccountRig(t, quietAccount())
	if resp, _ := r.get("", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no session = %d, want 401", resp.StatusCode)
	}
	session, err := identity.Sessions(r.app, identity.IdleTimeout, identity.MaxAge).Lookup(r.ctx, r.tokens["ann"])
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := identity.APITokens(r.app, slog.New(slog.NewTextHandler(io.Discard, nil))).Create(r.ctx, session, "stream", []string{"task:view"}, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if resp, _ := r.get("", map[string]string{"Authorization": "Bearer " + secret}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bearer token = %d, want 401", resp.StatusCode)
	}
}

// 2.a the exact changed frame; 7.a with a 50 ms heartbeat the exact beat
// frame arrives, an event and not a comment.
func TestAccountStreamFrames(t *testing.T) {
	r := newAccountRig(t, stream.Config{Replay: time.Hour, Refresh: time.Hour, Heartbeat: 50 * time.Millisecond})
	s := r.open("ann")
	const changed = "event: changed\ndata: {\"list\":\"tasks\"}\n\n"
	const beat = "event: beat\ndata: {}\n\n"
	var sawChanged, sawBeat bool
	deadline := time.Now().Add(accountWait)
	for !sawChanged || !sawBeat {
		raw, ok, ended := s.frame(time.Until(deadline))
		if !ok {
			t.Fatalf("changed %v, beat %v before the stream stopped (ended %v)", sawChanged, sawBeat, ended)
		}
		switch {
		case raw == changed:
			sawChanged = true
		case raw == beat:
			sawBeat = true
		case strings.HasPrefix(raw, "event: changed\n"):
		default:
			t.Fatalf("frame = %q, want %q or %q", raw, changed, beat)
		}
	}
}

// 3.a on open: exactly tasks, approvals, notifications, one each. 3.b a
// second tab opens after changes: it gets the three names; the first tab
// gets nothing new.
func TestAccountStreamOpens(t *testing.T) {
	r := newAccountRig(t, quietAccount())
	first := r.open("ann")
	first.want("tasks", "approvals", "notifications")
	first.none(accountQuiet)

	r.openTask("ann", "Before the second tab")
	first.want("tasks")
	r.notice("ann", "A question")
	first.want("notifications")

	// The second tab's names come in the order the lists last changed.
	second := r.open("ann")
	second.want("approvals", "tasks", "notifications")
	second.none(accountQuiet)
	first.none(accountQuiet)
}

// 3.c a real lease write on one of two tasks, which flips the list order
// too: no event over two replays. A spend after it still wakes.
func TestAccountStreamIgnoresLease(t *testing.T) {
	replay := 200 * time.Millisecond
	r := newAccountRig(t, stream.Config{Replay: replay, Refresh: time.Hour, Heartbeat: time.Hour})
	older := r.openTask("ann", "Older")
	r.openTask("ann", "Newer")
	if _, err := r.owner.Exec(r.ctx, `UPDATE tasks.tasks SET updated_at = now() - interval '1 hour' WHERE id = $1::uuid`, older); err != nil {
		t.Fatal(err)
	}
	r.exec(r.runner, "ann", `UPDATE tasks.tasks SET claim_token = uuidv7() WHERE id = $1::uuid`, older)
	s := r.open("ann")
	s.want("tasks", "approvals", "notifications")

	first := r.listOrder()
	r.exec(r.runner, "ann", `UPDATE tasks.tasks SET lease_until = now() + interval '5 minutes', updated_at = now() + interval '1 minute' WHERE id = $1::uuid`, older)
	if got := r.listOrder(); got[0] != older || got[0] == first[0] {
		t.Fatalf("order after the lease write = %v, before %v: the lease write must flip it", got, first)
	}
	s.none(2*replay + accountQuiet)

	r.exec(r.runner, "ann", `UPDATE tasks.tasks SET spent = spent + 1 WHERE id = $1::uuid`, older)
	s.want("tasks")
}

// within expects exactly these changed events, in this order, each within d.
func (s *accountSSE) within(d time.Duration, lists ...string) {
	s.t.Helper()
	for _, list := range lists {
		want := "event: changed\ndata: {\"list\":\"" + list + "\"}\n\n"
		if raw, ok, ended := s.frame(d); !ok || raw != want {
			s.t.Fatalf("frame = %q (ended %v), want %q within %s", raw, ended, want, d)
		}
	}
}

// 3.d a task is shared with Ben, by name and through a team: Ben gets changed
// tasks on the replay timer; unshared: again. Refresh is 1 h, so each read must
// take the share in, not the access Ben opened with. The wait is long only so
// that a busy machine does not fail the test.
func TestAccountStreamShare(t *testing.T) {
	replay := 300 * time.Millisecond
	r := newAccountRig(t, stream.Config{Replay: replay, Refresh: time.Hour, Heartbeat: time.Hour})
	var team string
	if err := r.owner.QueryRow(r.ctx, `INSERT INTO identity.teams (name) VALUES ('Share team') RETURNING id::text`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, team, r.ids["ben"]); err != nil {
		t.Fatal(err)
	}
	task := r.openTask("ann", "Shared work")
	ben := r.open("ben")
	ben.want("tasks", "approvals", "notifications")

	for _, grantee := range []struct{ name, column, id string }{
		{"named person", "user_id", r.ids["ben"]},
		{"team", "team_id", team},
	} {
		t.Run(grantee.name, func(t *testing.T) {
			ben.t = t
			if _, err := r.owner.Exec(r.ctx, `INSERT INTO identity.shares (object_type, object_id, `+grantee.column+`, level, granted_by)
				VALUES ('task', $1::uuid, $2::uuid, 'viewer', $3::uuid)`, task, grantee.id, r.ids["ann"]); err != nil {
				t.Fatal(err)
			}
			ben.within(accountWait, "tasks")
			ben.none(accountQuiet)
			if _, err := r.owner.Exec(r.ctx, `DELETE FROM identity.shares WHERE object_type = 'task' AND object_id = $1::uuid`, task); err != nil {
				t.Fatal(err)
			}
			ben.within(accountWait, "tasks")
			ben.none(accountQuiet)
		})
	}
}

// Ben loses his task permission while his stream is open: he gets tasks
// within one replay and the stream stays open. His empty approvals list turns
// refused too, which is one more name.
func TestAccountStreamLosesTaskPermission(t *testing.T) {
	replay := 300 * time.Millisecond
	r := newAccountRig(t, stream.Config{Replay: replay, Refresh: time.Hour, Heartbeat: time.Hour})
	r.openTask("ben", "Ben's work")
	ben := r.open("ben")
	ben.want("tasks", "approvals", "notifications")
	if _, err := r.owner.Exec(r.ctx, `UPDATE identity.users SET role_id = (SELECT id FROM identity.roles WHERE name = 'No permissions') WHERE id = $1::uuid`, r.ids["ben"]); err != nil {
		t.Fatal(err)
	}
	ben.within(accountWait, "tasks", "approvals")
	ben.none(2 * replay)
	r.notice("ben", "Still here")
	ben.within(accountWait, "notifications")
}

// listOrder is Ann's task ids in the order the tasks route lists them.
func (r *accountRig) listOrder() []string {
	r.t.Helper()
	list, err := tasks.ListTasks(r.ctx, r.store, r.access("ann"))
	if err != nil {
		r.t.Fatal(err)
	}
	ids := make([]string, len(list))
	for i, task := range list {
		ids[i] = task.ID
	}
	return ids
}

// 4.a with Replay 1 h, each write alone gives its one name, as each role that
// writes the table. 4.b a rolled back task insert gives none.
func TestAccountStreamWakes(t *testing.T) {
	r := newAccountRig(t, quietAccount())
	s := r.open("ann")
	s.want("tasks", "approvals", "notifications")
	var task, approval string
	var notice uuid.UUID
	steps := []struct {
		name  string
		lists []string
		do    func()
	}{
		{"new task as app", []string{"tasks"}, func() { task = r.openTask("ann", "Wake me") }},
		{"status change as app", []string{"tasks"}, func() {
			if _, err := tasks.ApplyTransition(r.ctx, r.store, r.access("ann"), task, tasks.Input{Kind: domain.Plan}); err != nil {
				t.Fatal(err)
			}
		}},
		{"budget change", []string{"tasks"}, func() {
			if _, err := r.owner.Exec(r.ctx, `UPDATE tasks.tasks SET budget = budget + 1000000 WHERE id = $1::uuid`, task); err != nil {
				t.Fatal(err)
			}
		}},
		// The pause writes Ann's paused notice too.
		{"pause as runner", []string{"tasks", "notifications"}, func() {
			r.exec(r.runner, "ann", `UPDATE tasks.tasks SET paused = true WHERE id = $1::uuid`, task)
		}},
		{"approval opened as runner", []string{"approvals"}, func() {
			approval = uuid.Must(uuid.NewV7()).String()
			r.exec(r.runner, "ann", `INSERT INTO tasks.approvals (id, task_id, user_id, tool, reason, action) VALUES ($1::uuid, $2::uuid, $3::uuid, 'shell', 'ask', 'run ls')`,
				approval, task, r.ids["ann"])
		}},
		{"approval decided as app", []string{"approvals"}, func() {
			r.exec(r.app, "ann", `UPDATE tasks.approvals SET state = 'approved', decided_at = now() WHERE id = $1::uuid`, approval)
		}},
		{"notice written as app", []string{"notifications"}, func() { notice = r.notice("ann", "Look here") }},
		{"notice written as gateway", []string{"notifications"}, func() {
			if _, err := pgtest.As(t, r.owner, "upmo_gateway").Exec(r.ctx, `SELECT notices.insert_for_manager($1::uuid, 'limit_near', 'Spend is near the limit')`, r.ids["ann"]); err != nil {
				t.Fatal(err)
			}
		}},
		{"notice dismissed as app", []string{"notifications"}, func() {
			if ok, err := r.notices.Dismiss(r.ctx, uuid.MustParse(r.ids["ann"]), notice); err != nil || !ok {
				t.Fatalf("dismiss = %v, %v", ok, err)
			}
		}},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			s.t = t
			step.do()
			s.want(step.lists...)
			s.none(accountQuiet)
		})
	}

	t.Run("rolled back task insert", func(t *testing.T) {
		s.t = t
		tx, err := r.owner.Begin(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(r.ctx, `INSERT INTO tasks.tasks (owner_user_id, goal, status, allow) VALUES ($1::uuid, 'Never', 'Preparing', $2)`, r.ids["ann"], taskAllow); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(r.ctx); err != nil {
			t.Fatal(err)
		}
		s.none(accountQuiet)
	})
}

// 5.a LISTEN account_stream while a task changes: the payload is
// {"person":"<owner id>"}. A change of owner names the new and the old one.
func TestAccountNotifyPayload(t *testing.T) {
	r := newAccountRig(t, quietAccount())
	conn, err := pgx.ConnectConfig(r.ctx, r.owner.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(r.ctx) }()
	if _, err := conn.Exec(r.ctx, "LISTEN account_stream"); err != nil {
		t.Fatal(err)
	}
	next := func() map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(r.ctx, accountWait)
		defer cancel()
		note, err := conn.WaitForNotification(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(note.Payload), &payload); err != nil {
			t.Fatalf("payload %q: %v", note.Payload, err)
		}
		return payload
	}
	task := r.openTask("ann", "Payload")
	if got := next(); !reflect.DeepEqual(got, map[string]any{"person": r.ids["ann"]}) {
		t.Fatalf("payload = %v, want only the owner's id", got)
	}
	if _, err := r.owner.Exec(r.ctx, `UPDATE tasks.tasks SET owner_user_id = $2::uuid WHERE id = $1::uuid`, task, r.ids["ben"]); err != nil {
		t.Fatal(err)
	}
	got := []map[string]any{next(), next()}
	want := []map[string]any{{"person": r.ids["ben"]}, {"person": r.ids["ann"]}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payloads = %v, want %v", got, want)
	}
}

// 6.a a person whose role has no task permission opens a stream, stays
// connected across two access refreshes, and then gets a notifications event.
func TestAccountStreamNoTaskAccess(t *testing.T) {
	refresh := 50 * time.Millisecond
	r := newAccountRig(t, stream.Config{Replay: time.Hour, Refresh: refresh, Heartbeat: time.Hour})
	s := r.open("noa")
	s.want("tasks", "approvals", "notifications")
	s.none(3 * refresh)
	r.notice("noa", "Still here")
	s.want("notifications")
}

// 6.b the session is ended: event end with reason access within one refresh.
func TestAccountStreamSessionEnds(t *testing.T) {
	refresh := 250 * time.Millisecond
	r := newAccountRig(t, stream.Config{Replay: time.Hour, Refresh: refresh, Heartbeat: time.Hour})
	s := r.open("ann")
	s.want("tasks", "approvals", "notifications")
	if err := r.end(r.sessions["ann"]); err != nil {
		t.Fatal(err)
	}
	raw, ok, ended := s.frame(2 * refresh)
	if !ok || raw != "event: end\ndata: {\"reason\":\"access\"}\n\n" {
		t.Fatalf("frame = %q (ended %v), want the access end within one refresh", raw, ended)
	}
	if _, _, ended := s.frame(accountWait); !ended {
		t.Fatal("the stream stayed open after its end event")
	}
}

// 10.a the ninth stream of a person: 429. A full process: 503, Retry-After 5.
func TestAccountStreamLimit(t *testing.T) {
	cfg := quietAccount()
	cfg.PerProcess = 9
	r := newAccountRig(t, cfg)
	for range 8 {
		r.open("ann")
	}
	if resp, _ := r.get("ann", nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("ninth stream = %d, want 429", resp.StatusCode)
	}
	r.open("ben")
	resp, _ := r.get("ben", nil)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("full process = %d Retry-After %q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}
