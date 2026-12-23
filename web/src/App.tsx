import { MutationCache, QueryCache, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { useState } from "react";

import { ApiProvider, BrainError, createStubApi, type ApiClient } from "./app/api";
import { createBrainApi } from "./app/brain-api";
import { DEFAULT_STALE_MS } from "./app/live";
import { createAppRouter, type RouterHistory } from "./app/router";
import { stubMode } from "./app/stub-mode";
import { isSigningOut, rememberSignInReturn } from "./features/knowledge/clip";

function isUnauthorized(error: unknown): boolean {
  if (error instanceof BrainError) {
    return error.status === 401 && error.error === "unauthorized";
  }
  if (error && typeof error === "object" && "status" in error && (error as { status: unknown }).status === 401) {
    const errorProp = "error" in error ? (error as { error: unknown }).error : undefined;
    return errorProp === "unauthorized";
  }
  return false;
}

/** Retries a read twice on a network error or a 5xx; a 4xx or a stopped read is final. */
export function shouldRetryQuery(failureCount: number, error: unknown): boolean {
  if (failureCount >= 2) return false;
  // Status 0 is the client's wrapping of a fetch network failure.
  if (error instanceof BrainError) return error.status === 0 || error.status >= 500;
  return (error as { name?: unknown } | null)?.name !== "AbortError";
}

export function App({
  history,
  client,
}: {
  history?: RouterHistory;
  client?: ApiClient;
} = {}) {
  const [api] = useState(() => client ?? (stubMode() ? createStubApi() : createBrainApi()));
  const [router] = useState(() => createAppRouter(history));
  const [queryClient] = useState(() => {
    // A read or a write the brain refuses as signed out sends the person to sign in, then back here.
    const toLogin = (error: unknown) => {
      // A 401 while a logout is on its way is that logout; the logout itself leaves for /login.
      if (!isUnauthorized(error) || isSigningOut()) return;
      const { pathname, searchStr } = router.state.location;
      if (pathname === "/login" || pathname === "/login/link" || pathname === "/terms" || pathname === "/privacy") {
        return;
      }
      rememberSignInReturn(pathname + searchStr);
      void router.navigate({ to: "/login" });
    };
    return new QueryClient({
      queryCache: new QueryCache({ onError: toLogin }),
      mutationCache: new MutationCache({ onError: toLogin }),
      defaultOptions: {
        queries: {
          retry: shouldRetryQuery,
          retryDelay: (attemptIndex) => Math.min(1000, 250 * 2 ** attemptIndex),
          retryOnMount: false,
          refetchOnWindowFocus: true,
          staleTime: DEFAULT_STALE_MS,
        },
      },
    });
  });

  return (
    <ApiProvider client={api}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} context={{ queryClient, api }} />
      </QueryClientProvider>
    </ApiProvider>
  );
}
