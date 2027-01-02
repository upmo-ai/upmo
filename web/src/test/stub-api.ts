// Test fixture: an in-memory ApiClient with sample data. Production code never imports it.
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
  CurrentUser,
  Member,
  Passkey,
  ShareGrant,
  ShareUpdate,
  SignInMethod,
  TaskShare,
  TaskVisibility,
  Team,
  ViewRole,
} from "../features/identity/types";
import { createArtifactsStub } from "./artifacts-stub";
import { createKnowledgeStub } from "../features/knowledge/stub";
import { createChatsStub } from "./chat-stub";
import { pickableAgents } from "../features/chat/picks";
import { stubLimits, usageFor, workspaceUsageFor } from "./usage-stub";
import { formatMicroUsd } from "../features/usage/format";
import { sampleRoutes } from "./models-sample";
import type { ChatDefaultChoice, GatewayRoute, ModelRole, RouteHop, RouteHopInput } from "../features/models/types";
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
import { messageEventType, phases, type NewTask, type Phase, type Task, type TaskEvent } from "../features/tasks/types";
import {
  BrainError,
  passkeyOffer,
  type AgentProfile,
  type ApiClient,
  type AuditEvent,
  type ConnectorGrant,
  type ConnectorRules,
  type EmbeddingSetting,
  type MicroRates,
  type ModelPricing,
  type PriceOverride,
  type PriceRate,
  type PriceSource,
  type ProviderAccount,
  type ProviderVendor,
  type ProviderVisibility,
  type RulePolicy,
  type UsageLimits,
  type WorkspaceSettings,
} from "../app/api";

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

export interface StubOptions {
  /** How long the stub takes to write an assistant reply, in milliseconds. */
  replyDelayMs?: number;
  knowledgeIngestMs?: number;
  /** How long a readable source stays indexing. Unset: it is ready at once. */
  knowledgeIndexMs?: number;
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
    knowledge: createKnowledgeStub({ ingestMs: options.knowledgeIngestMs, indexMs: options.knowledgeIndexMs }),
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
          // A rule that is not sent stays as stored; neither, or an unknown one, is refused.
          const { read, change } = input;
          const valid = (rule: RulePolicy | undefined) => rule === undefined || rulePolicies.includes(rule);
          if ((read === undefined && change === undefined) || !valid(read) || !valid(change)) {
            throw new BrainError(400, "bad_request", "Choose allow, ask or block.");
          }
          if (read !== undefined) connectorReadRules.set(connector, read);
          if (change !== undefined) grant.changes = change;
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
