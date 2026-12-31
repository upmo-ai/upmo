package domain

import (
	"errors"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode/utf8"
)

const (
	KindCron        = "cron"
	KindOnce        = "once"
	KindEvent       = "event"
	KindWebhook     = "webhook"
	KindChannel     = "channel"
	ModeOn          = "on"
	ModeOff         = "off"
	ReasonBreaker   = "breaker"
	ReasonOwnerLeft = "owner_left"
	ReasonBudget    = "budget"
	// ReasonDailyLimit is the reason of a fire refused at MaxFiresPerDay.
	ReasonDailyLimit   = "daily_limit"
	ReasonMissed       = "missed"
	ReasonPreviousOpen = "previous_open"
	ReasonDisabled     = "disabled"
	// ReasonRescheduled is a pending claim an edit of the schedule ended.
	ReasonRescheduled = "rescheduled"
	NotifyEvery       = "every"
	NotifyReport      = "report"
	NotifyFailures    = "failures"
	OutcomeOpened     = "opened"
	OutcomeSkipped    = "skipped"
	OutcomeRefused    = "refused"
	OutcomePending    = "pending"
	// BreakerLimit is the number of failed fires that turns an automation off.
	BreakerLimit = 3
	// SpecRunes is the longest trigger spec or dedup key.
	SpecRunes = 200
	// NameRunes is the longest automation name.
	NameRunes = 80
	// ZoneRunes is the longest time zone name.
	ZoneRunes = 64
	// MaxOn is how many automations one person may have switched on.
	MaxOn = 20
	// MaxFiresPerDay is how many fires of one automation may open a task in 24 hours.
	MaxFiresPerDay = 100
)

var (
	// ErrMode is an automation that is off, or a mode the caller cannot set.
	ErrMode = errors.New("tasks: mode")
	// ErrSelf is a fire whose source task was opened by the same automation.
	ErrSelf = errors.New("tasks: self")
	// ErrOnLimit is a switch-on while the owner already has MaxOn automations on.
	ErrOnLimit = errors.New("tasks: on limit")
)

// NewAutomation is what a person gives to save an automation.
type NewAutomation struct {
	TemplateID string
	Name       string
	Kind       string
	Spec       string
	TimeZone   string
}

// NotOpened is a fire that was stored but opened no task.
type NotOpened struct {
	Outcome string
	Reason  string
}

func (e NotOpened) Error() string { return "tasks: fire " + e.Outcome + ": " + e.Reason }

// AutomationName trims a name and checks its length.
func AutomationName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > NameRunes || strings.ContainsRune(name, 0) {
		return "", ErrInput
	}
	return name, nil
}

// TimeZone trims an IANA zone name and checks that it is known.
func TimeZone(zone string) (string, error) {
	zone = strings.TrimSpace(zone)
	if zone == "" || zone == "Local" || utf8.RuneCountInString(zone) > ZoneRunes {
		return "", ErrInput
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return "", ErrInput
	}
	return zone, nil
}

// Trigger checks a trigger kind and returns the trimmed spec.
func Trigger(kind, spec, zone string) (string, error) {
	switch kind {
	case KindCron, KindOnce, KindEvent, KindWebhook, KindChannel:
	default:
		return "", ErrInput
	}
	spec = strings.TrimSpace(spec)
	if spec == "" || utf8.RuneCountInString(spec) > SpecRunes || strings.ContainsRune(spec, 0) {
		return "", ErrInput
	}
	if kind == KindCron || kind == KindOnce {
		if _, err := ParseSchedule(kind, spec, zone); err != nil {
			return "", err
		}
	}
	return spec, nil
}

// TriggerHTTP is Trigger for the kinds a person may pick over HTTP: event and
// channel belong to Connectors.
func TriggerHTTP(kind, spec, zone string) (string, error) {
	switch kind {
	case KindCron, KindOnce, KindWebhook:
		return Trigger(kind, spec, zone)
	default:
		return "", ErrInput
	}
}

// Notify trims and checks when an automation tells its owner about a run.
func Notify(notify string) (string, error) {
	switch notify = strings.TrimSpace(notify); notify {
	case NotifyEvery, NotifyReport, NotifyFailures:
		return notify, nil
	default:
		return "", ErrInput
	}
}

// DedupKey trims the key that makes one fire distinct.
func DedupKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" || utf8.RuneCountInString(key) > SpecRunes {
		return "", ErrInput
	}
	return key, nil
}

// Fill replaces each slot in the goal. Every slot needs a value.
// The result must still fit in a task goal and must not contain a slot.
func Fill(goal string, values map[string]string) (string, error) {
	goal = strings.TrimSpace(goal)
	names, err := templateSlots(goal)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		value := strings.TrimSpace(values[name])
		if value == "" || utf8.RuneCountInString(value) > SpecRunes || strings.Contains(value, "{{") || strings.ContainsRune(value, 0) {
			return "", ErrSlot
		}
		goal = strings.ReplaceAll(goal, "{{"+name+"}}", value)
	}
	if strings.Contains(goal, "{{") {
		return "", ErrSlot
	}
	if goal == "" || utf8.RuneCountInString(goal) > GoalRunes {
		return "", ErrGoal
	}
	return goal, nil
}
