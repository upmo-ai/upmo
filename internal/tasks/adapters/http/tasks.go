// Package httpapi serves task transitions for a signed-in person.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/platform/editorjwt"
	"github.com/upmo-ai/upmo/internal/platform/metrics"
	"github.com/upmo-ai/upmo/internal/runtime"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Handler applies one task transition through the existing writer.
type Handler struct {
	Book app.Book
	List app.Lister
	View app.Reader
	// Approvals lists and decides the person's approvals. Nil answers an error
	// for the approval routes.
	Approvals app.ApprovalBook
	// Findings accepts review findings (tasks.review_findings). Nil answers an
	// error for the accept route.
	Findings app.FindingBook
	// Shares reads and stores one task's share: the task row under row
	// security and the visibility transaction. Nil answers an error for the
	// share routes.
	Shares app.ShareBook
	// Grants is the identity side of a share: a task's person and team grants
	// with names, replacing them, and the teams a person is on. Nil answers an
	// error for the share routes.
	Grants app.ShareGrants
	Access func(r *http.Request) (app.Access, bool)
	// Stream holds the open task event streams. Nil answers an error for the
	// stream route.
	Stream *app.StreamHub
	// Metrics records active SSE stream counts when non-nil.
	Metrics *metrics.Registry
	// Renew resolves the access of the person behind r again for an open
	// stream: the session looked up again, then the person's allow list and
	// shares. It reports false for a person who has lost access and an error
	// when that could not be found out. Nil keeps the access Access gave.
	Renew func(ctx context.Context, r *http.Request) (app.Access, bool, error)
	// Sandboxes starts a task's sandbox on Open and releases it when the
	// task ends. Open answers once the sandbox is created; provisioning runs
	// on after the response. Nil refuses any task that needs one.
	Sandboxes app.Sandboxes
	// Progress returns the in-process Preparing record. Nil answers not found
	// for GET /api/tasks/{id}/progress.
	Progress app.Progresses
	// PublicURL is the browser origin (UPMO_PUBLIC_URL) for editor origin checks.
	PublicURL string
	// Editor starts the code editor beside a held task sandbox. Nil refuses.
	Editor app.EditorSandboxes
	// EditorSigner mints the bound editor JWT. Nil refuses.
	EditorSigner app.EditorSigner
	// Audit takes the editor-open event: opening an editor writes no row, so
	// the event runs as its own statement. Nil leaves the middleware's
	// fallback to record the open.
	Audit audit.Execer
	// Ledger funds a task. Nil falls back to Book when Book is a Ledger.
	Ledger app.Ledger
	// Now returns the current time. Nil uses time.Now().
	Now func() time.Time
	// StepUp reports whether the person behind r may make a sensitive
	// change: sharing, approving, opening an editor or funding. Nil refuses.
	StepUp func(r *http.Request) bool
	// Fresh reports whether the sign-in behind r is still inside the step-up
	// window now, without the database. An automation change asks it again
	// under its locks. Nil refuses.
	Fresh func(r *http.Request) bool
	// AutoOpen opens a runner-owned task with idempotency, run admission, and
	// confirmed first-turn enqueue. Nil falls back to Book when Book implements
	// app.AutoOpener.
	AutoOpen app.AutoOpener
	// EndBook ends a runner-owned task for its owner. Nil falls back to Book
	// when Book implements app.EndBook.
	EndBook app.EndBook
	// WakeBook resumes a paused runner-owned task for its owner. Nil falls back
	// to Book when Book implements app.WakeBook.
	WakeBook app.WakeBook
	// TaskWorkerRegistered reports whether the task_run worker is registered in
	// this process. Nil or false refuses auto_run with 503.
	TaskWorkerRegistered func() bool
	// AgentUsable checks whether the caller may use agentID and returns the
	// agent's plan approval preference. Nil refuses auto_run with 503.
	AgentUsable func(ctx context.Context, userID, agentID string) (domain.PlanApproval, bool, error)
	// Automations keeps the automations behind /api/automations. Nil answers
	// an error for those routes.
	Automations app.AutomationBook
	// AutomationAccess resolves the person behind r with the full allow list,
	// automation and members names included, which Access strips. Nil refuses.
	AutomationAccess func(r *http.Request) (app.Access, bool)
	// PersonTimeZone is the person's own zone, else the workspace's: a new
	// automation's default. Nil answers an error when the zone is omitted.
	PersonTimeZone func(ctx context.Context, userID string) (string, error)
}

// Mount registers the task routes. guard runs first.
func (h Handler) Mount(mux *http.ServeMux, guard func(http.Handler) http.Handler) {
	wrap := func(next http.Handler) http.Handler {
		if guard == nil {
			return next
		}
		return guard(next)
	}
	mux.Handle("GET /api/tasks", wrap(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/tasks/{id}/progress", wrap(http.HandlerFunc(h.progress)))
	mux.Handle("GET /api/tasks/{id}/stream", wrap(http.HandlerFunc(h.stream)))
	mux.Handle("GET /api/tasks/{id}/share", wrap(http.HandlerFunc(h.share)))
	mux.Handle("PUT /api/tasks/{id}/share", wrap(http.HandlerFunc(h.putShare)))
	mux.Handle("GET /api/tasks/{id}", wrap(http.HandlerFunc(h.get)))
	mux.Handle("POST /api/tasks", wrap(http.HandlerFunc(h.open)))
	mux.Handle("POST /api/tasks/{id}", wrap(http.HandlerFunc(h.step)))
	mux.Handle("POST /api/tasks/{id}/end", wrap(http.HandlerFunc(h.end)))
	mux.Handle("POST /api/tasks/{id}/resume", wrap(http.HandlerFunc(h.resume)))
	mux.Handle("POST /api/tasks/{id}/editor", wrap(http.HandlerFunc(h.editor)))
	mux.Handle("POST /api/tasks/{id}/findings/{seq}/accept", wrap(http.HandlerFunc(h.acceptFinding)))
	mux.Handle("GET /api/approvals", wrap(http.HandlerFunc(h.approvals)))
	mux.Handle("POST /api/approvals/{id}/approve", wrap(http.HandlerFunc(h.approve)))
	mux.Handle("POST /api/approvals/{id}/deny", wrap(http.HandlerFunc(h.deny)))
	h.mountAutomations(mux, wrap)
}

func (h Handler) progress(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	rec, err := app.PreparingProgress(r.Context(), h.View, h.Progress, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"phase":  string(rec.Phase),
		"events": rec.Events,
	})
}

func (h Handler) list(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	if h.List == nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	tasks, err := app.ListTasks(r.Context(), h.List, access)
	if refuse(w, err) {
		return
	}
	body := make([]summaryJSON, 0, len(tasks))
	for _, task := range tasks {
		body = append(body, summaryBody(task))
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) editor(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok || !h.stepUp(w, r) {
		return
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	out, err := app.OpenEditor(r.Context(), h.View, h.Editor, h.EditorSigner, h.PublicURL, access, r.PathValue("id"), now())
	if refuse(w, err) {
		return
	}
	// Opening a code editor is sensitive and writes no row, so its event is
	// recorded here, in its own statement, before the response.
	if h.Audit != nil {
		if err := audit.Record(r.Context(), h.Audit, audit.Event{
			Action:   audit.TaskEditorOpen,
			Outcome:  audit.Success,
			TargetID: r.PathValue("id"),
		}); err != nil {
			writeError(w, http.StatusInternalServerError, "task")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"url":        out.URL,
		"token":      out.Token,
		"expires_at": out.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (h Handler) get(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	task, err := app.ViewTask(r.Context(), h.View, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, taskBody(task))
}

// acceptFinding accepts one open review finding as the task owner. The body
// is never read.
func (h Handler) acceptFinding(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok || !h.stepUp(w, r) {
		return
	}
	if h.Findings == nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	finding, err := app.AcceptFinding(r.Context(), h.Findings, access, r.PathValue("id"), r.PathValue("seq"))
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, findingBody(finding))
}

type openRequest struct {
	Goal    *string         `json:"goal"`
	Repo    string          `json:"repo"`
	Classes []string        `json:"tool_classes"`
	AutoRun json.RawMessage `json:"auto_run"`
	AgentID json.RawMessage `json:"agent_id"`
	Budget  json.RawMessage `json:"budget"`
	// ProposalID is the proposal notice the open dismisses.
	ProposalID json.RawMessage `json:"proposal_id"`
}

func (h Handler) open(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	// repo and tool_classes are optional. Either can make the task need a
	// sandbox.
	var input openRequest
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.Goal == nil {
		writeError(w, http.StatusBadRequest, "a task needs a goal")
		return
	}
	autoRun, autoErr := parseAutoRunFlag(input.AutoRun)
	if autoErr != "" {
		writeError(w, http.StatusBadRequest, autoErr)
		return
	}
	if strings.ContainsRune(*input.Goal, 0) {
		writeError(w, http.StatusBadRequest, "the task input was refused")
		return
	}
	hasAgent := hasJSONValue(input.AgentID)
	hasBudget := hasJSONValue(input.Budget)
	if !autoRun {
		if hasAgent {
			writeError(w, http.StatusBadRequest, "agent_id needs auto_run")
			return
		}
		if hasBudget {
			writeError(w, http.StatusBadRequest, "budget needs auto_run")
			return
		}
		if hasJSONValue(input.ProposalID) {
			writeError(w, http.StatusBadRequest, "proposal_id needs auto_run")
			return
		}
		task, err := app.OpenTask(r.Context(), h.Book, h.Sandboxes, access, app.Opening{
			Goal:    *input.Goal,
			Repo:    input.Repo,
			Classes: input.Classes,
		})
		if errors.Is(err, app.ErrSandbox) && task.ID != "" {
			// The task opened, then its sandbox failed and it was moved to Failed.
			body := taskJSON(task)
			body["error"] = "the task sandbox could not start"
			writeJSON(w, http.StatusServiceUnavailable, body)
			return
		}
		if refuse(w, err) {
			return
		}
		writeJSON(w, http.StatusCreated, taskJSON(task))
		return
	}
	h.openAuto(w, r, access, input)
}

func (h Handler) openAuto(w http.ResponseWriter, r *http.Request, access app.Access, input openRequest) {
	goal := strings.TrimSpace(*input.Goal)
	if goal == "" || utf8.RuneCountInString(goal) > domain.GoalRunes {
		writeError(w, http.StatusBadRequest, "the task input was refused")
		return
	}
	agentID, errMsg := parseAutoAgentID(input.AgentID)
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}
	budget, errMsg := parseAutoBudget(input.Budget)
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}
	proposalID, errMsg := parseProposalID(input.ProposalID)
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}
	openKey, errMsg := parseIdempotencyKey(r.Header.Get("Idempotency-Key"))
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}
	digest, err := app.ProposalOpenDigest(goal, agentID, budget, proposalID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	opener := h.autoOpener()
	replay, found, err := app.ReplayAutoOpen(r.Context(), opener, access, openKey, digest)
	if refuse(w, err) {
		return
	}
	if found {
		audit.NoChange(r.Context())
		writeJSON(w, http.StatusOK, taskBody(replay.Task))
		return
	}
	// Any repo needs a sandbox, so even a malformed one gets the sandbox answer.
	if input.Repo != "" {
		writeError(w, http.StatusBadRequest, "auto_run cannot use a sandbox yet")
		return
	}
	classes := make([]runtime.Class, 0, len(input.Classes))
	for _, c := range input.Classes {
		classes = append(classes, runtime.Class(c))
	}
	needs, err := runtime.NeedsSandbox(input.Repo, classes)
	if err != nil {
		refuse(w, fmt.Errorf("%w: %w", domain.ErrInput, err))
		return
	}
	if needs {
		writeError(w, http.StatusBadRequest, "auto_run cannot use a sandbox yet")
		return
	}
	// Input errors answer before step-up; only a valid open above the default budget asks for it.
	if budget > domain.DefaultBudget && !h.stepUp(w, r) {
		return
	}
	gate := app.AutoGate{Registered: h.TaskWorkerRegistered, AgentUsable: h.AgentUsable}
	res, err := app.OpenAutoChecked(r.Context(), opener, gate, access, app.AutoOpenInput{
		Goal:       goal,
		AgentID:    agentID,
		Budget:     budget,
		OpenKey:    openKey,
		OpenDigest: digest,
		ProposalID: proposalID,
	})
	if refuse(w, err) {
		return
	}
	if res.Replayed {
		audit.NoChange(r.Context())
		writeJSON(w, http.StatusOK, taskBody(res.Task))
		return
	}
	writeJSON(w, http.StatusCreated, taskBody(res.Task))
}

func (h Handler) autoOpener() app.AutoOpener {
	if h.AutoOpen != nil {
		return h.AutoOpen
	}
	opener, ok := h.Book.(app.AutoOpener)
	if !ok {
		return nil
	}
	return opener
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func parseAutoRunFlag(raw json.RawMessage) (bool, string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("false")) {
		return false, ""
	}
	if bytes.Equal(trimmed, []byte("true")) {
		return true, ""
	}
	return false, "auto_run must be a boolean"
}

func parseAutoAgentID(raw json.RawMessage) (string, string) {
	if !hasJSONValue(raw) {
		return "", "auto_run needs agent_id"
	}
	var s string
	if json.Unmarshal(bytes.TrimSpace(raw), &s) != nil {
		return "", "agent_id must be a uuid"
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "auto_run needs agent_id"
	}
	parsed, err := uuid.Parse(s)
	if err != nil {
		return "", "agent_id must be a uuid"
	}
	return parsed.String(), ""
}

func parseAutoBudget(raw json.RawMessage) (int64, string) {
	if !hasJSONValue(raw) {
		return domain.DefaultBudget, ""
	}
	val, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || val < 1 || val > domain.TemplateBudgetMax {
		return 0, "budget out of range"
	}
	return val, ""
}

// parseProposalID returns the canonical proposal id, "" when absent or null.
func parseProposalID(raw json.RawMessage) (string, string) {
	if !hasJSONValue(raw) {
		return "", ""
	}
	var s string
	if json.Unmarshal(bytes.TrimSpace(raw), &s) != nil {
		return "", "proposal_id must be a uuid"
	}
	parsed, err := uuid.Parse(s)
	if err != nil {
		return "", "proposal_id must be a uuid"
	}
	return parsed.String(), ""
}

func parseIdempotencyKey(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "auto_run needs an Idempotency-Key"
	}
	parsed, err := uuid.Parse(trimmed)
	if err != nil {
		return "", "Idempotency-Key must be a uuid"
	}
	return parsed.String(), ""
}

func (h Handler) step(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	var input struct {
		Kind string `json:"kind"`
		Body string `json:"body"`
		Turn string `json:"turn"`
		Add  *int64 `json:"add"`
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil {
		writeError(w, http.StatusBadRequest, "a task needs a kind")
		return
	}
	kind := domain.Kind(strings.TrimSpace(input.Kind))
	if kind == domain.Fund {
		if !h.stepUp(w, r) {
			return
		}
		if input.Add == nil {
			refuse(w, domain.ErrBudget)
			return
		}
		book := h.ledger()
		if book == nil {
			refuse(w, app.ErrGone)
			return
		}
		funded, err := app.FundView(r.Context(), book, h.View, access, r.PathValue("id"), *input.Add)
		if refuse(w, err) {
			return
		}
		writeJSON(w, http.StatusOK, taskBody(funded))
		return
	}
	switch kind {
	case domain.Advance, domain.Plan, domain.Fail, domain.Chat, domain.Pass:
	default:
		writeError(w, http.StatusBadRequest, "a task needs a kind")
		return
	}
	stepped, err := app.StepView(r.Context(), h.Book, h.View, h.Sandboxes, access, r.PathValue("id"), domain.Input{
		Kind: kind,
		Body: input.Body,
		Turn: input.Turn,
	})
	if refuse(w, err) {
		return
	}
	if stepped.Posted != nil {
		writeJSON(w, http.StatusCreated, eventBody(*stepped.Posted))
		return
	}
	writeJSON(w, http.StatusOK, taskBody(stepped.Task))
}

func (h Handler) end(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	book := h.endBook()
	if book == nil {
		refuse(w, app.ErrGone)
		return
	}
	task, err := app.EndTask(r.Context(), book, h.Sandboxes, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, taskBody(task))
}

func (h Handler) endBook() app.EndBook {
	if h.EndBook != nil {
		return h.EndBook
	}
	book, ok := h.Book.(app.EndBook)
	if !ok {
		return nil
	}
	return book
}

func (h Handler) resume(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	book := h.wakeBook()
	if book == nil {
		refuse(w, app.ErrGone)
		return
	}
	task, err := app.WakeTask(r.Context(), book, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, taskBody(task))
}

func (h Handler) wakeBook() app.WakeBook {
	if h.WakeBook != nil {
		return h.WakeBook
	}
	book, ok := h.Book.(app.WakeBook)
	if !ok {
		return nil
	}
	return book
}

func (h Handler) ledger() app.Ledger {
	if h.Ledger != nil {
		return h.Ledger
	}
	book, ok := h.Book.(app.Ledger)
	if !ok {
		return nil
	}
	return book
}

func (h Handler) person(w http.ResponseWriter, r *http.Request) (app.Access, bool) {
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		writeError(w, http.StatusForbidden, "needs a signed-in person")
		return app.Access{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	if h.Access == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return app.Access{}, false
	}
	access, ok := h.Access(r)
	if !ok || access.UserID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return app.Access{}, false
	}
	if access.Allow == "" {
		writeError(w, http.StatusForbidden, "unauthorized")
		return app.Access{}, false
	}
	return access, true
}

// stepUp answers 403 unless the person may make a sensitive change.
func (h Handler) stepUp(w http.ResponseWriter, r *http.Request) bool {
	if h.StepUp == nil || !h.StepUp(r) {
		writeError(w, http.StatusForbidden, "sign in again")
		return false
	}
	return true
}

func taskJSON(task app.Task) map[string]string {
	return map[string]string{
		"id":     task.ID,
		"status": string(task.Status),
		"goal":   task.Goal,
	}
}

func refuse(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var refusal domain.ShareRefusal
	if errors.As(err, &refusal) {
		writeError(w, http.StatusUnprocessableEntity, refusal.Text)
		return true
	}
	switch {
	case errors.Is(err, app.ErrSandboxUnset):
		writeError(w, http.StatusServiceUnavailable, "the task needs a sandbox and none is configured")
	case errors.Is(err, app.ErrNoTaskSandbox):
		writeError(w, http.StatusConflict, "the task holds no sandbox")
	case errors.Is(err, app.ErrSandbox):
		writeError(w, http.StatusServiceUnavailable, "the task sandbox could not start")
	case errors.Is(err, runtime.ErrUnsupported):
		writeError(w, http.StatusServiceUnavailable, "the code editor is not available on this install")
	case errors.Is(err, runtime.ErrEditor):
		writeError(w, http.StatusConflict, "the task cannot open a code editor in this status")
	case errors.Is(err, runtime.ErrRepo):
		writeError(w, http.StatusBadRequest, "the repository must be owner/name or an https URL")
	case errors.Is(err, app.ErrAccess):
		writeError(w, http.StatusForbidden, "unauthorized")
	case errors.Is(err, app.ErrApprovalOwner):
		writeError(w, http.StatusForbidden, "only the owner decides this task")
	case errors.Is(err, app.ErrGone):
		writeError(w, http.StatusNotFound, "no such task")
	case errors.Is(err, app.ErrRunnerOwned):
		writeError(w, http.StatusConflict, "the task is owned by a runner")
	case errors.Is(err, app.ErrRunnerUnavailable), errors.Is(err, app.ErrEnqueueHook):
		writeError(w, http.StatusServiceUnavailable, "task runner unavailable")
	case errors.Is(err, app.ErrBusy):
		writeError(w, http.StatusConflict, "the task is busy, try again")
	case errors.Is(err, app.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency key reused")
	case errors.Is(err, app.ErrProposalGone):
		writeError(w, http.StatusConflict, "the proposal is gone")
	case errors.Is(err, app.ErrAgentUnusable):
		writeError(w, http.StatusBadRequest, "agent not usable")
	case errors.Is(err, app.ErrPreparing):
		writeError(w, http.StatusNotFound, "no progress")
	case errors.Is(err, app.ErrNoApproval):
		writeError(w, http.StatusNotFound, "no such approval")
	case errors.Is(err, app.ErrNoFinding):
		writeError(w, http.StatusNotFound, "no such finding")
	case errors.Is(err, app.ErrFindingSettled):
		writeError(w, http.StatusConflict, "the finding is already settled")
	case errors.Is(err, domain.ErrDecided):
		writeError(w, http.StatusConflict, "the approval was already decided")
	case errors.Is(err, domain.ErrClosed):
		writeError(w, http.StatusConflict, "the task is no longer waiting")
	case errors.Is(err, domain.ErrPending):
		writeError(w, http.StatusConflict, "the task already waits for an approval")
	case errors.Is(err, domain.ErrApproval):
		writeError(w, http.StatusBadRequest, "the approval input was refused")
	case errors.Is(err, app.ErrTask), errors.Is(err, domain.ErrInput), errors.Is(err, domain.ErrGoal), errors.Is(err, domain.ErrChat), errors.Is(err, domain.ErrBudget):
		writeError(w, http.StatusBadRequest, "the task input was refused")
	case errors.Is(err, app.ErrNotRunnable), errors.Is(err, domain.ErrTerminal), errors.Is(err, domain.ErrEvidence), errors.Is(err, domain.ErrTurn), errors.Is(err, domain.ErrExhausted), errors.Is(err, domain.ErrStatus):
		writeError(w, http.StatusConflict, "the task cannot take that step")
	case errors.Is(err, editorjwt.ErrNoKey):
		writeError(w, http.StatusInternalServerError, "task")
	default:
		writeError(w, http.StatusInternalServerError, "task")
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, map[string]string{"error": text})
}
