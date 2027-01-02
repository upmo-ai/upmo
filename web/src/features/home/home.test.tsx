import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import {
  BrainError,
  type ApiClient,
  type AppNotification,
  type Approval,
  type Task,
} from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { AppProviders } from "../../theme";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

function region(name: string) {
  return screen.getByRole("region", { name });
}

function row(name: string, title: string) {
  const item = within(region(name)).getAllByRole("listitem").find((li) => li.textContent?.includes(title));
  if (!item) throw new Error(`no row for ${title}`);
  return item;
}

async function sampleTask(): Promise<Task> {
  const [first] = await createStubApi().listTasks();
  return first!;
}

function task(base: Task, id: string, title: string, status: Task["status"]): Task {
  return { ...base, id, title, status, run_state: undefined, cost: undefined, tokens: undefined, model: undefined };
}

function approval(id: string, taskId: string, action: string): Approval {
  return {
    id, taskId, title: action, action, reason: "ask", state: "pending", preview: "", untrustedOrigin: false, calls: [],
  };
}

function proposal(id: string, title: string): AppNotification {
  return { id, kind: "proposal", title };
}

/** A stub whose tasks, approvals and notifications are these. */
function feedApi(tasks: Task[], approvals: Approval[], notifications: AppNotification[]): ApiClient {
  const stub = createStubApi();
  let notes = [...notifications];
  return {
    ...stub,
    listTasks: async () => tasks,
    approvals: { ...stub.approvals, list: async () => approvals },
    listNotifications: async () => notes,
    dismissNotification: vi.fn<ApiClient["dismissNotification"]>(async (id) => {
      notes = notes.filter((note) => note.id !== id);
    }),
  };
}

describe("UPM-241 home feed", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("F.a shows one card, the proposals, five underway and five recent, and All tasks", async () => {
    const base = await sampleTask();
    const underway = Array.from({ length: 7 }, (_, i) =>
      task(base, `u${i}`, `Underway ${i}`, i === 0 ? "Needs approval" : "Working"));
    const ended = Array.from({ length: 6 }, (_, i) => task(base, `e${i}`, `Ended ${i}`, i % 2 ? "Failed" : "Done"));
    renderAt("/", feedApi(
      [...underway, ...ended],
      [approval("a0", "u0", "Send the statements")],
      [proposal("p1", "First idea"), { id: "q1", kind: "question", title: "A question" }, proposal("p2", "Second idea")],
    ));
    expect(await screen.findByRole("heading", { level: 2, name: "Needs your approval" })).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1, name: "Home" })).toBeTruthy();

    const approvals = region("Needs your approval");
    expect(within(approvals).getAllByRole("group")).toHaveLength(1);
    expect(within(approvals).getByRole("link", { name: "Open task" }).getAttribute("href")).toBe("/tasks/u0");

    const proposals = within(region("Proposed for you")).getAllByRole("listitem");
    expect(proposals.map((li) => li.textContent)).toEqual(["First ideaStartDismiss", "Second ideaStartDismiss"]);
    expect(screen.queryByText("A question")).toBeNull();

    const shown = within(region("Underway")).getAllByRole("listitem").map((li) => li.querySelector(".task-tile-title")?.textContent);
    expect(shown).toEqual(["Underway 1", "Underway 2", "Underway 3", "Underway 4", "Underway 5"]);
    const recent = within(region("Recent")).getAllByRole("listitem").map((li) => li.querySelector(".task-tile-title")?.textContent);
    expect(recent).toEqual(["Ended 0", "Ended 1", "Ended 2", "Ended 3", "Ended 4"]);
    expect(within(region("Underway")).getAllByRole("link")[0]?.getAttribute("href")).toBe("/tasks/u1");

    expect(screen.getAllByRole("link", { name: "All tasks" }).map((link) => link.getAttribute("href"))).toEqual(["/tasks"]);
    expect(screen.queryByText("Your first task")).toBeNull();
  });

  it("4.a Start opens the New task dialog with the title as the goal and posts nothing", async () => {
    const base = await sampleTask();
    const api = feedApi([task(base, "t1", "One task", "Working")], [], [proposal("p1", "Archive the October statements")]);
    const createTask = vi.fn<ApiClient["createTask"]>(api.createTask);
    renderAt("/", { ...api, createTask });
    fireEvent.click(within(await waitFor(() => row("Proposed for you", "Archive the October statements"))).getByRole("button", { name: "Start" }));
    const dialog = within(await screen.findByRole("dialog", { name: "New task" }));
    expect((dialog.getByLabelText(/Goal/) as HTMLTextAreaElement).value).toBe("Archive the October statements");
    fireEvent.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog", { name: "New task" })).toBeNull();
    expect(createTask).not.toHaveBeenCalled();
    expect(row("Proposed for you", "Archive the October statements")).toBeTruthy();
  });

  it("E.a creates the edited goal with the proposal, opens the task, and the proposal leaves Home and the bell", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(stub.createTask);
    renderAt("/", { ...stub, createTask });
    expect(await screen.findByRole("button", { name: "Notifications, 5 unread" })).toBeTruthy();
    fireEvent.click(within(await waitFor(() => row("Proposed for you", "Archive the filed receipts"))).getByRole("button", { name: "Start" }));
    const dialog = within(await screen.findByRole("dialog", { name: "New task" }));
    expect(await dialog.findByLabelText("Agent")).toBeTruthy();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "Archive the receipts from May" } });
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));

    expect(await screen.findByRole("heading", { level: 1, name: "Archive the receipts from May" })).toBeTruthy();
    expect(screen.queryByRole("dialog", { name: "New task" })).toBeNull();
    expect(createTask).toHaveBeenCalledTimes(1);
    expect(createTask).toHaveBeenCalledWith("Archive the receipts from May", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: expect.any(String), proposalId: "aster-proposal",
    });
    expect(await screen.findByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();

    fireEvent.click(within(screen.getByRole("navigation", { name: "Main" })).getByRole("link", { name: "Home" }));
    expect(await screen.findByRole("heading", { level: 2, name: "Underway" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Proposed for you" })).toBeNull();
  });

  it("E.b a 409 says the proposal was already used, keeps the dialog and reads the notifications again", async () => {
    const stub = createStubApi();
    const listNotifications = vi.fn<ApiClient["listNotifications"]>(stub.listNotifications);
    renderAt("/", {
      ...stub,
      listNotifications,
      createTask: async () => {
        throw new BrainError(409, "the proposal is gone");
      },
    });
    fireEvent.click(within(await waitFor(() => row("Proposed for you", "Archive the filed receipts"))).getByRole("button", { name: "Start" }));
    const dialog = within(await screen.findByRole("dialog", { name: "New task" }));
    expect(await dialog.findByLabelText("Agent")).toBeTruthy();
    const reads = listNotifications.mock.calls.length;
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    expect((await dialog.findByRole("alert")).textContent).toBe("This proposal was already started or dismissed.");
    expect(screen.getByRole("dialog", { name: "New task" })).toBeTruthy();
    await waitFor(() => expect(listNotifications.mock.calls.length).toBeGreaterThan(reads));
  });

  it("F.b Dismiss moves focus to the next Dismiss, and after the last to the h1", async () => {
    const base = await sampleTask();
    const api = feedApi([task(base, "t1", "One task", "Working")], [], [proposal("p1", "First idea"), proposal("p2", "Second idea")]);
    renderAt("/", api);
    const first = within(await waitFor(() => row("Proposed for you", "First idea"))).getByRole("button", { name: "Dismiss" });
    act(() => {
      first.focus();
      first.click();
    });
    await waitFor(() => expect(screen.queryByText("First idea")).toBeNull());
    expect(api.dismissNotification).toHaveBeenCalledWith("p1");
    await waitFor(() => expect(document.activeElement).toBe(within(row("Proposed for you", "Second idea")).getByRole("button", { name: "Dismiss" })));

    const last = within(row("Proposed for you", "Second idea")).getByRole("button", { name: "Dismiss" });
    act(() => {
      last.click();
    });
    await waitFor(() => expect(screen.queryByRole("region", { name: "Proposed for you" })).toBeNull());
    expect(api.dismissNotification).toHaveBeenCalledWith("p2");
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Home" })));
  });

  it("F.c shows a proposal title as plain text", async () => {
    const base = await sampleTask();
    renderAt("/", feedApi([task(base, "t1", "One task", "Working")], [], [proposal("p1", "<b>x</b>")]));
    expect(await screen.findByText("<b>x</b>")).toBeTruthy();
    expect(region("Proposed for you").querySelector("b")).toBeNull();
  });

  it("G.a failed approvals show their error and Try again, and the tasks still show", async () => {
    const base = await sampleTask();
    const api = feedApi([task(base, "t1", "One task", "Working")], [], []);
    let fail = true;
    renderAt("/", {
      ...api,
      approvals: {
        ...api.approvals,
        list: async () => {
          if (fail) throw new BrainError(503, "unavailable");
          return [approval("a0", "t1", "Send the statements")];
        },
      },
    });
    const approvals = await screen.findByRole("region", { name: "Needs your approval" });
    expect(within(approvals).getByRole("alert").textContent).toBe("Approvals could not be loaded.Try again");
    expect(row("Underway", "One task")).toBeTruthy();
    fail = false;
    fireEvent.click(within(approvals).getByRole("button", { name: "Try again" }));
    expect(await within(region("Needs your approval")).findByRole("link", { name: "Open task" })).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("region", { name: "Underway" })).toBeNull());
  });

  it("G.b failed notifications show their error and Try again, and the tasks still show", async () => {
    const base = await sampleTask();
    const api = feedApi([task(base, "t1", "One task", "Working")], [], []);
    let fail = true;
    renderAt("/", {
      ...api,
      listNotifications: async () => {
        if (fail) throw new BrainError(503, "unavailable");
        return [proposal("p1", "First idea")];
      },
    });
    const proposals = await screen.findByRole("region", { name: "Proposed for you" });
    expect(within(proposals).getByRole("alert").textContent).toBe("Proposals could not be loaded.Try again");
    expect(row("Underway", "One task")).toBeTruthy();
    fail = false;
    fireEvent.click(within(proposals).getByRole("button", { name: "Try again" }));
    expect(await within(region("Proposed for you")).findByText("First idea")).toBeTruthy();
  });

  it("G.c failed tasks show the Home alert", async () => {
    renderAt("/", {
      ...createStubApi(),
      listTasks: async () => {
        throw new BrainError(503, "unavailable");
      },
    });
    const title = await screen.findByText("Home could not be loaded");
    expect(title.closest('[role="alert"]')?.textContent).toBe("Home could not be loadedReload the page to try again.");
  });

  it("G.d with no provider and one pending approval shows the card, not the provider prompt", async () => {
    const api = feedApi([], [approval("a0", "t1", "Send the statements")], []);
    renderAt("/", { ...api, providers: { ...api.providers, list: async () => [] } });
    expect(await within(await screen.findByRole("region", { name: "Needs your approval" })).findByRole("group")).toBeTruthy();
    expect(screen.queryByText("Connect a provider")).toBeNull();
    expect(screen.queryByRole("link", { name: "All tasks" })).toBeNull();
  });

  it("G.e2 with the sample approval and proposal and no tasks shows the feed and no setup prompt", async () => {
    renderAt("/", { ...createStubApi(), listTasks: async () => [] });
    expect(await screen.findByRole("region", { name: "Needs your approval" })).toBeTruthy();
    expect(row("Proposed for you", "Archive the filed receipts")).toBeTruthy();
    expect(screen.queryByText("Your first task")).toBeNull();
    expect(screen.queryByText("Connect a provider")).toBeNull();
    expect(screen.queryByText("Add an agent")).toBeNull();
    expect(screen.queryByRole("region", { name: "Underway" })).toBeNull();
  });

  it("shows the h1 alone while the approvals are still loading", async () => {
    const api = feedApi([], [], []);
    renderAt("/", { ...api, approvals: { ...api.approvals, list: () => new Promise<Approval[]>(() => {}) } });
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByText("Your first task")).toBeNull();
    expect(screen.queryByRole("heading", { level: 2 })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  const parts = {
    approvals: { title: "Needs your approval", message: "Approvals could not be loaded.", row: "Send the statements" },
    proposals: { title: "Proposed for you", message: "Proposals could not be loaded.", row: "First idea" },
  } as const;

  /** Home with one task underway, where this part's read goes through `read` first and fails until told otherwise. */
  async function failedPart(part: keyof typeof parts) {
    const api = feedApi([task(await sampleTask(), "t1", "One task", "Working")], [], []);
    const read = vi.fn<() => Promise<void>>(async () => {
      throw new BrainError(503, "unavailable");
    });
    renderAt("/", {
      ...api,
      approvals: {
        ...api.approvals,
        list: async () => {
          if (part === "approvals") await read();
          return [approval("a0", "t9", "Send the statements")];
        },
      },
      listNotifications: async () => {
        if (part === "proposals") await read();
        return [proposal("p1", "First idea")];
      },
    });
    await screen.findByText(parts[part].message, undefined, { timeout: 3000 });
    return read;
  }

  /** Holds the next read until release. */
  function hold(read: Awaited<ReturnType<typeof failedPart>>) {
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    read.mockImplementation(() => held);
    return release;
  }

  function partAlert(part: keyof typeof parts) {
    return within(region(parts[part].title)).getByRole("alert");
  }

  function tryAgain(part: keyof typeof parts) {
    return within(partAlert(part)).getByRole<HTMLButtonElement>("button", { name: "Try again" });
  }

  it.each(["approvals", "proposals"] as const)("UPM-598 keeps the %s error and the feed while Try again reads", async (part) => {
    const read = await failedPart(part);
    const release = hold(read);
    const before = read.mock.calls.length;
    fireEvent.click(tryAgain(part));
    await waitFor(() => expect(read).toHaveBeenCalledTimes(before + 1));
    await waitFor(() => expect(tryAgain(part).disabled).toBe(true));
    expect(partAlert(part).textContent).toBe(`${parts[part].message}Try again`);
    expect(row("Underway", "One task")).toBeTruthy();
    fireEvent.click(tryAgain(part));
    expect(read).toHaveBeenCalledTimes(before + 1);

    release();
    await waitFor(() => expect(region(parts[part].title).textContent).toContain(parts[part].row));
    expect(screen.queryByText(parts[part].message)).toBeNull();
  });

  it("UPM-598 keeps the approvals error when Try again fails again", async () => {
    const read = await failedPart("approvals");
    const alert = partAlert("approvals");
    const before = read.mock.calls.length;
    fireEvent.click(tryAgain("approvals"));
    // A 5xx is tried three times before the read fails.
    await waitFor(() => expect(read).toHaveBeenCalledTimes(before + 3), { timeout: 3000 });
    await waitFor(() => expect(tryAgain("approvals").disabled).toBe(false));
    expect(partAlert("approvals")).toBe(alert);
    expect(alert.textContent).toBe("Approvals could not be loaded.Try again");
    expect(row("Underway", "One task")).toBeTruthy();
  });

  it("UPM-598 keeps the approvals error when the tab's focus reads it again", async () => {
    const read = await failedPart("approvals");
    hold(read);
    const before = read.mock.calls.length;
    act(() => {
      window.dispatchEvent(new Event("visibilitychange"));
    });
    await waitFor(() => expect(read).toHaveBeenCalledTimes(before + 1));
    await waitFor(() => expect(tryAgain("approvals").disabled).toBe(true));
    expect(partAlert("approvals").textContent).toBe("Approvals could not be loaded.Try again");
    expect(row("Underway", "One task")).toBeTruthy();
  });
});
