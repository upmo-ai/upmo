package app

import (
	"context"
	"strings"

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
	if err := automationAccess(access); err != nil {
		return "", false, err
	}
	if _, err := uuid.Parse(automationID); err != nil {
		return "", false, ErrTask
	}
	dedup, err := domain.DedupKey(dedup)
	if err != nil {
		return "", false, err
	}
	if sourceTask != "" {
		if _, err := uuid.Parse(sourceTask); err != nil {
			return "", false, ErrTask
		}
	}
	clean := make(map[string]string, len(values))
	for name, value := range values {
		clean[name] = strings.TrimSpace(trustfence.NeutralizeSlot(value))
	}
	agentID, err := book.FireAgent(ctx, access, automationID, false)
	if err != nil {
		return "", false, err
	}
	in := FireInput{AutomationID: automationID, Dedup: dedup, Values: clean, SourceTask: sourceTask, AgentID: agentID}
	if agentID != "" {
		in.PlanApproval, in.GateErr = gate.Check(ctx, access.UserID, agentID)
	}
	return book.Fire(ctx, access, in)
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
