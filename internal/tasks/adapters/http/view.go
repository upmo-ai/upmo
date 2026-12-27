package httpapi

import (
	"time"

	"github.com/upmo-ai/upmo/internal/tasks/app"
	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

// summaryJSON is a task in a list, and the head of a task in full.
type summaryJSON struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Status         string  `json:"status"`
	Phase          string  `json:"phase"`
	SpentMicroUSD  int64   `json:"spent_micro_usd"`
	BudgetMicroUSD int64   `json:"budget_micro_usd"`
	UpdatedAt      string  `json:"updated_at"`
	RunnerOwned    bool    `json:"runner_owned"`
	AgentID        *string `json:"agent_id"`
	RunState       *string `json:"run_state"`
	CanControl     bool    `json:"can_control"`
	CanEdit        bool    `json:"can_edit"`
	PauseReason    *string `json:"pause_reason"`
}

// taskViewJSON is one task in full.
type taskViewJSON struct {
	summaryJSON
	Result     string           `json:"result"`
	Detail     string           `json:"detail"`
	Subtasks   []subtaskJSON    `json:"subtasks"`
	Events     []eventJSON      `json:"events"`
	Plan       *domain.TaskPlan `json:"plan"`
	PlanDigest string           `json:"plan_digest"`
	Checks     []checkJSON      `json:"checks"`
	Findings   []findingJSON    `json:"findings"`
	// WaitingReason is the only part of a pending approval every viewer gets.
	WaitingReason *string `json:"waiting_reason"`
}

// checkJSON is the latest check of one planned criterion.
type checkJSON struct {
	Unit      int    `json:"unit"`
	Criterion int    `json:"criterion"`
	Batch     int    `json:"batch"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Verdict   string `json:"verdict"`
	Code      int    `json:"code"`
	Excerpt   string `json:"excerpt"`
	Model     string `json:"model"`
	SameModel bool   `json:"same_model"`
	Stale     bool   `json:"stale"`
}

// findingJSON is one review finding. SettledBy is null unless it was accepted.
type findingJSON struct {
	Seq        int     `json:"seq"`
	Unit       int     `json:"unit"`
	Criterion  int     `json:"criterion"`
	Title      string  `json:"title"`
	Detail     string  `json:"detail"`
	Evidence   string  `json:"evidence"`
	Blocking   bool    `json:"blocking"`
	State      string  `json:"state"`
	Round      int     `json:"round"`
	SettledBy  *string `json:"settled_by"`
	PlanDigest string  `json:"plan_digest"`
}

type subtaskJSON struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

type eventJSON struct {
	ID         string `json:"id"`
	Time       string `json:"time"`
	Phase      string `json:"phase"`
	Type       string `json:"type"`
	Message    string `json:"message"`
	FromParent bool   `json:"from_parent,omitempty"`
}

func summaryBody(task app.TaskSummary) summaryJSON {
	var agentID *string
	if task.AgentID != "" {
		v := task.AgentID
		agentID = &v
	}
	var runState *string
	if task.RunState != "" {
		v := string(task.RunState)
		runState = &v
	}
	var pauseReason *string
	if task.PauseReason != "" {
		v := string(task.PauseReason)
		pauseReason = &v
	}
	return summaryJSON{
		ID:             task.ID,
		Title:          task.Title,
		Status:         string(task.Status),
		Phase:          string(task.Phase),
		SpentMicroUSD:  task.SpentMicroUSD,
		BudgetMicroUSD: task.BudgetMicroUSD,
		UpdatedAt:      task.UpdatedAt.UTC().Format(time.RFC3339Nano),
		RunnerOwned:    task.RunnerOwned,
		AgentID:        agentID,
		RunState:       runState,
		CanControl:     task.CanControl,
		CanEdit:        task.CanEdit,
		PauseReason:    pauseReason,
	}
}

func taskBody(task app.TaskView) taskViewJSON {
	body := taskViewJSON{
		summaryJSON: summaryBody(task.TaskSummary),
		Result:      task.Result,
		Detail:      task.Detail,
		Subtasks:    make([]subtaskJSON, 0, len(task.Subtasks)),
		Events:      make([]eventJSON, 0, len(task.Events)),
		Plan:        task.Plan,
		PlanDigest:  task.PlanDigest,
		Checks:      make([]checkJSON, 0, len(task.Checks)),
		Findings:    make([]findingJSON, 0, len(task.Findings)),
	}
	if task.WaitingReason != "" {
		v := task.WaitingReason
		body.WaitingReason = &v
	}
	for _, sub := range task.Subtasks {
		body.Subtasks = append(body.Subtasks, subtaskJSON{ID: sub.ID, Title: sub.Title, Status: string(sub.Status)})
	}
	for _, event := range task.Events {
		body.Events = append(body.Events, eventBody(event))
	}
	for _, check := range task.Checks {
		body.Checks = append(body.Checks, checkBody(check))
	}
	for _, finding := range task.Findings {
		body.Findings = append(body.Findings, findingBody(finding))
	}
	return body
}

func checkBody(check domain.Check) checkJSON {
	return checkJSON{
		Unit:      check.Unit,
		Criterion: check.Criterion,
		Batch:     check.Batch,
		Name:      check.Name,
		Kind:      string(check.Kind),
		Verdict:   string(check.Verdict),
		Code:      check.Code,
		Excerpt:   check.Excerpt,
		Model:     check.Model,
		SameModel: check.SameModel,
		Stale:     check.Stale,
	}
}

func findingBody(finding domain.ReviewFinding) findingJSON {
	var settledBy *string
	if finding.State == domain.FindingAccepted && finding.SettledBy != "" {
		v := finding.SettledBy
		settledBy = &v
	}
	return findingJSON{
		Seq:        finding.Seq,
		Unit:       finding.Unit,
		Criterion:  finding.Criterion,
		Title:      finding.Title,
		Detail:     finding.Detail,
		Evidence:   finding.Evidence,
		Blocking:   finding.Blocking,
		State:      string(finding.State),
		Round:      finding.Round,
		SettledBy:  settledBy,
		PlanDigest: finding.PlanDigest,
	}
}

func eventBody(event app.Event) eventJSON {
	return eventJSON{
		ID:         event.ID,
		Time:       event.Time.UTC().Format(time.RFC3339Nano),
		Phase:      string(event.Phase),
		Type:       event.Type,
		Message:    event.Message,
		FromParent: event.FromParent,
	}
}
