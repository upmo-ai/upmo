import type { ProviderAccount } from "../../app/api";
import type { GatewayRoute, ModelRole } from "./types";

/** One model of an account on the Models page. reason is empty while it is usable. */
export interface ModelRow {
  key: string;
  account_id: string;
  model: string;
  account: string;
  provider: string;
  usable: boolean;
  reason: string;
  kind: string;
  inputs: string[];
  reasoning: boolean;
}

/** Why a model of an account cannot carry a chat now, in words, or "" when it can. */
export function unavailableReason(account: ProviderAccount, model: string): string {
  if (account.status === "Turned off by your workspace") return account.status;
  if (!account.can_use) return "You cannot use this account";
  if (account.enabled === false) return "Account is turned off";
  if (account.status !== "Connected") return account.status;
  if (account.enabled_models?.some((entry) => entry.id === model && entry.retired)) return "Retired by the provider";
  if (!account.usable_models.includes(model)) return "Not a chat model";
  if (account.enabled_models?.some((entry) => entry.id === model && entry.kind !== undefined && entry.kind !== "chat")) return "Not a chat model";
  return "";
}

/**
 * Every model of every account the person can see, the usable ones first,
 * each group in the order the brain lists the accounts and their models.
 */
export function modelRows(accounts: readonly ProviderAccount[]): ModelRow[] {
  const rows = accounts.flatMap((account) =>
    account.models.map((model): ModelRow => {
      const reason = unavailableReason(account, model);
      const details = account.enabled_models?.find((entry) => entry.id === model);
      return {
        key: `${account.id}/${model}`,
        account_id: account.id,
        model,
        account: account.name,
        provider: account.provider,
        usable: reason === "",
        reason,
        kind: details?.kind ?? "chat",
        inputs: details?.inputs ?? ["text"],
        reasoning: details?.reasoning === true,
      };
    }),
  );
  return [...rows.filter((row) => row.usable), ...rows.filter((row) => !row.usable)];
}

/** The routes the chat default picker offers: chat routes the person may use now. */
export function defaultRoutes(routes: readonly GatewayRoute[]): GatewayRoute[] {
  return routes.filter((route) => route.capability === "chat" && route.can_use === true && route.usable && route.id);
}

/** The picker value of the automatic chat default. */
export const AUTOMATIC = "automatic";

export function routeValue(id: string): string {
  return `route:${id}`;
}

export function modelValue(accountId: string, model: string): string {
  return `model:${accountId}/${model}`;
}

/** The picker value of the chat role: the saved choice, automatic, or null for a stale one. */
export function chatValue(role: ModelRole | undefined): string | null {
  if (!role || role.source !== "saved") return AUTOMATIC;
  if (role.state !== "ready") return null;
  if (role.route?.id) return routeValue(role.route.id);
  if (role.model) return modelValue(role.model.account_id, role.model.model_id);
  return null;
}

const roleLabels: Record<ModelRole["role"], string> = {
  chat: "Chat",
  summarize: "Summarize",
  memory_extract: "Memory extract",
  memory_embed: "Memory embed",
};

/**
 * One line of the roles strip. accountName names an account by id; an id it
 * does not know is shown as sent.
 */
export function roleLine(role: ModelRole, accountName: (id: string) => string): string {
  const label = roleLabels[role.role];
  const target = role.route
    ? `route ${role.route.name}`
    : role.model
      ? `${role.model.model_id} on ${accountName(role.model.account_id)}`
      : "";
  switch (role.state) {
    case "same_as_reply":
      return `${label}: same as the reply`;
    case "memory_off":
      return `${label}: memory is off`;
    case "route_missing":
      return `${label}: ${target} is missing`;
    case "stale":
      return `${label}: your saved choice is no longer available`;
    case "no_usable_model":
      return `${label}: ${role.source === "automatic" ? "Default (automatic), " : ""}No usable model${role.route ? ` on ${target}` : ""}`;
    case "ready":
      return `${label}: ${role.source === "automatic" ? "Default (automatic), " : ""}${target}`;
  }
}
