package app

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/upmo-ai/upmo/internal/platform/trustfence"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// Automations stores a trigger and fires it into a template.
type Automations interface {
	SaveAutomation(ctx context.Context, access Access, in domain.NewAutomation) (string, error)
	FireAgent(ctx context.Context, access Access, automationID string, runner bool) (string, error)
	Fire(ctx context.Context, access Access, in FireInput) (string, bool, error)
	SetMode(ctx context.Context, access Access, automationID, mode string) error
	OwnerLeft(ctx context.Context, access Access, userID string) error
	Reassign(ctx context.Context, access Access, automationID, userID string) error
}

// FireInput is the checked data used to open a task from an automation.
type FireInput struct {
	AutomationID string
	Dedup        string
	Values       map[string]string
	SourceTask   string
	AgentID      string
	PlanApproval domain.PlanApproval
	GateErr      error
	Runner       bool
	// Manual is a person's run now: the store records automation.run for it.
	Manual bool
	// NoTripOnSlot answers a bad slot value as the caller's mistake, without
	// counting a failed fire toward the breaker.
	NoTripOnSlot bool
	// Webhook is a webhook call: the store locks the owner's live access before any replay and holds it through commit.
	Webhook bool
}

// SaveAutomation records a named trigger that points at a template. It starts off.
func SaveAutomation(ctx context.Context, book Automations, access Access, in domain.NewAutomation) (string, error) {
	if err := automationAccess(access); err != nil {
		return "", err
	}
	if _, err := uuid.Parse(in.TemplateID); err != nil {
		return "", ErrTask
	}
	var err error
	if in.Name, err = domain.AutomationName(in.Name); err != nil {
		return "", err
	}
	if in.TimeZone, err = domain.TimeZone(in.TimeZone); err != nil {
		return "", err
	}
	if in.Spec, err = domain.Trigger(in.Kind, in.Spec, in.TimeZone); err != nil {
		return "", err
	}
	return book.SaveAutomation(ctx, access, in)
}

// Fire opens one task from the template. The same dedup key returns the existing task.
func Fire(ctx context.Context, book Automations, gate AutoGate, access Access, automationID, dedup string, values map[string]string, sourceTask string) (string, bool, error) {
	in, err := fireInput(ctx, book, gate, access, automationID, dedup, values, sourceTask)
	if err != nil {
		return "", false, err
	}
	return book.Fire(ctx, access, in)
}

// FireManual is Fire for a person's run now: a bad slot value is refused
// without tripping the breaker, and the run is audited as automation.run.
func FireManual(ctx context.Context, book Automations, gate AutoGate, access Access, automationID, dedup string, values map[string]string) (string, bool, error) {
	in, err := fireInput(ctx, book, gate, access, automationID, dedup, values, "")
	if err != nil {
		return "", false, err
	}
	in.Manual, in.NoTripOnSlot = true, true
	return book.Fire(ctx, access, in)
}

func fireInput(ctx context.Context, book Automations, gate AutoGate, access Access, automationID, dedup string, values map[string]string, sourceTask string) (FireInput, error) {
	if err := automationAccess(access); err != nil {
		return FireInput{}, err
	}
	if _, err := uuid.Parse(automationID); err != nil {
		return FireInput{}, ErrTask
	}
	dedup, err := domain.DedupKey(dedup)
	if err != nil {
		return FireInput{}, err
	}
	if sourceTask != "" {
		if _, err := uuid.Parse(sourceTask); err != nil {
			return FireInput{}, ErrTask
		}
	}
	clean := make(map[string]string, len(values))
	for name, value := range values {
		clean[name] = strings.TrimSpace(trustfence.NeutralizeSlot(value))
	}
	agentID, err := book.FireAgent(ctx, access, automationID, false)
	if err != nil {
		return FireInput{}, err
	}
	in := FireInput{AutomationID: automationID, Dedup: dedup, Values: clean, SourceTask: sourceTask, AgentID: agentID}
	if agentID != "" {
		in.PlanApproval, in.GateErr = gate.Check(ctx, access.UserID, agentID)
	}
	return in, nil
}

// FireScheduled completes a durable scheduler claim through the runner pool.
func FireScheduled(ctx context.Context, book Automations, gate AutoGate, access Access, automationID, dedup string) (string, bool, error) {
	if err := automationAccess(access); err != nil {
		return "", false, err
	}
	agentID, err := book.FireAgent(ctx, access, automationID, true)
	if err != nil {
		return "", false, err
	}
	in := FireInput{AutomationID: automationID, Dedup: dedup, AgentID: agentID, Runner: true}
	if agentID != "" {
		in.PlanApproval, in.GateErr = gate.Check(ctx, access.UserID, agentID)
	}
	return book.Fire(ctx, access, in)
}

// SetMode turns an automation on or off. Only its owner turns it on, an owner who has left cannot.
func SetMode(ctx context.Context, book Automations, access Access, automationID, mode string) error {
	if err := automationAccess(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(automationID); err != nil {
		return ErrTask
	}
	if mode != domain.ModeOn && mode != domain.ModeOff {
		return domain.ErrMode
	}
	return book.SetMode(ctx, access, automationID, mode)
}

// OwnerLeft disables every automation that person owns.
func OwnerLeft(ctx context.Context, book Automations, access Access, userID string) error {
	if err := automationAccess(access); err != nil {
		return err
	}
	if _, err := uuid.Parse(userID); err != nil {
		return ErrTask
	}
	if access.UserID != userID && !holds(access.Allow, "members:manage") {
		return ErrAccess
	}
	return book.OwnerLeft(ctx, access, userID)
}

// Reassign gives the automation to another person. An admin does this after the owner leaves.
func Reassign(ctx context.Context, book Automations, access Access, automationID, userID string) error {
	if err := automationAccess(access); err != nil {
		return err
	}
	if !holds(access.Allow, "members:manage") {
		return ErrAccess
	}
	if _, err := uuid.Parse(automationID); err != nil {
		return ErrTask
	}
	if _, err := uuid.Parse(userID); err != nil {
		return ErrTask
	}
	return book.Reassign(ctx, access, automationID, userID)
}

func automationAccess(access Access) error {
	if _, err := uuid.Parse(access.UserID); err != nil || access.Allow == "" {
		return ErrAccess
	}
	return nil
}

func holds(list, name string) bool {
	for _, part := range strings.Split(list, ",") {
		if strings.TrimSpace(part) == name {
			return true
		}
	}
	return false
}

var (
	// ErrStepUp is a change that needs a fresh sign-in: switching an
	// automation on, or raising the budget of a template an automation that
	// is on runs.
	ErrStepUp = errors.New("tasks: step up")
	// ErrInactiveOwner is a reassign to a person who has not joined or is disabled.
	ErrInactiveOwner = errors.New("tasks: inactive owner")
)

// AutomationView is one automation as its reader may see it. Template is nil
// on a row a manager sees of another person: metadata only.
type AutomationView struct {
	ID          string
	OwnerUserID string
	TemplateID  string
	Name        string
	Kind        string
	Spec        string
	TimeZone    string
	Notify      string
	Mode        string
	Reason      string
	Failures    int
	Template    *domain.Template
}

// AutomationRun is one fire of an automation, with its task when the reader
// may see one.
type AutomationRun struct {
	DedupKey      string
	FiredAt       time.Time
	Outcome       string
	Reason        string
	TaskID        *string
	TaskStatus    *string
	SpentMicroUSD *int64
	TaskUpdatedAt *time.Time
}

// AutomationDraft prefills a new automation from a finished task. It writes nothing.
type AutomationDraft struct {
	Name       string
	Goal       string
	AgentID    *string
	Budget     int64
	Outline    []string
	Deliveries []string
	TimeZone   string
}

// CreateAutomationInput is a new automation. An empty TemplateID writes
// Template as a new private template in the same transaction.
type CreateAutomationInput struct {
	TemplateID string
	Name       string
	Kind       string
	Spec       string
	TimeZone   string
	Notify     string
	Template   domain.Template
}

// UpdateAutomationInput is an edit. A nil field keeps its saved value.
type UpdateAutomationInput struct {
	Name       *string
	Kind       *string
	Spec       *string
	TimeZone   *string
	Notify     *string
	Goal       *string
	AgentID    *string
	Outline    *[]string
	Deliveries *[]string
	Budget     *int64
}

// AutomationBook keeps automations for the automation routes, under row security.
type AutomationBook interface {
	Automations
	ListAutomations(ctx context.Context, access Access) ([]AutomationView, error)
	GetAutomation(ctx context.Context, access Access, id string) (AutomationView, error)
	CreateAutomation(ctx context.Context, access Access, in CreateAutomationInput) (AutomationView, error)
	UpdateAutomation(ctx context.Context, access Access, id string, in UpdateAutomationInput, stepUp StepUp) (AutomationView, error)
	SetAutomationMode(ctx context.Context, access Access, id, mode string, stepUp StepUp) (AutomationView, error)
	DeleteAutomation(ctx context.Context, access Access, id string) error
	DuplicateAutomation(ctx context.Context, access Access, id string) (AutomationView, error)
	ListAutomationRuns(ctx context.Context, access Access, id string, limit int) ([]AutomationRun, error)
	ReassignAutomation(ctx context.Context, access Access, id, userID string) (AutomationView, error)
}

// StepUp reports whether the caller's sign-in is fresh enough at the moment it
// is asked. The book asks under its locks, so a sign-in that expired in the
// wait is refused. It must not use the database: the book holds a connection.
// Nil refuses.
type StepUp func() bool

// AgentUsable reports whether a person may run an agent.
type AgentUsable func(ctx context.Context, userID, agentID string) (domain.PlanApproval, bool, error)

// MaxRunsLimit is the most fires one runs read returns.
const MaxRunsLimit = 100

// ListAutomations returns the caller's automations, or every automation for a
// manager, under row security.
func ListAutomations(ctx context.Context, book AutomationBook, access Access) ([]AutomationView, error) {
	if err := automationAccess(access); err != nil {
		return nil, err
	}
	return book.ListAutomations(ctx, access)
}

// GetAutomation returns one of the caller's own automations.
func GetAutomation(ctx context.Context, book AutomationBook, access Access, id string) (AutomationView, error) {
	id, err := automationRoute(access, id, "task:view", "automation:view")
	if err != nil {
		return AutomationView{}, err
	}
	return book.GetAutomation(ctx, access, id)
}

// CreateAutomation checks a new automation and stores it off. automation:create
// is the database's to refuse, inside the transaction that also writes the
// template.
func CreateAutomation(ctx context.Context, book AutomationBook, access Access, in CreateAutomationInput, usable AgentUsable) (AutomationView, error) {
	if err := automationAccess(access); err != nil {
		return AutomationView{}, err
	}
	if !holdsAll(access.Allow, "task:create", "task:view", "automation:view") {
		return AutomationView{}, ErrAccess
	}
	var err error
	if in.Name, err = domain.AutomationName(in.Name); err != nil {
		return AutomationView{}, err
	}
	if in.TimeZone, err = domain.TimeZone(in.TimeZone); err != nil {
		return AutomationView{}, err
	}
	if in.Spec, err = domain.TriggerHTTP(in.Kind, in.Spec, in.TimeZone); err != nil {
		return AutomationView{}, err
	}
	if in.Notify == "" {
		in.Notify = domain.NotifyEvery
	}
	if in.Notify, err = domain.Notify(in.Notify); err != nil {
		return AutomationView{}, err
	}
	if in.TemplateID != "" {
		if in.TemplateID, err = canonicalID(in.TemplateID); err != nil {
			return AutomationView{}, err
		}
		return book.CreateAutomation(ctx, access, in)
	}
	if in.Template, err = checkTemplate(in.Template); err != nil {
		return AutomationView{}, err
	}
	if err := agentUsable(ctx, usable, access, in.Template.AgentID); err != nil {
		return AutomationView{}, err
	}
	return book.CreateAutomation(ctx, access, in)
}

// UpdateAutomation checks each given field and edits one of the caller's own
// automations. The book checks the merged values under its locks.
func UpdateAutomation(ctx context.Context, book AutomationBook, access Access, id string, in UpdateAutomationInput, stepUp StepUp, usable AgentUsable) (AutomationView, error) {
	id, err := automationRoute(access, id, "task:view", "task:edit", "automation:view", "automation:edit")
	if err != nil {
		return AutomationView{}, err
	}
	if in.Name != nil {
		name, err := domain.AutomationName(*in.Name)
		if err != nil {
			return AutomationView{}, err
		}
		in.Name = &name
	}
	if in.TimeZone != nil {
		zone, err := domain.TimeZone(*in.TimeZone)
		if err != nil {
			return AutomationView{}, err
		}
		in.TimeZone = &zone
	}
	if in.Spec != nil {
		spec := strings.TrimSpace(*in.Spec)
		in.Spec = &spec
	}
	if in.Kind != nil {
		switch *in.Kind {
		case domain.KindCron, domain.KindOnce, domain.KindWebhook:
		default:
			return AutomationView{}, domain.ErrInput
		}
	}
	if in.Notify != nil {
		notify, err := domain.Notify(*in.Notify)
		if err != nil {
			return AutomationView{}, err
		}
		in.Notify = &notify
	}
	if in.Budget != nil && (*in.Budget < 1 || *in.Budget > domain.TemplateBudgetMax) {
		return AutomationView{}, domain.ErrBudget
	}
	if in.AgentID != nil {
		agent, err := canonicalID(strings.TrimSpace(*in.AgentID))
		if err != nil {
			return AutomationView{}, domain.ErrAgent
		}
		if err := agentUsable(ctx, usable, access, agent); err != nil {
			return AutomationView{}, err
		}
		in.AgentID = &agent
	}
	return book.UpdateAutomation(ctx, access, id, in, stepUp)
}

// SetAutomationMode switches one of the caller's own automations on or off.
// On needs stepUp; the book asks it after the owner check, so another person
// learns nothing.
func SetAutomationMode(ctx context.Context, book AutomationBook, access Access, id, mode string, stepUp StepUp) (AutomationView, error) {
	id, err := automationRoute(access, id, "task:view", "task:edit", "automation:view", "automation:edit")
	if err != nil {
		return AutomationView{}, err
	}
	if mode != domain.ModeOn && mode != domain.ModeOff {
		return AutomationView{}, domain.ErrInput
	}
	return book.SetAutomationMode(ctx, access, id, mode, stepUp)
}

// DeleteAutomation removes one of the caller's own automations and its fires.
// Its tasks and its template stay. It needs the delete names, not the edit names.
func DeleteAutomation(ctx context.Context, book AutomationBook, access Access, id string) error {
	id, err := automationRoute(access, id, "task:view", "task:delete", "automation:view", "automation:delete")
	if err != nil {
		return err
	}
	return book.DeleteAutomation(ctx, access, id)
}

// DuplicateAutomation copies one of the caller's own automations, with its
// template, into a new automation that starts off.
func DuplicateAutomation(ctx context.Context, book AutomationBook, access Access, id string) (AutomationView, error) {
	id, err := automationRoute(access, id, "task:create", "task:view", "automation:create", "automation:view")
	if err != nil {
		return AutomationView{}, err
	}
	return book.DuplicateAutomation(ctx, access, id)
}

// ListAutomationRuns returns the newest fires of one of the caller's own automations.
func ListAutomationRuns(ctx context.Context, book AutomationBook, access Access, id string, limit int) ([]AutomationRun, error) {
	id, err := automationRoute(access, id, "task:view", "automation:view")
	if err != nil {
		return nil, err
	}
	if limit < 1 || limit > MaxRunsLimit {
		return nil, domain.ErrInput
	}
	return book.ListAutomationRuns(ctx, access, id, limit)
}

// RunAutomation is a person's run now of one of their own automations. The
// bool is true when the dedup key already opened the task.
func RunAutomation(ctx context.Context, book AutomationBook, gate AutoGate, access Access, id, dedup string, values map[string]string) (string, bool, error) {
	id, err := automationRoute(access, id, "task:create", "task:view", "task:edit", "automation:view", "automation:edit")
	if err != nil {
		return "", false, err
	}
	return FireManual(ctx, book, gate, access, id, dedup, values)
}

// ReassignAutomation is Reassign that also returns the automation, without its
// template unless the caller is the new owner.
func ReassignAutomation(ctx context.Context, book AutomationBook, access Access, id, userID string) (AutomationView, error) {
	id, err := automationRoute(access, id, "members:manage")
	if err != nil {
		return AutomationView{}, err
	}
	if userID, err = canonicalID(userID); err != nil {
		return AutomationView{}, err
	}
	return book.ReassignAutomation(ctx, access, id, userID)
}

// DraftAutomation prefills a new automation from a Done task the caller can
// see. It writes nothing.
func DraftAutomation(ctx context.Context, view Viewer, access Access, taskID string) (AutomationDraft, error) {
	taskID, err := canonicalID(taskID)
	if err != nil {
		return AutomationDraft{}, err
	}
	task, err := ViewTask(ctx, view, access, taskID)
	if err != nil {
		return AutomationDraft{}, err
	}
	if task.Status != domain.ShownDone {
		return AutomationDraft{}, ErrNotRunnable
	}
	draft := AutomationDraft{Name: strings.TrimSpace(task.Title), Goal: task.Title, Budget: task.BudgetMicroUSD, Outline: []string{}, Deliveries: []string{}}
	if utf8.RuneCountInString(draft.Name) > domain.NameRunes {
		draft.Name = string([]rune(draft.Name)[:domain.NameRunes])
	}
	if task.AgentID != "" {
		draft.AgentID = &task.AgentID
	}
	if draft.Budget <= 0 {
		draft.Budget = domain.DefaultBudget
	}
	if task.Plan != nil {
		for _, unit := range task.Plan.Units[:min(len(task.Plan.Units), domain.TemplateOutlineCap)] {
			draft.Outline = append(draft.Outline, unit.Title)
		}
	}
	return draft, nil
}

// automationRoute checks the caller's names and returns the canonical id.
func automationRoute(access Access, id string, names ...string) (string, error) {
	if err := automationAccess(access); err != nil {
		return "", err
	}
	if !holdsAll(access.Allow, names...) {
		return "", ErrAccess
	}
	return canonicalID(id)
}

// canonicalID is the lowercase dashed form of id. uuid.Parse also takes the
// urn form, which Postgres refuses, and uppercase, which no saved id equals.
func canonicalID(id string) (string, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return "", ErrTask
	}
	return parsed.String(), nil
}

func holdsAll(list string, names ...string) bool {
	for _, name := range names {
		if !holds(list, name) {
			return false
		}
	}
	return true
}

func checkTemplate(in domain.Template) (domain.Template, error) {
	normalized, _, err := domain.Normalize(in)
	if err != nil {
		return domain.Template{}, err
	}
	if normalized.AgentID, err = canonicalID(normalized.AgentID); err != nil {
		return domain.Template{}, domain.ErrAgent
	}
	return normalized, nil
}

func agentUsable(ctx context.Context, usable AgentUsable, access Access, agentID string) error {
	if usable == nil {
		return ErrRunnerUnavailable
	}
	_, ok, err := usable(ctx, access.UserID, agentID)
	if err != nil {
		return ErrRunnerUnavailable
	}
	if !ok {
		return ErrAgentUnusable
	}
	return nil
}
