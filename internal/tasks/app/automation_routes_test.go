package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/upmo-ai/upmo/internal/tasks/domain"
)

const routeAutomationID = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"

func TestFireManualMarksTheFireManual(t *testing.T) {
	book := &fakeAutomations{}
	if _, _, err := FireManual(context.Background(), book, AutoGate{}, Access{UserID: userID, Allow: "task:create"}, routeAutomationID, "manual:1", map[string]string{"region": " EMEA "}); err != nil {
		t.Fatal(err)
	}
	if !book.input.Manual || !book.input.NoTripOnSlot || book.input.Runner || book.input.Values["region"] != "EMEA" {
		t.Fatalf("manual fire input = %#v", book.input)
	}
	if _, _, err := Fire(context.Background(), book, AutoGate{}, Access{UserID: userID, Allow: "task:create"}, routeAutomationID, "event:1", nil, ""); err != nil {
		t.Fatal(err)
	}
	if book.input.Manual || book.input.NoTripOnSlot {
		t.Fatalf("plain fire input = %#v", book.input)
	}
}

// Each route needs its own names; a caller missing exactly one is refused
// before the book is asked.
func TestAutomationRoutesNeedEveryName(t *testing.T) {
	all := "task:create,task:view,task:edit,task:delete,automation:create,automation:view,automation:edit,automation:delete"
	without := func(name string) string {
		parts := []string{}
		for _, part := range strings.Split(all, ",") {
			if part != name {
				parts = append(parts, part)
			}
		}
		return strings.Join(parts, ",")
	}
	ctx := context.Background()
	routes := []struct {
		name  string
		needs []string
		call  func(AutomationBook, Access) error
	}{
		{"get", []string{"task:view", "automation:view"}, func(b AutomationBook, a Access) error {
			_, err := GetAutomation(ctx, b, a, routeAutomationID)
			return err
		}},
		{"update", []string{"task:view", "task:edit", "automation:view", "automation:edit"}, func(b AutomationBook, a Access) error {
			name := "Renamed"
			_, err := UpdateAutomation(ctx, b, a, routeAutomationID, UpdateAutomationInput{Name: &name}, false, nil)
			return err
		}},
		{"mode", []string{"task:view", "task:edit", "automation:view", "automation:edit"}, func(b AutomationBook, a Access) error {
			_, err := SetAutomationMode(ctx, b, a, routeAutomationID, domain.ModeOff, false)
			return err
		}},
		{"delete", []string{"task:view", "task:delete", "automation:view", "automation:delete"}, func(b AutomationBook, a Access) error {
			return DeleteAutomation(ctx, b, a, routeAutomationID)
		}},
		{"duplicate", []string{"task:create", "task:view", "automation:create", "automation:view"}, func(b AutomationBook, a Access) error {
			_, err := DuplicateAutomation(ctx, b, a, routeAutomationID)
			return err
		}},
		{"reassign", []string{"members:manage"}, func(b AutomationBook, a Access) error {
			_, err := ReassignAutomation(ctx, b, a, routeAutomationID, userID)
			return err
		}},
		{"runs", []string{"task:view", "automation:view"}, func(b AutomationBook, a Access) error {
			_, err := ListAutomationRuns(ctx, b, a, routeAutomationID, 50)
			return err
		}},
	}
	for _, route := range routes {
		for _, name := range route.needs {
			book := &fakeAutomationBook{}
			if err := route.call(book, Access{UserID: userID, Allow: without(name)}); !errors.Is(err, ErrAccess) || book.calls != 0 {
				t.Errorf("%s without %s = %v with %d calls, want %v and none", route.name, name, err, book.calls, ErrAccess)
			}
		}
		book := &fakeAutomationBook{}
		if err := route.call(book, Access{UserID: userID, Allow: strings.Join(route.needs, ",")}); err != nil || book.calls != 1 {
			t.Errorf("%s with %v = %v with %d calls, want one call", route.name, route.needs, err, book.calls)
		}
	}
}

func TestDeleteAutomationNeedsNoEditName(t *testing.T) {
	book := &fakeAutomationBook{}
	if err := DeleteAutomation(context.Background(), book, Access{UserID: userID, Allow: "task:view,task:delete,automation:view,automation:delete"}, routeAutomationID); err != nil || book.calls != 1 {
		t.Fatalf("delete = %v with %d calls", err, book.calls)
	}
}

func TestCreateAutomationChecksInputBeforeTheBook(t *testing.T) {
	access := Access{UserID: userID, Allow: "task:create,task:view,automation:view"}
	usable := func(context.Context, string, string) (domain.PlanApproval, bool, error) {
		return domain.PlanApprovalRisky, true, nil
	}
	base := CreateAutomationInput{Name: "Morning digest", Kind: domain.KindCron, Spec: "0 9 * * 1-5", TimeZone: "UTC",
		Template: domain.Template{Goal: "Summarize open items", AgentID: "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa", Budget: domain.DefaultBudget}}
	for _, tc := range []struct {
		name   string
		change func(*CreateAutomationInput)
		want   error
	}{
		{"five minute cron", func(in *CreateAutomationInput) { in.Spec = "*/5 * * * *" }, domain.ErrInput},
		{"mars zone", func(in *CreateAutomationInput) { in.TimeZone = "Mars/Olympus" }, domain.ErrInput},
		{"local zone", func(in *CreateAutomationInput) { in.TimeZone = "Local" }, domain.ErrInput},
		{"event kind", func(in *CreateAutomationInput) { in.Kind = domain.KindEvent }, domain.ErrInput},
		{"channel kind", func(in *CreateAutomationInput) { in.Kind = domain.KindChannel }, domain.ErrInput},
		{"bad notify", func(in *CreateAutomationInput) { in.Notify = "never" }, domain.ErrInput},
		{"zero budget", func(in *CreateAutomationInput) { in.Template.Budget = 0 }, domain.ErrBudget},
		{"no task:create", func(*CreateAutomationInput) {}, ErrAccess},
	} {
		in := base
		tc.change(&in)
		a := access
		if tc.name == "no task:create" {
			a.Allow = "task:view,automation:view,automation:create"
		}
		book := &fakeAutomationBook{}
		if _, err := CreateAutomation(context.Background(), book, a, in, usable); !errors.Is(err, tc.want) || book.calls != 0 {
			t.Errorf("%s = %v with %d calls, want %v", tc.name, err, book.calls, tc.want)
		}
	}
	unusable := func(context.Context, string, string) (domain.PlanApproval, bool, error) { return "", false, nil }
	book := &fakeAutomationBook{}
	if _, err := CreateAutomation(context.Background(), book, access, base, unusable); !errors.Is(err, ErrAgentUnusable) || book.calls != 0 {
		t.Fatalf("unusable agent = %v with %d calls", err, book.calls)
	}
	// The automation:create name is the database's to refuse, inside the transaction.
	if _, err := CreateAutomation(context.Background(), book, access, base, usable); err != nil || book.calls != 1 || book.created.Notify != domain.NotifyEvery {
		t.Fatalf("create = %v with %d calls, notify %q", err, book.calls, book.created.Notify)
	}
}

type fakeAutomationBook struct {
	fakeAutomations
	calls   int
	created CreateAutomationInput
}

func (f *fakeAutomationBook) ListAutomations(context.Context, Access) ([]AutomationView, error) {
	f.calls++
	return nil, nil
}

func (f *fakeAutomationBook) GetAutomation(context.Context, Access, string) (AutomationView, error) {
	f.calls++
	return AutomationView{}, nil
}

func (f *fakeAutomationBook) CreateAutomation(_ context.Context, _ Access, in CreateAutomationInput) (AutomationView, error) {
	f.calls++
	f.created = in
	return AutomationView{}, nil
}

func (f *fakeAutomationBook) UpdateAutomation(context.Context, Access, string, UpdateAutomationInput, bool) (AutomationView, error) {
	f.calls++
	return AutomationView{}, nil
}

func (f *fakeAutomationBook) SetAutomationMode(context.Context, Access, string, string, bool) (AutomationView, error) {
	f.calls++
	return AutomationView{}, nil
}

func (f *fakeAutomationBook) DeleteAutomation(context.Context, Access, string) error {
	f.calls++
	return nil
}

func (f *fakeAutomationBook) DuplicateAutomation(context.Context, Access, string) (AutomationView, error) {
	f.calls++
	return AutomationView{}, nil
}

func (f *fakeAutomationBook) ListAutomationRuns(context.Context, Access, string, int) ([]AutomationRun, error) {
	f.calls++
	return nil, nil
}

func (f *fakeAutomationBook) ReassignAutomation(context.Context, Access, string, string) (AutomationView, error) {
	f.calls++
	return AutomationView{}, nil
}
