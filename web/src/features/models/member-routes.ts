import { useQuery } from "@tanstack/react-query";

import { PROVIDERS_KEY, useApi } from "../../app/api";
import { WORKSPACE_KEY } from "../../app/shell";
import { readCanShare } from "../providers/sharing";

/**
 * The full workspace settings. WORKSPACE_KEY itself holds only the name the
 * shell shows; this key sits under it, so a Workspace save refreshes every reader.
 */
export const WORKSPACE_SETTINGS_KEY = [...WORKSPACE_KEY, "settings"] as const;

export const memberRoutesOffCopy = "Your workspace has turned off member routes.";
export const memberConnectorsOffCopy = "Your workspace has turned off member connectors.";
export const memberAgentsOffCopy = "Your workspace has turned off member agents.";

type MemberSwitch = "allow_member_routes" | "allow_member_connectors" | "allow_member_agents";

/**
 * Whether the workspace has turned off this person's own items of one kind: a
 * read says the switch is off and a read says they may not share (they lack
 * settings:manage). A read that is still pending or failed counts as on,
 * since the server decides.
 */
export function useMemberSwitchOff(field: MemberSwitch): boolean {
  const api = useApi();
  const workspace = useQuery({ queryKey: WORKSPACE_SETTINGS_KEY, queryFn: () => api.workspace() });
  const canShare = useQuery({ queryKey: [...PROVIDERS_KEY, "sharing", "strict"], queryFn: readCanShare });
  return workspace.isSuccess && workspace.data[field] === false && canShare.isSuccess && canShare.data === false;
}

/** Whether the workspace has turned off this person's own routes. */
export function useMemberRoutesOff(): boolean {
  return useMemberSwitchOff("allow_member_routes");
}
