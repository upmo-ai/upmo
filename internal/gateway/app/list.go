package app

import "context"

// ListedHop is one link on a route without credential material.
type ListedHop struct {
	Position int    `json:"position"`
	Adapter  string `json:"adapter"`
	Model    string `json:"model"`
	Weight   int    `json:"weight"`
	Retry    int    `json:"retry"`
	// AccountID names the account the hop calls, so a person's usable answer
	// can be computed. Empty on a link with no account.
	AccountID            string   `json:"account_id,omitempty"`
	RequiredCapabilities []string `json:"required_capabilities,omitempty"`
	// LinkID names the stored step (gateway.route_links.id), never an account.
	LinkID string `json:"link_id"`
	// Unavailable marks a step whose account the reader cannot see: it then
	// carries no account id, model, adapter or capabilities.
	Unavailable bool `json:"unavailable,omitempty"`
}

// ListedRoute is one route and its hops for a settings screen.
type ListedRoute struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Capability string      `json:"capability"`
	Decision   string      `json:"decision"`
	Hops       []ListedHop `json:"hops"`
	// Usable says whether the calling person can use the route now. It is
	// filled in per request by MarkUsable.
	Usable      bool     `json:"usable"`
	Installed   bool     `json:"installed"`
	Visibility  string   `json:"visibility"`
	TeamIDs     []string `json:"team_ids"`
	TeamNames   []string `json:"team_names"`
	CanManage   bool     `json:"can_manage"`
	CanUse      bool     `json:"can_use"`
	IsOwner     bool     `json:"is_owner"`
	OwnerUserID string   `json:"-"`
}

// RouteBook lists routes without credential material.
type RouteBook interface {
	List(ctx context.Context) ([]ListedRoute, error)
}

// ListRoutes returns every route. A nil book is an empty list.
func ListRoutes(ctx context.Context, book RouteBook) ([]ListedRoute, error) {
	if book == nil {
		return []ListedRoute{}, nil
	}
	out, err := book.List(ctx)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []ListedRoute{}
	}
	return out, nil
}
