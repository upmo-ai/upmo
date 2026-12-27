import { useMutation, useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, useState, type ReactNode } from "react";

import {
  canChangeOwnerRole,
  canEditSharing,
  canManageMembers,
  canRemovePasskey,
  canRemovePassword,
  isAllowedScope,
  isGrantableShareLevel,
  isInviteRole,
  isViewRole,
  lastOwnerReason,
  lastPasskeyReason,
  lastPasswordReason,
  ownerLockReason,
} from "../features/identity/rules";
import type {
  ApiToken,
  CreatedToken,
  CurrentUser,
  InviteRole,
  Member,
  Passkey,
  ShareGrant,
  ShareUpdate,
  SignInMethod,
  TaskShare,
  TaskVisibility,
  Team,
  ViewRole,
  WorkspaceRole,
} from "../features/identity/types";
import { createArtifactsStub } from "../features/artifacts/stub";
import type { ArtifactsApi } from "../features/artifacts/types";
import { createKnowledgeStub } from "../features/knowledge/stub";
import type { KnowledgeApi } from "../features/knowledge/types";
import { createChatsStub } from "../features/chat/stub";
import { pickableAgents } from "../features/chat/picks";
import { stubLimits, usageFor, workspaceUsageFor } from "../features/usage/stub";
import { formatMicroUsd } from "../features/usage/format";
import type { Chat, ChatAllowance, ChatSummary } from "../features/chat/types";
import { sampleRoutes } from "../features/models/sample";
import type {
  ChatDefaultChoice,
  GatewayRoute,
  ModelRole,
  RouteCreate,
  RouteHop,
  RouteHopInput,
  RouteShare,
  RouteUpdate,
} from "../features/models/types";
import type { Approval, AppNotification } from "../features/notifications/types";
import { goalProblem, messageProblem, repoProblem, taskBudgetMax } from "../features/tasks/rules";
import { workspaceName } from "../features/workspaces/workspace";
import {
  finishPreparing,
  preparingProbeFailed,
  preparingReady,
  preparingReadyBare,
  preparingRunning,
} from "../features/tasks/preparing-sample";
import {
  messageEventType,
  phases,
  type NewTask,
  type Phase,
  type Task,
  type TaskEvent,
} from "../features/tasks/types";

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

export type ConnectorRulesInput = {
  read: RulePolicy;
  change: RulePolicy;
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
};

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
  /** True for the brain client, false for the stub. Only a dev build with VITE_UPMO_STUB=1 builds the stub. */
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
       * PUT /api/connectors/{id}/rules {read, change}. Delete is not sent: it
       * stays at ask. 404 when the connector is not connected, 403 for a global
       * connector, 400 for an unknown policy. A refusal is a BrainError and
       * does not end the session.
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
    onSuccess?: (data: TData, variables: TVariables) => void | Promise<void>;
    onError?: (error: Error, variables: TVariables) => void | Promise<void>;
  },
) {
  const queryClient = useQueryClient();
  return useMutation<TData, Error, TVariables>({
    mutationFn: write,
    meta: {
      shown: options?.shown ?? false,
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

/** JSON round-trip so a caller cannot change the stored record. */
function copy<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

const taskFixtures: Task[] = [
  {
    id: "aster-digest",
    title: "Daily finance digest",
    status: "Needs approval",
    phase: "Planning",
    result: "The daily finance digest is ready.",
    detail: "Send the daily finance digest.",
    cost: "US$2.10",
    tokens: 38200,
    spendLimit: "US$5.00",
    spentMicroUsd: 2_100_000,
    budgetMicroUsd: 5_000_000,
    pausePercent: 90,
    runNumber: 14,
    model: "gpt-5.2",
    engine: "Upmo",
    startedAt: "08:00",
    deliveryChannel: "#finance on Slack",
    deliveryWhen: "After the task is done",
    sources: ["Finance mailbox", "finance-policies", "vendor-contracts"],
    runHistory: [
      { run: 13, status: "Failed" },
      { run: 12, status: "Done" },
    ],
    artifacts: [
      {
        id: "digest-draft",
        name: "digest-draft.md",
        kind: "markdown",
        size: "2.8 KB",
        time: "08:03",
        content: `## October invoices over threshold

Three of 31 invoices are over €1,000. Total spend this month is **€18,420**.

- Hetzner: €2,140, due 24 Oct
- Vercel: €1,310, due 28 Oct
- Acme Design: €1,050, due 31 Oct

Draft. Upmo sends it to finance after approval.`,
      },
      {
        id: "invoices-oct",
        name: "invoices-oct.csv",
        kind: "csv",
        size: "12 KB",
        time: "08:01",
        content: `Vendor,Amount,Due
Hetzner,€2,140.00,24 Oct
Vercel,€1,310.00,28 Oct
Acme Design,€1,050.00,31 Oct
GitHub,€420.00,1 Nov
Linear,€192.00,3 Nov`,
      },
    ],
    events: [
      { id: "e1", time: "08:00:00", phase: "Preparing", message: "Task started by an automation" },
      { id: "e2", time: "08:00:02", phase: "Preparing", message: "Found 2 facts in memory", detail: ["Hetzner invoices arrive on the 20th of each month.", "Finance wants invoices over €1,000 flagged."] },
      { id: "e3", time: "08:00:04", phase: "Preparing", message: "Files ready: 2 sources read", detail: ["Finance mailbox", "finance-policies"] },
      { id: "e4", time: "08:00:16", phase: "Planning", message: "Plan written: 4 steps", detail: ["1. Fetch October invoices", "2. Extract vendor, amount, due date", "3. Match contracts and flag over threshold", "4. Write the digest and email finance"] },
      { id: "e5", time: "08:01:02", phase: "Working", message: "Step 1 of 4 · Fetch October invoices" },
      { id: "e6", time: "08:01:15", phase: "Working", message: "Model turn done · 12.9 s · Upmo · gpt-5.2 · 6 tool calls" },
      { id: "e7", time: "08:01:16", phase: "Working", message: "Artifact saved: invoices-oct.csv" },
      { id: "e8", time: "08:02:51", phase: "Working", message: "Model turn done · 9.4 s · Upmo · gpt-5.2 · 1 tool call", tools: [{ id: "t1", name: "write_artifact", status: "success", args: { name: "digest-draft.md", kind: "markdown" }, result: { saved: true, size: "2.8 KB" }, duration: "0.4 s" }] },
      { id: "e9", time: "08:03:05", phase: "Working", message: "Artifact saved: digest-draft.md" },
      { id: "e10", time: "08:03:06", phase: "Working", message: "Approval asked: email to 3 external recipients", detail: ["ap@hetzner.com", "billing@vercel.com", "lead@acme.example"] },
    ],
    subtasks: [{ id: "digest-figures", title: "Pull yesterday's figures", status: "Needs approval" }],
    preparing: preparingReady,
  },
  {
    id: "aster-mail",
    title: "Mail triage",
    status: "Working",
    phase: "Preparing",
    result: "Mail triage is finished.",
    detail: "Sort the morning mail.",
    cost: "US$0.45",
    tokens: 8900,
    spendLimit: "US$2.00",
    spentMicroUsd: 450_000,
    budgetMicroUsd: 2_000_000,
    pausePercent: 85,
    runNumber: 3,
    model: "gpt-5.2",
    engine: "Upmo",
    startedAt: "08:15",
    deliveryChannel: "#general on Slack",
    deliveryWhen: "After the task is done",
    sources: ["Support mailbox", "mail-rules"],
    runHistory: [
      { run: 2, status: "Done" },
      { run: 1, status: "Done" },
    ],
    artifacts: [
      {
        id: "triage-notes",
        name: "triage-notes.md",
        kind: "markdown",
        size: "1.4 KB",
        time: "08:16",
        content: `## Morning Mail Triage

- 24 messages checked
- 3 invoices forwarded to finance
- 2 tickets escalated to tier 2`,
      },
    ],
    events: [
      { id: "em1", time: "08:15:00", phase: "Preparing", message: "Started mail triage" },
      { id: "em2", time: "08:15:05", phase: "Preparing", message: "Connected to Support mailbox" },
    ],
    subtasks: [
      {
        id: "mail-read",
        title: "Read the mailbox",
        status: "Done",
        children: [{ id: "mail-flag", title: "Flag the invoices", status: "Working" }],
      },
      { id: "mail-draft", title: "Draft the replies", status: "Working" },
    ],
    preparing: preparingRunning,
  },
  {
    id: "aster-done",
    title: "File the receipts",
    status: "Done",
    phase: "Verifying",
    result: "The receipts are filed.",
    detail: "File the receipts for Kodeeo Limited.",
    cost: "US$1.20",
    tokens: 24100,
    spendLimit: "US$3.00",
    spentMicroUsd: 1_200_000,
    budgetMicroUsd: 3_000_000,
    pausePercent: 90,
    runNumber: 8,
    model: "gpt-5.2",
    engine: "Upmo",
    startedAt: "07:30",
    deliveryChannel: "Accounting drive",
    deliveryWhen: "Immediately",
    sources: ["Receipts folder"],
    runHistory: [
      { run: 7, status: "Done" },
      { run: 6, status: "Done" },
    ],
    artifacts: [
      {
        id: "receipts-filed",
        name: "receipts-filed.csv",
        kind: "csv",
        size: "8.5 KB",
        time: "07:32",
        content: `Receipt ID,Category,Amount
REC-001,Travel,€84.50
REC-002,Software,€49.00
REC-003,Meals,€32.00`,
      },
    ],
    events: [
      { id: "ed1", time: "07:30:00", phase: "Preparing", message: "Task started by you" },
      { id: "ed2", time: "07:30:04", phase: "Preparing", message: "Files ready: 1 source read", detail: ["Receipts folder"] },
      { id: "ed3", time: "07:30:16", phase: "Planning", message: "Plan written: 2 steps", detail: ["1. Read each receipt", "2. File it under its category"] },
      { id: "ed4", time: "07:31:02", phase: "Working", message: "Step 1 of 2 · Read each receipt" },
      { id: "ed5", time: "07:32:10", phase: "Working", message: "Artifact saved: receipts-filed.csv" },
      { id: "ed6", time: "07:32:40", phase: "Verifying", message: "Checks passed: 3 of 3 receipts filed" },
    ],
    preparing: preparingReadyBare,
  },
  {
    id: "aster-failed",
    title: "Weekly close",
    status: "Failed",
    phase: "Verifying",
    result: "",
    detail: "Close the week for Kodeeo Limited.",
    cost: "US$0.85",
    tokens: 14300,
    spendLimit: "US$5.00",
    spentMicroUsd: 850_000,
    budgetMicroUsd: 5_000_000,
    pausePercent: 90,
    runNumber: 5,
    model: "gpt-5.2",
    engine: "Upmo",
    startedAt: "06:00",
    deliveryChannel: "#finance on Slack",
    deliveryWhen: "On error",
    sources: ["Ledger database"],
    runHistory: [{ run: 4, status: "Done" }],
    events: [
      { id: "ef1", time: "06:00:00", phase: "Preparing", message: "Task started by an automation" },
      { id: "ef2", time: "06:00:05", phase: "Preparing", message: "Files ready: 1 source read", detail: ["Ledger database"] },
      { id: "ef3", time: "06:00:18", phase: "Planning", message: "Plan written: 3 steps", detail: ["1. Pull the week's entries", "2. Reconcile the accounts", "3. Close the period"] },
      { id: "ef4", time: "06:01:30", phase: "Working", message: "Step 2 of 3 · Reconcile the accounts" },
      { id: "ef5", time: "06:03:12", phase: "Verifying", message: "Check failed: 2 accounts do not reconcile" },
    ],
    preparing: preparingReadyBare,
  },
  {
    id: "aster-probe",
    title: "Fix the flaky login test",
    status: "Failed",
    phase: "Preparing",
    result: "",
    detail: "Find out why the login test fails now and then.",
    cost: "US$0.02",
    tokens: 600,
    spendLimit: "US$3.00",
    spentMicroUsd: 20_000,
    budgetMicroUsd: 3_000_000,
    pausePercent: 90,
    runNumber: 1,
    model: "gpt-5.2",
    engine: "Upmo",
    startedAt: "09:10",
    sources: ["upmo-ai/upmo"],
    events: [
      { id: "ep1", time: "09:10:00", phase: "Preparing", message: "Task started by you" },
      { id: "ep2", time: "09:10:05", phase: "Preparing", message: "Probe failed: the work directory is not writable" },
    ],
    preparing: preparingProbeFailed,
  },
];

const notificationFixtures: AppNotification[] = [
  { id: "aster-failed", kind: "failed", title: "Weekly close failed", taskId: "aster-failed" },
  { id: "aster-finished", kind: "finished", title: "Mail triage done", taskId: "aster-mail" },
  { id: "aster-proposal", kind: "proposal", title: "Archive the filed receipts", taskId: "aster-done" },
  { id: "aster-question", kind: "question", title: "Question about the budget" },
];

const approvalFixtures: Approval[] = [
  {
    id: "aster-approval",
    taskId: "aster-digest",
    title: "Approve the digest",
    action: "Send the daily finance digest",
    reason: "plan",
    state: "pending",
    preview: "",
    untrustedOrigin: false,
    calls: [],
  },
];

const memberSeed: Member[] = [
  {
    id: "ada",
    name: "Ada Okonkwo",
    email: "ada@aster.example",
    role: "owner",
    teams: ["Finance"],
  },
  {
    id: "sam",
    name: "Sam Rivera",
    email: "sam@aster.example",
    role: "admin",
    teams: ["Finance"],
  },
  {
    id: "lee",
    name: "Lee Chen",
    email: "lee@aster.example",
    role: "member",
    teams: ["Ops"],
  },
  {
    id: "noor",
    name: "Noor Ali",
    email: "noor@aster.example",
    role: "viewer",
    teams: ["Ops"],
  },
];

const teamFixtures: Team[] = [
  { id: "finance", name: "Finance" },
  { id: "ops", name: "Ops" },
];

const viewPersona: Record<ViewRole, string> = {
  admin: "sam",
  member: "lee",
  viewer: "noor",
};

interface StoredShare {
  visibility: TaskVisibility;
  members: ShareGrant[];
}

function asterShare(): StoredShare {
  return {
    visibility: "private",
    members: [
      { subject_type: "person", subject_id: "sam", role: "owner" },
      { subject_type: "person", subject_id: "lee", role: "viewer" },
    ],
  };
}

// Verifying is the last step a person can ask for. The checks decide when a
// task is Done, so advancing from Verifying is refused, as the backend does.
function blocked(task: Task, approvals: Approval[]) {
  if (task.status === "Needs approval" || task.status === "Done" || task.status === "Failed") {
    return true;
  }
  if (task.phase === "Verifying") return true;
  return approvals.some((item) => item.taskId === task.id && item.state === "pending");
}

function advance(task: Task) {
  const index = phases.indexOf(task.phase);
  if (index < 0 || index >= phases.length - 1) return;
  // Leaving Preparing means every step ran, so the payload no longer says one is waiting.
  if (task.phase === "Preparing" && task.preparing) finishPreparing(task.preparing);
  task.phase = phases[index + 1] as Phase;
  task.status = "Working";
}

function clock(date: Date) {
  return date.toTimeString().slice(0, 8);
}

function isVisibility(value: string): value is TaskVisibility {
  return value === "private" || value === "team" || value === "everyone";
}

/** The session's person, named by the brain when it answers one. */
function asPerson(user: CurrentUser, userId: string | undefined): CurrentUser {
  return userId ? { ...user, memberId: userId } : user;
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

export interface StubOptions {
  /** How long the stub takes to write an assistant reply, in milliseconds. */
  replyDelayMs?: number;
  knowledgeIngestMs?: number;
  /** Start with no usage recorded, so the usage page shows its empty states. */
  emptyUsage?: boolean;
  /** Replace the monthly limits the usage page reads. */
  usageLimits?: UsageLimits;
  /** Runner tasks the stub creates start out waiting for their subtasks. */
  awaitingSubtasks?: boolean;
}

export function createStubApi(options: StubOptions = {}): ApiClient {
  const tasks = copy(taskFixtures).map((task): Task => ({ ...task, can_edit: true }));
  const autoOpens = new Map<string, { input: string; task: NewTask }>();
  let notifications = copy(notificationFixtures);
  let approvals = copy(approvalFixtures);
  const members = copy(memberSeed);
  const teams = copy(teamFixtures);
  const shares: Record<string, StoredShare> = {
    "aster-digest": asterShare(),
    "aster-mail": {
      visibility: "team",
      members: [
        { subject_type: "person", subject_id: "sam", role: "owner" },
        { subject_type: "team", subject_id: "finance", role: "editor" },
      ],
    },
    "aster-done": asterShare(),
    "aster-failed": asterShare(),
    "aster-probe": asterShare(),
  };
  const passkeys: Passkey[] = [
    {
      id: "pk-laptop",
      name: "Laptop",
      added: "2026-09-01T00:00:00.000Z",
      lastUsed: "2026-10-28T00:00:00.000Z",
    },
  ];
  const tokens: ApiToken[] = [];
  let chatDefault: ChatDefaultChoice | null = null;
  // Routes the stub may change: a copy of the sample, so one stub never changes another.
  const gatewayRoutes: GatewayRoute[] = copy(sampleRoutes);
  let nextLink = 1;
  let nextRoute = 1;

  /** The route to change, or the refusal the brain would send. */
  const routeToChange = (id: string): GatewayRoute => {
    const route = gatewayRoutes.find((item) => item.id === id);
    if (!route) throw new BrainError(404, "Not found.");
    if (route.installed || !route.can_manage) throw new BrainError(403, "This route cannot be changed.");
    return route;
  };

  /** A kept step keeps everything the route stored; a new one gets a link id. */
  const storedHops = (route: GatewayRoute, items: readonly RouteHopInput[]): RouteHop[] => {
    const known = new Map(route.hops.map((hop) => [hop.link_id, hop]));
    return items.map((item) => {
      if ("link_id" in item) {
        const kept = known.get(item.link_id);
        if (!kept) throw new BrainError(422, "Choose steps from this route.");
        return { ...kept, position: item.position };
      }
      nextLink += 1;
      return {
        position: item.position,
        adapter: "stub",
        model: item.model,
        weight: 1,
        retry: 0,
        account_id: item.account_id,
        link_id: `stub-link-${nextLink}`,
        unavailable: false,
      };
    });
  };
  const connectorGrants: ConnectorGrant[] = [
    {
      connector: "github",
      scope: "own",
      resource_scope: "all",
      resource_ids: [],
      changes: "ask",
    },
    {
      connector: "slack",
      scope: "own",
      resource_scope: "these",
      resource_ids: ["#general", "#engineering"],
      changes: "allow",
    },
    {
      connector: "google-drive",
      scope: "global",
      resource_scope: "all",
      resource_ids: [],
      changes: "ask",
    },
  ];
  // The stored read rule per connector. The change rule is the grant's own
  // changes policy, so the card and the rules never disagree. A connector with
  // no stored read rule reads as the server decides it: allowed.
  const connectorReadRules = new Map<string, RulePolicy>([["github", "allow"]]);
  const connectorSlug = /^[a-z][a-z0-9-]{0,63}$/;
  const rulePolicies: readonly string[] = ["allow", "ask", "block"];

  function connectorGrantFor(connector: string): ConnectorGrant {
    if (!connectorSlug.test(connector)) throw new BrainError(400, "bad_request", "Unknown connector.");
    const grant = connectorGrants.find((item) => item.connector === connector);
    if (!grant) throw new BrainError(404, "not_found", "That connector is not connected.");
    return grant;
  }

  function connectorRulesFor(connector: string): ConnectorRules {
    const grant = connectorGrantFor(connector);
    return {
      read: connectorReadRules.get(connector) ?? "allow",
      change: grant.changes,
      delete: "ask",
    };
  }

  function ownConnectorFor(connector: string): ConnectorGrant {
    const grant = connectorGrantFor(connector);
    if (grant.scope === "global") {
      throw new BrainError(403, "forbidden", "Global connectors are managed by the workspace.");
    }
    return grant;
  }
  // The usable models of an account, as the brain's rule answers them: the
  // person may use the account, it is Connected, and it lists the model. The
  // stub keeps its accounts truthful with the same rule.
  const withUsable = (account: Omit<ProviderAccount, "usable" | "usable_models">): ProviderAccount => {
    const on = account.enabled !== false && account.can_use && account.status === "Connected";
    const usable_models = on ? [...account.models] : [];
    return { ...account, usable: usable_models.length > 0, usable_models };
  };
  // The stub has no OpenRouter to sign in to, and refuses as a server with no public address does.
  const noOpenRouter = () => Promise.reject(new BrainError(503, "OpenRouter sign-in is not set up on this server."));
  // Sample vendors for a session with no brain. The brain's GET
  // /api/providers/vendors is the real list.
  const providerVendors: ProviderVendor[] = [
    { key: "anthropic", name: "Anthropic", adapter: "anthropic", default_base_url: "https://api.anthropic.com", suggested_plan: "metered" },
    { key: "openai", name: "OpenAI", adapter: "openai_compat", default_base_url: "https://api.openai.com", suggested_plan: "metered" },
    { key: "ollama", name: "Ollama", adapter: "openai_compat", default_base_url: "http://localhost:11434", suggested_plan: "local" },
  ];
  const priceOverrides = new Map<string, PriceOverride>();
  const noRates = (): MicroRates => ({ input: null, output: null, cache_read: null, cache_write: null });
  const stubPricing = (id: string, model: string): ModelPricing => {
    const override = priceOverrides.get(`${id}/${model}`);
    const rates = override ? { input: override.input, output: override.output, cache_read: override.cache_read, cache_write: override.cache_write } : noRates();
    const source = (rate: PriceRate): PriceSource => (rates[rate] === null ? "none" : "override");
    return {
      model,
      rates,
      sources: { input: source("input"), output: source("output"), cache_read: source("cache_read"), cache_write: source("cache_write") },
      ...(override ? { override: copy(override) } : {}),
      warnings: [],
    };
  };
  const ownedAccount = (id: string) => {
    const account = providerAccounts.find((item) => item.id === id);
    if (!account) throw new BrainError(404, "Not found.");
    return account;
  };

  const providerAccounts: ProviderAccount[] = [
    withUsable({
      id: "provider-anthropic",
      provider: "anthropic",
      name: "Anthropic Claude",
      adapter: "anthropic",
      plan_kind: "metered",
      base_url: "https://api.anthropic.com",
      status: "Connected",
      models: ["claude-3-7-sonnet", "claude-3-5-haiku", "text-embedding-3-small"],
      enabled_models: [
        { id: "claude-3-7-sonnet", listed: true, retired: false, kind: "chat", inputs: ["text"], reasoning: true },
        { id: "claude-3-5-haiku", listed: true, retired: false, kind: "chat", inputs: ["text"], reasoning: false },
        { id: "text-embedding-3-small", listed: true, retired: false, kind: "embedding", inputs: ["text"], reasoning: false },
      ],
      visibility: "private",
      team_ids: [],
      team_names: [],
      can_manage: true,
      can_use: true,
      is_owner: true,
    }),
    withUsable({
      id: "provider-ollama",
      provider: "ollama",
      name: "Ollama Local",
      adapter: "ollama",
      plan_kind: "local",
      base_url: "http://localhost:11434",
      status: "Connected",
      models: ["llama3.3:70b", "deepseek-r1:14b"],
      visibility: "private",
      team_ids: [],
      team_names: [],
      can_manage: true,
      can_use: true,
      is_owner: true,
    }),
  ];
  let embeddingSetting: EmbeddingSetting = {
    account: { id: "provider-anthropic", label: "Anthropic Claude", house: true },
    model: "text-embedding-3-small",
    can_change: true,
    reindex: null,
  };
  // The same rule for agents: enabled, and its model — or its route, else
  // the install's chat route — resolves to something usable.
  const agentUsable = (agent: Pick<AgentProfile, "enabled" | "route" | "model_provider" | "model_id">): boolean => {
    if (!agent.enabled) return false;
    if (agent.model_provider !== "" && agent.model_id !== "") {
      return providerAccounts.some(
        (account) =>
          account.provider.toLowerCase() === agent.model_provider.toLowerCase() &&
          account.usable_models.includes(agent.model_id),
      );
    }
    const name = agent.route || "chat";
    return gatewayRoutes.some(
      (route) => route.name === name && (route.capability === "chat" || route.capability === "stream") && route.usable,
    );
  };
  const agentProfiles: AgentProfile[] = [
    {
      id: "agent-research",
      name: "Research",
      description: "Reads widely and cites what it finds.",
      prompt_overlay: "Answer as a careful researcher. Cite sources.",
      route: "",
      model_provider: "",
      model_id: "",
      enabled: true,
      usable: agentUsable({ enabled: true, route: "", model_provider: "", model_id: "" }),
      visibility: "everyone",
      team_ids: [],
      team_names: [],
      can_use: true,
      can_manage: false,
    },
  ];
  let serial = 0;
  let passwordSet = false;
  let signIn: CurrentUser["signIn"] = null;
  const offer = passkeyOffer();
  let view: ViewRole = "admin";
  let currentMemberId: string = viewPersona.admin;
  let workspaceSettings: WorkspaceSettings = {
    name: workspaceName,
    logo_url: "",
    time_zone: "UTC",
    locale: "en-US",
    default_route: "",
    default_agent_id: null,
    allow_member_providers: true,
    allow_member_routes: true,
    allow_member_connectors: true,
    allow_member_agents: true,
    audit_client_details: true,
    sso_required: false,
    updated_at: "2026-11-01T00:00:00Z",
  };
  let usageLimits = copy(options.usageLimits ?? stubLimits);
  const auditEvents: AuditEvent[] = [
    { uid: "audit-1", sequence: 1, time: Date.UTC(2026, 10, 3, 9, 0, 0), action: "member.invite", outcome: "success", actor: viewPersona.admin, resource: "person lin" },
    { uid: "audit-2", sequence: 2, time: Date.UTC(2026, 10, 4, 14, 30, 0), action: "workspace.update", outcome: "denied: settings:manage required", actor: viewPersona.member, resource: "workspace default" },
  ];

  function nextId(prefix: string) {
    serial += 1;
    return `${prefix}-${serial}`;
  }

  // passkeyCount is only ever what /api/session reported; unknown stays undefined.
  function currentUser(passkeyCount?: number, avatarUrl?: string | null): CurrentUser {
    const resolvedAvatar = avatarUrl !== undefined ? avatarUrl : (findMember(currentMemberId)?.avatarUrl ?? null);
    return {
      memberId: currentMemberId,
      view,
      signIn,
      passwordSet,
      ...(passkeyCount === undefined ? {} : { passkeyCount }),
      offerDismissed: offer.dismissed(currentMemberId),
      avatarUrl: resolvedAvatar,
    };
  }

  function findMember(id: string) {
    return members.find((item) => item.id === id);
  }

  function actor() {
    const member = findMember(currentMemberId);
    if (!member) throw new Error("member missing");
    return member;
  }

  function ownerCount() {
    return members.filter((item) => item.role === "owner").length;
  }

  function mustShare(taskId: string) {
    const share = shares[taskId];
    if (!share) throw new BrainError(404, "not_found", "This task is not in the workspace.");
    return share;
  }

  function presentShare(taskId: string): TaskShare {
    const share = mustShare(taskId);
    return copy({
      visibility: share.visibility,
      members: share.members.map((grant) => ({
        ...grant,
        name:
          (grant.subject_type === "team"
            ? teams.find((team) => team.id === grant.subject_id)?.name
            : findMember(grant.subject_id)?.name) ?? grant.subject_id,
      })),
    });
  }

  /** Checks an owner-only write the way the backend does, before anything is stored. */
  function checkShareUpdate(share: StoredShare, update: ShareUpdate) {
    const held = share.members.find(
      (grant) => grant.subject_type === "person" && grant.subject_id === currentMemberId,
    );
    if (!canEditSharing(held?.role ?? null)) {
      throw new BrainError(403, "forbidden", "Only the owner can change sharing.");
    }
    if (!isVisibility(update.visibility)) throw new BrainError(422, "invalid", "Unknown visibility.");
    const seen = new Set<string>();
    for (const grant of update.members) {
      if (grant.subject_type !== "person" && grant.subject_type !== "team") {
        throw new BrainError(422, "invalid", "Share with a person or a team.");
      }
      const key = `${grant.subject_type}:${grant.subject_id}`;
      if (seen.has(key)) throw new BrainError(422, "invalid", "That access is listed twice.");
      seen.add(key);
      if (grant.subject_type === "person" && !findMember(grant.subject_id)) {
        throw new BrainError(422, "invalid", "That person is not a member.");
      }
      if (grant.subject_type === "team" && !teams.some((team) => team.id === grant.subject_id)) {
        throw new BrainError(422, "invalid", "That team does not exist.");
      }
      const stored = share.members.find(
        (item) => item.subject_type === grant.subject_type && item.subject_id === grant.subject_id,
      );
      if (stored?.role === "owner") {
        if (grant.role !== "owner") throw new BrainError(422, "invalid", "The owner cannot be changed.");
      } else if (!isGrantableShareLevel(grant.role)) {
        throw new BrainError(422, "invalid", "Owner is not a share level.");
      }
    }
    for (const stored of share.members) {
      if (stored.role === "owner" && !seen.has(`${stored.subject_type}:${stored.subject_id}`)) {
        throw new BrainError(422, "invalid", "The owner cannot be removed.");
      }
    }
  }

  function addPasskey(name: string) {
    const trimmed = name.trim();
    if (!trimmed) throw new Error("Name the passkey.");
    const stamp = new Date().toISOString();
    const passkey: Passkey = { id: nextId("pk"), name: trimmed, added: stamp, lastUsed: stamp };
    passkeys.push(passkey);
    return passkey;
  }

  function settle(id: string, state: "approved" | "denied"): Approval {
    const approval = approvals.find((item) => item.id === id);
    if (!approval) throw new Error("approval missing");
    if (approval.state === "pending") {
      approval.state = state;
      const task = tasks.find((item) => item.id === approval.taskId);
      if (task && task.status === "Needs approval") task.status = "Working";
    }
    return copy(approval);
  }

  async function readSession(): Promise<CurrentUser> {
    try {
      const response = await fetch("/api/session", { credentials: "include" });
      if (response.status === 401) {
        let body: { error?: string } = {};
        try {
          body = (await response.json()) as { error?: string };
        } catch {
          // not json
        }
        if (body.error === "unauthorized") {
          throw new BrainError(401, "unauthorized");
        }
      }
      if (response.ok) {
        const body = (await response.json()) as {
          user_id?: string;
          sign_in_method?: SignInMethod;
          has_password?: boolean;
          passkey_count?: number;
          avatar_url?: string | null;
        };
        if (
          body.sign_in_method === "passkey" ||
          body.sign_in_method === "password" ||
          body.sign_in_method === "link"
        ) {
          signIn = body.sign_in_method;
        } else if (body.sign_in_method == null && signIn == null) {
          signIn = "password";
        }
        if (body.has_password !== undefined) {
          passwordSet = Boolean(body.has_password);
        }
        const avatarUrl =
          body.avatar_url === null || typeof body.avatar_url === "string" ? body.avatar_url : undefined;
        // The brain names the signed-in person; the sample persona stands in
        // when it does not. The stub's own acting person stays the persona.
        if (typeof body.passkey_count === "number" && body.passkey_count >= 0) {
          return copy(asPerson(currentUser(body.passkey_count, avatarUrl), body.user_id));
        }
        return copy(asPerson(currentUser(undefined, avatarUrl), body.user_id));
      }
    } catch (err) {
      if (err instanceof BrainError) {
        throw err;
      }
    }
    return copy(currentUser());
  }

  function ownsRunnerTask(task: Task) {
    return task.can_control === true && shares[task.id]?.members.some(
      (grant) => grant.subject_type === "person" && grant.subject_id === currentMemberId && grant.role === "owner",
    ) === true;
  }

  function taskForViewer(task: Task) {
    return copy(task.runner_owned ? { ...task, can_control: ownsRunnerTask(task) } : task);
  }

  function editableTask(taskId: string) {
    const task = tasks.find((item) => item.id === taskId);
    if (!task) throw new BrainError(404, "not_found", "This task is not in the workspace.");
    if (!task.can_edit || (task.runner_owned && !ownsRunnerTask(task))) throw new BrainError(403, "forbidden");
    return task;
  }

  function steerableRunnerTask(taskId: string) {
    const task = editableTask(taskId);
    if (!task.runner_owned || task.status !== "Working" || (task.phase !== "Planning" && task.phase !== "Working" && task.phase !== "Verifying")) {
      throw new BrainError(409, "the task cannot take that step");
    }
    return task;
  }

  return {
    async listTasks() {
      return tasks.map(taskForViewer);
    },
    async getTask(taskId) {
      const task = tasks.find((item) => item.id === taskId);
      if (!task) throw new BrainError(404, "not_found", "This task is not in the workspace.");
      return taskForViewer(task);
    },
    async listNotifications(query) {
      const limit = query?.limit ?? notifications.length;
      return notifications.slice(0, limit).map((item) => copy(item));
    },
    async dismissNotification(id) {
      if (!notifications.some((item) => item.id === id)) throw new Error("notification missing");
      notifications = notifications.filter((item) => item.id !== id);
    },
    async nextPhase(taskId) {
      const task = tasks.find((item) => item.id === taskId);
      if (!task) throw new Error("task missing");
      if (!blocked(task, approvals)) advance(task);
      return copy(task);
    },
    async failTask(taskId) {
      const task = tasks.find((item) => item.id === taskId);
      if (!task) throw new BrainError(404, "not_found", "This task is not in the workspace.");
      if (!task.can_edit) throw new BrainError(403, "forbidden");
      if (task.status === "Done" || task.status === "Failed") throw new BrainError(409, "task is closed");
      task.status = "Failed";
      approvals = approvals.filter((item) => item.taskId !== taskId || item.state !== "pending");
      if (task.runner_owned) task.run_state = "ended";
      return copy(task);
    },
    async fundTask(taskId, addMicroUsd) {
      const task = editableTask(taskId);
      const current = task.budgetMicroUsd;
      if (current === undefined || !Number.isInteger(addMicroUsd) || addMicroUsd < 1) {
        throw new BrainError(400, "invalid budget");
      }
      if (task.status === "Done" || task.status === "Failed") throw new BrainError(409, "task is closed");
      // Like the brain: the add goes on the stored budget, so two adds both count.
      const budgetMicroUsd = current + addMicroUsd;
      if (budgetMicroUsd > taskBudgetMax) throw new BrainError(400, "invalid budget");
      task.budgetMicroUsd = budgetMicroUsd;
      task.spendLimit = formatMicroUsd(budgetMicroUsd);
      if (task.pause_reason === "budget" && task.spentMicroUsd !== undefined && task.spentMicroUsd < budgetMicroUsd) {
        task.pause_reason = null;
        // The sweep ended the paused run, so Fund admits a new one; an awaiting task holds none.
        if (task.runner_owned && task.run_state !== "awaiting") task.run_state = "admitted";
      }
      return copy(task);
    },
    async endTask(taskId) {
      const task = steerableRunnerTask(taskId);
      // An awaiting task keeps waiting for its subtasks, as the brain shows it.
      if (task.run_state !== "awaiting") task.run_state = "ended";
      task.pause_reason = "ended";
      return copy(task);
    },
    async resumeTask(taskId) {
      const task = steerableRunnerTask(taskId);
      if (task.pause_reason == null || approvals.some((approval) => approval.taskId === taskId && approval.state === "pending")
        || task.spentMicroUsd === undefined || task.budgetMicroUsd === undefined || task.spentMicroUsd >= task.budgetMicroUsd) {
        throw new BrainError(409, "the task cannot take that step");
      }
      // An awaiting task unpauses without a run.
      if (task.run_state !== "awaiting") task.run_state = "admitted";
      task.pause_reason = null;
      return copy(task);
    },
    async acceptFinding() {
      // The sample tasks have no findings.
      throw new BrainError(404, "no such finding");
    },
    async createTask(goal, repo, auto) {
      const title = goal.trim();
      const source = auto ? undefined : repo?.trim();
      const problem = goalProblem(title) ?? (source ? repoProblem(source) : null);
      if (problem) throw new Error(problem);
      const input = auto ? JSON.stringify([currentMemberId, title, auto.agentId, auto.budgetMicroUsd, auto.proposalId ?? ""]) : "";
      if (auto) {
        const opened = autoOpens.get(auto.idempotencyKey);
        if (opened) {
          if (opened.input !== input) throw new BrainError(409, "idempotency key already used");
          return copy(opened.task);
        }
        if (!pickableAgents(agentProfiles).some((agent) => agent.id === auto.agentId)) {
          throw new BrainError(400, "agent not usable");
        }
        if (auto.proposalId !== undefined) {
          const proposalId = auto.proposalId;
          if (!notifications.some((item) => item.id === proposalId && item.kind === "proposal")) {
            throw new BrainError(409, "the proposal is gone");
          }
          notifications = notifications.filter((item) => item.id !== proposalId);
        }
      }
      const id = nextId("task");
      const task: Task = {
        id,
        title,
        status: "Working",
        phase: auto ? "Planning" : "Preparing",
        result: "",
        detail: title,
        events: [{ id: nextId("event"), time: clock(new Date()), phase: auto ? "Planning" : "Preparing", message: "Task started by you" }],
        can_edit: true,
        ...(source ? { sources: [source] } : {}),
        ...(auto ? {
          runner_owned: true,
          agent_id: auto.agentId,
          run_state: options.awaitingSubtasks ? "awaiting" as const : "admitted" as const,
          pause_reason: null,
          can_control: true,
          spentMicroUsd: 0,
          budgetMicroUsd: auto.budgetMicroUsd,
          cost: formatMicroUsd(0),
          spendLimit: formatMicroUsd(auto.budgetMicroUsd),
        } : {}),
      };
      tasks.unshift(task);
      shares[id] = {
        visibility: "private",
        members: [{ subject_type: "person", subject_id: currentMemberId, role: "owner" }],
      };
      const created = { id, status: task.phase, goal: title };
      if (auto) autoOpens.set(auto.idempotencyKey, { input, task: created });
      return copy(created);
    },
    async defaultAgentId() {
      return null;
    },
    async workspaceName() {
      return workspaceSettings.name;
    },
    async workspace() {
      return copy(workspaceSettings);
    },
    async updateWorkspace(update) {
      if (view !== "admin") throw new BrainError(403, "you cannot manage workspace settings");
      workspaceSettings = { ...copy(update), updated_at: new Date().toISOString() };
      return copy(workspaceSettings);
    },
    async setUsageLimit(kind, amountMicroUsd) {
      if (view !== "admin") throw new BrainError(403, "Only workspace admins can change spend limits.");
      const rows = (usageLimits.rows ?? []).filter((row) => row.kind !== kind);
      const row = { kind, amount_micro_usd: amountMicroUsd, spent_micro_usd: 0, held_micro_usd: 0 };
      usageLimits = { ...usageLimits, rows: amountMicroUsd === null ? rows : [...rows, row] };
    },
    async auditEvents(after, filter) {
      if (view !== "admin") throw new BrainError(403, "audit:view required");
      const events = auditEvents.filter(
        (event) =>
          event.sequence > after &&
          (!filter.action || event.action === filter.action) &&
          (!filter.outcome || event.outcome.split(":")[0] === filter.outcome),
      );
      return { events: copy(events), next: events.at(-1)?.sequence ?? after, more: false };
    },
    async postTaskMessage(taskId, body) {
      const problem = messageProblem(body);
      if (problem) throw new Error(problem);
      const task = tasks.find((item) => item.id === taskId);
      if (!task) throw new Error("task missing");
      const event: TaskEvent = {
        id: nextId("event"),
        time: clock(new Date()),
        phase: task.phase,
        type: messageEventType,
        message: body.trim(),
      };
      task.events = [...(task.events ?? []), event];
      return copy(event);
    },
    live: false,
    taskEventsStream: false,
    accountStream: false,
    chatStream: false,
    approvals: {
      async list() {
        return approvals.map((item) => copy(item));
      },
      async approve(id) {
        return settle(id, "approved");
      },
      async deny(id) {
        return settle(id, "denied");
      },
    },
    session: {
      get: readSession,
    },
    me: {
      current: readSession,
      async signIn(method) {
        if (method !== "passkey" && method !== "password") throw new Error("Unknown sign-in.");
        signIn = method;
        offer.clear(currentMemberId);
        return copy(currentUser());
      },
      async dismissPasskeyOffer() {
        offer.dismiss(currentMemberId);
      },
      async viewAs(role) {
        if (!isViewRole(role)) throw new Error("You cannot view as the owner.");
        view = role;
        currentMemberId = viewPersona[role];
        return copy(currentUser());
      },
      async uploadAvatar(file) {
        if (file.size > 50 * 1024 * 1024) {
          throw new BrainError(413, "avatar must be 50 MB or smaller");
        }
        if (!["image/png", "image/jpeg", "image/gif", "image/webp"].includes(file.type)) {
          throw new BrainError(415, "avatar must be a PNG, JPEG, GIF, or WebP image");
        }
        const url = `/api/users/${encodeURIComponent(currentMemberId)}/avatar?v=${nextId("avatar")}`;
        const member = findMember(currentMemberId);
        if (member) member.avatarUrl = url;
        return { avatar_url: url };
      },
      async removeAvatar() {
        const member = findMember(currentMemberId);
        if (member) member.avatarUrl = null;
      },
    },
    passkeys: {
      async list() {
        return passkeys.map((item) => copy(item));
      },
      async add(name) {
        return copy(addPasskey(name));
      },
      async rename(id, name) {
        const passkey = passkeys.find((item) => item.id === id);
        if (!passkey) throw new Error("Passkey missing.");
        const trimmed = name.trim();
        if (!trimmed) throw new Error("Name the passkey.");
        passkey.name = trimmed;
        return copy(passkey);
      },
      async remove(id) {
        if (!canRemovePasskey(passkeys.length, passwordSet)) throw new Error(lastPasskeyReason);
        const index = passkeys.findIndex((item) => item.id === id);
        if (index < 0) throw new Error("Passkey missing.");
        passkeys.splice(index, 1);
      },
    },
    password: {
      async set() {
        passwordSet = true;
      },
      async change() {
        if (!passwordSet) throw new Error("No password is set.");
      },
      async remove() {
        if (!canRemovePassword(passkeys.length, passwordSet)) throw new Error(lastPasswordReason);
        passwordSet = false;
      },
    },
    members: {
      async list() {
        return members.map((item) => copy(item));
      },
      async invite(input) {
        const acting = actor();
        if (!canManageMembers(acting.role)) throw new Error("You cannot manage members.");
        if (!isInviteRole(input.role)) throw new Error("Owner is not a choosable role.");
        const email = input.email.trim();
        if (!email.includes("@")) throw new Error("Enter an email address.");
        if (members.some((item) => item.email === email)) {
          throw new Error("That email is already a member.");
        }
        const local = email.split("@")[0]?.trim();
        const member: Member = {
          id: nextId("member"),
          name: local && local.length > 0 ? local : email,
          email,
          role: input.role,
          teams: [],
        };
        members.push(member);
        return copy(member);
      },
      async setRole(id, role) {
        const acting = actor();
        const target = findMember(id);
        if (!target) throw new Error("member missing");
        const owners = ownerCount();
        if (role === "owner") throw new Error("Owner is not a choosable role.");
        if (target.role === "owner" && !canChangeOwnerRole(acting.role, owners)) {
          throw new Error(ownerLockReason(acting.role, owners) ?? lastOwnerReason);
        }
        if (!canManageMembers(acting.role)) throw new Error("You cannot manage members.");
        if (!isInviteRole(role)) throw new Error("Owner is not a choosable role.");
        target.role = role;
        return copy(target);
      },
      async remove(id) {
        const acting = actor();
        const index = members.findIndex((item) => item.id === id);
        const target = index >= 0 ? members[index] : undefined;
        if (!target) throw new Error("member missing");
        const owners = ownerCount();
        if (target.role === "owner" && !canChangeOwnerRole(acting.role, owners)) {
          throw new Error(ownerLockReason(acting.role, owners) ?? lastOwnerReason);
        }
        if (!canManageMembers(acting.role)) throw new Error("You cannot manage members.");
        members.splice(index, 1);
      },
    },
    shares: {
      async teams() {
        return teams.map((team) => copy(team));
      },
      async get(taskId) {
        return presentShare(taskId);
      },
      async put(taskId, update) {
        const share = mustShare(taskId);
        checkShareUpdate(share, update);
        share.visibility = update.visibility;
        share.members = copy(update.members);
        return presentShare(taskId);
      },
    },
    knowledge: createKnowledgeStub({ ingestMs: options.knowledgeIngestMs }),
    tokens: {
      async list() {
        return tokens.map((token) => copy(token));
      },
      async create(input) {
        const acting = actor();
        const name = input.name.trim();
        if (!name) throw new Error("Name the token.");
        if (!Number.isInteger(input.days) || input.days < 0 || input.days > 365) throw new Error("Choose an expiry.");
        if (input.scopes.length === 0) throw new Error("Choose at least one scope.");
        for (const scope of input.scopes) {
          if (!isAllowedScope(acting.role, scope)) throw new Error("That scope is not allowed.");
        }
        serial += 1;
        const body = `s${serial}7f3a9c2e1b4d`;
        const secret = `upmo_pat_${body}`;
        const hint = `upmo_pat_${body.slice(0, 4)}`;
        const createdAt = new Date();
        const expires = new Date(createdAt);
        expires.setUTCDate(expires.getUTCDate() + input.days);
        const token: ApiToken = {
          id: nextId("token"),
          name,
          hint,
          scopes: copy(input.scopes),
          created: createdAt.toISOString(),
          lastUsed: null,
          expires: expires.toISOString(),
        };
        tokens.push(token);
        return { token: copy(token), secret };
      },
      async revoke(id) {
        const index = tokens.findIndex((token) => token.id === id);
        if (index < 0) throw new Error("Token missing.");
        tokens.splice(index, 1);
      },
    },
    connectors: {
      async list() {
        return connectorGrants.map((item) => copy(item));
      },
      async put(grant) {
        const index = connectorGrants.findIndex((item) => item.connector === grant.connector);
        if (index >= 0) ownConnectorFor(grant.connector);
        // A person can only create or change their own connectors.
        const saved: ConnectorGrant = { ...copy(grant), scope: "own" };
        if (index >= 0) {
          connectorGrants[index] = saved;
        } else {
          connectorGrants.push(saved);
        }
        return copy(saved);
      },
      async remove(connector) {
        const index = connectorGrants.findIndex((item) => item.connector === connector);
        if (index >= 0) {
          ownConnectorFor(connector);
          connectorGrants.splice(index, 1);
        }
        connectorReadRules.delete(connector);
      },
      rules: {
        async get(connector) {
          return connectorRulesFor(connector);
        },
        async put(connector, input) {
          const grant = ownConnectorFor(connector);
          if (!rulePolicies.includes(input.read) || !rulePolicies.includes(input.change)) {
            throw new BrainError(400, "bad_request", "Choose allow, ask or block.");
          }
          connectorReadRules.set(connector, input.read);
          grant.changes = input.change;
          return connectorRulesFor(connector);
        },
      },
      async test(config) {
        if (!config.connector) {
          return { ok: false, error: "Connector is required." };
        }
        if (config.token && config.token.toLowerCase().includes("invalid")) {
          return { ok: false, error: "Authentication failed: Invalid credentials or token." };
        }
        return {
          ok: true,
          latency_ms: 92,
        };
      },
    },
    providers: {
      async list() {
        return providerAccounts.map((item) => copy(item));
      },
      async add(input) {
        const acting = actor();
        let visibility: ProviderVisibility = "private";
        let teamIds: string[] = [];
        let teamNames: string[] = [];
        if (input.visibility === undefined && input.team_ids !== undefined) {
          throw new BrainError(422, "invalid", "Choose who can use this provider.");
        }
        if (input.visibility !== undefined && input.visibility !== "private") {
          if (!canManageMembers(acting.role)) {
            throw new BrainError(403, "forbidden", "Sharing a provider needs settings:manage.");
          }
          const ids = input.visibility === "team" ? input.team_ids ?? [] : [];
          if (input.visibility === "everyone" && (input.team_ids?.length ?? 0) > 0) {
            throw new BrainError(422, "invalid", "Sharing with the whole workspace takes no teams.");
          }
          if (input.visibility === "team" && ids.length === 0) {
            throw new BrainError(422, "invalid", "Choose at least one team.");
          }
          const selected = ids.map((id) => teams.find((team) => team.id === id));
          if (selected.some((team) => !team)) {
            throw new BrainError(422, "invalid", "Choose teams from the list.");
          }
          visibility = input.visibility;
          teamIds = [...ids];
          teamNames = selected.map((team) => team!.name);
        }
        const made = withUsable({
          id: nextId("provider"),
          provider: input.provider,
          name: input.name,
          adapter: input.adapter,
          plan_kind: input.plan_kind,
          base_url: input.base_url,
          status: "Connected",
          models: copy(input.models),
          visibility,
          team_ids: teamIds,
          team_names: teamNames,
          can_manage: true,
          can_use: true,
          is_owner: true,
        });
        providerAccounts.push(made);
        return copy(made);
      },
      openRouterStart: noOpenRouter,
      openRouterFinish: noOpenRouter,
      async update(id, input) {
        const account = providerAccounts.find((item) => item.id === id);
        if (!account) throw new Error("Provider missing.");
        if (input.visibility !== undefined || input.team_ids !== undefined) {
          if (!canManageMembers(actor().role)) {
            throw new BrainError(403, "forbidden", "Sharing a provider needs settings:manage.");
          }
          if (account.visibility === "private") {
            throw new BrainError(422, "invalid", "A personal provider is not shared.");
          }
          const visibility = input.visibility ?? account.visibility;
          const ids = visibility === "team" ? input.team_ids ?? account.team_ids : [];
          if (visibility === "everyone" && (input.team_ids?.length ?? 0) > 0) {
            throw new BrainError(422, "invalid", "Sharing with the whole workspace takes no teams.");
          }
          if (visibility === "team" && ids.length === 0) {
            throw new BrainError(422, "invalid", "Choose at least one team.");
          }
          const selected = ids.map((teamId) => teams.find((team) => team.id === teamId));
          if (selected.some((team) => !team)) {
            throw new BrainError(422, "invalid", "Choose teams from the list.");
          }
          account.visibility = visibility;
          account.team_ids = [...ids];
          account.team_names = selected.map((team) => team!.name);
          account.can_manage = true;
          account.can_use = true;
        }
        if (input.name !== undefined) account.name = input.name;
        if (input.plan_kind !== undefined) account.plan_kind = input.plan_kind;
        if (input.base_url !== undefined) account.base_url = input.base_url;
        if (input.models !== undefined) account.models = copy(input.models);
        if (input.enabled !== undefined) account.enabled = input.enabled;
        Object.assign(account, withUsable(account));
        return copy(account);
      },
      async remove(id) {
        const index = providerAccounts.findIndex((item) => item.id === id);
        if (index >= 0) {
          providerAccounts.splice(index, 1);
        }
      },
      async test(config) {
        if (!config.provider) {
          return { ok: false, error: "Provider is required." };
        }
        if (config.api_key && config.api_key.toLowerCase().includes("invalid")) {
          return { ok: false, error: "Authentication failed: Invalid API key or unauthorized." };
        }
        const saved = config.id ? providerAccounts.find((item) => item.id === config.id) : undefined;
        return {
          ok: true,
          latency_ms: 124,
          model: config.model || "default",
          models: (saved?.models ?? []).map((id) => ({ id })),
        };
      },
      async vendors() {
        return copy(providerVendors);
      },
      async catalog() {
        return [
          { model: "claude-3-7-sonnet", kind: "chat", inputs: ["text"], tools: true, structured: true, reasoning: true, context_window: 200000, lifecycle: "active", input_usd_per_mtok: 3, output_usd_per_mtok: 15, cache_read_usd_per_mtok: null, cache_write_usd_per_mtok: null },
          { model: "text-embedding-3-small", kind: "embedding", inputs: ["text"], tools: false, structured: false, reasoning: false, context_window: 8192, lifecycle: "active", input_usd_per_mtok: null, output_usd_per_mtok: null, cache_read_usd_per_mtok: null, cache_write_usd_per_mtok: null },
        ];
      },
      async models(id) {
        return ownedAccount(id).models.map((model) => ({ id: model }));
      },
      async pricing(id, model) {
        ownedAccount(id);
        return stubPricing(id, model);
      },
      async uses(id) {
        ownedAccount(id);
        return { routes: [], agents: [], automations: [] };
      },
      async setPrice(id, model, rates) {
        ownedAccount(id);
        if (!canManageMembers(actor().role)) {
          throw new BrainError(403, "forbidden", "Only workspace admins can manage price overrides.");
        }
        priceOverrides.set(`${id}/${model}`, { ...rates, updated_by: actor().id, updated_at: new Date().toISOString() });
        return stubPricing(id, model);
      },
      async clearPrice(id, model) {
        ownedAccount(id);
        if (!canManageMembers(actor().role)) {
          throw new BrainError(403, "forbidden", "Only workspace admins can manage price overrides.");
        }
        priceOverrides.delete(`${id}/${model}`);
        return stubPricing(id, model);
      },
      async setPricingMap(id, pricing_provider, models) {
        const account = ownedAccount(id);
        if (!canManageMembers(actor().role)) throw new BrainError(403, "forbidden", "Only workspace admins can manage pricing maps.");
        account.pricing_provider = pricing_provider;
        account.pricing_models = { ...(account.pricing_models ?? {}) };
        for (const [model, mapped] of Object.entries(models)) {
          if (mapped === null || mapped === "") delete account.pricing_models[model];
          else account.pricing_models[model] = mapped;
        }
      },
    },
    embedding: {
      async get() {
        return copy({ ...embeddingSetting, can_change: canManageMembers(actor().role) });
      },
      async estimate(input) {
        if (!canManageMembers(actor().role)) throw new BrainError(403, "forbidden", "forbidden");
        const account = ownedAccount(input.account_id);
        return { chunks: 12, facts: 4, tokens: 4000, cost_micro_usd: 12_000, cost_source: "catalog", account: { id: account.id, label: account.name, house: true } };
      },
      async update(input) {
        if (!canManageMembers(actor().role)) throw new BrainError(403, "forbidden", "forbidden");
        if (embeddingSetting.reindex?.state === "running") throw new BrainError(409, "conflict", "A reindex is already running.");
        const account = ownedAccount(input.account_id);
        embeddingSetting = { account: { id: account.id, label: account.name, house: true }, model: input.model, can_change: true, reindex: { state: "running", account_id: account.id, model: input.model, total: 16, done: 1, error: "" } };
      },
    },
    agents: {
      async list() {
        const named = (a: AgentProfile, b: AgentProfile) => a.name.localeCompare(b.name);
        return [...agentProfiles].sort(named).map((item) => copy(item));
      },
      async create(input) {
        const vis = input.visibility ?? "private";
        const taken = agentProfiles.some(
          (item) =>
            item.visibility === vis &&
            item.name.toLowerCase() === input.name.toLowerCase() &&
            (vis === "private" || item.visibility !== "private"),
        );
        if (taken) throw new BrainError(409, "An agent with that name already exists.");
        const agent: AgentProfile = {
          ...input,
          id: nextId("agent"),
          usable: agentUsable(input),
          visibility: vis,
          team_ids: input.team_ids ?? [],
          team_names: [],
          can_use: true,
          can_manage: true,
        };
        agentProfiles.push(agent);
        return copy(agent);
      },
      async update(id, input) {
        const agent = agentProfiles.find((item) => item.id === id);
        if (!agent) throw new BrainError(404, "Not found.");
        if (!agent.can_manage) throw new BrainError(403, "This agent is managed by your workspace.");
        Object.assign(agent, input);
        agent.usable = agentUsable(agent);
        return copy(agent);
      },
      async remove(id) {
        const index = agentProfiles.findIndex((item) => item.id === id);
        if (index < 0) throw new BrainError(404, "Not found.");
        if (!agentProfiles[index]?.can_manage) throw new BrainError(403, "This agent is managed by your workspace.");
        agentProfiles.splice(index, 1);
      },
    },
    chats: createChatsStub(options.replyDelayMs),
    gateway: {
      async routes() {
        return copy(gatewayRoutes);
      },
      async createRoute(input) {
        if (gatewayRoutes.some((item) => item.name === input.name)) {
          throw new BrainError(409, "A route with that name already exists.");
        }
        nextRoute += 1;
        const route: GatewayRoute = {
          id: `stub-route-${nextRoute}`,
          name: input.name,
          scope: "own",
          capability: input.capability,
          decision: input.decision,
          usable: true,
          hops: [],
          installed: false,
          visibility: "private",
          team_ids: [],
          team_names: [],
          can_manage: true,
          is_owner: true,
        };
        route.hops = storedHops(route, input.hops);
        gatewayRoutes.push(route);
        return copy(route);
      },
      async updateRoute(id, input) {
        const route = routeToChange(id);
        const hops = storedHops(route, input.hops);
        route.name = input.name;
        route.hops = hops;
        return copy(route);
      },
      async shareRoute(id, share) {
        const route = routeToChange(id);
        route.visibility = share.visibility;
        route.team_ids = share.visibility === "team" ? [...share.team_ids] : [];
        route.team_names = route.team_ids.map((team) => teams.find((item) => item.id === team)?.name ?? team);
        return copy(route);
      },
      async removeRoute(id) {
        const route = routeToChange(id);
        gatewayRoutes.splice(gatewayRoutes.indexOf(route), 1);
      },
    },
    models: {
      async roles() {
        const saved = chatDefault;
        let chatRole: ModelRole = {
          role: "chat",
          source: "automatic",
          state: "ready",
          route: { id: "sample-route-chat", name: "chat" },
          model: null,
        };
        if (saved !== null && "route_id" in saved) {
          const name = gatewayRoutes.find((route) => route.id === saved.route_id)?.name ?? "";
          chatRole = { ...chatRole, source: "saved", route: { id: saved.route_id, name } };
        } else if (saved !== null) {
          chatRole = { ...chatRole, source: "saved", route: null, model: { ...saved } };
        }
        return [
          chatRole,
          { role: "summarize", source: "reply", state: "same_as_reply", route: null, model: null },
          { role: "memory_extract", source: "configured", state: "memory_off", route: { id: null, name: "memory-extract" }, model: null },
          { role: "memory_embed", source: "configured", state: "memory_off", route: null, model: null },
        ];
      },
      async setChatDefault(choice) {
        chatDefault = copy(choice);
      },
      async clearChatDefault() {
        chatDefault = null;
      },
    },
    async usage(range) {
      return usageFor(range, { empty: options.emptyUsage });
    },
    async usageLimits() {
      const limits = copy(usageLimits);
      // Like the brain, send the rows and the workspace's spend only to a person who holds usage:view.
      if (view === "admin") return { ...limits, rows: limits.rows ?? [] };
      const { workspace_spent_micro_usd: _spent, workspace_held_micro_usd: _held, ...own } = limits.own;
      return { period_start: limits.period_start, own };
    },
    async workspaceUsage(range, group) {
      // Only an owner or an admin holds usage:view; the brain refuses anyone else.
      if (view !== "admin") {
        throw new BrainError(403, "Only people who may view usage can see the workspace's usage.");
      }
      return workspaceUsageFor(range, group, { empty: options.emptyUsage });
    },
    artifacts: createArtifactsStub(),
  };
}

const ApiContext = createContext<ApiClient | null>(null);

export function ApiProvider({ client, children }: { client?: ApiClient; children: ReactNode }) {
  const [value] = useState(() => client ?? createStubApi());
  return <ApiContext.Provider value={value}>{children}</ApiContext.Provider>;
}

export function useApi(): ApiClient {
  const api = useContext(ApiContext);
  if (!api) throw new Error("API client missing");
  return api;
}
