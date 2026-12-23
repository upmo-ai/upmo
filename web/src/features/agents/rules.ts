import { BrainError, type AgentInput, type AgentProfile, type PlanApproval, type ProviderAccount } from "../../app/api";
import { StepUpCanceled, StepUpRefused } from "../../app/passkeys";

export const nameMax = 60;
export const descriptionMax = 300;
export const overlayMax = 4000;
/** The most items the brain takes in each agent list. */
export const arrayMax = 64;

const routeName = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const listKeys = ["tool_classes", "connector_ids", "knowledge_folder_ids"] as const;
const plainKeys = [
  "name",
  "description",
  "prompt_overlay",
  "route",
  "model_provider",
  "model_id",
  "enabled",
  "visibility",
  "team_ids",
] as const;

/** What the form holds for an agent: the input with every field set, and the check criteria as typed JSON. */
export type AgentDraft = Omit<AgentInput, "plan_approval" | (typeof listKeys)[number] | "check_criteria"> & {
  plan_approval: PlanApproval;
  tool_classes: string[];
  connector_ids: string[];
  knowledge_folder_ids: string[];
  check_criteria: string;
};

export type ShareAsk = "private" | "team" | "everyone";

export function emptyDraft(): AgentDraft {
  return {
    name: "",
    description: "",
    prompt_overlay: "",
    route: "",
    model_provider: "",
    model_id: "",
    enabled: true,
    visibility: "private",
    team_ids: [],
    plan_approval: "risky",
    tool_classes: [],
    connector_ids: [],
    knowledge_folder_ids: [],
    check_criteria: "[]",
  };
}

export function draftOf(agent: AgentProfile): AgentDraft {
  return {
    name: agent.name,
    description: agent.description,
    prompt_overlay: agent.prompt_overlay,
    route: agent.route,
    model_provider: agent.model_provider,
    model_id: agent.model_id,
    enabled: agent.enabled,
    visibility: agent.visibility,
    team_ids: [...agent.team_ids],
    plan_approval: agent.plan_approval ?? "risky",
    tool_classes: [...(agent.tool_classes ?? [])],
    connector_ids: [...(agent.connector_ids ?? [])],
    knowledge_folder_ids: [...(agent.knowledge_folder_ids ?? [])],
    check_criteria: JSON.stringify(agent.check_criteria ?? [], null, 2),
  };
}

export function shareChoiceChanged(agent: AgentProfile, scope: ShareAsk, teams: readonly string[]): boolean {
  if (scope !== agent.visibility) return true;
  if (scope !== "team") return false;
  if (teams.length !== agent.team_ids.length) return true;
  const have = new Set(agent.team_ids);
  return teams.some((id) => !have.has(id));
}

/** PATCH body for saving an existing agent, including sharing when offered. */
export function savePatch(
  agent: AgentProfile,
  draft: AgentDraft,
  shareScope: ShareAsk,
  shareTeams: readonly string[],
  offerSharing: boolean,
): Partial<AgentInput> {
  const patch = changesOf(agent, { ...draft, visibility: shareScope, team_ids: [...shareTeams] });
  if (offerSharing && shareChoiceChanged(agent, shareScope, shareTeams)) {
    patch.visibility = shareScope;
    if (shareScope === "team") patch.team_ids = [...shareTeams];
  }
  return patch;
}

/** The first thing wrong with a name, as a sentence, or null. The brain checks the same limits. */
export function nameProblem(name: string): string | null {
  const trimmed = name.trim();
  if (trimmed === "") return "Give the agent a name.";
  if ([...trimmed].length > nameMax) return `The name must be 1 to ${nameMax} characters.`;
  return null;
}

export function descriptionProblem(description: string): string | null {
  return [...description.trim()].length > descriptionMax
    ? `The description must be at most ${descriptionMax} characters.`
    : null;
}

export function overlayProblem(overlay: string): string | null {
  return [...overlay.trim()].length > overlayMax ? `The instructions must be at most ${overlayMax} characters.` : null;
}

export function routeProblem(route: string): string | null {
  const trimmed = route.trim();
  return trimmed === "" || routeName.test(trimmed) ? null : "The route is not a valid route name.";
}

export function checkCriteriaProblem(text: string): string | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return "The check criteria are not valid JSON.";
  }
  if (!Array.isArray(parsed)) return "The check criteria must be a JSON array.";
  return parsed.length > arrayMax ? `The check criteria can have at most ${arrayMax} items.` : null;
}

export function listProblem(ids: readonly string[], what: string): string | null {
  return ids.length > arrayMax ? `Pick at most ${arrayMax} ${what}.` : null;
}

/** The brain takes only folder UUIDs; the sample folders have plain names, so the check is for the brain only. */
export function foldersProblem(ids: readonly string[], requireUuid: boolean): string | null {
  return (
    listProblem(ids, "knowledge folders") ??
    (requireUuid && ids.some((id) => !uuid.test(id)) ? "A knowledge folder is not a valid folder id." : null)
  );
}

/** The first problem with a draft, or null when it can be saved. */
export function draftProblem(draft: AgentDraft, requireUuid = false): string | null {
  return (
    nameProblem(draft.name) ??
    descriptionProblem(draft.description) ??
    overlayProblem(draft.prompt_overlay) ??
    routeProblem(draft.route) ??
    listProblem(draft.tool_classes, "tool classes") ??
    listProblem(draft.connector_ids, "connectors") ??
    foldersProblem(draft.knowledge_folder_ids, requireUuid) ??
    checkCriteriaProblem(draft.check_criteria)
  );
}

/** The draft as the brain takes it: every text trimmed, the check criteria parsed, and defaults left for the brain. */
export function trimmedDraft(draft: AgentDraft): AgentInput {
  const { check_criteria, ...rest } = draft;
  const out: AgentInput = {
    ...rest,
    name: draft.name.trim(),
    description: draft.description.trim(),
    prompt_overlay: draft.prompt_overlay.trim(),
    route: draft.route.trim(),
  };
  if (out.plan_approval === "risky") delete out.plan_approval;
  for (const key of listKeys) if (out[key]?.length === 0) delete out[key];
  const criteria = JSON.parse(check_criteria) as unknown[];
  if (criteria.length > 0) out.check_criteria = criteria;
  if (out.visibility === "private") {
    delete out.visibility;
    delete out.team_ids;
  } else if (out.visibility === "everyone") {
    delete out.team_ids;
  }
  return out;
}

/** The fields of a draft that differ from the agent it was made from. */
export function changesOf(agent: AgentProfile, draft: AgentDraft): Partial<AgentInput> {
  const next = trimmedDraft(draft);
  const before = draftOf(agent);
  const out: Partial<AgentInput> = {};
  for (const key of plainKeys) {
    const a = before[key];
    const b = next[key];
    if (key === "team_ids" && Array.isArray(a) && Array.isArray(b)) {
      if (a.length !== b.length || a.some((id, i) => id !== b[i])) out.team_ids = b;
      continue;
    }
    if (a !== b) Object.assign(out, { [key]: b });
  }
  // Compared in full, not as trimmedDraft sends them: going back to a default is a change.
  if (draft.plan_approval !== before.plan_approval) out.plan_approval = draft.plan_approval;
  for (const key of listKeys) {
    if ([...draft[key]].sort().join("\n") !== [...before[key]].sort().join("\n")) out[key] = [...draft[key]];
  }
  const criteria = JSON.parse(draft.check_criteria) as unknown[];
  if (criteriaKey(criteria) !== criteriaKey(agent.check_criteria ?? [])) out.check_criteria = criteria;
  return out;
}

/** The check criteria as one string that ignores the order of the items and of the keys in each object. */
function criteriaKey(criteria: readonly unknown[]): string {
  const sortedKeys = (_key: string, value: unknown) =>
    value && typeof value === "object" && !Array.isArray(value)
      ? Object.fromEntries(Object.entries(value).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)))
      : value;
  // JSON escapes every newline, so joining on one cannot merge two items.
  return criteria
    .map((item) => JSON.stringify(item, sortedKeys))
    .sort()
    .join("\n");
}

/** One model a person can give an agent: a provider name and a model id. */
export type ModelChoice = { provider: string; model: string };

/** The usable models of accounts the person may use, each provider and model once, in the order the accounts come. */
export function modelChoices(accounts: readonly ProviderAccount[]): ModelChoice[] {
  const seen = new Set<string>();
  const out: ModelChoice[] = [];
  for (const account of accounts) {
    if (!account.can_use) continue;
    for (const model of account.usable_models) {
      const key = choiceValue({ provider: account.provider, model });
      if (seen.has(key)) continue;
      seen.add(key);
      out.push({ provider: account.provider, model });
    }
  }
  return out;
}

/** The value a picker holds for a choice. A JSON pair cannot be taken for another, whatever a model id holds. */
export function choiceValue(choice: ModelChoice): string {
  return JSON.stringify([choice.provider, choice.model]);
}

export function choiceOf(value: string): ModelChoice | null {
  try {
    const parsed: unknown = JSON.parse(value);
    if (Array.isArray(parsed) && parsed.length === 2 && typeof parsed[0] === "string" && typeof parsed[1] === "string") {
      return { provider: parsed[0], model: parsed[1] };
    }
  } catch {
    // A value the picker did not make is no choice.
  }
  return null;
}

const unknownSentence = "Something went wrong. Try again.";

// The refusals whose sentence the brain writes for the person and never fills
// with what they typed: not found, workspace agent, duplicate, invalid.
const plainStatuses: ReadonlySet<number> = new Set([403, 404, 409, 422]);

/**
 * The sentence to show for a failed agent request. Only a sentence the brain
 * wrote is passed on; anything else reads as one fixed sentence.
 */
export function agentProblem(error: unknown): string {
  if (error instanceof StepUpCanceled) return error.message;
  if (error instanceof StepUpRefused) return error.message;
  if (error instanceof BrainError && plainStatuses.has(error.status) && error.error) return error.error;
  return unknownSentence;
}
