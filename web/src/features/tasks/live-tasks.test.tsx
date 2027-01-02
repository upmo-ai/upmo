import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

const mailId = "01990000-0000-7000-8000-000000000001";
const planId = "01990000-0000-7000-8000-000000000002";
const doneId = "01990000-0000-7000-8000-000000000003";
const unlistedId = "01990000-0000-7000-8000-000000000004";
const failedId = "01990000-0000-7000-8000-000000000005";
const fundId = "01990000-0000-7000-8000-000000000006";

type Event = { id: string; time: string; phase: string; type: string; message: string };
type Stored = {
  id: string;
  title: string;
  status: string;
  phase: string;
  spent_micro_usd: number;
  budget_micro_usd: number;
  updated_at: string;
  result: string;
  detail: string;
  subtasks: { id: string; title: string; status: string }[];
  events: Event[];
  runner_owned?: boolean;
  can_edit?: boolean;
  can_control?: boolean;
  agent_id?: string;
  run_state?: string;
};

function stored(id: string, title: string, status: string, phase: string, extra: Partial<Stored> = {}): Stored {
  return {
    id,
    title,
    status,
    phase,
    spent_micro_usd: 0,
    budget_micro_usd: 0,
    updated_at: "2026-11-08T09:00:00Z",
    result: "",
    detail: "",
    subtasks: [],
    events: [],
    ...extra,
  };
}

function event(id: string, phase: string, type: string, message: string): Event {
  return { id, time: "2026-11-08T09:00:00Z", phase, type, message };
}

type Call = { method: string; path: string; body: unknown };

/** A brain that keeps its tasks in memory and answers like the real routes. */
function brain(options: { list?: () => Response; refuseCreate?: boolean } = {}) {
  const tasks: Stored[] = [
    stored(mailId, "Sort the morning mail", "Working", "Working", {
      can_edit: true,
      spent_micro_usd: 450_000,
      budget_micro_usd: 2_000_000,
      subtasks: [{ id: "child-1", title: "Flag the invoices", status: "Done" }],
      events: [
        event("ev-1", "Preparing", "open", "Task opened"),
        event("ev-2", "Working", "advance", "Moved on to Working"),
      ],
    }),
    stored(planId, "Plan the launch email", "Working", "Planning", {
      events: [event("ev-3", "Preparing", "open", "Task opened"), event("ev-4", "Planning", "plan", "Planning")],
    }),
    stored(doneId, "Reconcile the accounts", "Done", "Verifying", {
      result: '{"detail":"All 31 entries matched.","summary":"The accounts reconcile."}',
    }),
  ];
  // Opened by its link, but not in the list: the page must read it by its own id.
  const unlisted = stored(unlistedId, "Only the detail knows me", "Working", "Working", {
    events: [event("ev-5", "Preparing", "open", "Task opened")],
  });
  const calls: Call[] = [];
  let serial = 100;

  const head = (task: Stored) => ({
    id: task.id,
    title: task.title,
    status: task.status,
    phase: task.phase,
    spent_micro_usd: task.spent_micro_usd,
    budget_micro_usd: task.budget_micro_usd,
    updated_at: task.updated_at,
  });
  // A runner task the caller owns, opened by its link, for the fund dialog.
  const fundable = stored(fundId, "Fund the research", "Working", "Working", {
    budget_micro_usd: 2_000_000, runner_owned: true, can_edit: true, can_control: true, run_state: "admitted",
  });
  const find = (id: string) => [...tasks, unlisted, fundable].find((task) => task.id === id);

  const fetcher = vi.fn<typeof fetch>(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    const body: unknown = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
    calls.push({ method, path, body });
    expect(init?.credentials).toBe("include");

    // The shell reads the session first; the page and the bell read approvals and notices.
    if (method === "GET" && path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
    if (method === "GET" && (path === "/api/approvals" || path.startsWith("/api/notifications"))) {
      return Response.json([]);
    }
    if (path === "/api/tasks" && method === "GET") return options.list?.() ?? Response.json(tasks.map(head));
    if (path === "/api/tasks" && method === "POST" && options.refuseCreate) {
      // Like the real brain with no runner: the task is made and marked Failed, then the answer is 503.
      const goal = (body as { goal: string }).goal;
      tasks.push(stored(failedId, goal, "Failed", "Preparing", { detail: "parent_canceled" }));
      return Response.json({ error: "the task runner is not available" }, { status: 503 });
    }
    const match = /^\/api\/tasks\/([^/]+)$/.exec(path);
    const task = match ? find(match[1] ?? "") : undefined;
    if (match && !task) return Response.json({ error: "no such task" }, { status: 404 });
    if (task && method === "GET") return Response.json({ ...task, ...head(task) });
    if (task && method === "POST") {
      const step = body as { kind: string; body?: string; add?: number };
      if (step.kind === "fund") {
        // Like the brain: the add is applied to the stored budget, never a total from the page.
        if (typeof step.add !== "number" || step.add < 1) {
          return Response.json({ error: "the task input was refused" }, { status: 400 });
        }
        task.budget_micro_usd += step.add;
        return Response.json({ ...task, ...head(task) });
      }
      if (step.kind === "chat") {
        serial += 1;
        const posted = event(`ev-${serial}`, task.phase, "message", step.body ?? "");
        task.events.push(posted);
        return Response.json(posted, { status: 201 });
      }
      if (step.kind === "fail" && task.can_edit) {
        task.status = "Failed";
        task.run_state = "ended";
        return Response.json({ ...task, ...head(task) });
      }
      return Response.json({ error: "the task cannot take that step" }, { status: 409 });
    }
    return shellRead(String(input)) ?? new Response(null, { status: 404 });
  });
  return { fetcher, calls, tasks, fundable };
}

function renderAt(path: string) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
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

function badges() {
  return within(screen.getByRole("list", { name: "Tasks" }))
    .getAllByTestId("task-status")
    .map((badge) => badge.textContent);
}

describe("tasks from the brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("lists the brain's tasks with their status and phase, not the sample ones", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    renderAt("/tasks");

    expect(await screen.findByText("Sort the morning mail")).toBeTruthy();
    expect(screen.getByText("Plan the launch email")).toBeTruthy();
    expect(screen.getByText("Reconcile the accounts")).toBeTruthy();
    expect(screen.queryByText("Daily finance digest")).toBeNull();
    expect(screen.getByTestId("task-count").textContent).toBe("3 tasks");
    expect(badges()).toEqual(["Working", "Planning", "Done"]);

    // Only a task with a budget shows money, and none shows what the brain did not send.
    const tile = screen.getByText("Sort the morning mail").closest("a") as HTMLElement;
    expect(tile.textContent).toContain("US$0.45");
    const bare = screen.getByText("Plan the launch email").closest("a") as HTMLElement;
    expect(bare.querySelector(".task-tile-meta")).toBeNull();
    expect(document.body.textContent).not.toContain("undefined");
  });

  it("opens a task by its own id and shows its events, subtasks and result", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${unlistedId}`);

    expect(await screen.findByRole("heading", { level: 1, name: "Only the detail knows me" })).toBeTruthy();
    expect(calls.some((call) => call.method === "GET" && call.path === `/api/tasks/${unlistedId}`)).toBe(true);
    cleanup();

    renderAt(`/tasks/${mailId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Sort the morning mail" })).toBeTruthy();
    const subtasks = await screen.findByRole("list", { name: "Subtasks" });
    expect(within(subtasks).getByText("Flag the invoices")).toBeTruthy();
    expect(within(subtasks).getByTestId("subtask-status").textContent).toBe("Done");
    expect(screen.getByText("Spent: US$0.45")).toBeTruthy();
    expect(screen.getByText("Limit: US$2.00")).toBeTruthy();

    cleanup();
    renderAt(`/tasks/${planId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Plan the launch email" })).toBeTruthy();
    expect(screen.getByText("Spent: Unknown")).toBeTruthy();
    expect(screen.getByText("Limit: Unknown")).toBeTruthy();
    cleanup();
    renderAt(`/tasks/${mailId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Sort the morning mail" })).toBeTruthy();

    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    const activity = screen.getByRole("region", { name: "Activity" });
    expect(within(activity).getByText("2 events")).toBeTruthy();
    expect(within(activity).getByText("Task opened")).toBeTruthy();
    expect(within(activity).getByText("Moved on to Working")).toBeTruthy();

    cleanup();
    renderAt(`/tasks/${doneId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Reconcile the accounts" })).toBeTruthy();
    act(() => {
      screen.getByRole("tab", { name: "Result" }).click();
    });
    expect(screen.getByTestId("task-result").textContent).toContain("The accounts reconcile.");
    expect(document.body.textContent).not.toContain("undefined");
  });

  it("says so when the brain has no such task", async () => {
    vi.stubGlobal("fetch", brain().fetcher);
    renderAt("/tasks/01990000-0000-7000-8000-0000000000ff");
    expect(await screen.findByText("This task is not in the workspace.")).toBeTruthy();
  });

  it("posts a message as kind chat and shows the new event", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${mailId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Sort the morning mail" })).toBeTruthy();

    const box = screen.getByLabelText("Message this task") as HTMLTextAreaElement;
    fireEvent.change(box, { target: { value: "Skip the drafts folder" } });
    act(() => {
      screen.getByRole("button", { name: "Send message" }).click();
    });

    const messages = await screen.findByRole("list", { name: "Messages" });
    expect(within(messages).getByText("Skip the drafts folder")).toBeTruthy();
    expect(box.value).toBe("");
    expect(calls).toContainEqual({
      method: "POST",
      path: `/api/tasks/${mailId}`,
      body: { kind: "chat", body: "Skip the drafts folder" },
    });
  });

  it("UPM-534 offers no Next phase on a manual Planning task and posts no advance", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${planId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Plan the launch email" })).toBeTruthy();
    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Planning");
    expect(screen.queryByRole("button", { name: "Next phase" })).toBeNull();
    expect(calls.filter((call) => call.method === "POST")).toEqual([]);
  });

  it("sends the amount to add and shows the budget the brain answers", async () => {
    const { fetcher, calls, fundable } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt(`/tasks/${fundId}`);
    expect(await screen.findByRole("heading", { level: 1, name: "Fund the research" })).toBeTruthy();
    // Another tab adds 2.00 after this page read the budget.
    fundable.budget_micro_usd = 4_000_000;
    fireEvent.click(screen.getByRole("button", { name: "Fund" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Fund task" }));
    fireEvent.change(dialog.getByLabelText("Amount to add (USD)"), { target: { value: "1.25" } });
    fireEvent.click(dialog.getByRole("button", { name: "Add funds" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Fund task" })).toBeNull());
    expect(calls.filter((call) => call.method === "POST")).toEqual([
      { method: "POST", path: `/api/tasks/${fundId}`, body: { kind: "fund", add: 1_250_000 } },
    ]);
    expect(fundable.budget_micro_usd).toBe(5_250_000);
    expect(await screen.findByText("Limit: US$5.25")).toBeTruthy();
  });

  it("does not hide a 401 behind the sample tasks", async () => {
    vi.stubGlobal(
      "fetch",
      brain({ list: () => Response.json({ error: "unauthorized" }, { status: 401 }) }).fetcher,
    );
    const history = renderAt("/tasks");

    await waitFor(() => {
      expect(history.location.pathname).toBe("/login");
    });
    expect(screen.queryByText("Daily finance digest")).toBeNull();
  });

  it("does not hide a server error behind the sample tasks", async () => {
    vi.stubGlobal("fetch", brain({ list: () => Response.json({ error: "task" }, { status: 500 }) }).fetcher);
    renderAt("/tasks");

    // The list and the approvals both ask the brain, so both show the same error.
    const alerts = await screen.findAllByRole("alert");
    expect(alerts.map((alert) => alert.textContent)).toContain("task");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
  });

  it("UPM-498 shows the list error when the brain answers 404, never the sample tasks", async () => {
    const { fetcher, calls } = brain({ list: () => Response.json({ error: "not found" }, { status: 404 }) });
    vi.stubGlobal("fetch", fetcher);
    renderAt("/tasks");

    expect((await screen.findAllByRole("alert")).map((alert) => alert.textContent)).toContain("not found");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
    expect(screen.queryByText("Mail triage")).toBeNull();
    expect(calls.filter((call) => call.method === "POST")).toEqual([]);
  });

  it("UPM-498 shows the list error when there is no network, never the sample tasks", async () => {
    const { fetcher } = brain({
      list: () => {
        throw new TypeError("Failed to fetch");
      },
    });
    vi.stubGlobal("fetch", fetcher);
    renderAt("/tasks");

    expect((await screen.findAllByRole("alert")).map((alert) => alert.textContent)).toContain("Failed to fetch");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
    expect(screen.queryByText("Mail triage")).toBeNull();
  });

  it("shows the task a refused create left Failed, without a reload", async () => {
    const { fetcher, calls } = brain({ refuseCreate: true });
    const agent = {
      id: "01990000-0000-7000-8000-000000000010", name: "Research", description: "", prompt_overlay: "",
      route: "", model_provider: "", model_id: "", enabled: true, usable: true, visibility: "everyone",
      team_ids: [], team_names: [], can_use: true, can_manage: false,
    };
    vi.stubGlobal("fetch", vi.fn<typeof fetch>(async (path, init) => {
      if (path === "/api/agents") return Response.json([agent]);
      if (path === "/api/workspace") return Response.json({ default_agent_id: agent.id });
      return fetcher(path, init);
    }));
    renderAt("/tasks");
    expect(await screen.findByText("Sort the morning mail")).toBeTruthy();
    expect(screen.queryByText("Tidy the shared drive")).toBeNull();

    act(() => {
      screen.getByRole("button", { name: "New task" }).click();
    });
    const dialog = await screen.findByRole("dialog", { name: "New task" });
    expect(await within(dialog).findByLabelText("Agent")).toBeTruthy();
    fireEvent.change(within(dialog).getByLabelText(/Goal/), { target: { value: "Tidy the shared drive" } });
    act(() => {
      within(dialog).getByRole("button", { name: "Create task" }).click();
    });

    expect((await within(dialog).findByRole("alert")).textContent).toBe("The task runner is not available. Try again in a minute.");
    const created = calls.findIndex((call) => call.method === "POST" && call.path === "/api/tasks");
    expect(created).toBeGreaterThan(-1);
    // The list is read again after the refusal, and it now holds the Failed task.
    await waitFor(() => {
      expect(calls.slice(created + 1).some((call) => call.method === "GET" && call.path === "/api/tasks")).toBe(true);
    });
    // The goal is also in the dialog's field, so look in the list only.
    const list = screen.getByRole("list", { name: "Tasks" });
    expect(await within(list).findByText("Tidy the shared drive")).toBeTruthy();
    expect(badges()).toEqual(["Working", "Planning", "Done", "Failed"]);
  });

  it("names each sandbox 503 and links the failed task the brain kept", async () => {
    const { fetcher } = brain();
    const agent = {
      id: "01990000-0000-7000-8000-000000000010", name: "Research", description: "", prompt_overlay: "",
      route: "", model_provider: "", model_id: "", enabled: true, usable: true, visibility: "everyone",
      team_ids: [], team_names: [], can_use: true, can_manage: false,
    };
    const refusals = [
      { error: "the task needs a sandbox and none is configured" },
      { id: "t-fail", status: "Failed", goal: "File the receipts", error: "the task sandbox could not start" },
    ];
    vi.stubGlobal("fetch", vi.fn<typeof fetch>(async (path, init) => {
      if (path === "/api/agents") return Response.json([agent]);
      if (path === "/api/workspace") return Response.json({ default_agent_id: agent.id });
      if (path === "/api/tasks" && init?.method === "POST") return Response.json(refusals.shift(), { status: 503 });
      return fetcher(path, init);
    }));
    const history = renderAt("/tasks");
    fireEvent.click(await screen.findByRole("button", { name: "New task" }));
    const dialog = within(await screen.findByRole("dialog", { name: "New task" }));
    await dialog.findByLabelText("Agent");
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "File the receipts" } });
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    expect((await dialog.findByRole("alert")).textContent).toBe("This workspace has no sandbox configured for this task.");
    expect(dialog.queryByRole("link", { name: "View failed task" })).toBeNull();

    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    const link = await dialog.findByRole("link", { name: "View failed task" });
    expect(dialog.getByRole("alert").textContent).toBe("The task sandbox could not start.");
    expect(link.getAttribute("href")).toBe("/tasks/t-fail");
    fireEvent.click(link);
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "New task" })).toBeNull();
      expect(history.location.pathname).toBe("/tasks/t-fail");
    });
  });

  it("reuses an auto-run key on retry, replaces it after an edit, and confirms Fail through the API", async () => {
    const { fetcher, calls, tasks } = brain();
    const agent = {
      id: "01990000-0000-7000-8000-000000000010", name: "Research", description: "", prompt_overlay: "",
      route: "", model_provider: "", model_id: "", enabled: true, usable: true, visibility: "everyone",
      team_ids: [], team_names: [], can_use: true, can_manage: false,
    };
    const posts: { key: string | null; contentType: string | null; body: unknown }[] = [];
    const taskId = "01990000-0000-7000-8000-000000000020";
    vi.stubGlobal("fetch", vi.fn<typeof fetch>(async (path, init) => {
      if (path === "/api/agents") return Response.json([agent]);
      if (path === "/api/workspace") return Response.json({ default_agent_id: agent.id });
      if (path === "/api/tasks" && init?.method === "POST") {
        const headers = new Headers(init.headers);
        const body = JSON.parse(String(init.body)) as { goal: string };
        posts.push({ key: headers.get("Idempotency-Key"), contentType: headers.get("content-type"), body });
        if (posts.length <= 2) return Response.json({ error: "task runner unavailable" }, { status: 503 });
        const task = stored(taskId, body.goal, "Working", "Planning", {
          runner_owned: true, can_control: true, can_edit: true,
          agent_id: agent.id, run_state: "admitted", budget_micro_usd: 2_000_000,
        });
        tasks.push(task);
        return Response.json(task, { status: 201 });
      }
      return fetcher(path, init);
    }));
    const history = renderAt("/tasks");
    fireEvent.click(await screen.findByRole("button", { name: "New task" }));
    const dialog = within(await screen.findByRole("dialog", { name: "New task" }));
    expect((await dialog.findByLabelText<HTMLInputElement>("Agent")).value).toBe("Research");
    const goal = dialog.getByLabelText(/Goal/);
    const create = dialog.getByRole<HTMLButtonElement>("button", { name: "Create task" });
    fireEvent.change(goal, { target: { value: "  File the receipts  " } });
    for (const attempt of [1, 2]) {
      fireEvent.click(create);
      await waitFor(() => {
        expect(posts).toHaveLength(attempt);
        expect(dialog.getByRole("alert").textContent).toBe("The task runner is not available. Try again in a minute.");
        expect(create.disabled).toBe(false);
      });
    }
    expect(posts[0]?.key).toMatch(/^[\da-f]{8}-[\da-f]{4}-4[\da-f]{3}-[89ab][\da-f]{3}-[\da-f]{12}$/i);
    expect(posts[0]?.contentType).toBe("application/json");
    expect(posts[0]?.body).toEqual({ goal: "File the receipts", auto_run: true, agent_id: agent.id, budget: 2_000_000 });
    expect(posts[1]).toEqual(posts[0]);

    fireEvent.change(goal, { target: { value: "File the invoices" } });
    fireEvent.click(create);
    expect(await screen.findByRole("heading", { name: "File the invoices", level: 1 })).toBeTruthy();
    expect(history.location.pathname).toBe(`/tasks/${taskId}`);
    expect(posts[2]?.key).not.toBe(posts[0]?.key);
    expect(posts[2]?.body).toEqual({ goal: "File the invoices", auto_run: true, agent_id: agent.id, budget: 2_000_000 });
    expect(screen.queryByRole("button", { name: "Next phase" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Pause" })).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Message this task" })).toBeNull();

    const fail = screen.getByRole("button", { name: "Fail" });
    fireEvent.click(fail);
    const confirmation = within(await screen.findByRole("dialog", { name: "Fail this task?" }));
    expect(confirmation.getByText("It stops for good and cannot be resumed.")).toBeTruthy();
    expect(calls.filter((call) => call.method === "POST")).toHaveLength(0);
    fireEvent.click(confirmation.getByRole("button", { name: "Cancel" }));
    expect(calls.filter((call) => call.method === "POST")).toHaveLength(0);
    fireEvent.click(fail);
    fireEvent.click(within(await screen.findByRole("dialog", { name: "Fail this task?" })).getByRole("button", { name: "Fail task" }));
    await toastSays("Task marked failed.");
    await waitFor(() => {
      expect(document.querySelector(".task-header .upmo-status-badge")?.textContent).toBe("Failed");
      expect(screen.queryByRole("button", { name: "Fail" })).toBeNull();
    });
    expect(calls.filter((call) => call.method === "POST")).toEqual([
      { method: "POST", path: `/api/tasks/${taskId}`, body: { kind: "fail" } },
    ]);
  });

  it("UPM-496 reads the task list again when the tab comes back, fresh or not", async () => {
    const { fetcher, calls } = brain();
    vi.stubGlobal("fetch", fetcher);
    renderAt("/tasks");
    expect(await screen.findByText("Sort the morning mail")).toBeTruthy();
    const listReads = () => calls.filter((call) => call.method === "GET" && call.path === "/api/tasks").length;
    const before = listReads();

    // The list is seconds old, so only a focus refetch that ignores freshness reads it.
    act(() => {
      document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
    });
    // The page and the shell's liveness share the key, so the brain is asked once.
    await waitFor(() => {
      expect(listReads()).toBe(before + 1);
    });
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 50));
    });
    expect(listReads()).toBe(before + 1);
  });

  it.each([
    ["a server error", 500],
    ["a 401", 401],
  ])("asks the brain again after %s and does not stay on the sample tasks", async (_name, status) => {
    let asked = 0;
    const { fetcher, calls } = brain({
      list: () => {
        asked += 1;
        return asked === 1 ? Response.json({ error: "task" }, { status }) : Response.json([]);
      },
    });
    vi.stubGlobal("fetch", fetcher);
    const client = createBrainApi();

    await expect(client.listTasks()).rejects.toMatchObject({ status });
    expect(await client.listTasks()).toEqual([]);
    // Each call reads the list once: two reads in all, with no probe before them.
    expect(calls.filter((call) => call.method === "GET" && call.path === "/api/tasks")).toHaveLength(2);
  });
});

/** The reads every live shell makes: ada as Owner, the roles, and the workspace name. */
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
  if (path.endsWith("/api/roles")) {
    return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage", "teams:manage", "roles:manage"] }]);
  }
  if (path.endsWith("/api/workspace")) return Response.json({ name: "Northwind" });
  return undefined;
}
