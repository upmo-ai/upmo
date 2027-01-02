import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

const waitingId = "01990000-0000-7000-8000-000000000001";
const doneId = "01990000-0000-7000-8000-000000000002";
const failedId = "01990000-0000-7000-8000-000000000003";
const approvalId = "01990000-0000-7000-8000-0000000000a1";
const questionId = "01990000-0000-7000-8000-0000000000c4";

// The approval the card names by its action; the bell names it by its task's goal.
const approvalAction = "Send the weekly summary to the finance list";
const approvalTitle = "Email the weekly summary";

type StoredTask = { id: string; title: string; status: string; phase: string; spent_micro_usd: number; budget_micro_usd: number };
type StoredApproval = { id: string; task_id: string; title: string; action: string; reason: string; state: string };
type StoredNotice = { id: string; kind: string; title: string; task_id?: string };

type Call = { method: string; path: string; body: unknown };

/**
 * A brain that keeps its tasks, approvals and notifications in memory and
 * answers like the real routes. The notifications are stored newest first, in a
 * different order than the bell sorts them, so the sort itself is exercised.
 */
function brain(options: { refuseDecide?: boolean; refuseNotices?: () => Response; moreNotices?: StoredNotice[] } = {}) {
  const tasks: StoredTask[] = [
    { id: waitingId, title: approvalTitle, status: "Needs approval", phase: "Working", spent_micro_usd: 0, budget_micro_usd: 0 },
    { id: doneId, title: "Reconcile the accounts", status: "Done", phase: "Verifying", spent_micro_usd: 0, budget_micro_usd: 0 },
  ];
  const approvals: StoredApproval[] = [
    { id: approvalId, task_id: waitingId, title: approvalTitle, action: approvalAction, reason: "ask", state: "pending" },
  ];
  const notices: StoredNotice[] = [
    { id: "01990000-0000-7000-8000-0000000000c1", kind: "failed", title: "The weekly close failed", task_id: failedId },
    { id: "01990000-0000-7000-8000-0000000000c2", kind: "finished", title: "The accounts are reconciled", task_id: doneId },
    { id: "01990000-0000-7000-8000-0000000000c3", kind: "proposal", title: "Archive the old ledgers" },
    { id: questionId, kind: "question", title: "Where should the invoices go?" },
    ...(options.moreNotices ?? []),
  ];
  const calls: Call[] = [];

  const fetcher = vi.fn<typeof fetch>(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    const body: unknown = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
    calls.push({ method, path, body });
    expect(init?.credentials).toBe("include");

    if (path === "/api/session" && method === "GET") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
    if (path === "/api/tasks" && method === "GET") {
      return Response.json(tasks);
    }
    const taskMatch = /^\/api\/tasks\/([^/]+)$/.exec(path);
    if (taskMatch) {
      const task = tasks.find((item) => item.id === taskMatch[1]);
      if (!task) return Response.json({ error: "no such task" }, { status: 404 });
      return Response.json(task);
    }
    if (path === "/api/approvals" && method === "GET") return Response.json(approvals);
    const decision = /^\/api\/approvals\/([^/]+)\/(approve|deny)$/.exec(path);
    if (decision && method === "POST") {
      if (options.refuseDecide) {
        return Response.json({ error: "the task is no longer waiting" }, { status: 409 });
      }
      const approval = approvals.find((item) => item.id === decision[1]);
      const task = approval && tasks.find((item) => item.id === approval.task_id);
      if (!approval || !task) return Response.json({ error: "no such approval" }, { status: 404 });
      if (approval.state !== "pending" || task.status !== "Needs approval") {
        return Response.json({ error: "the task is no longer waiting" }, { status: 409 });
      }
      approval.state = decision[2] === "approve" ? "approved" : "denied";
      task.status = "Working";
      return Response.json(approval);
    }
    if (path.startsWith("/api/notifications") && method === "GET") {
      return options.refuseNotices?.() ?? Response.json(notices);
    }
    const dismissed = /^\/api\/notifications\/([^/]+)$/.exec(path);
    if (dismissed && method === "DELETE") {
      const index = notices.findIndex((item) => item.id === dismissed[1]);
      if (index < 0) return Response.json({ error: "no such notification" }, { status: 404 });
      notices.splice(index, 1);
      return new Response(null, { status: 204 });
    }
    return shellRead(String(input)) ?? new Response(null, { status: 404 });
  });
  return { fetcher, calls, approvals };
}

function renderAt(path: string, client: ApiClient = createBrainApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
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

function headerStatus() {
  return document.querySelector(".task-header .upmo-status-badge")?.textContent;
}

async function openBell() {
  const bell = await screen.findByRole("button", { name: /^Notifications, \d+ unread$/ });
  act(() => {
    bell.click();
  });
  return screen.findByRole("dialog", { name: /^Notifications/ });
}

describe("approvals and notifications from the brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("lists the brain's notifications with their task links and the approval on top", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    renderAt("/tasks");

    const dialog = await openBell();
    const rows = within(dialog).getAllByRole("listitem", { hidden: true });
    expect(rows.map((row) => row.textContent)).toEqual([
      `Unread: ${approvalTitle}Needs your approvalApprove`,
      "Unread: Where should the invoices go?QuestionDismiss",
      "Unread: Archive the old ledgersProposalDismiss",
      "Unread: The accounts are reconciledFinishedDismiss",
      "Unread: The weekly close failedFailedDismiss",
    ]);
    // A notification about a task links to it; one about nothing stays plain text.
    const finished = within(rows[3]!).getByRole("link", { hidden: true });
    expect(finished.getAttribute("href")).toBe(`/tasks/${doneId}`);
    expect(within(rows[1]!).queryByRole("link", { hidden: true })).toBeNull();
  });

  it("UPM-356 lists the spend limit notices after the question and before the proposal", async () => {
    vi.stubGlobal(
      "fetch",
      brain({
        moreNotices: [
          { id: "01990000-0000-7000-8000-0000000000c5", kind: "limit_near", title: "80% of your $50.00 monthly spend limit is used." },
          {
            id: "01990000-0000-7000-8000-0000000000c6",
            kind: "limit_reached",
            title: "The workspace's $50.00 monthly spend limit is reached. It resets on January 1.",
          },
        ],
      }).fetcher,
    );
    renderAt("/tasks");

    const dialog = await openBell();
    const rows = within(dialog).getAllByRole("listitem", { hidden: true });
    expect(rows.map((row) => row.textContent)).toEqual([
      `Unread: ${approvalTitle}Needs your approvalApprove`,
      "Unread: Where should the invoices go?QuestionDismiss",
      "Unread: The workspace's $50.00 monthly spend limit is reached. It resets on January 1.Spend limit reachedDismiss",
      "Unread: 80% of your $50.00 monthly spend limit is used.Near a spend limitDismiss",
      "Unread: Archive the old ledgersProposalDismiss",
      "Unread: The accounts are reconciledFinishedDismiss",
      "Unread: The weekly close failedFailedDismiss",
    ]);
  });

  it("UPM-552 shows a paused task with its goal and link, after the spend limit and before the proposal", async () => {
    vi.stubGlobal(
      "fetch",
      brain({
        moreNotices: [
          { id: "01990000-0000-7000-8000-0000000000c7", kind: "paused", title: "Plan the launch email", task_id: waitingId },
          { id: "01990000-0000-7000-8000-0000000000c5", kind: "limit_near", title: "80% of your $50.00 monthly spend limit is used." },
        ],
      }).fetcher,
    );
    renderAt("/tasks");

    const dialog = await openBell();
    const rows = within(dialog).getAllByRole("listitem", { hidden: true });
    expect(rows.map((row) => row.textContent)).toEqual([
      `Unread: ${approvalTitle}Needs your approvalApprove`,
      "Unread: Where should the invoices go?QuestionDismiss",
      "Unread: 80% of your $50.00 monthly spend limit is used.Near a spend limitDismiss",
      "Unread: Plan the launch emailPausedDismiss",
      "Unread: Archive the old ledgersProposalDismiss",
      "Unread: The accounts are reconciledFinishedDismiss",
      "Unread: The weekly close failedFailedDismiss",
    ]);
    expect(within(rows[3]!).getByRole("link", { hidden: true }).getAttribute("href")).toBe(`/tasks/${waitingId}`);
  });

  it("approves from the task page, and the task works again after the refetch", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${waitingId}`);

    const card = await screen.findByRole("group", { name: approvalAction });
    expect(headerStatus()).toBe("Needs approval");

    act(() => {
      within(card).getByRole("button", { name: "Approve" }).click();
    });
    await toastSays("Approved.");

    await waitFor(() => {
      expect(screen.queryByRole("group", { name: approvalAction })).toBeNull();
      expect(headerStatus()).toBe("Working");
    });
    // The bell drops the approval with it.
    expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    expect(calls).toContainEqual({ method: "POST", path: `/api/approvals/${approvalId}/approve`, body: undefined });
  });

  it("approves from the bell, and the approval leaves the list with the task working again", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${waitingId}`);
    await screen.findByRole("group", { name: approvalAction });

    const dialog = await openBell();
    act(() => {
      within(dialog).getByRole("button", { name: "Approve", hidden: true }).click();
    });
    await toastSays("Approved.");

    await waitFor(() => {
      expect(screen.queryByRole("group", { name: approvalAction })).toBeNull();
      expect(headerStatus()).toBe("Working");
    });
    expect(calls).toContainEqual({ method: "POST", path: `/api/approvals/${approvalId}/approve`, body: undefined });
    expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
  });

  it("denies from the task page and the task works again all the same", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${waitingId}`);

    const card = await screen.findByRole("group", { name: approvalAction });
    act(() => {
      within(card).getByRole("button", { name: "Deny" }).click();
    });
    await toastSays("Denied.");

    await waitFor(() => {
      expect(screen.queryByRole("group", { name: approvalAction })).toBeNull();
      expect(headerStatus()).toBe("Working");
    });
    expect(calls).toContainEqual({ method: "POST", path: `/api/approvals/${approvalId}/deny`, body: undefined });
  });

  it("shows the brain's refusal when the task no longer waits, and keeps the card", async () => {
    vi.stubGlobal("fetch", brain({ refuseDecide: true }).fetcher);
    renderAt(`/tasks/${waitingId}`);

    const card = await screen.findByRole("group", { name: approvalAction });
    act(() => {
      within(card).getByRole("button", { name: "Approve" }).click();
    });

    // The shell banner carries the brain's own words, and the card stays.
    expect(await screen.findByText("the task is no longer waiting")).toBeTruthy();
    expect(screen.getByRole("group", { name: approvalAction })).toBeTruthy();
    expect(headerStatus()).toBe("Needs approval");
    await toastSays("the task is no longer waiting");
    expect(within(toaster()).queryByText("Approved.")).toBeNull();
  });

  it("dismisses a notification with DELETE and the row leaves the list", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt("/tasks");

    const dialog = await openBell();
    const row = within(dialog)
      .getAllByRole("listitem", { hidden: true })
      .find((item) => item.textContent?.includes("Where should the invoices go?"));
    if (!row) throw new Error("no row for the question");
    act(() => {
      within(row).getByRole("button", { name: "Dismiss", hidden: true }).click();
    });
    await toastSays("Notification dismissed.");

    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    });
    expect(screen.queryByText("Where should the invoices go?")).toBeNull();
    expect(screen.getByText("Archive the old ledgers")).toBeTruthy();
    expect(calls).toContainEqual({ method: "DELETE", path: `/api/notifications/${questionId}`, body: undefined });
  });

  it("does not hide a 401 behind the sample notifications", async () => {
    vi.stubGlobal(
      "fetch",
      brain({ refuseNotices: () => Response.json({ error: "unauthorized" }, { status: 401 }) }).fetcher,
    );
    const history = renderAt("/tasks");

    await waitFor(() => {
      expect(history.location.pathname).toBe("/login");
    });
    expect(screen.queryByText("Question about the budget")).toBeNull();
  });

  it("UPM-498 shows no sample notifications when the brain answers 404", async () => {
    const calls: string[] = [];
    const fetcher = vi.fn<typeof fetch>(async (input) => {
      calls.push(String(input));
      if (String(input) === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      return shellRead(String(input)) ?? new Response(null, { status: 404 });
    });
    vi.stubGlobal("fetch", fetcher);
    renderAt("/tasks");

    await waitFor(() => expect(calls).toContain("/api/approvals"));
    expect(await screen.findByRole("button", { name: /^Notifications$/ })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^Notifications, \d+ unread$/ })).toBeNull();
  });

  it("keeps the sample notifications on the stub client", async () => {
    const calls: string[] = [];
    const fetcher = vi.fn<typeof fetch>(async (input) => {
      calls.push(String(input));
      return shellRead(String(input)) ?? new Response(null, { status: 404 });
    });
    vi.stubGlobal("fetch", fetcher);
    renderAt("/tasks", createStubApi());

    expect(await screen.findByRole("button", { name: "Notifications, 5 unread" })).toBeTruthy();
    expect(calls.some((path) => path.startsWith("/api/notifications") || path.startsWith("/api/approvals"))).toBe(
      false,
    );
  });
});

describe("UPM-496 the bell stays live without a reload", () => {
  let visibility: DocumentVisibilityState = "visible";

  beforeEach(() => {
    localStorage.clear();
    visibility = "visible";
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visibility });
    vi.useFakeTimers();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.useRealTimers();
    // Drops the own property, so the document's own getter is back.
    Reflect.deleteProperty(document, "visibilityState");
  });

  async function settle() {
    for (let round = 0; round < 5; round += 1) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
    }
  }

  function bellReads(calls: Call[]) {
    const gets = calls.filter((call) => call.method === "GET");
    return {
      approvals: gets.filter((call) => call.path === "/api/approvals").length,
      notes: gets.filter((call) => call.path.startsWith("/api/notifications")).length,
    };
  }

  function turn(state: DocumentVisibilityState) {
    visibility = state;
    act(() => {
      document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
    });
  }

  it("UPM-496 shows an approval made elsewhere within 15 s, without a reload", async () => {
    const { fetcher, calls, approvals } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt("/");
    await settle();
    expect(screen.getByRole("button", { name: "Notifications, 5 unread" })).toBeTruthy();
    const before = bellReads(calls);

    approvals.push({
      id: "01990000-0000-7000-8000-0000000000a2",
      task_id: doneId,
      title: "Reconcile the accounts",
      action: "Close the books",
      reason: "ask",
      state: "pending",
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    // A moment more for the shell to render what the poll read.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });
    await settle();
    const after = bellReads(calls);
    expect({ approvals: after.approvals - before.approvals, notes: after.notes - before.notes }).toEqual({
      approvals: 1,
      notes: 1,
    });
    expect(screen.getByRole("button", { name: "Notifications, 6 unread" })).toBeTruthy();
  });

  it("UPM-496 does not read the bell in a hidden tab and reads it on return", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt("/");
    await settle();
    expect(screen.getByRole("button", { name: "Notifications, 5 unread" })).toBeTruthy();

    turn("hidden");
    const hidden = bellReads(calls);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(bellReads(calls)).toEqual(hidden);

    // Back in view: both are read at once.
    const back = bellReads(calls);
    turn("visible");
    await settle();
    const after = bellReads(calls);
    expect({ approvals: after.approvals - back.approvals, notes: after.notes - back.notes }).toEqual({
      approvals: 1,
      notes: 1,
    });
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
