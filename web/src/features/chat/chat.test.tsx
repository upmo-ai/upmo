import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { BrainError, type ApiClient, type Chat, type ChatSummary, type ModelPricing, type UsageLimits } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { toChatLine } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import type { ChatAttempt, ChatLine, ChatTurn } from "./types";

// A reply that lands at once, so most tests do not wait for the stub's delay.
const quick = () => createStubApi({ replyDelayMs: 0 });

function renderChat(path = "/chat", client: ApiClient = quick()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

// jsdom does no layout, so give the scrolling log a height and a scroll
// position the thread can read and move.
function scrollable(log: HTMLElement) {
  const state = { top: 0 };
  Object.defineProperty(log, "scrollHeight", { configurable: true, get: () => 1000 });
  Object.defineProperty(log, "clientHeight", { configurable: true, get: () => 200 });
  Object.defineProperty(log, "scrollTop", {
    configurable: true,
    get: () => state.top,
    set: (value: number) => {
      state.top = value;
    },
  });
  return state;
}

function messageLog() {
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

// Lets a settled write reach the shell's messages.
const settle = () => act(async () => new Promise<void>((resolve) => setTimeout(resolve, 50)));

// The page loads with its route, so wait for it.
function findChatList() {
  return screen.findByRole("navigation", { name: "Chat list" });
}

async function type(text: string) {
  const box = (await screen.findByRole("textbox", { name: "Message" })) as HTMLTextAreaElement;
  fireEvent.change(box, { target: { value: text } });
  return box;
}

const replyTimeout = { timeout: 4000 };

const sourceId = "01990000-0000-7000-8000-0000000000ab";
const price = { id: sourceId + ":2:0", source_id: sourceId, revision: 2, seq: 0, title: "Price list" };
const marker = `[${price.id}]`;
const listTasks: ChatTurn = {
  seq: 2, role: "tool", tool_name: "list_tasks", action: "read list_tasks (limit=2)",
  preview: "read list_tasks(limit=2)", output: "Two tasks", output_hidden: false,
  offloaded: false, is_error: false, reason: "", tainted: false,
};

describe("Chat page", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("UPM-317 shows each result and blocked reason on its reply", async () => {
    const error = { ...listTasks, action: "read list_tasks (limit=5)", preview: "read list_tasks(limit=5)", output: "blocked: policy", is_error: true };
    const reused = {
      ...listTasks, role: "simulated" as const, tool_name: "open_task", action: 'change open_task (goal="Plan")',
      preview: 'change open_task(goal="Plan")', output: "planned",
    };
    const blocked = { ...error, role: "blocked" as const, output: "", reason: "policy", tainted: true };
    const hidden = {
      ...listTasks, tool_name: "search_memory", action: "ARG317", preview: "ARG317", output_hidden: true,
      output: "BODY317", reason: "WHY317",
    };
    const turns: ChatTurn[] = [
      listTasks, error, reused, blocked, { ...reused, is_error: true, output: "prior error" },
      { ...blocked, tool_name: "open_task", action: 'change open_task (goal="Bug")', preview: 'change open_task(goal="Bug")', reason: "Needed approval", tainted: false },
      { ...blocked, reason: "not allowed", tainted: false },
      { ...listTasks, offloaded: true, output: "Output stored separately" },
      { ...listTasks, output: "" }, hidden, { ...hidden, role: "simulated", offloaded: true },
      { ...hidden, role: "blocked", is_error: true, tainted: true },
    ];
    renderChat("/chat", await meterClient([{ turns: turns.map((turn, i) => ({ ...turn, seq: i + 2 })) }]));
    await screen.findByRole("button", { name: "Copy reply" });
    const rows = [...messageLog().querySelectorAll<HTMLElement>(".chat-tool-row")];
    const statuses = ["Done", "Error", "Reused", "Blocked", "Reused", "Blocked",
      "Blocked", "Done", "Done", "Done", "Reused", "Blocked"];
    const labels: Record<string, string> = { list_tasks: "TasksList", open_task: "TaskOpen", search_memory: "MemorySearch" };
    const details = ["limit=2", "limit=5", 'goal="Plan"', "limit=5", 'goal="Plan"', 'goal="Bug"', "limit=5", "limit=2", "limit=2", "", "", ""];
    expect(rows).toHaveLength(turns.length);
    const closed = rows.map((row, i) => {
      const turn = turns[i]!;
      const button = within(row).getByRole("button", { expanded: false });
      expect(button.textContent).toBe(labels[turn.tool_name]! + (turn.output_hidden ? "" : details[i]) + statuses[i]);
      const text = button.textContent +
        (turn.role === "blocked" ? turn.output_hidden ? "Reason hidden" : turn.reason : "") +
        (turn.tainted ? "This chat had read untrusted content" : "");
      expect(row.textContent).toBe(text);
      return text;
    });
    const buttons = rows.map((row) => within(row).getByRole("button"));
    expect(messageLog().textContent).not.toMatch(/Simulated|BODY317|ARG317|WHY317/);
    fireEvent.click(buttons[0]!);
    expect(rows[0]!.textContent).toBe(buttons[0]!.textContent + "read list_tasks(limit=2)Two tasks");
    expect(messageLog().textContent).not.toMatch(/blocked: policy|planned|prior error|Output stored separately|Output hidden/);
    buttons.slice(1).forEach((button) => fireEvent.click(button));
    const outputs = ["Two tasks", "blocked: policy", "planned", "", "prior error", "", "", "Output stored separately", "", "Output hidden", "Output hidden", ""];
    rows.forEach((row, i) => {
      const turn = turns[i]!;
      const preview = turn.output_hidden ? "" : turn.preview;
      expect(row.textContent).toBe(closed[i]! + preview + outputs[i]);
    });
    expect(messageLog().textContent).not.toMatch(/BODY317|ARG317|WHY317/);
  });

  it("UPM-583 names each tool row with its icons, verb, arguments and status (4a-4e)", async () => {
    const memory = { ...listTasks, tool_name: "search_memory", action: 'read search_memory (query="Sumon")' };
    const turns: ChatTurn[] = [
      memory,
      { ...memory, is_error: true },
      { ...listTasks, tool_name: "search_knowledge", action: "read search_knowledge" },
      { ...listTasks, tool_name: "open_task", action: "change open_task" },
      listTasks,
      { ...listTasks, tool_name: "ping", action: "read ping" },
      { ...listTasks, role: "blocked" },
      { ...listTasks, role: "simulated" },
    ];
    renderChat("/chat", await meterClient([{ turns: turns.map((turn, i) => ({ ...turn, seq: i + 2 })) }]));
    await screen.findByRole("button", { name: "Copy reply" });
    const buttons = [...messageLog().querySelectorAll<HTMLElement>(".chat-tool-row button")];
    const rows = buttons.map((button) => [
      [...button.querySelectorAll("svg")].map((svg) => /tabler-icon-([a-z-]+)/.exec(svg.getAttribute("class") ?? "")?.[1]),
      button.querySelector("strong")?.textContent,
      button.textContent,
      [...button.querySelectorAll(".mantine-VisuallyHidden-root")].map((node) => node.textContent),
    ]);
    expect(rows).toEqual([
      [["brain", "check"], "Search", 'MemorySearchquery="Sumon"Done', ["Memory", "Done"]],
      [["brain", "alert-triangle"], "Search", 'MemorySearchquery="Sumon"Error', ["Memory", "Error"]],
      [["books", "check"], "Search", "KnowledgeSearchDone", ["Knowledge", "Done"]],
      [["tool", "check"], "Open", "TaskOpenDone", ["Task", "Done"]],
      [["tool", "check"], "List", "TasksListlimit=2Done", ["Tasks", "Done"]],
      [["tool", "check"], "Ping", "PingDone", ["Done"]],
      [["tool", "lock"], "List", "TasksListlimit=2Blocked", ["Tasks", "Blocked"]],
      [["tool", "repeat"], "List", "TasksListlimit=2Reused", ["Tasks", "Reused"]],
    ]);

    const hoverShows = async (row: number, icon: string, tooltip: string) => {
      const target = buttons[row]!.querySelector(`svg.tabler-icon-${icon}`)!.parentElement!;
      fireEvent.mouseEnter(target);
      expect((await screen.findByRole("tooltip")).textContent).toBe(tooltip);
      fireEvent.mouseLeave(target);
      await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    };
    await hoverShows(0, "brain", "Memory");
    await hoverShows(0, "check", "Done");
    await hoverShows(1, "alert-triangle", "Error");
    await hoverShows(2, "books", "Knowledge");
    await hoverShows(3, "tool", "Task");
    await hoverShows(4, "tool", "Tasks");
    await hoverShows(6, "lock", "Blocked");
    await hoverShows(7, "repeat", "Reused");
    fireEvent.mouseEnter(buttons[5]!.querySelector("svg.tabler-icon-tool")!.parentElement!);
    await new Promise((resolve) => setTimeout(resolve, 600));
    expect(screen.queryByRole("tooltip")).toBeNull();
  });

  it("UPM-583 opens a tool row's tooltips while its button has keyboard focus (4h)", async () => {
    const memory = { ...listTasks, tool_name: "search_memory", action: 'read search_memory (query="Sumon")' };
    renderChat("/chat", await meterClient([{ turns: [memory] }]));
    await screen.findByRole("button", { name: "Copy reply" });
    const button = messageLog().querySelector<HTMLElement>(".chat-tool-row button")!;
    expect(button.querySelector("[tabindex]")).toBeNull();
    act(() => button.focus());
    // jsdom has no layout, so Mantine may keep a tooltip at display: none.
    const tooltips = await screen.findAllByRole("tooltip", { hidden: true });
    expect(tooltips.map((tooltip) => tooltip.textContent)).toEqual(["Memory", "Done"]);
    act(() => button.blur());
    await waitFor(() => expect(screen.queryByRole("tooltip", { hidden: true })).toBeNull());
  });

  it("UPM-583 shows tooltips on the rename and save icon buttons (4f)", async () => {
    renderChat("/chat", await meterClient([{}]));
    const pencil = await screen.findByRole("button", { name: "Rename chat" });
    fireEvent.mouseEnter(pencil);
    expect((await screen.findByRole("tooltip")).textContent).toBe("Rename");
    fireEvent.mouseLeave(pencil);
    await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    fireEvent.focus(pencil);
    // jsdom has no layout, so Mantine keeps a reopened tooltip at display: none.
    expect((await screen.findByRole("tooltip", { hidden: true })).textContent).toBe("Rename");
    fireEvent.click(pencil);
    await waitFor(() => expect(screen.queryByRole("tooltip", { hidden: true })).toBeNull());
    fireEvent.mouseEnter(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByRole("tooltip", { hidden: true })).textContent).toBe("Save");
    expect(screen.getByRole("button", { name: "Share" }).textContent).toBe("Share");
  });

  it("UPM-583 draws Share as a bordered button with an icon", async () => {
    renderChat("/chat", await meterClient([{}]));
    const share = await screen.findByRole("button", { name: "Share" });
    expect(share.getAttribute("data-variant")).toBe("default");
    expect(share.querySelector("svg.tabler-icon-share")).toBeTruthy();
  });

  it("UPM-317 links verified markers within one reply", async () => {
    const terms = { ...price, id: sourceId + ":2:3", seq: 3, title: "Terms" };
    const unmatched = `[${sourceId}:2:8] [${sourceId}:02:0]`;
    renderChat("/chat", await meterClient([
      { id: "r1", reply_to: null, citations: [price, terms], body: `**[${terms.id}]** ${marker} ${marker} ${unmatched} [unsourced]` },
      { id: "r2", citations: [price], body: `- ${marker.toUpperCase()}\n\n\`${marker}\`\n\n\`\`\`\n${marker}\n\`\`\`\n\n[doc](https://probe.invalid/${marker})` },
      { id: "r3", reply_to: null, body: marker + " [unsourced]" },
    ]));
    await screen.findAllByRole("button", { name: "Copy reply" });
    const [first, second, third] = messageLog().querySelectorAll<HTMLElement>(".chat-reply-message");
    const pills = (node: HTMLElement) => [...node.querySelectorAll('a[href^="#"]')].map((a) => [a.textContent, a.getAttribute("href")]);
    expect(pills(first!)).toEqual([["[2]", "#chat-source-r1-2"], ["[1]", "#chat-source-r1-1"], ["[1]", "#chat-source-r1-1"]]);
    expect(first!.querySelector("strong a")?.textContent).toBe("[2]");
    expect(first!.textContent).toContain(unmatched);
    expect(within(first!).getByRole("heading", { name: "Sources" })).toBeTruthy();
    expect([...first!.querySelectorAll("ol > li")].map((item) => [item.id, item.textContent])).toEqual([
      ["chat-source-r1-1", "Price list · Revision 2 · Chunk 0"], ["chat-source-r1-2", "Terms · Revision 2 · Chunk 3"],
    ]);
    expect(pills(second!)).toEqual([["[1]", "#chat-source-r2-1"]]);
    expect([...second!.querySelectorAll("code")].map((code) => code.textContent)).toEqual([marker, marker]);
    expect(second!.querySelector('a[target="_blank"]')?.getAttribute("href")).toBe("https://probe.invalid/" + marker);
    expect(pills(third!)).toEqual([]);
    expect(third!.textContent).toContain(marker);
    expect(within(third!).queryByRole("heading", { name: "Sources" })).toBeNull();
    for (const reply of [first!, third!]) {
      expect(reply.querySelector(".chat-unsourced")?.textContent).toBe("[unsourced]");
      expect(reply.querySelector(".chat-unsourced")?.closest("a")).toBeNull();
    }
  });

  it("UPM-317 loads no remote resources in a chat reply", async () => {
    const title = "<img src=https://probe.invalid/t>";
    const output = "**raw** [x](https://probe.invalid/x)";
    const body = "![pixel](https://probe.invalid/p) [bad](javascript:alert(1)) [good](https://probe.invalid/doc) " +
      "<img src=x> <svg onload=alert(1)> <iframe src=x> <script>alert(1)</script> <object data=x> <embed src=x> " +
      marker + " [unsourced]";
    renderChat("/chat", await meterClient([{ id: "r1", body, turns: [{ ...listTasks, output }], citations: [{ ...price, title }] }]));
    fireEvent.click(await screen.findByRole("button", { name: /List/ }));
    const reply = messageLog().querySelector<HTMLElement>(".chat-reply-message .upmo-chat-msg__text")!;
    expect(reply.textContent).toContain("pixel bad good");
    expect(within(reply).getByText(output)).toBeTruthy();
    expect(reply.textContent).toContain(title + " · Revision 2 · Chunk 0");
    const unsafe = reply.querySelectorAll("img, svg, iframe, script, object, embed");
    expect([...unsafe].filter((node) => !node.matches("svg.tabler-icon") && !node.closest(".chat-reply-meta"))).toEqual([]);
    const links = [...reply.querySelectorAll("a")];
    const hrefs = links.map((a) => a.getAttribute("href")!);
    expect(hrefs.some((href) => /^javascript:/i.test(href.replace(/\s/g, "")))).toBe(false);
    expect(hrefs).toEqual(["https://probe.invalid/doc", "#chat-source-r1-1"]);
    const good = within(reply).getByRole("link", { name: /good/ });
    expect(good.getAttribute("target")).toBe("_blank");
    expect(good.getAttribute("rel")).toBe("noopener noreferrer nofollow");
    expect(good.getAttribute("referrerpolicy")).toBe("no-referrer");
  });

  it("renders the chat list, current chat and composer", async () => {
    renderChat();

    expect(await screen.findByRole("heading", { level: 1, name: "Chat" })).toBeTruthy();
    const list = await findChatList();
    expect(within(list).getByRole("textbox", { name: "Search chats" })).toBeTruthy();
    expect(within(list).getByRole("button", { name: "New chat" })).toBeTruthy();

    const current = await within(list).findByRole("button", { name: /Roadmap priorities/ });
    expect(current.getAttribute("aria-current")).toBe("page");
    expect(await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" })).toBeTruthy();

    const composer = screen.getByRole("form", { name: "Chat composer" });
    expect(within(composer).getByRole("textbox", { name: "Message" })).toBeTruthy();
    expect(within(composer).getByRole("button", { name: /Agent, route and model: Auto · Auto$/ })).toBeTruthy();
    expect(within(composer).getByRole("button", { name: "Attach file" })).toBeTruthy();
    expect(within(composer).getByRole("button", { name: "Dictate" })).toBeTruthy();
    expect(within(composer).getByRole("button", { name: "Send" })).toBeTruthy();
    expect(await screen.findByRole("button", { name: "Copy reply" })).toBeTruthy();
    expect(screen.getByText(/to send/)).toBeTruthy();
  });

  it("UPM-201 sends a line, shows thinking, then shows the reply with its model, tokens and cost", async () => {
    renderChat("/chat", createStubApi({ replyDelayMs: 250 }));
    const box = await type("Draft the release note");
    await screen.findByRole("button", { name: "Copy reply" });

    fireEvent.keyDown(box, { key: "Enter" });

    expect(await within(messageLog()).findByText("Draft the release note")).toBeTruthy();
    expect(box.value).toBe("");
    // The reply is awaited: a visible state, and Send is blocked meanwhile.
    expect(await within(messageLog()).findByText("Thinking")).toBeTruthy();
    expect(messageLog().getAttribute("aria-busy")).toBe("true");
    fireEvent.change(box, { target: { value: "Another" } });
    expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBe("true");

    expect(await within(messageLog()).findByText(/A stubbed reply to: "Draft the release note"/, {}, replyTimeout)).toBeTruthy();
    expect(within(messageLog()).queryByText("Thinking")).toBeNull();
    expect(messageLog().getAttribute("aria-busy")).toBe("false");
    expect(screen.getAllByRole("button", { name: "Copy reply" })).toHaveLength(2);
    // The new reply's meta line: the model that wrote it, tokens and a known cost.
    const meta = within(messageLog()).getAllByText(/claude-3-7-sonnet · \d+ tokens · /);
    expect(meta.at(-1)?.textContent).toMatch(/claude-3-7-sonnet · \d+ tokens · US\$0\.\d+/);
    // Send is open again for the next line.
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBeNull();
    });
  });

  it("sends on clicking Send and clears the draft", async () => {
    renderChat();
    // Send waits for the open thread to load.
    await screen.findByRole("button", { name: "Copy reply" });
    const box = await type("Click to send");

    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    expect(await within(messageLog()).findByText("Click to send")).toBeTruthy();
    expect(box.value).toBe("");
    expect(await within(messageLog()).findByText(/A stubbed reply to: "Click to send"/, {}, replyTimeout)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBe("true");
    expect(toaster().children).toHaveLength(0);
  });

  it("uses the label of a chosen Agent and Model or route, not its value", async () => {
    renderChat();
    await screen.findByRole("textbox", { name: "Message" });

    async function choose(group: string, option: string) {
      const pill = screen.getByRole("button", { name: /Agent, route and model:/ });
      if (pill.getAttribute("aria-expanded") !== "true") fireEvent.click(pill);
      const groupItem = await screen.findByRole("menuitem", { name: group, hidden: true });
      fireEvent.mouseEnter(groupItem);
      fireEvent.click(await screen.findByRole("menuitemradio", { name: option, hidden: true }));
    }

    await choose("Agent", "Research");
    await choose("Model or route", "claude-3-7-sonnet");

    const pill = screen.getByRole("button", { name: /Agent, route and model:/ });
    expect(pill.getAttribute("aria-label")).toBe("Agent, route and model: Research · claude-3-7-sonnet");
    expect(pill.textContent).toContain("Research · claude-3-7-sonnet");
    expect(pill.textContent).not.toContain("provider-anthropic");
  });

  it("keeps the draft on Shift+Enter", async () => {
    renderChat();
    const box = await type("First line");
    await screen.findByRole("button", { name: "Copy reply" });

    fireEvent.keyDown(box, { key: "Enter", shiftKey: true });

    expect(box.value).toBe("First line");
    expect(screen.getAllByRole("button", { name: "Copy reply" })).toHaveLength(1);
  });

  it("disables Send while the draft is empty", async () => {
    renderChat();
    const box = await screen.findByRole("textbox", { name: "Message" });
    await screen.findByRole("button", { name: "Copy reply" });
    const send = screen.getByRole("button", { name: "Send" });

    expect(send.getAttribute("aria-disabled")).toBe("true");
    fireEvent.change(box, { target: { value: "   " } });
    expect(send.getAttribute("aria-disabled")).toBe("true");
    fireEvent.change(box, { target: { value: "Hello" } });
    expect(send.getAttribute("aria-disabled")).toBeNull();
  });

  it("UPM-196 lists the messages in a named log, apart from the composer", async () => {
    renderChat();
    const log = await screen.findByRole("log", { name: "Messages" });

    expect(await within(log).findAllByRole("button", { name: "Copy reply" })).toHaveLength(1);
    expect(within(log).getByText(/Summarize the launch notes/)).toBeTruthy();
    // The composer sits outside the log, so only the thread scrolls.
    expect(within(log).queryByRole("form", { name: "Chat composer" })).toBeNull();
  });

  it("UPM-196 returns to the newest message when a message is sent from further up", async () => {
    renderChat();
    const log = await screen.findByRole("log", { name: "Messages" });
    await within(log).findByText(/Summarize the launch notes/);
    const scroll = scrollable(log);

    // The reader scrolls up: the thread lets go of the newest message.
    scroll.top = 300;
    fireEvent.scroll(log);
    expect(screen.getByRole("button", { name: "Jump to newest" })).toBeTruthy();

    const box = screen.getByRole("textbox", { name: "Message" });
    fireEvent.change(box, { target: { value: "Where did we get to?" } });
    fireEvent.keyDown(box, { key: "Enter" });

    await waitFor(() => {
      expect(scroll.top).toBe(1000);
    });
    expect(await within(log).findByText("Where did we get to?")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Jump to newest" })).toBeNull();
  });

  it("UPM-196 fills the main region on the chat page only", async () => {
    const history = renderChat();
    await screen.findByRole("heading", { level: 1, name: "Chat" });
    const main = screen.getByRole("main");
    expect(main.getAttribute("data-fill")).toBe("true");
    // The chat page keeps the inset the other routes have, through this class.
    expect(main.classList.contains("shell-main-fill")).toBe(true);

    act(() => {
      history.push("/tasks");
    });
    await screen.findByRole("heading", { level: 1, name: "Tasks" });
    expect(screen.getByRole("main").hasAttribute("data-fill")).toBe(false);
    expect(screen.getByRole("main").classList.contains("shell-main-fill")).toBe(false);
  });

  it("fills the main region at /chat/ with a trailing slash", async () => {
    renderChat("/chat/");
    await screen.findByRole("heading", { level: 1, name: "Chat" });
    expect(screen.getByRole("main").getAttribute("data-fill")).toBe("true");
    expect(screen.getByRole("main").classList.contains("shell-main-fill")).toBe(true);
  });

  it("announces the reply once it is added, and again when the same reply comes back", async () => {
    renderChat();
    const log = await screen.findByRole("log", { name: "Messages" });
    const thread = log.closest<HTMLElement>(".upmo-chat-thread");
    if (!thread) throw new Error("the log is not inside a chat thread");
    const status = () => within(thread).getByRole("status");
    const reply = 'A stubbed reply to: "Same question". The real answer arrives here once the brain serves chats.';
    // The log stays silent; the status line carries the reply instead.
    expect(log.getAttribute("aria-live")).toBe("off");
    expect(status().textContent).toBe("");

    const box = await type("Same question");
    fireEvent.keyDown(box, { key: "Enter" });
    await waitFor(() => {
      expect(status().textContent).toBe(reply);
    }, replyTimeout);

    // Starting the next message resets the line, so an identical reply is
    // announced again rather than treated as no change.
    fireEvent.change(box, { target: { value: "Same question" } });
    await waitFor(() => {
      expect(status().textContent).toBe("");
    });
    fireEvent.keyDown(box, { key: "Enter" });
    await waitFor(() => {
      expect(status().textContent).toBe(reply);
    }, replyTimeout);
  });
});

describe("UPM-201 chats from the API", () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("UPM-201 lists the chats the API returns, not a fixed sample", async () => {
    const base = quick();
    const only: ChatSummary[] = [
      { id: "q3", title: "Quarterly numbers", preview: "Revenue is up.", last_activity: new Date().toISOString() },
    ];
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        list: async () => only,
        get: async (id): Promise<Chat> => ({
          id,
          lines: [
            { id: "l1", role: "user", body: "How did Q3 go?", model: null, tokens: 5, cost_usd: 0.00005, at: only[0]!.last_activity },
          ],
        }),
      },
    };
    renderChat("/chat", client);

    const list = await findChatList();
    expect(await within(list).findByRole("button", { name: /Quarterly numbers/ })).toBeTruthy();
    expect(within(list).queryByRole("button", { name: /Roadmap priorities/ })).toBeNull();
    expect(await screen.findByRole("heading", { level: 2, name: "Quarterly numbers" })).toBeTruthy();
    expect(await within(messageLog()).findByText("How did Q3 go?")).toBeTruthy();
  });

  it("UPM-201 opens another chat and shows its own lines", async () => {
    renderChat();
    const list = await findChatList();
    await within(list).findByRole("button", { name: /Roadmap priorities/ });

    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));

    expect(await screen.findByRole("heading", { level: 2, name: "Research summary" })).toBeTruthy();
    expect(await within(messageLog()).findByText(/What did the interviews tell us/)).toBeTruthy();
    expect(within(messageLog()).queryByText(/Summarize the launch notes/)).toBeNull();
    expect(within(list).getByRole("button", { name: /Research summary/ }).getAttribute("aria-current")).toBe("page");
    expect(within(list).getByRole("button", { name: /Roadmap priorities/ }).getAttribute("aria-current")).toBeNull();
  });

  it("UPM-201 starts a new chat, names it from the first line and moves it to the top", async () => {
    renderChat();
    const list = await findChatList();
    await within(list).findByRole("button", { name: /Roadmap priorities/ });

    fireEvent.click(within(list).getByRole("button", { name: "New chat" }));

    expect(await screen.findByRole("heading", { level: 2, name: "New chat" })).toBeTruthy();
    expect(await screen.findByText("Write a message to start this chat.")).toBeTruthy();
    expect(within(messageLog()).queryByRole("button", { name: "Copy reply" })).toBeNull();
    // A blank chat is not started twice.
    fireEvent.click(within(list).getByRole("button", { name: "New chat" }));
    expect(within(list).getAllByRole("button", { name: /^New chat/ })).toHaveLength(2);

    const box = await type("Plan the offsite");
    fireEvent.keyDown(box, { key: "Enter" });

    expect(await screen.findByRole("heading", { level: 2, name: "Plan the offsite" })).toBeTruthy();
    expect(await within(messageLog()).findByText(/A stubbed reply to: "Plan the offsite"/, {}, replyTimeout)).toBeTruthy();
    const items = within(list).getAllByRole("button", { name: /\d\d:\d\d$|\d+ \w{3}$/ });
    expect(items[0]?.textContent).toContain("Plan the offsite");
    expect(items[0]?.getAttribute("aria-current")).toBe("page");
    expect(toaster().children).toHaveLength(0);
  });

  it("UPM-201 shows an unknown cost as Unknown, never as zero", async () => {
    renderChat();
    const list = await findChatList();
    fireEvent.click(await within(list).findByRole("button", { name: /Supplier review/ }));

    const reply = await within(messageLog()).findByText(/Start with price stability/);
    const body = reply.closest(".upmo-chat-msg");
    expect(body?.textContent).toContain("llama3.3:70b · 61 tokens · Unknown");
    expect(messageLog().textContent).not.toMatch(/\$0\.00(?!\d)/);
    // The user line in the same chat shows no tokens or cost at all (UPM-540).
    expect(within(messageLog()).queryByText("16 tokens · Unknown")).toBeNull();
  });

  it("UPM-201 keeps a known cost under a cent visible", async () => {
    renderChat();
    const log = await screen.findByRole("log", { name: "Messages" });
    expect(await within(log).findByText("claude-3-7-sonnet · 184 tokens · US$0.002")).toBeTruthy();
  });

  it("UPM-201 gives the words back and says why when a line cannot be sent", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        send: async () => {
          throw new Error("The brain is offline.");
        },
      },
    };
    renderChat("/chat", client);
    const box = await type("This will not send");
    await screen.findByRole("button", { name: "Copy reply" });

    fireEvent.keyDown(box, { key: "Enter" });

    expect(await screen.findByText("The brain is offline.")).toBeTruthy();
    await waitFor(() => {
      expect(box.value).toBe("This will not send");
    });
    expect(within(messageLog()).queryByText("This will not send")).toBeNull();
  });

  it("UPM-201 sends nothing more while a reply is awaited", async () => {
    const base = createStubApi({ replyDelayMs: 60_000 });
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    const client: ApiClient = { ...base, chats: { ...base.chats, send } };
    renderChat("/chat", client);
    const box = await type("First");
    await screen.findByRole("button", { name: "Copy reply" });
    fireEvent.keyDown(box, { key: "Enter" });
    await within(messageLog()).findByText("Thinking");

    fireEvent.change(box, { target: { value: "Second" } });
    fireEvent.keyDown(box, { key: "Enter" });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    expect(send).toHaveBeenCalledTimes(1);
    expect(box.value).toBe("Second");
  });

  // A stub with every chat removed: the person has no chats yet.
  async function emptyStub() {
    const base = quick();
    for (const chat of await base.chats.list()) await base.chats.remove(chat.id);
    return base;
  }

  it("UPM-472 sends from a page with no chats: one chat is made, takes the line and shows it", async () => {
    const base = await emptyStub();
    const create = vi.fn<ApiClient["chats"]["create"]>(base.chats.create);
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    renderChat("/chat", { ...base, chats: { ...base.chats, create, send } });
    expect(await screen.findByText("No chats yet.")).toBeTruthy();

    const box = await type("First words");
    const button = screen.getByRole("button", { name: "Send" });
    expect(button.getAttribute("aria-disabled")).toBeNull();

    fireEvent.click(button);
    fireEvent.click(button);

    expect(await within(messageLog()).findByText("First words")).toBeTruthy();
    expect(await screen.findByRole("heading", { level: 2, name: "First words" })).toBeTruthy();
    expect(create).toHaveBeenCalledTimes(1);
    expect(send).toHaveBeenCalledTimes(1);
    const created = await create.mock.results[0]?.value;
    expect(send.mock.calls[0]?.[0]).toBe(created.id);
    expect(send.mock.calls[0]?.[1]).toBe("First words");
    expect(box.value).toBe("");
    expect(await base.chats.list()).toHaveLength(1);
    expect(await within(messageLog()).findByText(/A stubbed reply to: "First words"/, {}, replyTimeout)).toBeTruthy();
  });

  it("UPM-472 keeps the draft and says why when the first chat cannot be made, and sends nothing", async () => {
    const base = await emptyStub();
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    const create = async (): Promise<ChatSummary> => {
      throw new Error("Chats are not available.");
    };
    renderChat("/chat", { ...base, chats: { ...base.chats, create, send } });
    const box = await type("Keep these words");

    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    expect(await screen.findByText("Chats are not available.")).toBeTruthy();
    expect(box.value).toBe("Keep these words");
    expect(send).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBeNull();
  });

  // A create the test settles by hand, so the page can be used while the chat is being made.
  function gatedCreate(base: ApiClient) {
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const create = vi.fn<ApiClient["chats"]["create"]>(async () => {
      await gate;
      return base.chats.create();
    });
    return { create, release };
  }

  it("UPM-472 clears a search that hides the new chat, so the chat is listed, open and shows the line", async () => {
    const base = quick();
    const create = vi.fn<ApiClient["chats"]["create"]>(base.chats.create);
    renderChat("/chat", { ...base, chats: { ...base.chats, create } });
    const nav = await findChatList();
    await within(nav).findByRole("button", { name: /Roadmap priorities/ });
    fireEvent.change(within(nav).getByRole("textbox", { name: "Search chats" }), { target: { value: "zzz" } });
    expect(await within(nav).findByText("No chats match.")).toBeTruthy();

    await type("Hello");
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    expect(await screen.findByRole("heading", { level: 2, name: "Hello" })).toBeTruthy();
    expect(await within(messageLog()).findByText("Hello")).toBeTruthy();
    expect((within(nav).getByRole("textbox", { name: "Search chats" }) as HTMLInputElement).value).toBe("");
    expect(await within(nav).findByRole("button", { name: /Hello/ })).toBeTruthy();
    expect(within(nav).getByRole("button", { name: /Hello/ }).getAttribute("aria-current")).toBe("page");
    expect(create).toHaveBeenCalledTimes(1);
  });

  it("UPM-472 sends to the new chat before reading the list a search had hidden", async () => {
    const base = quick();
    const create = vi.fn<ApiClient["chats"]["create"]>(base.chats.create);
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    const list: ApiClient["chats"]["list"] = (query) =>
      !query && create.mock.calls.length > 0 ? new Promise(() => {}) : base.chats.list(query);
    renderChat("/chat", { ...base, chats: { ...base.chats, create, send, list } });
    const nav = await findChatList();
    await within(nav).findByRole("button", { name: /Roadmap priorities/ });
    fireEvent.change(within(nav).getByRole("textbox", { name: "Search chats" }), { target: { value: "zzz" } });
    expect(await within(nav).findByText("No chats match.")).toBeTruthy();

    await type("Hello");
    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
    expect(send.mock.calls[0]?.[1]).toBe("Hello");
    expect(create).toHaveBeenCalledTimes(1);
  });

  it("UPM-472 sends what the composer holds when the chat is made, not what it held at Send", async () => {
    const base = await emptyStub();
    const { create, release } = gatedCreate(base);
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    renderChat("/chat", { ...base, chats: { ...base.chats, create, send } });
    await screen.findByText("No chats yet.");
    const box = await type("Hello");
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));

    fireEvent.change(box, { target: { value: "Hello world" } });
    const note = new File(["# Notes"], "notes.md", { type: "text/markdown" });
    fireEvent.change(screen.getByLabelText("Attach files"), { target: { files: [note] } });
    release();

    await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
    expect(send.mock.calls[0]?.[1]).toBe("Hello world");
    expect(send.mock.calls[0]?.[2]?.files?.map((file) => file.name)).toEqual(["notes.md"]);
    expect(box.value).toBe("");
    expect(screen.queryByRole("list", { name: "Selected attachments" })).toBeNull();
  });

  it("UPM-472 sends nothing when the words are cleared while the chat is made", async () => {
    const base = await emptyStub();
    const { create, release } = gatedCreate(base);
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    renderChat("/chat", { ...base, chats: { ...base.chats, create, send } });
    await screen.findByText("No chats yet.");
    const box = await type("Hello");
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));

    fireEvent.change(box, { target: { value: "" } });
    release();

    expect(await screen.findByRole("heading", { level: 2, name: "Chat" })).toBeTruthy();
    expect(send).not.toHaveBeenCalled();
  });

  it("UPM-472 makes one chat when New chat is clicked while Send is making the first one", async () => {
    const base = await emptyStub();
    const { create, release } = gatedCreate(base);
    renderChat("/chat", { ...base, chats: { ...base.chats, create } });
    await screen.findByText("No chats yet.");
    await type("Hello");
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByRole("button", { name: "New chat" }));
    release();

    expect(await within(messageLog()).findByText("Hello")).toBeTruthy();
    expect(create).toHaveBeenCalledTimes(1);
    expect(await base.chats.list()).toHaveLength(1);
  });

  it("UPM-472 keeps the attachment chips when the first chat cannot be made", async () => {
    const base = await emptyStub();
    const create = async (): Promise<ChatSummary> => {
      throw new Error("Chats are not available.");
    };
    renderChat("/chat", { ...base, chats: { ...base.chats, create } });
    await screen.findByText("No chats yet.");
    fireEvent.change(screen.getByLabelText("Attach files"), {
      target: { files: [new File(["x"], "keep.txt", { type: "text/plain" })] },
    });
    await type("Keep these");

    fireEvent.click(screen.getByRole("button", { name: "Send" }));

    expect(await screen.findByText("Chats are not available.")).toBeTruthy();
    expect(within(screen.getByRole("list", { name: "Selected attachments" })).getByText("keep.txt")).toBeTruthy();
  });

  it("UPM-472 makes no chat while the list is loading", async () => {
    const base = quick();
    const create = vi.fn<ApiClient["chats"]["create"]>(base.chats.create);
    const list = () => new Promise<ChatSummary[]>(() => {});
    renderChat("/chat", { ...base, chats: { ...base.chats, create, list } });
    await type("Too early");

    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    fireEvent.keyDown(screen.getByRole("textbox", { name: "Message" }), { key: "Enter" });

    expect(create).not.toHaveBeenCalled();
  });

  it("UPM-472 makes no chat while the list has failed", async () => {
    const base = quick();
    const create = vi.fn<ApiClient["chats"]["create"]>(base.chats.create);
    const list = vi.fn<ApiClient["chats"]["list"]>(async () => {
      throw new Error("The list is down.");
    });
    renderChat("/chat", { ...base, chats: { ...base.chats, create, list } });
    await type("Not now");
    await waitFor(() => expect(list).toHaveBeenCalled());

    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    fireEvent.keyDown(screen.getByRole("textbox", { name: "Message" }), { key: "Enter" });

    expect(create).not.toHaveBeenCalled();
  });

  it("UPM-201 returns to a chat that is still awaiting its reply and finds the reply", async () => {
    renderChat("/chat", createStubApi({ replyDelayMs: 700 }));
    const list = await findChatList();
    const box = await type("Slow question");
    await within(list).findByRole("button", { name: /Roadmap priorities/ });
    fireEvent.keyDown(box, { key: "Enter" });
    await within(messageLog()).findByText("Thinking");

    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    await within(messageLog()).findByText(/What did the interviews tell us/);
    fireEvent.click(within(list).getByRole("button", { name: /Roadmap priorities/ }));

    expect(await within(messageLog()).findByText(/A stubbed reply to: "Slow question"/, {}, replyTimeout)).toBeTruthy();
    expect(within(messageLog()).queryByText("Thinking")).toBeNull();
  });

  it("UPM-201 reads out the reply in the chat it was sent in after a line is sent in another chat", async () => {
    renderChat("/chat", createStubApi({ replyDelayMs: 500 }));
    const list = await findChatList();
    const log = await screen.findByRole("log", { name: "Messages" });
    const thread = log.closest<HTMLElement>(".upmo-chat-thread");
    if (!thread) throw new Error("the log is not inside a chat thread");
    const box = await type("Slow question");
    await within(list).findByRole("button", { name: /Roadmap priorities/ });
    fireEvent.keyDown(box, { key: "Enter" });
    await within(log).findByText("Thinking");

    // A line is sent in a second chat while the first is still awaited.
    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    await within(log).findByText(/What did the interviews tell us/);
    fireEvent.change(box, { target: { value: "Other question" } });
    fireEvent.keyDown(box, { key: "Enter" });
    await within(log).findByText("Thinking");

    fireEvent.click(within(list).getByRole("button", { name: /Roadmap priorities/ }));

    await waitFor(() => {
      expect(within(thread).getByRole("status").textContent).toContain('A stubbed reply to: "Slow question"');
    }, replyTimeout);
  });

  it("UPM-201 leaves another chat's scroll alone when a line is sent in this one", async () => {
    const base = quick();
    let release: () => void = () => {};
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    const list = vi.fn<ApiClient["chats"]["list"]>(base.chats.list);
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        list,
        send: async (id, body) => {
          await held;
          return base.chats.send(id, body);
        },
      },
    };
    renderChat("/chat", client);
    const nav = await findChatList();
    const log = await screen.findByRole("log", { name: "Messages" });
    const scroll = scrollable(log);
    const box = await type("Sent from the first chat");
    await within(nav).findByRole("button", { name: /Roadmap priorities/ });
    fireEvent.keyDown(box, { key: "Enter" });

    // The reader moves to another chat and scrolls up in it before the first send lands.
    fireEvent.click(within(nav).getByRole("button", { name: /Research summary/ }));
    await within(log).findByText(/What did the interviews tell us/);
    scroll.top = 300;
    fireEvent.scroll(log);
    const reads = list.mock.calls.length;
    release();
    await waitFor(() => {
      expect(list.mock.calls.length).toBeGreaterThan(reads);
    });
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 100));
    });

    expect(scroll.top).toBe(300);
  });

  it("UPM-201 keeps the open chat when the list changes order", async () => {
    const base = quick();
    let reversed = false;
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        list: async () => {
          const items = await base.chats.list();
          return reversed ? items.reverse() : items;
        },
      },
    };
    renderChat("/chat", client);
    const nav = await findChatList();
    expect(await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" })).toBeTruthy();
    await within(nav).findByRole("button", { name: /Supplier review/ });

    // Sending reads the list again, and now it comes back the other way up.
    reversed = true;
    const box = await type("Stay on this chat");
    fireEvent.keyDown(box, { key: "Enter" });
    expect(await within(messageLog()).findByText("Stay on this chat")).toBeTruthy();
    await within(messageLog()).findByText(/A stubbed reply to: "Stay on this chat"/, {}, replyTimeout);

    expect(screen.getByRole("heading", { level: 2, name: "Roadmap priorities" })).toBeTruthy();
    expect(within(nav).getByRole("button", { name: /Roadmap priorities/ }).getAttribute("aria-current")).toBe("page");
    expect(within(messageLog()).getByText("Stay on this chat")).toBeTruthy();
  });

  it("UPM-320 typing in the search calls api.chats.list(query)", async () => {
    const base = quick();
    const list = vi.fn<ApiClient["chats"]["list"]>(base.chats.list);
    const client: ApiClient = { ...base, chats: { ...base.chats, list } };
    renderChat("/chat", client);
    const nav = await findChatList();
    await within(nav).findByRole("button", { name: /Roadmap priorities/ });

    fireEvent.change(within(nav).getByRole("textbox", { name: "Search chats" }), { target: { value: "supplier" } });
    await waitFor(() => expect(list).toHaveBeenCalledWith("supplier"));
  });

  it("UPM-320 shows the server's body match in the list, even when the title has no query", async () => {
    const match: ChatSummary = {
      id: "q3",
      title: "Quarterly numbers",
      preview: "Revenue is up.",
      last_activity: new Date().toISOString(),
    };
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        list: async (query?: string) => (query?.trim() === "lead times" ? [match] : []),
      },
    };
    renderChat("/chat", client);
    const nav = await findChatList();
    await within(nav).findByText("No chats yet.");

    fireEvent.change(within(nav).getByRole("textbox", { name: "Search chats" }), { target: { value: "lead times" } });
    expect(await within(nav).findByRole("button", { name: /Quarterly numbers/ })).toBeTruthy();
    expect(within(nav).queryByRole("button", { name: /Roadmap priorities/ })).toBeNull();

    fireEvent.change(within(nav).getByRole("textbox", { name: "Search chats" }), { target: { value: "zzz" } });
    expect(await within(nav).findByText("No chats match.")).toBeTruthy();
  });

  it("UPM-320 clicking Rename chat and saving the title updates the header and the sidebar", async () => {
    const base = quick();
    const rename = vi.fn<ApiClient["chats"]["rename"]>(base.chats.rename);
    const client: ApiClient = { ...base, chats: { ...base.chats, rename } };
    renderChat("/chat", client);
    const list = await findChatList();
    await within(list).findByRole("button", { name: /Roadmap priorities/ });

    fireEvent.click(screen.getByRole("button", { name: "Rename chat" }));
    const input = screen.getByRole("textbox", { name: "New chat title" }) as HTMLInputElement;
    expect(input.value).toBe("Roadmap priorities");
    fireEvent.change(input, { target: { value: "Q4 Planning" } });
    // UPM-507: Save is a check icon button, so no text can be clipped in the field.
    const save = screen.getByRole("button", { name: "Save" });
    expect(save.textContent).toBe("");
    expect(save.querySelector("svg.tabler-icon-check")).not.toBeNull();
    fireEvent.click(save);

    await waitFor(() => expect(rename).toHaveBeenCalledWith("roadmap-priorities", "Q4 Planning"));
    await toastSays("Chat renamed.");
    expect(await screen.findByRole("heading", { level: 2, name: "Q4 Planning" })).toBeTruthy();
    await waitFor(() => expect(within(list).getByRole("button", { name: /Q4 Planning/ })).toBeTruthy());
  });

  it("shows chat controls only when the current person can edit or delete", async () => {
    const base = quick();
    const viewer: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async get(id): Promise<Chat> {
          return { ...(await base.chats.get(id)), can_edit: false, can_delete: false };
        },
      },
    };
    renderChat("/chat", viewer);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    await within(messageLog()).findByText(/Summarize the launch notes/);
    expect(screen.queryByRole("button", { name: "Rename chat" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete chat" })).toBeNull();

    cleanup();
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    expect(await screen.findByRole("button", { name: "Rename chat" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Delete chat" })).toBeTruthy();
  });

  it("blocks sending in a chat the person can only view, and keeps a new chat open", async () => {
    const base = quick();
    const send = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    const viewer: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        send,
        async get(id): Promise<Chat> {
          return { ...(await base.chats.get(id)), can_edit: false };
        },
      },
    };
    renderChat("/chat", viewer);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    expect(await screen.findByText("You have view-only access to this chat.")).toBeTruthy();
    const box = await type("Can I still post?");
    fireEvent.keyDown(box, { key: "Enter" });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBe("true");
    expect(send).not.toHaveBeenCalled();

    cleanup();
    const empty = await emptyStub();
    renderChat("/chat", { ...empty, chats: { ...empty.chats, get: viewer.chats.get } });
    const fresh = await type("Plan the offsite");
    expect(screen.queryByText("You have view-only access to this chat.")).toBeNull();
    expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).not.toBe("true");
    expect(fresh.disabled).toBe(false);
  });

  it("UPM-320 clicking Delete chat and confirming calls remove and drops the chat from the sidebar", async () => {
    const base = quick();
    const remove = vi.fn<ApiClient["chats"]["remove"]>(base.chats.remove);
    const client: ApiClient = { ...base, chats: { ...base.chats, remove } };
    renderChat("/chat", client);
    const list = await findChatList();
    await within(list).findByRole("button", { name: /Roadmap priorities/ });

    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    expect(screen.getByRole("button", { name: "Confirm delete chat" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Confirm delete chat" }));

    await waitFor(() => expect(remove).toHaveBeenCalledWith("roadmap-priorities"));
    await toastSays("Chat deleted.");
    await waitFor(() => expect(within(list).queryByRole("button", { name: /Roadmap priorities/ })).toBeNull());
  });

  it("UPM-528 closes Delete when another chat is opened, and Delete there names and removes that chat only", async () => {
    const base = quick();
    const remove = vi.fn<ApiClient["chats"]["remove"]>(base.chats.remove);
    renderChat("/chat", { ...base, chats: { ...base.chats, remove } });
    const list = await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    await within(messageLog()).findByText(/What did the interviews tell us/);
    expect(screen.queryByRole("button", { name: "Confirm delete chat" })).toBeNull();

    fireEvent.click(within(list).getByRole("button", { name: /Roadmap priorities/ }));
    await within(messageLog()).findByText(/Summarize the launch notes/);
    expect(screen.queryByRole("button", { name: "Confirm delete chat" })).toBeNull();

    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    await within(messageLog()).findByText(/What did the interviews tell us/);
    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    expect(screen.getByText('Delete "Research summary"?')).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Confirm delete chat" }));

    await waitFor(() => expect(remove).toHaveBeenCalledWith("research-summary"));
    expect(remove).toHaveBeenCalledTimes(1);
  });

  it("UPM-528 closes Delete when a search drops the chat it was opened on", async () => {
    const base = quick();
    const remove = vi.fn<ApiClient["chats"]["remove"]>(base.chats.remove);
    renderChat("/chat", { ...base, chats: { ...base.chats, remove } });
    const list = await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    fireEvent.change(within(list).getByRole("textbox", { name: "Search chats" }), { target: { value: "interviews" } });
    await within(messageLog()).findByText(/What did the interviews tell us/);
    expect(within(list).queryByRole("button", { name: /Roadmap priorities/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Confirm delete chat" })).toBeNull();
    expect(remove).not.toHaveBeenCalled();
    expect(within(list).getByRole("button", { name: /Research summary/ })).toBeTruthy();
  });

  it("UPM-528 keeps the chat opened while a delete of another chat was pending", async () => {
    const base = quick();
    let finish = () => {};
    const remove = vi.fn<ApiClient["chats"]["remove"]>(
      (id) => new Promise<void>((resolve) => (finish = () => resolve(base.chats.remove(id)))),
    );
    renderChat("/chat", { ...base, chats: { ...base.chats, remove } });
    const list = await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    fireEvent.click(screen.getByRole("button", { name: "Confirm delete chat" }));
    await waitFor(() => expect(remove).toHaveBeenCalledWith("roadmap-priorities"));
    fireEvent.click(within(list).getByRole("button", { name: /Team update draft/ }));
    await within(messageLog()).findByText(/Draft Friday's team update/);

    await act(async () => finish());
    await waitFor(() => expect(within(list).queryByRole("button", { name: /Roadmap priorities/ })).toBeNull());
    expect(within(list).getByRole("button", { name: /Team update draft/ }).getAttribute("aria-current")).toBe("page");
    expect(within(messageLog()).getByText(/Draft Friday's team update/)).toBeTruthy();
    expect(within(messageLog()).queryByText(/What did the interviews tell us/)).toBeNull();
  });

  it("UPM-528 names the chat in the Delete prompt and removes that chat", async () => {
    const base = quick();
    const remove = vi.fn<ApiClient["chats"]["remove"]>(base.chats.remove);
    renderChat("/chat", { ...base, chats: { ...base.chats, remove } });
    await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    const prompt = document.querySelector(".chat-delete") as HTMLElement;
    expect(within(prompt).getByText('Delete "Roadmap priorities"?')).toBeTruthy();
    fireEvent.click(within(prompt).getByRole("button", { name: "Confirm delete chat" }));

    await waitFor(() => expect(remove).toHaveBeenCalledWith("roadmap-priorities"));
    expect(remove).toHaveBeenCalledTimes(1);
  });

  it("UPM-528 closes Rename when another chat is opened or a search drops the chat, and renames nothing", async () => {
    const base = quick();
    const rename = vi.fn<ApiClient["chats"]["rename"]>(base.chats.rename);
    renderChat("/chat", { ...base, chats: { ...base.chats, rename } });
    const list = await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Rename chat" }));
    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    await within(messageLog()).findByText(/What did the interviews tell us/);
    expect(screen.queryByRole("textbox", { name: "New chat title" })).toBeNull();
    expect(screen.getByRole("heading", { level: 2, name: "Research summary" })).toBeTruthy();

    fireEvent.click(within(list).getByRole("button", { name: /Roadmap priorities/ }));
    await within(messageLog()).findByText(/Summarize the launch notes/);
    expect(screen.queryByRole("textbox", { name: "New chat title" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Rename chat" }));
    fireEvent.change(within(list).getByRole("textbox", { name: "Search chats" }), { target: { value: "interviews" } });
    await within(messageLog()).findByText(/What did the interviews tell us/);
    expect(screen.queryByRole("textbox", { name: "New chat title" })).toBeNull();
    expect(rename).not.toHaveBeenCalled();
  });

  it("UPM-599 shows a failed rename or delete once, in its form", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        rename: async () => {
          throw new Error("The title was refused.");
        },
        remove: async () => {
          throw new Error("The chat was kept.");
        },
      },
    };
    renderChat("/chat", client);
    await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Rename chat" }));
    fireEvent.change(screen.getByRole("textbox", { name: "New chat title" }), { target: { value: "Q4 Planning" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("The title was refused.")).toBeTruthy();
    await settle();
    expect(screen.getAllByText("The title was refused.")).toHaveLength(1);
    expect(toaster().children).toHaveLength(0);

    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    fireEvent.click(screen.getByRole("button", { name: "Confirm delete chat" }));
    expect(await screen.findByText("The chat was kept.")).toBeTruthy();
    await settle();
    expect(screen.getAllByText("The chat was kept.")).toHaveLength(1);
    expect(toaster().children).toHaveLength(0);
  });

  it("UPM-599 shows a failed rename or delete in a message once its form is closed", async () => {
    const base = quick();
    let failRemove: (error: Error) => void = () => {};
    let failRename: (error: Error) => void = () => {};
    const remove = vi.fn<ApiClient["chats"]["remove"]>(() => new Promise<void>((_, reject) => (failRemove = reject)));
    const rename = vi.fn<ApiClient["chats"]["rename"]>(() => new Promise<ChatSummary>((_, reject) => (failRename = reject)));
    const client: ApiClient = { ...base, chats: { ...base.chats, remove, rename } };
    renderChat("/chat", client);
    const list = await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);
    const closeToast = async () => {
      fireEvent.click(within(toaster()).getByRole("button", { name: "Dismiss" }));
      await waitFor(() => expect(toaster().children).toHaveLength(0));
    };

    // Delete is confirmed, then another chat is opened while it runs.
    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    fireEvent.click(screen.getByRole("button", { name: "Confirm delete chat" }));
    await waitFor(() => expect(remove).toHaveBeenCalledTimes(1));
    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    await within(messageLog()).findByText(/What did the interviews tell us/);
    await act(async () => failRemove(new Error("The chat was kept.")));
    await toastSays("The chat was kept.");
    expect(screen.getAllByText("The chat was kept.")).toHaveLength(1);
    await closeToast();

    // Delete is confirmed, then Cancel closes the prompt while it runs.
    fireEvent.click(screen.getByRole("button", { name: "Delete chat" }));
    fireEvent.click(screen.getByRole("button", { name: "Confirm delete chat" }));
    await waitFor(() => expect(remove).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole("button", { name: "Cancel delete chat" }));
    await act(async () => failRemove(new Error("The chat was kept.")));
    await toastSays("The chat was kept.");
    expect(screen.getAllByText("The chat was kept.")).toHaveLength(1);
    await closeToast();

    // Rename is saved, then another chat is opened while it runs.
    fireEvent.click(screen.getByRole("button", { name: "Rename chat" }));
    fireEvent.change(screen.getByRole("textbox", { name: "New chat title" }), { target: { value: "Q4 Planning" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(rename).toHaveBeenCalledTimes(1));
    fireEvent.click(within(list).getByRole("button", { name: /Roadmap priorities/ }));
    await within(messageLog()).findByText(/Summarize the launch notes/);
    await act(async () => failRename(new Error("The title was refused.")));
    await toastSays("The title was refused.");
    expect(screen.getAllByText("The title was refused.")).toHaveLength(1);
  });

  it("UPM-599 sends an expired session to sign in from a rename", async () => {
    const base = quick();
    const rename = async (): Promise<never> => {
      throw new BrainError(401, "unauthorized");
    };
    const history = renderChat("/chat", { ...base, chats: { ...base.chats, rename } });
    await findChatList();
    await within(messageLog()).findByText(/Summarize the launch notes/);

    fireEvent.click(screen.getByRole("button", { name: "Rename chat" }));
    fireEvent.change(screen.getByRole("textbox", { name: "New chat title" }), { target: { value: "Q4 Planning" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(history.location.pathname).toBe("/login"));
  });
});

describe("UPM-201 chat list at phone width", () => {
  const width = window.innerWidth;

  afterEach(() => {
    cleanup();
    window.innerWidth = width;
  });

  it("UPM-201 starts with the list shut, opens it on request and shuts it after a chat is picked", async () => {
    window.innerWidth = 390;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });

    // Shut: the drawer is out of the tab order and the page offers a way back in.
    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
    expect(document.querySelector("#chat-list")?.hasAttribute("inert")).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: "Show chats" }));
    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("true");
    expect(document.querySelector("#chat-list")?.hasAttribute("inert")).toBe(false);

    fireEvent.click(within(await findChatList()).getByRole("button", { name: /Supplier review/ }));
    expect(await screen.findByRole("heading", { level: 2, name: "Supplier review" })).toBeTruthy();
    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
    expect(screen.getByRole("button", { name: "Show chats" })).toBeTruthy();
  });

  it("UPM-201 starts with the list open on a wide screen", async () => {
    window.innerWidth = 1280;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });

    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("true");
    expect(screen.queryByRole("button", { name: "Show chats" })).toBeNull();
  });

  it("UPM-201 moves focus to Show chats when the sidebar is collapsed and into the list when it is shown", async () => {
    window.innerWidth = 1280;
    renderChat();
    const list = await findChatList();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const collapse = within(list).getByRole("button", { name: "Collapse sidebar" });
    collapse.focus();

    fireEvent.click(collapse);

    const show = screen.getByRole("button", { name: "Show chats" });
    expect(document.activeElement).toBe(show);
    expect(document.querySelector("#chat-list")?.hasAttribute("inert")).toBe(true);

    fireEvent.click(show);

    expect(document.activeElement).toBe(within(list).getByRole("textbox", { name: "Search chats" }));
    expect(screen.queryByRole("button", { name: "Show chats" })).toBeNull();
  });

  it("UPM-201 keeps the Show chats control in the page while it is hidden", async () => {
    window.innerWidth = 1280;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });

    // Hidden from the page's tab order and reading, but not removed, so focus
    // can be handed over before it goes.
    const control = document.querySelector<HTMLElement>(".chat-show");
    expect(control?.hidden).toBe(true);
    expect(control?.querySelector("button")).toBeTruthy();
  });

  it("UPM-201 shuts the drawer on Escape and returns focus to Show chats", async () => {
    window.innerWidth = 390;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    fireEvent.click(screen.getByRole("button", { name: "Show chats" }));
    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("true");
    expect(document.activeElement).toBe(screen.getByRole("textbox", { name: "Search chats" }));

    fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });

    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Show chats" }));
  });

  it("UPM-201 ignores Escape while the drawer is shut", async () => {
    window.innerWidth = 390;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const show = screen.getByRole("button", { name: "Show chats" });
    show.focus();

    fireEvent.keyDown(document.body, { key: "Escape" });

    expect(document.activeElement).toBe(show);
    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
  });

  it("UPM-201 shuts the drawer on a click outside it, and keeps the thread inert while it is open", async () => {
    window.innerWidth = 390;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const thread = () => document.querySelector(".chat-thread");
    expect(thread()?.hasAttribute("inert")).toBe(false);
    expect(document.querySelector(".chat-backdrop")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Show chats" }));
    expect(thread()?.hasAttribute("inert")).toBe(true);
    const backdrop = document.querySelector(".chat-backdrop");
    expect(backdrop).toBeTruthy();

    fireEvent.click(backdrop as Element);

    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
    expect(thread()?.hasAttribute("inert")).toBe(false);
    expect(document.querySelector(".chat-backdrop")).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Show chats" }));
  });

  it("UPM-201 shuts the drawer after New chat", async () => {
    window.innerWidth = 390;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    fireEvent.click(screen.getByRole("button", { name: "Show chats" }));

    fireEvent.click(within(await findChatList()).getByRole("button", { name: "New chat" }));

    expect(await screen.findByRole("heading", { level: 2, name: "New chat" })).toBeTruthy();
    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
    expect(document.querySelector(".chat-thread")?.hasAttribute("inert")).toBe(false);
  });

  it("UPM-201 shuts the drawer after New chat on a chat that is already blank", async () => {
    window.innerWidth = 390;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    fireEvent.click(screen.getByRole("button", { name: "Show chats" }));
    fireEvent.click(within(await findChatList()).getByRole("button", { name: "New chat" }));
    await screen.findByRole("heading", { level: 2, name: "New chat" });
    await screen.findByText("Write a message to start this chat.");
    fireEvent.click(screen.getByRole("button", { name: "Show chats" }));

    fireEvent.click(within(await findChatList()).getByRole("button", { name: "New chat" }));

    expect(document.querySelector("#chat-list")?.getAttribute("data-open")).toBe("false");
  });

  it("UPM-201 follows the screen across the phone breakpoint", async () => {
    window.innerWidth = 1280;
    renderChat();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const nav = () => document.querySelector("#chat-list");
    expect(nav()?.getAttribute("data-open")).toBe("true");

    // Rotated or narrowed to a phone: the drawer shuts and the thread is first.
    window.innerWidth = 390;
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    expect(nav()?.getAttribute("data-open")).toBe("false");
    expect(nav()?.hasAttribute("inert")).toBe(true);
    expect(screen.getByRole("button", { name: "Show chats" })).toBeTruthy();

    // Back to a wide screen: the list returns as a sidebar.
    window.innerWidth = 1280;
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    expect(nav()?.getAttribute("data-open")).toBe("true");
    expect(nav()?.hasAttribute("inert")).toBe(false);
    expect(screen.queryByRole("button", { name: "Show chats" })).toBeNull();
  });

  it("UPM-201 hands focus to Show chats when a resize shuts the list around it", async () => {
    window.innerWidth = 1280;
    renderChat();
    const list = await findChatList();
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    within(list).getByRole("textbox", { name: "Search chats" }).focus();

    window.innerWidth = 390;
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });

    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Show chats" }));
  });
});


describe("UPM-261 composer toolbar", () => {
  it("UPM-261 shows no tools pill and keeps the agent and model-or-route pickers and the keyboard hint", async () => {
    renderChat();
    const composer = await screen.findByRole("form", { name: "Chat composer" });

    expect(within(composer).queryByRole("button", { name: /Tools mode/ })).toBeNull();
    expect(screen.queryByText(/Tools are not used/)).toBeNull();
    expect(screen.getByText(/to send/)).toBeTruthy();

    fireEvent.click(within(composer).getByRole("button", { name: /Agent, route and model:/ }));
    const model = await screen.findByRole("menuitem", { name: "Model or route", hidden: true });
    expect(model.hasAttribute("disabled")).toBe(false);
  });
});

describe("UPM-265 nothing usable", () => {
  beforeEach(() => {
    localStorage.clear();
    cleanup();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  // Every account Not connected and no usable route: the thread guides the
  // person to a provider first, then a route or an agent, and the composer
  // stays usable for the day Auto works again.
  async function nothingUsableClient(): Promise<ApiClient> {
    const base = quick();
    const routes = (await base.gateway.routes()).map((item) => ({ ...item, usable: false }));
    return {
      ...base,
      gateway: { ...base.gateway, routes: async () => routes },
      providers: {
        ...base.providers,
        list: async () =>
          (await base.providers.list()).map((account) => ({
            ...account,
            status: "Not connected" as const,
            usable: false,
            usable_models: [],
          })),
      },
    };
  }

  it("guides to a provider, then a route or an agent, instead of the blank thread", async () => {
    renderChat("/chat", await nothingUsableClient());
    fireEvent.click(await within(await findChatList()).findByRole("button", { name: "New chat" }));

    const guide = await screen.findByTestId("chat-setup-guide");
    expect(within(guide).getByRole("heading", { name: "Connect a provider" })).toBeTruthy();
    expect(within(guide).getByRole("link", { name: "Add provider" }).getAttribute("href")).toBe("/settings/providers/new");
    expect(within(guide).getByRole("link", { name: "route" }).getAttribute("href")).toBe("/settings/models");
    expect(within(guide).getByRole("link", { name: "agent" }).getAttribute("href")).toBe("/agents");
    expect(screen.queryByText("Write a message to start this chat.")).toBeNull();

    // The composer still takes a line: Auto may work again by the time it is sent.
    const composer = screen.getByRole("form", { name: "Chat composer" });
    expect(within(composer).getByRole("textbox", { name: "Message" })).toBeTruthy();
  });

  it("shows no guide while a route can still answer, even with no usable model", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      providers: {
        ...base.providers,
        list: async () =>
          (await base.providers.list()).map((account) => ({
            ...account,
            status: "Not connected" as const,
            usable: false,
            usable_models: [],
          })),
      },
    };
    renderChat("/chat", client);
    fireEvent.click(await within(await findChatList()).findByRole("button", { name: "New chat" }));

    expect(await screen.findByText("Write a message to start this chat.")).toBeTruthy();
    expect(screen.queryByTestId("chat-setup-guide")).toBeNull();
  });

  it("keeps the blank thread when something usable remains", async () => {
    renderChat("/chat", quick());
    const list = await findChatList();
    fireEvent.click(within(list).getByRole("button", { name: "New chat" }));

    expect(await screen.findByText("Write a message to start this chat.")).toBeTruthy();
    expect(screen.queryByTestId("chat-setup-guide")).toBeNull();
  });

  it("offers no unusable agent, route or model in the pickers", async () => {
    const base = quick();
    const routes = await base.gateway.routes();
    const client: ApiClient = {
      ...base,
      gateway: {
        ...base.gateway,
        routes: async () => routes.map((item) => (item.name === "chat" ? item : { ...item, usable: false })),
      },
      providers: {
        ...base.providers,
        list: async () => {
          const accounts = await base.providers.list();
          return accounts.map((account) =>
            account.provider === "anthropic"
              ? account
              : { ...account, status: "Key rejected" as const, usable: false, usable_models: [] },
          );
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("button", { name: "Copy reply" });

    const pill = screen.getByRole("button", { name: /Agent, route and model:/ });
    fireEvent.click(pill);
    const model = await screen.findByRole("menuitem", { name: "Model or route", hidden: true });
    fireEvent.mouseEnter(model);
    // Only the models of the account that still works are offered.
    expect(await screen.findByRole("menuitemradio", { name: "claude-3-7-sonnet", hidden: true })).toBeTruthy();
    expect(screen.queryByRole("menuitemradio", { name: "llama3.3:70b", hidden: true })).toBeNull();
    expect(screen.queryByRole("menuitemradio", { name: "deepseek-r1:14b", hidden: true })).toBeNull();
  });
});

describe("UPM-318 chat attachments", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("shows selected attachment chips, sends files with the message, and renders attachment badges", async () => {
    const base = quick();
    const sent: Array<{ id: string; body: string; files?: File[] }> = [];
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        send: async (id, body, picks) => {
          sent.push({ id, body, files: picks?.files });
          return base.chats.send(id, body, picks);
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("button", { name: "Copy reply" });

    const fileInput = screen.getByLabelText("Attach files") as HTMLInputElement;
    expect(fileInput.accept).toBe(".txt,.md,.pdf,.docx,.html,.htm,.png,.jpg,.jpeg,.webp,.gif");
    const mdFile = new File(["# Launch notes"], "notes.md", { type: "text/markdown" });
    fireEvent.change(fileInput, { target: { files: [mdFile] } });

    const chipList = screen.getByRole("list", { name: "Selected attachments" });
    expect(within(chipList).getByText("notes.md")).toBeTruthy();

    const box = await type("Please summarize");
    fireEvent.keyDown(box, { key: "Enter" });

    await waitFor(() => {
      expect(sent).toHaveLength(1);
    });
    expect(sent[0]?.body).toBe("Please summarize");
    expect(sent[0]?.files?.map((file) => file.name)).toEqual(["notes.md"]);
    expect(await within(messageLog()).findByText("notes.md")).toBeTruthy();
  });

  it("UPM-573 accepts images, blocks an over-5 MB image, and notes GIF limits", async () => {
    renderChat("/chat");
    await screen.findByRole("button", { name: "Copy reply" });
    const fileInput = screen.getByLabelText("Attach files") as HTMLInputElement;
    expect(fileInput.accept).toBe(".txt,.md,.pdf,.docx,.html,.htm,.png,.jpg,.jpeg,.webp,.gif");
    fireEvent.change(fileInput, { target: { files: [new File(["gif"], "motion.gif", { type: "image/gif" })] } });
    expect(screen.getByText("The model may only see the first frame of an animated GIF.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /remove.*motion\.gif/i }));
    expect(screen.queryByText("The model may only see the first frame of an animated GIF.")).toBeNull();
    fireEvent.change(fileInput, { target: { files: [new File([new Uint8Array((5 << 20) + 1)], "large.png", { type: "image/png" })] } });
    expect(screen.getByText("Each image must be 5 MB or smaller.")).toBeTruthy();
  });

  it("UPM-573 keeps image_id from the chat wire response", () => {
    const line = toChatLine({
      id: "line-1",
      role: "user",
      body: "see this",
      model: null,
      tokens: 0,
      cost_usd: null,
      at: "2026-12-25T00:00:00Z",
      attachments: [{ image_id: "image-1", name: "photo.png", mime: "image/png", size_bytes: 3 }],
    });
    expect(line.attachments?.[0]?.image_id).toBe("image-1");
  });

  it("UPM-573 renders an image preview that opens its protected image", async () => {
    const base = quick();
    const chat: Chat = {
      id: "chat-image",
      title: "Images",
      lines: [{
        id: "line-image", role: "user", body: "look", model: null, tokens: 0, cost_usd: null, at: "2026-12-25T00:00:00Z",
        attachments: [{ image_id: "image-1", name: "photo.png", mime: "image/png", size_bytes: 3 }],
      }],
    };
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async list() { return [{ id: chat.id, title: "Images", preview: "look", last_activity: "2026-12-25T00:00:00Z" }]; },
        async get() { return chat; },
      },
    };
    renderChat("/chat", client);
    const preview = await screen.findByRole("img", { name: "photo.png" });
    expect(preview.getAttribute("loading")).toBe("lazy");
    expect(preview.closest("a")?.getAttribute("href")).toBe("/api/chats/chat-image/images/image-1");
    expect(preview.closest("a")?.getAttribute("target")).toBe("_blank");
  });

  it("blocks send and shows an error when more than 10 files are selected", async () => {
    const base = quick();
    const sendSpy = vi.fn<ApiClient["chats"]["send"]>(base.chats.send);
    const client: ApiClient = {
      ...base,
      chats: { ...base.chats, send: sendSpy },
    };
    renderChat("/chat", client);
    await screen.findByRole("button", { name: "Copy reply" });

    const fileInput = screen.getByLabelText("Attach files") as HTMLInputElement;
    const eleven = Array.from({ length: 11 }, (_, i) => new File(["x"], `file-${i}.txt`, { type: "text/plain" }));
    fireEvent.change(fileInput, { target: { files: eleven } });

    expect(screen.getByText(/at most 10 files/i)).toBeTruthy();
    const box = await type("Too many files");
    fireEvent.keyDown(box, { key: "Enter" });
    expect(sendSpy).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Remove file-10.txt" }));
    expect(screen.queryByText(/at most 10 files/i)).toBeNull();
  });

  it("UPM-321: shows private_read caution banner in chat Share modal", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async getShare() {
          return {
            visibility: "private",
            private_read: true,
            members: [{ subject_type: "person", subject_id: "sam", name: "Sam Rivera", role: "owner" }],
          };
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });

    fireEvent.click(screen.getByRole("button", { name: "Share" }));
    const dialog = await screen.findByRole("dialog", { name: "Share" });
    expect(await within(dialog).findByText(/Earlier replies in this chat used personal memory or private knowledge/i)).toBeTruthy();
    expect(within(dialog).getByText(/branching this chat/i)).toBeTruthy();
  });

  it("UPM-321: shows 409 conflict inside chat Share modal without closing or signing out", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async putShare() {
          throw new BrainError(409, "a reply is already on its way");
        },
      },
    };
    const history = renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });

    fireEvent.click(screen.getByRole("button", { name: "Share" }));
    const dialog = await screen.findByRole("dialog", { name: "Share" });
    await within(dialog).findByRole("list", { name: "Who has access" });

    fireEvent.click(within(dialog).getByRole("radio", { name: "Everyone" }));
    const alert = await within(dialog).findByRole("alert");
    expect(alert.textContent).toContain("a reply is already on its way");
    expect(history.location.pathname).toBe("/chat");
    expect(screen.getByRole("dialog", { name: "Share" })).toBeTruthy();
  });

  it("UPM-321: shows read-only message when a non-owner opens the chat Share modal", async () => {
    const base = quick();
    const lee = async () => ({ ...(await base.me.current()), memberId: "lee" });
    const client: ApiClient = {
      ...base,
      session: { get: lee },
      me: { ...base.me, current: lee },
      chats: {
        ...base.chats,
        async getShare() {
          return {
            visibility: "private",
            private_read: false,
            members: [
              { subject_type: "person", subject_id: "sam", name: "Sam Rivera", role: "owner" },
              { subject_type: "person", subject_id: "lee", name: "Lee Chen", role: "editor" },
            ],
          };
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });

    fireEvent.click(screen.getByRole("button", { name: "Share" }));
    const dialog = await screen.findByRole("dialog", { name: "Share" });
    expect(await within(dialog).findByText(/Only the owner can change who has access\./)).toBeTruthy();
  });

  it("UPM-321: renders default Upmo avatar with author name when author_avatar is null", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async get(id): Promise<Chat> {
          const chat = await base.chats.get(id);
          return {
            ...chat,
            lines: chat.lines.map((line) =>
              line.role === "user"
                ? { ...line, author_id: "u-ada", author_name: "Ada Lovelace", author_avatar: null }
                : line,
            ),
          };
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const log = messageLog();
    expect(await within(log).findByText("Ada Lovelace")).toBeTruthy();
    expect(within(log).getByRole("img", { name: "Ada Lovelace" })).toBeTruthy();
  });

  it("UPM-415: renders author avatar image when author_avatar is set and falls back on error", async () => {
    const base = quick();
    const avatarUrl = "/api/users/u-ada/avatar?v=01990000-0000-7000-8000-000000000001";
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async get(id): Promise<Chat> {
          const chat = await base.chats.get(id);
          return {
            ...chat,
            lines: chat.lines.map((line) =>
              line.role === "user"
                ? { ...line, author_id: "u-ada", author_name: "Ada Lovelace", author_avatar: avatarUrl }
                : line,
            ),
          };
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const log = messageLog();
    const img = (await within(log).findByRole("img", { name: "Ada Lovelace" })) as HTMLImageElement;
    expect(img.className).toContain("chat-user-avatar-img");
    expect(img.getAttribute("src")).toBe(avatarUrl);

    fireEvent.error(img);
    await waitFor(() => {
      expect(log.querySelector("img.chat-user-avatar-img")).toBeNull();
    });
    expect(within(log).getByRole("img", { name: "Ada Lovelace" })).toBeTruthy();
  });
});

describe("UPM-319 stop, retry and branch", () => {
  afterEach(() => {
    cleanup();
  });

  it("TestWebStopButtonAndStoppedLineRetry", async () => {
    const stop = vi.fn<ApiClient["chats"]["stop"]>(async () => {});
    const retry = vi.fn<ApiClient["chats"]["retry"]>(async () => {});
    let stopped = false;
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async get(id) {
          const chat = await base.chats.get(id);
          if (id !== "roadmap-priorities") return chat;
          const user = chat.lines.filter((line) => line.role === "user");
          if (!stopped) return { ...chat, lines: user };
          return {
            ...chat,
            lines: [
              ...user,
              {
                id: "stopped-1",
                role: "assistant",
                body: "partial answer",
                model: "m1",
                tokens: 4,
                cost_usd: null,
                at: "2026-11-23T02:15:00.000Z",
                status: "stopped",
              },
            ],
          };
        },
        async stop(id) {
          stopped = true;
          await stop(id);
        },
        retry,
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    fireEvent.click(await screen.findByRole("button", { name: "Stop" }));
    await waitFor(() => expect(stop).toHaveBeenCalledWith("roadmap-priorities"));
    expect(await screen.findByText("partial answer")).toBeTruthy();
    const retries = screen.getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);
    await waitFor(() => expect(retry).toHaveBeenCalledWith("roadmap-priorities", "stopped-1", expect.anything()));
    await settle();
    expect(toaster().children).toHaveLength(0);
  });

  it("TestWebRetryDoneAndBranchEarlierTurn", async () => {
    const retry = vi.fn<ApiClient["chats"]["retry"]>(async () => {});
    const branch = vi.fn<ApiClient["chats"]["branch"]>(async () => ({
      id: "branched-chat",
      title: "Branched chat",
      preview: "earlier",
      last_activity: "2026-11-23T02:15:00.000Z",
    }));
    let branched = false;
    let answered = false;
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async list(query) {
          const items = await base.chats.list(query);
          if (!branched) return items;
          return [
            {
              id: "branched-chat",
              title: "Branched chat",
              preview: "earlier",
              last_activity: "2026-11-23T02:15:00.000Z",
            },
            ...items,
          ];
        },
        async get(id) {
          if (id === "roadmap-priorities" && answered) {
            const chat = await base.chats.get(id);
            // A later turn follows, so the fresh answer is an earlier reply to branch from (user lines offer no Branch, UPM-540).
            return {
              ...chat,
              lines: [
                chat.lines[0],
                retriedReply("roadmap-3", "A fresh answer.", "done"),
                { id: "roadmap-4", role: "user", body: "And then?", model: null, tokens: 1, cost_usd: null, at: "2026-11-23T02:16:00.000Z" },
                { ...retriedReply("roadmap-5", "Then ship it.", "done"), reply_to: "roadmap-4" },
              ],
            };
          }
          if (id === "branched-chat") {
            return {
              id,
              title: "Branched chat",
              lines: [
                {
                  id: "b1",
                  role: "user",
                  body: "branched turn",
                  model: null,
                  tokens: 1,
                  cost_usd: null,
                  at: "2026-11-23T02:15:00.000Z",
                },
              ],
              can_edit: true,
              can_delete: true,
            };
          }
          return base.chats.get(id);
        },
        retry,
        async branch(id, lineId, opts) {
          branched = true;
          return branch(id, lineId, opts);
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" });
    const log = messageLog();
    const retries = within(log).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);
    await waitFor(() => expect(retry).toHaveBeenCalledWith("roadmap-priorities", "roadmap-2", expect.anything()));
    // The retried reply waits until its replacement is stored, then Branch is offered again.
    answered = true;
    expect(await within(log).findByText("A fresh answer.")).toBeTruthy();
    fireEvent.click(within(log).getByRole("button", { name: "Branch from here" }));
    await waitFor(() =>
      expect(branch).toHaveBeenCalledWith(
        "roadmap-priorities",
        "roadmap-3",
        expect.objectContaining({ retry: false }),
      ),
    );
    expect(await screen.findByRole("heading", { level: 2, name: "Branched chat" })).toBeTruthy();
    expect(screen.getByText("branched turn")).toBeTruthy();
    expect(toaster().children).toHaveLength(0);
  });
});

/** An assistant reply to the roadmap chat's user line. */
function retriedReply(id: string, body: string, status: "done" | "stopped" | "failed") {
  return {
    id,
    role: "assistant" as const,
    body,
    model: "m1",
    tokens: 4,
    cost_usd: null,
    at: "2026-11-23T02:15:00.000Z",
    status,
    reply_to: "roadmap-1",
  };
}

describe("UPM-539 retry waits the same for every reply", () => {
  afterEach(() => {
    cleanup();
  });

  /** The stub, with the roadmap chat's thread read from lines() and retry answered by retry. */
  function retryClient(lines: () => ReturnType<typeof retriedReply>[], retry: ApiClient["chats"]["retry"]): ApiClient {
    const base = quick();
    return {
      ...base,
      chats: {
        ...base.chats,
        async get(id) {
          const chat = await base.chats.get(id);
          return id === "roadmap-priorities" ? { ...chat, lines: [chat.lines[0], ...lines()] } : chat;
        },
        retry,
      },
    };
  }

  async function clickLastRetry() {
    const log = messageLog();
    const retries = within(log).getAllByRole("button", { name: "Retry" });
    fireEvent.click(retries[retries.length - 1]);
    return log;
  }

  it("retried stopped reply shows waiting state and reconciles", async () => {
    let answered = false;
    const retry = vi.fn<ApiClient["chats"]["retry"]>(async () => {});
    renderChat(
      "/chat",
      retryClient(
        () => [answered ? retriedReply("roadmap-3", "Full answer", "done") : retriedReply("stopped-1", "partial answer", "stopped")],
        retry,
      ),
    );
    expect(await screen.findByText("partial answer")).toBeTruthy();
    const log = await clickLastRetry();
    await waitFor(() => expect(retry).toHaveBeenCalledWith("roadmap-priorities", "stopped-1", expect.anything()));
    expect(await within(log).findByText("Thinking")).toBeTruthy();
    expect(within(log).queryByText("partial answer")).toBeNull();
    expect(log.getAttribute("aria-busy")).toBe("true");

    answered = true;
    expect(await within(log).findByText("Full answer")).toBeTruthy();
    expect(within(log).queryByText("partial answer")).toBeNull();
    await waitFor(() => expect(within(log).queryByText("Thinking")).toBeNull());
    expect(log.getAttribute("aria-busy")).toBe("false");
  });

  it("a retried done reply whose replacement failed shows both, as a refresh does", async () => {
    let failed = false;
    const retry = vi.fn<ApiClient["chats"]["retry"]>(async () => {});
    const first = retriedReply("done-1", "First answer", "done");
    renderChat("/chat", retryClient(() => (failed ? [first, retriedReply("failed-2", "No model could answer.", "failed")] : [first]), retry));
    expect(await screen.findByText("First answer")).toBeTruthy();
    const log = await clickLastRetry();
    await waitFor(() => expect(retry).toHaveBeenCalledWith("roadmap-priorities", "done-1", expect.anything()));
    expect(await within(log).findByText("Thinking")).toBeTruthy();
    expect(within(log).queryByText("First answer")).toBeNull();

    failed = true;
    expect(await within(log).findByText("No model could answer.")).toBeTruthy();
    expect(within(log).getByText("First answer")).toBeTruthy();
    await waitFor(() => expect(within(log).queryByText("Thinking")).toBeNull());
    expect(log.getAttribute("aria-busy")).toBe("false");
  });

  it("switching chats ends the wait for a retried reply", async () => {
    const retry = vi.fn<ApiClient["chats"]["retry"]>(async () => {});
    renderChat("/chat", retryClient(() => [retriedReply("done-1", "First answer", "done")], retry));
    expect(await screen.findByText("First answer")).toBeTruthy();
    const log = await clickLastRetry();
    await waitFor(() => expect(retry).toHaveBeenCalledTimes(1));
    expect(await within(log).findByText("Thinking")).toBeTruthy();
    expect(within(log).queryByText("First answer")).toBeNull();

    const list = await findChatList();
    fireEvent.click(within(list).getByRole("button", { name: /Research summary/ }));
    expect(await screen.findByRole("heading", { level: 2, name: "Research summary" })).toBeTruthy();
    fireEvent.click(within(list).getByRole("button", { name: /Roadmap priorities/ }));
    expect(await within(messageLog()).findByText("First answer")).toBeTruthy();
    expect(within(messageLog()).queryByText("Thinking")).toBeNull();
  });

  it("a refused retry shows the reply again with the reason", async () => {
    let refuse: (error: Error) => void = () => {};
    const retry = vi.fn<ApiClient["chats"]["retry"]>(
      () =>
        new Promise<void>((_, reject) => {
          refuse = reject;
        }),
    );
    renderChat("/chat", retryClient(() => [retriedReply("done-1", "First answer", "done")], retry));
    expect(await screen.findByText("First answer")).toBeTruthy();
    const log = await clickLastRetry();
    await waitFor(() => expect(retry).toHaveBeenCalledTimes(1));
    expect(await within(log).findByText("Thinking")).toBeTruthy();
    expect(within(log).queryByText("First answer")).toBeNull();

    await act(async () => {
      refuse(new BrainError(409, "a reply is already on its way"));
    });
    expect(await within(log).findByText("First answer")).toBeTruthy();
    expect(await screen.findByText("A reply is already under way in this chat.")).toBeTruthy();
    await waitFor(() => expect(within(log).queryByText("Thinking")).toBeNull());
  });
});

describe("UPM-531 chat reads that fail", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  const emptyText = "Write a message to start this chat.";

  async function sendDisabled() {
    await type("Hello");
    return screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled") === "true";
  }

  it("shows the chat loading, not the empty thread, and blocks Send", async () => {
    const base = quick();
    const get = () => new Promise<Chat>(() => {});
    renderChat("/chat", { ...base, chats: { ...base.chats, get } });
    expect(await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" })).toBeTruthy();
    expect(within(messageLog()).getByText("Loading chat")).toBeTruthy();
    expect(screen.queryByText(emptyText)).toBeNull();
    expect(await sendDisabled()).toBe(true);
  });

  it("says a chat that is not found could not be loaded, blocks Send, and Retry loads it", async () => {
    const base = quick();
    let failing = true;
    const get: ApiClient["chats"]["get"] = async (id) => {
      if (failing) throw new BrainError(404, "not found");
      return base.chats.get(id);
    };
    renderChat("/chat", { ...base, chats: { ...base.chats, get } });
    const alert = await within(await screen.findByRole("log", { name: "Messages" })).findByRole("alert");
    expect(alert.textContent).toBe("This chat could not be loaded.Retry");
    expect(screen.queryByText(emptyText)).toBeNull();
    expect(await sendDisabled()).toBe(true);

    failing = false;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(within(messageLog()).queryByRole("alert")).toBeNull());
    expect(
      within(messageLog()).getByText("Summarize the launch notes and highlight anything that needs a decision."),
    ).toBeTruthy();
    expect(screen.getByRole("button", { name: "Send" }).getAttribute("aria-disabled")).toBeNull();
  });

  it("says chat is not available when the list fails, blocks Send, and Retry recovers", async () => {
    const base = quick();
    let failing = true;
    const list: ApiClient["chats"]["list"] = async (query) => {
      if (failing) throw new BrainError(403, "forbidden");
      return base.chats.list(query);
    };
    renderChat("/chat", { ...base, chats: { ...base.chats, list } });
    const alert = await within(await screen.findByRole("log", { name: "Messages" })).findByRole("alert");
    expect(alert.textContent).toBe("Chat is not available right now.Retry");
    expect(screen.queryByText(emptyText)).toBeNull();
    expect(await sendDisabled()).toBe(true);

    failing = false;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("heading", { level: 2, name: "Roadmap priorities" })).toBeTruthy();
    await waitFor(() => expect(within(messageLog()).queryByRole("alert")).toBeNull());
  });

  it("leaves no null in the shared lists when they fail, so Models still opens", async () => {
    const base = quick();
    let routeCalls = 0;
    const down = async (): Promise<never> => {
      throw new BrainError(500, "internal");
    };
    const routes = async (): Promise<never> => {
      routeCalls += 1;
      return down();
    };
    const history = renderChat("/chat", {
      ...base,
      gateway: { ...base.gateway, routes },
      agents: { ...base.agents, list: down },
      providers: { ...base.providers, list: down },
    });
    await waitFor(() => expect(routeCalls).toBeGreaterThan(0));
    act(() => {
      history.push("/settings/models");
    });
    expect(await screen.findByText("Routes could not be loaded.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(screen.getByText("Models could not be loaded.")).toBeTruthy();
  });

  it("sends a signed-out person to log in when the routes read says unauthorized", async () => {
    const base = quick();
    const routes = async (): Promise<never> => {
      throw new BrainError(401, "unauthorized");
    };
    renderChat("/chat", { ...base, gateway: { ...base.gateway, routes } });
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
  });
});

describe("UPM-540 chat message chrome", () => {
  afterEach(() => {
    cleanup();
  });

  it("shows no tokens, cost or Retry under a user line, and keeps them on the reply", async () => {
    renderChat();
    await screen.findByRole("button", { name: "Copy reply" });
    const log = messageLog();
    const user = within(log)
      .getByText("Summarize the launch notes and highlight anything that needs a decision.")
      .closest(".upmo-chat-msg") as HTMLElement;
    expect(user.querySelector(".upmo-chat-msg__meta")).toBeNull();
    expect(within(log).queryByText(/^18 tokens/)).toBeNull();
    expect(within(log).getByText(/ · 184 tokens · /)).toBeTruthy();
    expect(within(log).getAllByRole("button", { name: "Retry" })).toHaveLength(1);
  });
});

describe("UPM-356 a reply stopped by a spend limit", () => {
  afterEach(() => {
    cleanup();
  });

  const raise = "You can raise it in workspace settings.";
  const ask = "Someone who manages workspace settings can raise it.";
  const resets = "It resets on January 1.";

  /** The roadmap chat answered by one failed reply with attempts, read by a person of view. */
  function limitClient(attempts: ChatAttempt[], view: "admin" | "member", body = "") {
    const base = quick();
    const session = { answered: false };
    const client: ApiClient = {
      ...base,
      session: {
        async get() {
          const user = { ...(await base.session.get()), view };
          session.answered = true;
          return user;
        },
      },
      chats: {
        ...base.chats,
        async get(id) {
          const chat = await base.chats.get(id);
          if (id !== "roadmap-priorities") return chat;
          return { ...chat, lines: [chat.lines[0], { ...retriedReply("limit-1", body, "failed"), attempts }] };
        },
      },
    };
    return { client, session };
  }

  async function limitShown(attempts: ChatAttempt[], view: "admin" | "member", body = "") {
    const { client, session } = limitClient(attempts, view, body);
    renderChat("/chat", client);
    await waitFor(() => expect(session.answered).toBe(true));
    await waitFor(() => expect(messageLog().querySelector(".chat-failed")).not.toBeNull());
    return messageLog();
  }

  const limitText = (log: HTMLElement) => log.querySelector(".chat-limit")?.textContent;

  for (const [limit, words] of [
    ["person", "You reached your monthly spend limit."],
    ["workspace", "The workspace reached its monthly spend limit."],
  ] as const) {
    it(`says a ${limit} limit stopped the reply, who can raise it and when it resets`, async () => {
      const attempts: ChatAttempt[] = [{ model: "", reason: "spend limit reached", limit, resets_on: "2027-01-01" }];
      let log = await limitShown(attempts, "member");
      await waitFor(() => expect(limitText(log)).toBe(`${words} ${ask} ${resets}`));
      expect(within(log).queryByRole("link", { name: "workspace settings" })).toBeNull();
      expect(log.querySelector(".chat-attempts")).toBeNull();
      cleanup();

      log = await limitShown(attempts, "admin");
      await waitFor(() => expect(limitText(log)).toBe(`${words} ${raise} ${resets}`));
      expect(within(log).getByRole("link", { name: "workspace settings" }).getAttribute("href")).toBe("/admin/workspace");
    });
  }

  it("says a ceiling is set outside the workspace, with no one to raise it", async () => {
    const attempts: ChatAttempt[] = [{ model: "", reason: "spend limit reached", limit: "ceiling", resets_on: "2027-01-01" }];
    const words = `The workspace reached its monthly spend limit. This limit is set outside the workspace. ${resets}`;
    for (const view of ["member", "admin"] as const) {
      const log = await limitShown(attempts, view);
      await waitFor(() => expect(limitText(log)).toBe(words));
      expect(within(log).queryByRole("link", { name: "workspace settings" })).toBeNull();
      cleanup();
    }
  });

  it("keeps the models tried before the limit and the partial text", async () => {
    const log = await limitShown(
      [
        { model: "m1", reason: "timed out" },
        { model: "m2", reason: "spend limit reached", limit: "person", resets_on: "2027-01-01" },
      ],
      "member",
      "Partial answer",
    );
    await waitFor(() => expect(limitText(log)).toBe(`You reached your monthly spend limit. ${ask} ${resets}`));
    expect(log.querySelector(".chat-attempts")?.textContent).toBe("Tried m1 (timed out).");
    expect(within(log).getByText("Partial answer")).toBeTruthy();
  });

  it("reads a failed line with no limit as before", async () => {
    const log = await limitShown([{ model: "m1", reason: "timed out" }, { model: "m2", reason: "spend limit reached" }], "admin");
    expect(log.querySelector(".chat-attempts")?.textContent).toBe("Tried m1 (timed out), then m2 (spend limit reached).");
    expect(log.querySelector(".chat-limit")).toBeNull();
  });
});

describe("chat reply markdown and icon actions", () => {
  afterEach(() => {
    cleanup();
  });

  it("renders assistant replies as Markdown and keeps Copy reply working", async () => {
    const base = quick();
    const md = "Intro:\n\n- **First** item\n- Second item";
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async get(id) {
          const chat = await base.chats.get(id);
          if (id !== "roadmap-priorities") return chat;
          return { ...chat, lines: [chat.lines[0], retriedReply("md-1", md, "done")] };
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("button", { name: "Copy reply" });
    const log = messageLog();
    const strong = log.querySelector(".artifact-markdown strong");
    expect(strong?.textContent).toBe("First");
    expect(log.querySelectorAll(".artifact-markdown ul li")).toHaveLength(2);
    expect(within(log).queryByText(/\*\*First\*\*/)).toBeNull();
  });

  it("renders Retry as an icon-focused button without visible text", async () => {
    renderChat();
    await screen.findByRole("button", { name: "Copy reply" });
    const log = messageLog();
    const retry = within(log).getByRole("button", { name: "Retry" });
    expect(retry.textContent?.trim()).toBe("");
    expect(retry.querySelector("svg")).toBeTruthy();
  });

  it("renders input/output tokens and response duration on the meta row and Copy message on user lines", async () => {
    const base = quick();
    const client: ApiClient = {
      ...base,
      chats: {
        ...base.chats,
        async get(id) {
          const chat = await base.chats.get(id);
          if (id !== "roadmap-priorities") return chat;
          return {
            ...chat,
            lines: [
              chat.lines[0],
              {
                ...retriedReply("meta-1", "Done.", "done"),
                model: "deepseek-v4.1-flash:free",
                input_tokens: 24200,
                output_tokens: 1100,
                duration_ms: 28100,
                cost_usd: 0,
              },
            ],
          };
        },
      },
    };
    renderChat("/chat", client);
    await screen.findByRole("button", { name: "Copy reply" });
    const log = messageLog();
    expect(within(log).getByText("deepseek-v4.1-flash:free · 24.2k→1.1k tok · 28.1s · US$0.00")).toBeTruthy();
    expect(within(log).getByRole("button", { name: "Copy message" })).toBeTruthy();
  });
});

/** Monthly limits with nothing set and nothing spent, but for own. */
function monthLimits(own: Partial<UsageLimits["own"]> = {}): UsageLimits {
  return {
    period_start: "2026-12-01",
    own: { limit_micro_usd: null, workspace_limit_micro_usd: null, spent_micro_usd: 0, held_micro_usd: 0, ...own },
  };
}

/** The stub with the roadmap chat answered by these replies, read by a person with these limits. */
async function meterClient(
  replies: Partial<ChatLine>[],
  options: { own?: Partial<UsageLimits["own"]>; view?: "admin" | "member"; pricing?: ApiClient["providers"]["pricing"] } = {},
): Promise<ApiClient> {
  const base = createStubApi({ replyDelayMs: 0, usageLimits: monthLimits(options.own) });
  if (options.view) await base.me.viewAs(options.view);
  return {
    ...base,
    providers: { ...base.providers, ...(options.pricing ? { pricing: options.pricing } : {}) },
    chats: {
      ...base.chats,
      async get(id) {
        const chat = await base.chats.get(id);
        if (id !== "roadmap-priorities") return chat;
        const lines = replies.map((extra, index): ChatLine => ({ ...retriedReply(`r${index}`, "Done.", "done"), ...extra }));
        return { ...chat, lines: [chat.lines[0]!, ...lines] };
      },
    },
  };
}

/** Example 1.a: a reply with every detail. */
const fullReply: Partial<ChatLine> = {
  tokens: 185,
  input_tokens: 100,
  output_tokens: 50,
  cache_read: 25,
  cache_write: 10,
  reasoning: 15,
  context_tokens: 185,
  cost_micro_usd: 17,
  cost_usd: 0.000017,
  price_source: "provider",
  estimated: false,
};

/** Example 3.a: the last model call filled 41,000 of a 200,000 window. */
const contextReply: Partial<ChatLine> = { ...fullReply, context_tokens: 41_000, context_window: 200_000 };

async function openDetail() {
  fireEvent.click(await screen.findByRole("button", { name: "Reply details" }));
  return screen.findByRole("dialog", { name: "Reply details" });
}

const detailWords = (detail: HTMLElement) => [...detail.querySelectorAll("li")].map((item) => item.textContent);

const workspaceMeter = () => screen.queryByRole("group", { name: "Workspace monthly limit" });
const ownMeter = () => screen.queryByRole("group", { name: "Your monthly limit" });

describe("UPM-550 reply detail", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("UPM-550 1.a shows the short meta row and every count, the exact cost and its source in the detail", async () => {
    renderChat("/chat", await meterClient([fullReply]));
    expect(await screen.findByText("m1 · 100→50 tok · Under US$0.0001")).toBeTruthy();
    expect(detailWords(await openDetail())).toEqual([
      "Input tokens: 100",
      "Output tokens: 50",
      "Reasoning tokens: 15",
      "Reasoning is part of output",
      "Cache read: 25",
      "Cache write: 10",
      "Total tokens: 185",
      "Context tokens: 185",
      "Cost: US$0.000017",
      "State: Exact",
      "Price source: Provider",
    ]);
  });

  it("UPM-550 1.a reads a real zero as 0 and a missing count as Unavailable, with no total from a part", async () => {
    renderChat("/chat", await meterClient([{ input_tokens: 0, output_tokens: 50, cache_read: 0 }]));
    const words = detailWords(await openDetail());
    expect(words).toEqual([
      "Input tokens: 0",
      "Output tokens: 50",
      "Reasoning tokens: Unavailable",
      "Cache read: 0",
      "Cache write: Unavailable",
      "Context tokens: Unavailable",
      "Cost: Unknown",
      "State: Unknown",
    ]);
  });

  it("UPM-550 1.c shows an unknown cost as Unknown in the row and the detail, with no source", async () => {
    renderChat("/chat", await meterClient([{ cost_usd: null, cost_micro_usd: null, price_source: null }]));
    expect(await screen.findByText("m1 · 4 tokens · Unknown")).toBeTruthy();
    expect(detailWords(await openDetail())).toEqual(["Token breakdown unavailable", "Cost: Unknown", "State: Unknown"]);
    expect(document.body.textContent).not.toMatch(/\$0\.00/);
  });

  it("UPM-550 1.d is a closed native button that names what it opens, and Escape closes it and returns focus", async () => {
    renderChat("/chat", await meterClient([fullReply]));
    const button = await screen.findByRole("button", { name: "Reply details" });
    // A native button is what turns Enter and Space into this click; e2e/chat.mjs presses the keys.
    expect(button.tagName).toBe("BUTTON");
    expect(button.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("dialog", { name: "Reply details" })).toBeNull();

    const detail = await openDetail();
    expect(button.getAttribute("aria-expanded")).toBe("true");
    expect(button.getAttribute("aria-controls")).toBe(detail.id);
    await waitFor(() => expect(detail.contains(document.activeElement)).toBe(true));

    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Reply details" })).toBeNull());
    expect(button.getAttribute("aria-expanded")).toBe("false");
    await waitFor(() => expect(document.activeElement).toBe(button));
  });

  it.each([
    ["override", "Exact", "Override", "US$0.000017"],
    ["provider", "Exact", "Provider", "US$0.000017"],
    ["provider_list", "Exact", "Provider list", "US$0.000017"],
    ["models_dev", "Exact", "Models.dev", "US$0.000017"],
    ["estimate", "Estimated", "Estimate", "US$0.000017"],
    ["not_billed", "Not billed", "Not billed", "US$0.00"],
    [null, "Exact", "Legacy price", "US$0.000017"],
  ] as const)("UPM-550 2.a words the price source %s", async (source, state, label, cost) => {
    const micro = source === "not_billed" ? null : 17;
    const line = { ...fullReply, price_source: source, cost_micro_usd: micro, cost_usd: null, estimated: source === "estimate" };
    renderChat("/chat", await meterClient([line]));
    expect(await screen.findByText(`m1 · 100→50 tok · ${source === "not_billed" ? "US$0.00" : "Under US$0.0001"}`)).toBeTruthy();
    expect(detailWords(await openDetail()).slice(-3)).toEqual([`Cost: ${cost}`, `State: ${state}`, `Price source: ${label}`]);
  });

  it("UPM-550 3.b keeps the row, the detail and the actions on a stopped reply", async () => {
    renderChat("/chat", await meterClient([{ ...contextReply, status: "stopped", body: "" }]));
    expect(await screen.findByText("Reply stopped.")).toBeTruthy();
    expect(screen.getByText("m1 · 100→50 tok · Under US$0.0001")).toBeTruthy();
    expect(within(messageLog()).getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(await screen.findByText("Context: 41,000 / 200,000 (20%)")).toBeTruthy();
    expect(detailWords(await openDetail())).toContain("Context tokens: 41,000");
  });

  it("UPM-550 3.b keeps the row and the detail on a failed reply, which gives the header no context", async () => {
    const attempts: ChatAttempt[] = [{ model: "m1", reason: "timed out" }];
    renderChat("/chat", await meterClient([{ ...contextReply, status: "failed", attempts }], { own: { limit_micro_usd: 0 } }));
    expect(await screen.findByText("Tried m1 (timed out).")).toBeTruthy();
    expect(screen.getByText("m1 · 100→50 tok · Under US$0.0001")).toBeTruthy();
    expect(detailWords(await openDetail())).toContain("Context tokens: 41,000");
    // The limit meter shows, so the header has drawn what it has.
    expect(await screen.findByText("Monthly limit reached")).toBeTruthy();
    expect(screen.queryByText(/^Context:/)).toBeNull();
  });

  it("UPM-550 3.b says a failed reply without usage has no token breakdown, and its cost state", async () => {
    renderChat("/chat", await meterClient([{ status: "failed", model: null, tokens: 0 }]));
    expect(await screen.findByText("Upmo · 0 tokens · Unknown")).toBeTruthy();
    expect(detailWords(await openDetail())).toEqual(["Token breakdown unavailable", "Cost: Unknown", "State: Unknown"]);
  });

  it("UPM-550 3.b gives a pending reply neither the row nor the detail", async () => {
    renderChat("/chat", await meterClient([{ ...contextReply, status: "pending", body: "Half" }], { own: { limit_micro_usd: 0 } }));
    expect(await screen.findByText("Half")).toBeTruthy();
    expect(await screen.findByText("Monthly limit reached")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Reply details" })).toBeNull();
    expect(screen.queryByText(/tok ·/)).toBeNull();
    expect(screen.queryByText(/^Context:/)).toBeNull();
  });
});

describe("UPM-550 header meters", () => {
  const pinned = "provider-anthropic/claude-3-7-sonnet";
  const window = (context_window?: number): ModelPricing => ({
    model: "claude-3-7-sonnet",
    rates: { input: null, output: null, cache_read: null, cache_write: null },
    sources: { input: "none", output: "none", cache_read: "none", cache_write: "none" },
    warnings: [],
    ...(context_window === undefined ? {} : { context_window }),
  });
  const remember = (target: string) => localStorage.setItem("upmo.chat.picks", JSON.stringify({ agent: "auto", target }));

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("UPM-550 3.a shows the last call's context against the reply's window", async () => {
    renderChat("/chat", await meterClient([contextReply]));
    expect(await screen.findByText("Context: 41,000 / 200,000 (20%)")).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Context used" }).getAttribute("aria-valuenow")).toBe("20");
  });

  it("UPM-550 3.a shows the sample chats' own context", async () => {
    renderChat();
    const list = await findChatList();
    fireEvent.click(await within(list).findByRole("button", { name: /Research summary/ }));
    expect(await screen.findByText("Context: 97 / 200,000 (0%)")).toBeTruthy();
  });

  it("UPM-550 2.c measures against the pinned model's window, read by account and model", async () => {
    remember(pinned);
    const pricing = vi.fn<ApiClient["providers"]["pricing"]>(async () => window(400_000));
    // The pin gives the window, so the reply needs none of its own.
    renderChat("/chat", await meterClient([{ ...contextReply, context_window: null }], { pricing }));
    expect(await screen.findByText("Context: 41,000 / 400,000 (10%)")).toBeTruthy();
    expect(pricing).toHaveBeenCalledWith("provider-anthropic", "claude-3-7-sonnet");
  });

  it.each([
    ["auto", "Auto"],
    ["route:chat", "chat"],
  ])("UPM-550 2.c reads no price for %s and keeps the reply's window", async (target, label) => {
    remember(target);
    const pricing = vi.fn<ApiClient["providers"]["pricing"]>(async () => window(400_000));
    renderChat("/chat", await meterClient([contextReply], { pricing }));
    expect(await screen.findByText("Context: 41,000 / 200,000 (20%)")).toBeTruthy();
    expect(await screen.findByRole("button", { name: `Agent, route and model: Auto · ${label}` })).toBeTruthy();
    expect(pricing).not.toHaveBeenCalled();
  });

  it.each([
    ["is loading", () => new Promise<ModelPricing>(() => {})],
    ["is refused", () => Promise.reject(new BrainError(403, "forbidden"))],
    ["has no window", async () => window()],
    ["has a zero window", async () => window(0)],
  ])("UPM-550 2.c hides the context while the pin's price %s, never the reply's window", async (_, read) => {
    remember(pinned);
    const pricing = vi.fn<ApiClient["providers"]["pricing"]>(read);
    renderChat("/chat", await meterClient([contextReply], { pricing, own: { limit_micro_usd: 0 } }));
    await waitFor(() => expect(pricing).toHaveBeenCalled());
    expect(await screen.findByText("Monthly limit reached")).toBeTruthy();
    await act(async () => {});
    expect(screen.queryByText(/^Context:/)).toBeNull();
  });

  it("UPM-550 2.c hides the context until the provider list says whether a remembered pin is there", async () => {
    remember(pinned);
    const client = await meterClient([contextReply], { pricing: async () => window(400_000), own: { limit_micro_usd: 0 } });
    let answer: () => void = () => {};
    const held = new Promise<void>((resolve) => {
      answer = resolve;
    });
    const list = client.providers.list;
    client.providers = {
      ...client.providers,
      list: async () => {
        await held;
        return list();
      },
    };
    renderChat("/chat", client);
    expect(await screen.findByText("Monthly limit reached")).toBeTruthy();
    expect(await screen.findByText("Done.")).toBeTruthy();
    expect(screen.queryByText(/^Context:/)).toBeNull();
    answer();
    expect(await screen.findByText("Context: 41,000 / 400,000 (10%)")).toBeTruthy();
  });

  it.each([
    [80_000_000, 0, "80% of your monthly limit used"],
    [95_000_000, 0, "95% of your monthly limit used"],
    [99_600_000, 0, "99% of your monthly limit used"],
    [79_000_000, 1_000_000, "80% of your monthly limit usedUS$1.00 is held for calls in progress"],
    [100_000_000, 0, "Monthly limit reached"],
  ])("UPM-550 4.a words %i spent and %i held of the person's limit", async (spent, held, words) => {
    const own = { limit_micro_usd: 100_000_000, spent_micro_usd: spent, held_micro_usd: held };
    renderChat("/chat", await meterClient([contextReply], { own, view: "member" }));
    await waitFor(() => expect(ownMeter()?.textContent).toBe(words));
  });

  it("UPM-550 4.a says nothing one micro-dollar below 80%", async () => {
    const own = { limit_micro_usd: 100_000_000, spent_micro_usd: 79_999_999, workspace_band: "80%" as const };
    renderChat("/chat", await meterClient([contextReply], { own, view: "member" }));
    // The band shows once the limits are read, so the person's meter had its turn.
    expect(await screen.findByText("Workspace monthly limit warning")).toBeTruthy();
    expect(ownMeter()).toBeNull();
  });

  it("UPM-550 4.b 5.b shows the workspace's figures to a person who may view usage", async () => {
    const own = { workspace_limit_micro_usd: 200_000_000, workspace_spent_micro_usd: 160_000_000, workspace_held_micro_usd: 0, workspace_band: "80%" as const };
    renderChat("/chat", await meterClient([contextReply], { own }));
    await waitFor(() => expect(workspaceMeter()?.textContent).toBe("Workspace: US$160.00 / US$200.00 (80%)"));
  });

  it("UPM-550 4.b counts what is held, and trusts the figures when the band is left out", async () => {
    const own = { workspace_limit_micro_usd: 100_000_000, workspace_spent_micro_usd: 79_000_000, workspace_held_micro_usd: 1_000_000 };
    renderChat("/chat", await meterClient([contextReply], { own }));
    await waitFor(() =>
      expect(workspaceMeter()?.textContent).toBe("Workspace: US$80.00 / US$100.00 (80%)US$1.00 is held for calls in progress"),
    );
  });

  it("UPM-550 4.b a reached band wins over lower figures, which still show", async () => {
    const own = { workspace_limit_micro_usd: 100_000_000, workspace_spent_micro_usd: 70_000_000, workspace_held_micro_usd: 0, workspace_band: "reached" as const };
    renderChat("/chat", await meterClient([contextReply], { own }));
    await waitFor(() =>
      expect(workspaceMeter()?.textContent).toBe("Workspace monthly limit reachedWorkspace: US$70.00 / US$100.00 (70%)"),
    );
  });

  it("UPM-550 4.b says a reached workspace limit without figures when there are none", async () => {
    renderChat("/chat", await meterClient([contextReply], { own: { workspace_band: "reached" } }));
    await waitFor(() => expect(workspaceMeter()?.textContent).toBe("Workspace monthly limit reached"));
  });

  it.each([
    ["80%", "Workspace monthly limit warning"],
    ["reached", "Workspace monthly limit reached"],
  ] as const)("UPM-550 4.c 5.b shows a member the %s band in words, with no figure", async (band, words) => {
    // The brain sends a member the workspace's cap, so the meter must leave it out by itself.
    const own = { workspace_limit_micro_usd: 200_000_000, workspace_spent_micro_usd: 160_000_000, workspace_held_micro_usd: 5_000_000, workspace_band: band };
    renderChat("/chat", await meterClient([contextReply], { own, view: "member" }));
    await waitFor(() => expect(workspaceMeter()?.textContent).toBe(words));
    expect(workspaceMeter()?.outerHTML).not.toMatch(/\$|%|160|200|165/);
  });

  it("UPM-550 4.c hides the workspace meter from a member below the band, and when no band is sent", async () => {
    for (const workspace_band of ["none", undefined] as const) {
      const own = { limit_micro_usd: 0, workspace_limit_micro_usd: 200_000_000, ...(workspace_band ? { workspace_band } : {}) };
      renderChat("/chat", await meterClient([contextReply], { own, view: "member" }));
      expect(await screen.findByText("Monthly limit reached")).toBeTruthy();
      expect(workspaceMeter()).toBeNull();
      cleanup();
    }
  });

  it("UPM-550 4.c clears cached workspace figures when switching from admin to member in one session", async () => {
    const own = { workspace_limit_micro_usd: 200_000_000, workspace_spent_micro_usd: 160_000_000, workspace_held_micro_usd: 0, workspace_band: "80%" as const };
    const history = renderChat("/chat", await meterClient([contextReply], { own, view: "admin" }));
    await waitFor(() => expect(workspaceMeter()?.textContent).toBe("Workspace: US$160.00 / US$200.00 (80%)"));

    history.push("/admin");
    fireEvent.click(await screen.findByRole("button", { name: "Member" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Member" }).getAttribute("aria-pressed")).toBe("true"));

    history.push("/chat");
    await waitFor(() => expect(workspaceMeter()?.textContent).toBe("Workspace monthly limit warning"));
    expect(workspaceMeter()?.outerHTML).not.toMatch(/\$|%|160|200/);
  });
});
