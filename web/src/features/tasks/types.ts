export const phases = ["Preparing", "Planning", "Working", "Verifying"] as const;

export type Phase = (typeof phases)[number];

export const taskStatuses = ["Working", "Needs approval", "Done", "Failed"] as const;

export type TaskStatus = (typeof taskStatuses)[number];

export interface Subtask {
  id: string;
  title: string;
  status: TaskStatus;
  children?: Subtask[];
}

export interface TaskArtifact {
  id: string;
  name: string;
  kind: "markdown" | "csv";
  size: string;
  time: string;
  content: string;
}

export interface TaskToolCall {
  id: string;
  name: string;
  status: "pending" | "running" | "success" | "error";
  args?: unknown;
  result?: unknown;
  error?: string;
  duration?: string;
}

export interface TaskEvent {
  id: string;
  time: string;
  phase: Phase;
  message: string;
  type?: string;
  /** A chat line the parent task sent, not the person. */
  fromParent?: boolean;
  detail?: string[];
  tools?: TaskToolCall[];
}

/** The event type of a message a person posted to the task. */
export const messageEventType = "message";

/** The event type of the text an agent turn saved. */
export const turnEventType = "turn";

/** The created task descriptor returned by the web client. */
export interface NewTask {
  id: string;
  status: Phase;
  goal: string;
}

export interface TaskRunHistory {
  run: number;
  status: TaskStatus;
}

export const prepareStepNames = ["clone", "toolchain", "probe"] as const;

export type PrepareStepName = (typeof prepareStepNames)[number];

export const prepareStepStates = ["pending", "running", "done", "failed"] as const;

export type PrepareStepState = (typeof prepareStepStates)[number];

/** One step of getting the sandbox ready. The backend owns the state, the page renders it. */
export interface PrepareStep {
  name: PrepareStepName;
  state: PrepareStepState;
  /** What the step reported, such as why it failed. Null when it reported nothing. */
  message: string | null;
  /** RFC 3339 timestamps. Null until the step has started or finished. */
  started_at: string | null;
  finished_at: string | null;
}

export const runtimeTiers = ["container", "gvisor", "kata"] as const;

export type RuntimeTier = (typeof runtimeTiers)[number];

export interface RuntimeLimits {
  /** Whole CPUs the sandbox may use. */
  cpu: number;
  memory_mb: number;
  timeout_s: number;
}

/** The settings the task's sandbox runs with. Null where the task has none. */
export interface Runtime {
  tier: RuntimeTier;
  repo: string | null;
  toolchain: string | null;
  limits: RuntimeLimits | null;
}

/** GET /api/tasks/{id} carries this block for a task whose sandbox is being prepared or was. */
export interface Preparing {
  steps: PrepareStep[];
  runtime: Runtime;
}

export const checkKinds = ["exists", "command", "citation", "rule"] as const;

export type CheckKind = (typeof checkKinds)[number];

export const checkVerdicts = ["pass", "fail", "unknown"] as const;

export type CheckVerdict = (typeof checkVerdicts)[number];

export const findingStates = ["open", "fixed", "accepted", "dismissed"] as const;

export type FindingState = (typeof findingStates)[number];

/** One criterion of a plan unit. target is absent when it has none. */
export interface PlanCriterion {
  criterion: number;
  text: string;
  kind: CheckKind;
  target?: string;
}

export interface PlanUnit {
  unit: number;
  title: string;
  criteria: PlanCriterion[];
}

export interface TaskPlan {
  units: PlanUnit[];
}

/** The newest check of one criterion. stale: it judged another plan or result than the current one. */
export interface TaskCheck {
  unit: number;
  criterion: number;
  kind: CheckKind;
  verdict: CheckVerdict;
  excerpt: string;
  same_model: boolean;
  stale: boolean;
}

/** One review finding, filed on the plan of plan_digest. */
export interface TaskFinding {
  seq: number;
  unit: number;
  criterion: number;
  title: string;
  detail: string;
  evidence: string;
  blocking: boolean;
  state: FindingState;
  plan_digest: string;
}

export interface Task {
  id: string;
  title: string;
  status: TaskStatus;
  phase: Phase;
  result: string;
  detail: string;
  subtasks?: Subtask[];
  cost?: string;
  tokens?: number;
  spendLimit?: string;
  /** Spent and budget in whole micro-USD, so the budget percent is computed, not asserted. */
  spentMicroUsd?: number;
  budgetMicroUsd?: number;
  pausePercent?: number;
  runNumber?: number;
  model?: string;
  engine?: string;
  startedAt?: string;
  deliveryChannel?: string;
  deliveryWhen?: string;
  sources?: string[];
  runHistory?: TaskRunHistory[];
  artifacts?: TaskArtifact[];
  events?: TaskEvent[];
  preparing?: Preparing;
  runner_owned?: boolean;
  agent_id?: string | null;
  run_state?: "queued" | "admitted" | "ended" | "awaiting" | null;
  pause_reason?: "budget" | "limit" | "ended" | null;
  can_control?: boolean;
  can_edit?: boolean;
  /** Why the task waits for its owner, sent to every viewer; null when nothing waits. */
  waiting_reason?: string | null;
  /** The plan, its digest, the newest checks and the findings, as GET /api/tasks/{id} sends them. */
  plan?: TaskPlan | null;
  plan_digest?: string;
  checks?: TaskCheck[];
  findings?: TaskFinding[];
}

export const pendingResult = "The final result shows up here when the task is done.";

/** Shown for a Failed task, which never wrote a result. */
export const failedResult = "This task failed before it wrote a result. The Activity tab shows what happened.";

/** Shown for a finished task that recorded no result. */
export const noResult = "This task finished without a written result.";

export type TaskFilter = "All" | TaskStatus;

export function isTaskFilter(value: string): value is TaskFilter {
  return (
    value === "All" ||
    value === "Working" ||
    value === "Needs approval" ||
    value === "Done" ||
    value === "Failed"
  );
}
