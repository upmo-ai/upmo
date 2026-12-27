import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import { LIVE_POLL_MS } from "./live";
import { ACCOUNT_SILENCE_MS } from "./account-stream";
import { type ApiClient } from "./api";
import { createStubApi } from "../test/stub-api";
import { createBrainApi } from "./brain-api";
import { STREAM_RETRY_MS } from "../features/tasks/stream";

type Call = { method: string; path: string };

/** A brain with one task, no approvals and no notices, that records each call. */
function brain() {
  const calls: Call[] = [];
  const fetcher = vi.fn<typeof fetch>(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    calls.push({ method, path });
    if (method !== "GET") return new Response(null, { status: 404 });
    if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
    if (path === "/api/tasks") {
      return Response.json([{ id: "task-1", title: "Close the books", status: "Working", phase: "Working", spent_micro_usd: 0, budget_micro_usd: 0 }]);
    }
    if (path === "/api/approvals") return Response.json([]);
    if (path.startsWith("/api/notifications")) return Response.json([]);
    if (path.endsWith("/api/members")) {
      return Response.json([
        { id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } },
      ]);
    }
    if (path.endsWith("/api/workspace")) return Response.json({ name: "Northwind" });
    return new Response(null, { status: 404 });
  });
  return { fetcher, calls };
}

/** The EventSource the page opens, with the events a test sends. */
class FakeEventSource {
  static instances: FakeEventSource[] = [];
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  readonly url: string;
  readonly withCredentials: boolean;
  readyState = FakeEventSource.CONNECTING;
  closed = 0;
  private listeners = new Map<string, Array<(event: MessageEvent) => void>>();

  constructor(url: string, init?: { withCredentials?: boolean }) {
    this.url = url;
    this.withCredentials = init?.withCredentials ?? false;
    FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: (event: MessageEvent) => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener]);
  }

  close() {
    this.closed += 1;
    this.readyState = FakeEventSource.CLOSED;
  }

  emit(type: string, data = "") {
    if (type === "open") this.readyState = FakeEventSource.OPEN;
    act(() => {
      for (const listener of this.listeners.get(type) ?? []) listener(new MessageEvent(type, { data }));
    });
  }
}

function accountSources() {
  return FakeEventSource.instances.filter((source) => source.url === "/api/stream");
}

async function wait(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

/** Lets every pending fetch and handler finish under fake timers. */
async function settle() {
  for (let round = 0; round < 5; round += 1) await wait(0);
}

/** The GETs of the three lists since the last call, then a fresh count. */
function counter(calls: Call[]) {
  let seen = calls.length;
  return () => {
    const gets = calls.slice(seen).filter((call) => call.method === "GET");
    seen = calls.length;
    return {
      tasks: gets.filter((call) => call.path === "/api/tasks").length,
      approvals: gets.filter((call) => call.path === "/api/approvals").length,
      notifications: gets.filter((call) => call.path.startsWith("/api/notifications")).length,
    };
  };
}

const none = { tasks: 0, approvals: 0, notifications: 0 };
const each = { tasks: 1, approvals: 1, notifications: 1 };

describe("account stream", () => {
  let visibility: DocumentVisibilityState = "visible";

  beforeEach(() => {
    localStorage.clear();
    FakeEventSource.instances.length = 0;
    visibility = "visible";
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visibility });
    vi.useFakeTimers();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.useRealTimers();
    Reflect.deleteProperty(document, "visibilityState");
  });

  /** The Tasks page, whose list, approvals, bell and liveness all poll. */
  async function openTasks(client?: ApiClient) {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    render(
      <AppProviders>
        <App history={createMemoryHistory({ initialEntries: ["/tasks"] })} client={client ?? createBrainApi()} />
      </AppProviders>,
    );
    await settle();
    return { calls, reads: counter(calls) };
  }

  async function streaming() {
    const page = await openTasks();
    const [source] = accountSources();
    expect(source).toBeTruthy();
    source.emit("open");
    await settle();
    page.reads();
    return { ...page, source };
  }

  function turn(state: DocumentVisibilityState) {
    visibility = state;
    act(() => {
      document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
    });
  }

  it("8.a closes the stream while the document is hidden and opens a new one when visible", async () => {
    await openTasks();
    const [first] = accountSources();
    expect(first.withCredentials).toBe(true);

    turn("hidden");
    await settle();
    expect(first.closed).toBe(1);
    expect(accountSources()).toHaveLength(1);

    turn("visible");
    await settle();
    expect(accountSources()).toHaveLength(2);
    expect(accountSources()[1].closed).toBe(0);
  });

  it("8.a sign-out unmounts the shell: the stream closes and no timer opens another", async () => {
    await openTasks();
    const [source] = accountSources();
    source.emit("open");
    cleanup();
    expect(source.closed).toBe(1);
    await wait(STREAM_RETRY_MS + ACCOUNT_SILENCE_MS);
    expect(accountSources()).toHaveLength(1);
  });

  it("8.b one EventSource for the list, its approvals, the bell and the liveness count", async () => {
    await openTasks();
    expect(accountSources()).toHaveLength(1);
    expect(FakeEventSource.instances).toHaveLength(1);
  });

  it("9.a while streaming no list is polled; changed tasks reads exactly the task list once", async () => {
    const { source, reads } = await streaming();
    for (let beat = 0; beat < 4; beat += 1) {
      await wait(15_000);
      source.emit("beat", "{}");
    }
    expect(reads()).toEqual(none);

    source.emit("changed", JSON.stringify({ list: "tasks" }));
    await settle();
    expect(reads()).toEqual({ tasks: 1, approvals: 0, notifications: 0 });

    source.emit("changed", JSON.stringify({ list: "notifications" }));
    await settle();
    expect(reads()).toEqual({ tasks: 0, approvals: 0, notifications: 1 });
  });

  it("9.b three errors in a row: polling every 15 s again and one new try after 60 s", async () => {
    const { source, reads } = await streaming();
    source.emit("error");
    source.emit("error");
    expect(source.closed).toBe(0);
    source.emit("error");
    expect(source.closed).toBe(1);

    await wait(LIVE_POLL_MS + 500);
    expect(reads()).toEqual(each);
    await wait(STREAM_RETRY_MS - LIVE_POLL_MS - 1_000);
    expect(accountSources()).toHaveLength(1);
    await wait(1_000);
    expect(accountSources()).toHaveLength(2);
  });

  it("9.c 45 s without any event: polling", async () => {
    const { source, reads } = await streaming();
    await wait(ACCOUNT_SILENCE_MS - 1_000);
    expect(source.closed).toBe(0);
    expect(reads()).toEqual(none);
    await wait(1_000);
    expect(source.closed).toBe(1);
    await wait(LIVE_POLL_MS + 500);
    expect(reads()).toEqual(each);
  });

  it("9.d an end for lost access: polling and no new try", async () => {
    const { source, reads } = await streaming();
    source.emit("end", JSON.stringify({ reason: "access" }));
    expect(source.closed).toBe(1);
    await wait(LIVE_POLL_MS + 500);
    expect(reads()).toEqual(each);
    await wait(STREAM_RETRY_MS * 3);
    expect(accountSources()).toHaveLength(1);
  });

  it("9.e the stub brain: no EventSource, polling as today", async () => {
    const client = createStubApi();
    const listTasks = vi.spyOn(client, "listTasks");
    const listApprovals = vi.spyOn(client.approvals, "list");
    const listNotifications = vi.spyOn(client, "listNotifications");
    await openTasks(client);
    const before = [listTasks.mock.calls.length, listApprovals.mock.calls.length, listNotifications.mock.calls.length];
    await wait(LIVE_POLL_MS + 500);
    expect(FakeEventSource.instances).toHaveLength(0);
    expect([listTasks.mock.calls.length, listApprovals.mock.calls.length, listNotifications.mock.calls.length]).toEqual(
      before.map((count) => count + 1),
    );
  });
});
