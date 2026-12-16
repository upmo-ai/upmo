/**
 * Whose row it is. Global rows are set for the whole workspace and read-only
 * for everyone. An own row belongs to the signed-in person.
 */
export type Scope = "global" | "own";

export const routeCapabilities = ["chat", "stream", "embed", "decide"] as const;

export type RouteCapability = (typeof routeCapabilities)[number];

/** Empty except on decide routes, which answer yes or no, or choose. */
export type RouteDecision = "" | "yesno" | "choice";

/** One link on a route, tried in position order. Never carries a credential. */
export interface RouteHop {
  position: number;
  adapter: string;
  model: string;
  weight: number;
  retry: number;
  /** The account the hop calls, when the brain names one. */
  account_id?: string;
  /** The stored step; names no account. */
  link_id: string;
  /** The person cannot see the step's account, so it has no model or adapter. */
  unavailable: boolean;
}

export interface GatewayRoute {
  /** The brain sends one; sample rows may leave it out. */
  id?: string;
  name: string;
  scope: Scope;
  capability: RouteCapability;
  decision: RouteDecision;
  hops: RouteHop[];
  /** Whether the signed-in person can use the route now. */
  usable: boolean;
  /** Whether the person may route a call through it. The brain sends it. */
  can_use?: boolean;
}

/** A model role on the Models page, in the order GET /api/models/roles sends them. */
export type ModelRoleName = "chat" | "summarize" | "memory_extract" | "memory_embed";

/** Where a role's choice comes from: the person's own, the workspace's, or the reply's. */
export type ModelRoleSource = "saved" | "automatic" | "reply" | "configured";

export type ModelRoleState = "ready" | "stale" | "no_usable_model" | "same_as_reply" | "route_missing" | "memory_off";

/**
 * One role and what it would use now. The route id is null when the route is
 * missing or memory is off. Both are null when nothing the person may use is
 * chosen.
 */
export interface ModelRole {
  role: ModelRoleName;
  source: ModelRoleSource;
  state: ModelRoleState;
  route: { id: string | null; name: string } | null;
  model: { account_id: string; model_id: string } | null;
}

/** The chat default PUT /api/chat/default takes: a route, or a model of an account. */
export type ChatDefaultChoice = { route_id: string } | { account_id: string; model_id: string };
