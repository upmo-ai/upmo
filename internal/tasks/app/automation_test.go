package app

import (
	"context"
	"errors"
	"testing"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

func TestSaveAutomationRejectsAnUnknownZone(t *testing.T) {
	book := &fakeAutomations{}
	in := domain.NewAutomation{TemplateID: "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb", Name: "Morning digest", Kind: domain.KindCron, Spec: "0 9 * * *", TimeZone: "Mars/Base"}
	if _, err := SaveAutomation(context.Background(), book, Access{UserID: userID, Allow: "task:create"}, in); !errors.Is(err, domain.ErrInput) || book.saves != 0 {
		t.Fatalf("zone error = %v with %d saves", err, book.saves)
	}
}

func TestSaveAutomationRejectsAnUnknownKind(t *testing.T) {
	book := &fakeAutomations{}
	access := Access{UserID: userID, Allow: "task:create"}
	templateID := "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"
	in := domain.NewAutomation{TemplateID: templateID, Name: "Morning digest", Kind: "manual", Spec: "daily", TimeZone: "UTC"}
	if _, err := SaveAutomation(context.Background(), book, access, in); !errors.Is(err, domain.ErrInput) {
		t.Fatalf("kind error = %v", err)
	}
	if book.saves != 0 {
		t.Fatalf("saves = %d", book.saves)
	}
}

func TestFireNeutralisesSlotValues(t *testing.T) {
	book := &fakeAutomations{agentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"}
	access := Access{UserID: userID, Allow: "task:create"}
	automationID := "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"
	gate := AutoGate{Registered: func() bool { return true }, AgentUsable: func(context.Context, string, string) (domain.PlanApproval, bool, error) {
		return domain.PlanApprovalAlways, true, nil
	}}
	_, _, err := Fire(context.Background(), book, gate, access, automationID, " monday ", map[string]string{"kind": " {{no}} "}, "")
	if err != nil {
		t.Fatal(err)
	}
	if book.dedup != "monday" || book.values["kind"] != "{ {no}}" {
		t.Fatalf("dedup = %q values = %#v", book.dedup, book.values)
	}
	if book.input.AgentID != book.agentID || book.input.PlanApproval != domain.PlanApprovalAlways || book.input.GateErr != nil {
		t.Fatalf("fire input = %#v", book.input)
	}
	if _, _, err := Fire(context.Background(), book, gate, access, automationID, "  ", nil, ""); !errors.Is(err, domain.ErrInput) {
		t.Fatalf("blank key error = %v", err)
	}
	if book.fires != 1 {
		t.Fatalf("fires = %d", book.fires)
	}
}

func TestFireSkipsTheGateWithoutATemplateAgent(t *testing.T) {
	book := &fakeAutomations{}
	called := false
	gate := AutoGate{Registered: func() bool { called = true; return true }}
	_, _, err := Fire(context.Background(), book, gate, Access{UserID: userID, Allow: "task:create"}, "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb", "monday", nil, "")
	if err != nil || called || book.input.GateErr != nil {
		t.Fatalf("fire = %v gate called %t input %#v", err, called, book.input)
	}
}

func TestReassignRequiresAnAdmin(t *testing.T) {
	book := &fakeAutomations{}
	access := Access{UserID: userID, Allow: "task:edit"}
	automationID := "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"
	other := "018f3b2c-7a10-7c4a-8e11-222222222222"
	if err := Reassign(context.Background(), book, access, automationID, other); !errors.Is(err, ErrAccess) {
		t.Fatalf("reassign error = %v", err)
	}
	if book.reassigns != 0 {
		t.Fatalf("reassigns = %d", book.reassigns)
	}
}

type fakeAutomations struct {
	saves     int
	fires     int
	reassigns int
	dedup     string
	values    map[string]string
	agentID   string
	input     FireInput
}

func (f *fakeAutomations) SaveAutomation(context.Context, Access, domain.NewAutomation) (string, error) {
	f.saves++
	return "", nil
}

func (f *fakeAutomations) FireAgent(context.Context, Access, string, bool) (string, error) {
	return f.agentID, nil
}

func (f *fakeAutomations) Fire(_ context.Context, _ Access, in FireInput) (string, bool, error) {
	f.fires++
	f.dedup = in.Dedup
	f.values = in.Values
	f.input = in
	return "018f3b2c-7a10-7c4a-8e11-cccccccccccc", false, nil
}

func (f *fakeAutomations) SetMode(context.Context, Access, string, string) error { return nil }

func (f *fakeAutomations) OwnerLeft(context.Context, Access, string) error { return nil }

func (f *fakeAutomations) Reassign(context.Context, Access, string, string) error {
	f.reassigns++
	return nil
}
