import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";

export const redirectNotice = "You do not have permission to view that page.";

// Kept in the app's own query cache, so it ends with the app and a logout's clear.
const NOTICE_KEY = ["redirect-notice"] as const;

/** A guard sent the person away from a page their role may not open. */
export function showRedirectNotice(queryClient: QueryClient) {
  queryClient.setQueryData(NOTICE_KEY, true);
}

/** Whether the notice shows, and the way to dismiss it. */
export function useRedirectNotice(): [boolean, () => void] {
  const queryClient = useQueryClient();
  const notice = useQuery({ queryKey: NOTICE_KEY, queryFn: () => false, enabled: false, staleTime: Infinity });
  return [notice.data === true, () => queryClient.setQueryData(NOTICE_KEY, false)];
}
