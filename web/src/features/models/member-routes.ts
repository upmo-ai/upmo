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

/**
 * Whether the workspace has turned off this person's own routes: a read says
 * the switch is off and a read says they may not share. A read that is still
 * pending or failed counts as on, since the server decides.
 */
export function useMemberRoutesOff(): boolean {
  const api = useApi();
  const workspace = useQuery({ queryKey: WORKSPACE_SETTINGS_KEY, queryFn: () => api.workspace() });
  const canShare = useQuery({ queryKey: [...PROVIDERS_KEY, "sharing", "strict"], queryFn: readCanShare });
  return (
    workspace.isSuccess && workspace.data.allow_member_routes === false && canShare.isSuccess && canShare.data === false
  );
}
