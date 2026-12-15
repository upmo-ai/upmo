//go:build integration

package chat_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/upmo-ai/upmo/internal/agents"
	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/chat/app"
	"github.com/upmo-ai/upmo/internal/chat/domain"
	"github.com/upmo-ai/upmo/internal/platform/agentloop"
)

const (
	sumRoute   = "00000000-0000-4000-8000-000000000021"
	sumAccount = "00000000-0000-4000-8000-000000000011"
	sumModel   = "own-1"
)

// summarizeRig is a rig whose owner is a stored person, so a chat.defaults
// row can name them, with a saved summarize choice when row is "route" or
// "model", and one chat whose history crosses the summary threshold of a
// 1000-token window.
func summarizeRig(t *testing.T, cfg app.ReplyConfig, row string) (*rig, string) {
	t.Helper()
	r := newRig(t, cfg)
	if _, err := r.owner.Exec(context.Background(), `
		INSERT INTO identity.users (id, email, email_hash, email_hash_key_id, name, role_id, joined_at)
		VALUES ($1::uuid, $2, sha256(convert_to($2, 'UTF8')), 'k1', $2, (SELECT id FROM identity.roles WHERE key = 'owner'), now())
		ON CONFLICT (id) DO NOTHING`, ownerUser, "summarize-owner@example.com"); err != nil {
		t.Fatal(err)
	}
	if row != "" {
		r.saveSummarize(row)
	}
	chatID := r.open()
	seedSummaryHistory(t, r, chatID)
	return r, chatID
}

// saveSummarize writes the owner's summarize row as the table owner: the
// saved route 21 for "route", account 11 and own-1 for "model".
func (r *rig) saveSummarize(row string) {
	r.t.Helper()
	routeID, accountID, modelID := "", "", ""
	if row == "route" {
		routeID = sumRoute
	} else {
		accountID, modelID = sumAccount, sumModel
	}
	if _, err := r.owner.Exec(context.Background(), `
		INSERT INTO chat.defaults (user_id, role, route_id, account_id, model_id)
		VALUES ($1::uuid, 'summarize', NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, NULLIF($4, ''))
		ON CONFLICT (user_id, role) DO UPDATE
		SET route_id = EXCLUDED.route_id, account_id = EXCLUDED.account_id, model_id = EXCLUDED.model_id`,
		ownerUser, routeID, accountID, modelID); err != nil {
		r.t.Fatal(err)
	}
}

// rollingSummary is the chat's stored rolling summary.
func (r *rig) rollingSummary(chatID string) string {
	r.t.Helper()
	var summary string
	if err := r.owner.QueryRow(context.Background(), `SELECT rolling_summary FROM chat.chats WHERE id = $1::uuid`, chatID).Scan(&summary); err != nil {
		r.t.Fatal(err)
	}
	return summary
}

// reply is the chat's last line, the assistant reply.
func (r *rig) reply(chatID string) lineRow {
	r.t.Helper()
	lines := r.lines(chatID)
	last := lines[len(lines)-1]
	if last.Role != "assistant" {
		r.t.Fatalf("last line = %+v", last)
	}
	return last
}

// prompt joins the text of every message of a call.
func prompt(call stubCall) string {
	var b strings.Builder
	for _, m := range call.Messages {
		b.WriteString(m.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

func isTrue(b *bool) bool { return b != nil && *b }

// countTurns counts the model calls the reply worker makes on the client
// side, before any request leaves: a call on a stopped context fails inside
// the HTTP client and never reaches the stub.
type countTurns struct {
	inner app.Turns
	n     *atomic.Int32
}

func (c countTurns) Bind(route app.TurnRoute, onDelta func(string), onAttempt func(app.ModelAttempt)) agentloop.ModelClient {
	return countModel{inner: c.inner.Bind(route, onDelta, onAttempt), n: c.n}
}

type countModel struct {
	inner agentloop.ModelClient
	n     *atomic.Int32
}

func (m countModel) Complete(ctx context.Context, req agentloop.PromptRequest) (agentloop.PromptResponse, error) {
	m.n.Add(1)
	return m.inner.Complete(ctx, req)
}

// counted swaps the rig's worker for one whose model calls are counted.
func (r *rig) counted() *atomic.Int32 {
	r.t.Helper()
	n := &atomic.Int32{}
	deps := r.deps
	deps.Turns = countTurns{inner: r.deps.Turns, n: n}
	worker, err := app.NewReplyWorker(deps)
	if err != nil {
		r.t.Fatal(err)
	}
	r.worker = worker
	return n
}

// TestSummarizeBindingIgnoresReplyPicks: a saved summarize choice runs the
// summary on the configured install route, stored and with no fallback,
// with only the saved route or model and none of the line's picks. The
// reply that follows keeps the composer's route and pin.
func TestSummarizeBindingIgnoresReplyPicks(t *testing.T) {
	const (
		pinAccount = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaa11"
		pinModel   = "gpt-x"
	)
	r, chatID := summarizeRig(t, app.ReplyConfig{ContextWindow: 1000, InstallRoute: "house-chat"}, "route")
	r.stub.reply(func(call int, s *frames) {
		s.delta("Summary " + string(rune('0'+call)))
		s.done("m1", 1, 1, nil)
	})
	for _, row := range []string{"route", "model"} {
		if row == "model" {
			r.saveSummarize("model")
			chatID = r.open()
			seedSummaryHistory(t, r, chatID)
		}
		before := len(r.stub.seen())
		if err := app.Say(context.Background(), r.store, ownerAccess, chatID, "current question", app.Picks{Route: "composer-route", PinAccount: pinAccount, PinModel: pinModel}); err != nil {
			t.Fatal(err)
		}
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
		calls := r.stub.seen()[before:]
		if len(calls) != 2 {
			t.Fatalf("%s: calls = %+v", row, calls)
		}
		summary, reply := calls[0], calls[1]
		if summary.Route != "house-chat" || !summary.DefaultRoute || !isTrue(summary.Stored) || !isTrue(summary.NoFallback) ||
			summary.CoreTools || summary.MaxOutputTokens != app.SummaryMaxOutputTokens || summary.CredentialRef != "" {
			t.Fatalf("%s: summary call = %+v", row, summary)
		}
		switch row {
		case "route":
			if summary.RouteID != sumRoute || summary.Pin != nil {
				t.Fatalf("route: summary choice = %q %+v", summary.RouteID, summary.Pin)
			}
		case "model":
			if summary.RouteID != "" || summary.Pin == nil || summary.Pin.AccountID != sumAccount || summary.Pin.Model != sumModel || summary.Pin.Provider != "" {
				t.Fatalf("model: summary choice = %q %+v", summary.RouteID, summary.Pin)
			}
		}
		if reply.Route != "composer-route" || reply.Pin == nil || reply.Pin.AccountID != pinAccount || reply.Pin.Model != pinModel || reply.NoFallback != nil || reply.Stored != nil {
			t.Fatalf("%s: reply call = %+v pin %+v", row, reply, reply.Pin)
		}
	}
}

// TestSummarizeFailureRetriesOnReplyBinding: a summary on the saved
// summarize choice that fails or comes back blank is tried once more on the
// reply's own binding, with the summary caps and the same prompt. When that
// fails too, old exchanges are dropped and the reply still runs. With no
// saved choice there is no retry. A stopped reply is never retried and never
// goes on to the drop or the reply.
func TestSummarizeFailureRetriesOnReplyBinding(t *testing.T) {
	cfg := app.ReplyConfig{ContextWindow: 1000, InstallRoute: "house-chat"}
	answer := func(call int, s *frames) {
		s.delta("Final answer")
		s.done("m1", 1, 1, nil)
	}
	for _, tc := range []struct {
		name  string
		first func(s *frames)
	}{
		{"A failed summarize call", func(s *frames) { s.fail("no_model", "") }},
		{"B blank summary", func(s *frames) { s.delta("  "); s.done("s1", 1, 1, nil) }},
	} {
		r, chatID := summarizeRig(t, cfg, "model")
		r.say(chatID, "current question", "")
		r.stub.reply(func(call int, s *frames) {
			switch call {
			case 1:
				tc.first(s)
			case 2:
				s.delta("Summary B")
				s.done("m1", 1, 1, nil)
			default:
				answer(call, s)
			}
		})
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		calls := r.stub.seen()
		if len(calls) != 3 {
			t.Fatalf("%s: calls = %d", tc.name, len(calls))
		}
		retry := calls[1]
		if retry.Route != "chat" || !retry.DefaultRoute || retry.Stored != nil || retry.NoFallback != nil || retry.Pin != nil || retry.RouteID != "" ||
			retry.CoreTools || retry.MaxOutputTokens != app.SummaryMaxOutputTokens {
			t.Fatalf("%s: retry call = %+v", tc.name, retry)
		}
		if !reflect.DeepEqual(retry.Messages, calls[0].Messages) || retry.System != calls[0].System || len(retry.Messages) != 1 {
			t.Fatalf("%s: retry prompt %+v, first %+v", tc.name, retry.Messages, calls[0].Messages)
		}
		if got := r.rollingSummary(chatID); got != "Summary B" {
			t.Fatalf("%s: rolling summary = %q", tc.name, got)
		}
	}

	// C: both summary calls fail, so old exchanges are dropped. The history
	// is made too long for the whole window, so the drop has work to do.
	r, _ := summarizeRig(t, cfg, "model")
	chatID := r.open()
	for i := 1; i <= 4; i++ {
		var userLine string
		if err := r.owner.QueryRow(context.Background(), `INSERT INTO chat.lines (chat_id, seq, body, role, author_id) VALUES ($1::uuid, $2, repeat($3, 280), 'user', $4::uuid) RETURNING id::text`, chatID, i*2-1, fmt.Sprintf("user%d", i), ownerUser).Scan(&userLine); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(context.Background(), `INSERT INTO chat.lines (chat_id, seq, body, role, model, reply_to) VALUES ($1::uuid, $2, 'historical answer', 'assistant', 'm1', $3::uuid)`, chatID, i*2, userLine); err != nil {
			t.Fatal(err)
		}
	}
	r.say(chatID, "current question", "")
	r.stub.reply(func(call int, s *frames) {
		if call <= 2 {
			s.fail("overloaded", "")
			return
		}
		answer(call, s)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	calls := r.stub.seen()
	if len(calls) != 3 {
		t.Fatalf("C: calls = %d", len(calls))
	}
	if p := prompt(calls[2]); strings.Contains(p, "user1") || !strings.Contains(p, "current question") {
		t.Fatalf("C: reply prompt = %q", p)
	}
	if got := r.rollingSummary(chatID); got != "" {
		t.Fatalf("C: rolling summary = %q", got)
	}
	if line := r.reply(chatID); line.Status != "done" {
		t.Fatalf("C: reply = %+v", line)
	}

	// D: no saved choice, so one failed summary is not retried.
	r, chatID = summarizeRig(t, cfg, "")
	r.say(chatID, "current question", "")
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.fail("overloaded", "")
			return
		}
		answer(call, s)
	})
	if err := r.run(r.lastJob(), 1); err != nil {
		t.Fatal(err)
	}
	if calls := r.stub.seen(); len(calls) != 2 || calls[0].Route != "chat" || calls[0].NoFallback != nil {
		t.Fatalf("D: calls = %+v", calls)
	}

	// E and F: the reply is stopped while a summary call is held.
	type stopped struct {
		completes, stubCalls int
		status               string
		attempts             []domain.Attempt
		summary              string
	}
	stopAt := func(row string, holdCall int) stopped {
		t.Helper()
		r, chatID := summarizeRig(t, cfg, row)
		n := r.counted()
		release, closeRelease := holdRound(t)
		r.say(chatID, "current question", "")
		r.stub.reply(func(call int, s *frames) {
			switch {
			case call == holdCall:
				s.hold(release)
			case call < holdCall:
				s.fail("no_model", "")
			default:
				answer(call, s)
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		job := r.lastJob()
		done := make(chan error, 1)
		go func() { done <- r.runCtx(ctx, job, 1) }()
		eventually(t, "the held summary call", func() bool { return len(r.stub.seen()) == holdCall })
		cancel()
		_ = result(t, done)
		closeRelease()
		line := r.reply(chatID)
		return stopped{completes: int(n.Load()), stubCalls: len(r.stub.seen()), status: line.Status, attempts: line.Attempts, summary: r.rollingSummary(chatID)}
	}
	plain := stopAt("", 1)
	e := stopAt("model", 1)
	if e.completes != 1 || e.stubCalls != 1 || e.status != plain.status || !reflect.DeepEqual(e.attempts, plain.attempts) {
		t.Fatalf("E: stopped on the summarize call = %+v, with no saved choice %+v", e, plain)
	}
	f := stopAt("model", 2)
	if f.completes != 2 || f.stubCalls != 2 || f.summary != "" || f.status != e.status || !reflect.DeepEqual(f.attempts, e.attempts) {
		t.Fatalf("F: stopped on the retry = %+v, E %+v", f, e)
	}
}

// TestSummaryNoticesStayOffTheReply: a failover inside a summary call, on
// the reply's binding, on the saved summarize choice or on the retry, never
// writes a status notice to the reply while it streams, and never shows in
// a failed reply's model or attempts.
func TestSummaryNoticesStayOffTheReply(t *testing.T) {
	cfg := app.ReplyConfig{ContextWindow: 1000, FlushBytes: 1}
	summaryWithFailover := func(s *frames) {
		s.attempt("s1", "overloaded", "s2")
		s.delta("Summary")
		s.done("s2", 1, 1, nil)
	}
	for _, tc := range []struct {
		name, row string
		retry     bool
	}{
		{"a held reply, no saved choice", "", false},
		{"b held reply, saved model", "model", false},
		{"c held reply after the retry", "model", true},
	} {
		r, chatID := summarizeRig(t, cfg, tc.row)
		release, closeRelease := holdRound(t)
		r.say(chatID, "current question", "")
		offset := 0
		if tc.retry {
			offset = 1
		}
		r.stub.reply(func(call int, s *frames) {
			switch {
			case call == 1 && tc.retry:
				s.fail("no_model", "")
			case call == 1+offset:
				summaryWithFailover(s)
			default:
				s.delta("Final answer")
				s.hold(release)
				s.done("m1", 1, 1, nil)
			}
		})
		done := r.runAsync(r.lastJob(), 1)
		eventually(t, tc.name+": the streamed reply", func() bool {
			var text strings.Builder
			for _, d := range r.deltas(chatID) {
				if d.Kind == "text" {
					text.WriteString(d.Body)
				}
			}
			return text.String() == "Final answer"
		})
		for _, d := range r.deltas(chatID) {
			if d.Kind == "status" {
				t.Fatalf("%s: status delta while streaming: %+v", tc.name, d)
			}
		}
		closeRelease()
		if err := result(t, done); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		line := r.reply(chatID)
		if line.Status != "done" || line.Model == nil || *line.Model != "m1" || len(line.Attempts) != 0 {
			t.Fatalf("%s: reply = %+v model %v", tc.name, line, line.Model)
		}
	}

	for _, tc := range []struct {
		name, row string
		retry     bool
	}{
		{"d failed reply, no saved choice", "", false},
		{"e failed reply, saved model", "model", false},
		{"f failed reply after the retry", "model", true},
	} {
		r, chatID := summarizeRig(t, cfg, tc.row)
		r.say(chatID, "current question", "")
		offset := 0
		if tc.retry {
			offset = 1
		}
		r.stub.reply(func(call int, s *frames) {
			switch {
			case call == 1 && tc.retry:
				s.fail("no_model", "")
			case call == 1+offset:
				summaryWithFailover(s)
			default:
				s.fail("transient", "")
			}
		})
		_ = r.run(r.lastJob(), 1)
		line := r.reply(chatID)
		if line.Status != "failed" || line.Model == nil || *line.Model != "" || !reflect.DeepEqual(line.Attempts, []domain.Attempt{{Model: "", Class: "transient"}}) {
			t.Fatalf("%s: reply = %+v model %v", tc.name, line, line.Model)
		}
	}
}

// TestSummaryWindowDoesNotWidenReply: a summary model that reports a far
// larger window does not lend it to the reply. A summary too long for the
// reply's own window fails the reply before any reply call.
func TestSummaryWindowDoesNotWidenReply(t *testing.T) {
	r, chatID := summarizeRig(t, app.ReplyConfig{ContextWindow: 1000}, "")
	r.say(chatID, "current question", "")
	r.stub.reply(func(call int, s *frames) {
		if call == 1 {
			s.delta(strings.Repeat("a", 8000))
			s.doneWindow("s1", 1, 1, nil, 1000000)
			return
		}
		s.delta("Final answer")
		s.done("m1", 1, 1, nil)
	})
	_ = r.run(r.lastJob(), 1)
	if calls := r.stub.seen(); len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	if line := r.reply(chatID); line.Status != "failed" {
		t.Fatalf("reply = %+v", line)
	}
}

// revokeDefaults takes upmo_app's read of chat.defaults away, so any read of
// the defaults fails.
func (r *rig) revokeDefaults() {
	r.t.Helper()
	if _, err := r.owner.Exec(context.Background(), `REVOKE SELECT ON chat.defaults FROM upmo_app`); err != nil {
		r.t.Fatal(err)
	}
}

// TestRecoveryAndUnusedRoundsSkipDefaultsLookup: a rescued resume and a
// later round whose agent picks a route never read the defaults, so they
// still work while the table cannot be read. A first round, which may need
// the summarize choice, fails closed with no model call.
func TestRecoveryAndUnusedRoundsSkipDefaultsLookup(t *testing.T) {
	ctx := context.Background()

	t.Run("a rescued resume", func(t *testing.T) {
		r, tools := newToolsRig(t)
		seedToolsIdentity(t, r)
		ownerFull := chat.Access{UserID: ownerUser, Allow: "chat:create,chat:view,chat:edit,task:create,task:view,task:edit,agent:create,agent:view,agent:edit", Teams: "{" + toolsTeamA + "}"}
		r.setAccess(ownerUser, ownerFull)
		_ = tools
		agent := r.agent(ownerAccess, agents.AgentFields{Name: "Runner", Enabled: true})
		r.stub.reply(func(call int, s *frames) {
			s.doneCalls("m1", 1, 1, nil, stubTool{ID: "c1", Name: "start_task", Args: `{"goal":"Start the run"}`})
		})
		chatID := r.open()
		if err := app.Say(ctx, r.store, ownerFull, chatID, "start it", app.Picks{AgentID: agent.ID}); err != nil {
			t.Fatal(err)
		}
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
		var holdID, digest string
		var seq int
		if err := r.owner.QueryRow(ctx, `SELECT id::text, hold_turn_seq, calls[1]->>'args_digest' FROM chat.holds WHERE chat_id = $1::uuid AND state = 'pending'`, chatID).Scan(&holdID, &seq, &digest); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ApproveHold(ctx, ownerFull, chatID, holdID, false); err != nil {
			t.Fatal(err)
		}
		resumeJob := r.lastJob()
		replyID := resumeJob.Args.ReplyID
		claim, err := r.store.Claim(ctx, ownerFull, resumeJob.Args, "018f3b2c-7a10-7c4a-8e11-eeeeeeeeeeee")
		if err != nil || claim.DecidedHold == nil {
			t.Fatalf("resume claim = %+v: %v", claim, err)
		}
		scopedID := agentloop.ScopedCallID(seq, "c1")
		key := agentloop.DeriveIdempotencyKey(replyID, scopedID)
		if err := r.store.ActionLog(claim.Scope).BeginDial(ctx, agentloop.ActionRecord{CallID: scopedID, RunID: replyID, ObjectID: chatID, UserID: ownerUser, ToolName: "start_task", Action: "start", Preview: "start", ArgsDigest: digest}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.owner.Exec(ctx, `UPDATE chat.runs SET created_at = now() - interval '16 minutes' WHERE id = $1::uuid`, replyID); err != nil {
			t.Fatal(err)
		}
		r.revokeDefaults()
		calls := len(r.stub.seen())
		if err := r.run(resumeJob, 2); err != nil {
			t.Fatal(err)
		}
		var taskID, body, logState, runState string
		var isError bool
		var keyed int
		if err := r.owner.QueryRow(ctx, `SELECT body, is_error FROM chat.turns WHERE line_id = $1::uuid AND role = 'tool' AND tool_id = 'c1' ORDER BY seq DESC LIMIT 1`, replyID).Scan(&body, &isError); err != nil {
			t.Fatalf("tool message: %v", err)
		}
		if err := r.owner.QueryRow(ctx, `SELECT count(*), COALESCE(min(id::text), '') FROM tasks.tasks WHERE open_key = $1::uuid`, key).Scan(&keyed, &taskID); err != nil || keyed != 1 {
			t.Fatalf("tasks for key = %d: %v, want 1 (tool message %q)", keyed, err, body)
		}
		want := `{"id":"` + taskID + `","status":"Planning","goal":"Start the run","agent_id":"` + agent.ID + `","budget":2000000}`
		if body != want || isError {
			t.Fatalf("tool message = %q error=%v, want %q", body, isError, want)
		}
		if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.action_logs WHERE scope_id = $1::uuid AND call_id = $2`, replyID, scopedID).Scan(&logState); err != nil || logState != "done" {
			t.Fatalf("log state = %q: %v, want done", logState, err)
		}
		if err := r.owner.QueryRow(ctx, `SELECT state FROM chat.runs WHERE id = $1::uuid`, replyID).Scan(&runState); err != nil || runState != "failed" {
			t.Fatalf("run state = %q: %v, want failed", runState, err)
		}
		if got := len(r.stub.seen()); got != calls {
			t.Fatalf("model calls = %d, want %d", got, calls)
		}
	})

	t.Run("b a later round whose agent picks a route", func(t *testing.T) {
		r := newRig(t, app.ReplyConfig{})
		agent := r.agent(ownerAccess, agents.AgentFields{Name: "Routed", DefaultRoute: "agent-route", Enabled: true})
		chatID := r.open()
		if err := app.Say(ctx, r.store, ownerAccess, chatID, "q", app.Picks{AgentID: agent.ID}); err != nil {
			t.Fatal(err)
		}
		r.stub.reply(func(call int, s *frames) {
			if call == 1 {
				s.doneCalls("m1", 2, 3, i64(1), stubTool{ID: "c1", Name: "find_tool", Args: `{"query":"x"}`})
				return
			}
			s.delta("ok")
			s.done("m1", 2, 3, i64(1))
		})
		if err := r.run(r.lastJob(), 1); err != nil {
			t.Fatal(err)
		}
		jobs := r.jobs()
		if len(jobs) != 2 || jobs[1].Args.Round != 2 {
			t.Fatalf("jobs = %+v", jobs)
		}
		r.revokeDefaults()
		if err := r.run(jobs[1], 1); err != nil {
			t.Fatal(err)
		}
		if calls := r.stub.seen(); len(calls) != 2 || calls[1].Route != "agent-route" {
			t.Fatalf("calls = %+v", calls)
		}
	})

	t.Run("c a first round fails closed", func(t *testing.T) {
		r := newRig(t, app.ReplyConfig{})
		chatID := r.open()
		r.say(chatID, "q", "")
		r.revokeDefaults()
		err := r.run(r.lastJob(), 1)
		if err == nil || !strings.Contains(err.Error(), "permission denied for table defaults") {
			t.Fatalf("round 1 = %v", err)
		}
		if calls := r.stub.seen(); len(calls) != 0 {
			t.Fatalf("calls = %d, want 0", len(calls))
		}
	})
}
