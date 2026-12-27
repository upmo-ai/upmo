import { QueryClient } from "@tanstack/react-query";
import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import {
  artifactDiffQueryKey,
  artifactTextQueryKey,
  taskArtifactsQueryKey,
  taskQueryKey,
  type ApiClient,
} from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import { WORKING_POLL_MS } from "./preparing";
import {
  STREAM_ERROR_LIMIT,
  STREAM_RETRY_MS,
  STREAM_SILENCE_MS,
  evictTask,
  newestEventId,
  parseLine,
  parseLive,
  parseStatus,
  streamUrl,
  withEvent,
  withStatus,
} from "./stream";
import type { Task, TaskEvent } from "./types";

const prepId = "01990000-0000-7000-8000-0000000000a1";
const workId = "01990000-0000-7000-8000-0000000000a2";

type Stored = {
  id: string;
  title: string;
  status: string;
  phase: string;
  spent_micro_usd: number;
  budget_micro_usd: number;
  events: { id: string; time: string; phase: string; type: string; message: string }[];
};

function stored(id: string, title: string, status: string, phase: string, events: Stored["events"]): Stored {
  return { id, title, status, phase, spent_micro_usd: 0, budget_micro_usd: 0, events };
}

const opened = { id: "ev-1", time: "2026-11-08T09:00:00Z", phase: "Preparing", type: "open", message: "Task opened" };
const advanced = {
  id: "ev-2",
  time: "2026-11-08T09:00:02Z",
  phase: "Working",
  type: "advance",
  message: "Moved on to Working",
};

type Call = { method: string; path: string };

const artifact = {
  id: "018f3b2c-7a10-7c4a-8e11-444444444444",
  name: "close-notes.txt",
  kind: "text",
  mime: "text/plain",
  size: 11,
  created_at: "2026-11-08T09:00:03Z",
};

type StoredApproval = { id: string; task_id: string; title: string; action: string; reason: string; state: string };

/** A brain that keeps its tasks in memory and answers like the real routes. */
function brain() {
  const tasks = [
    stored(prepId, "Prepare the launch site", "Working", "Preparing", [opened]),
    stored(workId, "Stream the October close", "Working", "Working", [opened, advanced]),
  ];
  const approvals: StoredApproval[] = [];
  const calls: Call[] = [];

  const fetcher = vi.fn<typeof fetch>(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    calls.push({ method, path });
    expect(init?.credentials).toBe("include");

    // The shell reads the session; its bell and the task page read these too. The brain has no notices here.
    if (method === "GET" && path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
    if (method === "GET" && path === "/api/approvals") return Response.json(approvals);
    if (method === "GET" && path.startsWith("/api/notifications")) return Response.json([]);
    if (path === "/api/tasks" && method === "GET") {
      return Response.json(tasks.map(({ events: _events, ...light }) => light));
    }
    const match = /^\/api\/tasks\/([^/]+)$/.exec(path);
    const task = match ? tasks.find((item) => item.id === match[1]) : undefined;
    if (match && task && method === "GET") return Response.json(task);
    if (method === "GET" && path === `/api/tasks/${workId}/artifacts`) return Response.json([artifact]);
    if (method === "GET" && path === `/api/artifacts/${artifact.id}/text`) return new Response("Close notes");
    return shellRead(String(input)) ?? new Response(null, { status: 404 });
  });
  return { fetcher, calls, tasks, approvals };
}

function renderAt(path: string, client: ApiClient = createBrainApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
}

/**
 * The EventSource the stream client opens, with the events a test sends. A
 * line a test streams is also written to the brain's store, because the real
 * brain has a broadcast row committed before it sends the event.
 */
class FakeEventSource {
  static instances: FakeEventSource[] = [];
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  readonly CONNECTING = 0;
  readonly OPEN = 1;
  readonly CLOSED = 2;
  readonly url: string;
  withCredentials: boolean;
  readyState = FakeEventSource.CONNECTING;
  closed = 0;
  private listeners = new Map<string, Array<(event: MessageEvent) => void>>();

  constructor(url: string, init?: { withCredentials?: boolean }) {
    this.url = url;
    this.withCredentials = init?.withCredentials ?? false;
    // The shell's account stream never opens here, so the lists keep polling.
    if (url !== "/api/stream") FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: (event: MessageEvent) => void) {
    const current = this.listeners.get(type) ?? [];
    current.push(listener);
    this.listeners.set(type, current);
  }

  close() {
    this.closed += 1;
    this.readyState = FakeEventSource.CLOSED;
  }

  emit(type: string, data: string) {
    if (type === "open") this.readyState = FakeEventSource.OPEN;
    for (const listener of this.listeners.get(type) ?? []) {
      listener(new MessageEvent(type, { data }));
    }
  }

  /** A stream the brain refused: one error, already closed, no reconnect. */
  refuse() {
    this.readyState = FakeEventSource.CLOSED;
    this.emit("error", "");
  }
}

function lineJson(event: Stored["events"][number]) {
  return JSON.stringify(event);
}

async function openWorkTask() {
  renderAt(`/tasks/${workId}`);
  await screen.findByRole("heading", { level: 1, name: "Stream the October close" });
  // The heading and the stream open in the same settle; flush once so the
  // EventSource exists before it is read.
  await act(async () => {});
  const source = FakeEventSource.instances[0];
  expect(source).toBeTruthy();
  act(() => {
    source.emit("open", "");
  });
  return source;
}

/** The reads a stream event may cause: the task, the list, the approvals and the bell's notices. */
function readCounts(calls: Call[]) {
  const gets = calls.filter((call) => call.method === "GET");
  return {
    detail: gets.filter((call) => call.path === `/api/tasks/${workId}`).length,
    list: gets.filter((call) => call.path === "/api/tasks").length,
    approvals: gets.filter((call) => call.path === "/api/approvals").length,
    notes: gets.filter((call) => call.path.startsWith("/api/notifications")).length,
  };
}

function delta(calls: Call[], before: ReturnType<typeof readCounts>) {
  const now = readCounts(calls);
  return {
    detail: now.detail - before.detail,
    list: now.list - before.list,
    approvals: now.approvals - before.approvals,
    notes: now.notes - before.notes,
  };
}

/** Lets every pending fetch and handler finish under fake timers. */
async function settle() {
  for (let round = 0; round < 5; round += 1) {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
  }
}

/** Opens the work task under fake timers and opens its stream. */
async function openStreaming() {
  vi.useFakeTimers();
  renderAt(`/tasks/${workId}`);
  await settle();
  expect(screen.getByRole("heading", { level: 1, name: "Stream the October close" })).toBeTruthy();
  const source = FakeEventSource.instances[0];
  expect(source).toBeTruthy();
  act(() => {
    source.emit("open", "");
  });
  await settle();
  return source;
}

function headerStatus() {
  return document.querySelector(".task-header .upmo-status-badge")?.textContent;
}

describe("stream rules", () => {
  const line = JSON.stringify({
    id: "ev-9",
    time: "2026-11-08T09:00:05Z",
    phase: "Working",
    type: "message",
    message: "Hello",
  });

  it("parses a line's data as the detail response's event JSON", () => {
    expect(parseLine(line)).toEqual({
      id: "ev-9",
      time: "09:00:05",
      phase: "Working",
      type: "message",
      message: "Hello",
    });
  });

  it("ignores a line whose data is not a task event", () => {
    expect(parseLine("not json")).toBeNull();
    expect(parseLine(JSON.stringify({ id: 7, time: "09:00:05" }))).toBeNull();
    expect(parseLine(JSON.stringify({ id: "ev-9", time: "09:00:05", phase: "Done", type: "x", message: "m" }))).toBeNull();
  });

  it("parses a status's data and ignores one with an unknown status or phase", () => {
    expect(parseStatus('{"status":"Needs approval","phase":"Planning"}')).toEqual({
      status: "Needs approval",
      phase: "Planning",
    });
    expect(parseStatus('{"status":"Paused","phase":"Planning"}')).toBeNull();
    expect(parseStatus('{"status":"Working","phase":"Done"}')).toBeNull();
    expect(parseStatus("[]")).toBeNull();
  });

  it("UPM-235 parses a live event's text and ignores one that is not", () => {
    expect(parseLive('{"text":"Reading the file"}')).toBe("Reading the file");
    expect(parseLive('{"text":""}')).toBe("");
    expect(parseLive('{"text":7}')).toBeNull();
    expect(parseLive("null")).toBeNull();
    expect(parseLive("not json")).toBeNull();
  });

  it("appends an event once: a duplicate id leaves the task as it is", () => {
    const event: TaskEvent = { id: "ev-9", time: "09:00:05", phase: "Working", message: "Hello" };
    const task: Task = { id: workId, title: "T", status: "Working", phase: "Working", result: "", detail: "" };
    const withOne = withEvent(task, event);
    expect(withOne?.events).toEqual([event]);
    expect(withEvent(withOne, event)).toBe(withOne);
  });

  it("patches the status and phase, and leaves a matching task as it is", () => {
    const task: Task = { id: workId, title: "T", status: "Working", phase: "Working", result: "", detail: "" };
    expect(withStatus(task, { status: "Done", phase: "Verifying" })).toMatchObject({ status: "Done", phase: "Verifying" });
    expect(withStatus(task, { status: "Working", phase: "Working" })).toBe(task);
    expect(withEvent(undefined, { id: "ev-9", time: "09:00:05", phase: "Working", message: "m" })).toBeUndefined();
    expect(withStatus(undefined, { status: "Done", phase: "Verifying" })).toBeUndefined();
  });

  it("names the newest event and builds the stream URL after it", () => {
    const task: Task = { id: workId, title: "T", status: "Working", phase: "Working", result: "", detail: "" };
    expect(newestEventId(task)).toBeUndefined();
    expect(newestEventId({ ...task, events: [{ id: "ev-1", time: "09:00:00", phase: "Working", message: "a" }] })).toBe("ev-1");
    expect(streamUrl(workId, undefined)).toBe(`/api/tasks/${workId}/stream`);
    expect(streamUrl(workId, "ev-2")).toBe(`/api/tasks/${workId}/stream?after=ev-2`);
    expect(streamUrl("a b", "x/y")).toBe("/api/tasks/a%20b/stream?after=x%2Fy");
  });
});

describe("evictTask", () => {
  it("cancels and removes the task, its artifact list and each listed artifact's text and diff", async () => {
    const client = new QueryClient();
    const task: Task = { id: workId, title: "T", status: "Working", phase: "Working", result: "", detail: "" };
    const other = "018f3b2c-7a10-7c4a-8e11-555555555555";
    client.setQueryData(taskArtifactsQueryKey(workId), [{ ...artifact, kind: "text" }]);
    client.setQueryData(artifactTextQueryKey(artifact.id), "Close notes");
    client.setQueryData(artifactDiffQueryKey(artifact.id), { files: [] });
    client.setQueryData(artifactTextQueryKey(other), "Kept");
    client.setQueryData(taskQueryKey(prepId), { ...task, id: prepId });
    // A read still in flight must not put the task back once it lands.
    const late = client.fetchQuery({
      queryKey: taskQueryKey(workId),
      queryFn: () => new Promise<Task>((resolve) => setTimeout(() => resolve(task), 5)),
    }).catch(() => undefined);

    await evictTask(client, workId);
    await late;
    await new Promise((resolve) => setTimeout(resolve, 10));

    expect(client.getQueryData(taskQueryKey(workId))).toBeUndefined();
    expect(client.getQueryData(taskArtifactsQueryKey(workId))).toBeUndefined();
    expect(client.getQueryData(artifactTextQueryKey(artifact.id))).toBeUndefined();
    expect(client.getQueryData(artifactDiffQueryKey(artifact.id))).toBeUndefined();
    expect(client.getQueryData(artifactTextQueryKey(other))).toBe("Kept");
    expect(client.getQueryData(taskQueryKey(prepId))).toMatchObject({ id: prepId });
  });
});

describe("task stream", () => {
  beforeEach(() => {
    localStorage.clear();
    FakeEventSource.instances.length = 0;
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it("opens with the newest event's id, adds a line once and ignores its duplicate", async () => {
    const { fetcher, tasks } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();

    expect(source.url).toBe(`/api/tasks/${workId}/stream?after=ev-2`);
    expect(source.withCredentials).toBe(true);

    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    expect(within(screen.getByRole("region", { name: "Activity" })).getByText("2 events")).toBeTruthy();

    const streamLine = {
      id: "ev-101",
      time: "2026-11-08T09:00:07Z",
      phase: "Working",
      type: "message",
      message: "Stream line one",
    };
    tasks[1].events.push(streamLine);
    act(() => {
      source.emit("line", lineJson(streamLine));
    });
    const activity = screen.getByRole("region", { name: "Activity" });
    expect(await within(activity).findByText("3 events")).toBeTruthy();
    expect(within(activity).getAllByText(/Stream line one/)).toHaveLength(1);

    act(() => {
      source.emit("line", lineJson(streamLine));
    });
    expect(within(screen.getByRole("region", { name: "Activity" })).getByText("3 events")).toBeTruthy();
  });

  it("patches the header when a status event arrives", async () => {
    const { fetcher, tasks } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();

    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Working");
    // The brain has the change committed before it broadcasts the status.
    tasks[1].phase = "Planning";
    act(() => {
      source.emit("status", '{"status":"Working","phase":"Planning"}');
    });
    await waitFor(() => {
      expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Planning");
    });
  });

  it("closes and stops on end, and reads the task once more", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();
    // Let the page's first reads land before counting.
    await act(async () => {});
    const before = readCounts(calls);

    act(() => {
      source.emit("end", '{"reason":"finished"}');
    });
    expect(source.closed).toBe(1);
    expect(source.readyState).toBe(FakeEventSource.CLOSED);
    // The task, the list, the approvals and the bell are all read once more.
    await waitFor(() => {
      expect(delta(calls, before)).toEqual({ detail: 1, list: 1, approvals: 1, notes: 1 });
    });
  });

  it("reads the artifact list again when the stream ends", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();
    act(() => {
      screen.getByRole("tab", { name: "Artifacts" }).click();
    });
    expect(await screen.findByRole("button", { name: "close-notes.txt" })).toBeTruthy();
    const listed = () => calls.filter((call) => call.path === `/api/tasks/${workId}/artifacts`).length;
    expect(listed()).toBe(1);

    act(() => {
      source.emit("end", '{"reason":"finished"}');
    });
    await waitFor(() => {
      expect(listed()).toBe(2);
    });
  });

  it("drops the task and its artifacts when the stream ends for lost access", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();
    act(() => {
      screen.getByRole("tab", { name: "Artifacts" }).click();
    });
    expect(await screen.findByRole("button", { name: "close-notes.txt" })).toBeTruthy();
    await act(async () => {});
    const before = readCounts(calls);

    act(() => {
      source.emit("end", '{"reason":"access"}');
    });
    expect(source.closed).toBe(1);
    expect(await screen.findByText("You no longer have access to this task.")).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Stream the October close" })).toBeNull();
    expect(screen.queryByRole("button", { name: "close-notes.txt" })).toBeNull();
    await waitFor(() => {
      expect(delta(calls, before)).toMatchObject({ detail: 0, list: 1 });
    });
  });

  it("resumes after the newest event when the page opens the stream again", async () => {
    const { fetcher, tasks } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();

    const streamLine = {
      id: "ev-101",
      time: "2026-11-08T09:00:07Z",
      phase: "Working",
      type: "message",
      message: "Stream line one",
    };
    tasks[1].events.push(streamLine);
    act(() => {
      source.emit("line", lineJson(streamLine));
    });

    cleanup();
    renderAt(`/tasks/${workId}`);
    await screen.findByRole("heading", { level: 1, name: "Stream the October close" });
    await act(async () => {});
    expect(FakeEventSource.instances[1]?.url).toBe(`/api/tasks/${workId}/stream?after=ev-101`);
  });

  it("stops at once on a refused stream and after repeated errors", async () => {
    const { fetcher } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();

    act(() => {
      source.refuse();
    });
    expect(source.closed).toBe(1);

    cleanup();
    FakeEventSource.instances.length = 0;
    renderAt(`/tasks/${workId}`);
    await screen.findByRole("heading", { level: 1, name: "Stream the October close" });
    await act(async () => {});
    const retrying = FakeEventSource.instances[0];
    expect(retrying).toBeTruthy();
    act(() => {
      retrying.emit("open", "");
      for (let seen = 0; seen < STREAM_ERROR_LIMIT; seen += 1) retrying.emit("error", "");
    });
    expect(retrying.closed).toBe(1);
  });

  it("turns the preparing poll off while streaming and back on after silence", async () => {
    vi.useFakeTimers();
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    renderAt(`/tasks/${prepId}`);
    // Fake timers also freeze the test's own polling, so the queries settle
    // here before anything is asserted.
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }
    expect(screen.getByRole("heading", { level: 1, name: "Prepare the launch site" })).toBeTruthy();

    const reads = () => calls.filter((call) => call.method === "GET" && call.path === `/api/tasks/${prepId}`);
    const source = FakeEventSource.instances[0];
    expect(source).toBeTruthy();

    // Before the stream opens the task is still polled every second.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(reads().length).toBeGreaterThan(1);

    act(() => {
      source.emit("open", "");
    });
    const streaming = reads().length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(3_000);
    });
    expect(reads().length).toBe(streaming);

    // Nothing arrives for the whole silence window: polling takes over again.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + 1_000);
    });
    expect(source.closed).toBe(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(reads().length).toBeGreaterThan(streaming);
  });

  it("polls a silent working task every five seconds and shows the polled status", async () => {
    vi.useFakeTimers();
    const { fetcher, calls, tasks } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    renderAt(`/tasks/${workId}`);
    // Fake timers also freeze the test's own polling, so the queries settle
    // here before anything is asserted.
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }
    expect(screen.getByRole("heading", { level: 1, name: "Stream the October close" })).toBeTruthy();

    const reads = () => calls.filter((call) => call.method === "GET" && call.path === `/api/tasks/${workId}`);
    const source = FakeEventSource.instances[0];
    expect(source).toBeTruthy();
    act(() => {
      source.emit("open", "");
    });

    // While the stream is open the page does not read the task.
    const streaming = reads().length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6_000);
    });
    expect(reads().length).toBe(streaming);

    // The brain moves on while the agent has gone quiet: nothing arrives for
    // the whole silence window and polling takes over.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + 1_000);
    });
    expect(source.closed).toBe(1);
    // Moved only now, so the five-second poll is what shows it, not a read
    // made while the stream was still open.
    tasks[1].phase = "Planning";

    // A working task the stream has dropped is read again every five seconds.
    const polling = reads().length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(WORKING_POLL_MS);
    });
    expect(reads().length).toBe(polling + 1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(WORKING_POLL_MS);
    });
    expect(reads().length).toBe(polling + 2);
    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Planning");
  });

  it("opens the stream again after a minute of polling and stops polling once it does", async () => {
    vi.useFakeTimers();
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    renderAt(`/tasks/${workId}`);
    // Fake timers also freeze the test's own polling, so the queries settle
    // here before anything is asserted.
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }

    const reads = () => calls.filter((call) => call.method === "GET" && call.path === `/api/tasks/${workId}`);
    const source = FakeEventSource.instances[0];
    expect(source).toBeTruthy();
    act(() => {
      source.emit("open", "");
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + 1_000);
    });
    expect(source.closed).toBe(1);
    expect(FakeEventSource.instances.length).toBe(1);

    // A minute of polling is enough: the page tries the stream again.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_RETRY_MS);
    });
    expect(FakeEventSource.instances.length).toBe(2);
    const retry = FakeEventSource.instances[1];
    expect(retry.url).toBe(`/api/tasks/${workId}/stream?after=ev-2`);

    // The stream is alive again, so the page reads nothing more.
    const polling = reads().length;
    act(() => {
      retry.emit("open", "");
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(11_000);
    });
    expect(reads().length).toBe(polling);
  });

  it("does not poll a finished task after the stream falls back", async () => {
    vi.useFakeTimers();
    const { fetcher, calls, tasks } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    renderAt(`/tasks/${workId}`);
    // Fake timers also freeze the test's own polling, so the queries settle
    // here before anything is asserted.
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }

    const reads = () => calls.filter((call) => call.method === "GET" && call.path === `/api/tasks/${workId}`);
    const source = FakeEventSource.instances[0];
    expect(source).toBeTruthy();
    act(() => {
      source.emit("open", "");
    });

    // The task finishes through the stream; then the agent goes quiet. The
    // brain has the change committed before it broadcasts the status.
    tasks[1].status = "Done";
    tasks[1].phase = "Verifying";
    await act(async () => {
      source.emit("status", '{"status":"Done","phase":"Verifying"}');
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + 1_000);
    });
    expect(source.closed).toBe(1);

    // A task that is no longer working is read again never, polled or not.
    const polling = reads().length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(WORKING_POLL_MS * 2);
    });
    expect(reads().length).toBe(polling);
  });

  it("keeps a streamed line that lands while a task read is in flight", async () => {
    vi.useFakeTimers();
    const base = brain();
    // The next task read is held in flight so a line can land before it settles.
    let held: ((response: Response) => void) | undefined;
    let holdNext = false;
    const fetcher = vi.fn<typeof fetch>(async (input, init) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (holdNext && path === `/api/tasks/${workId}` && method === "GET") {
        holdNext = false;
        base.calls.push({ method, path });
        return new Promise<Response>((resolve) => {
          held = resolve;
        });
      }
      return base.fetcher(input, init);
    });
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    renderAt(`/tasks/${workId}`);
    // Fake timers also freeze the test's own polling, so the queries settle
    // here before anything is asserted.
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }

    const source = FakeEventSource.instances[0];
    expect(source).toBeTruthy();
    act(() => {
      source.emit("open", "");
    });

    // The silence fallback polls, and the next read is held in flight.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + WORKING_POLL_MS);
    });
    holdNext = true;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(WORKING_POLL_MS);
    });

    // The line lands while the read is still out; then the read settles with
    // the snapshot the brain had before the line, which must not drop it.
    const streamLine = {
      id: "ev-101",
      time: "2026-11-08T09:00:07Z",
      phase: "Working",
      type: "message",
      message: "Stream line one",
    };
    await act(async () => {
      source.emit("line", lineJson(streamLine));
    });
    expect(held).toBeTruthy();
    await act(async () => {
      held?.(Response.json(base.tasks[1]));
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(screen.getByText("Stream line one")).toBeTruthy();
  });

  it("skips the reads on a first status that matches the task", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();
    const before = readCounts(calls);

    act(() => {
      source.emit("status", '{"status":"Working","phase":"Working"}');
    });
    await settle();
    expect(delta(calls, before)).toEqual({ detail: 0, list: 0, approvals: 0, notes: 0 });
  });

  it("reads the task, list, approvals and bell again on a status after the first", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();

    act(() => {
      source.emit("status", '{"status":"Working","phase":"Working"}');
    });
    await settle();
    const before = readCounts(calls);
    act(() => {
      source.emit("status", '{"status":"Working","phase":"Working"}');
    });
    await settle();
    expect(delta(calls, before)).toEqual({ detail: 1, list: 1, approvals: 1, notes: 1 });
  });

  it("shows a plan approval and the bell count from a first status that differs", async () => {
    const { fetcher, calls, tasks, approvals } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();
    expect(screen.getByRole("button", { name: "Notifications" }).textContent).toBe("");
    const before = readCounts(calls);

    // The brain has the plan approval committed before it broadcasts the status.
    tasks[1].status = "Needs approval";
    tasks[1].phase = "Planning";
    approvals.push({
      id: "01990000-0000-7000-8000-0000000000b1",
      task_id: workId,
      title: "Stream the October close",
      action: "Execute the e2e plan",
      reason: "plan",
      state: "pending",
    });
    act(() => {
      source.emit("status", '{"status":"Needs approval","phase":"Planning"}');
    });
    await settle();

    expect(delta(calls, before)).toEqual({ detail: 1, list: 1, approvals: 1, notes: 1 });
    expect(headerStatus()).toBe("Needs approval");
    expect(screen.getByRole("group", { name: "Approve the plan: Execute the e2e plan" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Notifications, 1 unread" }).textContent).toBe("1");
  });

  it("UPM-238 7.e drops the viewer card once the refetched task waits no more", async () => {
    const { fetcher, tasks } = brain();
    const work: Stored & { can_control?: boolean; waiting_reason?: string | null } = tasks[1];
    work.status = "Needs approval";
    work.phase = "Planning";
    work.can_control = false;
    work.waiting_reason = "plan";
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();
    expect(screen.getByRole("group", { name: "Waiting for the task owner" })).toBeTruthy();

    // The brain has the decision committed before it broadcasts the status.
    work.status = "Working";
    work.waiting_reason = null;
    act(() => {
      source.emit("status", '{"status":"Working","phase":"Planning"}');
    });
    await settle();
    expect(screen.queryByRole("group", { name: "Waiting for the task owner" })).toBeNull();
  });

  it("keeps a status that lands while a task read is in flight", async () => {
    const base = brain();
    // The next task read is held in flight so a status can land before it settles.
    let held: ((response: Response) => void) | undefined;
    let holdNext = false;
    const fetcher = vi.fn<typeof fetch>(async (input, init) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      if (holdNext && path === `/api/tasks/${workId}` && method === "GET") {
        holdNext = false;
        base.calls.push({ method, path });
        return new Promise<Response>((resolve) => {
          held = resolve;
        });
      }
      return base.fetcher(input, init);
    });
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();

    // The quiet working task is read again after 15 s, and that read is held.
    const stale = structuredClone(base.tasks[1]);
    holdNext = true;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(held).toBeTruthy();

    base.tasks[1].status = "Done";
    base.tasks[1].phase = "Verifying";
    act(() => {
      source.emit("status", '{"status":"Done","phase":"Verifying"}');
    });
    await settle();
    // The read started before the status settles with the old snapshot last.
    await act(async () => {
      held?.(Response.json(stale));
    });
    await settle();
    expect(headerStatus()).toBe("Done");
  });

  it("treats only one status per connection as the first", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();
    const before = readCounts(calls);

    // Both land before either handler resumes from its await.
    act(() => {
      source.emit("status", '{"status":"Working","phase":"Working"}');
      source.emit("status", '{"status":"Working","phase":"Working"}');
    });
    await settle();
    expect(delta(calls, before)).toEqual({ detail: 1, list: 1, approvals: 1, notes: 1 });
  });

  it("reads a quiet streaming task every 15 s", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    await openStreaming();
    const before = readCounts(calls);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(14_000);
    });
    expect(delta(calls, before).detail).toBe(0);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });
    expect(delta(calls, before).detail).toBe(1);
  });

  it("never reads a streaming task that needs approval", async () => {
    const { fetcher, calls, tasks } = brain();
    tasks[1].status = "Needs approval";
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    await openStreaming();
    const before = readCounts(calls);

    // Just under the silence window, so the stream is still open.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(29_000);
    });
    expect(delta(calls, before).detail).toBe(0);
  });

  it("keeps polling when there is no EventSource", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${prepId}`);

    await screen.findByRole("heading", { level: 1, name: "Prepare the launch site" });
    await waitFor(
      () => {
        expect(
          calls.filter((call) => call.method === "GET" && call.path === `/api/tasks/${prepId}`).length,
        ).toBeGreaterThan(1);
      },
      { timeout: 4_000, interval: 100 },
    );
  });

  it("UPM-235 10.a shows only the newest live text under Agent, reads nothing, and the saved turn replaces it", async () => {
    const { fetcher, calls, tasks } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();
    await act(async () => {});
    const agent = () => screen.queryByTestId("task-agent");
    expect(agent()).toBeNull();
    const before = readCounts(calls);

    act(() => {
      source.emit("live", '{"text":"Reading"}');
      source.emit("live", '{"text":"Reading the file"}');
    });
    expect(agent()?.textContent).toBe("Reading the file");
    expect(agent()?.getAttribute("aria-busy")).toBe("true");
    expect(screen.getByRole("heading", { level: 2, name: "Agent" })).toBeTruthy();
    expect(screen.queryByText("Reading")).toBeNull();
    await act(async () => {});
    expect(delta(calls, before)).toEqual({ detail: 0, list: 0, approvals: 0, notes: 0 });

    // An empty text clears it: with no saved turn there is no Agent block.
    act(() => {
      source.emit("live", '{"text":""}');
    });
    expect(agent()).toBeNull();
    expect(screen.queryByRole("heading", { level: 2, name: "Agent" })).toBeNull();

    act(() => {
      source.emit("live", '{"text":"Reading the file"}');
    });
    expect(agent()?.textContent).toBe("Reading the file");
    const turn = { id: "ev-102", time: "2026-11-08T09:00:08Z", phase: "Working", type: "turn", message: "I read the file." };
    tasks[1].events.push(turn);
    act(() => {
      source.emit("line", lineJson(turn));
    });
    await waitFor(() => {
      expect(agent()?.textContent).toBe("I read the file.");
    });
    expect(agent()?.getAttribute("aria-busy")).toBeNull();
    expect(screen.queryByText("Reading the file")).toBeNull();
  });

  it("UPM-235 drops the live text when the stream ends", async () => {
    const { fetcher } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openWorkTask();

    act(() => {
      source.emit("live", '{"text":"Reading"}');
    });
    expect(screen.getByTestId("task-agent").textContent).toBe("Reading");
    act(() => {
      source.emit("end", '{"reason":"finished"}');
    });
    expect(screen.queryByTestId("task-agent")).toBeNull();
  });

  it("UPM-235 drops the live text when polling takes over", async () => {
    const { fetcher } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    const source = await openStreaming();

    act(() => {
      source.emit("live", '{"text":"Reading"}');
    });
    expect(screen.getByTestId("task-agent").textContent).toBe("Reading");
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + 1_000);
    });
    expect(source.closed).toBe(1);
    expect(screen.queryByTestId("task-agent")).toBeNull();
  });

  it("never streams while the stub brain is used", async () => {
    const { fetcher } = brain();
    vi.stubGlobal("fetch", fetcher);
    vi.stubGlobal("EventSource", FakeEventSource);
    renderAt("/tasks/aster-mail", createStubApi());

    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    expect(FakeEventSource.instances.length).toBe(0);
  });
});

/** The reads every live shell makes: ada as Owner, and the workspace name. */
function shellRead(path: string): Response | undefined {
  if (path.endsWith("/api/members")) {
    return Response.json([
      {
        id: "ada",
        name: "Ada Lovelace",
        email: "ada@example.com",
        invited: false,
        teams: [],
        role: { id: "role-owner", name: "Owner", system: "owner" },
      },
    ]);
  }
  if (path.endsWith("/api/workspace")) return Response.json({ name: "Northwind" });
  return undefined;
}
