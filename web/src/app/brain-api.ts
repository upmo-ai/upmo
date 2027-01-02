import {
  BrainError,
  passkeyOffer,
  type AgentChange,
  type AgentInput,
  type AgentProfile,
  type ApiClient,
  type CatalogModel,
  type ConnectorRules,
  type EmbeddingAccount,
  type EmbeddingEstimate,
  type EmbeddingReindex,
  type EmbeddingSetting,
  type EnabledModel,
  type MicroRates,
  type ModelPricing,
  type PlanApproval,
  type PriceOverride,
  type PriceRate,
  type PriceSource,
  type PriceWarning,
  type ProviderAdd,
  type ProviderChange,
  type ProviderPlanKind,
  type ProviderProbe,
  type ProviderStatus,
  type ProviderUses,
  type ProviderVendor,
  type ProviderVisibility,
  type RulePolicy,
  type SeenModel,
  type TestResult,
  type Usage,
  type UsageBucket,
  type UsageBucketUnit,
  type UsageGroup,
  type UsageLimitRow,
  type UsageLimits,
  type UsageModel,
  type UsageModelShare,
  type UsageProvider,
  type UsageProviderShare,
  type UsageRange,
  type UsageRow,
  type UsageSource,
  type UsageTask,
  type UsageTaskModel,
  type WorkspaceBand,
  type WorkspaceUsage,
  type AuditEvent,
  type AuditEventsPage,
  type AuditFilter,
  type WorkspaceSettings,
  type WorkspaceSettingsUpdate,
} from "./api";
import {
  noticeKinds,
  type Approval,
  type ApprovalCall,
  type ApprovalState,
  type AppNotification,
  type NotificationKind,
} from "../features/notifications/types";
import {
  checkKinds,
  checkVerdicts,
  findingStates,
  phases,
  taskStatuses,
  type NewTask,
  type Phase,
  type PlanCriterion,
  type Subtask,
  type Task,
  type TaskCheck,
  type TaskEvent,
  type TaskFinding,
  type TaskPlan,
  type TaskStatus,
} from "../features/tasks/types";
import {
  shareLevels,
  taskVisibilities,
  type CurrentUser,
  type Member,
  type ShareLevel,
  type ShareMember,
  type ShareSubjectType,
  type ShareUpdate,
  type TaskShare,
  type TaskVisibility,
  type Team,
  type WorkspaceRole,
} from "../features/identity/types";
import {
  artifactKinds,
  type ArtifactDiff,
  type ArtifactKind,
  type ArtifactRecord,
} from "../features/artifacts/types";
import {
  FOLDER_GONE,
  SOURCE_GONE,
  fileProblem,
  folderNameProblem,
  markdownProblem,
  urlProblem,
  type KnowledgeFolder,
  type KnowledgeHit,
  type KnowledgeSource,
  type SourceKind,
  type SourceProvenance,
  type SourceStatus,
} from "../features/knowledge/types";
import type { Chat, ChatAttachment, ChatAttempt, ChatCitation, ChatHold, ChatHoldCall, ChatLimitKind, ChatLine, ChatPriceSource, ChatSummary, ChatTurn, LineRole } from "../features/chat/types";
import {
  routeCapabilities,
  type ChatDefaultChoice,
  type GatewayRoute,
  type ModelRole,
  type ModelRoleName,
  type ModelRoleSource,
  type ModelRoleState,
  type RouteCapability,
  type RouteDecision,
  type RouteHop,
  type RouteVisibility,
} from "../features/models/types";
import { adapterKey } from "../features/providers/rules";
import type { ListedProvider } from "../features/providers/sharing";
import { formatMicroUsd } from "../features/usage/format";
import { withStepUp } from "./passkeys";

type Json = Record<string, unknown>;

function isRecord(value: unknown): value is Json {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isPhase(value: unknown): value is Phase {
  return phases.some((phase) => phase === value);
}

function isStatus(value: unknown): value is TaskStatus {
  return taskStatuses.some((status) => status === value);
}

function isNoticeKind(value: unknown): value is NotificationKind {
  return noticeKinds.some((kind) => kind === value);
}

function isApprovalState(value: unknown): value is ApprovalState {
  return value === "pending" || value === "approved" || value === "denied";
}

function isShareVisibility(value: unknown): value is TaskVisibility {
  return (taskVisibilities as readonly string[]).includes(value as string);
}

function isShareLevel(value: unknown): value is ShareLevel {
  return (shareLevels as readonly string[]).includes(value as string);
}

function isRole(value: unknown): value is LineRole {
  return value === "user" || value === "assistant";
}

/** An automation limit never stops a chat line, so it is not one chat shows. */
function isChatLimit(value: unknown): value is ChatLimitKind {
  return value === "person" || value === "workspace" || value === "ceiling";
}

const chatPriceSources: readonly unknown[] = ["override", "provider", "provider_list", "models_dev", "estimate", "not_billed", null];

function chatPriceSource(value: unknown): ChatPriceSource {
  if (!chatPriceSources.includes(value)) throw new Error("The brain sent an unknown price_source.");
  return value as ChatPriceSource;
}

/** The parts of a reply's detail that are whole and never negative. */
const lineCounts = [
  "input_tokens",
  "output_tokens",
  "cache_read",
  "cache_write",
  "reasoning",
  "context_tokens",
  "context_window",
  "cost_micro_usd",
] as const;

/** A real calendar day written YYYY-MM-DD. */
function isCalendarDay(value: unknown): value is string {
  if (typeof value !== "string" || !/^\d{4}-\d{2}-\d{2}$/.test(value)) return false;
  const time = Date.parse(`${value}T00:00:00Z`);
  return !Number.isNaN(time) && new Date(time).toISOString().startsWith(value);
}

function record(value: unknown, what: string): Json {
  if (!isRecord(value)) throw new Error(`The brain sent no ${what}.`);
  return value;
}

function text(source: Json, key: string): string {
  const value = source[key];
  if (typeof value !== "string") throw new Error(`The brain sent no ${key}.`);
  return value;
}

/** A string, or null when the brain sends null. Anything else is refused. */
function textOrNull(source: Json, key: string): string | null {
  const value = source[key];
  if (value === null) return null;
  if (typeof value !== "string") throw new Error(`The brain sent no ${key}.`);
  return value;
}

function whole(source: Json, key: string): number {
  const value = source[key];
  if (typeof value !== "number" || !Number.isFinite(value)) throw new Error(`The brain sent no ${key}.`);
  return value;
}

function list(value: unknown, what: string): unknown[] {
  if (!Array.isArray(value)) throw new Error(`The brain sent no ${what}.`);
  return value;
}

function phaseOf(source: Json): Phase {
  const value = source.phase;
  if (!isPhase(value)) throw new Error("The brain sent an unknown phase.");
  return value;
}

function statusOf(source: Json): TaskStatus {
  const value = source.status;
  if (!isStatus(value)) throw new Error("The brain sent an unknown status.");
  return value;
}

function kindOf(source: Json): NotificationKind {
  const value = source.kind;
  if (!isNoticeKind(value)) throw new Error("The brain sent an unknown kind.");
  return value;
}

function stateOf(source: Json): ApprovalState {
  const value = source.state;
  if (!isApprovalState(value)) throw new Error("The brain sent an unknown approval state.");
  return value;
}

/** The time of day, as the stub writes it. A stamp that is not a date is shown as sent. */
function clock(stamp: string): string {
  const date = new Date(stamp);
  return Number.isNaN(date.getTime()) ? stamp : date.toTimeString().slice(0, 8);
}

const causeSentences: Readonly<Record<string, string>> = {
  parent_canceled: "The parent task was canceled. Start a new task if you still need this work.",
  parent_ended: "The parent task was ended. Start a new task if you still need this work.",
  canceled: "This task was canceled. Start a new task if you still need this work.",
  access: "The task owner lost access. Ask the owner to restore access or start a new task.",
  stalled: "The task stalled while checking progress. Review the timeline and start a new task with clearer steps.",
  failing: "The task kept failing verification checks. Review the findings and start a new task.",
  review_limit: "The task reached its review round limit. Review the findings and continue in a new task.",
  unknown: "A check outcome could not be read. Review the timeline and try again in a new task.",
};

/** The brain sends the cause of a failed task as a code. Known codes read as a sentence; an unknown one is shown as sent. */
export function causeSentence(code: string): string {
  return Object.hasOwn(causeSentences, code) ? (causeSentences[code] ?? code) : code;
}

/** An event as the brain sends it: in the detail response and on the task stream. */
export function toEvent(value: unknown): TaskEvent {
  const source = record(value, "event");
  return {
    id: text(source, "id"),
    time: clock(text(source, "time")),
    phase: phaseOf(source),
    type: text(source, "type"),
    message: text(source, "message"),
    ...(fromParent(source) ? { fromParent: true } : {}),
  };
}

/** from_parent is true only on a line from the parent task; absent or false means a person wrote it. */
function fromParent(source: Json): boolean {
  const value = source["from_parent"];
  if (value === undefined) return false;
  if (typeof value !== "boolean") throw new Error("The brain sent no from_parent.");
  return value;
}

function toPlan(value: unknown): TaskPlan {
  return {
    units: list(record(value, "plan").units, "units").map((item) => {
      const unit = record(item, "unit");
      return {
        unit: whole(unit, "unit"),
        title: text(unit, "title"),
        criteria: list(unit.criteria, "criteria").map((entry) => {
          const source = record(entry, "criterion");
          const criterion: PlanCriterion = {
            criterion: whole(source, "criterion"),
            text: text(source, "text"),
            kind: oneOf(source, "kind", checkKinds),
          };
          if (typeof source.target === "string" && source.target !== "") criterion.target = source.target;
          return criterion;
        }),
      };
    }),
  };
}

function toCheck(value: unknown): TaskCheck {
  const source = record(value, "check");
  return {
    unit: whole(source, "unit"),
    criterion: whole(source, "criterion"),
    kind: oneOf(source, "kind", checkKinds),
    verdict: oneOf(source, "verdict", checkVerdicts),
    excerpt: text(source, "excerpt"),
    same_model: flag(source, "same_model"),
    stale: flag(source, "stale"),
  };
}

function toFinding(value: unknown): TaskFinding {
  const source = record(value, "finding");
  return {
    seq: whole(source, "seq"),
    unit: whole(source, "unit"),
    criterion: whole(source, "criterion"),
    title: text(source, "title"),
    detail: text(source, "detail"),
    evidence: text(source, "evidence"),
    blocking: flag(source, "blocking"),
    state: oneOf(source, "state", findingStates),
    plan_digest: text(source, "plan_digest"),
  };
}

function toSubtask(value: unknown): Subtask {
  const source = record(value, "subtask");
  return { id: text(source, "id"), title: text(source, "title"), status: statusOf(source) };
}

/**
 * A task as the brain sends it: GET /api/tasks gives the light fields, and
 * GET /api/tasks/{id} adds the result, detail, subtasks and events. What the
 * brain does not send (model, engine, tokens, sources, artifacts, preparing)
 * stays absent. The money fields are worked out from the micro-USD it does send.
 */
export function toTask(value: unknown): Task {
  const source = record(value, "task");
  const spent = micro(source, "spent_micro_usd");
  const limit = micro(source, "budget_micro_usd");
  const runState = source.run_state ?? null;
  if (runState !== null && runState !== "queued" && runState !== "admitted" && runState !== "ended" && runState !== "awaiting") {
    throw new Error("The brain sent an unknown run state.");
  }
  const pauseReason = source.pause_reason ?? null;
  if (pauseReason !== null && pauseReason !== "budget" && pauseReason !== "limit" && pauseReason !== "ended") {
    throw new Error("The brain sent an unknown pause reason.");
  }
  const task: Task = {
    id: text(source, "id"),
    title: text(source, "title"),
    status: statusOf(source),
    phase: phaseOf(source),
    result: "",
    detail: "",
    runner_owned: source.runner_owned === true,
    can_control: source.can_control === true,
    can_edit: source.can_edit === true,
    agent_id: "agent_id" in source ? textOrNull(source, "agent_id") : null,
    run_state: runState,
    pause_reason: pauseReason,
    waiting_reason: "waiting_reason" in source ? textOrNull(source, "waiting_reason") : null,
  };
  // No budget is no figure: a task without a limit has nothing to show against.
  if (limit > 0) {
    task.cost = formatMicroUsd(spent);
    task.spendLimit = formatMicroUsd(limit);
    task.spentMicroUsd = spent;
    task.budgetMicroUsd = limit;
  }
  if ("result" in source) task.result = text(source, "result");
  // On a failed task the detail is the cause code; on a done one it is the result's own detail.
  if ("detail" in source) {
    const detail = text(source, "detail");
    task.detail = task.status === "Failed" ? causeSentence(detail) : detail;
  }
  if ("subtasks" in source) task.subtasks = list(source.subtasks, "subtasks").map(toSubtask);
  if ("events" in source) task.events = list(source.events, "events").map(toEvent);
  if ("plan" in source) task.plan = source.plan === null ? null : toPlan(source.plan);
  if ("plan_digest" in source) task.plan_digest = text(source, "plan_digest");
  if ("checks" in source) task.checks = list(source.checks, "checks").map(toCheck);
  if ("findings" in source) task.findings = list(source.findings, "findings").map(toFinding);
  return task;
}

function toNewTask(value: unknown): NewTask {
  const source = record(value, "task");
  if (!isPhase(source.status)) throw new Error("The brain sent an unknown status.");
  return { id: text(source, "id"), status: source.status, goal: text(source, "goal") };
}

/** An approval as GET /api/approvals and the decide routes send it. */
export function toApproval(value: unknown): Approval {
  const source = record(value, "approval");
  return {
    id: text(source, "id"),
    taskId: text(source, "task_id"),
    title: text(source, "title"),
    action: text(source, "action"),
    reason: source.reason === undefined ? "" : text(source, "reason"),
    state: stateOf(source),
    preview: source.preview === undefined ? "" : text(source, "preview"),
    untrustedOrigin: source.untrusted_origin === undefined ? false : flag(source, "untrusted_origin"),
    calls: source.calls === undefined ? [] : list(source.calls, "calls").map(toApprovalCall),
  };
}

function toApprovalCall(value: unknown): ApprovalCall {
  const source = record(value, "call");
  return {
    callId: text(source, "call_id"),
    toolName: text(source, "tool_name"),
    op: text(source, "op"),
    action: text(source, "action"),
    preview: text(source, "preview"),
    untrustedOrigin: flag(source, "untrusted_origin"),
  };
}

/** A notification as GET /api/notifications sends it: task_id only when there is a task. */
export function toNotification(value: unknown): AppNotification {
  const source = record(value, "notification");
  const item: AppNotification = { id: text(source, "id"), kind: kindOf(source), title: text(source, "title") };
  if (typeof source.task_id === "string") item.taskId = source.task_id;
  return item;
}

/** A team as GET /api/teams sends it. */
export function toTeam(value: unknown): Team {
  const source = record(value, "team");
  return { id: text(source, "id"), name: text(source, "name") };
}

/** A workspace role as the brain writes it. A custom role reads as a member. */
function workspaceRole(system: unknown): WorkspaceRole {
  return system === "owner" || system === "admin" || system === "viewer" ? system : "member";
}

/** A member as GET /api/members sends it: teams by name, the role nested. */
export function toMember(value: unknown): Member {
  const source = record(value, "member");
  const teams = list(source.teams, "teams");
  if (teams.some((team) => typeof team !== "string")) throw new Error("The brain sent no teams.");
  const role = record(source.role, "role");
  const member: Member = {
    id: text(source, "id"),
    name: text(source, "name"),
    email: text(source, "email"),
    role: workspaceRole(role.system),
    teams: teams as string[],
  };
  if (typeof role.name === "string" && role.name.trim() !== "") member.roleName = role.name;
  if (typeof role.id === "string" && role.id !== "") member.roleId = role.id;
  if (source.avatar_url === null || typeof source.avatar_url === "string") {
    member.avatarUrl = source.avatar_url;
  }
  return member;
}

function toShareMember(value: unknown): ShareMember {
  const source = record(value, "share member");
  const type = source.subject_type;
  if (type !== "person" && type !== "team") throw new Error("The brain sent an unknown subject.");
  const role = source.role;
  if (!isShareLevel(role)) throw new Error("The brain sent an unknown share level.");
  return {
    subject_type: type as ShareSubjectType,
    subject_id: text(source, "subject_id"),
    name: text(source, "name"),
    role,
  };
}

/** A share as GET and PUT /api/tasks/{id}/share send it: the owner entry first. */
export function toTaskShare(value: unknown): TaskShare {
  const source = record(value, "share");
  const visibility = source.visibility;
  if (!isShareVisibility(visibility)) throw new Error("The brain sent an unknown visibility.");
  const share: TaskShare = {
    visibility,
    members: list(source.members, "members").map(toShareMember),
  };
  if (typeof source.team_id === "string") share.team_id = source.team_id;
  if (typeof source.private_read === "boolean") share.private_read = source.private_read;
  return share;
}

/** The PUT body of a share: team_id only when the owner names a team. */
export function shareBody(update: ShareUpdate): Json {
  return {
    visibility: update.visibility,
    ...(update.visibility === "team" && update.team_id ? { team_id: update.team_id } : {}),
    members: update.members.map(({ subject_type, subject_id, role }) => ({ subject_type, subject_id, role })),
  };
}

/** A chat as GET /api/chats lists it: named by its first user line, with its newest line as the preview. */
export function toChatSummary(value: unknown): ChatSummary {
  const source = record(value, "chat");
  return {
    id: text(source, "id"),
    title: text(source, "title"),
    preview: text(source, "preview"),
    last_activity: text(source, "last_activity"),
  };
}

function chatTurn(value: unknown): ChatTurn | undefined {
  if (!isRecord(value)) return;
  const { seq, role, tool_name, action, preview, output, output_hidden, offloaded, is_error, reason, tainted } = value;
  if (
    typeof seq !== "number" || !Number.isSafeInteger(seq) || seq < 1 ||
    (role !== "tool" && role !== "blocked" && role !== "simulated") ||
    typeof tool_name !== "string" || typeof action !== "string" || typeof preview !== "string" ||
    typeof output !== "string" || typeof reason !== "string" || typeof output_hidden !== "boolean" ||
    typeof offloaded !== "boolean" || typeof is_error !== "boolean" || typeof tainted !== "boolean"
  ) return;
  return {
    seq, role, tool_name, output_hidden, offloaded, is_error, tainted,
    action: output_hidden ? tool_name : action,
    preview: output_hidden ? "" : preview,
    output: output_hidden ? "" : output,
    reason: output_hidden ? "" : reason,
  };
}

// Dropping just one invalid citation would renumber all the ones after it.
function chatCitations(value: unknown): ChatCitation[] | undefined {
  if (!Array.isArray(value) || !value.length) return;
  const seen = new Set<string>();
  const citations: ChatCitation[] = [];
  for (const item of value) {
    if (!isRecord(item)) return;
    const { id, source_id, revision, seq, title } = item;
    if (
      typeof source_id !== "string" || !chatUUID.test(source_id) || source_id !== source_id.toLowerCase() ||
      typeof revision !== "number" || !Number.isSafeInteger(revision) || revision < 1 ||
      typeof seq !== "number" || !Number.isSafeInteger(seq) || seq < 0 ||
      typeof title !== "string" || typeof id !== "string" || id !== `${source_id}:${revision}:${seq}` || seen.has(id)
    ) return;
    seen.add(id);
    citations.push({ id, source_id, revision, seq, title });
  }
  return citations;
}

/**
 * A line as GET /api/chats/{id} sends it. A user line carries no model; a cost
 * the brain does not know stays null, so it never reads as free.
 */
export function toChatLine(value: unknown): ChatLine {
  const source = record(value, "line");
  const role = source.role;
  if (!isRole(role)) throw new Error("The brain sent an unknown role.");
  const model = source.model;
  if (model !== null && typeof model !== "string") throw new Error("The brain sent no model.");
  const cost = source.cost_usd;
  if (cost !== null && !(typeof cost === "number" && Number.isFinite(cost) && cost >= 0)) throw new Error("The brain sent no cost_usd.");
  const parsed: ChatLine = {
    id: text(source, "id"),
    role,
    body: text(source, "body"),
    model,
    tokens: nonNegativeWhole(source, "tokens"),
    cost_usd: cost,
    at: text(source, "at"),
  };
  // A legacy line omits its detail or sends null. What is sent is taken as it is or refused, never clamped.
  for (const key of lineCounts) {
    if (source[key] != null) parsed[key] = nonNegativeWhole(source, key);
  }
  if (source.price_source !== undefined) parsed.price_source = chatPriceSource(source.price_source);
  if (source.estimated !== undefined) parsed.estimated = flag(source, "estimated");
  if (typeof source.duration_ms === "number" && Number.isFinite(source.duration_ms)) {
    parsed.duration_ms = Math.max(0, Math.trunc(source.duration_ms));
  }
  if (source.author_id === null || typeof source.author_id === "string") parsed.author_id = source.author_id;
  if (source.author_name === null || typeof source.author_name === "string") parsed.author_name = source.author_name;
  if (source.author_avatar === null || typeof source.author_avatar === "string") {
    parsed.author_avatar = source.author_avatar;
  }
  // The reply fields are sent by a brain that writes replies; an older one omits them.
  const status = source.status;
  if (status === "done" || status === "failed" || status === "stopped") parsed.status = status;
  if (typeof source.reply_to === "string") parsed.reply_to = source.reply_to;
  if (source.pending === true) parsed.pending = true;
  if (role === "assistant") {
    if (Array.isArray(source.turns)) {
      const turns = source.turns.map(chatTurn).filter((turn) => turn !== undefined);
      if (turns.length) parsed.turns = turns;
    }
    const citations = chatCitations(source.citations);
    if (citations) parsed.citations = citations;
  }
  if (Array.isArray(source.attempts) && source.attempts.length > 0) {
    parsed.attempts = source.attempts.map((item) => {
      const attempt = record(item, "attempt");
      const parsedAttempt: ChatAttempt = { model: text(attempt, "model"), reason: text(attempt, "reason") };
      // A limit is kept only with a reset day; anything else reads as a plain attempt.
      if (isChatLimit(attempt.limit) && isCalendarDay(attempt.resets_on)) {
        parsedAttempt.limit = attempt.limit;
        parsedAttempt.resets_on = attempt.resets_on;
      }
      return parsedAttempt;
    });
  }
  if (Array.isArray(source.attachments) && source.attachments.length > 0) {
    parsed.attachments = source.attachments.map((item) => {
      const att = record(item, "attachment");
      const parsedAtt: ChatAttachment = {
        name: text(att, "name"),
        mime: text(att, "mime"),
        size_bytes: whole(att, "size_bytes"),
      };
      if (typeof att.image_id === "string" && att.image_id !== "") parsedAtt.image_id = att.image_id;
      if (typeof att.sha256 === "string" && att.sha256 !== "") parsedAtt.sha256 = att.sha256;
      return parsedAtt;
    });
  }
  return parsed;
}

/** A flag the brain leaves out when false. Sent, it must be a boolean: null or "true" is refused. */
function optionalFlag(source: Json, key: string): boolean {
  return key in source ? flag(source, key) : false;
}

function toRouteHop(value: unknown): RouteHop {
  const source = record(value, "hop");
  const hop: RouteHop = {
    position: whole(source, "position"),
    adapter: text(source, "adapter"),
    model: text(source, "model"),
    weight: whole(source, "weight"),
    retry: whole(source, "retry"),
    link_id: text(source, "link_id"),
    unavailable: optionalFlag(source, "unavailable"),
  };
  if (hop.link_id === "") throw new Error("The brain sent no link_id.");
  if (typeof source.account_id === "string" && source.account_id !== "") hop.account_id = source.account_id;
  return hop;
}

function routeVisibility(value: unknown): RouteVisibility {
  if (value === "private" || value === "team" || value === "everyone") return value;
  throw new Error("The brain sent an unknown route visibility.");
}

/**
 * A route as GET /api/gateway/routes sends it. The brain sends no scope: every
 * route listed is the workspace's, so it reads as global.
 */
export function toGatewayRoute(value: unknown): GatewayRoute {
  const source = record(value, "route");
  const capability = source.capability;
  if (!(routeCapabilities as readonly unknown[]).includes(capability)) {
    throw new Error("The brain sent an unknown route capability.");
  }
  const decision = source.decision;
  if (decision !== "" && decision !== "yesno" && decision !== "choice") {
    throw new Error("The brain sent an unknown route decision.");
  }
  if (typeof source.usable !== "boolean") throw new Error("The brain sent no usable.");
  const route: GatewayRoute = {
    name: text(source, "name"),
    scope: source.scope === "own" ? "own" : "global",
    capability: capability as RouteCapability,
    decision: decision as RouteDecision,
    usable: source.usable,
    hops: list(source.hops, "hops").map(toRouteHop),
    installed: flag(source, "installed"),
    visibility: routeVisibility(source.visibility),
    team_ids: strings(source.team_ids, "team_ids"),
    team_names: strings(source.team_names, "team_names"),
    can_manage: flag(source, "can_manage"),
    is_owner: flag(source, "is_owner"),
  };
  if (typeof source.id === "string" && source.id !== "") route.id = source.id;
  if (typeof source.can_use === "boolean") route.can_use = source.can_use;
  return route;
}

const roleNames: readonly ModelRoleName[] = ["chat", "summarize", "memory_extract", "memory_embed"];
const roleSources: readonly ModelRoleSource[] = ["saved", "automatic", "reply", "configured"];
const roleStates: readonly ModelRoleState[] = [
  "ready",
  "stale",
  "no_usable_model",
  "same_as_reply",
  "route_missing",
  "memory_off",
];

/**
 * One row of GET /api/models/roles. route and model must be sent, each null
 * or whole: a missing key is refused so it never reads as nothing chosen.
 */
export function toModelRole(value: unknown): ModelRole {
  const source = record(value, "role");
  const role = source.role;
  if (!roleNames.some((known) => known === role)) throw new Error("The brain sent an unknown role.");
  const from = source.source;
  if (!roleSources.some((known) => known === from)) throw new Error("The brain sent an unknown role source.");
  const state = source.state;
  if (!roleStates.some((known) => known === state)) throw new Error("The brain sent an unknown role state.");
  if (!("route" in source) || !("model" in source)) throw new Error("The brain sent no route or model.");
  let route: ModelRole["route"] = null;
  if (source.route !== null) {
    const sent = record(source.route, "route");
    route = { id: textOrNull(sent, "id"), name: text(sent, "name") };
  }
  let model: ModelRole["model"] = null;
  if (source.model !== null) {
    const sent = record(source.model, "model");
    model = { account_id: text(sent, "account_id"), model_id: text(sent, "model_id") };
  }
  return { role: role as ModelRoleName, source: from as ModelRoleSource, state: state as ModelRoleState, route, model };
}

const chatUUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function filled(value: unknown): value is string {
  return typeof value === "string" && value !== "";
}

/**
 * The pending hold of a chat, or undefined unless it is whole: a malformed hold
 * shows no card rather than failing the chat read.
 */
export function toChatHold(value: unknown): ChatHold | undefined {
  if (!isRecord(value)) return undefined;
  const source = value;
  if (typeof source.id !== "string" || !chatUUID.test(source.id)) return undefined;
  if (typeof source.line_id !== "string" || !chatUUID.test(source.line_id)) return undefined;
  if (!filled(source.action)) return undefined;
  if (!Array.isArray(source.calls)) return undefined;
  const calls: ChatHoldCall[] = [];
  for (const item of source.calls) {
    if (!isRecord(item)) return undefined;
    const { call_id, tool_name, action, preview, untrusted_origin } = item;
    if (!filled(call_id) || !filled(tool_name) || !filled(action) || !filled(preview)) return undefined;
    if (typeof untrusted_origin !== "boolean") return undefined;
    calls.push({ call_id, tool_name, action, preview, untrusted_origin });
  }
  if (calls.length === 0) return undefined;
  return {
    id: source.id,
    line_id: source.line_id,
    action: source.action,
    can_allow_for_chat: source.can_allow_for_chat === true,
    calls,
  };
}

/** A chat in full, as GET /api/chats/{id} sends it: lines oldest first. */
export function toChat(value: unknown): Chat {
  const source = record(value, "chat");
  const chat: Chat = { id: text(source, "id"), lines: list(source.lines, "lines").map(toChatLine) };
  if (typeof source.tainted === "boolean") chat.tainted = source.tainted;
  if (typeof source.private_read === "boolean") chat.private_read = source.private_read;
  if (typeof source.can_edit === "boolean") chat.can_edit = source.can_edit;
  if (typeof source.can_delete === "boolean") chat.can_delete = source.can_delete;
  if (typeof source.title === "string") chat.title = source.title;
  const hold = toChatHold(source.hold);
  if (hold) chat.hold = hold;
  return chat;
}

const planKinds: readonly ProviderPlanKind[] = ["metered", "subscription", "local"];
const providerStatuses: readonly ProviderStatus[] = [
  "Connected",
  "Not connected",
  "Rate limited",
  "Key rejected",
  "Offline",
  "Turned off by your workspace",
];

/** A list of text. A missing list, or one that is not all text, is refused. */
function strings(value: unknown, what: string): string[] {
  const items = list(value, what);
  if (items.some((item) => typeof item !== "string")) throw new Error(`The brain sent no ${what}.`);
  return items as string[];
}

const providerVisibilities: readonly ProviderVisibility[] = ["private", "team", "everyone"];

/**
 * A provider account as GET /api/providers and the write routes send it.
 * base_url is left out when the account has none. The brain never sends a key,
 * so none is read. visibility is private, team or everyone. can_manage says
 * who may change the account, can_use who may route a call through it, and
 * is_owner whether this person owns it. is_owner is for the screen only.
 */
export function toProvider(value: unknown): ListedProvider {
  const source = record(value, "provider");
  const plan = source.plan_kind;
  if (!planKinds.some((kind) => kind === plan)) throw new Error("The brain sent an unknown plan kind.");
  const status = source.status;
  if (!providerStatuses.some((known) => known === status)) throw new Error("The brain sent an unknown status.");
  const visibility = source.visibility;
  if (!providerVisibilities.some((known) => known === visibility)) {
    throw new Error("The brain sent an unknown visibility.");
  }
  if (typeof source.usable !== "boolean") throw new Error("The brain sent no usable.");
  if (typeof source.can_manage !== "boolean") throw new Error("The brain sent no can_manage.");
  if (typeof source.can_use !== "boolean") throw new Error("The brain sent no can_use.");
  if (typeof source.is_owner !== "boolean") throw new Error("The brain sent no is_owner.");
  const account: ListedProvider = {
    id: text(source, "id"),
    provider: text(source, "provider"),
    name: text(source, "name"),
    adapter: text(source, "adapter"),
    plan_kind: plan as ProviderPlanKind,
    status: status as ProviderStatus,
    models: strings(source.models, "models"),
    usable: source.usable,
    usable_models: strings(source.usable_models, "usable_models"),
    visibility: visibility as ProviderVisibility,
    team_ids: strings(source.team_ids, "team_ids"),
    team_names: strings(source.team_names, "team_names"),
    can_manage: source.can_manage,
    can_use: source.can_use,
    is_owner: source.is_owner,
  };
  if (typeof source.base_url === "string" && source.base_url !== "") account.base_url = source.base_url;
  if (typeof source.pricing_provider === "string" && source.pricing_provider !== "") account.pricing_provider = source.pricing_provider;
  if (isRecord(source.pricing_models)) {
    account.pricing_models = Object.fromEntries(Object.entries(source.pricing_models).filter((entry): entry is [string, string] => typeof entry[1] === "string"));
  }
  account.enabled = source.enabled !== false;
  if (typeof source.key_hint === "string" && source.key_hint !== "") account.key_hint = source.key_hint;
  if (typeof source.key_changed_at === "string") account.key_changed_at = source.key_changed_at;
  if (typeof source.key_changed_by === "string" && source.key_changed_by !== "") {
    account.key_changed_by = source.key_changed_by;
  }
  account.enabled_models = Array.isArray(source.enabled_models)
    ? source.enabled_models.map(toEnabledModel)
    : account.models.map((id) => ({ id, listed: true, retired: false }));
  return account;
}

function toEnabledModel(value: unknown): EnabledModel {
  const source = record(value, "enabled model");
  const model: EnabledModel = { id: text(source, "id"), listed: source.listed === true, retired: source.retired === true };
  if (typeof source.kind === "string") model.kind = source.kind;
  if (Array.isArray(source.inputs)) model.inputs = source.inputs.filter((input): input is string => typeof input === "string");
  if (typeof source.reasoning === "boolean") model.reasoning = source.reasoning;
  return model;
}

/** A whole number, or undefined when the brain left it out. */
function optionalWhole(source: Json, key: string): number | undefined {
  const value = source[key];
  return typeof value === "number" && Number.isFinite(value) ? value : undefined;
}

/** A rate in USD per million tokens, or null when the brain sends none. */
function usdRate(source: Json, key: string): number | null {
  const value = source[key];
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

/** A rate in micro-USD per million tokens, or null when it is not set. */
function microRate(source: Json, key: string): number | null {
  const value = source[key];
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : null;
}

/** One vendor of GET /api/providers/vendors. A plan the web does not know is no suggestion. */
export function toVendor(value: unknown): ProviderVendor {
  const source = record(value, "vendor");
  const vendor: ProviderVendor = {
    key: text(source, "key"),
    name: text(source, "name"),
    adapter: text(source, "adapter"),
    default_base_url: text(source, "default_base_url"),
  };
  const plan = source.suggested_plan;
  if (planKinds.some((kind) => kind === plan)) vendor.suggested_plan = plan as ProviderPlanKind;
  return vendor;
}

/** One model a provider listed. Pricing keeps only its text rates. */
export function toSeenModel(value: unknown): SeenModel {
  const source = record(value, "model");
  const seen: SeenModel = { id: text(source, "id") };
  if (typeof source.display_name === "string" && source.display_name !== "") seen.display_name = source.display_name;
  const context = optionalWhole(source, "context_length");
  if (context !== undefined && context > 0) seen.context_length = context;
  if (isRecord(source.pricing)) {
    const pricing: Record<string, string> = {};
    for (const [key, rate] of Object.entries(source.pricing)) {
      if (typeof rate === "string") pricing[key] = rate;
    }
    seen.pricing = pricing;
  }
  return seen;
}

/** One models.dev row of GET /api/providers/catalog. */
export function toCatalogModel(value: unknown): CatalogModel {
  const source = record(value, "catalog row");
  const row: CatalogModel = {
    model: text(source, "model"),
    kind: typeof source.kind === "string" ? source.kind : "",
    context_window: optionalWhole(source, "context_window") ?? 0,
    input_usd_per_mtok: usdRate(source, "input_usd_per_mtok"),
    output_usd_per_mtok: usdRate(source, "output_usd_per_mtok"),
    cache_read_usd_per_mtok: usdRate(source, "cache_read_usd_per_mtok"),
    cache_write_usd_per_mtok: usdRate(source, "cache_write_usd_per_mtok"),
    inputs: Array.isArray(source.inputs) ? source.inputs.filter((input): input is string => typeof input === "string") : [],
    tools: source.tools === true,
    structured: source.structured === true,
    reasoning: source.reasoning === true,
  };
  if (typeof source.lifecycle === "string" && source.lifecycle !== "") row.lifecycle = source.lifecycle;
  if (typeof source.retires_at === "string" && source.retires_at !== "") row.retires_at = source.retires_at;
  return row;
}

function toEmbeddingAccount(value: unknown): EmbeddingAccount {
  const source = record(value, "embedding account");
  return { id: text(source, "id"), label: text(source, "label"), house: source.house === true };
}

function toEmbeddingReindex(value: unknown): EmbeddingReindex | null {
  if (value === null || value === undefined) return null;
  const source = record(value, "embedding reindex");
  return { state: text(source, "state"), account_id: text(source, "account_id"), model: text(source, "model"), total: whole(source, "total"), done: whole(source, "done"), error: text(source, "error") };
}

function toEmbeddingSetting(value: unknown): EmbeddingSetting {
  const source = record(value, "embedding setting");
  return { account: source.account === null ? null : toEmbeddingAccount(source.account), model: text(source, "model"), can_change: source.can_change === true, reindex: toEmbeddingReindex(source.reindex) };
}

function toEmbeddingEstimate(value: unknown): EmbeddingEstimate {
  const source = record(value, "embedding estimate");
  return { chunks: whole(source, "chunks"), facts: whole(source, "facts"), tokens: whole(source, "tokens"), cost_micro_usd: microRate(source, "cost_micro_usd"), cost_source: text(source, "cost_source"), account: toEmbeddingAccount(source.account) };
}

const priceRates: readonly PriceRate[] = ["input", "output", "cache_read", "cache_write"];
const priceSources: readonly PriceSource[] = ["override", "provider", "models_dev", "other_provider", "none"];

function priceSource(value: unknown): PriceSource {
  return priceSources.some((known) => known === value) ? (value as PriceSource) : "none";
}

/** The merged view names each rate in USD; the override and warnings in micro-USD. */
const usdKeys: Readonly<Record<PriceRate, string>> = {
  input: "input_usd_per_mtok",
  output: "output_usd_per_mtok",
  cache_read: "cache_read_usd_per_mtok",
  cache_write: "cache_write_usd_per_mtok",
};

const microKeys: Readonly<Record<PriceRate, string>> = {
  input: "input_micro_usd_per_mtok",
  output: "output_micro_usd_per_mtok",
  cache_read: "cache_read_micro_usd_per_mtok",
  cache_write: "cache_write_micro_usd_per_mtok",
};

function toPriceOverride(value: unknown): PriceOverride {
  const source = record(value, "override");
  const override: PriceOverride = {
    input: microRate(source, microKeys.input),
    output: microRate(source, microKeys.output),
    cache_read: microRate(source, microKeys.cache_read),
    cache_write: microRate(source, microKeys.cache_write),
  };
  if (typeof source.updated_by === "string" && source.updated_by !== "") override.updated_by = source.updated_by;
  if (typeof source.updated_at === "string") override.updated_at = source.updated_at;
  return override;
}

function toPriceWarning(value: unknown): PriceWarning | null {
  const source = record(value, "warning");
  const rate = priceRates.find((item) => microKeys[item] === source.field);
  const override = microRate(source, "override_micro_usd_per_mtok");
  const base = microRate(source, "base_micro_usd_per_mtok");
  if (!rate || override === null || base === null) return null;
  return { rate, override, base, base_source: priceSource(source.base_source) };
}

/**
 * GET /api/providers/{id}/pricing and the override writes. A rate the
 * override set is taken from the override in micro-USD, exactly; any other is
 * the merged USD rate, rounded to whole micro-USD.
 */
export function toModelPricing(value: unknown): ModelPricing {
  const source = record(value, "pricing");
  const merged = record(source.merged, "pricing");
  const sources = isRecord(merged.sources) ? merged.sources : {};
  const override = source.override == null ? undefined : toPriceOverride(source.override);
  const rates = {} as MicroRates;
  const from = {} as Record<PriceRate, PriceSource>;
  for (const rate of priceRates) {
    from[rate] = priceSource(sources[usdKeys[rate]]);
    const usd = usdRate(merged, usdKeys[rate]);
    const exact = from[rate] === "override" ? override?.[rate] : undefined;
    rates[rate] = exact ?? (usd === null ? null : Math.round(usd * 1_000_000));
  }
  const pricing: ModelPricing = {
    model: text(merged, "model"),
    rates,
    sources: from,
    warnings: Array.isArray(source.warnings)
      ? source.warnings.map(toPriceWarning).filter((item): item is PriceWarning => item !== null)
      : [],
  };
  if (merged.context_window !== undefined) pricing.context_window = nonNegativeWhole(merged, "context_window");
  if (override) pricing.override = override;
  if (typeof merged.lifecycle === "string" && merged.lifecycle !== "") pricing.lifecycle = merged.lifecycle;
  if (typeof merged.retires_at === "string" && merged.retires_at !== "") pricing.retires_at = merged.retires_at;
  return pricing;
}

/** GET /api/providers/{id}/uses. */
export function toProviderUses(value: unknown): ProviderUses {
  const source = record(value, "uses");
  const names = (key: string) => (Array.isArray(source[key]) ? strings(source[key], key) : []);
  return { routes: names("routes"), agents: names("agents"), automations: names("automations") };
}

/** The PUT body of an override: every rate, null where it is not set. */
export function priceOverrideBody(model: string, rates: MicroRates): Json {
  const body: Json = { model };
  for (const rate of priceRates) body[microKeys[rate]] = rates[rate];
  return body;
}

/** An agent as GET /api/agents and the write routes send it. */
export function toAgent(value: unknown): AgentProfile {
  const source = record(value, "agent");
  const visibility = source.visibility;
  if (!providerVisibilities.some((known) => known === visibility)) {
    throw new Error("The brain sent an unknown visibility.");
  }
  if (typeof source.enabled !== "boolean") throw new Error("The brain sent no enabled.");
  if (typeof source.usable !== "boolean") throw new Error("The brain sent no usable.");
  if (typeof source.can_manage !== "boolean") throw new Error("The brain sent no can_manage.");
  if (typeof source.can_use !== "boolean") throw new Error("The brain sent no can_use.");
  const planApproval = source.plan_approval === undefined ? "risky" : source.plan_approval;
  if (!planApprovals.some((known) => known === planApproval)) {
    throw new Error("The brain sent an unknown plan approval mode.");
  }
  const names = (key: string) => (source[key] === undefined ? [] : strings(source[key], key));
  return {
    id: text(source, "id"),
    name: text(source, "name"),
    description: text(source, "description"),
    prompt_overlay: text(source, "prompt_overlay"),
    route: text(source, "route"),
    model_provider: text(source, "model_provider"),
    model_id: text(source, "model_id"),
    enabled: source.enabled,
    usable: source.usable,
    visibility: visibility as ProviderVisibility,
    team_ids: strings(source.team_ids, "team_ids"),
    team_names: strings(source.team_names, "team_names"),
    can_use: source.can_use,
    can_manage: source.can_manage,
    plan_approval: planApproval as PlanApproval,
    tool_classes: names("tool_classes"),
    connector_ids: names("connector_ids"),
    knowledge_folder_ids: names("knowledge_folder_ids"),
    check_criteria: source.check_criteria === undefined ? [] : list(source.check_criteria, "check_criteria"),
  };
}

const planApprovals: readonly PlanApproval[] = ["always", "risky", "never"];

/** A kind the web knows. Any other string is a file with no viewer. */
function artifactKind(value: unknown): ArtifactKind {
  if (typeof value !== "string") throw new Error("The brain sent no kind.");
  return (artifactKinds as readonly string[]).includes(value) ? (value as ArtifactKind) : "binary";
}

/** Size in bytes: a whole number, never negative. */
function sizeBytes(source: Json): number {
  const value = source.size;
  if (typeof value !== "number" || !Number.isInteger(value) || value < 0) {
    throw new Error("The brain sent no size.");
  }
  return value;
}

/**
 * An artifact as GET /api/tasks/{id}/artifacts sends it. A kind this web does
 * not know reads as a plain file, so a newer server still lists the row.
 */
export function toArtifactRecord(value: unknown): ArtifactRecord {
  const source = record(value, "artifact");
  return {
    id: text(source, "id"),
    name: text(source, "name"),
    kind: artifactKind(source.kind),
    mime: text(source, "mime"),
    size: sizeBytes(source),
    created_at: text(source, "created_at"),
  };
}

/**
 * A diff as GET /api/artifacts/{id}/diff sends it. An empty files list is a
 * diff with no changes. A file needs a path and at least one side.
 */
export function toArtifactDiff(value: unknown): ArtifactDiff {
  const source = record(value, "diff");
  return {
    files: list(source.files, "files").map((item) => {
      const file = record(item, "file");
      const path = text(file, "path");
      if (path.trim() === "") throw new Error("The brain sent no path.");
      const before = textOrNull(file, "before");
      const after = textOrNull(file, "after");
      if (before === null && after === null) throw new Error("The brain sent no change.");
      return { path, before, after };
    }),
  };
}

/** The answer of POST /api/providers/test: ok, and a plain sentence when it is not. */
export function toTestResult(value: unknown): TestResult {
  const source = record(value, "test result");
  if (typeof source.ok !== "boolean") throw new Error("The brain sent no ok.");
  const result: TestResult = { ok: source.ok };
  if (typeof source.error === "string" && source.error !== "") result.error = source.error;
  if (Array.isArray(source.models)) result.models = source.models.map(toSeenModel);
  return result;
}

/** A field with a value, or nothing: an add and a test never send an empty value. */
function given(key: string, value: string | undefined): Json {
  return value === undefined || value === "" ? {} : { [key]: value };
}

/**
 * The sharing of a write. A new personal account, and a write that leaves
 * sharing alone, send none. A change to private sends private and no teams.
 * A team account names its teams. A workspace account takes none.
 */
function sharing(input: { visibility?: ProviderVisibility; team_ids?: string[] }, change = false): Json {
  if (input.visibility === undefined) return {};
  if (input.visibility === "private") return change ? { visibility: "private" } : {};
  return input.visibility === "team"
    ? { visibility: "team", team_ids: input.team_ids ?? [] }
    : { visibility: "everyone" };
}

/** The POST body of a new account: the picker's adapter becomes the brain's adapter key. */
export function providerAddBody(input: ProviderAdd): Json {
  return {
    provider: input.provider,
    name: input.name,
    adapter: adapterKey(input.adapter),
    plan_kind: input.plan_kind,
    ...given("base_url", input.base_url),
    ...given("api_key", input.api_key),
    models: input.models,
    ...sharing(input),
  };
}

/**
 * The PUT body of a change. A field left out stays as it is; an emptied base
 * URL is sent as "" so the brain clears the saved address, and without an
 * api_key the saved key stays.
 */
export function providerChangeBody(input: ProviderChange): Json {
  return {
    ...(input.name !== undefined ? { name: input.name } : {}),
    ...(input.plan_kind !== undefined ? { plan_kind: input.plan_kind } : {}),
    ...(input.base_url !== undefined ? { base_url: input.base_url } : {}),
    ...given("api_key", input.api_key),
    ...(input.models !== undefined ? { models: input.models } : {}),
    ...(input.enabled !== undefined ? { enabled: input.enabled } : {}),
    ...sharing(input, true),
  };
}

/**
 * The body of a test. plan_kind is sent whenever it is known, because the base
 * URL rules depend on it. An id with no api_key tests the saved key.
 */
export function providerTestBody(config: ProviderProbe): Json {
  return {
    provider: config.provider,
    ...(config.adapter !== undefined ? { adapter: adapterKey(config.adapter) } : {}),
    ...(config.plan_kind !== undefined ? { plan_kind: config.plan_kind } : {}),
    ...given("base_url", config.base_url),
    ...given("api_key", config.api_key),
    ...given("model", config.model),
    ...given("id", config.id),
  };
}

type WriteRequest = {
  method: "POST" | "PUT" | "PATCH" | "DELETE";
  body?: unknown;
  headers?: Record<string, string>;
};

async function call(path: string, init?: WriteRequest): Promise<unknown> {
  // Writes may be gated on a recent passkey; reads never are.
  return init ? withStepUp(() => send(path, init)) : send(path);
}

async function send(path: string, init?: WriteRequest): Promise<unknown> {
  const requestBody = init?.body;
  const isForm = typeof FormData !== "undefined" && requestBody instanceof FormData;
  const headers = requestBody !== undefined && !isForm
    ? { "content-type": "application/json", ...init?.headers }
    : init?.headers;
  const response = await fetch(path, {
    credentials: "include",
    ...(init ? { method: init.method } : {}),
    ...(headers ? { headers } : {}),
    ...(requestBody !== undefined ? { body: isForm ? requestBody : JSON.stringify(requestBody) } : {}),
  });
  // 202 Accepted and 204 No Content: a stored chat line (202) and a dismissed
  // notification (204) both answer with no body to read.
  if (response.status === 202 || response.status === 204) return null;
  let body: unknown = null;
  try {
    body = await response.json();
  } catch {
    // A refusal can come with no JSON body.
    if (response.ok) throw new Error("The brain sent no JSON.");
  }
  if (!response.ok) {
    const sent: Record<string, unknown> = isRecord(body) ? body : {};
    // A refused task open can still name the Failed task it made.
    throw new BrainError(
      response.status,
      typeof sent.error === "string" ? sent.error : undefined,
      undefined,
      typeof sent.id === "string" ? sent.id : undefined,
    );
  }
  return body;
}

/** GET a route whose body is text, not JSON. A refusal still carries the JSON error the brain sends. */
async function callText(path: string): Promise<string> {
  const response = await fetch(path, { credentials: "include" });
  if (!response.ok) {
    let message: string | undefined;
    try {
      const body: unknown = await response.json();
      if (isRecord(body) && typeof body.error === "string") message = body.error;
    } catch {
      // A refusal can come with no JSON body.
    }
    throw new BrainError(response.status, message);
  }
  return response.text();
}

/**
 * Money as whole micro-USD, or null when the brain says the cost is unknown.
 * A field that is missing is refused, so an absent cost never reads as unknown
 * and a null never reads as 0.
 */
function microOrNull(source: Json, key: string): number | null {
  const value = source[key];
  if (value === null) return null;
  if (typeof value !== "number" || !Number.isSafeInteger(value)) throw new Error(`The brain sent no ${key}.`);
  return value;
}

function micro(source: Json, key: string): number {
  const value = microOrNull(source, key);
  if (value === null) throw new Error(`The brain sent no ${key}.`);
  return value;
}

function flag(source: Json, key: string): boolean {
  const value = source[key];
  if (typeof value !== "boolean") throw new Error(`The brain sent no ${key}.`);
  return value;
}

function usageRange(value: unknown): UsageRange {
  if (value === "today" || value === 7 || value === 30 || value === 90) return value;
  throw new Error("The brain sent an unknown range.");
}

function bucketUnit(value: unknown): UsageBucketUnit {
  if (value === "hour" || value === "day") return value;
  throw new Error("The brain sent an unknown bucket.");
}

const usageGroups: readonly string[] = ["person", "team", "agent", "model", "provider", "source"];

function usageGroup(value: unknown): UsageGroup {
  if (typeof value === "string" && usageGroups.includes(value)) return value as UsageGroup;
  throw new Error("The brain sent an unknown group.");
}

function toProviderShare(value: unknown): UsageProviderShare {
  const source = record(value, "provider share");
  return {
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    requests: whole(source, "requests"),
    errors: whole(source, "errors"),
    tokens: whole(source, "tokens"),
  };
}

function toModelShare(value: unknown): UsageModelShare {
  const source = record(value, "model share");
  return { spend_micro_usd: microOrNull(source, "spend_micro_usd"), tokens: whole(source, "tokens") };
}

function shares<T>(value: unknown, what: string, read: (item: unknown) => T): Record<string, T> {
  const source = record(value, what);
  return Object.fromEntries(Object.entries(source).map(([key, item]) => [key, read(item)]));
}

function toUsageBucket(value: unknown): UsageBucket {
  const source = record(value, "bucket");
  return {
    at: text(source, "at"),
    requests: whole(source, "requests"),
    errors: whole(source, "errors"),
    input: whole(source, "input"),
    output: whole(source, "output"),
    cache_read: whole(source, "cache_read"),
    cache_write: whole(source, "cache_write"),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    estimated: flag(source, "estimated"),
    list_price_micro_usd: microOrNull(source, "list_price_micro_usd"),
    by_provider: shares(source.by_provider, "provider shares", toProviderShare),
    by_model: shares(source.by_model, "model shares", toModelShare),
  };
}

function toUsageProvider(value: unknown): UsageProvider {
  const source = record(value, "provider");
  const scope = source.scope;
  if (scope !== "global" && scope !== "own") throw new Error("The brain sent an unknown scope.");
  const latency = record(source.latency_ms, "latency");
  return {
    id: text(source, "id"),
    name: text(source, "name"),
    scope,
    plan_kind: text(source, "plan_kind"),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    requests: whole(source, "requests"),
    errors: whole(source, "errors"),
    latency_ms: { p50: whole(latency, "p50"), p95: whole(latency, "p95"), p99: whole(latency, "p99") },
  };
}

function toUsageModel(value: unknown): UsageModel {
  const source = record(value, "model");
  return {
    id: text(source, "id"),
    name: text(source, "name"),
    provider_id: text(source, "provider_id"),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    tokens: whole(source, "tokens"),
  };
}

function toUsageSource(value: unknown): UsageSource {
  const source = record(value, "source");
  return {
    source: text(source, "source"),
    requests: whole(source, "requests"),
    tokens: whole(source, "tokens"),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
  };
}

function toUsageTaskModel(value: unknown): UsageTaskModel {
  const source = record(value, "task model");
  return {
    model_id: text(source, "model_id"),
    cost_micro_usd: microOrNull(source, "cost_micro_usd"),
    input: whole(source, "input"),
    output: whole(source, "output"),
    cache_read: whole(source, "cache_read"),
    cache_write: whole(source, "cache_write"),
  };
}

function toUsageTask(value: unknown): UsageTask {
  const source = record(value, "task");
  return {
    task_id: text(source, "task_id"),
    goal: text(source, "goal"),
    input: whole(source, "input"),
    output: whole(source, "output"),
    cache_read: whole(source, "cache_read"),
    cache_write: whole(source, "cache_write"),
    cost_micro_usd: microOrNull(source, "cost_micro_usd"),
    by_model: list(source.by_model, "task models").map(toUsageTaskModel),
  };
}

/** GET /api/usage as the gateway sends it. */
export function toUsage(value: unknown): Usage {
  const source = record(value, "usage");
  return {
    range: usageRange(source.range),
    bucket: bucketUnit(source.bucket),
    time_zone: text(source, "time_zone"),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    estimated: flag(source, "estimated"),
    unpriced_calls: whole(source, "unpriced_calls"),
    list_price_micro_usd: microOrNull(source, "list_price_micro_usd"),
    buckets: list(source.buckets, "buckets").map(toUsageBucket),
    providers: list(source.providers, "providers").map(toUsageProvider),
    models: list(source.models, "models").map(toUsageModel),
    sources: list(source.sources, "sources").map(toUsageSource),
    tasks: list(source.tasks, "tasks").map(toUsageTask),
  };
}

function workspaceBand(value: unknown): WorkspaceBand {
  if (value === "none" || value === "80%" || value === "reached") return value;
  throw new Error("The brain sent an unknown workspace_band.");
}

function toLimitRow(value: unknown): UsageLimitRow {
  const source = record(value, "limit row");
  return {
    kind: text(source, "kind"),
    ...(typeof source.subject_id === "string" ? { subject_id: source.subject_id } : {}),
    amount_micro_usd: microOrNull(source, "amount_micro_usd"),
    spent_micro_usd: micro(source, "spent_micro_usd"),
    held_micro_usd: micro(source, "held_micro_usd"),
  };
}

/**
 * GET /api/usage/limits as the gateway sends it. `rows` is left out unless the
 * gateway sent a list (even an empty one), because its presence says the person
 * holds usage:view. A null or any other value is not a list and does not count.
 * The workspace's spend and holds come as a pair, sent only with usage:view;
 * one without the other is refused.
 */
export function toUsageLimits(value: unknown): UsageLimits {
  const source = record(value, "limits");
  const own = record(source.own, "own limits");
  const hasSpent = own.workspace_spent_micro_usd != null;
  const hasHeld = own.workspace_held_micro_usd != null;
  if (hasSpent !== hasHeld) {
    throw new Error(
      hasSpent
        ? "The brain sent workspace_spent_micro_usd without workspace_held_micro_usd."
        : "The brain sent workspace_held_micro_usd without workspace_spent_micro_usd.",
    );
  }
  return {
    period_start: text(source, "period_start"),
    own: {
      limit_micro_usd: microOrNull(own, "limit_micro_usd"),
      workspace_limit_micro_usd: microOrNull(own, "workspace_limit_micro_usd"),
      spent_micro_usd: micro(own, "spent_micro_usd"),
      held_micro_usd: micro(own, "held_micro_usd"),
      ...(hasSpent
        ? {
            workspace_spent_micro_usd: nonNegativeWhole(own, "workspace_spent_micro_usd"),
            workspace_held_micro_usd: nonNegativeWhole(own, "workspace_held_micro_usd"),
          }
        : {}),
      ...(own.workspace_band === undefined ? {} : { workspace_band: workspaceBand(own.workspace_band) }),
    },
    ...(Array.isArray(source.rows) ? { rows: source.rows.map(toLimitRow) } : {}),
  };
}

/** GET /api/workspace. Every field is required: a save sends them all back. */
export function toWorkspaceSettings(value: unknown): WorkspaceSettings {
  const source = record(value, "workspace");
  return {
    name: text(source, "name"),
    logo_url: text(source, "logo_url"),
    time_zone: text(source, "time_zone"),
    locale: text(source, "locale"),
    default_route: text(source, "default_route"),
    default_agent_id: textOrNull(source, "default_agent_id"),
    allow_member_providers: flag(source, "allow_member_providers"),
    allow_member_routes: flag(source, "allow_member_routes"),
    allow_member_connectors: flag(source, "allow_member_connectors"),
    allow_member_agents: flag(source, "allow_member_agents"),
    audit_client_details: flag(source, "audit_client_details"),
    sso_required: flag(source, "sso_required"),
    updated_at: text(source, "updated_at"),
  };
}

/** The switches the Workspace page edits. One left out keeps its fresh value. */
export type WorkspaceSwitches = Partial<
  Pick<WorkspaceSettingsUpdate, "allow_member_routes" | "allow_member_connectors" | "allow_member_agents" | "audit_client_details">
>;

/**
 * The PUT /api/workspace body: the fresh settings with only the name, the
 * default agent and the given switches changed. It names each field,
 * so updated_at is never sent (the brain refuses unknown fields).
 * An empty agent clears to null.
 */
export function workspaceUpdate(
  fresh: WorkspaceSettingsUpdate,
  name: string,
  agentId: string,
  switches: WorkspaceSwitches = {},
): WorkspaceSettingsUpdate {
  return {
    name,
    logo_url: fresh.logo_url,
    time_zone: fresh.time_zone,
    locale: fresh.locale,
    default_route: fresh.default_route,
    default_agent_id: agentId === "" ? null : agentId,
    allow_member_providers: fresh.allow_member_providers,
    allow_member_routes: switches.allow_member_routes ?? fresh.allow_member_routes,
    allow_member_connectors: switches.allow_member_connectors ?? fresh.allow_member_connectors,
    allow_member_agents: switches.allow_member_agents ?? fresh.allow_member_agents,
    audit_client_details: switches.audit_client_details ?? fresh.audit_client_details,
    sso_required: fresh.sso_required,
  };
}

/** A nested OCSF string, or "" when any step is missing. */
function nested(value: unknown, ...keys: (string | number)[]): string {
  let at: unknown = value;
  for (const key of keys) {
    if (typeof key === "number" ? !Array.isArray(at) : !isRecord(at)) return "";
    at = (at as Record<string | number, unknown>)[key];
  }
  return typeof at === "string" ? at : "";
}

function toAuditEvent(value: unknown): AuditEvent {
  const source = record(value, "audit event");
  const metadata = record(source.metadata, "metadata");
  return {
    uid: text(metadata, "uid"),
    sequence: whole(metadata, "sequence"),
    time: whole(source, "time"),
    action: nested(source, "api", "operation"),
    outcome: nested(source, "status_detail"),
    actor: nested(source, "actor", "user", "uid"),
    resource: [nested(source, "resources", 0, "type"), nested(source, "resources", 0, "uid")].filter(Boolean).join(" "),
  };
}

/** GET /api/audit/events: {events, next, more}. */
export function toAuditEventsPage(value: unknown): AuditEventsPage {
  const source = record(value, "audit events");
  if (typeof source.more !== "boolean") throw new Error("The brain sent no more.");
  return { events: list(source.events, "events").map(toAuditEvent), next: whole(source, "next"), more: source.more };
}

/** The audit read: after and limit first, then each filter that is set. */
export function auditPath(after: number, filter: AuditFilter): string {
  const query = new URLSearchParams({ after: String(after), limit: "50" });
  if (filter.action) query.set("action", filter.action);
  if (filter.outcome) query.set("outcome", filter.outcome);
  return `/api/audit/events?${query.toString()}`;
}

/** Whole micro-USD that can never be below zero, such as a spend counter. */
function nonNegativeWhole(source: Json, key: string): number {
  const value = micro(source, key);
  if (value < 0) throw new Error(`The brain sent no ${key}.`);
  return value;
}

function toUsageRow(value: unknown): UsageRow {
  const source = record(value, "row");
  return {
    id: text(source, "id"),
    name: text(source, "name"),
    requests: whole(source, "requests"),
    errors: whole(source, "errors"),
    input: whole(source, "input"),
    output: whole(source, "output"),
    cache_read: whole(source, "cache_read"),
    cache_write: whole(source, "cache_write"),
    reasoning: whole(source, "reasoning"),
    tokens: whole(source, "tokens"),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    estimated: flag(source, "estimated"),
    unpriced_calls: whole(source, "unpriced_calls"),
    list_price_micro_usd: microOrNull(source, "list_price_micro_usd"),
  };
}

/** GET /api/usage/workspace as the gateway sends it. */
export function toWorkspaceUsage(value: unknown): WorkspaceUsage {
  const source = record(value, "workspace usage");
  return {
    range: usageRange(source.range),
    bucket: bucketUnit(source.bucket),
    time_zone: text(source, "time_zone"),
    group: usageGroup(source.group),
    spend_micro_usd: microOrNull(source, "spend_micro_usd"),
    estimated: flag(source, "estimated"),
    unpriced_calls: whole(source, "unpriced_calls"),
    list_price_micro_usd: microOrNull(source, "list_price_micro_usd"),
    buckets: list(source.buckets, "buckets").map(toUsageBucket),
    rows: list(source.rows, "rows").map(toUsageRow),
  };
}

/** The query of a usage read: the range as the route spells it. */
export function usageQuery(range: UsageRange, group?: UsageGroup): string {
  return `range=${encodeURIComponent(String(range))}${group === undefined ? "" : `&group=${encodeURIComponent(group)}`}`;
}

function taskPath(taskId: string) {
  return `/api/tasks/${encodeURIComponent(taskId)}`;
}

function sharePath(taskId: string) {
  return `${taskPath(taskId)}/share`;
}

function decisionPath(id: string, decision: "approve" | "deny") {
  return `/api/approvals/${encodeURIComponent(id)}/${decision}`;
}

function notificationPath(id: string) {
  return `/api/notifications/${encodeURIComponent(id)}`;
}

function chatPath(id: string) {
  return `/api/chats/${encodeURIComponent(id)}`;
}

function providerPath(id: string) {
  return `/api/providers/${encodeURIComponent(id)}`;
}

function agentPath(id: string) {
  return `/api/agents/${encodeURIComponent(id)}`;
}

function routePath(id: string) {
  return `/api/gateway/routes/${encodeURIComponent(id)}`;
}

function artifactPath(id: string) {
  return `/api/artifacts/${encodeURIComponent(id)}`;
}

export function knowledgePath(id: string) {
  return `/api/knowledge/folders/${encodeURIComponent(id)}`;
}

const sourceKinds: readonly SourceKind[] = ["markdown", "file", "url", "clip"];
const sourceProvenances: readonly SourceProvenance[] = ["curated", "web"];
const sourceStatuses: readonly SourceStatus[] = ["pending", "ready", "indexing", "failed"];

function oneOf<T extends string>(source: Json, key: string, values: readonly T[]): T {
  const value = source[key];
  if (!(values as readonly unknown[]).includes(value)) throw new Error(`The brain sent an unknown ${key}.`);
  return value as T;
}

function connectorRulesPath(connector: string) {
  return `/api/connectors/${encodeURIComponent(connector)}/rules`;
}

const rulePolicies: readonly RulePolicy[] = ["allow", "ask", "block"];

export function toConnectorRules(value: unknown): ConnectorRules {
  const body = record(value, "rules");
  return {
    read: oneOf(body, "read", rulePolicies),
    change: oneOf(body, "change", rulePolicies),
    delete: oneOf(body, "delete", ["ask"] as const),
  };
}

export function toKnowledgeFolder(value: unknown): KnowledgeFolder {
  const body = record(value, "folder");
  return {
    id: text(body, "id"),
    name: text(body, "name"),
    source_count: whole(body, "source_count"),
    updated_at: text(body, "updated_at"),
    can_edit: flag(body, "can_edit"),
  };
}

export function toKnowledgeSource(value: unknown): KnowledgeSource {
  const body = record(value, "source");
  const error = body.error;
  return {
    id: text(body, "id"),
    title: text(body, "title"),
    kind: oneOf(body, "kind", sourceKinds),
    source_ref: text(body, "source_ref"),
    provenance: oneOf(body, "provenance", sourceProvenances),
    status: oneOf(body, "status", sourceStatuses),
    revision: whole(body, "revision"),
    updated_at: text(body, "updated_at"),
    ...(typeof error === "string" && error !== "" ? { error } : {}),
  };
}

export function toKnowledgeHit(value: unknown): KnowledgeHit {
  const body = record(value, "hit");
  return { source_id: text(body, "source_id"), seq: whole(body, "seq"), body: text(body, "body") };
}

/** A 404 reads as the screen's sentence for a missing folder or source. Any other error stays as it is. */
export function gone(cause: unknown, sentence: string): never {
  if (cause instanceof BrainError && cause.status === 404) throw new BrainError(404, cause.error, sentence);
  throw cause;
}

/** Runs a shared input check, so a bad input is refused before any request. */
function check(problem: string | null) {
  if (problem) throw new Error(problem);
}

/** A member with no brain route yet: it refuses, so no sample data stands in. */
async function notAvailable(): Promise<never> {
  throw new BrainError(501, "not available");
}

/**
 * The web's client for the brain. Every call goes to the brain, and a failed
 * call rejects: nothing falls back to sample data. Members with no brain route
 * yet refuse with 501.
 */
export function createBrainApi(): ApiClient {
  // The brain has no route for these: the sign-in method this page used, and
  // whether the person dismissed the passkey offer in this browser.
  let signIn: CurrentUser["signIn"] = null;
  let memberId: string | undefined;
  const offer = passkeyOffer();

  /** GET /api/session. A 401 unauthorized is a sign-out; no network is status 0. */
  async function readSession(): Promise<CurrentUser> {
    let sent: unknown;
    try {
      sent = await send("/api/session");
    } catch (cause) {
      // fetch rejects with a TypeError when the brain cannot be reached.
      if (cause instanceof TypeError) throw new BrainError(0);
      throw cause;
    }
    const body = record(sent, "session");
    const id = text(body, "user_id");
    memberId = id;
    const method = body.sign_in_method;
    if (method === "passkey" || method === "password" || method === "link") signIn = method;
    else if (method == null && signIn == null) signIn = "password";
    const count = body.passkey_count;
    const avatar = body.avatar_url;
    return {
      memberId: id,
      // The session names no role; the live shell takes the role from the GET /api/members row.
      view: "admin",
      signIn,
      passwordSet: body.has_password === true,
      ...(typeof count === "number" && count >= 0 ? { passkeyCount: count } : {}),
      offerDismissed: offer.dismissed(id),
      avatarUrl: typeof avatar === "string" ? avatar : null,
    };
  }

  return {
    live: true,
    taskEventsStream: true,
    accountStream: true,
    chatStream: true,
    async listTasks() {
      return list(await call("/api/tasks"), "tasks").map(toTask);
    },
    async getTask(taskId) {
      return toTask(await call(taskPath(taskId)));
    },
    async nextPhase(taskId) {
      return toTask(await call(taskPath(taskId), { method: "POST", body: { kind: "advance" } }));
    },
    async failTask(taskId) {
      return toTask(await call(taskPath(taskId), { method: "POST", body: { kind: "fail" } }));
    },
    async fundTask(taskId, addMicroUsd) {
      return toTask(await call(taskPath(taskId), { method: "POST", body: { kind: "fund", add: addMicroUsd } }));
    },
    async endTask(taskId) {
      return toTask(await call(`${taskPath(taskId)}/end`, { method: "POST" }));
    },
    async resumeTask(taskId) {
      return toTask(await call(`${taskPath(taskId)}/resume`, { method: "POST" }));
    },
    async acceptFinding(taskId, seq) {
      await call(`${taskPath(taskId)}/findings/${seq}/accept`, { method: "POST" });
    },
    async createTask(goal, repo, auto) {
      if (auto) {
        const task = toTask(await call("/api/tasks", {
          method: "POST",
          body: {
            goal, auto_run: true, agent_id: auto.agentId, budget: auto.budgetMicroUsd,
            ...(auto.proposalId === undefined ? {} : { proposal_id: auto.proposalId }),
          },
          headers: { "Idempotency-Key": auto.idempotencyKey },
        }));
        return { id: task.id, status: task.phase, goal: task.title };
      }
      return toNewTask(await call("/api/tasks", { method: "POST", body: { goal, ...(repo ? { repo } : {}) } }));
    },
    async defaultAgentId() {
      return textOrNull(record(await call("/api/workspace"), "workspace"), "default_agent_id");
    },
    async workspaceName() {
      const name = text(record(await call("/api/workspace"), "workspace"), "name");
      if (name.trim() === "") throw new Error("The brain sent no name.");
      return name;
    },
    async workspace() {
      return toWorkspaceSettings(await call("/api/workspace"));
    },
    // The Workspace page saves through memberWrite, which also handles the password step-up.
    updateWorkspace: notAvailable,
    async setUsageLimit(kind, amountMicroUsd) {
      await call("/api/usage/limits", { method: "PUT", body: { kind, amount_micro_usd: amountMicroUsd } });
    },
    async auditEvents(after, filter) {
      return toAuditEventsPage(await call(auditPath(after, filter)));
    },
    async postTaskMessage(taskId, body) {
      return toEvent(await call(taskPath(taskId), { method: "POST", body: { kind: "chat", body } }));
    },
    async listNotifications(query) {
      const limit = query?.limit;
      const path = limit === undefined ? "/api/notifications" : `/api/notifications?limit=${limit}`;
      return list(await call(path), "notifications").map(toNotification);
    },
    async dismissNotification(id) {
      await call(notificationPath(id), { method: "DELETE" });
    },
    approvals: {
      async list() {
        return list(await call("/api/approvals"), "approvals").map(toApproval);
      },
      async approve(id, answer) {
        const init: WriteRequest = answer === undefined ? { method: "POST" } : { method: "POST", body: { answer } };
        return toApproval(await call(decisionPath(id, "approve"), init));
      },
      async deny(id, note) {
        const init: WriteRequest = note === undefined ? { method: "POST" } : { method: "POST", body: { note } };
        return toApproval(await call(decisionPath(id, "deny"), init));
      },
    },
    session: {
      get: readSession,
    },
    me: {
      current: readSession,
      // Called once POST /api/sign-in/password or a passkey sign-in succeeded: a new sign-in may be offered a passkey again.
      async signIn(method) {
        if (method !== "passkey" && method !== "password") throw new Error("Unknown sign-in.");
        signIn = method;
        const user = await readSession();
        offer.clear(user.memberId);
        return { ...user, offerDismissed: false };
      },
      async dismissPasskeyOffer() {
        if (memberId !== undefined) offer.dismiss(memberId);
      },
      viewAs: notAvailable,
      async uploadAvatar(file) {
        const form = new FormData();
        form.append("avatar", file, file.name);
        const body = record(await call("/api/me/avatar", { method: "PUT", body: form }), "avatar");
        return { avatar_url: text(body, "avatar_url") };
      },
      async removeAvatar() {
        await call("/api/me/avatar", { method: "DELETE" });
      },
    },
    passkeys: { list: notAvailable, add: notAvailable, rename: notAvailable, remove: notAvailable },
    password: { set: notAvailable, change: notAvailable, remove: notAvailable },
    members: {
      async list() {
        return list(await call("/api/members"), "members").map(toMember);
      },
      invite: notAvailable,
      setRole: notAvailable,
      remove: notAvailable,
    },
    tokens: { list: notAvailable, create: notAvailable, revoke: notAvailable },
    connectors: {
      list: notAvailable,
      put: notAvailable,
      remove: notAvailable,
      test: notAvailable,
      rules: {
        async get(connector) {
          return toConnectorRules(await call(connectorRulesPath(connector)));
        },
        async put(connector, rules) {
          // Only the rules given: an unsent rule stays as stored.
          const body = {
            ...(rules.read !== undefined ? { read: rules.read } : {}),
            ...(rules.change !== undefined ? { change: rules.change } : {}),
          };
          return toConnectorRules(await call(connectorRulesPath(connector), { method: "PUT", body }));
        },
      },
    },
    shares: {
      async teams() {
        return list(await call("/api/teams"), "teams").map(toTeam);
      },
      async get(taskId) {
        return toTaskShare(await call(sharePath(taskId)));
      },
      async put(taskId, update) {
        return toTaskShare(await call(sharePath(taskId), { method: "PUT", body: shareBody(update) }));
      },
    },
    providers: {
      async list() {
        return list(await call("/api/providers"), "providers").map(toProvider);
      },
      async add(input) {
        return toProvider(await call("/api/providers", { method: "POST", body: providerAddBody(input) }));
      },
      async openRouterStart() {
        const started = record(await call("/api/providers/openrouter/start", { method: "POST" }), "OpenRouter sign-in");
        return { auth_url: text(started, "auth_url"), state: text(started, "state") };
      },
      async openRouterFinish(input) {
        return toProvider(await call("/api/providers/openrouter/finish", { method: "POST", body: input }));
      },
      async update(id, input) {
        return toProvider(await call(providerPath(id), { method: "PUT", body: providerChangeBody(input) }));
      },
      async remove(id) {
        await call(providerPath(id), { method: "DELETE" });
      },
      async test(config) {
        return toTestResult(await call("/api/providers/test", { method: "POST", body: providerTestBody(config) }));
      },
      async vendors() {
        return list(await call("/api/providers/vendors"), "vendors").map(toVendor);
      },
      async catalog(vendor) {
        const path = `/api/providers/catalog?vendor=${encodeURIComponent(vendor)}`;
        return list(await call(path), "catalog").map(toCatalogModel);
      },
      async models(id) {
        return list(await call(`${providerPath(id)}/models`), "models").map(toSeenModel);
      },
      async pricing(id, model) {
        return toModelPricing(await call(`${providerPath(id)}/pricing?model=${encodeURIComponent(model)}`));
      },
      async uses(id) {
        return toProviderUses(await call(`${providerPath(id)}/uses`));
      },
      async setPrice(id, model, rates) {
        const body = priceOverrideBody(model, rates);
        return toModelPricing(await call(`${providerPath(id)}/overrides`, { method: "PUT", body }));
      },
      async clearPrice(id, model) {
        return toModelPricing(await call(`${providerPath(id)}/overrides`, { method: "DELETE", body: { model } }));
      },
      async setPricingMap(id, pricing_provider, models) {
        await call(`${providerPath(id)}/pricing-map`, { method: "PUT", body: { ...(pricing_provider === undefined ? {} : { pricing_provider }), models } });
      },
    },
    embedding: {
      async get() {
        return toEmbeddingSetting(await call("/api/settings/embedding"));
      },
      async estimate(input) {
        return toEmbeddingEstimate(await call("/api/settings/embedding/estimate", { method: "POST", body: input }));
      },
      async update(input) {
        await call("/api/settings/embedding", { method: "PUT", body: input });
      },
    },
    agents: {
      async list() {
        return list(await call("/api/agents"), "agents").map(toAgent);
      },
      async create(input: AgentInput) {
        return toAgent(await call("/api/agents", { method: "POST", body: { ...input } }));
      },
      async update(id: string, input: AgentChange) {
        return toAgent(await call(agentPath(id), { method: "PATCH", body: { ...input } }));
      },
      async remove(id: string) {
        await call(agentPath(id), { method: "DELETE" });
      },
    },
    knowledge: {
      folders: {
        async list() {
          return list(await call("/api/knowledge/folders"), "folders").map(toKnowledgeFolder);
        },
        async create(name) {
          check(folderNameProblem(name));
          const body = record(await call("/api/knowledge/folders", { method: "POST", body: { name: name.trim() } }), "folder");
          return { id: text(body, "id") };
        },
        async rename(id, name) {
          check(folderNameProblem(name));
          await call(knowledgePath(id), { method: "PATCH", body: { name: name.trim() } }).catch((cause) => gone(cause, FOLDER_GONE));
        },
        async remove(id) {
          await call(knowledgePath(id), { method: "DELETE" }).catch((cause) => gone(cause, FOLDER_GONE));
        },
      },
      sources: {
        async list(folderId) {
          const body = await call(`${knowledgePath(folderId)}/sources`).catch((cause) => gone(cause, FOLDER_GONE));
          return list(body, "sources").map(toKnowledgeSource);
        },
        async addMarkdown(folderId, input) {
          check(markdownProblem(input));
          const body = { title: input.title.trim(), body: input.body };
          await call(`${knowledgePath(folderId)}/sources`, { method: "POST", body }).catch((cause) => gone(cause, FOLDER_GONE));
        },
        async addUrl(folderId, input) {
          check(urlProblem(input.url));
          const body = { url: input.url.trim(), title: input.title ?? "" };
          await call(`${knowledgePath(folderId)}/sources/url`, { method: "POST", body }).catch((cause) => gone(cause, FOLDER_GONE));
        },
        async addFile(folderId, input) {
          check(fileProblem(input.file));
          const form = new FormData();
          form.append("file", input.file, input.file.name);
          form.append("title", input.title ?? "");
          await call(`${knowledgePath(folderId)}/sources/file`, { method: "POST", body: form }).catch((cause) => gone(cause, FOLDER_GONE));
        },
        async addClip(folderId, input) {
          const sent = { url: input.url, title: input.title, markdown: input.markdown };
          const answer = await call(`${knowledgePath(folderId)}/sources/clip`, { method: "POST", body: sent }).catch((cause) =>
            gone(cause, FOLDER_GONE),
          );
          const body = record(answer, "clip");
          return { id: text(body, "id"), revision: whole(body, "revision"), chunks: whole(body, "chunks"), skipped: flag(body, "skipped") };
        },
        async reingest(folderId, sourceId) {
          const path = `${knowledgePath(folderId)}/sources/${encodeURIComponent(sourceId)}/reingest`;
          await call(path, { method: "POST" }).catch((cause) => gone(cause, SOURCE_GONE));
        },
        async remove(folderId, sourceId) {
          const path = `${knowledgePath(folderId)}/sources/${encodeURIComponent(sourceId)}`;
          await call(path, { method: "DELETE" }).catch((cause) => gone(cause, SOURCE_GONE));
        },
      },
      async search(folderId, query) {
        const path = `${knowledgePath(folderId)}/search?q=${encodeURIComponent(query)}`;
        const body = await call(path).catch((cause) => gone(cause, FOLDER_GONE));
        return list(body, "hits").map(toKnowledgeHit);
      },
    },
    gateway: {
      async routes() {
        return list(await call("/api/gateway/routes"), "routes").map(toGatewayRoute);
      },
      async createRoute(input) {
        return toGatewayRoute(await call("/api/gateway/routes", { method: "POST", body: input }));
      },
      async updateRoute(id, input) {
        const body = { name: input.name, hops: input.hops };
        return toGatewayRoute(await call(routePath(id), { method: "PATCH", body }));
      },
      async shareRoute(id, share) {
        return toGatewayRoute(await call(`${routePath(id)}/share`, { method: "PUT", body: share }));
      },
      async removeRoute(id) {
        await call(routePath(id), { method: "DELETE" });
      },
    },
    models: {
      async roles() {
        const sent = record(await call("/api/models/roles"), "roles");
        return list(sent.roles, "roles").map(toModelRole);
      },
      async setChatDefault(choice: ChatDefaultChoice) {
        await call("/api/chat/default", { method: "PUT", body: { ...choice } });
      },
      async clearChatDefault() {
        await call("/api/chat/default", { method: "DELETE" });
      },
    },
    chats: {
      // The brain only stores the line; its reply arrives on the chat stream.
      repliesLater: false,
      async list(query) {
        const path = query?.trim() ? `/api/chats?q=${encodeURIComponent(query.trim())}` : "/api/chats";
        return list(await call(path), "chats").map(toChatSummary);
      },
      async create() {
        return toChatSummary(await call("/api/chats", { method: "POST" }));
      },
      async get(id) {
        return toChat(await call(chatPath(id)));
      },
      async send(id, body, picks = {}) {
        if (picks.files && picks.files.length > 0) {
          const form = new FormData();
          form.set("body", body);
          if (picks.route) form.set("route", picks.route);
          if (picks.agent_id) form.set("agent_id", picks.agent_id);
          if (picks.pin) {
            form.set("pin_account_id", picks.pin.account_id);
            form.set("pin_model", picks.pin.model);
          }
          for (const file of picks.files) {
            form.append("files", file, file.name);
          }
          await call(chatPath(id), { method: "POST", body: form });
          return;
        }
        const { files: _files, ...jsonPicks } = picks;
        await call(chatPath(id), { method: "POST", body: { body, ...jsonPicks } });
      },
      async retry(id, lineId, picks) {
        await call(`${chatPath(id)}/lines/${encodeURIComponent(lineId)}/retry`, { method: "POST", body: { ...picks } });
      },
      async stop(id) {
        await call(`${chatPath(id)}/stop`, { method: "POST" });
      },
      async approveHold(id, holdId, allowForChat) {
        await call(
          `${chatPath(id)}/holds/${encodeURIComponent(holdId)}/approve`,
          allowForChat ? { method: "POST", body: { allow_for_chat: true } } : { method: "POST" },
        );
      },
      async denyHold(id, holdId) {
        await call(`${chatPath(id)}/holds/${encodeURIComponent(holdId)}/deny`, { method: "POST" });
      },
      async listAllowances(id) {
        return list(await call(`${chatPath(id)}/allowances`), "allowances").map((value) => {
          const source = record(value, "allowance");
          return { tool: text(source, "tool"), created_at: text(source, "created_at") };
        });
      },
      async revokeAllowance(id, tool) {
        await call(`${chatPath(id)}/allowances/${encodeURIComponent(tool)}`, { method: "DELETE" });
      },
      async branch(id, upToLineId, opts) {
        const { files: _files, ...jsonPicks } = opts?.picks ?? {};
        return toChatSummary(await call(`${chatPath(id)}/branch`, {
          method: "POST",
          body: { up_to_line_id: upToLineId, retry: opts?.retry === true, ...jsonPicks },
        }));
      },
      async getShare(id) {
        return toTaskShare(await call(`${chatPath(id)}/share`));
      },
      async putShare(id, update) {
        return toTaskShare(await call(`${chatPath(id)}/share`, { method: "PUT", body: shareBody(update) }));
      },
      async rename(id, title) {
        return toChatSummary(await call(chatPath(id), { method: "PATCH", body: { title } }));
      },
      async remove(id) {
        await call(chatPath(id), { method: "DELETE" });
      },
    },
    async usage(range) {
      return toUsage(await call(`/api/usage?${usageQuery(range)}`));
    },
    async usageLimits() {
      return toUsageLimits(await call("/api/usage/limits"));
    },
    async workspaceUsage(range, group) {
      return toWorkspaceUsage(await call(`/api/usage/workspace?${usageQuery(range, group)}`));
    },
    artifacts: {
      async list(taskId) {
        return list(await call(`${taskPath(taskId)}/artifacts`), "artifacts").map(toArtifactRecord);
      },
      async text(id) {
        return callText(`${artifactPath(id)}/text`);
      },
      async diff(id) {
        return toArtifactDiff(await call(`${artifactPath(id)}/diff`));
      },
      downloadUrl(id) {
        return `${artifactPath(id)}/download`;
      },
    },
  };
}
