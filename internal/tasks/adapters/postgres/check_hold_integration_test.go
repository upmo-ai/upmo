//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/agentloop"
	"github.com/upmo-ai/upmo/internal/tasks"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const (
	failingHoldRow = "failing|Verifying|submit_verdict|Verification failed 3 times|pending"
	stalledHoldRow = "stalled|Verifying|submit_verdict|Verification stalled on the same problem after a new plan|pending"
	retryPrefix    = "The task owner asked you to try again and said:\n"
	reworkPrefix   = "Verification failed. Fix these criteria, then call task_done again:\n"
)

// failRounds runs three verify rounds that each fail a different criterion,
// with a new result each round; first numbers the results.
func failRounds(t *testing.T, step func(tool, args string, cost int64) verifierRequest, first int) {
	t.Helper()
	for i := range 3 {
		step("task_done", fmt.Sprintf(`{"summary":"complete","detail":"worker detail %d"}`, first+i), 100)
		step("submit_verdict", verifierVerdict(i+1), 100)
	}
}

// checkHold runs a runner task to a failing or stalled hold.
func checkHold(t *testing.T, reason string) reviewFixture {
	t.Helper()
	owner, store, task, run, _ := setupRunnerTask(t, domain.DefaultBudget, domain.Planning)
	store.Enqueuer = openRun2Enqueuer(t, owner)
	store.RunnerReady = func() bool { return true }
	f := reviewFixture{owner: owner, store: store, task: task, run: run, step: scriptVerifierTurns(t, store, task, run)}
	f.step("submit_plan", verifierTestPlan, 100)
	if reason == domain.ReasonFailing {
		failRounds(t, f.step, 1)
	} else {
		sameGap := `{"verdicts":[{"unit":1,"criterion":1,"verdict":"fail","reason":"source data"}]}`
		f.step("task_done", verifierTestResult, 100)
		f.step("submit_verdict", verifierVerdict(1), 100)
		f.step("task_done", verifierTestResult, 100)
		f.step("submit_verdict", sameGap, 100)
		f.step("submit_plan", verifierTestPlan, 100)
		for range 2 {
			f.step("task_done", verifierTestResult, 100)
			f.step("submit_verdict", sameGap, 100)
		}
	}
	if got := taskStatus(t, owner, task.ID); got != string(domain.NeedsApproval) {
		t.Fatalf("%s hold status = %s, want Needs approval", reason, got)
	}
	return f
}

// retryRun is the one run the retry admitted.
func retryRun(t *testing.T, f reviewFixture) app.Run {
	t.Helper()
	if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 1 {
		t.Fatalf("live runs = %d, want 1", got)
	}
	id := taskText(t, f.owner, `SELECT id::text FROM tasks.runs WHERE task_id = $1::uuid AND state = 'admitted'`, f.task.ID)
	return app.Run{ID: id, TaskID: f.task.ID, State: domain.RunAdmitted}
}

func TestVerifierHoldWaitsForTheOwner(t *testing.T) {
	ctx := context.Background()
	t.Run("stalled: only the owner retries, with a note", func(t *testing.T) {
		f := checkHold(t, domain.ReasonStalled)
		if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != stalledHoldRow {
			t.Fatalf("approvals = %q", got)
		}
		if got := taskText(t, f.owner, statusCause, f.task.ID); got != "Needs approval:" {
			t.Fatalf("status:cause = %q", got)
		}
		if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Verifying|Needs approval|hold|core" {
			t.Fatalf("last event = %q", got)
		}
		if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 0 {
			t.Fatalf("live runs = %d, want 0", got)
		}
		id := approvalID(t, f.owner, f.task.ID)
		path := "/api/approvals/" + id + "/approve"
		shared := "{" + f.task.ID + "}"
		editor := app.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared}
		h := approvalServer(f.store, map[string]app.Access{"owner": ownerAccess, "editor": editor})
		held := func(label string) {
			t.Helper()
			if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != stalledHoldRow {
				t.Fatalf("%s: approvals = %q", label, got)
			}
			if got := taskText(t, f.owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, id); got != "" {
				t.Fatalf("%s: answer = %q", label, got)
			}
		}
		if code, body := sendBody(h, "editor", path, `{"answer":"Use the 2025 figures"}`); code != http.StatusForbidden || body != `{"error":"only the owner decides this task"}` {
			t.Fatalf("editor approve = %d %s, want 403", code, body)
		}
		held("editor")
		if _, err := f.store.Transition(ctx, ownerAccess, f.task.ID, domain.Input{Kind: domain.Approve, Reason: domain.ReasonStalled, From: domain.Verifying}); !errors.Is(err, app.ErrRunnerOwned) {
			t.Fatalf("direct approve = %v, want ErrRunnerOwned", err)
		}
		held("direct approve")
		down := f.store
		down.RunnerReady = func() bool { return false }
		if _, err := down.DecideWithInput(ctx, ownerAccess, id, domain.Approve, "Use the 2025 figures"); !errors.Is(err, app.ErrRunnerUnavailable) {
			t.Fatalf("approve with the runner down = %v, want ErrRunnerUnavailable", err)
		}
		held("runner down")
		if code, body := sendBody(h, "owner", path, `{"answer":"`+strings.Repeat("é", 4001)+`"}`); code != http.StatusBadRequest || body != `{"error":"the task input was refused"}` {
			t.Fatalf("approve with a long note = %d %s, want 400", code, body)
		}
		held("long note")
		if code, body := sendBody(h, "owner", path, `{"answer":"  Use the 2025 figures "}`); code != http.StatusOK {
			t.Fatalf("owner approve = %d %s", code, body)
		}
		if got := taskText(t, f.owner, `SELECT state || '|' || answer FROM tasks.approvals WHERE id = $1::uuid`, id); got != "approved|Use the 2025 figures" {
			t.Fatalf("approval = %q", got)
		}
		if got := taskText(t, f.owner, `SELECT status || ':' || failures || ':' || stalls || ':' || last_gap || ':' || replanned FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID); got != "Working:0:0::true" {
			t.Fatalf("task = %q, want Working:0:0::true", got)
		}
		if got := taskText(t, f.owner, lastEventQuery, f.task.ID); got != "Needs approval|Working|approve|person" {
			t.Fatalf("last event = %q", got)
		}
		retryRun(t, f)
	})

	t.Run("failing: retry, fail 3 more times, deny", func(t *testing.T) {
		f := checkHold(t, domain.ReasonFailing)
		if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != failingHoldRow {
			t.Fatalf("approvals = %q", got)
		}
		if got := taskInt(t, f.owner, liveRunsQuery, f.task.ID); got != 0 {
			t.Fatalf("live runs = %d, want 0", got)
		}
		if _, err := f.store.DecideWithInput(ctx, ownerAccess, approvalID(t, f.owner, f.task.ID), domain.Approve, ""); err != nil {
			t.Fatal(err)
		}
		if got := taskText(t, f.owner, `SELECT status || ':' || failures || ':' || stalls || ':' || last_gap FROM tasks.tasks WHERE id = $1::uuid`, f.task.ID); got != "Working:0:0:" {
			t.Fatalf("task = %q, want Working:0:0:", got)
		}
		failRounds(t, scriptVerifierTurns(t, f.store, f.task, retryRun(t, f)), 4)
		if got := taskText(t, f.owner, approvalQuery, f.task.ID); got != strings.Replace(failingHoldRow, "|pending", "|approved", 1)+","+failingHoldRow {
			t.Fatalf("approvals after the retry = %q", got)
		}
		h := approvalServer(f.store, map[string]app.Access{"owner": ownerAccess})
		if code, body := send(h, "owner", http.MethodPost, "/api/approvals/"+approvalID(t, f.owner, f.task.ID)+"/deny"); code != http.StatusOK {
			t.Fatalf("deny = %d %s", code, body)
		}
		if got := taskText(t, f.owner, statusCause, f.task.ID); got != "Failed:failing" {
			t.Fatalf("status:cause = %q", got)
		}
	})

	t.Run("a plan approve still refuses a note", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		planID := planToApproval(t, owner, store, task, run, 1, "plan-1")
		h := approvalServer(store, map[string]app.Access{"owner": ownerAccess})
		if code, body := sendBody(h, "owner", "/api/approvals/"+planID+"/approve", `{"answer":"x"}`); code != http.StatusBadRequest || body != `{"error":"the task input was refused"}` {
			t.Fatalf("plan approve with a note = %d %s, want 400", code, body)
		}
		if got := taskText(t, owner, `SELECT state FROM tasks.approvals WHERE id = $1::uuid`, planID); got != "pending" {
			t.Fatalf("plan approval = %s, want pending", got)
		}
	})
}

// userTexts are the texts of the user messages that start with prefix.
func userTexts(messages []agentloop.Message, prefix string) []string {
	var out []string
	for _, msg := range messages {
		if msg.Role == agentloop.RoleUser && strings.HasPrefix(msg.Text, prefix) {
			out = append(out, msg.Text)
		}
	}
	return out
}

func TestRetryNoteReachesTheAgent(t *testing.T) {
	ctx := context.Background()
	t.Run("a note reaches the next turn once and stays private", func(t *testing.T) {
		const marker = "MARKER-UPM-456"
		f := checkHold(t, domain.ReasonFailing)
		id := approvalID(t, f.owner, f.task.ID)
		shared := "{" + f.task.ID + "}"
		viewer := app.Access{UserID: otherUser, Allow: "task:view", SharedView: shared}
		editor := app.Access{UserID: otherUser, Allow: "task:view,task:edit", SharedView: shared, SharedEdit: shared}
		people := map[string]app.Access{"owner": ownerAccess, "viewer": viewer, "editor": editor}
		hub := app.NewStreamHub(f.store, nil, nil, app.StreamConfig{Replay: time.Hour, Refresh: time.Hour, Heartbeat: time.Hour})
		hub.Start(ctx)
		t.Cleanup(hub.Close)
		mux := http.NewServeMux()
		tasks.Handler{
			StepUp: func(*http.Request) bool { return true },
			Book:   f.store, List: f.store, View: f.store, Approvals: f.store, Stream: hub,
			Access: func(r *http.Request) (app.Access, bool) {
				access, ok := people[r.Header.Get("X-As")]
				return access, ok
			},
		}.Mount(mux, nil)
		view, err := app.ViewTask(ctx, f.store, ownerAccess, f.task.ID)
		if err != nil || len(view.Events) == 0 {
			t.Fatalf("view = %+v %v", view, err)
		}
		firstEvent := view.Events[0].ID
		chats := taskInt(t, f.owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, f.task.ID)
		stored := subHistory(t, f.owner, f.run.ID)
		rework := stored[len(stored)-1].Text
		if !strings.HasPrefix(rework, reworkPrefix) {
			t.Fatalf("stored history ends with %q, want the failed checks", rework)
		}

		code, body := sendBody(mux, "owner", "/api/approvals/"+id+"/approve", `{"answer":"  Use the 2025 figures `+marker+` "}`)
		if code != http.StatusOK || strings.Contains(body, marker) {
			t.Fatalf("approve = %d %s", code, body)
		}
		if got := taskInt(t, f.owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid`, f.task.ID); got != chats {
			t.Fatalf("chat events = %d, want %d", got, chats)
		}
		run := retryRun(t, f)
		step := scriptVerifierTurns(t, f.store, f.task, run)
		note := retryPrefix + "Use the 2025 figures " + marker
		messages := step("task_done", `{"summary":"complete","detail":"worker detail 4"}`, 100).Messages
		if n := len(messages); n < 2 || messages[n-2].Text != rework || messages[n-1].Text != note || messages[n-1].Role != agentloop.RoleUser {
			t.Fatalf("retry turn messages = %+v, want the failed checks then %q", messages, note)
		}
		if got := decisionSeen(t, f.owner, f.task.ID); got != id {
			t.Fatalf("decision_seen = %q, want %s", got, id)
		}
		step("submit_verdict", verifierVerdict(1), 100)
		if got := userTexts(step("task_done", `{"summary":"complete","detail":"worker detail 5"}`, 100).Messages, retryPrefix); len(got) != 1 || got[0] != note {
			t.Fatalf("note messages on the turn after = %q, want one", got)
		}
		if got := taskInt(t, f.owner, `SELECT count(*) FROM tasks.chat_events WHERE task_id = $1::uuid AND body LIKE '%`+marker+`%'`, f.task.ID); got != 0 {
			t.Fatalf("chat events with the note = %d", got)
		}

		for _, who := range []string{"owner", "editor", "viewer"} {
			for _, path := range []string{"/api/tasks/" + f.task.ID, "/api/approvals"} {
				code, raw := send(mux, who, http.MethodGet, path)
				if code != http.StatusOK || strings.Contains(string(raw), marker) {
					t.Fatalf("%s GET %s = %d %s", who, path, code, raw)
				}
			}
			streamCtx, cancel := context.WithTimeout(ctx, time.Second)
			req := httptest.NewRequestWithContext(streamCtx, http.MethodGet, "/api/tasks/"+f.task.ID+"/stream", nil)
			req.Header.Set("X-As", who)
			req.Header.Set("Last-Event-ID", firstEvent)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			cancel()
			if got := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(got, "event: line") || strings.Contains(got, marker) {
				t.Fatalf("%s stream = %d %s", who, rec.Code, got)
			}
		}
	})

	t.Run("a blank note sends the failed checks only", func(t *testing.T) {
		f := checkHold(t, domain.ReasonStalled)
		id := approvalID(t, f.owner, f.task.ID)
		if _, err := f.store.DecideWithInput(ctx, ownerAccess, id, domain.Approve, "   "); err != nil {
			t.Fatal(err)
		}
		if got := taskText(t, f.owner, `SELECT answer FROM tasks.approvals WHERE id = $1::uuid`, id); got != "" {
			t.Fatalf("answer = %q, want empty", got)
		}
		messages := scriptVerifierTurns(t, f.store, f.task, retryRun(t, f))("task_done", verifierTestResult, 100).Messages
		if last := messages[len(messages)-1]; !strings.HasPrefix(last.Text, reworkPrefix) || len(userTexts(messages, retryPrefix)) != 0 {
			t.Fatalf("retry turn messages = %+v, want the failed checks last and no note", messages)
		}
	})

	t.Run("a review_limit note is delivered", func(t *testing.T) {
		f := reviewToLimit(t)
		if _, err := f.store.DecideWithInput(ctx, ownerAccess, approvalID(t, f.owner, f.task.ID), domain.Approve, "Check the ledger"); err != nil {
			t.Fatal(err)
		}
		messages := scriptVerifierTurns(t, f.store, f.task, retryRun(t, f))("task_done", verifierTestResult, 100).Messages
		if n := len(messages); n < 2 || !strings.HasPrefix(messages[n-2].Text, reworkPrefix) || messages[n-1].Text != retryPrefix+"Check the ledger" {
			t.Fatalf("retry turn messages = %+v", messages)
		}
	})

	t.Run("a plan denial and a later retry each arrive once, in order", func(t *testing.T) {
		owner, store, task, run := deniedPlanTask(t)
		store.Enqueuer = openRun2Enqueuer(t, owner)
		store.RunnerReady = func() bool { return true }
		f := reviewFixture{owner: owner, store: store, task: task}
		pendingPlan := `SELECT id::text FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending' AND reason = 'plan'`
		scriptVerifierTurns(t, store, task, run)("submit_plan", verifierTestPlan, 100)
		if _, err := store.DecideWithInput(ctx, ownerAccess, taskText(t, owner, pendingPlan, task.ID), domain.Deny, "First note"); err != nil {
			t.Fatal(err)
		}
		scriptVerifierTurns(t, store, task, retryRun(t, f))("submit_plan", verifierTestPlan, 100)
		if _, err := store.DecideWithInput(ctx, ownerAccess, taskText(t, owner, pendingPlan, task.ID), domain.Approve, ""); err != nil {
			t.Fatal(err)
		}
		failRounds(t, scriptVerifierTurns(t, store, task, retryRun(t, f)), 1)
		if got := taskText(t, owner, `SELECT reason || '|' || state FROM tasks.approvals WHERE task_id = $1::uuid AND state = 'pending'`, task.ID); got != "failing|pending" {
			t.Fatalf("pending approval = %q, want failing", got)
		}
		if _, err := store.DecideWithInput(ctx, ownerAccess, approvalID(t, owner, task.ID), domain.Approve, "Second note"); err != nil {
			t.Fatal(err)
		}
		messages := scriptVerifierTurns(t, store, task, retryRun(t, f))("task_done", verifierTestResult, 100).Messages
		denials, notes := userTexts(messages, denialPrefix), userTexts(messages, retryPrefix)
		if len(denials) != 1 || denials[0] != deniedWith("First note") || len(notes) != 1 || notes[0] != retryPrefix+"Second note" || messages[len(messages)-1].Text != notes[0] {
			t.Fatalf("retry turn messages = %+v", messages)
		}
	})
}
