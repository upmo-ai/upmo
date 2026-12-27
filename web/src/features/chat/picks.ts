import type { AgentProfile, ChatPicks, ProviderAccount } from "../../app/api";
import type { GatewayRoute } from "../models/types";

// The value of the Auto choice on every axis: nothing is sent for it.
export const AUTO = "auto";

// A target naming a route reads "route:<route name>"; any other target is Auto or a model choice value.
export const ROUTE_PREFIX = "route:";

/** What the composer has picked: Auto or an agent id, and Auto, a model choice value or a route target. */
export type Picks = { agent: string; target: string };

export const autoPicks: Picks = { agent: AUTO, target: AUTO };

/** One model a person can pin: an account they may use and a model id on it. */
export type ModelChoice = {
  value: string;
  account_id: string;
  model: string;
  provider: string;
  account: string;
  visibility: ProviderAccount["visibility"];
  team_names: string[];
  inputs: string[];
  reasoning: boolean;
};

export function modelDescription(item: ModelChoice): string {
  if (item.visibility === "team") {
    return `${item.account} (${item.team_names.length > 0 ? item.team_names.join(", ") : "team"})`;
  }
  if (item.visibility === "everyone") return `${item.account} (workspace)`;
  return item.account;
}

/** Every usable model of every account the person may use, in the order the brain lists the accounts. */
export function modelChoices(accounts: readonly ProviderAccount[]): ModelChoice[] {
  return accounts.flatMap((account) => {
    if (!account.can_use) return [];
    return account.usable_models.flatMap((model) => {
      const details = account.enabled_models?.find((item) => item.id === model);
      if (details?.kind !== undefined && details.kind !== "chat") return [];
      return [{
      value: `${account.id}/${model}`,
      account_id: account.id,
      model,
      provider: account.provider,
      account: account.name,
      visibility: account.visibility,
      team_names: account.team_names,
      inputs: details?.inputs ?? ["text"],
      reasoning: details?.reasoning === true,
    }];
    });
  });
}

/**
 * The routes a reply can be written on: an embed or decide route cannot, and
 * one with no usable hop reads as inactive and is not offered.
 */
export function chatRoutes(routes: readonly GatewayRoute[]): GatewayRoute[] {
  return routes.filter(
    (item) => (item.capability === "chat" || item.capability === "stream") && item.usable,
  );
}

/** The agents a person can pick: the enabled ones whose model or route works. */
export function pickableAgents(agents: readonly AgentProfile[]): AgentProfile[] {
  return agents.filter((item) => item.enabled && item.usable && item.can_use);
}

/** A pick that names something no longer there is Auto again. */
export function validPicks(
  picks: Picks,
  agents: readonly AgentProfile[],
  routes: readonly GatewayRoute[],
  models: readonly ModelChoice[],
): Picks {
  const target = picks.target;
  const known = target.startsWith(ROUTE_PREFIX)
    ? routes.some((item) => ROUTE_PREFIX + item.name === target)
    : models.some((item) => item.value === target);
  return {
    agent: agents.some((item) => item.id === picks.agent && item.can_use) ? picks.agent : AUTO,
    target: known ? target : AUTO,
  };
}

/** The picks as the chat API takes them: Auto leaves its field out, and a target sends a route or a pin, never both. */
export function chatPicks(picks: Picks, models: readonly ModelChoice[]): ChatPicks {
  const out: ChatPicks = {};
  if (picks.agent !== AUTO) out.agent_id = picks.agent;
  if (picks.target.startsWith(ROUTE_PREFIX)) {
    out.route = picks.target.slice(ROUTE_PREFIX.length);
    return out;
  }
  const model = models.find((item) => item.value === picks.target);
  if (model) out.pin = { account_id: model.account_id, model: model.model };
  return out;
}

/** "provider/model", how a model reads in the composer. */
export function modelLabel(provider: string, model: string): string {
  return `${provider}/${model}`;
}

const STORAGE_KEY = "upmo.chat.picks";

/** The picks this browser remembered, Auto where there are none or storage fails. */
export function loadPicks(): Picks {
  try {
    const raw: unknown = JSON.parse(localStorage.getItem(STORAGE_KEY) ?? "null");
    if (typeof raw !== "object" || raw === null) return autoPicks;
    const field = (name: keyof Picks) => {
      const value = (raw as Record<string, unknown>)[name];
      return typeof value === "string" && value !== "" ? value : AUTO;
    };
    return { agent: field("agent"), target: field("target") };
  } catch {
    return autoPicks;
  }
}

export function savePicks(picks: Picks): void {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(picks));
  } catch {
    // Storage is a convenience; the page works without it.
  }
}
