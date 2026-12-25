package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/upmo-ai/upmo/internal/gateway/domain"
)

type memAccounts struct {
	list  []domain.Provider
	err   error
	calls int
	teams [][]string
}

func (m *memAccounts) ChatAccounts(_ context.Context, _ string, teams []string) ([]domain.Provider, error) {
	m.calls++
	m.teams = append(m.teams, teams)
	return m.list, m.err
}

type missRoutes struct {
	calls int
	err   error
}

func (m *missRoutes) ByName(_ context.Context, name string) (domain.Route, error) {
	m.calls++
	if m.err != nil {
		return domain.Route{}, m.err
	}
	return domain.Route{}, domain.WithRouteError(domain.ErrNoRoute, fmt.Sprintf("gateway: no route %q", name))
}

type countPins struct {
	memPins
	calls int
}

func (p *countPins) PinAccount(ctx context.Context, user string, teams []string, id, model string) (domain.Account, bool, error) {
	p.calls++
	return p.memPins.PinAccount(ctx, user, teams, id, model)
}

func (p *countPins) PinProvider(ctx context.Context, user string, teams []string, provider, model string) (domain.Account, bool, error) {
	p.calls++
	return p.memPins.PinProvider(ctx, user, teams, provider, model)
}

type refuseLimits struct{}

func (refuseLimits) Reserve(context.Context, ReserveRequest) (Reservation, error) {
	return Reservation{}, domain.LimitReached{Kind: domain.LimitPerson}
}

func (refuseLimits) Settle(context.Context, Reservation, domain.Entry) error { return nil }
func (refuseLimits) Release(context.Context, Reservation) error              { return nil }

type implicitStatus struct {
	ref   string
	class domain.FailureClass
}

func (s *implicitStatus) Note(ref string, class domain.FailureClass, _ time.Time) {
	s.ref, s.class = ref, class
}

func implicitPerson() domain.Principal {
	return domain.Principal{User: "u1", Source: domain.SourceChat}
}

func implicitProvider(id, visibility string, models ...string) domain.Provider {
	return domain.Provider{
		ID: id, Adapter: id, CredentialRef: id, Models: models,
		Status: domain.StatusConnected, OwnerUserID: "u1", PlanKind: domain.PlanLocal,
		Share: domain.Share{Visibility: visibility},
	}
}

// implicitDispatch wires the account list and one successful adapter per supplied account.
func implicitDispatch(accounts ...domain.Provider) (Dispatch, *memAccounts, *memLedger) {
	list, ledger := &memAccounts{list: accounts}, &memLedger{}
	secrets := map[string]string{}
	d := Dispatch{
		Routes: &missRoutes{}, Accounts: list, Ledger: ledger,
		Secrets: memSecrets{secrets}, Stream: map[string]StreamChatter{},
	}
	for _, p := range accounts {
		secrets[p.CredentialRef] = "test-key"
		d.Stream[p.Adapter] = &scriptStream{reply: p.ID}
	}
	return d, list, ledger
}

func callImplicit(t *testing.T, d Dispatch, who domain.Principal, pin domain.Pin) *recordingSink {
	t.Helper()
	sink := &recordingSink{}
	if err := d.ChatStreamDefault(t.Context(), "chat", "", who, streamInput(), pin, 0, sink); err != nil {
		t.Fatal(err)
	}
	return sink
}

func requireImplicitModel(t *testing.T, sink *recordingSink, model string) {
	t.Helper()
	if sink.done == nil || sink.done.Model != model || sink.fail != nil {
		t.Fatalf("want model %q, got done=%+v fail=%+v", model, sink.done, sink.fail)
	}
}

func TestChatStreamDefaultOnlyOnTheDefaultForAPerson(t *testing.T) {
	d, accounts, ledger := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "own-1"))
	who := implicitPerson()
	if err := d.ChatStreamPinned(t.Context(), "chat", "", who, streamInput(), domain.Pin{}, 0, &recordingSink{}); !errors.Is(err, domain.ErrNoRoute) || accounts.calls != 0 {
		t.Fatalf("explicit route: err=%v account lookups=%d", err, accounts.calls)
	}
	requireImplicitModel(t, callImplicit(t, d, who, domain.Pin{}), "own-1")
	if accounts.calls != 1 || len(ledger.rows) != 1 || ledger.rows[0].AccountID != "own" {
		t.Fatalf("account lookups=%d ledger=%+v", accounts.calls, ledger.rows)
	}
	task := who
	task.Source, task.SourceID, task.ClaimToken = domain.SourceTask, "t1", "c1"
	requireImplicitModel(t, callImplicit(t, d, task, domain.Pin{}), "own-1")
	if accounts.calls != 2 || len(ledger.rows) != 2 || ledger.rows[1].AccountID != "own" {
		t.Fatalf("task: account lookups=%d ledger=%+v", accounts.calls, ledger.rows)
	}
}

func TestChatStreamDefaultNeverServesASystemCallerOrAKey(t *testing.T) {
	d, accounts, ledger := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "own-1"))
	for _, tc := range []struct {
		who domain.Principal
		ref string
	}{
		{who: domain.Principal{Source: domain.SourceSystem}},
		{who: domain.Principal{Source: domain.SourceChat}},
		{who: implicitPerson(), ref: "byok"},
		{who: domain.Principal{Source: domain.SourceTask, SourceID: "t1", ClaimToken: "c1"}},
		{who: domain.Principal{User: "u1", Source: domain.SourceTask, SourceID: "t1", ClaimToken: "c1"}, ref: "byok"},
		{who: domain.Principal{User: "u1", Source: domain.SourceAutomation}},
	} {
		err := d.ChatStreamDefault(t.Context(), "chat", tc.ref, tc.who, streamInput(), domain.Pin{}, 0, &recordingSink{})
		if !errors.Is(err, domain.ErrNoRoute) || accounts.calls != 0 || len(ledger.rows) != 0 {
			t.Fatalf("caller=%+v ref=%q: err=%v lookups=%d ledger=%+v", tc.who, tc.ref, err, accounts.calls, ledger.rows)
		}
	}
}

func TestChatStreamDefaultARealRouteWins(t *testing.T) {
	d, accounts, ledger := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "own-1"))
	route := domain.Route{Name: "chat", Capability: domain.CapChat, Links: []domain.Link{{
		Position: 1, Model: "stored", Account: domain.Account{ID: "house", House: true, Adapter: "own", CredentialRef: "own"},
	}}}
	d.Routes = memRoutes{route}
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), domain.Pin{}), "stored")
	route.Links[0].Account = domain.Account{ID: "foreign", OwnerUserID: "u2", Visibility: domain.VisibilityPrivate}
	err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), streamInput(), domain.Pin{}, 0, &recordingSink{})
	if !errors.Is(err, domain.ErrNoLink) {
		t.Fatalf("stored route with no reachable link: %v", err)
	}
	dbDown := errors.New("db down")
	d.Routes = &missRoutes{err: dbDown}
	err = d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), streamInput(), domain.Pin{}, 0, &recordingSink{})
	if !errors.Is(err, dbDown) || accounts.calls != 0 || len(ledger.rows) != 1 {
		t.Fatalf("failed lookup: err=%v account lookups=%d ledger=%+v", err, accounts.calls, ledger.rows)
	}
}

func TestChatStreamDefaultSendsTheNarrowedTeamsToTheStore(t *testing.T) {
	t1 := implicitProvider("first-team", domain.VisibilityTeam, "t1-model")
	t2 := implicitProvider("other-team", domain.VisibilityTeam, "t2-model")
	t1.Share.TeamIDs, t2.Share.TeamIDs = []string{"t1"}, []string{"t2"}
	d, accounts, _ := implicitDispatch(t2, t1)
	d.Teams = &memTeams{ids: []string{"t1", "t2"}}
	who := implicitPerson()
	who.TeamID = "t1"
	requireImplicitModel(t, callImplicit(t, d, who, domain.Pin{}), "t1-model")
	if !reflect.DeepEqual(accounts.teams, [][]string{{"t1"}}) || d.Stream[t2.Adapter].(*scriptStream).calls != 0 {
		t.Fatalf("teams=%v other team calls=%d", accounts.teams, d.Stream[t2.Adapter].(*scriptStream).calls)
	}
}

func TestChatStreamDefaultDropsAnotherPersonsAccountTheStoreReturned(t *testing.T) {
	foreign := implicitProvider("foreign", domain.VisibilityPrivate, "foreign-model")
	foreign.OwnerUserID = "u2"
	d, _, ledger := implicitDispatch(foreign, implicitProvider("own", domain.VisibilityPrivate, "own-1"))
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), domain.Pin{}), "own-1")
	if d.Stream["foreign"].(*scriptStream).calls != 0 || len(ledger.rows) != 1 || ledger.rows[0].AccountID != "own" {
		t.Fatalf("foreign calls=%d ledger=%+v", d.Stream["foreign"].(*scriptStream).calls, ledger.rows)
	}
}

func TestChatStreamDefaultBooksTheTeamItWasReachedThrough(t *testing.T) {
	team := implicitProvider("team", domain.VisibilityTeam, "team-model")
	team.Share.TeamIDs = []string{"t1", "t2"}
	d, _, ledger := implicitDispatch(team, implicitProvider("workspace", domain.VisibilityEveryone, "ws-1"))
	d.Teams = &memTeams{ids: []string{"t1", "t2"}}
	who := implicitPerson()
	who.TeamID = "t1"
	requireImplicitModel(t, callImplicit(t, d, who, domain.Pin{}), "team-model")
	if len(ledger.rows) != 1 || ledger.rows[0].OwnerTeamID != "t1" {
		t.Fatalf("ledger=%+v", ledger.rows)
	}
}

func implicitGates(now time.Time, cooling ...string) *Gates {
	g := &Gates{now: func() time.Time { return now }, m: map[string]domain.Gate{}}
	for _, ref := range cooling {
		g.m[ref] = domain.Gate{Until: now.Add(time.Second)}
	}
	return g
}

func TestChatStreamDefaultCallsAnOfflineAccountAfterItsCooldown(t *testing.T) {
	own := implicitProvider("own", domain.VisibilityPrivate, "own-1")
	own.Status = domain.StatusOffline
	d, _, _ := implicitDispatch(own)
	expires := time.Unix(100, 0)
	d.Gates = implicitGates(expires.Add(time.Second))
	d.Gates.m[own.CredentialRef] = domain.Gate{Until: expires}
	status := &implicitStatus{class: domain.ClassTransient}
	d.Status = status
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), domain.Pin{}), "own-1")
	if status.ref != own.CredentialRef || status.class != domain.ClassOK || ClassStatus(status.class) != domain.StatusConnected {
		t.Fatalf("status=%+v", status)
	}
}

func TestChatStreamDefaultSkipsCoolingAndMissingAdapterLinks(t *testing.T) {
	d, _, ledger := implicitDispatch(
		implicitProvider("own", domain.VisibilityPrivate, "own-1"),
		implicitProvider("missing", domain.VisibilityEveryone, "missing-1"),
		implicitProvider("workspace", domain.VisibilityEveryone, "ws-1"),
	)
	d.Gates = implicitGates(time.Unix(100, 0), "own")
	delete(d.Stream, "missing")
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), domain.Pin{}), "ws-1")
	if d.Stream["own"].(*scriptStream).calls != 0 || len(ledger.rows) != 1 || ledger.rows[0].AccountID != "workspace" {
		t.Fatalf("own calls=%d ledger=%+v", d.Stream["own"].(*scriptStream).calls, ledger.rows)
	}
}

func implicitPin(d *Dispatch, adapter string) domain.Pin {
	d.Pins = memPins{accounts: map[string]domain.Account{sharedPinID: {
		ID: sharedPinID, Adapter: adapter, CredentialRef: "pin", Visibility: domain.VisibilityEveryone, PlanKind: domain.PlanLocal,
	}}}
	d.Secrets.(memSecrets).v["pin"] = "test-key"
	return domain.Pin{AccountID: sharedPinID, Model: "pinned"}
}

func TestChatStreamDefaultPinNoticeNamesTheModelThatIsCalled(t *testing.T) {
	d, _, ledger := implicitDispatch(
		implicitProvider("own", domain.VisibilityPrivate, "own-1"),
		implicitProvider("workspace", domain.VisibilityEveryone, "ws-1"),
	)
	d.Gates = implicitGates(time.Unix(100, 0), "own")
	pin := implicitPin(&d, "missing")
	sink := callImplicit(t, d, implicitPerson(), pin)
	requireImplicitModel(t, sink, "ws-1")
	want := StreamNotice{FailedModel: pin.Model, Class: domain.ClassModelAccess, NextModel: "ws-1"}
	if len(sink.notices) != 1 || sink.notices[0] != want || len(ledger.rows) != 1 {
		t.Fatalf("notices=%+v ledger=%+v", sink.notices, ledger.rows)
	}
}

func TestPinWithoutVisionFallsBackWithNotice(t *testing.T) {
	d, _, ledger := implicitDispatch(
		implicitProvider("own", domain.VisibilityPrivate, "own-text"),
		implicitProvider("workspace", domain.VisibilityEveryone, "vision"),
	)
	d.Prices = inputPrices{inputs: map[string][]string{
		"pinned":   {domain.InputText},
		"own-text": {domain.InputText},
		"vision":   {domain.InputText, domain.InputImage},
	}}
	pin := implicitPin(&d, "own")
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	if err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), in, pin, 0, sink); err != nil {
		t.Fatalf("ChatStreamDefault = %v", err)
	}
	requireImplicitModel(t, sink, "vision")
	want := StreamNotice{FailedModel: "pinned", Class: domain.ClassModelAccess, NextModel: "vision"}
	if len(sink.notices) != 1 || sink.notices[0] != want || d.Stream["own"].(*scriptStream).calls != 0 || len(ledger.rows) != 1 {
		t.Fatalf("notices=%+v own=%d ledger=%+v", sink.notices, d.Stream["own"].(*scriptStream).calls, ledger.rows)
	}
}

func TestPinWithoutVisionFallsBackWithNoticeWhenFirstVisionIsCooling(t *testing.T) {
	d, _, _ := implicitDispatch(
		implicitProvider("own", domain.VisibilityPrivate, "own-text"),
		implicitProvider("vision-one", domain.VisibilityEveryone, "vision-one"),
		implicitProvider("vision-two", domain.VisibilityEveryone, "vision-two"),
	)
	d.Gates = implicitGates(time.Unix(100, 0), "vision-one")
	d.Prices = inputPrices{inputs: map[string][]string{
		"pinned": {domain.InputText}, "own-text": {domain.InputText},
		"vision-one": {domain.InputText, domain.InputImage}, "vision-two": {domain.InputText, domain.InputImage},
	}}
	pin := implicitPin(&d, "own")
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	if err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), in, pin, 0, sink); err != nil {
		t.Fatalf("ChatStreamDefault = %v", err)
	}
	requireImplicitModel(t, sink, "vision-two")
	want := StreamNotice{FailedModel: "pinned", Class: domain.ClassModelAccess, NextModel: "vision-two"}
	if len(sink.notices) != 1 || sink.notices[0] != want {
		t.Fatalf("notices=%+v, want %+v", sink.notices, want)
	}
}

func TestImplicitPinWithoutVisionKeepsTheCaps(t *testing.T) {
	d, own, workspace := implicitCapDispatch()
	inputs := map[string][]string{"pinned": {domain.InputText}, "ws-1": {domain.InputText, domain.InputImage}}
	for i := 1; i <= 10; i++ {
		inputs[fmt.Sprintf("own-%d", i)] = []string{domain.InputText}
	}
	d.Prices = inputPrices{inputs: inputs}
	pin := implicitPin(&d, "own")
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	if err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), in, pin, 0, sink); err != nil {
		t.Fatalf("pinned walk = %v", err)
	}
	requireImplicitModel(t, sink, "ws-1")
	want := StreamNotice{FailedModel: "pinned", Class: domain.ClassModelAccess, NextModel: "ws-1"}
	if own.calls != 0 || workspace.calls != 1 || len(sink.notices) != 1 || sink.notices[0] != want {
		t.Fatalf("own=%d workspace=%d notices=%+v, want 0, 1 and one notice", own.calls, workspace.calls, sink.notices)
	}

	// Every vision link fails: the dropped pin must not buy the walk one more call.
	walk := func(pinned bool) (calls, notices int) {
		var accounts []domain.Provider
		inputs := map[string][]string{"pinned": {domain.InputText}}
		for i := range 15 {
			id := fmt.Sprintf("workspace-%d", i)
			accounts = append(accounts, implicitProvider(id, domain.VisibilityEveryone, id))
			inputs[id] = []string{domain.InputText, domain.InputImage}
		}
		d, _, _ := implicitDispatch(accounts...)
		d.Prices = inputPrices{inputs: inputs}
		stream := &scriptStream{failClass: domain.ClassRateLimit}
		for adapter := range d.Stream {
			d.Stream[adapter] = stream
		}
		d.Stream["pin"] = stream
		var pin domain.Pin
		if pinned {
			pin = implicitPin(&d, "pin")
		}
		sink := &recordingSink{}
		if err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), in, pin, 0, sink); err != nil {
			t.Fatalf("walk pinned=%v: %v", pinned, err)
		}
		return stream.calls, len(sink.notices)
	}
	freeCalls, freeNotices := walk(false)
	if calls, notices := walk(true); calls != freeCalls || notices != freeNotices+1 {
		t.Fatalf("pinned walk calls=%d notices=%d, want %d and %d", calls, notices, freeCalls, freeNotices+1)
	}
}

func TestPinWithoutAnyVisionLinkIsRefused(t *testing.T) {
	d, _, _ := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "own-text"))
	d.Prices = inputPrices{inputs: map[string][]string{"pinned": {domain.InputText}, "own-text": {domain.InputText}}}
	pin := implicitPin(&d, "own")
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), in, pin, 0, sink)
	var unsupported domain.UnsupportedInputError
	if !errors.As(err, &unsupported) || unsupported.Model != "pinned" || len(sink.notices) != 0 || d.Stream["own"].(*scriptStream).calls != 0 {
		t.Fatalf("err=%v notices=%+v, want a refusal naming the pinned model and no notice", err, sink.notices)
	}
}

func TestOwnPinFallsBackInsideOwnLinks(t *testing.T) {
	d, _, _ := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "text", "vision"))
	account := domain.Account{ID: "own", OwnerUserID: "u1", Adapter: "own", CredentialRef: "own", Visibility: domain.VisibilityPrivate}
	d.Routes = memRoutes{r: domain.Route{Name: "chat", Capability: domain.CapChat, Links: []domain.Link{{Position: 1, Account: account, Model: "text"}, {Position: 2, Account: account, Model: "vision"}}}}
	d.Pins = memPins{accounts: map[string]domain.Account{sharedPinID: {ID: sharedPinID, OwnerUserID: "u1", Adapter: "own", CredentialRef: "pin", Visibility: domain.VisibilityPrivate}}}
	d.Secrets.(memSecrets).v["pin"] = "test-key"
	d.Prices = inputPrices{inputs: map[string][]string{"pinned": {domain.InputText}, "text": {domain.InputText}, "vision": {domain.InputText, domain.InputImage}}}
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	if err := d.ChatStreamPinned(t.Context(), "chat", "", implicitPerson(), in, domain.Pin{AccountID: sharedPinID, Model: "pinned"}, 0, sink); err != nil {
		t.Fatalf("ChatStreamPinned = %v", err)
	}
	requireImplicitModel(t, sink, "vision")
	want := StreamNotice{FailedModel: "pinned", Class: domain.ClassModelAccess, NextModel: "vision"}
	if len(sink.notices) != 1 || sink.notices[0] != want {
		t.Fatalf("notices=%+v, want %+v", sink.notices, want)
	}
}

func TestOwnPinWithoutVisionDoesNotFallBackToWorkspace(t *testing.T) {
	d, _, _ := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "text"), implicitProvider("workspace", domain.VisibilityEveryone, "vision"))
	own := domain.Account{ID: "own", OwnerUserID: "u1", Adapter: "own", CredentialRef: "own", Visibility: domain.VisibilityPrivate}
	workspace := domain.Account{ID: "workspace", Adapter: "workspace", CredentialRef: "workspace", House: true}
	d.Routes = memRoutes{r: domain.Route{Name: "chat", Capability: domain.CapChat, Links: []domain.Link{{Position: 1, Account: own, Model: "text"}, {Position: 2, Account: workspace, Model: "vision"}}}}
	d.Pins = memPins{accounts: map[string]domain.Account{sharedPinID: {ID: sharedPinID, OwnerUserID: "u1", Adapter: "own", CredentialRef: "pin", Visibility: domain.VisibilityPrivate}}}
	d.Secrets.(memSecrets).v["pin"] = "test-key"
	d.Prices = inputPrices{inputs: map[string][]string{"pinned": {domain.InputText}, "text": {domain.InputText}, "vision": {domain.InputText, domain.InputImage}}}
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	err := d.ChatStreamPinned(t.Context(), "chat", "", implicitPerson(), in, domain.Pin{AccountID: sharedPinID, Model: "pinned"}, 0, &recordingSink{})
	var unsupported domain.UnsupportedInputError
	if !errors.As(err, &unsupported) || d.Stream["workspace"].(*scriptStream).calls != 0 {
		t.Fatalf("err=%v workspace calls=%d, want own-link input refusal", err, d.Stream["workspace"].(*scriptStream).calls)
	}
}

func TestStoredModelWithoutVisionFallsBackWithNotice(t *testing.T) {
	d, _, _ := implicitDispatch(implicitProvider("workspace", domain.VisibilityEveryone, "vision"))
	d.Routes = memRoutes{r: domain.Route{Name: "chat", Capability: domain.CapChat, Links: []domain.Link{{
		Position: 1, Account: domain.Account{ID: "workspace", Adapter: "workspace", CredentialRef: "workspace", House: true}, Model: "vision",
	}}}}
	d.Prices = inputPrices{inputs: map[string][]string{
		"pinned": {domain.InputText}, "vision": {domain.InputText, domain.InputImage},
	}}
	pin := implicitPin(&d, "workspace")
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	if err := d.ChatStreamStored(t.Context(), "chat", implicitPerson(), in, pin, 0, false, sink); err != nil {
		t.Fatalf("ChatStreamStored = %v", err)
	}
	requireImplicitModel(t, sink, "vision")
	want := StreamNotice{FailedModel: "pinned", Class: domain.ClassModelAccess, NextModel: "vision"}
	if len(sink.notices) != 1 || sink.notices[0] != want {
		t.Fatalf("notices=%+v, want %+v", sink.notices, want)
	}
}

func TestStrictPinWithoutVisionDoesNotFallBack(t *testing.T) {
	d, _, _ := implicitDispatch(implicitProvider("workspace", domain.VisibilityEveryone, "vision"))
	d.Routes = memRoutes{r: domain.Route{Name: "chat", Capability: domain.CapChat, Links: []domain.Link{{
		Position: 1, Account: domain.Account{ID: "workspace", Adapter: "workspace", CredentialRef: "workspace", House: true}, Model: "vision",
	}}}}
	d.Prices = inputPrices{inputs: map[string][]string{
		"pinned": {domain.InputText}, "vision": {domain.InputText, domain.InputImage},
	}}
	pin := implicitPin(&d, "workspace")
	in := domain.Input{Messages: []domain.Message{{Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}}}}}
	sink := &recordingSink{}
	err := d.ChatStreamStored(t.Context(), "chat", implicitPerson(), in, pin, 0, true, sink)
	var unsupported domain.UnsupportedInputError
	if !errors.As(err, &unsupported) || unsupported.Model != "pinned" || d.Stream["workspace"].(*scriptStream).calls != 0 || len(sink.notices) != 0 {
		t.Fatalf("err=%v calls=%d notices=%+v, want pinned input refusal without fallback", err, d.Stream["workspace"].(*scriptStream).calls, sink.notices)
	}
}

func TestChatStreamDefaultKeepsInputAndSpendChecks(t *testing.T) {
	t.Run("input", func(t *testing.T) {
		d, _, ledger := implicitDispatch(
			implicitProvider("own", domain.VisibilityPrivate, "own-text"),
			implicitProvider("workspace", domain.VisibilityEveryone, "ws-vision"),
		)
		d.Prices = inputPrices{inputs: map[string][]string{
			"own-text": {domain.InputText}, "ws-vision": {domain.InputText, domain.InputImage},
		}}
		in := domain.Input{Messages: []domain.Message{{
			Role: domain.RoleUser, Parts: []domain.Part{{Kind: domain.InputImage, MIMEType: "image/png", Data: "YWJj"}},
		}}}
		sink := &recordingSink{}
		if err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), in, domain.Pin{}, 0, sink); err != nil {
			t.Fatal(err)
		}
		requireImplicitModel(t, sink, "ws-vision")
		if d.Stream["own"].(*scriptStream).calls != 0 || len(ledger.rows) != 1 {
			t.Fatalf("own calls=%d ledger=%+v", d.Stream["own"].(*scriptStream).calls, ledger.rows)
		}
	})
	t.Run("spend", func(t *testing.T) {
		workspace := implicitProvider("workspace", domain.VisibilityEveryone, "ws-1")
		workspace.PlanKind = domain.PlanMetered
		d, _, ledger := implicitDispatch(workspace)
		d.Limits = refuseLimits{}
		err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), streamInput(), domain.Pin{}, 0, &recordingSink{})
		var limit domain.LimitReached
		if !errors.As(err, &limit) || limit.Kind != domain.LimitPerson || d.Stream["workspace"].(*scriptStream).calls != 0 || len(ledger.rows) != 0 {
			t.Fatalf("err=%v calls=%d ledger=%+v", err, d.Stream["workspace"].(*scriptStream).calls, ledger.rows)
		}
	})
}

func implicitCapDispatch() (Dispatch, *scriptStream, *scriptStream) {
	var models []string
	for i := 1; i <= 10; i++ {
		models = append(models, fmt.Sprintf("own-%d", i))
	}
	d, _, _ := implicitDispatch(
		implicitProvider("own", domain.VisibilityPrivate, models...),
		implicitProvider("workspace", domain.VisibilityEveryone, "ws-1"),
	)
	return d, d.Stream["own"].(*scriptStream), d.Stream["workspace"].(*scriptStream)
}

func TestChatStreamDefaultCapCountsOnlyEligibleLinks(t *testing.T) {
	d, own, workspace := implicitCapDispatch()
	d.Gates = implicitGates(time.Unix(100, 0), "own")
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), domain.Pin{}), "ws-1")
	if own.calls != 0 || workspace.calls != 1 {
		t.Fatalf("own calls=%d workspace calls=%d", own.calls, workspace.calls)
	}
}

func TestChatStreamDefaultCapSurvivesACredentialThatCoolsMidTurn(t *testing.T) {
	d, own, workspace := implicitCapDispatch()
	own.failClass = domain.ClassTransient
	d.Gates = implicitGates(time.Unix(100, 0))
	sink := callImplicit(t, d, implicitPerson(), domain.Pin{})
	requireImplicitModel(t, sink, "ws-1")
	if own.calls != 3 || workspace.calls != 1 || len(sink.notices) != 3 || sink.notices[2].NextModel != "ws-1" {
		t.Fatalf("own calls=%d workspace calls=%d notices=%+v", own.calls, workspace.calls, sink.notices)
	}
}

func TestChatStreamDefaultMakesAtMostTwelveCalls(t *testing.T) {
	var accounts []domain.Provider
	for i := 0; i < 15; i++ {
		id := fmt.Sprintf("workspace-%d", i)
		accounts = append(accounts, implicitProvider(id, domain.VisibilityEveryone, id))
	}
	d, _, ledger := implicitDispatch(accounts...)
	stream := &scriptStream{failClass: domain.ClassRateLimit}
	for adapter := range d.Stream {
		d.Stream[adapter] = stream
	}
	d.Stream["pin"] = stream
	sink := callImplicit(t, d, implicitPerson(), implicitPin(&d, "pin"))
	if stream.calls != 12 || len(ledger.rows) != 12 || len(sink.notices) != 12 || sink.notices[11].NextModel != "" ||
		sink.fail == nil || sink.fail.Class != domain.ClassRateLimit {
		t.Fatalf("calls=%d ledger=%d notices=%+v fail=%+v", stream.calls, len(ledger.rows), sink.notices, sink.fail)
	}
}

func TestChatStreamDefaultAllCoolingStillSaysTransient(t *testing.T) {
	d, _, ledger := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "own-1"))
	d.Gates = implicitGates(time.Unix(100, 0), "own")
	sink := callImplicit(t, d, implicitPerson(), domain.Pin{})
	if d.Stream["own"].(*scriptStream).calls != 0 || len(ledger.rows) != 0 || sink.fail == nil || sink.fail.Class != domain.ClassTransient {
		t.Fatalf("calls=%d ledger=%+v fail=%+v", d.Stream["own"].(*scriptStream).calls, ledger.rows, sink.fail)
	}
}

func TestChatStreamDefaultIsRebuiltEveryCallAndBookedUnderTheName(t *testing.T) {
	d, accounts, ledger := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "first"))
	sink := &recordingSink{}
	if err := d.ChatStreamDefault(t.Context(), " chat ", "", implicitPerson(), streamInput(), domain.Pin{}, 0, sink); err != nil {
		t.Fatal(err)
	}
	requireImplicitModel(t, sink, "first")
	accounts.list[0].Models = []string{"second", "first"}
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), domain.Pin{}), "second")
	if accounts.calls != 2 || len(ledger.rows) != 2 {
		t.Fatalf("account lookups=%d ledger=%+v", accounts.calls, ledger.rows)
	}
	for _, row := range ledger.rows {
		if row.Route != "chat" || row.LinkPosition != 1 || row.AccountID != "own" {
			t.Fatalf("row=%+v", row)
		}
	}
}

func TestChatStreamDefaultPinWorksWithNoRoute(t *testing.T) {
	d, _, ledger := implicitDispatch()
	d.Stream["pin"] = &scriptStream{reply: "pinned"}
	requireImplicitModel(t, callImplicit(t, d, implicitPerson(), implicitPin(&d, "pin")), "pinned")
	if len(ledger.rows) != 1 || ledger.rows[0].LinkPosition != 0 || ledger.rows[0].AccountID != sharedPinID {
		t.Fatalf("ledger=%+v", ledger.rows)
	}
}

func TestChatStreamDefaultEmptyChainIsNoLink(t *testing.T) {
	d, _, ledger := implicitDispatch()
	for _, pin := range []domain.Pin{{}, implicitPin(&d, "missing")} {
		sink := &recordingSink{}
		err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), streamInput(), pin, 0, sink)
		if !errors.Is(err, domain.ErrNoLink) || err.Error() != "gateway: no usable chat model for this person" ||
			sink.deltas != 0 || len(sink.notices) != 0 || sink.done != nil || sink.fail != nil || len(ledger.rows) != 0 {
			t.Fatalf("pin=%+v err=%v sink=%+v ledger=%+v", pin, err, sink, ledger.rows)
		}
	}
}

func TestChatStreamDefaultFailsClosed(t *testing.T) {
	d, accounts, ledger := implicitDispatch(implicitProvider("own", domain.VisibilityPrivate, "own-1"))
	d.Accounts = nil
	if err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), streamInput(), domain.Pin{}, 0, &recordingSink{}); !errors.Is(err, domain.ErrNoRoute) {
		t.Fatalf("nil account store: %v", err)
	}
	d.Accounts = accounts
	accounts.err = errors.New("db down")
	err := d.ChatStreamDefault(t.Context(), "chat", "", implicitPerson(), streamInput(), domain.Pin{}, 0, &recordingSink{})
	if !errors.Is(err, accounts.err) || d.Stream["own"].(*scriptStream).calls != 0 || len(ledger.rows) != 0 {
		t.Fatalf("err=%v calls=%d ledger=%+v", err, d.Stream["own"].(*scriptStream).calls, ledger.rows)
	}
}

func TestChatStreamDefaultChecksTheRouteNameFirst(t *testing.T) {
	d, accounts, ledger := implicitDispatch()
	stream := &scriptStream{reply: "pinned"}
	d.Stream["pin"] = stream
	pin := implicitPin(&d, "pin")
	pins := &countPins{memPins: d.Pins.(memPins)}
	routes := &missRoutes{}
	teams := &memTeams{ids: []string{"t1"}}
	d.Pins, d.Routes, d.Teams = pins, routes, teams
	for _, name := range []string{"", "bad/name"} {
		var invalid domain.Invalid
		err := d.ChatStreamDefault(t.Context(), name, "", implicitPerson(), streamInput(), pin, 0, &recordingSink{})
		if !errors.As(err, &invalid) || len(teams.asked) != 0 || pins.calls != 0 || routes.calls != 0 ||
			stream.calls != 0 || len(ledger.rows) != 0 || accounts.calls != 0 {
			t.Fatalf("name=%q err=%v team lookups=%v pin lookups=%d route lookups=%d account lookups=%d calls=%d ledger=%+v",
				name, err, teams.asked, pins.calls, routes.calls, accounts.calls, stream.calls, ledger.rows)
		}
	}
}
