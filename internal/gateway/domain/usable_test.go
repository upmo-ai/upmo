package domain

import (
	"slices"
	"testing"
)

// connected is an own account that works and lists two models.
var connected = Provider{
	ID:       "acc-1",
	Provider: "Fake",
	Adapter:  AdapterFake,
	Status:   StatusConnected,
	Models:   []string{"m1", "m2"},
	Own:      true,
}

// houseAcct is the workspace's account, Connected, with one model.
var houseAcct = Provider{
	ID:       "acc-2",
	Provider: "House",
	Adapter:  AdapterOpenAI,
	Status:   StatusConnected,
	Models:   []string{"h1"},
}

func TestUsableModelNeedsAConnectedAccountThatListsTheModel(t *testing.T) {
	for status, want := range map[string]bool{
		StatusConnected:    true,
		StatusNotConnected: false,
		StatusKeyRejected:  false,
		StatusOffline:      false,
		StatusRateLimited:  false,
	} {
		p := connected
		p.Status = status
		if got := UsableModel(p, "m1"); got != want {
			t.Fatalf("%q: usable m1 = %v", status, got)
		}
	}
	if UsableModel(connected, "m3") {
		t.Fatal("a model the account does not list is usable")
	}
}

func TestUsableModelsListsOnlyTheUsableOnes(t *testing.T) {
	notConnected := connected
	notConnected.Status = StatusNotConnected
	if got := UsableModels(notConnected); len(got) != 0 {
		t.Fatalf("a Not connected account listed %v", got)
	}
	got := UsableModels(connected)
	if !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("usable models = %v", got)
	}
	// A nil answer would read as null on the wire.
	if got := UsableModels(Provider{Status: StatusConnected}); got == nil || len(got) != 0 {
		t.Fatalf("an account with no models listed %v", got)
	}
}

func TestUsableRouteNeedsOneHopOnAnAccountThePersonCanUse(t *testing.T) {
	hops := []UsableHop{
		{AccountID: "theirs", Model: "t1"},
		{AccountID: connected.ID, Model: "m1"},
	}
	if !UsableRoute(UsableRouteView{Name: "chat", Capability: CapChat, Hops: hops}, []Provider{connected, houseAcct}) {
		t.Fatal("a route whose second hop is usable read as unusable")
	}

	// Every hop on another person's account, or on a model the account does
	// not list, leaves the route unusable.
	for name, broken := range map[string][]UsableHop{
		"other person's account": {{AccountID: "theirs", Model: "t1"}},
		"model not listed":       {{AccountID: connected.ID, Model: "m3"}},
		"unknown account":        {{AccountID: "gone", Model: "m1"}},
		"no hops":                {},
	} {
		if UsableRoute(UsableRouteView{Name: "chat", Capability: CapChat, Hops: broken}, []Provider{connected, houseAcct}) {
			t.Fatalf("%s: route read as usable", name)
		}
	}

	// A Not connected account the person can use is not a usable hop.
	notConnected := connected
	notConnected.Status = StatusNotConnected
	if UsableRoute(UsableRouteView{Name: "chat", Hops: []UsableHop{{AccountID: notConnected.ID, Model: "m1"}}}, []Provider{notConnected}) {
		t.Fatal("a Not connected account made a usable hop")
	}
}

func TestUsableAgentModelMatchesTheProviderOwnAccountsFirst(t *testing.T) {
	if UsableAgentModel("", "m1", []Provider{connected}) || UsableAgentModel("Fake", "", []Provider{connected}) {
		t.Fatal("a half-named model resolved")
	}
	if !UsableAgentModel("fake", "m1", []Provider{connected}) {
		t.Fatal("the provider matched case-insensitively failed")
	}
	// An account with no provider label counts as its adapter.
	labeled := connected
	labeled.Provider = ""
	if !UsableAgentModel("Fake", "m1", []Provider{labeled}) {
		t.Fatal("an account of the adapter's name did not resolve")
	}

	// The person's own account comes before a workspace one: a broken own
	// account is not covered by a working workspace one, and the other way
	// round a workspace one serves when no own account works.
	brokenOwn := connected
	brokenOwn.Status = StatusKeyRejected
	if UsableAgentModel("Fake", "m1", []Provider{brokenOwn, houseAcct}) {
		t.Fatal("a rejected own account resolved to the workspace's other provider")
	}
	if !UsableAgentModel("House", "h1", []Provider{brokenOwn, houseAcct}) {
		t.Fatal("a workspace model did not resolve")
	}
}

func TestUsableAgentResolvesTheModelTheRouteOrTheDefault(t *testing.T) {
	routes := []UsableRouteView{
		{Name: "fast", Capability: CapChat, Hops: []UsableHop{{AccountID: connected.ID, Model: "m1"}}},
		{Name: "dead", Capability: CapChat, Hops: []UsableHop{{AccountID: "theirs", Model: "t1"}}},
		{Name: "embed-all", Capability: CapEmbed, Hops: []UsableHop{{AccountID: connected.ID, Model: "m1"}}},
	}
	accounts := []Provider{connected, houseAcct}

	// Model only.
	agent := AgentView{Enabled: true, ModelProvider: "Fake", ModelID: "m2"}
	if !UsableAgent(agent, routes, accounts, "chat") {
		t.Fatal("an agent whose model resolves was not usable")
	}
	// The model alone carries it even when the default route is unknown.
	if !UsableAgent(agent, routes, accounts, "") {
		t.Fatal("a usable model needed no route")
	}

	// Route only.
	byRoute := AgentView{Enabled: true, Route: "fast"}
	if !UsableAgent(byRoute, routes, accounts, "chat") {
		t.Fatal("an agent whose route is usable was not usable")
	}

	// No route and no model: the install default route decides.
	byDefault := AgentView{Enabled: true}
	if !UsableAgent(byDefault, routes, accounts, "fast") {
		t.Fatal("an agent on a usable default route was not usable")
	}
	if UsableAgent(byDefault, routes, accounts, "dead") {
		t.Fatal("an agent on a default route with no usable hop was usable")
	}
	if UsableAgent(byDefault, routes, accounts, "") {
		t.Fatal("an agent with no default route known was usable")
	}
	// An embed route cannot carry a chat, so it is no default for an agent.
	if UsableAgent(byDefault, routes, accounts, "embed-all") {
		t.Fatal("an embed default route made the agent usable")
	}

	// Disabled, whatever its model or route.
	off := AgentView{Enabled: false, ModelProvider: "Fake", ModelID: "m1", Route: "fast"}
	if UsableAgent(off, routes, accounts, "fast") {
		t.Fatal("a disabled agent was usable")
	}

	// A model and a route stand together: either resolving carries the
	// agent, but the default route never steps in for a named one.
	mixed := AgentView{Enabled: true, ModelProvider: "Fake", ModelID: "m3", Route: "fast"}
	if !UsableAgent(mixed, routes, accounts, "chat") {
		t.Fatal("a broken model with a usable route was not usable")
	}
	mixed.Route = "dead"
	if UsableAgent(mixed, routes, accounts, "fast") {
		t.Fatal("a broken model and a broken route made the agent usable")
	}
	// A named model alone answers for the agent, even when the default
	// route would work.
	brokenModel := AgentView{Enabled: true, ModelProvider: "Fake", ModelID: "m3"}
	if UsableAgent(brokenModel, routes, accounts, "fast") {
		t.Fatal("a broken model was covered by the default route")
	}
}

func TestUsableListsOnlyChatModelsAndCountsUncatalogedAsChat(t *testing.T) {
	mixed := Provider{
		ID:       "acc-mix",
		Provider: "OpenAI",
		Adapter:  AdapterOpenAI,
		Status:   StatusConnected,
		Models:   []string{"gpt-4o", "text-embedding-3-small", "dall-e-3", "rerank-1", "custom-uncataloged"},
		ModelKinds: map[string]ModelKind{
			"gpt-4o":                 KindChat,
			"text-embedding-3-small": KindEmbedding,
			"dall-e-3":               KindImage,
			"rerank-1":               KindRerank,
		},
	}

	got := UsableModels(mixed)
	want := []string{"gpt-4o", "custom-uncataloged"}
	if !slices.Equal(got, want) {
		t.Fatalf("UsableModels = %v, want %v", got, want)
	}
	if UsableModel(mixed, "text-embedding-3-small") || UsableModel(mixed, "dall-e-3") || UsableModel(mixed, "rerank-1") {
		t.Fatal("non-chat model was marked usable for chat")
	}
	if !UsableModel(mixed, "custom-uncataloged") {
		t.Fatal("uncataloged model should count as chat")
	}
	if UsableAgentModel("OpenAI", "text-embedding-3-small", []Provider{mixed}) {
		t.Fatal("embedding model was usable for an agent")
	}
	if UsableRoute(UsableRouteView{Name: "chat", Capability: CapChat, Hops: []UsableHop{{AccountID: mixed.ID, Model: "text-embedding-3-small"}}}, []Provider{mixed}) {
		t.Fatal("chat route accepted an embedding model")
	}
	if !UsableRoute(UsableRouteView{Name: "embed", Capability: CapEmbed, Hops: []UsableHop{{AccountID: mixed.ID, Model: "text-embedding-3-small"}}}, []Provider{mixed}) {
		t.Fatal("embed route rejected an embedding model")
	}
}

func TestRetiredModelIsExcludedFromUsableChecks(t *testing.T) {
	acct := Provider{
		ID:       "acc-ret",
		Provider: "OpenAI",
		Adapter:  AdapterOpenAI,
		Status:   StatusConnected,
		Models:   []string{"gpt-old", "gpt-new"},
		EnabledModels: []EnabledModel{
			{ID: "gpt-old", Listed: false, Retired: true},
			{ID: "gpt-new", Listed: true, Retired: false},
		},
		Own: true,
	}

	if UsableModel(acct, "gpt-old") {
		t.Fatal("retired model was marked usable")
	}
	if !UsableModel(acct, "gpt-new") {
		t.Fatal("active model was marked unusable")
	}
	if got := UsableModels(acct); !slices.Equal(got, []string{"gpt-new"}) {
		t.Fatalf("UsableModels = %v, want [gpt-new]", got)
	}
	if UsableAgentModel("OpenAI", "gpt-old", []Provider{acct}) {
		t.Fatal("UsableAgentModel accepted a retired model")
	}
	if UsableRoute(UsableRouteView{Name: "chat", Capability: CapChat, Hops: []UsableHop{{AccountID: acct.ID, Model: "gpt-old"}}}, []Provider{acct}) {
		t.Fatal("UsableRoute accepted a retired hop")
	}
	if UsableAgent(AgentView{Enabled: true, ModelProvider: "OpenAI", ModelID: "gpt-old"}, nil, []Provider{acct}, "") {
		t.Fatal("UsableAgent accepted a retired model")
	}
	if !UsableAgent(AgentView{Enabled: true, ModelProvider: "OpenAI", ModelID: "gpt-new"}, nil, []Provider{acct}, "") {
		t.Fatal("UsableAgent rejected an active model")
	}
}

func TestImplicitChatRouteKeepsAccountThenModelOrder(t *testing.T) {
	first := connected
	first.Models = []string{"z", "a"}
	route := ImplicitChatRoute("chat", []Provider{first, houseAcct})
	if route.Name != "chat" || route.Capability != CapChat || len(route.Links) != 3 {
		t.Fatalf("route=%+v", route)
	}
	for i, model := range []string{"z", "a", "h1"} {
		link := route.Links[i]
		wantAccount := first.ID
		if i == 2 {
			wantAccount = houseAcct.ID
		}
		if link.Position != i+1 || link.Model != model || link.Account.ID != wantAccount ||
			link.Weight != 1 || link.RetryBudget != 0 || len(link.Need) != 0 {
			t.Fatalf("link %d=%+v, want %s on %s", i, link, model, wantAccount)
		}
	}
}

func TestImplicitChatRouteAdmitsTransientStatusesAndChatModelsOnly(t *testing.T) {
	p := connected
	p.Models = []string{"chat", "embedding", "retired"}
	p.ModelKinds = map[string]ModelKind{"embedding": KindEmbedding}
	p.EnabledModels = []EnabledModel{{ID: "retired", Retired: true}}
	for _, tc := range []struct {
		status string
		want   int
	}{
		{StatusConnected, 1},
		{StatusRateLimited, 1},
		{StatusOffline, 1},
		{StatusNotConnected, 0},
		{StatusKeyRejected, 0},
	} {
		p.Status = tc.status
		links := ImplicitChatRoute("chat", []Provider{p}).Links
		if len(links) != tc.want || (tc.want > 0 && links[0].Model != "chat") {
			t.Errorf("status=%q links=%+v", tc.status, links)
		}
		if tc.status == StatusOffline && len(UsableModels(p)) != 0 {
			t.Errorf("offline picker models=%v", UsableModels(p))
		}
	}
}
