package audit

// exemptService is the coverage of the service-to-service RPC routes: their
// caller is authenticated by signature, and the brain action that made the
// call is the recorded one.
const exemptService = "service-to-service call; the originating brain action is recorded"

func gatewayRoutes() []entry {
	exempt := Route{Exempt: exemptService}
	return []entry{
		{pattern: "POST /api/providers", route: Route{Action: ProviderCreate}},
		{pattern: "POST /api/providers/openrouter/start", route: Route{Exempt: "starts an OpenRouter sign-in; nothing is stored until finish, which records provider.create"}},
		{pattern: "POST /api/providers/openrouter/finish", route: Route{Action: ProviderCreate}},
		{pattern: "POST /api/providers/test", route: Route{Action: ProviderTest}},
		{pattern: "GET /api/providers/{id}/models", route: Route{Action: ProviderModelsRead}},
		{pattern: "GET /api/providers/{id}/uses", route: Route{Action: ProviderUsesRead}},
		{pattern: "PUT /api/providers/{id}", route: Route{Action: ProviderUpdate}},
		{pattern: "DELETE /api/providers/{id}", route: Route{Action: ProviderDelete}},
		{pattern: "PUT /api/providers/{id}/overrides", route: Route{Action: PriceOverrideSet}},
		{pattern: "PUT /api/providers/{id}/pricing-map", route: Route{Action: PricingMapSet}},
		{pattern: "DELETE /api/providers/{id}/overrides", route: Route{Action: PriceOverrideDelete}},
		{pattern: "POST /api/gateway/routes", route: Route{Action: RouteCreate}},
		{pattern: "PATCH /api/gateway/routes/{id}", route: Route{Action: RouteUpdate}},
		{pattern: "DELETE /api/gateway/routes/{id}", route: Route{Action: RouteDelete}},
		{pattern: "PUT /api/gateway/routes/{id}/share", route: Route{Action: RouteShare}},
		{pattern: "PUT /api/usage/limits", route: Route{Action: UsageLimitUpdate}},
		{pattern: "PUT /api/settings/embedding", route: Route{Action: EmbeddingUpdate}},
		{pattern: "POST /api/settings/embedding/estimate", route: Route{Exempt: "reads sizes and prices; nothing is stored"}},
		// A sensitive read, audited like a change: the handler answers it only
		// for usage:view, and the middleware records its refusals.
		{pattern: "GET /api/usage/workspace", route: Route{Action: UsageWorkspaceView}},
		{pattern: "POST /upmo.gateway.v1.Gateway/Chat", route: exempt},
		{pattern: "POST /upmo.gateway.v1.Gateway/ChatStream", route: exempt},
		{pattern: "POST /upmo.gateway.v1.Gateway/Decide", route: exempt},
		{pattern: "POST /upmo.gateway.v1.Gateway/Embed", route: exempt},
	}
}
