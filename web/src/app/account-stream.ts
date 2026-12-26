import { createContext, createElement, useContext, useEffect, useState, useSyncExternalStore, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";

import { endedForAccess, STREAM_ERROR_LIMIT, STREAM_RETRY_MS } from "../features/tasks/stream";
import { approvalsQueryKey, notificationsQueryKey, tasksQueryKey, useApi } from "./api";
import { LIVE_POLL_MS } from "./live";

/** The brain beats every 15 s: this long without any event and the page polls again. */
export const ACCOUNT_SILENCE_MS = 45_000;

/** The account stream's URL, GET /api/stream. */
export const ACCOUNT_STREAM_URL = "/api/stream";

const Streaming = createContext(false);

function subscribeVisibility(notify: () => void) {
  document.addEventListener("visibilitychange", notify);
  return () => document.removeEventListener("visibilitychange", notify);
}

function documentVisible() {
  return document.visibilityState !== "hidden";
}

/** The query a changed event's list name reads again. The task list key is a prefix of each task's own key. */
const listQueries: Record<string, () => { queryKey: readonly unknown[]; exact?: boolean }> = {
  tasks: () => ({ queryKey: tasksQueryKey(), exact: true }),
  approvals: () => ({ queryKey: approvalsQueryKey() }),
  notifications: () => ({ queryKey: notificationsQueryKey() }),
};

/** The query a changed event names, or null for a bad frame or an unknown name. */
function changedQuery(data: string) {
  try {
    const list: unknown = (JSON.parse(data) as Record<string, unknown> | null)?.list;
    return typeof list === "string" && Object.hasOwn(listQueries, list) ? (listQueries[list]?.() ?? null) : null;
  } catch {
    return null;
  }
}

/**
 * The one account stream of a visible tab, GET /api/stream, mounted once in
 * the signed-in shell. It names the list that changed (tasks, approvals or the
 * bell) and the page reads that list again. While it is open the lists stop
 * polling by timer (useLivePollMs). A hidden tab or an unmounted shell closes
 * it. Three errors in a row, or 45 s with no event, fall back to polling and
 * try again after a minute; an end for lost access polls until a reload.
 */
export function AccountStreamProvider({ children }: { children: ReactNode }) {
  const api = useApi();
  const queryClient = useQueryClient();
  const visible = useSyncExternalStore(subscribeVisibility, documentVisible);
  const [streaming, setStreaming] = useState(false);
  const [lost, setLost] = useState(false);
  // Bumped when a fallback's retry falls due, so the effect opens a new stream.
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    // The stub brain has no stream and jsdom has no EventSource: the page polls.
    if (typeof EventSource === "undefined" || !api.accountStream || !visible || lost) return;
    const source = new EventSource(ACCOUNT_STREAM_URL, { withCredentials: true });
    let errors = 0;
    let silence: ReturnType<typeof setTimeout> | undefined;
    let retry: ReturnType<typeof setTimeout> | undefined;
    let stopped = false;

    const stop = () => {
      stopped = true;
      if (silence !== undefined) clearTimeout(silence);
      source.close();
      setStreaming(false);
    };
    const fallback = () => {
      if (stopped) return;
      stop();
      retry = setTimeout(() => setAttempt(attempt + 1), STREAM_RETRY_MS);
    };
    // EventSource shows no comment heartbeats, so the brain sends a beat event.
    const heard = () => {
      errors = 0;
      if (silence !== undefined) clearTimeout(silence);
      silence = setTimeout(fallback, ACCOUNT_SILENCE_MS);
    };

    source.addEventListener("open", () => {
      setStreaming(true);
      heard();
    });
    source.addEventListener("beat", heard);
    source.addEventListener("changed", (event) => {
      heard();
      const query = changedQuery(event.data);
      if (query !== null) void queryClient.invalidateQueries(query);
    });
    source.addEventListener("end", (event) => {
      if (!endedForAccess(event.data)) {
        fallback();
        return;
      }
      stop();
      setLost(true);
    });
    source.addEventListener("error", () => {
      errors += 1;
      // A closed source was refused (401, 429, 503) and the browser is not
      // reconnecting; any other error reconnects by itself.
      if (source.readyState === EventSource.CLOSED || errors >= STREAM_ERROR_LIMIT) fallback();
    });

    return () => {
      if (!stopped) stop();
      if (retry !== undefined) clearTimeout(retry);
    };
  }, [api, queryClient, visible, lost, attempt]);

  return createElement(Streaming.Provider, { value: streaming }, children);
}

/** A live list's refetchInterval: none while the account stream is open, LIVE_POLL_MS otherwise. */
export function useLivePollMs(): number | false {
  return useContext(Streaming) ? false : LIVE_POLL_MS;
}
