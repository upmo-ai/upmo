package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/platform/audit"
	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// maxAutomationBody is the largest automation create or edit body: a full
// outline and delivery list of 200-rune lines fits.
const maxAutomationBody = 64 << 10

// nextRunsShown is how many upcoming runs an automation view lists.
const nextRunsShown = 3

// defaultRunsLimit is how many fires a runs read returns without a limit.
const defaultRunsLimit = 50

// automationJSON is one automation. Template is null on another person's
// automation, which a manager sees as metadata only. The webhook key never
// leaves the database.
type automationJSON struct {
	ID            string                  `json:"id"`
	OwnerUserID   string                  `json:"owner_user_id"`
	TemplateID    string                  `json:"template_id"`
	Name          string                  `json:"name"`
	Kind          string                  `json:"kind"`
	Spec          string                  `json:"spec"`
	TimeZone      string                  `json:"time_zone"`
	Notify        string                  `json:"notify"`
	Mode          string                  `json:"mode"`
	Reason        string                  `json:"reason"`
	Failures      int                     `json:"failures"`
	ScheduleWords string                  `json:"schedule_words"`
	NextRuns      []string                `json:"next_runs"`
	Template      *automationTemplateJSON `json:"template"`
}

type automationTemplateJSON struct {
	Goal       string   `json:"goal"`
	AgentID    string   `json:"agent_id"`
	Budget     int64    `json:"budget"`
	Outline    []string `json:"outline"`
	Deliveries []string `json:"deliveries"`
}

// createAutomationRequest is a new automation. Without template_id, goal,
// agent_id, outline, deliveries and budget make its private template. An
// omitted time_zone is the person's, an omitted notify is every and an
// omitted budget the default.
type createAutomationRequest struct {
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Spec       string   `json:"spec"`
	TimeZone   *string  `json:"time_zone"`
	Notify     string   `json:"notify"`
	TemplateID string   `json:"template_id"`
	Goal       string   `json:"goal"`
	AgentID    string   `json:"agent_id"`
	Outline    []string `json:"outline"`
	Deliveries []string `json:"deliveries"`
	Budget     *int64   `json:"budget"`
}

// updateAutomationRequest is an edit. An omitted field keeps its saved value.
type updateAutomationRequest struct {
	Name       *string   `json:"name"`
	Kind       *string   `json:"kind"`
	Spec       *string   `json:"spec"`
	TimeZone   *string   `json:"time_zone"`
	Notify     *string   `json:"notify"`
	Goal       *string   `json:"goal"`
	AgentID    *string   `json:"agent_id"`
	Outline    *[]string `json:"outline"`
	Deliveries *[]string `json:"deliveries"`
	Budget     *int64    `json:"budget"`
}

type automationModeRequest struct {
	Mode string `json:"mode"`
}

// runAutomationRequest fills the {{slots}} of the template goal.
type runAutomationRequest struct {
	Values map[string]string `json:"values"`
}

type runAutomationJSON struct {
	TaskID string `json:"task_id"`
	Reused bool   `json:"reused"`
}

type reassignAutomationRequest struct {
	OwnerUserID string `json:"owner_user_id"`
}

// automationRunJSON is one fire. The task fields are null when it opened none.
type automationRunJSON struct {
	DedupKey      string     `json:"dedup_key"`
	FiredAt       time.Time  `json:"fired_at"`
	Outcome       string     `json:"outcome"`
	Reason        string     `json:"reason"`
	TaskID        *string    `json:"task_id"`
	TaskStatus    *string    `json:"task_status"`
	SpentMicroUSD *int64     `json:"spent_micro_usd"`
	TaskUpdatedAt *time.Time `json:"task_updated_at"`
}

// automationDraftJSON prefills the create form. Its fields are the create
// request's.
type automationDraftJSON struct {
	Name       string   `json:"name"`
	Goal       string   `json:"goal"`
	AgentID    *string  `json:"agent_id"`
	Budget     int64    `json:"budget"`
	Outline    []string `json:"outline"`
	Deliveries []string `json:"deliveries"`
	TimeZone   string   `json:"time_zone"`
}

func (h Handler) mountAutomations(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	mux.Handle("GET /api/automations", wrap(http.HandlerFunc(h.listAutomations)))
	mux.Handle("POST /api/automations", wrap(http.HandlerFunc(h.createAutomation)))
	mux.Handle("GET /api/automations/{id}", wrap(http.HandlerFunc(h.getAutomation)))
	mux.Handle("PATCH /api/automations/{id}", wrap(http.HandlerFunc(h.updateAutomation)))
	mux.Handle("DELETE /api/automations/{id}", wrap(http.HandlerFunc(h.deleteAutomation)))
	mux.Handle("POST /api/automations/{id}/mode", wrap(http.HandlerFunc(h.setAutomationMode)))
	mux.Handle("POST /api/automations/{id}/run", wrap(http.HandlerFunc(h.runAutomation)))
	mux.Handle("POST /api/automations/{id}/duplicate", wrap(http.HandlerFunc(h.duplicateAutomation)))
	mux.Handle("GET /api/automations/{id}/runs", wrap(http.HandlerFunc(h.automationRuns)))
	mux.Handle("POST /api/automations/{id}/reassign", wrap(http.HandlerFunc(h.reassignAutomation)))
	mux.Handle("POST /api/tasks/{id}/automate", wrap(http.HandlerFunc(h.automateTask)))
}

// automationPerson is person with AutomationAccess, which keeps the
// automation and members names that Access strips.
func (h Handler) automationPerson(w http.ResponseWriter, r *http.Request) (app.Access, bool) {
	h.Access = h.AutomationAccess
	access, ok := h.person(w, r)
	if !ok {
		return app.Access{}, false
	}
	if h.Automations == nil {
		writeError(w, http.StatusInternalServerError, "task")
		return app.Access{}, false
	}
	return access, true
}

func (h Handler) listAutomations(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	views, err := app.ListAutomations(r.Context(), h.Automations, access)
	if refuseAutomation(w, err) {
		return
	}
	body := make([]automationJSON, 0, len(views))
	for _, view := range views {
		body = append(body, h.automationBody(view))
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) getAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	view, err := app.GetAutomation(r.Context(), h.Automations, access, r.PathValue("id"))
	if refuseAutomation(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, h.automationBody(view))
}

func (h Handler) createAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	var in createAutomationRequest
	if !decodeAutomation(w, r, &in) {
		return
	}
	var zone string
	if in.TimeZone != nil {
		zone = *in.TimeZone
	} else {
		if h.PersonTimeZone == nil {
			writeError(w, http.StatusInternalServerError, "task")
			return
		}
		var err error
		if zone, err = h.PersonTimeZone(r.Context(), access.UserID); err != nil {
			writeError(w, http.StatusInternalServerError, "task")
			return
		}
	}
	budget := domain.DefaultBudget
	if in.Budget != nil {
		budget = *in.Budget
	}
	view, err := app.CreateAutomation(r.Context(), h.Automations, access, app.CreateAutomationInput{
		TemplateID: in.TemplateID,
		Name:       in.Name,
		Kind:       in.Kind,
		Spec:       in.Spec,
		TimeZone:   zone,
		Notify:     in.Notify,
		Template:   domain.Template{Goal: in.Goal, AgentID: in.AgentID, Outline: in.Outline, Deliveries: in.Deliveries, Budget: budget},
	}, h.AgentUsable)
	if refuseAutomation(w, err) {
		return
	}
	writeJSON(w, http.StatusCreated, h.automationBody(view))
}

func (h Handler) updateAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	var in updateAutomationRequest
	if !decodeAutomation(w, r, &in) {
		return
	}
	// The store asks it only for a budget raise on a template that runs on.
	var stepUp app.StepUp
	if in.Budget != nil {
		stepUp = h.lockedStepUp(r)
	}
	view, err := app.UpdateAutomation(r.Context(), h.Automations, access, r.PathValue("id"), app.UpdateAutomationInput{
		Name:       in.Name,
		Kind:       in.Kind,
		Spec:       in.Spec,
		TimeZone:   in.TimeZone,
		Notify:     in.Notify,
		Goal:       in.Goal,
		AgentID:    in.AgentID,
		Outline:    in.Outline,
		Deliveries: in.Deliveries,
		Budget:     in.Budget,
	}, stepUp, h.AgentUsable)
	if refuseAutomation(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, h.automationBody(view))
}

// lockedStepUp returns the step-up check a store makes under its locks. The
// passkeys are read here, before the store takes a connection: reading them
// under a lock would need a second one, and enough waiting requests would then
// hold the whole pool. Only the age of the sign-in is left to check there.
func (h Handler) lockedStepUp(r *http.Request) app.StepUp {
	if h.Fresh == nil || h.StepUp == nil || !h.StepUp(r) {
		return nil
	}
	return func() bool { return h.Fresh(r) }
}

func (h Handler) deleteAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	if refuseAutomation(w, app.DeleteAutomation(r.Context(), h.Automations, access, r.PathValue("id"))) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h Handler) setAutomationMode(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	var in automationModeRequest
	if !decodeAutomation(w, r, &in) {
		return
	}
	// The store asks it after the owner check, and only to switch on.
	var stepUp app.StepUp
	if in.Mode == domain.ModeOn {
		stepUp = h.lockedStepUp(r)
	}
	view, err := app.SetAutomationMode(r.Context(), h.Automations, access, r.PathValue("id"), in.Mode, stepUp)
	if refuseAutomation(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, h.automationBody(view))
}

// runAutomation opens a task now. The body is optional. An Idempotency-Key
// makes a repeat answer the task the first call opened.
func (h Handler) runAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	var in runAutomationRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAutomationBody)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "the automation input was refused")
		return
	}
	key := uuid.Must(uuid.NewV7()).String()
	if raw := r.Header.Get("Idempotency-Key"); raw != "" {
		var errMsg string
		if key, errMsg = parseIdempotencyKey(raw); errMsg != "" {
			writeError(w, http.StatusBadRequest, errMsg)
			return
		}
	}
	gate := app.AutoGate{Registered: h.TaskWorkerRegistered, AgentUsable: h.AgentUsable}
	taskID, reused, err := app.RunAutomation(r.Context(), h.Automations, gate, access, r.PathValue("id"), "manual:"+key, in.Values)
	if refuseAutomation(w, err) {
		return
	}
	status := http.StatusCreated
	if reused {
		audit.NoChange(r.Context())
		status = http.StatusOK
	}
	writeJSON(w, status, runAutomationJSON{TaskID: taskID, Reused: reused})
}

func (h Handler) duplicateAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	view, err := app.DuplicateAutomation(r.Context(), h.Automations, access, r.PathValue("id"))
	if refuseAutomation(w, err) {
		return
	}
	writeJSON(w, http.StatusCreated, h.automationBody(view))
}

func (h Handler) automationRuns(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	limit := defaultRunsLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		if limit, err = strconv.Atoi(raw); err != nil {
			writeError(w, http.StatusBadRequest, "the automation input was refused")
			return
		}
	}
	runs, err := app.ListAutomationRuns(r.Context(), h.Automations, access, r.PathValue("id"), limit)
	if refuseAutomation(w, err) {
		return
	}
	body := make([]automationRunJSON, 0, len(runs))
	for _, run := range runs {
		run.FiredAt = run.FiredAt.UTC()
		if run.TaskUpdatedAt != nil {
			*run.TaskUpdatedAt = run.TaskUpdatedAt.UTC()
		}
		body = append(body, automationRunJSON(run))
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) reassignAutomation(w http.ResponseWriter, r *http.Request) {
	access, ok := h.automationPerson(w, r)
	if !ok {
		return
	}
	var in reassignAutomationRequest
	if !decodeAutomation(w, r, &in) {
		return
	}
	view, err := app.ReassignAutomation(r.Context(), h.Automations, access, r.PathValue("id"), in.OwnerUserID)
	if refuseAutomation(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, h.automationBody(view))
}

// automateTask answers a new automation prefilled from a Done task. It reads
// the task with the task access, shares included, and writes nothing.
func (h Handler) automateTask(w http.ResponseWriter, r *http.Request) {
	access, ok := h.person(w, r)
	if !ok {
		return
	}
	draft, err := app.DraftAutomation(r.Context(), h.View, access, r.PathValue("id"))
	if refuse(w, err) {
		return
	}
	if h.PersonTimeZone == nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	if draft.TimeZone, err = h.PersonTimeZone(r.Context(), access.UserID); err != nil {
		writeError(w, http.StatusInternalServerError, "task")
		return
	}
	writeJSON(w, http.StatusOK, automationDraftJSON(draft))
}

func decodeAutomation(w http.ResponseWriter, r *http.Request, into any) bool {
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAutomationBody)).Decode(into) != nil {
		writeError(w, http.StatusBadRequest, "the automation input was refused")
		return false
	}
	return true
}

func (h Handler) automationBody(view app.AutomationView) automationJSON {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	words, runs := scheduleOf(view, now())
	body := automationJSON{
		ID:            view.ID,
		OwnerUserID:   view.OwnerUserID,
		TemplateID:    view.TemplateID,
		Name:          view.Name,
		Kind:          view.Kind,
		Spec:          view.Spec,
		TimeZone:      view.TimeZone,
		Notify:        view.Notify,
		Mode:          view.Mode,
		Reason:        view.Reason,
		Failures:      view.Failures,
		ScheduleWords: words,
		NextRuns:      runs,
	}
	if t := view.Template; t != nil {
		body.Template = &automationTemplateJSON{Goal: t.Goal, AgentID: t.AgentID, Budget: t.Budget, Outline: nonNil(t.Outline), Deliveries: nonNil(t.Deliveries)}
	}
	return body
}

// scheduleOf words a cron or once schedule and lists its next runs in the
// automation's zone. A webhook, and any kind with no schedule, has neither.
func scheduleOf(view app.AutomationView, now time.Time) (string, []string) {
	runs := []string{}
	schedule, err := domain.ParseSchedule(view.Kind, view.Spec, view.TimeZone)
	if err != nil {
		return "", runs
	}
	at := now
	for len(runs) < nextRunsShown {
		next, ok := schedule.Next(at)
		if !ok {
			break
		}
		runs = append(runs, next.In(schedule.Location).Format(time.RFC3339))
		at = next
	}
	return schedule.Words(), runs
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// refuseAutomation answers the automation errors, then the task ones.
func refuseAutomation(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	// The one outcome a run now stores without a task is the daily limit.
	var notOpened domain.NotOpened
	switch {
	case errors.As(err, &notOpened):
		writeError(w, http.StatusTooManyRequests, "the automation reached its daily limit")
	case errors.Is(err, app.ErrBusy):
		writeError(w, http.StatusConflict, "the automation is busy, try again")
	case errors.Is(err, app.ErrGone):
		writeError(w, http.StatusNotFound, "no such automation")
	case errors.Is(err, app.ErrStepUp):
		writeError(w, http.StatusForbidden, "sign in again")
	case errors.Is(err, app.ErrInactiveOwner):
		writeError(w, http.StatusBadRequest, "the new owner is not an active member")
	case errors.Is(err, domain.ErrOnLimit):
		writeError(w, http.StatusConflict, "too many automations are on")
	case errors.Is(err, domain.ErrMode):
		writeError(w, http.StatusConflict, "the automation cannot do that now")
	case errors.Is(err, domain.ErrInput), errors.Is(err, domain.ErrGoal), errors.Is(err, domain.ErrSlot),
		errors.Is(err, domain.ErrOutline), errors.Is(err, domain.ErrDelivery), errors.Is(err, domain.ErrAgent),
		errors.Is(err, domain.ErrBudget), errors.Is(err, app.ErrTask):
		writeError(w, http.StatusBadRequest, "the automation input was refused")
	default:
		return refuse(w, err)
	}
	return true
}
