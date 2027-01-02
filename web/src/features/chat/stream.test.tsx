import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import { sampleRoutes } from "../../test/models-sample";
import {
  STREAM_RETRY_MS,
  STREAM_SILENCE_MS,
  attemptsText,
  keepPending,
  newestEventId,
  noticeText,
  parseDelta,
  parseLine,
  parseNotice,
  reconcileLines,
  resetText,
  resumeAfter,
  streamUrl,
  withDelta,
  withLine,
  withNotice,
} from "./stream";
import type { Chat, ChatLine, ChatNotice } from "./types";

const askedId = "01990000-0000-7000-8000-0000000000d1";
const failedChatId = "01990000-0000-7000-8000-0000000000d2";

function stored(id: string, role: ChatLine["role"], body: string, extra: Partial<ChatLine> = {}): ChatLine {
  return {
    id,
    role,
    body,
    model: role === "assistant" ? "claude-y" : null,
    tokens: 0,
    cost_usd: null,
    at: "2026-11-09T09:00:00Z",
    ...extra,
  };
}

const user = stored("u1", "user", "Plan the offsite");
const pending: ChatLine = {
  id: "r1",
  role: "assistant",
  body: "Hel",
  model: null,
  tokens: 0,
  cost_usd: null,
  at: "",
  status: "pending",
  seq: 1,
};
function storedReply(id: string) {
  return stored(id, "assistant", "Hello", { status: "done", reply_to: "u1" });
}
const notice: ChatNotice = { line_id: "r1", failed_model: "gpt-x", reason: "rate limited", next_model: "claude-y" };

describe("chat stream rules", () => {
  it("parses a delta, a notice and a line, and refuses bad data", () => {
    expect(parseDelta('{"line_id":"r1","seq":2,"body":"lo"}')).toEqual({ lineId: "r1", seq: 2, body: "lo" });
    expect(parseDelta('{"line_id":"r1","seq":0,"body":"lo"}')).toBeNull();
    expect(parseDelta('{"line_id":"","seq":1,"body":"lo"}')).toBeNull();
    expect(parseDelta("[]")).toBeNull();
    expect(parseDelta("nope")).toBeNull();
    expect(parseNotice(JSON.stringify(notice))).toEqual(notice);
    expect(parseNotice('{"line_id":"r1","failed_model":"a"}')).toBeNull();
    expect(parseLine(JSON.stringify(user))).toEqual(user);
    expect(parseLine('{"id":"x"}')).toBeNull();
    expect(parseLine("nope")).toBeNull();
  });

  it("UPM-550 2.a keeps the detail of a line event, and refuses a line with a bad count or source", () => {
    const detailed = stored("r1", "assistant", "Hello", {
      input_tokens: 100,
      output_tokens: 50,
      cache_read: 25,
      cache_write: 10,
      reasoning: 15,
      context_tokens: 185,
      context_window: 200_000,
      cost_micro_usd: 17,
      price_source: "models_dev",
      estimated: false,
    });
    expect(parseLine(JSON.stringify(detailed))).toEqual(detailed);
    expect(parseLine(JSON.stringify({ ...detailed, context_tokens: -1 }))).toBeNull();
    expect(parseLine(JSON.stringify({ ...detailed, price_source: "other_provider" }))).toBeNull();
  });

  it("grows the pending reply by each delta, starting it with the first", () => {
    const chat: Chat = { id: "c", lines: [user] };
    const first = withDelta(chat, { lineId: "r1", seq: 1, body: "Hel" });
    expect(first?.lines.at(-1)).toMatchObject({ id: "r1", role: "assistant", body: "Hel", status: "pending", seq: 1 });
    const second = withDelta(first, { lineId: "r1", seq: 2, body: "lo" });
    expect(second?.lines.at(-1)?.body).toBe("Hello");
    expect(second?.lines).toHaveLength(2);
    expect(withDelta(undefined, { lineId: "r1", seq: 1, body: "x" })).toBeUndefined();
  });

  it("ignores a replayed delta and one for a reply that is already stored", () => {
    const chat: Chat = { id: "c", lines: [user, pending] };
    expect(withDelta(chat, { lineId: "r1", seq: 1, body: "Hel" })).toBe(chat);
    const done: Chat = { id: "c", lines: [user, stored("r1", "assistant", "Hello", { status: "done" })] };
    expect(withDelta(done, { lineId: "r1", seq: 5, body: "!" })).toBe(done);
  });

  it("replaces the pending reply with the stored line, in place and once", () => {
    const chat: Chat = { id: "c", lines: [user, pending], notices: [notice] };
    const final = stored("r1", "assistant", "Hello there", { status: "done", reply_to: "u1" });
    const next = withLine(chat, final);
    expect(next?.lines).toEqual([user, final]);
    expect(next?.notices).toEqual([]);
    expect(withLine(next, final)).toBe(next);
  });

  it("adds a user line once, and a done reply takes the place of a failed one to the same line", () => {
    const base: Chat = { id: "c", lines: [] };
    const added = withLine(base, user);
    expect(added?.lines).toEqual([user]);
    expect(withLine(added, user)).toBe(added);

    const failed = stored("f1", "assistant", "No model could answer.", { status: "failed", reply_to: "u1" });
    const retried = withLine({ id: "c", lines: [user, failed] }, stored("f2", "assistant", "Still no.", { status: "failed", reply_to: "u1" }));
    // A failure replaces nothing: the store keeps both, so the page does too.
    expect(retried?.lines.map((line) => line.id)).toEqual(["u1", "f1", "f2"]);
    const answered = withLine(retried, stored("r2", "assistant", "Here.", { status: "done", reply_to: "u1" }));
    expect(answered?.lines.map((line) => line.id)).toEqual(["u1", "r2"]);
    expect(withLine(undefined, user)).toBeUndefined();
  });

  it("reconciles superseded done, stopped, and failed replies identically", () => {
    // Stored lines carry no seq on the wire: only their place says which came later.
    const reply = (id: string, status: "done" | "stopped" | "failed") => stored(id, "assistant", id, { status, reply_to: "u1" });
    for (const earlier of ["done", "stopped", "failed"] as const) {
      const old = reply("a1", earlier);
      const live = withLine({ id: "c", lines: [user, old] }, reply("a2", "done"));
      expect(live?.lines.map((line) => line.id)).toEqual(["u1", "a2"]);
      // A read keeps a done reply's predecessor out the same way.
      expect(reconcileLines([user, old, reply("a2", "done")]).map((line) => line.id)).toEqual(["u1", "a2"]);
      for (const after of ["stopped", "failed"] as const) {
        const kept = withLine({ id: "c", lines: [user, old] }, reply("a2", after));
        expect(kept?.lines.map((line) => line.id)).toEqual(["u1", "a1", "a2"]);
      }
    }
    // An absent status is done, a pending reply replaces nothing, and another user line's reply stays.
    const bare = stored("a1", "assistant", "a1", { reply_to: "u1" });
    expect(reconcileLines([user, bare, stored("a2", "assistant", "a2", { reply_to: "u1" })]).map((line) => line.id)).toEqual(["u1", "a2"]);
    expect(reconcileLines([user, reply("a1", "done"), { ...pending, reply_to: "u1" }]).map((line) => line.id)).toEqual(["u1", "a1", "r1"]);
    const other = stored("b1", "assistant", "b1", { status: "done", reply_to: "u2" });
    const lines = [user, other, reply("a2", "done")];
    expect(reconcileLines(lines)).toBe(lines);
    // Replacing the pending reply in place with a done one drops the earlier reply before it.
    const streaming: Chat = { id: "c", lines: [user, reply("a1", "done"), pending] };
    expect(withLine(streaming, stored("r1", "assistant", "New", { status: "done", reply_to: "u1" }))?.lines.map((line) => line.id)).toEqual(["u1", "r1"]);
    // A read that the page holds a pending reply over is reconciled too.
    expect(keepPending({ id: "c", lines: [user, reply("a1", "failed"), reply("a2", "done")] }, undefined).lines.map((line) => line.id)).toEqual(["u1", "a2"]);
  });

  it("a stored line for the hold's line clears the hold", () => {
    const hold = {
      id: "01990000-0000-7000-8000-0000000000e1",
      line_id: "r1",
      action: "change open_task",
      can_allow_for_chat: false,
      calls: [{ call_id: "c1", tool_name: "open_task", action: "change open_task", preview: "open_task()", untrusted_origin: false }],
    };
    const held: Chat = { id: "c", lines: [user, pending], hold };
    const cleared = withLine(held, storedReply("r1"));
    expect(cleared?.lines).toEqual([user, storedReply("r1")]);
    expect(cleared !== undefined && "hold" in cleared).toBe(false);
    const other = withLine(held, stored("u9", "user", "And then?"));
    expect(other?.hold).toBe(hold);
  });

  it("adds a switch notice once", () => {
    const chat: Chat = { id: "c", lines: [user] };
    const once = withNotice(chat, notice);
    expect(once?.notices).toEqual([notice]);
    expect(withNotice(once, notice)).toBe(once);
    expect(withNotice(once, { ...notice, failed_model: "claude-y", next_model: "llama" })?.notices).toHaveLength(2);
    expect(withNotice(undefined, notice)).toBeUndefined();
  });

  it("keeps the newest event id and resumes only a reply the page holds half of", () => {
    expect(newestEventId("a", "b")).toBe("b");
    expect(newestEventId("a", "")).toBe("a");
    expect(newestEventId(undefined, "")).toBeUndefined();
    expect(resumeAfter({ id: "c", lines: [user, pending] }, "e9")).toBe("e9");
    expect(resumeAfter({ id: "c", lines: [user] }, "e9")).toBeUndefined();
    expect(resumeAfter(undefined, "e9")).toBeUndefined();
    expect(streamUrl("c", undefined)).toBe("/api/chats/c/stream");
    expect(streamUrl("a b", "x/y")).toBe("/api/chats/a%20b/stream?after=x%2Fy");
  });

  it("keeps a reply the page holds half of across a read, unless the read has it", () => {
    const held: Chat = { id: "c", lines: [user, pending] };
    expect(keepPending({ id: "c", lines: [user] }, held).lines).toEqual([user, pending]);
    const final = storedReply("r1");
    expect(keepPending({ id: "c", lines: [user, final] }, held).lines).toEqual([user, final]);
    const fresh: Chat = { id: "c", lines: [user] };
    expect(keepPending(fresh, undefined)).toBe(fresh);
    expect(keepPending(fresh, { id: "c", lines: [user] })).toBe(fresh);
  });

  it("says in plain words which model did not answer and which is tried next", () => {
    expect(noticeText(notice)).toBe("gpt-x didn't answer (rate limited), trying claude-y");
    expect(noticeText({ ...notice, next_model: "" })).toBe("gpt-x didn't answer (rate limited)");
    expect(
      attemptsText([
        { model: "gpt-x", reason: "rate limited" },
        { model: "claude-y", reason: "timed out" },
      ]),
    ).toBe("Tried gpt-x (rate limited), then claude-y (timed out).");
    expect(attemptsText([])).toBe("");
    expect(attemptsText(undefined)).toBe("");
  });

  it("UPM-502 never writes an empty model in the tried line", () => {
    expect(attemptsText([{ model: "", reason: "no usable model yet" }])).toBe("No usable model yet.");
    expect(
      attemptsText([{ model: "", reason: "no usable model yet: add a provider and enable a model" }]),
    ).toBe("No usable model yet: add a provider and enable a model.");
    expect(attemptsText([{ model: "a", reason: "x" }, { model: "", reason: "y" }])).toBe("Tried a (x).");
    expect(attemptsText([{ model: "a", reason: "x" }, { model: "b", reason: "y" }])).toBe("Tried a (x), then b (y).");
  });
});

describe("UPM-356 the day a spend limit resets", () => {
  beforeAll(() => {
    vi.stubEnv("TZ", "America/Los_Angeles");
  });
  afterAll(() => {
    vi.unstubAllEnvs();
  });

  it("reads resets_on as a calendar day, never shifted by the browser's time zone", () => {
    // The browser is behind UTC, so UTC midnight of January 1 is still December 31 here.
    expect(new Date(Date.UTC(2027, 0, 1)).getDate()).toBe(31);
    expect(resetText("2027-01-01")).toBe("It resets on January 1.");
    expect(resetText("2027-02-01")).toBe("It resets on February 1.");
  });
});

type Call = { method: string; path: string; body: unknown };
type BrainChat = {
  id: string;
  at: number;
  lines: ChatLine[];
  hold?: unknown;
  can_edit?: boolean;
  allowances?: Array<{ tool: string; created_at: string }>;
};

/**
 * A brain that keeps two chats in memory. The first has only the person's line,
 * its reply is written on the stream. The second ends in a failed reply.
 */
function brain(
  options: {
    pendingMarker?: boolean;
    routesRefused?: boolean;
    listsRefused?: boolean;
    listsFail?: number;
    agents?: unknown[];
    accounts?: unknown[];
    // The answer to a hold decision; undefined answers 202.
    decide?: (path: string) => Response | Promise<Response> | undefined;
    // Awaited before a chat read answers, so a test can hold the read.
    readGate?: () => Promise<void> | undefined;
    // The person's monthly limits; without it the limits read answers 404.
    limits?: () => unknown;
  } = {},
) {
  const failedAt = Date.now() - 60_000;
  const chats: BrainChat[] = [
    { id: askedId, at: Date.now() - 10 * 60_000, lines: [stored("u1", "user", "Plan the offsite", options.pendingMarker ? { pending: true } : {})] },
    {
      id: failedChatId,
      at: failedAt,
      lines: [
        stored("u2", "user", "Summarize the prices"),
        stored("f1", "assistant", "No model could answer.", {
          status: "failed",
          reply_to: "u2",
          model: null,
          attempts: [
            { model: "gpt-x", reason: "rate limited" },
            { model: "claude-y", reason: "timed out" },
          ],
        }),
      ],
    },
  ];
  const calls: Call[] = [];
  const headers: Array<{ path: string; headers: HeadersInit | undefined }> = [];
  const fetcher = vi.fn<typeof fetch>(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    const body: unknown = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
    calls.push({ method, path, body });
    headers.push({ path, headers: init?.headers });
    if (path === "/api/passkeys/step-up/options" && method === "POST") return Response.json({ publicKey: { challenge: "c" } });
    if (path === "/api/passkeys/step-up/finish" && method === "POST") return Response.json({});
    if (method === "GET" && (path === "/api/approvals" || path.startsWith("/api/notifications"))) {
      return Response.json([]);
    }
    if (path === "/api/session" && method === "GET") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
    if (path === "/api/tasks" && method === "GET") return Response.json([]);
    if (path === "/api/usage/limits" && options.limits) return Response.json(options.limits());
    if (options.listsFail && method === "GET" && ["/api/gateway/routes", "/api/agents", "/api/providers"].includes(path)) {
      return Response.json({ error: "down" }, { status: options.listsFail });
    }
    if (path === "/api/gateway/routes" && method === "GET") {
      if (options.routesRefused) return Response.json({ error: "forbidden" }, { status: 403 });
      return Response.json(sampleRoutes.map(({ scope: _scope, ...route }) => route));
    }
    if ((path === "/api/agents" || path === "/api/providers") && method === "GET") {
      if (options.listsRefused) return Response.json({ error: "forbidden" }, { status: 403 });
      return Response.json(path === "/api/agents" ? (options.agents ?? []) : (options.accounts ?? []));
    }
    if (path === "/api/chats" && method === "GET") {
      return Response.json(
        chats.map((chat) => ({
          id: chat.id,
          title: chat.lines[0]?.body ?? "New chat",
          preview: chat.lines.at(-1)?.body ?? "",
          last_activity: new Date(chat.at).toISOString(),
        })),
      );
    }
    const match = /^\/api\/chats\/([^/]+)$/.exec(path);
    const chat = match ? chats.find((item) => item.id === match[1]) : undefined;
    if (chat && method === "GET") {
      await options.readGate?.();
      return Response.json({
        id: chat.id,
        lines: chat.lines,
        hold: chat.hold ?? null,
        ...(chat.can_edit === undefined ? {} : { can_edit: chat.can_edit }),
      });
    }
    if (chat && method === "POST") return new Response(null, { status: 202 });
    const allowed = /^\/api\/chats\/([^/]+)\/allowances(?:\/([^/]+))?$/.exec(path);
    const allowedIn = allowed ? chats.find((item) => item.id === allowed[1]) : undefined;
    if (allowed && allowedIn && method === "GET" && allowed[2] === undefined) return Response.json(allowedIn.allowances ?? []);
    if (allowed && allowedIn && method === "DELETE" && allowed[2] !== undefined) {
      const tool = decodeURIComponent(allowed[2]);
      if (!allowedIn.allowances?.some((item) => item.tool === tool)) return Response.json({ error: "no such allowance" }, { status: 404 });
      allowedIn.allowances = allowedIn.allowances.filter((item) => item.tool !== tool);
      return new Response(null, { status: 204 });
    }
    if (/^\/api\/chats\/[^/]+\/lines\/[^/]+\/retry$/.test(path) && method === "POST") {
      return new Response(null, { status: 202 });
    }
    if (/^\/api\/chats\/[^/]+\/holds\/[^/]+\/(approve|deny)$/.test(path) && method === "POST") {
      return (await options.decide?.(path)) ?? new Response(null, { status: 202 });
    }
    if (/^\/api\/chats\/[^/]+\/stop$/.test(path) && method === "POST") return new Response(null, { status: 202 });
    return shellRead(String(input)) ?? new Response(null, { status: 404 });
  });
  return { fetcher, calls, chats, headers };
}

/** The EventSource the chat stream opens, with the events a test sends. */
class FakeEventSource {
  static instances: FakeEventSource[] = [];
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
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

  emit(type: string, data: unknown, id = "") {
    if (type === "open") this.readyState = FakeEventSource.OPEN;
    const text = typeof data === "string" ? data : JSON.stringify(data);
    for (const listener of this.listeners.get(type) ?? []) {
      listener(new MessageEvent(type, { data: text, lastEventId: id }));
    }
  }
}

function renderChat() {
  const history = createMemoryHistory({ initialEntries: ["/chat"] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
    </AppProviders>,
  );
  return history;
}

function log() {
  return screen.getByRole("log", { name: "Messages" });
}

/** The shell's messages (.upmo-toaster); "empty" means it has no children. */
function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(within(toaster()).getByText(text)).toBeTruthy());
}

const threadReads = (calls: Call[], id: string) =>
  calls.filter((call) => call.method === "GET" && call.path === `/api/chats/${id}`).length;

// Real time: a few polling intervals (300 ms each) go by.
const pause = (ms: number) => act(async () => new Promise<void>((resolve) => setTimeout(resolve, ms)));

// The stream opens once the thread has loaded.
async function openStream() {
  await within(await screen.findByRole("log", { name: "Messages" })).findByText(/Plan the offsite|Summarize the prices/);
  await waitFor(() => {
    expect(FakeEventSource.instances.length).toBeGreaterThan(0);
  });
  const source = FakeEventSource.instances[0];
  act(() => {
    source.emit("open", "");
  });
  return source;
}

describe("chat stream page", () => {
  beforeEach(() => {
    localStorage.clear();
    FakeEventSource.instances.length = 0;
    vi.stubGlobal("EventSource", FakeEventSource);
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it("UPM-251 shows Thinking from the pending marker right after a reload", async () => {
    const { fetcher } = brain({ pendingMarker: true });
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    expect(await within(log()).findByText("Thinking")).toBeTruthy();
    expect(log().getAttribute("aria-busy")).toBe("true");
  });

  it("UPM-251 shows no Thinking for a stored user line without the marker", async () => {
    const { fetcher } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    expect(await within(log()).findByText("Plan the offsite")).toBeTruthy();
    expect(within(log()).queryByText("Thinking")).toBeNull();
  });

  it("UPM-317 replaces partial text with stored reply details once", async () => {
    const { fetcher, calls, chats } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const source = await openStream();
    const sourceId = "01990000-0000-7000-8000-0000000000ab";
    const citation = { id: sourceId + ":2:0", source_id: sourceId, revision: 2, seq: 0, title: "Price list" };
    const marker = `[${citation.id}]`;
    const turn = {
      seq: 2, role: "tool" as const, tool_name: "list_tasks", action: "read list_tasks (limit=2)",
      preview: "read list_tasks(limit=2)", output: "Two tasks", output_hidden: false,
      offloaded: false, is_error: false, reason: "", tainted: false,
    };
    const details = { turns: [turn], citations: [citation] };
    const question = stored("u3", "user", "Check " + marker, details);
    const box = await screen.findByRole("textbox", { name: "Message" });
    chats[0].lines.push(question);
    fireEvent.change(box, { target: { value: question.body } });
    fireEvent.keyDown(box, { key: "Enter" });
    await within(log()).findByText(question.body);
    expect(calls.some((call) => call.method === "POST" && call.path === `/api/chats/${askedId}`)).toBe(true);
    act(() => source.emit("delta", { line_id: "r1", seq: 1, body: marker }, "e1"));
    await within(log()).findByText(marker);
    expect(log().querySelector(".chat-tool-row, a, ol")).toBeNull();
    const reads = threadReads(calls, askedId);
    const reply = stored("r1", "assistant", "Checked " + marker, { ...details, reply_to: "u3", status: "done" });
    act(() => {
      source.emit("line", reply, "e2");
      source.emit("line", reply, "e2");
    });
    await within(log()).findByRole("link", { name: "[1]" });
    await waitFor(() => {
      const thread = log().closest<HTMLElement>(".upmo-chat-thread")!;
      expect(within(thread).getByRole("status").textContent).toBe("Checked [1]");
    });
    expect(threadReads(calls, askedId)).toBe(reads);
    expect(log().querySelectorAll(".chat-tool-row")).toHaveLength(1);
    expect(within(log()).getAllByRole("link", { name: "[1]" })).toHaveLength(1);
    expect(within(log()).getAllByRole("heading", { name: "Sources" })).toHaveLength(1);
    expect(log().querySelectorAll("ol")).toHaveLength(1);
    fireEvent.click(within(log()).getByRole("button", { name: /List/ }));
    expect(within(log()).getByText("Two tasks")).toBeTruthy();

    chats[0].lines.push(
      { ...reply, turns: [{ ...turn, output_hidden: true }] },
      stored("s1", "assistant", "", { status: "stopped", turns: [turn] }),
      stored("f1", "assistant", "No model could answer. " + marker, {
        ...details, status: "failed", attempts: [{ model: "gpt-x", reason: "rate limited" }],
      }),
    );
    act(() => source.emit("open", ""));
    await within(log()).findByText("Output hidden");
    expect(log().textContent).not.toContain("Two tasks");
    const stopped = within(log()).getByText("Reply stopped.").closest(".upmo-chat-msg--assistant")!;
    expect(stopped.querySelectorAll(".chat-tool-row")).toHaveLength(1);
    const alert = within(log()).getByRole("alert");
    expect(alert.textContent).toContain("No model could answer. [1]");
    expect(within(alert).getByRole("link", { name: "[1]" }).getAttribute("href")).toBe("#chat-source-f1-1");
    const failed = alert.closest<HTMLElement>(".upmo-chat-msg--assistant")!;
    expect(failed.querySelectorAll(".chat-tool-row")).toHaveLength(1);
    expect(failed.textContent).toContain("Tried gpt-x (rate limited).");
    expect(within(failed).getByRole("heading", { name: "Sources" })).toBeTruthy();
    expect(failed.querySelector("#chat-source-f1-1")?.textContent).toBe("Price list · Revision 2 · Chunk 0");
  });

  it("grows the reply as deltas arrive, then shows the stored line in its place", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const source = await openStream();
    expect(source.url).toBe(`/api/chats/${askedId}/stream`);
    expect(source.withCredentials).toBe(true);

    act(() => {
      source.emit("delta", { line_id: "r1", seq: 1, body: "Hel" }, "e1");
    });
    expect(await within(log()).findByText("Hel")).toBeTruthy();
    act(() => {
      source.emit("delta", { line_id: "r1", seq: 2, body: "lo there" }, "e2");
    });
    expect(await within(log()).findByText("Hello there")).toBeTruthy();
    expect(log().querySelectorAll(".upmo-chat-msg--assistant")).toHaveLength(1);
    expect(log().getAttribute("aria-busy")).toBe("true");
    // While the stream is open a pending reply is not polled for.
    await pause(200);
    const quiet = threadReads(calls, askedId);
    await pause(1_000);
    expect(threadReads(calls, askedId)).toBe(quiet);

    // A replayed piece changes nothing.
    act(() => {
      source.emit("delta", { line_id: "r1", seq: 2, body: "lo there" }, "e2");
    });
    await act(async () => {});
    expect(within(log()).getByText("Hello there")).toBeTruthy();

    act(() => {
      source.emit("line", stored("r1", "assistant", "Hello there, friend.", { status: "done", reply_to: "u1", tokens: 12 }), "e3");
    });
    expect(await within(log()).findByText("Hello there, friend.")).toBeTruthy();
    expect(within(log()).queryByText("Hello there")).toBeNull();
    expect(within(log()).getByText(/claude-y · 12 tokens/)).toBeTruthy();
    expect(log().querySelectorAll(".upmo-chat-msg--assistant")).toHaveLength(1);
    await waitFor(() => {
      expect(log().getAttribute("aria-busy")).toBe("false");
    });
    // The stream carried it: no poll of the thread beyond the first read and the open's read.
    expect(calls.filter((call) => call.path === `/api/chats/${askedId}` && call.method === "GET").length).toBeLessThanOrEqual(2);
  });

  it("says which model did not answer and which is tried next, until the reply is stored", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    renderChat();
    const source = await openStream();

    act(() => {
      source.emit("status", notice, "e1");
    });
    expect(await within(log()).findByText("gpt-x didn't answer (rate limited), trying claude-y")).toBeTruthy();

    act(() => {
      source.emit("line", stored("r1", "assistant", "Done.", { status: "done", reply_to: "u1" }), "e2");
    });
    await within(log()).findByText("Done.");
    expect(within(log()).queryByText(/didn't answer/)).toBeNull();
  });

  it("sends the composer's route with a line and waits for the reply on the stream", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const source = await openStream();
    await choose("Model or route", "chat-stream", "Routes");

    const box = (await screen.findByRole("textbox", { name: "Message" })) as HTMLTextAreaElement;
    fireEvent.change(box, { target: { value: "And the venue?" } });
    fireEvent.keyDown(box, { key: "Enter" });

    await waitFor(() => {
      expect(calls).toContainEqual({ method: "POST", path: `/api/chats/${askedId}`, body: { body: "And the venue?", route: "chat-stream" } });
    });
    // The brain stored the line; the page shows the wait, and polls nothing while the stream is open.
    act(() => {
      source.emit("line", stored("u3", "user", "And the venue?"), "e1");
    });
    expect(await within(log()).findByText("Thinking")).toBeTruthy();
    await pause(400);
    const quiet = threadReads(calls, askedId);
    await pause(1_000);
    expect(threadReads(calls, askedId)).toBe(quiet);
    expect(screen.getByRole("button", { name: /Agent, route and model/ }).getAttribute("aria-label")).toContain("chat-stream");
  });

  it("offers Auto and the gateway's chat routes, and sends the chosen one", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    renderChat();
    await openStream();
    const pill = screen.getByRole("button", { name: /Agent, route and model:/ });
    fireEvent.click(pill);
    fireEvent.mouseEnter(await screen.findByRole("menuitem", { name: "Model or route", hidden: true }));
    const names = (await screen.findAllByRole("menuitemradio", { hidden: true })).map((item) => item.getAttribute("aria-label"));
    const routeNames = names.filter((name) => ["Auto", ...sampleRoutes.map((item) => item.name)].includes(name ?? ""));
    // Chat and stream routes only: the sample's embed and decide routes cannot answer.
    expect(routeNames).toEqual(["Auto", "chat", "chat-stream"]);
    expect(names).not.toContain("Fastest");
    expect(names).not.toContain("embed");
  });

  it("offers only Auto when the brain refuses the lists, and stays signed in", async () => {
    vi.stubGlobal("fetch", brain({ routesRefused: true, listsRefused: true }).fetcher);
    renderChat();
    await openStream();
    fireEvent.click(screen.getByRole("button", { name: /Agent, route and model:/ }));
    fireEvent.mouseEnter(await screen.findByRole("menuitem", { name: "Model or route", hidden: true }));
    const names = (await screen.findAllByRole("menuitemradio", { hidden: true })).map((item) => item.getAttribute("aria-label"));
    expect(names).toContain("Auto");
    expect(names).not.toContain("chat");
    expect(names).not.toContain("chat-stream");
  });

  it("shows a failed reply with the models tried, and retries on the route picked now", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const list = await screen.findByRole("navigation", { name: "Chat list" });
    fireEvent.click(await within(list).findByRole("button", { name: /Plan the offsite/ }));
    await within(log()).findByText("Plan the offsite");
    fireEvent.click(within(list).getByRole("button", { name: /Summarize the prices/ }));

    expect(await within(log()).findByText("No model could answer.")).toBeTruthy();
    expect(within(log()).getByText("Tried gpt-x (rate limited), then claude-y (timed out).")).toBeTruthy();
    // A reason in plain words is all it shows.
    expect(log().textContent).not.toMatch(/error|exception|status \d{3}/i);

    await choose("Model or route", "chat", "Routes");
    const retries = within(log()).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);

    await waitFor(() => {
      expect(calls).toContainEqual({
        method: "POST",
        path: `/api/chats/${failedChatId}/lines/f1/retry`,
        body: { route: "chat" },
      });
    });
    // The failed reply gives way to the wait.
    expect(await within(log()).findByText("Thinking")).toBeTruthy();
    expect(within(log()).queryByText("No model could answer.")).toBeNull();

    // The new reply arrives on the stream and the failure is gone.
    const source = FakeEventSource.instances.at(-1);
    expect(source?.url).toBe(`/api/chats/${failedChatId}/stream`);
    act(() => {
      source?.emit("open", "");
      source?.emit("line", stored("r2", "assistant", "Here are the prices.", { status: "done", reply_to: "u2" }), "e5");
    });
    expect(await within(log()).findByText("Here are the prices.")).toBeTruthy();
    // One Retry per reply, none under user lines (UPM-540).
    expect(within(log()).getAllByRole("button", { name: "Retry" })).toHaveLength(1);
  });

  it("shows a reply under way when the page is opened again, from the replayed deltas", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    renderChat();
    const source = await openStream();

    // The stream starts cursorless and replays the reply from its first piece.
    act(() => {
      source.emit("line", user, "e0");
      source.emit("delta", { line_id: "r1", seq: 1, body: "Half" }, "e1");
      source.emit("delta", { line_id: "r1", seq: 2, body: " way" }, "e2");
    });
    expect(await within(log()).findByText("Half way")).toBeTruthy();
    expect(within(log()).getAllByText("Plan the offsite")).toHaveLength(1);
  });

  it("polls for the reply after 30 s of silence and resumes after the newest event heard", async () => {
    vi.useFakeTimers();
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }
    const source = FakeEventSource.instances[0];
    expect(source).toBeTruthy();
    act(() => {
      source.emit("open", "");
      source.emit("delta", { line_id: "r1", seq: 1, body: "Half" }, "e1");
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    const reads = () => calls.filter((call) => call.method === "GET" && call.path === `/api/chats/${askedId}`).length;
    const streaming = reads();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(reads()).toBe(streaming);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_SILENCE_MS + 1_000);
    });
    expect(source.closed).toBe(1);
    // The pending reply is still awaited, so the thread is read every poll.
    const polling = reads();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });
    expect(reads()).toBeGreaterThan(polling);
    // The half reply stays on screen while it is polled for.
    expect(within(log()).getByText("Half")).toBeTruthy();

    // A minute of polling in all: the stream is tried again, after the newest event heard.
    expect(FakeEventSource.instances).toHaveLength(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(STREAM_RETRY_MS);
    });
    expect(FakeEventSource.instances).toHaveLength(2);
    expect(FakeEventSource.instances[1].url).toBe(`/api/chats/${askedId}/stream?after=e1`);
  });

  it("polls a chat whose stream has not opened yet, though the chat before it was streaming", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    // The first chat's stream is open.
    await openStream();
    const list = await screen.findByRole("navigation", { name: "Chat list" });
    fireEvent.click(within(list).getByRole("button", { name: /Summarize the prices/ }));
    await within(log()).findByText("No model could answer.");
    await waitFor(() => {
      expect(FakeEventSource.instances.length).toBeGreaterThan(1);
    });
    // The second chat's stream never opens; a retry there is awaited by polling.
    const retries = within(log()).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);
    expect(await within(log()).findByText("Thinking")).toBeTruthy();

    await pause(400);
    const before = threadReads(calls, failedChatId);
    await waitFor(() => {
      expect(threadReads(calls, failedChatId)).toBeGreaterThanOrEqual(before + 3);
    });
  });
});

describe("UPM-550 limits follow the replies", () => {
  beforeEach(() => {
    localStorage.clear();
    FakeEventSource.instances.length = 0;
    vi.stubGlobal("EventSource", FakeEventSource);
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  /** A brain whose person has a US$100.00 limit and has spent what month says, in whole dollars. */
  function spendingBrain(options: Parameters<typeof brain>[0] = {}) {
    const month = { spent: 80, held: 0 };
    const own = () => ({
      limit_micro_usd: 100_000_000,
      workspace_limit_micro_usd: null,
      spent_micro_usd: month.spent * 1_000_000,
      held_micro_usd: month.held * 1_000_000,
      workspace_band: "none",
    });
    const made = brain({ ...options, limits: () => ({ period_start: "2026-12-01", own: own() }) });
    vi.stubGlobal("fetch", made.fetcher);
    const reads = (path: string) => made.calls.filter((call) => call.method === "GET" && call.path === path).length;
    return { ...made, month, reads };
  }

  const used = (percent: number) => screen.findByText(`${percent}% of your monthly limit used`);

  it("UPM-550 4.d a send, its first words and its stored reply each read the limits again", async () => {
    const { month, chats, calls, reads } = spendingBrain();
    renderChat();
    const source = await openStream();
    expect(await used(80)).toBeTruthy();

    month.held = 5;
    await sendLine("And the venue?");
    await waitFor(() => expect(sentTo(calls, `/api/chats/${askedId}`)).toHaveLength(1));
    expect(await screen.findByText("US$5.00 is held for calls in progress")).toBeTruthy();
    expect(await used(85)).toBeTruthy();

    month.held = 4;
    act(() => {
      source.emit("delta", { line_id: "r1", seq: 1, body: "Hel" }, "e1");
    });
    expect(await screen.findByText("US$4.00 is held for calls in progress")).toBeTruthy();

    month.held = 0;
    month.spent = 90;
    const lists = reads("/api/chats");
    const reply = stored("r1", "assistant", "Hello there.", { status: "done", reply_to: "u1" });
    chats[0].lines = [...chats[0].lines, reply];
    act(() => {
      source.emit("line", reply, "e2");
    });
    expect(await used(90)).toBeTruthy();
    expect(screen.queryByText(/is held for calls in progress/)).toBeNull();
    expect(reads("/api/chats")).toBeGreaterThan(lists);

    // The same line read again is not a new reply.
    await pause(100);
    const after = reads("/api/usage/limits");
    const threads = threadReads(calls, askedId);
    act(() => {
      source.emit("line", reply, "e3");
      source.emit("end", {}, "e4");
    });
    await waitFor(() => expect(threadReads(calls, askedId)).toBeGreaterThan(threads));
    await pause(100);
    expect(reads("/api/usage/limits")).toBe(after);
  });

  it("UPM-550 4.d a reply found by polling after a reload reads the chat list and the limits again", async () => {
    const { month, chats, reads } = spendingBrain({ pendingMarker: true });
    renderChat();
    // The stream never opens, so the page polls for the reply it found owed.
    expect(await within(await screen.findByRole("log", { name: "Messages" })).findByText("Thinking")).toBeTruthy();
    expect(await used(80)).toBeTruthy();
    const lists = reads("/api/chats");

    month.spent = 90;
    chats[0].lines = [user, stored("r1", "assistant", "Hello there.", { status: "done", reply_to: "u1" })];
    expect(await within(log()).findByText("Hello there.")).toBeTruthy();
    expect(await used(90)).toBeTruthy();
    expect(reads("/api/chats")).toBeGreaterThan(lists);
  });

  it("UPM-550 4.d a retry reads the limits when it is accepted and when polling finds its reply", async () => {
    const { month, chats, reads } = spendingBrain();
    renderChat();
    const list = await screen.findByRole("navigation", { name: "Chat list" });
    fireEvent.click(await within(list).findByRole("button", { name: /Summarize the prices/ }));
    expect(await within(log()).findByText("No model could answer.")).toBeTruthy();
    expect(await used(80)).toBeTruthy();

    month.held = 5;
    fireEvent.click(within(log()).getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("US$5.00 is held for calls in progress")).toBeTruthy();

    month.held = 0;
    month.spent = 90;
    const lists = reads("/api/chats");
    chats[1].lines = [stored("u2", "user", "Summarize the prices"), stored("r2", "assistant", "Here they are.", { status: "done", reply_to: "u2" })];
    expect(await within(log()).findByText("Here they are.")).toBeTruthy();
    expect(await used(90)).toBeTruthy();
    await waitFor(() => expect(reads("/api/chats")).toBeGreaterThan(lists));
  });

  it("UPM-550 4.d a send completed by polling reads the chat list and limits again", async () => {
    const { month, chats, calls, reads } = spendingBrain();
    renderChat();
    expect(await used(80)).toBeTruthy();

    // The stream stays closed, so the page polls after sending.
    month.held = 5;
    await sendLine("And the venue?");
    await waitFor(() => expect(sentTo(calls, `/api/chats/${askedId}`)).toHaveLength(1));
    expect(await screen.findByText("US$5.00 is held for calls in progress")).toBeTruthy();

    month.held = 0;
    month.spent = 90;
    const lists = reads("/api/chats");
    const limitsBefore = reads("/api/usage/limits");
    chats[0].lines = [...chats[0].lines, stored("r1", "assistant", "By polling.", { status: "done", reply_to: "u1" })];
    expect(await within(log()).findByText("By polling.")).toBeTruthy();
    expect(await used(90)).toBeTruthy();
    expect(screen.queryByText(/is held for calls in progress/)).toBeNull();
    expect(reads("/api/usage/limits")).toBeGreaterThan(limitsBefore);
    await waitFor(() => expect(reads("/api/chats")).toBeGreaterThan(lists));
  });

  it("UPM-550 4.d leaving chat while a reply is pending and returning after it lands refreshes limits and the chat list", async () => {
    const { month, chats, calls, reads } = spendingBrain();
    const history = renderChat();
    await openStream();
    expect(await used(80)).toBeTruthy();

    month.held = 5;
    await sendLine("And the venue?");
    await waitFor(() => expect(sentTo(calls, `/api/chats/${askedId}`)).toHaveLength(1));
    expect(await screen.findByText("US$5.00 is held for calls in progress")).toBeTruthy();

    // Leave Chat while the reply is pending, then complete it before returning.
    history.push("/usage");
    await waitFor(() => expect(screen.queryByRole("log", { name: "Messages" })).toBeNull());
    month.held = 0;
    month.spent = 90;
    chats[0].lines = [...chats[0].lines, stored("r1", "assistant", "Landed while away.", { status: "done", reply_to: "u1" })];
    const lists = reads("/api/chats");
    const limitsBefore = reads("/api/usage/limits");

    history.push("/chat");
    await openStream();
    expect(await within(await screen.findByRole("log", { name: "Messages" })).findByText("Landed while away.")).toBeTruthy();
    expect(await used(90)).toBeTruthy();
    expect(screen.queryByText(/is held for calls in progress/)).toBeNull();
    expect(reads("/api/usage/limits")).toBeGreaterThan(limitsBefore);
    await waitFor(() => expect(reads("/api/chats")).toBeGreaterThan(lists));
  });

  it("UPM-550 4.d a failed limits read leaves the thread and Send working under one notice", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    expect(await screen.findAllByText("Monthly limit status is unavailable.")).toHaveLength(1);
    expect(screen.queryByText(/monthly limit used|limit reached/i)).toBeNull();
    await sendLine("And the venue?");
    await waitFor(() => expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "And the venue?" }]));
  });

  it("UPM-550 2.c reads the pinned model's price from the brain, and none for Auto or a route", async () => {
    const { calls } = spendingBrain(pickLists);
    const priced = () => calls.filter((call) => call.path.includes("/pricing")).map((call) => call.path);
    renderChat();
    await openStream();
    await choose("Model or route", "chat", "Routes");
    await choose("Model or route", "Auto");
    await choose("Agent", "Writer");
    expect(priced()).toEqual([]);
    await choose("Model or route", "gpt-x");
    await waitFor(() => expect(priced()).toEqual(["/api/providers/acc-own/pricing?model=gpt-x"]));
  });
});

// A model is picked inside its provider's section, so one name under two providers is not ambiguous.
async function choose(group: string, option: string, provider?: string) {
  const pill = screen.getByRole("button", { name: /Agent, route and model:/ });
  if (pill.getAttribute("aria-expanded") !== "true") fireEvent.click(pill);
  const groupItem = await screen.findByRole("menuitem", { name: group, hidden: true });
  fireEvent.mouseEnter(groupItem);
  const scope = provider ? within(await screen.findByRole("group", { name: provider, hidden: true })) : screen;
  fireEvent.click(await scope.findByRole("menuitemradio", { name: option, hidden: true }));
}

const account = (id: string, provider: string, models: string[], visibility: "private" | "everyone" = "private") => ({
  id,
  provider,
  name: `${provider} account`,
  adapter: "openai_compat",
  plan_kind: "metered",
  status: "Connected",
  models,
  usable: true,
  usable_models: models,
  visibility,
  team_ids: [] as string[],
  team_names: [] as string[],
  can_manage: visibility === "private",
  can_use: true,
  is_owner: true,
});

const agentRow = (id: string, name: string, extra: Record<string, unknown> = {}) => ({
  id,
  name,
  description: `${name} agent`,
  prompt_overlay: "",
  route: "",
  model_provider: "",
  model_id: "",
  enabled: true,
  usable: true,
  visibility: "private" as const,
  team_ids: [] as string[],
  team_names: [] as string[],
  can_use: true,
  can_manage: true,
  ...extra,
});

const pickLists = {
  agents: [
    agentRow("a1", "Research"),
    agentRow("a2", "Writer", { route: "chat", model_provider: "anthropic", model_id: "claude-y" }),
    agentRow("a3", "Retired", { enabled: false }),
    agentRow("a4", "Router", { route: "chat-stream" }),
  ],
  accounts: [account("acc-own", "openai", ["gpt-x"]), account("acc-house", "anthropic", ["claude-y"], "everyone")],
};

const pillLabel = () => screen.getByRole("button", { name: /Agent, route and model:/ }).getAttribute("aria-label");

async function groupNames(group: string) {
  const pill = screen.getByRole("button", { name: /Agent, route and model:/ });
  if (pill.getAttribute("aria-expanded") !== "true") fireEvent.click(pill);
  fireEvent.mouseEnter(await screen.findByRole("menuitem", { name: group, hidden: true }));
  return (await screen.findAllByRole("menuitemradio", { hidden: true })).map((item) => item.getAttribute("aria-label"));
}

// The section headings of the open menu and the options under each, "" for options with no heading.
async function sections(group: string) {
  await groupNames(group);
  const menu = screen.getByLabelText(`Filter ${group}`).closest("[role=menu], [data-menu-dropdown]") ?? document.body;
  const out: Record<string, string[]> = { "": [] };
  for (const el of menu.querySelectorAll("[role=group], [role=menuitemradio]")) {
    if (el.getAttribute("role") === "group") {
      const name = el.getAttribute("aria-labelledby") ? document.getElementById(el.getAttribute("aria-labelledby") ?? "")?.textContent ?? "" : "";
      out[name] = [...el.querySelectorAll("[role=menuitemradio]")].map((item) => item.getAttribute("aria-label") ?? "");
    } else if (!el.closest("[role=group]")) {
      out[""].push(el.getAttribute("aria-label") ?? "");
    }
  }
  return out;
}

async function sendLine(text: string) {
  const box = (await screen.findByRole("textbox", { name: "Message" })) as HTMLTextAreaElement;
  fireEvent.change(box, { target: { value: text } });
  fireEvent.keyDown(box, { key: "Enter" });
}

const sentTo = (calls: Call[], path: string) => calls.filter((call) => call.method === "POST" && call.path === path).map((call) => call.body);

describe("chat composer picks", () => {
  beforeEach(() => {
    localStorage.clear();
    FakeEventSource.instances.length = 0;
    vi.stubGlobal("EventSource", FakeEventSource);
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("sends the picked agent and a route target as the route alone", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await choose("Agent", "Research");
    await choose("Model or route", "chat-stream", "Routes");

    await sendLine("And the venue?");
    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "And the venue?", agent_id: "a1", route: "chat-stream" }]);
    });
  });

  it("replaces a picked route with a picked model and sends the pin alone", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await choose("Agent", "Research");
    await choose("Model or route", "chat-stream", "Routes");
    // The list holds one value: the model takes the route's place.
    await choose("Model or route", "gpt-x");

    await sendLine("And the date?");
    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([
        { body: "And the date?", agent_id: "a1", pin: { account_id: "acc-own", model: "gpt-x" } },
      ]);
    });
  });

  it("sends nothing for Auto", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await choose("Model or route", "gpt-x");
    await choose("Model or route", "Auto");

    await sendLine("Just ask");

    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "Just ask" }]);
    });
  });

  it("offers enabled agents only, and models with the provider and own accounts first, then routes", async () => {
    vi.stubGlobal("fetch", brain(pickLists).fetcher);
    renderChat();
    await openStream();

    await waitFor(async () => {
      expect(await groupNames("Agent")).toEqual(["Auto", "Research", "Writer", "Router"]);
    });
    expect(await groupNames("Model or route")).toEqual(["Auto", "gpt-x", "claude-y", "chat", "chat-stream"]);
  });

  it("lists models under their provider and routes under Routes, with Auto on top and outside any section", async () => {
    vi.stubGlobal("fetch", brain(pickLists).fetcher);
    renderChat();
    await openStream();

    await waitFor(async () => {
      expect(await sections("Model or route")).toEqual({
        "": ["Auto"],
        openai: ["gpt-x"],
        anthropic: ["claude-y"],
        Routes: ["chat", "chat-stream"],
      });
    });
  });

  it("keeps a provider's models in one section when its accounts are not listed together", async () => {
    const accounts = [
      account("acc-1", "openai", ["gpt-x"]),
      account("acc-2", "anthropic", ["claude-y"]),
      account("acc-3", "openai", ["gpt-z"], "everyone"),
    ];
    vi.stubGlobal("fetch", brain({ ...pickLists, accounts }).fetcher);
    renderChat();
    await openStream();

    await waitFor(async () => {
      expect(await sections("Model or route")).toEqual({
        "": ["Auto"],
        openai: ["gpt-x", "gpt-z"],
        anthropic: ["claude-y"],
        Routes: ["chat", "chat-stream"],
      });
    });
    expect(screen.getAllByRole("group", { name: "openai", hidden: true })).toHaveLength(1);
  });

  it("pins the model of the provider whose section it is picked in when two providers share a name", async () => {
    const accounts = [account("acc-a", "openai", ["shared"]), account("acc-b", "anthropic", ["shared"])];
    const { fetcher, calls } = brain({ ...pickLists, accounts });
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await choose("Model or route", "shared", "anthropic");

    await sendLine("Which one?");

    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "Which one?", pin: { account_id: "acc-b", model: "shared" } }]);
    });
  });

  it.each([
    ["Agent", "Research"],
    ["Model or route", "chat-stream"],
    ["Model or route", "gpt-x"],
  ])("filters %s by what is typed and keeps Auto", async (group, option) => {
    vi.stubGlobal("fetch", brain(pickLists).fetcher);
    renderChat();
    await openStream();
    await waitFor(async () => {
      expect(await groupNames(group)).toContain(option);
    });

    const filter = screen.getByLabelText(`Filter ${group}`);
    fireEvent.change(filter, { target: { value: option } });

    await waitFor(() => {
      expect(screen.queryAllByRole("menuitemradio", { hidden: true }).map((item) => item.getAttribute("aria-label"))).toEqual(["Auto", option]);
    });
  });

  it("names what Auto uses: the agent's model, else the agent's route, else plain Auto", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await waitFor(async () => {
      expect(await groupNames("Agent")).toContain("Router");
    });
    expect(pillLabel()).toBe("Agent, route and model: Auto · Auto");
    await choose("Agent", "Router");
    expect(pillLabel()).toBe("Agent, route and model: Router · Auto (chat-stream)");
    await choose("Agent", "Writer");
    // Writer has a route and a model: the model is what Auto names.
    expect(pillLabel()).toBe("Agent, route and model: Writer · Auto (anthropic/claude-y)");

    await sendLine("Draft it");
    // The agent's defaults are the brain's to apply: only the agent is named.
    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "Draft it", agent_id: "a2" }]);
    });
  });

  it("lets an explicit target beat the agent's, and sends only that target", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await choose("Agent", "Writer");
    await choose("Model or route", "gpt-x");
    await choose("Model or route", "chat-stream", "Routes");

    expect(pillLabel()).toBe("Agent, route and model: Writer · chat-stream");

    await sendLine("Draft it");
    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "Draft it", agent_id: "a2", route: "chat-stream" }]);
    });
  });

  it("retries on the picks made now, as one object", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const list = await screen.findByRole("navigation", { name: "Chat list" });
    fireEvent.click(await within(list).findByRole("button", { name: /Summarize the prices/ }));
    await within(log()).findByText("No model could answer.");
    await choose("Model or route", "chat", "Routes");
    await choose("Model or route", "gpt-x");
    await choose("Model or route", "chat-stream", "Routes");

    const retries = within(log()).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);

    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${failedChatId}/lines/f1/retry`)).toEqual([{ route: "chat-stream" }]);
    });
  });

  it("retries with an empty object when everything is Auto", async () => {
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const list = await screen.findByRole("navigation", { name: "Chat list" });
    fireEvent.click(await within(list).findByRole("button", { name: /Summarize the prices/ }));
    await within(log()).findByText("No model could answer.");

    const retries = within(log()).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);

    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${failedChatId}/lines/f1/retry`)).toEqual([{}]);
    });
  });

  it("remembers the picks in this browser", async () => {
    vi.stubGlobal("fetch", brain(pickLists).fetcher);
    renderChat();
    await openStream();
    await choose("Agent", "Research");
    await choose("Model or route", "gpt-x");
    cleanup();
    FakeEventSource.instances.length = 0;

    renderChat();
    await openStream();

    await waitFor(() => {
      expect(pillLabel()).toBe("Agent, route and model: Research · gpt-x");
    });
  });

  it("falls back to Auto for a remembered pick that no longer exists", async () => {
    localStorage.setItem(
      "upmo.chat.picks",
      JSON.stringify({ agent: "gone", target: "route:gone" }),
    );
    const { fetcher, calls } = brain(pickLists);
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await groupNames("Agent");

    expect(pillLabel()).toBe("Agent, route and model: Auto · Auto");
    await sendLine("Hello");
    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "Hello" }]);
    });
    expect(JSON.parse(localStorage.getItem("upmo.chat.picks") ?? "null")).toEqual({ agent: "auto", target: "auto" });
  });

  it.each([500, 401])("keeps the remembered picks in storage when the lists fail with %i", async (status) => {
    const kept = JSON.stringify({ agent: "a1", target: "route:chat" });
    localStorage.setItem("upmo.chat.picks", kept);
    const { fetcher, calls } = brain({ ...pickLists, listsFail: status });
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    await openStream();
    await waitFor(() => {
      expect(calls.filter((call) => ["/api/gateway/routes", "/api/agents", "/api/providers"].includes(call.path))).toHaveLength(3);
    });
    await pause(300);

    expect(localStorage.getItem("upmo.chat.picks")).toBe(kept);
    // Nothing can be checked, so nothing is sent for them.
    await sendLine("Hello");
    await waitFor(() => {
      expect(sentTo(calls, `/api/chats/${askedId}`)).toEqual([{ body: "Hello" }]);
    });
  });

  it("renders only Auto when there are no agents, routes or models", async () => {
    vi.stubGlobal("fetch", brain({ routesRefused: true }).fetcher);
    renderChat();
    await openStream();

    expect(await groupNames("Agent")).toEqual(["Auto"]);
    expect(await groupNames("Model or route")).toEqual(["Auto"]);
  });

  it("lists and revokes standing chat allowances", async () => {
    const { fetcher, calls, chats } = brain({
      // The brain stores the allowance when the approve asks for it.
      decide: (path) => {
        if (path === holdPath(holdB, "approve")) chats[0].allowances = [{ tool: "open_task", created_at: "2026-12-01T09:31:00Z" }];
        return undefined;
      },
    });
    chats[0].can_edit = true;
    chats[0].allowances = [{ tool: "open_task", created_at: "2026-12-01T09:30:00.123456789Z" }];
    chats[1].can_edit = false;
    chats[1].allowances = [{ tool: "save_memory", created_at: "2026-12-01T09:30:00Z" }];
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const source = await openStream();
    const allowedHere = () => screen.queryByRole("region", { name: "Allowed in this chat" });

    const section = await screen.findByRole("region", { name: "Allowed in this chat" });
    expect(within(section).getByText("open_task")).toBeTruthy();
    fireEvent.click(within(section).getByRole("button", { name: "Revoke" }));
    await toastSays("Tool permission removed.");
    await waitFor(() => {
      expect(allowedHere()).toBeNull();
    });
    expect(calls.filter((call) => call.method === "DELETE")).toEqual([
      { method: "DELETE", path: `/api/chats/${askedId}/allowances/open_task`, body: undefined },
    ]);

    // An approve that allows for this chat reads the allowances again.
    const card = await holdArrives(source, chats, wireHold(holdB));
    fireEvent.click(allowBox());
    chats[0].hold = null;
    fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
    const again = await screen.findByRole("region", { name: "Allowed in this chat" });
    expect(within(again).getByText("open_task")).toBeTruthy();
    expect(within(again).getByRole("button", { name: "Revoke" })).toBeTruthy();

    // A viewer sees what is allowed and has nothing to revoke it with.
    const list = await screen.findByRole("navigation", { name: "Chat list" });
    fireEvent.click(within(list).getByRole("button", { name: /Summarize the prices/ }));
    await within(log()).findByText("No model could answer.");
    const viewed = await screen.findByRole("region", { name: "Allowed in this chat" });
    expect(await within(viewed).findByText("save_memory")).toBeTruthy();
    expect(within(viewed).queryByRole("button", { name: "Revoke" })).toBeNull();
  });

  it("offers Revoke only once the chat read says the viewer can edit", async () => {
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const { fetcher, calls, chats } = brain({ readGate: () => gate });
    chats[0].can_edit = true;
    chats[0].allowances = [{ tool: "open_task", created_at: "2026-12-01T09:30:00Z" }];
    vi.stubGlobal("fetch", fetcher);
    renderChat();

    // The allowances answer while the chat read is still held.
    const section = await screen.findByRole("region", { name: "Allowed in this chat" });
    expect(within(section).getByText("open_task")).toBeTruthy();
    expect(threadReads(calls, askedId)).toBeGreaterThan(0);
    expect(within(section).queryByRole("button", { name: "Revoke" })).toBeNull();

    await act(async () => {
      release();
    });
    expect(await within(section).findByRole("button", { name: "Revoke" })).toBeTruthy();
    expect(calls.filter((call) => call.method === "DELETE")).toEqual([]);
  });

  it("retried done reply replaces old answer live without duplicate", async () => {
    const { fetcher, calls, chats } = brain();
    const asked = stored("u1", "user", "Plan the offsite");
    chats[0].lines = [asked, stored("a1", "assistant", "First answer", { status: "done", reply_to: "u1" })];
    vi.stubGlobal("fetch", fetcher);
    renderChat();
    const source = await openStream();
    expect(await within(log()).findByText("First answer")).toBeTruthy();

    const retries = within(log()).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);
    await waitFor(() => {
      expect(calls.some((call) => call.method === "POST" && call.path === `/api/chats/${askedId}/lines/a1/retry`)).toBe(true);
    });
    expect(await within(log()).findByText("Thinking")).toBeTruthy();
    expect(within(log()).queryByText("First answer")).toBeNull();
    expect(log().getAttribute("aria-busy")).toBe("true");

    act(() => {
      source.emit("delta", { line_id: "r2", seq: 1, body: "New" }, "e1");
    });
    expect(await within(log()).findByText("New")).toBeTruthy();
    expect(within(log()).queryByText("First answer")).toBeNull();

    const replaced = stored("r2", "assistant", "New answer", { status: "done", reply_to: "u1" });
    // The brain's read from now on, so a refresh shows the same thread.
    chats[0].lines = [asked, replaced];
    act(() => {
      source.emit("line", replaced, "e2");
    });
    expect(await within(log()).findByText("New answer")).toBeTruthy();
    expect(within(log()).queryByText("First answer")).toBeNull();
    expect(log().querySelectorAll(".upmo-chat-msg--assistant")).toHaveLength(1);
    await waitFor(() => {
      expect(log().getAttribute("aria-busy")).toBe("false");
    });
  });

  describe("UPM-471 hold card", () => {
    afterEach(() => {
      Reflect.deleteProperty(navigator, "credentials");
    });

    it("a hold event reads the chat and shows the card under the partial reply", async () => {
      const { fetcher, calls, chats } = brain();
      vi.stubGlobal("fetch", fetcher);
      renderChat();
      const source = await openStream();
      act(() => {
        source.emit("delta", { line_id: "r1", seq: 1, body: "Checking first" }, "e1");
      });
      expect(await within(log()).findByText("Checking first")).toBeTruthy();
      await pause(200);
      const before = threadReads(calls, askedId);

      const card = await holdArrives(source, chats, wireHold(holdA));
      expect(threadReads(calls, askedId)).toBe(before + 1);
      expect(within(log()).getByText("Checking first")).toBeTruthy();
      expect(within(log()).queryByText("Thinking")).toBeNull();
      expect(card.querySelector(".chat-hold-preview")?.textContent).toBe(holdPreview);
      expect(allowBox().checked).toBe(false);
      const said = await screen.findByText(`Approval needed: ${holdAction}`);
      expect(said.closest('[aria-live="polite"]')).not.toBeNull();
      expect(log().contains(said)).toBe(false);
      expect(screen.getByText("Approve or deny first")).toBeTruthy();
      fireEvent.change(screen.getByRole("textbox", { name: "Message" }), { target: { value: "And now?" } });
      expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBe("true");
      expect(screen.getByRole("button", { name: "Stop" })).toBeTruthy();
    });

    it("Stop shows for a held retried reply after a reload", async () => {
      const { fetcher, calls, chats } = brain();
      chats[0].lines = [
        stored("u1", "user", "Plan the offsite"),
        stored("a1", "assistant", "No model could answer.", { status: "failed", reply_to: "u1", model: null }),
      ];
      chats[0].hold = wireHold(holdA);
      vi.stubGlobal("fetch", fetcher);
      renderChat();
      await openStream();
      expect(await within(log()).findByRole("group", { name: holdAction })).toBeTruthy();
      expect(within(log()).queryByText("Thinking")).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "Stop" }));
      await waitFor(() => {
        expect(calls.filter((call) => call.method === "POST" && call.path === `/api/chats/${askedId}/stop`)).toHaveLength(1);
      });
    });

    it("shows each held call's action and whole preview as text", async () => {
      const { fetcher, chats } = brain();
      vi.stubGlobal("fetch", fetcher);
      renderChat();
      const source = await openStream();
      const multiline = 'Start a task that runs on its own after approval.\nAgent: "<b>Ada</b>"\nBudget: 2.00 USD';
      const fetchPreview = 'read web_fetch(url="https://example.com/brief")';
      const card = await holdArrives(
        source,
        chats,
        wireHold(holdA, {
          calls: [
            { call_id: "c1", tool_name: "open_task", op: "change", action: "change open_task", preview: multiline, untrusted_origin: false },
            { call_id: "c2", tool_name: "web_fetch", op: "read", action: "read web_fetch", preview: fetchPreview, untrusted_origin: true },
          ],
        }),
      );
      const rows = [...card.querySelectorAll(".chat-hold-call")];
      expect(rows).toHaveLength(2);
      expect(within(rows[0] as HTMLElement).getByText("change open_task")).toBeTruthy();
      expect(within(rows[1] as HTMLElement).getByText("read web_fetch")).toBeTruthy();
      expect([...card.querySelectorAll(".chat-hold-preview")].map((el) => el.textContent)).toEqual([multiline, fetchPreview]);
      expect(card.querySelector("b")).toBeNull();
      const warning = "This came from content the chat read. Check it before you approve.";
      expect(within(card).getAllByText(warning)).toHaveLength(1);
      expect(within(rows[1] as HTMLElement).getByText(warning)).toBeTruthy();
    });

    it("approve sends no body unless allow for this chat is ticked", async () => {
      const { fetcher, calls, chats, headers } = brain();
      vi.stubGlobal("fetch", fetcher);
      renderChat();
      const source = await openStream();

      let card = await holdArrives(source, chats, wireHold(holdA));
      chats[0].hold = null;
      fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
      await toastSays("Tool call approved.");
      await waitFor(() => {
        expect(within(log()).queryByRole("group", { name: holdAction })).toBeNull();
      });

      card = await holdArrives(source, chats, wireHold(holdB));
      expect(allowBox().checked).toBe(false);
      fireEvent.click(allowBox());
      chats[0].hold = null;
      fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
      await waitFor(() => {
        expect(within(log()).queryByRole("group", { name: holdAction })).toBeNull();
      });
      expect(holdPosts(calls)).toEqual([
        { method: "POST", path: holdPath(holdA, "approve"), body: undefined },
        { method: "POST", path: holdPath(holdB, "approve"), body: { allow_for_chat: true } },
      ]);
      expect(headers.find((sent) => sent.path === holdPath(holdA, "approve"))?.headers).toBeUndefined();
      expect(screen.queryByText("Approve or deny first")).toBeNull();

      card = await holdArrives(source, chats, wireHold(holdC, { can_allow_for_chat: false }));
      expect(within(card).queryByRole("checkbox")).toBeNull();
    });

    it("the passkey retry approves the hold that was clicked and leaves a newer hold alone", async () => {
      let approves = 0;
      let gate: Promise<void> | undefined;
      let release = () => {};
      const { fetcher, calls, chats } = brain({
        decide: (path) => {
          if (!path.endsWith("/approve")) return undefined;
          approves += 1;
          if (approves === 1) return Response.json({ error: "sign in again" }, { status: 403 });
          // Hold the read that follows A's 202, so the page shows what the clear left.
          gate = new Promise((resolve) => {
            release = resolve;
          });
          return undefined;
        },
        readGate: () => gate,
      });
      vi.stubGlobal("fetch", fetcher);
      let answer: (credential: unknown) => void = () => {};
      const get = stubPasskeyPrompt(
        () =>
          new Promise((resolve) => {
            answer = resolve;
          }),
      );
      renderChat();
      const source = await openStream();

      const card = await holdArrives(source, chats, wireHold(holdA));
      fireEvent.click(allowBox());
      fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
      await waitFor(() => {
        expect(get).toHaveBeenCalledTimes(1);
      });

      chats[0].hold = wireHold(holdB);
      act(() => {
        source.emit("hold", {});
      });
      await waitFor(() => {
        expect(allowBox().checked).toBe(false);
      });
      expect((within(log()).getByRole("button", { name: "Deny" }) as HTMLButtonElement).disabled).toBe(false);
      fireEvent.click(allowBox());
      expect(allowBox().checked).toBe(true);

      const reads = threadReads(calls, askedId);
      await act(async () => {
        answer({ toJSON: () => ({ id: "cred-1" }) });
      });
      await waitFor(() => {
        expect(holdPosts(calls)).toHaveLength(2);
      });
      await waitFor(() => {
        expect(threadReads(calls, askedId)).toBeGreaterThan(reads);
      });
      await pause(100);
      expect(within(log()).getByRole("group", { name: holdAction })).toBeTruthy();
      expect(allowBox().checked).toBe(true);
      await act(async () => {
        release();
      });
      await pause(300);
      expect(holdPosts(calls)).toEqual([
        { method: "POST", path: holdPath(holdA, "approve"), body: { allow_for_chat: true } },
        { method: "POST", path: holdPath(holdA, "approve"), body: { allow_for_chat: true } },
      ]);
      expect(calls.filter((call) => call.path.startsWith("/api/passkeys/step-up/")).map((call) => call.path)).toEqual([
        "/api/passkeys/step-up/options",
        "/api/passkeys/step-up/finish",
      ]);
      expect(within(log()).getByRole("group", { name: holdAction })).toBeTruthy();
      expect(allowBox().checked).toBe(true);
      expect(get).toHaveBeenCalledTimes(1);
    });

    it("UPM-532 8.h a canceled passkey prompt shows Nothing was changed and sends one approve", async () => {
      const { fetcher, calls, chats } = brain({
        decide: () => Response.json({ error: "sign in again" }, { status: 403 }),
      });
      vi.stubGlobal("fetch", fetcher);
      stubPasskeyPrompt(async () => {
        throw new DOMException("The operation either timed out or was not allowed.", "NotAllowedError");
      });
      renderChat();
      const source = await openStream();
      const card = await holdArrives(source, chats, wireHold(holdA));
      fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
      expect(await screen.findByText("Nothing was changed.")).toBeTruthy();
      await pause(300);
      expect(holdPosts(calls)).toEqual([{ method: "POST", path: holdPath(holdA, "approve"), body: undefined }]);
      expect(within(log()).getByRole("group", { name: holdAction })).toBeTruthy();
    });

    it("deny posts once with no body and no confirm", async () => {
      const { fetcher, calls, chats, headers } = brain();
      vi.stubGlobal("fetch", fetcher);
      renderChat();
      const source = await openStream();
      const card = await holdArrives(source, chats, wireHold(holdA));
      const reads = threadReads(calls, askedId);
      chats[0].hold = null;
      fireEvent.click(within(card).getByRole("button", { name: "Deny" }));
      expect(screen.queryByRole("dialog")).toBeNull();
      await toastSays("Tool call denied.");
      await waitFor(() => {
        expect(threadReads(calls, askedId)).toBeGreaterThan(reads);
      });
      await waitFor(() => {
        expect(within(log()).queryByRole("group", { name: holdAction })).toBeNull();
      });
      expect(holdPosts(calls)).toEqual([{ method: "POST", path: holdPath(holdA, "deny"), body: undefined }]);
      expect(headers.find((sent) => sent.path === holdPath(holdA, "deny"))?.headers).toBeUndefined();
      expect(screen.queryByRole("dialog")).toBeNull();
    });

    it.each([
      ["approve", 409, "that hold was already decided"],
      ["approve", 404, "no such hold"],
      ["deny", 409, "that hold was already decided"],
    ])("a stale hold shows the stale message and goes (%s %i)", async (button, status, error) => {
      const { fetcher, calls, chats } = brain({
        decide: () => {
          chats[0].hold = null;
          return Response.json({ error }, { status });
        },
      });
      vi.stubGlobal("fetch", fetcher);
      renderChat();
      const source = await openStream();
      const card = await holdArrives(source, chats, wireHold(holdA));
      const reads = threadReads(calls, askedId);
      fireEvent.click(within(card).getByRole("button", { name: button === "approve" ? "Approve" : "Deny" }));
      expect(await screen.findByText("This approval was already decided or has expired.")).toBeTruthy();
      await waitFor(() => {
        expect(threadReads(calls, askedId)).toBeGreaterThan(reads);
      });
      await waitFor(() => {
        expect(within(log()).queryByRole("group", { name: holdAction })).toBeNull();
      });
      expect(screen.getAllByText("This approval was already decided or has expired.")).toHaveLength(1);
      expect(toaster().children).toHaveLength(0);
    });
  });
});

const holdA = "01990000-0000-7000-8000-0000000000e1";
const holdB = "01990000-0000-7000-8000-0000000000e2";
const holdC = "01990000-0000-7000-8000-0000000000e3";
const holdLine = "01990000-0000-7000-8000-0000000000f1";
const holdAction = 'change open_task (goal="Plan the e2e hold")';
const holdPreview = 'change open_task(goal="Plan the e2e hold")';

/** A hold as GET /api/chats/{id} sends it. */
function wireHold(id: string, extra: Record<string, unknown> = {}) {
  return {
    id,
    line_id: holdLine,
    reason: "ask",
    action: holdAction,
    preview: holdPreview,
    untrusted_origin: false,
    can_allow_for_chat: true,
    calls: [
      { call_id: "call_hold_1", tool_name: "open_task", op: "change", action: holdAction, preview: holdPreview, untrusted_origin: false },
    ],
    ...extra,
  };
}

// The brain sends the hold from its next read on, and the stream says so.
async function holdArrives(source: FakeEventSource, chats: BrainChat[], hold: unknown) {
  chats[0].hold = hold;
  act(() => {
    source.emit("hold", {});
  });
  return within(log()).findByRole("group", { name: holdAction });
}

function allowBox() {
  return within(log()).getByRole("checkbox", { name: "Also allow these actions for this chat" }) as HTMLInputElement;
}

const holdPath = (id: string, decision: "approve" | "deny") => `/api/chats/${askedId}/holds/${id}/${decision}`;
const holdPosts = (calls: Call[]) => calls.filter((call) => call.path.includes("/holds/"));

/** The browser's passkey prompt, answered by answer. */
function stubPasskeyPrompt(answer: () => Promise<unknown>) {
  const get = vi.fn<() => Promise<unknown>>(answer);
  vi.stubGlobal("PublicKeyCredential", { parseRequestOptionsFromJSON: (value: unknown) => value });
  Object.defineProperty(navigator, "credentials", { configurable: true, value: { get } });
  return get;
}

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
