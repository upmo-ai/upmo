package brain

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/upmo-ai/upmo/internal/chat"
	"github.com/upmo-ai/upmo/internal/gateway"
	"github.com/upmo-ai/upmo/internal/identity"
	"github.com/upmo-ai/upmo/internal/platform/httpserver"
)

const msgRolesReadErr = "Could not read model roles."

// The route names the memory worker calls when no other is configured.
const (
	memoryExtractRoute = "memory-extract"
)

// chatDefaultReader reads a person's own chat default.
type chatDefaultReader interface {
	PersonalDefaults(ctx context.Context, access chat.Access) (chatRow, summarizeRow *chat.PersonalDefault, err error)
}

// modelRoles serves GET /api/models/roles: what each model role would use for
// the signed-in person right now, read the way dispatch would pick it but
// without calling a provider.
type modelRoles struct {
	defaults  chatDefaultReader
	providers gateway.Providers
	routes    gateway.RouteService
	chatRoute string
	embedding func(context.Context) (accountID, model string, err error)
	memoryOn  bool
	log       *slog.Logger
}

func (h modelRoles) mount(mux *http.ServeMux, session func(http.Handler) http.Handler) {
	mux.Handle("GET /api/models/roles", refuseBearer(session(http.HandlerFunc(h.get))))
}

type roleRoute struct {
	ID   *string `json:"id"`
	Name string  `json:"name"`
}

type roleModel struct {
	AccountID string `json:"account_id"`
	ModelID   string `json:"model_id"`
}

type roleRow struct {
	Role   string     `json:"role"`
	Source string     `json:"source"`
	State  string     `json:"state"`
	Route  *roleRoute `json:"route"`
	Model  *roleModel `json:"model"`
}

func (h modelRoles) get(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	person, ok := identity.SessionFrom(r.Context())
	if !ok {
		httpserver.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	rows, err := h.resolve(r.Context(), person.UserID.String())
	if err != nil {
		if h.log != nil {
			h.log.Error(msgRolesReadErr, "err", err)
		}
		httpserver.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": msgRolesReadErr})
		return
	}
	httpserver.WriteJSON(w, http.StatusOK, map[string][]roleRow{"roles": rows})
}

func (h modelRoles) resolve(ctx context.Context, user string) ([]roleRow, error) {
	saved, _, err := h.defaults.PersonalDefaults(ctx, chat.Access{UserID: user})
	if err != nil {
		return nil, err
	}
	accounts, err := h.providers.List(ctx, user)
	if err != nil {
		return nil, err
	}
	routes, err := h.routes.List(ctx, user)
	if err != nil {
		return nil, err
	}
	v := roleView{accounts: map[string]gateway.Provider{}}
	for _, a := range accounts {
		// An account the person may see but not use never decides a role and
		// is never named in the answer.
		if a.Share.CanUse {
			v.usable = append(v.usable, a)
			v.accounts[a.ID] = a
		}
	}
	for _, r := range routes {
		if r.Installed || r.CanUse {
			v.routes = append(v.routes, r)
		}
	}
	accountID, model, err := h.embedding(ctx)
	if err != nil {
		return nil, err
	}
	return []roleRow{
		v.chat(saved, cmp.Or(h.chatRoute, "chat")),
		{Role: "summarize", Source: "reply", State: "same_as_reply"},
		v.memory("memory_extract", memoryExtractRoute, h.memoryOn, v.streamHop(false)),
		v.workspaceEmbed(h.memoryOn, accountID, model),
	}, nil
}

// roleView is the accounts and routes one person may use.
type roleView struct {
	usable   []gateway.Provider
	accounts map[string]gateway.Provider
	routes   []gateway.ListedRoute
}

// named is the route dispatch resolves by name for the person: installed
// first, then shared, then private, by id inside each.
func (v roleView) named(name string) (gateway.ListedRoute, bool) {
	var found []gateway.ListedRoute
	for _, r := range v.routes {
		if r.Name == name {
			found = append(found, r)
		}
	}
	if len(found) == 0 {
		return gateway.ListedRoute{}, false
	}
	slices.SortStableFunc(found, func(a, b gateway.ListedRoute) int {
		rank := func(r gateway.ListedRoute) int {
			switch {
			case r.Installed:
				return 0
			case r.Visibility != "private":
				return 1
			}
			return 2
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.ID, b.ID))
	})
	return found[0], true
}

func (v roleView) byID(id string) (gateway.ListedRoute, bool) {
	for _, r := range v.routes {
		if r.ID == id {
			return r, true
		}
	}
	return gateway.ListedRoute{}, false
}

// hasModel reports whether the account is enabled and has the model and it
// is not retired. With listed false a model the account does not list counts,
// as the dispatch of a named route reads it.
func hasModel(a gateway.Provider, model string, listed bool) bool {
	if a.Disabled {
		return false
	}
	for _, m := range a.EnabledModels {
		if m.ID == model {
			return !m.Retired
		}
	}
	return !listed
}

// anyHop reports whether one hop of the route passes ok on an account the
// person may use.
func (v roleView) anyHop(r gateway.ListedRoute, ok func(gateway.Provider, gateway.ListedHop) bool) bool {
	for _, hop := range r.Hops {
		if a, found := v.accounts[hop.AccountID]; found && ok(a, hop) {
			return true
		}
	}
	return false
}

func (v roleView) streamHop(listed bool) func(gateway.Provider, gateway.ListedHop) bool {
	return func(a gateway.Provider, hop gateway.ListedHop) bool {
		return hasModel(a, hop.Model, listed) && gateway.StreamAdapter(a.Adapter)
	}
}

func routeOf(r gateway.ListedRoute) *roleRoute {
	id := r.ID
	return &roleRoute{ID: &id, Name: r.Name}
}

// chat is the chat role: the saved choice when there is one, else what the
// configured chat route, or the implicit one, would try first.
func (v roleView) chat(saved *chat.PersonalDefault, name string) roleRow {
	row := roleRow{Role: "chat", Source: "automatic", State: "no_usable_model"}
	switch {
	case saved != nil && saved.RouteID != "":
		row.Source, row.State = "saved", "stale"
		r, ok := v.byID(saved.RouteID)
		if !ok {
			return row
		}
		row.Route = routeOf(r)
		if r.Capability == "chat" && v.anyHop(r, v.streamHop(true)) {
			row.State = "ready"
		}
		return row
	case saved != nil:
		row.Source, row.State = "saved", "stale"
		a, ok := v.accounts[saved.AccountID]
		// A model the account no longer has is not named, as a gone account is not.
		if !ok || !slices.Contains(a.Models, saved.ModelID) {
			return row
		}
		row.Model = &roleModel{AccountID: a.ID, ModelID: saved.ModelID}
		if hasModel(a, saved.ModelID, true) && gateway.StreamAdapter(a.Adapter) {
			row.State = "ready"
		}
		return row
	}
	if r, ok := v.named(name); ok {
		// A named route the person may use is the reply's route even when
		// nothing on it can answer: dispatch never falls through to models.
		row.Route = routeOf(r)
		if r.Capability == "chat" && v.anyHop(r, v.streamHop(false)) {
			row.State = "ready"
		}
		return row
	}
	if account, model, ok := gateway.FirstImplicitChat(name, v.usable); ok {
		row.State, row.Model = "ready", &roleModel{AccountID: account, ModelID: model}
	}
	return row
}

// memory is one memory role on its configured route.
func (v roleView) memory(role, name string, on bool, ok func(gateway.Provider, gateway.ListedHop) bool) roleRow {
	row := roleRow{Role: role, Source: "configured", State: "memory_off", Route: &roleRoute{Name: name}}
	if !on {
		return row
	}
	r, found := v.named(name)
	if !found {
		row.State = "route_missing"
		return row
	}
	row.Route = routeOf(r)
	want := "chat"
	if role == "memory_embed" {
		want = "embed"
	}
	row.State = "no_usable_model"
	if r.Capability == want && v.anyHop(r, ok) {
		row.State = "ready"
	}
	return row
}

// workspaceEmbed mirrors the route-free Embed call: only its configured
// account may be named, and a private account is never a usable setting.
func (v roleView) workspaceEmbed(on bool, accountID, model string) roleRow {
	row := roleRow{Role: "memory_embed", Source: "configured", State: "memory_off"}
	if !on {
		return row
	}
	row.State = "no_usable_model"
	a, ok := v.accounts[accountID]
	if !ok || model == "" || (!a.Share.House && a.Share.Visibility != "everyone") ||
		!hasModel(a, model, false) || !gateway.EmbedAdapter(a.Adapter, a.BaseURL) {
		return row
	}
	row.State = "ready"
	row.Model = &roleModel{AccountID: accountID, ModelID: model}
	return row
}
