package domain

import (
	"reflect"
	"strings"
	"testing"
)

func house() Account {
	return Account{ID: "h", Adapter: "fake", CredentialRef: "house", PlanKind: PlanMetered, House: true}
}

func byok() Account {
	return Account{ID: "b", Adapter: "fake", CredentialRef: "customer", PlanKind: PlanMetered, House: false}
}

func TestRouteCheck(t *testing.T) {
	ok := Route{
		Name:       "memory-check",
		Capability: CapDecide,
		Decision:   DecisionYesNo,
		Links:      []Link{{Position: 1, Account: house(), Model: "small", RetryBudget: 1}},
	}
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Decision = DecisionNone
	if err := bad.Check(); err == nil {
		t.Fatal("decide without decision")
	}
	chat := Route{Name: "chat", Capability: CapChat, Links: ok.Links}
	if err := chat.Check(); err != nil {
		t.Fatal(err)
	}
	chat.Decision = DecisionYesNo
	if err := chat.Check(); err == nil {
		t.Fatal("chat with decision")
	}
}

func TestBringYourOwnKeyNeverFallsBackToHouse(t *testing.T) {
	r := Route{
		Name:       "memory-check",
		Capability: CapDecide,
		Decision:   DecisionYesNo,
		Links: []Link{
			{Position: 1, Account: byok(), Model: "small", RetryBudget: 1},
			{Position: 2, Account: house(), Model: "small", RetryBudget: 1},
		},
	}
	got, err := r.LinksFor("customer")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Account.House || got[0].Account.CredentialRef != "customer" {
		t.Fatalf("byok chain = %+v", got)
	}
	houseOnly, err := r.LinksFor("")
	if err != nil {
		t.Fatal(err)
	}
	if len(houseOnly) != 1 || !houseOnly[0].Account.House {
		t.Fatalf("house chain = %+v", houseOnly)
	}
	if _, err := r.LinksFor("other"); err == nil {
		t.Fatal("unknown ref")
	}
}

func TestLinksForUserHasTheirOwnAndTheWorkspaceAndNeverAnotherPersons(t *testing.T) {
	mine := Account{ID: "1", Adapter: "a", CredentialRef: "personal", OwnerUserID: "u1", Visibility: VisibilityPrivate}
	theirs := Account{ID: "3", Adapter: "a", CredentialRef: "other", OwnerUserID: "u2", Visibility: VisibilityPrivate}
	r := Route{Name: "chat", Capability: CapChat, Links: []Link{
		{Position: 1, Account: mine, Model: "mine"},
		{Position: 2, Account: theirs, Model: "theirs"},
		{Position: 3, Account: house(), Model: "house"},
	}}
	got, err := r.LinksForUser("u1", nil)
	if err != nil || len(got) != 2 || got[0].Model != "mine" || got[1].Model != "house" {
		t.Fatalf("own chain = %+v %v", got, err)
	}
	got, err = r.LinksForUser("u3", nil)
	if err != nil || len(got) != 1 || got[0].Model != "house" {
		t.Fatalf("house chain = %+v %v", got, err)
	}
	onlyMine := Route{Name: "chat", Capability: CapChat, Links: r.Links[:1]}
	if _, err := onlyMine.LinksForUser("u3", nil); err == nil {
		t.Fatal("another person was given a personal link")
	}
}

func TestCleanRouteValidation(t *testing.T) {
	acctA := "018f3b2c-7a10-7c4a-8e11-111111111111"
	acctB := "018f3b2c-7a10-7c4a-8e11-222222222222"

	if got, err := CleanRouteName(" my-route_1.v2 "); err != nil || got != "my-route_1.v2" {
		t.Fatalf("CleanRouteName valid = %q, %v", got, err)
	}
	for _, bad := range []string{"", "   ", "-start", "has space", "a/b"} {
		if _, err := CleanRouteName(bad); err == nil {
			t.Errorf("CleanRouteName(%q) accepted", bad)
		}
	}

	if c, d, err := CleanRouteCapability("decide", "yesno"); err != nil || c != CapDecide || d != DecisionYesNo {
		t.Fatalf("CleanRouteCapability decide = %q %q %v", c, d, err)
	}
	if _, _, err := CleanRouteCapability("decide", ""); err == nil {
		t.Fatal("decide without decision accepted")
	}
	if _, _, err := CleanRouteCapability("chat", "yesno"); err == nil {
		t.Fatal("chat with decision accepted")
	}
	if _, _, err := CleanRouteCapability("unknown", ""); err == nil {
		t.Fatal("unknown capability accepted")
	}

	if _, err := CleanRouteHops(nil); err == nil {
		t.Fatal("empty hops accepted")
	}
	tooMany := []RouteHop{
		{Position: 1, AccountID: acctA, Model: "m1", Weight: 1, Retry: 1},
		{Position: 2, AccountID: acctA, Model: "m2", Weight: 1, Retry: 1},
		{Position: 3, AccountID: acctB, Model: "m1", Weight: 1, Retry: 1},
		{Position: 4, AccountID: acctB, Model: "m2", Weight: 1, Retry: 1},
	}
	if _, err := CleanRouteHops(tooMany); err == nil {
		t.Fatal("more than MaxRouteHops accepted")
	}
	dupPos := []RouteHop{
		{Position: 1, AccountID: acctA, Model: "m1", Weight: 1, Retry: 1},
		{Position: 1, AccountID: acctB, Model: "m2", Weight: 1, Retry: 1},
	}
	if _, err := CleanRouteHops(dupPos); err == nil {
		t.Fatal("duplicate position accepted")
	}
	cycle := []RouteHop{
		{Position: 1, AccountID: acctA, Model: "m1", Weight: 1, Retry: 1},
		{Position: 2, AccountID: acctA, Model: "m1", Weight: 1, Retry: 0},
	}
	if _, err := CleanRouteHops(cycle); err == nil {
		t.Fatal("duplicate (account_id, model) cycle accepted")
	}
	hops, err := CleanRouteHops([]RouteHop{
		{Position: 3, AccountID: acctB, Model: "m2", Weight: 2, Retry: 0, RequiredCapabilities: []string{"vision", "tools", "vision"}},
		{Position: 1, AccountID: acctA, Model: "m1", Weight: 1, Retry: 1},
	})
	if err != nil {
		t.Fatalf("CleanRouteHops valid: %v", err)
	}
	if len(hops) != 2 || hops[0].Position != 1 || hops[1].Position != 3 {
		t.Fatalf("hops not sorted by position: %+v", hops)
	}
	if len(hops[1].RequiredCapabilities) != 2 || hops[1].RequiredCapabilities[0] != "tools" || hops[1].RequiredCapabilities[1] != "vision" {
		t.Fatalf("required capabilities = %v", hops[1].RequiredCapabilities)
	}
}

func TestCleanRouteHopsKeptSteps(t *testing.T) {
	const (
		acct  = "018f3b2c-7a10-7c4a-8e11-111111111111"
		linkA = "018f3b2c-7a10-7c4a-8e11-aaaaaaaaaaaa"
		linkB = "018f3b2c-7a10-7c4a-8e11-bbbbbbbbbbbb"
	)
	keep, other := "Choose steps from this route.", "A kept step takes only its position."
	for _, c := range []struct {
		name string
		in   []RouteHop
		want string
	}{
		{"not a uuid", []RouteHop{{LinkID: "not-a-uuid", Position: 1}}, keep},
		{"repeated link", []RouteHop{{LinkID: linkA, Position: 1}, {LinkID: " " + linkA + " ", Position: 2}}, keep},
		{"with an account", []RouteHop{{LinkID: linkA, Position: 1, AccountID: acct}}, other},
		{"with a model", []RouteHop{{LinkID: linkA, Position: 1, Model: "m"}}, other},
		{"with a weight", []RouteHop{{LinkID: linkA, Position: 1, Weight: 1}}, other},
		{"with a retry", []RouteHop{{LinkID: linkA, Position: 1, Retry: 1}}, other},
		{"with capabilities", []RouteHop{{LinkID: linkA, Position: 1, RequiredCapabilities: []string{}}}, other},
		{"without a position", []RouteHop{{LinkID: linkA}}, "Each hop position must be at least 1."},
	} {
		_, err := CleanRouteHops(c.in)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}

	// Two kept steps carry no pair, so they never collide with each other or
	// with a new step; the store checks the pairs once they are resolved.
	got, err := CleanRouteHops([]RouteHop{
		{LinkID: linkB, Position: 3},
		{Position: 1, AccountID: acct, Model: "m", Weight: 1, Retry: 1},
		{LinkID: strings.ToUpper(linkA), Position: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []RouteHop{
		{Position: 1, AccountID: acct, Model: "m", Weight: 1, Retry: 1},
		{LinkID: linkA, Position: 2},
		{LinkID: linkB, Position: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hops = %+v, want %+v", got, want)
	}
}
