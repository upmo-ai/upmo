import { useMutation, useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, type ReactNode } from "react";

import type {
  ApiToken,
  CreatedToken,
  CurrentUser,
  InviteRole,
  Member,
  Passkey,
  ShareUpdate,
  TaskShare,
  Team,
  ViewRole,
  WorkspaceRole,
} from "../features/identity/types";
import type { ArtifactsApi } from "../features/artifacts/types";
import type { KnowledgeApi } from "../features/knowledge/types";
import type { Chat, ChatAllowance, ChatSummary } from "../features/chat/types";
import type {
  ChatDefaultChoice,
  GatewayRoute,
  ModelRole,
  RouteCreate,
  RouteShare,
  RouteUpdate,
} from "../features/models/types";
import type { Approval, AppNotification } from "../features/notifications/types";
import type { NewTask, Task, TaskEvent } from "../features/tasks/types";

export type {
  FileInput,
  KnowledgeApi,
  KnowledgeFolder,
  KnowledgeHit,
  KnowledgeSource,
  MarkdownInput,
  SourceKind,
  SourceProvenance,
  SourceStatus,
  UrlInput,
} from "../features/knowledge/types";
export type {
  ArtifactDiff,
  ArtifactDiffFile,
  ArtifactKind,
  ArtifactRecord,
  ArtifactsApi,
} from "../features/artifacts/types";
export type { Chat, ChatAttachment, ChatAttachmentUpload, ChatLine, ChatSummary, LineRole } from "../features/chat/types";
export type {
  ChatDefaultChoice,
  GatewayRoute,
  ModelRole,
  ModelRoleName,
  ModelRoleSource,
  ModelRoleState,
  RouteCapability,
  RouteCreate,
  RouteDecision,
  RouteHop,
  RouteHopInput,
  RouteShare,
  RouteUpdate,
  RouteVisibility,
  Scope,
} from "../features/models/types";
export type { Approval, AppNotification, NotificationKind } from "../features/notifications/types";
export type { Phase, Task, TaskStatus } from "../features/tasks/types";
export type { NewTask, TaskEvent } from "../features/tasks/types";
export type {
  PrepareStep,
  PrepareStepName,
  PrepareStepState,
  Preparing,
  Runtime,
  RuntimeLimits,
  RuntimeTier,
} from "../features/tasks/types";
export type {
  ApiToken,
  CreatedToken,
  CurrentUser,
  GrantableShareLevel,
  InviteRole,
  Member,
  Passkey,
  ShareGrant,
  ShareLevel,
  ShareMember,
  ShareSubjectType,
  ShareUpdate,
  SignInMethod,
  TaskShare,
  TaskVisibility,
  Team,
  TokenExpiry,
  ViewRole,
  WorkspaceRole,
} from "../features/identity/types";

export type ConnectorGrant = {
  connector: string;
  /**
   * Who owns the connector. A person manages only their own; a global
   * (workspace) connector shows its rules read only.
   */
  scope: "global" | "own";
  resource_scope: "all" | "these";
  resource_ids: string[];
  changes: "allow" | "ask" | "block";
};

// Connector action rules: GET and PUT /api/connectors/{id}/rules.
export type RulePolicy = "allow" | "ask" | "block";

/** Delete is fixed at ask by the server, so it is read only here. */
export type ConnectorRules = {
  read: RulePolicy;
  change: RulePolicy;
  delete: "ask";
};

/** The rules to save. A rule that is not sent stays as stored. */
export type ConnectorRulesInput = {
  read?: RulePolicy;
  change?: RulePolicy;
};

export type ProviderPlanKind = "metered" | "subscription" | "local";

export type ProviderStatus =
  | "Connected"
  | "Not connected"
  | "Rate limited"
  | "Key rejected"
  | "Offline"
  | "Turned off by your workspace";

/** Who may use a provider account: the owner, named teams, or the whole workspace. */
export type ProviderVisibility = "private" | "team" | "everyone";

export type ProviderAccount = {
  id: string;
  provider: string;
  name: string;
  adapter: string;
  plan_kind: ProviderPlanKind;
  base_url?: string;
  pricing_provider?: string;
  pricing_models?: Record<string, string>;
  status: ProviderStatus;
  models: string[];
  /** Whether the person can use the account now: they may route through it, and it has a usable model. */
  usable: boolean;
  /** The models of the account that count as usable. Empty when can_use is false. */
  usable_models: string[];
  /** private, team, or everyone. */
  visibility: ProviderVisibility;
  /** The teams a team account is shared with, and their names in the same order. Empty otherwise. */
  team_ids: string[];
  team_names: string[];
  /** Whether this person may change or disconnect the account. */
  can_manage: boolean;
  /** Whether this person may route a call through the account. */
  can_use: boolean;
  /** Whether this person owns the account. A house account is never theirs. Display only. */
  is_owner: boolean;
  /** Whether the account is switched on. The brain always sends it; absent reads as on. */
  enabled?: boolean;
  /** The last characters of the saved key, and when and by whom it was last set. */
  key_hint?: string;
  key_changed_at?: string;
  key_changed_by?: string;
  /** Each enabled model, whether the provider listed it when saved, and whether daily checks retired it. */
  enabled_models?: EnabledModel[];
};

export type EnabledModel = { id: string; listed: boolean; retired: boolean; kind?: string; inputs?: string[]; reasoning?: boolean };

/** One vendor the picker offers, as GET /api/providers/vendors sends it. */
export type ProviderVendor = {
  key: string;
  name: string;
  adapter: string;
  default_base_url: string;
  suggested_plan?: ProviderPlanKind;
};

/** One model a provider's own list named, as the test and GET /api/providers/{id}/models send it. */
export type SeenModel = {
  id: string;
  display_name?: string;
  context_length?: number;
  /** The provider's rates in USD per token as text, keyed prompt, completion, input_cache_read, input_cache_write. */
  pricing?: Record<string, string>;
};

/** One models.dev row for a vendor, as GET /api/providers/catalog sends it. Rates are USD per million tokens. */
export type CatalogModel = {
  model: string;
  kind: string;
  context_window: number;
  lifecycle?: string;
  retires_at?: string;
  input_usd_per_mtok: number | null;
  output_usd_per_mtok: number | null;
  cache_read_usd_per_mtok: number | null;
  cache_write_usd_per_mtok: number | null;
  inputs?: string[];
  tools?: boolean;
  structured?: boolean;
  reasoning?: boolean;
};

export type EmbeddingAccount = { id: string; label: string; house: boolean };
export type EmbeddingReindex = { state: string; account_id: string; model: string; total: number; done: number; error: string };
export type EmbeddingSetting = { account: EmbeddingAccount | null; model: string; can_change: boolean; reindex: EmbeddingReindex | null };
export type EmbeddingEstimate = { chunks: number; facts: number; tokens: number; cost_micro_usd: number | null; cost_source: string; account: EmbeddingAccount };

/** Where a price came from. other_provider is another provider's price for the same model, an estimate. */
export type PriceSource = "override" | "provider" | "models_dev" | "other_provider" | "none";

export type PriceRate = "input" | "output" | "cache_read" | "cache_write";

/** The four rates in micro-USD per million tokens; null is not set. */
export type MicroRates = Record<PriceRate, number | null>;

/** A stored price override, with who set it and when. */
export type PriceOverride = MicroRates & { updated_by?: string; updated_at?: string };

/** An override rate more than 20% away from the provider's or models.dev's. */
export type PriceWarning = { rate: PriceRate; override: number; base: number; base_source: PriceSource };

/** GET /api/providers/{id}/pricing: the effective rates, the source of each, the override and its warnings. */
export type ModelPricing = {
  model: string;
  rates: MicroRates;
  sources: Record<PriceRate, PriceSource>;
  lifecycle?: string;
  retires_at?: string;
  /** In tokens. 0 when the catalog does not know it. */
  context_window?: number;
  override?: PriceOverride;
  warnings: PriceWarning[];
};

/** GET /api/providers/{id}/uses: what stops working when the account is turned off. */
export type ProviderUses = { routes: string[]; agents: string[]; automations: string[] };

/**
 * What the composer sends with a line or a retry, as the chat API takes it.
 * The composer sends a route or a pin, never both. A reply uses one level
 * whole: these picks, else the agent's route and model, else the person's
 * saved default, else the automatic order. The pin is one provider account and
 * a model id, and is tried before the route's chain.
 */
export type ChatPicks = {
  agent_id?: string;
  route?: string;
  pin?: { account_id: string; model: string };
  files?: File[];
};

/**
 * A saved profile a person picks in the chat composer: instructions added to
 * the system text, and optionally a route and a model (provider name and model
 * id) it defaults to. Empty strings mean none.
 */
export type AgentProfile = {
  id: string;
  name: string;
  description: string;
  prompt_overlay: string;
  route: string;
  model_provider: string;
  model_id: string;
  /** A switched off agent cannot be picked, and a reply that names it fails. */
  enabled: boolean;
  /** Whether this person can pick it in the chat now: its model, or its route, resolves to something usable. */
  usable: boolean;
  visibility: ProviderVisibility;
  team_ids: string[];
  team_names: string[];
  can_use: boolean;
  can_manage: boolean;
  /** When a task run on this agent stops for a person to approve its plan. */
  plan_approval?: PlanApproval;
  /** The tool classes a task run on this agent may use: shell, file, connector, knowledge, web. */
  tool_classes?: string[];
  connector_ids?: string[];
  knowledge_folder_ids?: string[];
  /** Checks a task result must pass, each one JSON the brain keeps as sent. */
  check_criteria?: unknown[];
};

export type PlanApproval = "always" | "risky" | "never";

/** POST /api/agents. Private when visibility is left out. */
export type AgentInput = {
  name: string;
  description: string;
  prompt_overlay: string;
  route: string;
  model_provider: string;
  model_id: string;
  enabled: boolean;
  visibility?: ProviderVisibility;
  team_ids?: string[];
  /** Left out: risky, and empty lists. */
  plan_approval?: PlanApproval;
  tool_classes?: string[];
  connector_ids?: string[];
  knowledge_folder_ids?: string[];
  check_criteria?: unknown[];
};

/** PATCH /api/agents/{id}. A field left out stays as it is; an empty route or model clears it. */
export type AgentChange = Partial<AgentInput>;

/** POST /api/providers. The api_key is write only: the brain never sends it back. */
export type ProviderAdd = {
  provider: string;
  name: string;
  adapter: string;
  plan_kind: ProviderPlanKind;
  base_url?: string;
  api_key?: string;
  models: string[];
  /** Left out, the account stays private. team_ids is sent only for team. */
  visibility?: ProviderVisibility;
  team_ids?: string[];
};

/** PUT /api/providers/{id}. A field left out stays as it is; an empty base_url clears the saved address, and no api_key keeps the saved key. */
export type ProviderChange = {
  name?: string;
  plan_kind?: ProviderPlanKind;
  base_url?: string;
  api_key?: string;
  models?: string[];
  /** Left out, the sharing stays as it is. team_ids is sent only for team. */
  visibility?: ProviderVisibility;
  team_ids?: string[];
  /** Switches the account on or off. */
  enabled?: boolean;
};

/**
 * POST /api/providers/test. With an id and no api_key the brain tests the
 * saved key and stores the status it finds on that account.
 */
export type ProviderProbe = {
  provider: string;
  adapter?: string;
  plan_kind?: ProviderPlanKind;
  api_key?: string;
  base_url?: string;
  model?: string;
  id?: string;
};

/** POST /api/providers/openrouter/start: where the browser signs in to OpenRouter, and the state its callback carries back. */
export type OpenRouterStart = { auth_url: string; state: string };

/**
 * POST /api/providers/openrouter/finish. The provider, adapter, plan, address and key are
 * the brain's, from the code OpenRouter returned; the name and the sharing are the form's.
 */
export type OpenRouterFinish = {
  state: string;
  code: string;
  name: string;
  visibility: ProviderVisibility;
  team_ids: string[];
};

// Usage: GET /api/usage?range=today|7|30|90
//
// Everything is the signed-in person's own usage. Global providers and models
// appear read-only, marked by scope. Money is whole micro-USD (1 000 000 = one
// dollar) and is divided only where it is shown. Every spend field is null when
// the cost is not known; null is never sent as 0.
export type UsageRange = "today" | 7 | 30 | 90;

/** "hour" buckets for today, "day" buckets for 7, 30 and 90. */
export type UsageBucketUnit = "hour" | "day";

export type UsageProviderShare = {
  spend_micro_usd: number | null;
  requests: number;
  errors: number;
  /** input + output + cache_read + cache_write. */
  tokens: number;
};

export type UsageModelShare = {
  spend_micro_usd: number | null;
  /** input + output + cache_read + cache_write. */
  tokens: number;
};

export type UsageBucket = {
  /**
   * The start of the bucket in the person's time zone, as the server cut it:
   * YYYY-MM-DD for a day, an RFC 3339 time with its offset for an hour.
   */
  at: string;
  requests: number;
  errors: number;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  /** Null when the cost of the bucket is not known. Never 0 for unknown. */
  spend_micro_usd: number | null;
  /** True when part of the spend is an estimate. */
  estimated: boolean;
  /** What subscription and local calls would cost at list price. They are not billed. Null when unknown. */
  list_price_micro_usd: number | null;
  /** Keyed by provider account id. Providers with no calls in the bucket are absent. */
  by_provider: Record<string, UsageProviderShare>;
  /** Keyed by model id. Models with no calls in the bucket are absent. */
  by_model: Record<string, UsageModelShare>;
};

export type UsageProvider = {
  id: string;
  name: string;
  /** "global" rows are shared and read-only; "own" rows belong to the person. */
  scope: "global" | "own";
  /** How the account is paid for: metered, subscription or local. */
  plan_kind: string;
  spend_micro_usd: number | null;
  requests: number;
  errors: number;
  /** End to end latency of a call, in milliseconds. */
  latency_ms: { p50: number; p95: number; p99: number };
};

export type UsageModel = {
  id: string;
  name: string;
  provider_id: string;
  spend_micro_usd: number | null;
  /** input + output + cache_read + cache_write. */
  tokens: number;
};

/** One kind of work: the part of the calls that came from chat, tasks, automations and so on. */
export type UsageSource = {
  source: string;
  requests: number;
  tokens: number;
  spend_micro_usd: number | null;
};

export type UsageTaskModel = {
  model_id: string;
  /** Null when the cost of this model for the task is not known. */
  cost_micro_usd: number | null;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
};

export type UsageTask = {
  task_id: string;
  goal: string;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  /** Null when the cost of the task is not known. Never 0 for unknown. */
  cost_micro_usd: number | null;
  /** The task split by model. Token fields add up to the task's, costs to cost_micro_usd. */
  by_model: UsageTaskModel[];
};

export type Usage = {
  range: UsageRange;
  bucket: UsageBucketUnit;
  /** The zone the buckets are cut in. */
  time_zone: string;
  /** Null when no call in the range has a known cost. */
  spend_micro_usd: number | null;
  /** True when part of the spend is an estimate. */
  estimated: boolean;
  /** Calls in the range with no configured price. They are left out of every spend figure. */
  unpriced_calls: number;
  /** What subscription and local calls would cost at list price. Not billed. Null when unknown. */
  list_price_micro_usd: number | null;
  /** Oldest first. Empty when nothing was recorded in the range. */
  buckets: UsageBucket[];
  providers: UsageProvider[];
  models: UsageModel[];
  sources: UsageSource[];
  tasks: UsageTask[];
};

// Usage limits: GET /api/usage/limits. Monthly, in micro-USD.
export type OwnUsageLimits = {
  /** The person's own limit, or null when none is set. */
  limit_micro_usd: number | null;
  /** The workspace's limit, or null when none is set. */
  workspace_limit_micro_usd: number | null;
  /** Spent so far in the period. A real 0 when nothing was spent. */
  spent_micro_usd: number;
  /** Held for calls still in progress. */
  held_micro_usd: number;
  /** The whole workspace's spend so far in the period. Sent only to a person who holds usage:view. */
  workspace_spent_micro_usd?: number | null;
  /** Held across the workspace for calls in progress. Sent with workspace_spent_micro_usd or not at all. */
  workspace_held_micro_usd?: number | null;
  /** How near the workspace is to its limit. Everyone is sent it, with or without the figures. */
  workspace_band?: WorkspaceBand;
};

export type WorkspaceBand = "none" | "80%" | "reached";

/** One limit with its spend so far. Only people who hold usage:view are sent these. */
export type UsageLimitRow = {
  kind: string;
  subject_id?: string;
  /** Null when the row records spend with no limit set. */
  amount_micro_usd: number | null;
  spent_micro_usd: number;
  held_micro_usd: number;
};

export type UsageLimits = {
  /** The first day of the period the figures cover. */
  period_start: string;
  own: OwnUsageLimits;
  /**
   * Present only for a person who holds usage:view, and then even when empty.
   * The page offers the Workspace tab on exactly this.
   */
  rows?: UsageLimitRow[];
};

/** PUT /api/workspace takes exactly these fields; it refuses any other, updated_at included. */
export type WorkspaceSettingsUpdate = {
  name: string;
  logo_url: string;
  time_zone: string;
  locale: string;
  default_route: string;
  default_agent_id: string | null;
  allow_member_providers: boolean;
  allow_member_routes: boolean;
  allow_member_connectors: boolean;
  allow_member_agents: boolean;
  audit_client_details: boolean;
  sso_required: boolean;
};

/** GET /api/workspace: every workspace setting. Any signed-in person may read it; saving needs settings:manage. */
export type WorkspaceSettings = WorkspaceSettingsUpdate & { updated_at: string };

/** The limits the Workspace page may set. The ceiling belongs to the control plane. */
export type EditableLimitKind = "workspace" | "person_default";

/** One OCSF line from GET /api/audit/events. A field the line leaves out is "". */
export type AuditEvent = {
  /** metadata.uid, the key to dedupe on. */
  uid: string;
  /** metadata.sequence, the position the next page starts after. */
  sequence: number;
  /** Unix milliseconds, UTC. */
  time: number;
  /** api.operation, the audit action. */
  action: string;
  /** status_detail: the outcome, plus ": reason" when there is one. */
  outcome: string;
  actor: string;
  resource: string;
};

export type AuditEventsPage = { events: AuditEvent[]; next: number; more: boolean };

/** The audit log's filters. An empty one is not sent. */
export type AuditFilter = { action: string; outcome: string };

// Workspace usage: GET /api/usage/workspace?range=&group=. Needs usage:view.
export type UsageGroup = "person" | "team" | "agent" | "model" | "provider" | "source";

export type UsageRow = {
  id: string;
  name: string;
  requests: number;
  errors: number;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  reasoning: number;
  tokens: number;
  spend_micro_usd: number | null;
  estimated: boolean;
  unpriced_calls: number;
  list_price_micro_usd: number | null;
};

export type WorkspaceUsage = {
  range: UsageRange;
  bucket: UsageBucketUnit;
  time_zone: string;
  group: UsageGroup;
  spend_micro_usd: number | null;
  estimated: boolean;
  unpriced_calls: number;
  list_price_micro_usd: number | null;
  buckets: UsageBucket[];
  rows: UsageRow[];
};

export class BrainError extends Error {
  readonly status: number;
  readonly error?: string;
  /** The task a refused request still made, when the brain names one. */
  readonly taskId?: string;

  constructor(status: number, error?: string, message?: string, taskId?: string) {
    super(message ?? error ?? `HTTP ${status}`);
    this.name = "BrainError";
    this.status = status;
    this.error = error;
    if (taskId !== undefined) this.taskId = taskId;
  }
}

export interface TestResult {
  ok: boolean;
  latency_ms?: number;
  error?: string;
  model?: string;
  /** The models the provider listed, when a provider test reached its model list. */
  models?: SeenModel[];
}

export interface ApiClient {
  /** True for the brain client, false for a test's stub. */
  readonly live: boolean;
  /**
   * GET /api/tasks and GET /api/tasks/{id}. A task whose sandbox is prepared
   * carries `preparing: {steps, runtime}`: clone, toolchain and probe steps with
   * their state, message and timestamps, and the runtime settings. A task
   * without one has no block.
   */
  listTasks(): Promise<Task[]>;
  /**
   * GET /api/tasks/{id}: the task in full, with its events, subtasks and
   * result. A task the person cannot see is a BrainError 404.
   */
  getTask(taskId: string): Promise<Task>;
  /**
   * GET /api/notifications?limit=N: newest first, at most `limit` (default 50,
   * max 100) and never one that was dismissed. task_id is left out when the
   * notification is about no task.
   */
  listNotifications(options?: { limit?: number }): Promise<AppNotification[]>;
  /** DELETE /api/notifications/{id}: 204, again when it was dismissed already. */
  dismissNotification(id: string): Promise<void>;
  nextPhase(taskId: string): Promise<Task>;
  failTask(taskId: string): Promise<Task>;
  /** POST /api/tasks/{id} {kind: "fund", add}: the brain adds addMicroUsd to the budget it holds. */
  fundTask(taskId: string, addMicroUsd: number): Promise<Task>;
  endTask(taskId: string): Promise<Task>;
  resumeTask(taskId: string): Promise<Task>;
  /**
   * POST /api/tasks/{id}/findings/{seq}/accept, the owner only. A settled
   * finding, a finished task or a verifying one is a BrainError 409.
   */
  acceptFinding(taskId: string, seq: number): Promise<void>;
  /**
   * POST /api/tasks {goal, repo?, tool_classes?} answers 201 {id, status, goal}.
   * Auto-run opens use an agent, a budget in micro-USD, and an idempotency key.
   */
  /** auto.proposalId names the proposal the open dismisses in the same write. */
  createTask(goal: string, repo?: string, auto?: { agentId: string; budgetMicroUsd: number; idempotencyKey: string; proposalId?: string }): Promise<NewTask>;
  defaultAgentId(): Promise<string | null>;
  /** GET /api/workspace `name`. A missing or blank name is refused. */
  workspaceName(): Promise<string>;
  /** GET /api/workspace with every setting. */
  workspace(): Promise<WorkspaceSettings>;
  /**
   * PUT /api/workspace, in the sample only. Live, the Workspace page sends it
   * through memberWrite, so a person with no passkey can confirm their password.
   */
  updateWorkspace(update: WorkspaceSettingsUpdate): Promise<WorkspaceSettings>;
  /** PUT /api/usage/limits {kind, amount_micro_usd}. A null amount clears the limit. */
  setUsageLimit(kind: EditableLimitKind, amountMicroUsd: number | null): Promise<void>;
  /** GET /api/audit/events?after=&limit=50, plus each filter that is set. Needs audit:view. */
  auditEvents(after: number, filter: AuditFilter): Promise<AuditEventsPage>;
  /**
   * POST /api/tasks/{id} {kind: "chat", body}. The message shows up as a task
   * event of type "message".
   */
  postTaskMessage(taskId: string, body: string): Promise<TaskEvent>;
  /**
   * True while the open task's events can be read from the stream
   * (GET /api/tasks/{id}/stream) instead of polling. The stub brain has no
   * stream, so its task pages keep polling.
   */
  readonly taskEventsStream: boolean;
  /**
   * True when the brain tells the page which lists changed (GET /api/stream),
   * so the tasks, approvals and bell polls stop while it is open. The stub
   * brain has none: its pages keep polling.
   */
  readonly accountStream: boolean;
  /**
   * True when the open chat's replies arrive on its event stream
   * (GET /api/chats/{id}/stream). The stub brain has none: its chat page polls.
   */
  readonly chatStream: boolean;
  approvals: {
    /**
     * GET /api/approvals: pending first, newest first, at most 50. A closed row
     * (its task ended while it waited) is never listed.
     */
    list(): Promise<Approval[]>;
    /**
     * POST /api/approvals/{id}/approve. Resumes the task and answers the
     * approval with its new state. 409 when it was decided already or the task
     * no longer waits. answer is required for reason question, an optional
     * note for the agent on stalled, failing, review_limit and unknown, and
     * refused for every other reason.
     */
    approve(id: string, answer?: string): Promise<Approval>;
    /**
     * POST /api/approvals/{id}/deny, with the same refusals as approve. note is
     * what should change in a plan; the brain ignores it for other reasons.
     */
    deny(id: string, note?: string): Promise<Approval>;
  };
  session: {
    get(): Promise<CurrentUser>;
  };
  me: {
    current(): Promise<CurrentUser>;
    signIn(method: "passkey" | "password"): Promise<CurrentUser>;
    dismissPasskeyOffer(): Promise<void>;
    viewAs(role: ViewRole): Promise<CurrentUser>;
    uploadAvatar(file: File): Promise<{ avatar_url: string }>;
    removeAvatar(): Promise<void>;
  };
  passkeys: {
    list(): Promise<Passkey[]>;
    add(name: string): Promise<Passkey>;
    rename(id: string, name: string): Promise<Passkey>;
    remove(id: string): Promise<void>;
  };
  password: {
    set(): Promise<void>;
    change(): Promise<void>;
    remove(): Promise<void>;
  };
  members: {
    list(): Promise<Member[]>;
    invite(input: { email: string; role: InviteRole }): Promise<Member>;
    setRole(id: string, role: WorkspaceRole): Promise<Member>;
    remove(id: string): Promise<void>;
  };
  shares: {
    /** The teams a task can be shared with. Backend: GET /api/teams. */
    teams(): Promise<Team[]>;
    /**
     * GET /api/tasks/{id}/share. Owner first, with names. team_id appears only
     * when the visibility names a team.
     */
    get(taskId: string): Promise<TaskShare>;
    /**
     * PUT /api/tasks/{id}/share. Owner only: anyone else gets a BrainError 403,
     * which is a refusal and not a sign-out. A refused update is a BrainError
     * 422 whose message is written for the person.
     */
    put(taskId: string, update: ShareUpdate): Promise<TaskShare>;
  };
  knowledge: KnowledgeApi;
  tokens: {
    list(): Promise<ApiToken[]>;
    create(input: { name: string; scopes: string[]; days: number }): Promise<CreatedToken>;
    revoke(id: string): Promise<void>;
  };
  connectors: {
    list(): Promise<ConnectorGrant[]>;
    put(grant: ConnectorGrant): Promise<ConnectorGrant>;
    remove(connector: string): Promise<void>;
    test(config: { connector: string; token?: string; endpoint?: string }): Promise<TestResult>;
    rules: {
      /** GET /api/connectors/{id}/rules. 404 when the connector is not connected. */
      get(connector: string): Promise<ConnectorRules>;
      /**
       * PUT /api/connectors/{id}/rules {read?, change?}. A rule that is not
       * sent stays as stored; delete is never sent and stays at ask. 404 when
       * the connector is not connected, 403 for any refused write (a global
       * connector, the member connectors switch, an ended session), 400 for an
       * unknown policy or neither rule. A refusal is a BrainError and does not
       * end the session.
       */
      put(connector: string, rules: ConnectorRulesInput): Promise<ConnectorRules>;
    };
  };
  providers: {
    /** GET /api/providers: accounts this person may see, own first, each by name. */
    list(): Promise<ProviderAccount[]>;
    /**
     * POST /api/providers. 422 and 409 carry a plain sentence in BrainError.error;
     * 503 means the server holds no master key, so keys cannot be saved.
     */
    add(input: ProviderAdd): Promise<ProviderAccount>;
    /**
     * POST /api/providers/openrouter/start. 503 when the server cannot save keys or has no
     * public address for OpenRouter to return the browser to.
     */
    openRouterStart(): Promise<OpenRouterStart>;
    /**
     * POST /api/providers/openrouter/finish. 400 when the sign-in is unknown, spent, expired
     * or another person's; 502 when OpenRouter issued no key.
     */
    openRouterFinish(input: OpenRouterFinish): Promise<ProviderAccount>;
    /** PUT /api/providers/{id}. 403 for a workspace account. */
    update(id: string, input: ProviderChange): Promise<ProviderAccount>;
    /** DELETE /api/providers/{id}. 409 "Used by route ..." while a route links to it. */
    remove(id: string): Promise<void>;
    /**
     * POST /api/providers/test. A problem the person can fix is an answer
     * ({ok: false, error}); 429 after 10 tests a minute is a BrainError.
     */
    test(config: ProviderProbe): Promise<TestResult>;
    /** GET /api/providers/vendors: the vendors the picker offers, in picker order. */
    vendors(): Promise<ProviderVendor[]>;
    /** GET /api/providers/catalog?vendor=: the vendor's models.dev rows. */
    catalog(vendor: string): Promise<CatalogModel[]>;
    /** GET /api/providers/{id}/models: the models the account's last saved test found. */
    models(id: string): Promise<SeenModel[]>;
    /** GET /api/providers/{id}/pricing?model=: the price of one model and where it came from. */
    pricing(id: string, model: string): Promise<ModelPricing>;
    /** GET /api/providers/{id}/uses: the routes, agents and automations that use the account. */
    uses(id: string): Promise<ProviderUses>;
    /** PUT /api/providers/{id}/overrides. 403 without settings:manage. */
    setPrice(id: string, model: string, rates: MicroRates): Promise<ModelPricing>;
    /** DELETE /api/providers/{id}/overrides. 403 without settings:manage. */
    clearPrice(id: string, model: string): Promise<ModelPricing>;
    /** PUT /api/providers/{id}/pricing-map. 403 without settings:manage. */
    setPricingMap(id: string, pricing_provider: string | undefined, models: Record<string, string | null>): Promise<void>;
  };
  embedding: {
    get(): Promise<EmbeddingSetting>;
    estimate(input: { account_id: string; model: string }): Promise<EmbeddingEstimate>;
    update(input: { account_id: string; model: string }): Promise<void>;
  };
  agents: {
    /** GET /api/agents: the person's own agents first, then the workspace's, each by name. */
    list(): Promise<AgentProfile[]>;
    /** POST /api/agents. 422 and 409 carry a plain sentence in BrainError.error. */
    create(input: AgentInput): Promise<AgentProfile>;
    /** PATCH /api/agents/{id}. 403 for a workspace agent a member may not change. */
    update(id: string, input: AgentChange): Promise<AgentProfile>;
    /** DELETE /api/agents/{id}. */
    remove(id: string): Promise<void>;
  };
  chats: {
    /** GET /api/chats, newest activity first, or the server's matches for the trimmed query. */
    list(query?: string): Promise<ChatSummary[]>;
    /** POST /api/chats. An empty chat titled "New chat". */
    create(): Promise<ChatSummary>;
    /** GET /api/chats/{id}. Lines are oldest first. */
    get(id: string): Promise<Chat>;
    /**
     * POST /api/chats/{id} with {body, agent_id, route, pin}. Resolves once the
     * line is stored (202); the picks are the composer's, each left out for Auto.
     * On the stub an assistant line follows a moment later; the brain's reply
     * arrives on the chat stream.
     */
    send(id: string, body: string, picks?: ChatPicks): Promise<void>;
    /**
     * POST /api/chats/{id}/lines/{line}/retry with the picks as one JSON
     * object: asks again for the reply a failed line left unanswered, on the
     * picks made now (202).
     */
    retry(id: string, lineId: string, picks: ChatPicks): Promise<void>;
    /** POST /api/chats/{id}/stop. Ends the reply that is streaming or waiting. */
    stop(id: string): Promise<void>;
    /**
     * POST /api/chats/{id}/holds/{hold}/approve (202). Sends {allow_for_chat: true}
     * only when allowForChat, else no body. May ask for a passkey first.
     */
    approveHold(id: string, holdId: string, allowForChat: boolean): Promise<void>;
    /** POST /api/chats/{id}/holds/{hold}/deny with no body (202). */
    denyHold(id: string, holdId: string): Promise<void>;
    /** GET /api/chats/{id}/allowances: the tools the viewer allowed for this chat, oldest first. */
    listAllowances(id: string): Promise<ChatAllowance[]>;
    /** DELETE /api/chats/{id}/allowances/{tool} (204). The next reply asks again before it uses the tool. */
    revokeAllowance(id: string, tool: string): Promise<void>;
    /**
     * POST /api/chats/{id}/branch. Copies the chat up to one line into a new
     * private chat. retry asks for a new reply on the cloned user line.
     */
    branch(id: string, upToLineId: string, opts?: { retry?: boolean; picks?: ChatPicks }): Promise<ChatSummary>;
    /** GET /api/chats/{id}/share. Owner first, with names and private_read flag. */
    getShare(id: string): Promise<TaskShare>;
    /** PUT /api/chats/{id}/share. Owner only; 409 while a reply run is active. */
    putShare(id: string, update: ShareUpdate): Promise<TaskShare>;
    /** PATCH /api/chats/{id}: rename the chat title (1..60 runes). */
    rename(id: string, title: string): Promise<ChatSummary>;
    /** DELETE /api/chats/{id}. */
    remove(id: string): Promise<void>;
    /**
     * True while an assistant line is written on its own after a send, so a
     * reply is worth waiting for: the stub's is, the brain's is not yet.
     */
    readonly repliesLater: boolean;
  };
  // Models and routes. Every signed-in person can read both. Each row carries
  // scope: global rows are read-only for everyone, own rows belong to the person.
  gateway: {
    /** GET /api/gateway/routes */
    routes(): Promise<GatewayRoute[]>;
    /** POST /api/gateway/routes: a new private chat route. A refusal is a BrainError with the text to show. */
    createRoute(input: RouteCreate): Promise<GatewayRoute>;
    /** PATCH /api/gateway/routes/{id}: name and ordered steps. A refusal is a BrainError with the text to show. */
    updateRoute(id: string, input: RouteUpdate): Promise<GatewayRoute>;
    /** PUT /api/gateway/routes/{id}/share: who may use the route. */
    shareRoute(id: string, share: RouteShare): Promise<GatewayRoute>;
    /** DELETE /api/gateway/routes/{id}. */
    removeRoute(id: string): Promise<void>;
  };
  models: {
    /** GET /api/models/roles: what each model role would use for this person now. */
    roles(): Promise<ModelRole[]>;
    /** PUT /api/chat/default. 400 carries the sentence to show in BrainError.error. */
    setChatDefault(choice: ChatDefaultChoice): Promise<void>;
    /** DELETE /api/chat/default with an empty body: chat goes back to automatic. */
    clearChatDefault(): Promise<void>;
  };
  /** GET /api/usage?range=today|7|30|90 */
  usage(range: UsageRange): Promise<Usage>;
  /** GET /api/usage/limits: the person's monthly limits and spend so far. */
  usageLimits(): Promise<UsageLimits>;
  /**
   * GET /api/usage/workspace?range=&group=: the workspace's usage grouped. A
   * person without usage:view gets a BrainError 403.
   */
  workspaceUsage(range: UsageRange, group: UsageGroup): Promise<WorkspaceUsage>;

  /** Files a task produced: GET /api/tasks/{id}/artifacts and GET /api/artifacts/{id}/download. */
  artifacts: ArtifactsApi;
}

export const TASKS_KEY = ["tasks"] as const;
export const APPROVALS_KEY = ["approvals"] as const;
export const NOTIFICATIONS_KEY = ["notifications"] as const;
export const SESSION_KEY = ["session"] as const;
export const PASSKEYS_KEY = ["passkeys"] as const;
export const MEMBERS_KEY = ["members"] as const;
export const TEAMS_KEY = ["teams"] as const;
export const TOKENS_KEY = ["tokens"] as const;
export const CONNECTORS_KEY = ["connectors"] as const;
export const PROVIDERS_KEY = ["providers"] as const;
export const AGENTS_KEY = ["agents"] as const;
export const CHATS_KEY = ["chats"] as const;

export const USAGE_KEY = ["usage"] as const;

export function usageQueryKey(range: UsageRange) {
  return [...USAGE_KEY, range] as const;
}

export function usageLimitsQueryKey() {
  return [...USAGE_KEY, "limits"] as const;
}

export function workspaceUsageQueryKey(range: UsageRange, group: UsageGroup) {
  return [...USAGE_KEY, "workspace", range, group] as const;
}

export function tasksQueryKey() {
  return TASKS_KEY;
}

/**
 * One task in full. It sits under TASKS_KEY, so invalidating the task list
 * invalidates every open task with it.
 */
export function taskQueryKey(taskId: string) {
  return [...TASKS_KEY, taskId] as const;
}

export function approvalsQueryKey() {
  return APPROVALS_KEY;
}

export function notificationsQueryKey() {
  return NOTIFICATIONS_KEY;
}

export function meQueryKey() {
  return SESSION_KEY;
}

export function connectorsQueryKey() {
  return CONNECTORS_KEY;
}

export function connectorRulesQueryKey(connector: string) {
  return [...CONNECTORS_KEY, "rules", connector] as const;
}

export function providersQueryKey() {
  return PROVIDERS_KEY;
}

export function providerVendorsQueryKey() {
  return [...PROVIDERS_KEY, "vendors"] as const;
}

export function providerCatalogQueryKey(vendor: string) {
  return [...PROVIDERS_KEY, "catalog", vendor] as const;
}

export function providerModelsQueryKey(id: string) {
  return [...PROVIDERS_KEY, id, "models"] as const;
}

export function providerPricingQueryKey(id: string, model: string) {
  return [...PROVIDERS_KEY, id, "pricing", model] as const;
}

export const EMBEDDING_SETTING_KEY = ["settings", "embedding"] as const;

export function embeddingSettingQueryKey() {
  return EMBEDDING_SETTING_KEY;
}

export function agentsQueryKey() {
  return AGENTS_KEY;
}

export const GATEWAY_ROUTES_KEY = ["gateway", "routes"] as const;
export const MODEL_ROLES_KEY = ["models", "roles"] as const;

export function gatewayRoutesQueryKey() {
  return GATEWAY_ROUTES_KEY;
}

export function modelRolesQueryKey() {
  return MODEL_ROLES_KEY;
}

export function sessionQueryKey() {
  return SESSION_KEY;
}

export function passkeysQueryKey() {
  return PASSKEYS_KEY;
}

export function membersQueryKey() {
  return MEMBERS_KEY;
}

export function shareQueryKey(taskId: string) {
  return ["share", taskId] as const;
}

export function teamsQueryKey() {
  return TEAMS_KEY;
}

export function tokensQueryKey() {
  return TOKENS_KEY;
}

export const KNOWLEDGE_FOLDERS_KEY = ["knowledge", "folders"] as const;
export const KNOWLEDGE_SEARCH_KEY = ["knowledge", "search"] as const;

export function knowledgeFoldersQueryKey() {
  return KNOWLEDGE_FOLDERS_KEY;
}

export function knowledgeSourcesQueryKey(folderId: string) {
  return ["knowledge", "sources", folderId] as const;
}

export function knowledgeSearchQueryKey(folderId: string, query: string) {
  return ["knowledge", "search", folderId, query] as const;
}

export function chatsQueryKey(query?: string) {
  const q = query?.trim() ?? "";
  return q === "" ? CHATS_KEY : ([...CHATS_KEY, { q }] as const);
}

export function chatQueryKey(id: string) {
  return ["chat", id] as const;
}

export function chatShareQueryKey(chatId: string) {
  return ["chat-share", chatId] as const;
}

export function chatAllowancesQueryKey(chatId: string) {
  return ["chat-allowances", chatId] as const;
}

export const ARTIFACTS_KEY = ["artifacts"] as const;

export function taskArtifactsQueryKey(taskId: string) {
  return [...ARTIFACTS_KEY, "task", taskId] as const;
}

export function artifactTextQueryKey(id: string) {
  return [...ARTIFACTS_KEY, "text", id] as const;
}

export function artifactDiffQueryKey(id: string) {
  return [...ARTIFACTS_KEY, "diff", id] as const;
}

export function useWrite<TData, TVariables = void>(
  write: (variables: TVariables) => Promise<TData>,
  keys: readonly (readonly unknown[])[],
  options?: {
    shown?: boolean;
    /** The success message the shell shows; null or none shows nothing. */
    done?: string | ((data: TData, variables: TVariables) => string | null);
    onSuccess?: (data: TData, variables: TVariables) => void | Promise<void>;
    onError?: (error: Error, variables: TVariables) => void | Promise<void>;
  },
) {
  const queryClient = useQueryClient();
  return useMutation<TData, Error, TVariables>({
    mutationFn: write,
    meta: {
      shown: options?.shown ?? false,
      done: options?.done,
      keys,
    },
    onSuccess: async (data, variables) => {
      for (const key of keys) {
        await queryClient.invalidateQueries({ queryKey: key });
      }
      await options?.onSuccess?.(data, variables);
    },
    onError: async (error, variables) => {
      await options?.onError?.(error, variables);
    },
  });
}

/** Where a member's dismissal of the passkey offer is kept between page loads. */
export function passkeyOfferStorageKey(memberId: string): string {
  return `upmo-passkey-offer-dismissed:${memberId}`;
}

/**
 * Whether a person dismissed the passkey offer in this browser. There is no
 * brain route for it, so both clients keep it here. A dismissal is kept in
 * memory too, for when storage is blocked.
 */
export function passkeyOffer() {
  const dismissedHere = new Set<string>();
  return {
    dismissed(memberId: string): boolean {
      if (dismissedHere.has(memberId)) return true;
      try {
        return localStorage.getItem(passkeyOfferStorageKey(memberId)) === "1";
      } catch {
        return false;
      }
    },
    dismiss(memberId: string) {
      dismissedHere.add(memberId);
      try {
        localStorage.setItem(passkeyOfferStorageKey(memberId), "1");
      } catch {
        // Storage is blocked: the offer stays dismissed for this page only.
      }
    },
    // A new sign-in starts fresh: the brain decides again whether to offer a passkey.
    clear(memberId: string) {
      dismissedHere.delete(memberId);
      try {
        localStorage.removeItem(passkeyOfferStorageKey(memberId));
      } catch {
        // Storage is blocked: only the in-page flag was kept.
      }
    },
  };
}

const ApiContext = createContext<ApiClient | null>(null);

export function ApiProvider({ client, children }: { client: ApiClient; children: ReactNode }) {
  return <ApiContext.Provider value={client}>{children}</ApiContext.Provider>;
}

export function useApi(): ApiClient {
  const api = useContext(ApiContext);
  if (!api) throw new Error("API client missing");
  return api;
}
