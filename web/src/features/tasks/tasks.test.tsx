import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { BrainError, type ApiClient, type Approval, type Task } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { StepUpCanceled } from "../../app/passkeys";
import { AppProviders } from "../../theme";
import { ApprovalAnnouncer } from "./approval-card";
import type { Subtask } from "./types";

const placeholder = "The final result shows up here when the task is done.";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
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

function sidebar() {
  return screen.getByRole("navigation", { name: "Main" });
}

function chooseFilter(name: "All" | "Underway" | "Needs approval" | "Done" | "Failed") {
  const radio = within(screen.getByTestId("task-filter")).getByRole("radio", { name });
  act(() => {
    radio.click();
  });
}

function headerStatus() {
  return document.querySelector(".task-header .upmo-status-badge")?.textContent;
}

const approvalName = "Approve the plan: Send the daily finance digest";

function approvalCard() {
  return screen.findByRole("group", { name: approvalName });
}

function taskList() {
  return screen.getByRole("list", { name: "Tasks" });
}

async function openNewTask() {
  fireEvent.click(await screen.findByRole("button", { name: "New task" }));
  return within(await screen.findByRole("dialog", { name: "New task" }));
}

describe("tasks", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("filters the list and counts the visible tasks", async () => {
    renderAt("/tasks");
    expect(await screen.findByText("Daily finance digest")).toBeTruthy();
    expect(screen.getByTestId("task-count").textContent).toBe("5 tasks");
    const alert = await approvalCard();
    expect(alert.textContent).toContain(approvalName);
    expect(alert.textContent).toContain(
      "Read the plan below, then approve it or say what should change.",
    );
    expect(alert.compareDocumentPosition(taskList()) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    chooseFilter("Underway");
    expect(within(taskList()).getByText("Mail triage")).toBeTruthy();
    expect(within(taskList()).queryByText("Daily finance digest")).toBeNull();
    expect(screen.getByTestId("task-count").textContent).toBe("1 task");

    chooseFilter("Needs approval");
    expect(within(taskList()).getByText("Daily finance digest")).toBeTruthy();
    expect(within(taskList()).queryByText("Mail triage")).toBeNull();
    expect(screen.getByTestId("task-count").textContent).toBe("1 task");

    chooseFilter("Done");
    expect(within(taskList()).getByText("File the receipts")).toBeTruthy();
    expect(screen.getByTestId("task-count").textContent).toBe("1 task");

    chooseFilter("Failed");
    expect(within(taskList()).getByText("Weekly close")).toBeTruthy();
    expect(within(taskList()).getByText("Fix the flaky login test")).toBeTruthy();
    expect(within(taskList()).getAllByText("Failed")).toHaveLength(2);
    expect(screen.getByTestId("task-count").textContent).toBe("2 tasks");

    chooseFilter("All");
    expect(within(taskList()).getAllByTestId("task-status").map((badge) => badge.textContent)).toEqual([
      "Needs approval",
      "Preparing",
      "Done",
      "Failed",
      "Failed",
    ]);
    expect(screen.getByTestId("task-count").textContent).toBe("5 tasks");
  });

  it.each([
    ...(["Planning", "Working", "Verifying"] as const).map((phase) => ({ phase, runner_owned: false })),
    ...(["Planning", "Working", "Verifying"] as const).map((phase) => ({ phase, runner_owned: true })),
  ])("UPM-534 shows no Next phase on a $phase task (runner owned: $runner_owned)", async (change) => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      getTask: async (id) => ({
        ...await stub.getTask(id), ...change, can_control: true, pause_reason: null,
        budgetMicroUsd: 2_000_000, spentMicroUsd: 0,
      }),
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe(change.phase);
    expect(screen.queryByRole("button", { name: "Next phase" })).toBeNull();
    expect(screen.queryByText(/Next phase/)).toBeNull();
  });

  it("UPM-199 the stub refuses to advance a task out of Verifying", async () => {
    const api = createStubApi();
    for (const phase of ["Planning", "Working", "Verifying"]) {
      expect((await api.nextPhase("aster-mail")).phase).toBe(phase);
    }
    const again = await api.nextPhase("aster-mail");
    expect(again.phase).toBe("Verifying");
    expect(again.status).toBe("Working");
  });

  it("UPM-200 shows a finished task's result and its recorded events", async () => {
    renderAt("/tasks/aster-done");
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    act(() => {
      screen.getByRole("tab", { name: "Result" }).click();
    });
    expect(screen.getByTestId("task-result").textContent).toBe("The receipts are filed.");
    act(() => {
      screen.getByRole("tab", { name: "Activity" }).click();
    });
    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    const activity = screen.getByRole("region", { name: "Activity" });
    expect(within(activity).getByText("6 events")).toBeTruthy();
    expect(within(activity).getByText("Verifying")).toBeTruthy();
  });

  it("shows a nested subtask under its parent", async () => {
    renderAt("/tasks/aster-mail");
    const tree = await screen.findByRole("list", { name: "Subtasks" });
    const parent = within(tree).getByText("Read the mailbox").closest("li");
    expect(parent).toBeTruthy();
    expect(within(parent as HTMLElement).getByText("Flag the invoices")).toBeTruthy();
    expect(within(parent as HTMLElement).queryByText("Draft the replies")).toBeNull();
    expect(within(tree).getByText("Draft the replies")).toBeTruthy();
  });

  it("hides the subtask tree when a task has none", async () => {
    renderAt("/tasks/aster-done");
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    expect(screen.queryByRole("list", { name: "Subtasks" })).toBeNull();
  });

  it("shows the budget with its cost, limit and pause threshold in words", async () => {
    renderAt("/tasks/aster-done");
    expect(await screen.findByRole("heading", { level: 4, name: "Budget" })).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Budget used" })).toBeTruthy();
    expect(screen.getByText(/of .* · \d+k tokens · pauses at \d+%/)).toBeTruthy();
    expect(screen.getByRole("link", { name: "See usage for this task" })).toBeTruthy();
  });

  it("approves a waiting task and keeps it in its phase", async () => {
    renderAt("/tasks/aster-digest");
    const heading = await screen.findByRole("heading", { level: 1, name: "Daily finance digest" });
    const alert = await approvalCard();
    expect(alert.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(headerStatus()).toBe("Needs approval");
    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Planning");
    expect(screen.getByRole("button", { name: "Notifications, 5 unread" })).toBeTruthy();

    act(() => {
      within(alert).getByRole("button", { name: "Approve" }).click();
    });
    await toastSays("Approved.");

    await waitFor(() => {
      expect(screen.queryByRole("group", { name: approvalName })).toBeNull();
      expect(headerStatus()).toBe("Planning");
      expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    });
    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Planning");
    expect(screen.queryByRole("button", { name: "Next phase" })).toBeNull();

    const current = within(sidebar())
      .getAllByRole("link")
      .filter((link) => link.getAttribute("aria-current") === "page");
    expect(current.map((link) => link.textContent?.trim())).toEqual(["Tasks"]);
  });

  it("deny keeps the task working", async () => {
    renderAt("/tasks/aster-digest");
    const alert = await approvalCard();
    act(() => {
      within(alert).getByRole("button", { name: "Deny" }).click();
    });
    await toastSays("Denied.");
    await waitFor(() => {
      expect(screen.queryByRole("group", { name: approvalName })).toBeNull();
      expect(headerStatus()).toBe("Planning");
      expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    });
    expect(screen.getByRole("listitem", { current: "step" }).textContent).toBe("Planning");
  });

  describe("UPM-542 plan approval card", () => {
    function recording() {
      const stub = createStubApi();
      const calls: Array<[string, string, string | undefined]> = [];
      const client: ApiClient = {
        ...stub,
        approvals: {
          ...stub.approvals,
          approve(id, answer) {
            calls.push(["approve", id, answer]);
            return stub.approvals.approve(id, answer);
          },
          deny(id, note) {
            calls.push(["deny", id, note]);
            return stub.approvals.deny(id, note);
          },
        },
      };
      return { client, calls };
    }

    it.each([
      ["  narrow scope  ", "narrow scope"],
      ["", undefined],
      ["   ", undefined],
    ])("denies with %j and sends %j", async (typed, sent) => {
      const { client, calls } = recording();
      renderAt("/tasks/aster-digest", client);
      const card = await approvalCard();
      const note = within(card).getByLabelText("What should change?") as HTMLTextAreaElement;
      expect(note.maxLength).toBe(4000);
      fireEvent.change(note, { target: { value: typed } });
      fireEvent.click(within(card).getByRole("button", { name: "Deny" }));
      await waitFor(() => expect(screen.queryByRole("group", { name: approvalName })).toBeNull());
      expect(calls).toEqual([["deny", "aster-approval", sent]]);
    });

    it("approves the plan with no answer, whatever the note says", async () => {
      const { client, calls } = recording();
      renderAt("/tasks/aster-digest", client);
      const card = await approvalCard();
      fireEvent.change(within(card).getByLabelText("What should change?"), { target: { value: "ignored" } });
      fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
      await waitFor(() => expect(screen.queryByRole("group", { name: approvalName })).toBeNull());
      expect(calls).toEqual([["approve", "aster-approval", undefined]]);
    });

    it("turns both buttons off while a decision is on its way", async () => {
      const stub = createStubApi();
      renderAt("/tasks/aster-digest", {
        ...stub,
        approvals: { ...stub.approvals, deny: () => new Promise(() => {}) },
      });
      const card = await approvalCard();
      fireEvent.click(within(card).getByRole("button", { name: "Deny" }));
      await waitFor(() => {
        expect((within(card).getByRole("button", { name: "Deny" }) as HTMLButtonElement).disabled).toBe(true);
        expect((within(card).getByRole("button", { name: "Approve" }) as HTMLButtonElement).disabled).toBe(true);
      });
    });
  });

  it("returns copies and refuses the next phase while an approval is waiting", async () => {
    const api = createStubApi();
    const listed = await api.listTasks();
    listed[0]!.title = "Mutated";
    const again = await api.listTasks();
    expect(again[0]?.title).toBe("Daily finance digest");

    const stuck = await api.nextPhase("aster-digest");
    expect(stuck.status).toBe("Needs approval");
    expect(stuck.phase).toBe("Planning");
    stuck.status = "Done";
    const still = await api.listTasks();
    expect(still.find((task) => task.id === "aster-digest")?.status).toBe("Needs approval");

    const approved = await api.approvals.approve("aster-approval");
    expect(approved.state).toBe("approved");
    approved.action = "Mutated";
    const stored = (await api.approvals.list()).find((item) => item.id === "aster-approval");
    expect(stored?.state).toBe("approved");
    expect(stored?.action).toBe("Send the daily finance digest");

    const moved = await api.nextPhase("aster-digest");
    expect(moved.phase).toBe("Working");
    expect(moved.status).toBe("Working");

    const deniedApi = createStubApi();
    const denied = await deniedApi.approvals.deny("aster-approval");
    expect(denied.state).toBe("denied");
    const digest = (await deniedApi.listTasks()).find((task) => task.id === "aster-digest");
    expect(digest?.status).toBe("Working");
  });

  it("shows a failed task on the phase it failed in", async () => {
    renderAt("/tasks/aster-failed");
    expect(await screen.findByRole("heading", { level: 1, name: "Weekly close" })).toBeTruthy();
    expect(headerStatus()).toBe("Failed");
    const rail = screen.getByRole("list", { name: "Phases" });
    expect(within(rail).getByRole("listitem", { current: "step" }).textContent).toBe("Verifying");
    expect(screen.queryByRole("button", { name: "Next phase" })).toBeNull();
    expect(screen.getByRole("img", { name: "Run 4: Done" })).toBeTruthy();
  });

  it("offers no Pause on a manual Working task, since no server pause exists for it", async () => {
    renderAt("/tasks/aster-mail");
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Pause" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
    expect(headerStatus()).toBe("Preparing");
  });

  it("renders the task when approvals fail and refetches them on Retry", async () => {
    const stub = createStubApi();
    let failing = true;
    renderAt("/tasks/aster-mail", {
      ...stub,
      approvals: {
        ...stub.approvals,
        list: async () => {
          if (failing) throw new BrainError(500, "approvals", "approvals");
          return stub.approvals.list();
        },
      },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const alert = await screen.findByText("Approvals could not be loaded.");
    expect(alert.getAttribute("role")).toBe("alert");
    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.queryByText("Approvals could not be loaded.")).toBeNull());
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it("offers no Pause on a Done task", async () => {
    renderAt("/tasks/aster-done");
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Pause" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("offers no Pause on a Failed task", async () => {
    renderAt("/tasks/aster-failed");
    expect(await screen.findByRole("heading", { level: 1, name: "Weekly close" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Pause" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("shows the spent share of the budget, not the pause threshold", async () => {
    renderAt("/tasks/aster-digest");
    expect(await screen.findByRole("heading", { level: 1, name: "Daily finance digest" })).toBeTruthy();
    expect(screen.getByText("42%")).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Budget used" }).getAttribute("aria-valuenow")).toBe(
      "42",
    );
    expect(screen.getByText(/pauses at 90%/)).toBeTruthy();
  });

  it("lists the events with their tool calls", async () => {
    renderAt("/tasks/aster-digest");
    expect(await screen.findByRole("heading", { level: 1, name: "Daily finance digest" })).toBeTruthy();
    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    const stream = screen.getByRole("region", { name: "Activity" });
    expect(within(stream).getByText("10 events")).toBeTruthy();
    expect(within(stream).getByText("Plan written: 4 steps")).toBeTruthy();
    const trace = within(stream).getByRole("button", { name: /write_artifact/ });
    expect(trace.getAttribute("aria-expanded")).toBe("false");
    act(() => {
      trace.click();
    });
    expect(trace.getAttribute("aria-expanded")).toBe("true");
    expect(within(stream).getByText("Arguments")).toBeTruthy();
  });

  it("UPM-502 says a Failed task wrote no result, and keeps the pending and done copy", async () => {
    renderAt("/tasks/aster-failed");
    expect(await screen.findByRole("heading", { level: 1, name: "Weekly close" })).toBeTruthy();
    act(() => {
      screen.getByRole("tab", { name: "Result" }).click();
    });
    expect(screen.getByTestId("task-result").textContent).toBe(
      "This task failed before it wrote a result. The Activity tab shows what happened.",
    );
    cleanup();

    renderAt("/tasks/aster-mail");
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    act(() => {
      screen.getByRole("tab", { name: "Result" }).click();
    });
    expect(screen.getByTestId("task-result").textContent).toBe(placeholder);
    cleanup();

    renderAt("/tasks/aster-done");
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    act(() => {
      screen.getByRole("tab", { name: "Result" }).click();
    });
    expect(screen.getByTestId("task-result").textContent).toBe("The receipts are filed.");
  });

  it("UPM-502 shows only the summary under Result and the files under Artifacts", async () => {
    renderAt("/tasks/aster-digest");
    expect(await screen.findByRole("heading", { level: 1, name: "Daily finance digest" })).toBeTruthy();
    expect(screen.getByText("#finance on Slack")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Change delivery channel" })).toBeNull();
    const resultTab = screen.getByRole("tab", { name: "Result" });
    expect(resultTab.textContent).toBe("Result");
    act(() => {
      resultTab.click();
    });
    const panel = screen.getByRole("tabpanel", { name: "Result" });
    expect(within(panel).getAllByRole("heading").map((heading) => heading.textContent)).toEqual(["Summary"]);
    expect(within(panel).queryByRole("tablist", { name: "Artifacts" })).toBeNull();

    act(() => {
      screen.getByRole("tab", { name: "Artifacts" }).click();
    });
    const table = await screen.findByRole("table", { name: "Artifacts" });
    expect(within(table).getByRole("button", { name: "invoices-oct.csv" })).toBeTruthy();
  });

  it("UPM-199 creates a task from the New task dialog and opens it", async () => {
    renderAt("/tasks");
    expect(await screen.findByText("Daily finance digest")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "New task" }).click();
    });
    const dialog = await screen.findByRole("dialog", { name: "New task" });
    const goal = within(dialog).getByLabelText(/Goal/);
    expect(await within(dialog).findByLabelText("Agent")).toBeTruthy();
    expect(within(dialog).getByText("0 of 200 characters")).toBeTruthy();
    expect((within(dialog).getByRole("button", { name: "Create task" }) as HTMLButtonElement).disabled).toBe(true);

    fireEvent.change(goal, { target: { value: "Tidy the shared drive" } });
    expect(within(dialog).getByText("21 of 200 characters")).toBeTruthy();
    act(() => {
      within(dialog).getByRole("button", { name: "Create task" }).click();
    });
    await toastSays("Task created.");

    expect(await screen.findByRole("heading", { level: 1, name: "Tidy the shared drive" })).toBeTruthy();
    expect(screen.queryByRole("dialog", { name: "New task" })).toBeNull();
    expect(headerStatus()).toBe("Planning");
    expect(screen.getByRole("button", { name: "End" })).toBeTruthy();
  });

  it("UPM-199 refuses a goal over 200 characters and an empty one", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(stub.createTask);
    renderAt("/tasks", { ...stub, createTask });
    expect(await screen.findByText("Daily finance digest")).toBeTruthy();
    act(() => {
      screen.getByRole("button", { name: "New task" }).click();
    });
    const dialog = await screen.findByRole("dialog", { name: "New task" });
    const goal = within(dialog).getByLabelText(/Goal/);
    const create = within(dialog).getByRole("button", { name: "Create task" }) as HTMLButtonElement;

    fireEvent.change(goal, { target: { value: "x".repeat(201) } });
    expect(within(dialog).getByText("201 of 200 characters")).toBeTruthy();
    expect(within(dialog).getByText("Keep the goal to 200 characters or fewer.")).toBeTruthy();
    expect(create.disabled).toBe(true);

    fireEvent.change(goal, { target: { value: "x".repeat(200) } });
    expect(within(dialog).queryByText("Keep the goal to 200 characters or fewer.")).toBeNull();
    expect(create.disabled).toBe(false);

    fireEvent.change(goal, { target: { value: "   " } });
    expect(within(dialog).getByText("Describe the goal in 1 to 200 characters.")).toBeTruthy();
    expect(create.disabled).toBe(true);
    expect(createTask).not.toHaveBeenCalled();
  });

  it("UPM-534 offers no Repository or Auto run and opens a runner task with the picked agent", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(stub.createTask);
    renderAt("/tasks", { ...stub, createTask });
    const dialog = await openNewTask();
    expect((await dialog.findByLabelText<HTMLInputElement>("Agent")).value).toBe("Research");
    expect(dialog.queryByLabelText("Repository")).toBeNull();
    expect(dialog.queryByRole("button", { name: "Advanced" })).toBeNull();
    expect(dialog.queryByRole("switch")).toBeNull();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "  Plain goal  " } });
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    expect(await screen.findByRole("heading", { level: 1, name: "Plain goal" })).toBeTruthy();
    expect(createTask).toHaveBeenCalledTimes(1);
    expect(createTask).toHaveBeenCalledWith("Plain goal", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: expect.any(String),
    });
  });

  it("UPM-502 says a large budget needs the passkey when the step-up is canceled", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(async () => {
      throw new BrainError(403, "sign in again");
    });
    renderAt("/tasks", { ...stub, createTask });
    const dialog = await openNewTask();
    expect(await dialog.findByLabelText("Agent")).toBeTruthy();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "Fix the build" } });
    fireEvent.change(dialog.getByLabelText(/Budget/), { target: { value: "5.00" } });
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    const alert = await dialog.findByRole("alert");
    expect(alert.textContent).toBe("A budget above 2.00 USD needs your passkey. The task was not created.");
    expect(createTask).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("dialog", { name: "New task" })).toBeTruthy();
  });

  it("UPM-532 8.i says nothing was changed and keeps the goal when the step-up is canceled", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(async () => {
      throw new StepUpCanceled();
    });
    renderAt("/tasks", { ...stub, createTask });
    const dialog = await openNewTask();
    expect(await dialog.findByLabelText("Agent")).toBeTruthy();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "Fix the build" } });
    fireEvent.change(dialog.getByLabelText(/Budget/), { target: { value: "5.00" } });
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    expect((await dialog.findByRole("alert")).textContent).toBe("Nothing was changed.");
    expect(createTask).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("dialog", { name: "New task" })).toBeTruthy();
    expect((dialog.getByLabelText(/Goal/) as HTMLTextAreaElement).value).toBe("Fix the build");
  });

  it("hides manual and owner controls on a runner task shared with an editor", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      getTask: async (id) => ({
        ...await stub.getTask(id),
        phase: "Planning",
        runner_owned: true,
        can_control: false,
        can_edit: true,
        pause_reason: "limit",
        budgetMicroUsd: 2_000_000,
        spentMicroUsd: 0,
      }),
    });
    expect(await screen.findByRole("button", { name: "Fail" })).toBeTruthy();
    expect(screen.getByText("Only the owner can fund, resume or end this task.").closest("aside")).toBeTruthy();
    for (const name of ["Next phase", "Pause", "Fund", "Resume", "End"]) {
      expect(screen.queryByRole("button", { name })).toBeNull();
    }
    expect(screen.queryByTestId("next-phase-note")).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Message this task" })).toBeNull();
  });

  it("shows Paused in the list row of a runner task paused while working", async () => {
    const stub = createStubApi();
    const paused: Task = { ...await stub.getTask("aster-mail"), phase: "Working", runner_owned: true, pause_reason: "budget" };
    renderAt("/tasks", {
      ...stub,
      listTasks: async () => [paused, { ...paused, id: "manual", title: "Manual task", runner_owned: false }],
    });
    const row = await screen.findByRole("link", { name: /Mail triage/ });
    expect(within(row).getByTestId("task-status").textContent).toBe("Paused");
    expect(within(screen.getByRole("link", { name: /Manual task/ })).getByTestId("task-status").textContent).toBe("Working");
  });

  it("hides the composer on a closed manual task and says it is closed", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", { ...stub, getTask: async (id) => ({ ...await stub.getTask(id), status: "Done" }) });
    expect(await screen.findByText("This task is closed.")).toBeTruthy();
    expect(screen.queryByRole("textbox", { name: "Message this task" })).toBeNull();
    expect(screen.queryByText("You have view-only access to this task.")).toBeNull();
  });

  it("hides the composer on a manual task the person can only view", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", { ...stub, getTask: async (id) => ({ ...await stub.getTask(id), can_edit: false }) });
    expect(await screen.findByText("You have view-only access to this task.")).toBeTruthy();
    expect(screen.queryByRole("textbox", { name: "Message this task" })).toBeNull();
  });

  it("shows no composer note on a working runner task", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      getTask: async (id) => ({ ...await stub.getTask(id), runner_owned: true, can_edit: true }),
    });
    await screen.findByRole("heading", { name: "Mail triage", level: 1 });
    expect(screen.queryByRole("textbox", { name: "Message this task" })).toBeNull();
    expect(screen.queryByText("This task is closed.")).toBeNull();
    expect(screen.queryByText("You have view-only access to this task.")).toBeNull();
  });

  it.each([
    [403, "unauthorized", "You no longer have access to this task."],
    [404, "no such task", "This task is not in the workspace."],
  ] as const)("drops the shown task when a read answers %i", async (status, error, sentence) => {
    const stub = createStubApi();
    let refused = false;
    renderAt("/tasks/aster-mail", {
      ...stub,
      getTask: async (id) => {
        if (refused) throw new BrainError(status, error);
        return stub.getTask(id);
      },
    });
    const box = await screen.findByRole("textbox", { name: "Message this task" });
    refused = true;
    // The post reads the task again, and that read is refused.
    fireEvent.change(box, { target: { value: "Skip the newsletters" } });
    fireEvent.click(screen.getByRole("button", { name: "Send message" }));
    expect(await screen.findByText(sentence)).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Mail triage", level: 1 })).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Message this task" })).toBeNull();
  });

  it("shows a queued runner task in the list row and detail", async () => {
    const stub = createStubApi();
    const queued: Task = { ...await stub.getTask("aster-mail"), runner_owned: true, run_state: "queued" };
    renderAt("/tasks", {
      ...stub,
      listTasks: async () => [queued, { ...queued, id: "closed", title: "Closed task", status: "Failed" }],
      getTask: async () => queued,
    });
    const row = await screen.findByRole("link", { name: /Mail triage/ });
    expect(within(row).getByText("Queued")).toBeTruthy();
    expect(within(row).getByText("Waiting for a free run slot.")).toBeTruthy();
    expect(within(screen.getByRole("link", { name: /Closed task/ })).queryByText("Queued")).toBeNull();
    fireEvent.click(row);
    await screen.findByRole("heading", { name: "Mail triage", level: 1 });
    expect(screen.getByText("Queued")).toBeTruthy();
    expect(screen.getByText("Waiting for a free run slot.")).toBeTruthy();
  });

  it("shows a runner task waiting for its subtasks in the list row and detail", async () => {
    const stub = createStubApi();
    const awaiting: Task = { ...await stub.getTask("aster-mail"), runner_owned: true, run_state: "awaiting" };
    renderAt("/tasks", {
      ...stub,
      listTasks: async () => [awaiting],
      getTask: async () => awaiting,
    });
    const row = await screen.findByRole("link", { name: /Mail triage/ });
    expect(within(row).getByText("Waiting for subtasks")).toBeTruthy();
    expect(within(row).queryByText("Queued")).toBeNull();
    fireEvent.click(row);
    await screen.findByRole("heading", { name: "Mail triage", level: 1 });
    expect(screen.getByText("Waiting for subtasks")).toBeTruthy();
    expect(screen.queryByText("Queued")).toBeNull();
  });

  it.each([
    ["budget", "Paused: the budget is spent. Add funds to continue."],
    ["limit", "Paused: the monthly spend limit is reached. It resumes when the limit is raised or the month turns."],
    ["ended", "Ended by the owner. Resume to continue."],
  ] as const)("shows the %s sentence and Paused status while working", async (pause_reason, sentence) => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      getTask: async (id) => ({ ...await stub.getTask(id), runner_owned: true, pause_reason }),
    });
    expect(await screen.findByText(sentence)).toBeTruthy();
    expect(headerStatus()).toBe("Paused");
  });

  it("hides the pause sentence after a runner task fails", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      getTask: async (id) => ({
        ...await stub.getTask(id), status: "Failed", runner_owned: true, pause_reason: "ended",
      }),
    });
    await screen.findByRole("heading", { name: "Mail triage", level: 1 });
    expect(headerStatus()).toBe("Failed");
    expect(screen.queryByText("Ended by the owner. Resume to continue.")).toBeNull();
  });

  it("funds a runner by the amount to add and rejects invalid amounts or totals", async () => {
    const stub = createStubApi();
    const opened = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 999_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000022",
    });
    renderAt(`/tasks/${opened.id}`, stub);
    fireEvent.click(await screen.findByRole("button", { name: "Fund" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Fund task" }));
    const amount = dialog.getByLabelText<HTMLInputElement>("Amount to add (USD)");
    const add = dialog.getByRole<HTMLButtonElement>("button", { name: "Add funds" });
    expect(amount.value).toBe("2.00");
    expect(dialog.getByText("The budget cannot go above 1000.00 USD.")).toBeTruthy();
    expect(add.disabled).toBe(true);
    fireEvent.change(amount, { target: { value: "0.015" } });
    expect(dialog.getByText("Enter an amount from 0.01 to 1000.00 USD.")).toBeTruthy();
    fireEvent.submit(add.form!);
    expect((await stub.getTask(opened.id)).budgetMicroUsd).toBe(999_000_000);
    fireEvent.change(amount, { target: { value: "1.00" } });
    fireEvent.click(add);
    await toastSays("Funds added.");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Fund task" })).toBeNull());
    expect((await stub.getTask(opened.id)).budgetMicroUsd).toBe(1_000_000_000);
  });

  it("shows the ceiling sentence and keeps the dialog open when the server refuses the add", async () => {
    const stub = createStubApi();
    const opened = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000025",
    });
    const fundTask = vi.fn<ApiClient["fundTask"]>(async () => {
      throw new BrainError(400, "invalid", "the task input was refused");
    });
    renderAt(`/tasks/${opened.id}`, { ...stub, fundTask });
    fireEvent.click(await screen.findByRole("button", { name: "Fund" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Fund task" }));
    fireEvent.change(dialog.getByLabelText("Amount to add (USD)"), { target: { value: "1.25" } });
    fireEvent.click(dialog.getByRole("button", { name: "Add funds" }));
    expect((await dialog.findByRole("alert")).textContent).toBe("The budget cannot go above 1000.00 USD.");
    expect(fundTask).toHaveBeenCalledWith(opened.id, 1_250_000);
    expect(screen.getByRole("dialog", { name: "Fund task" })).toBeTruthy();
    await settle();
    expect(toaster().children).toHaveLength(0);
  });

  it("enforces owner access and keeps an ended task paused after funding in the stub", async () => {
    const stub = createStubApi();
    const { id } = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000023",
    });
    await expect(stub.resumeTask(id)).rejects.toMatchObject({ status: 409 });
    await expect(stub.fundTask(id, 1_000_000_001)).rejects.toMatchObject({ status: 400 });
    const ended = await stub.endTask(id);
    expect(ended).toMatchObject({ run_state: "ended", pause_reason: "ended" });
    expect(await stub.endTask(id)).toEqual(ended);
    expect(await stub.fundTask(id, 1_250_000)).toMatchObject({ budgetMicroUsd: 3_250_000, pause_reason: "ended" });
    await expect(stub.fundTask(id, 0)).rejects.toMatchObject({ status: 400 });
    await expect(stub.fundTask(id, 996_750_001)).rejects.toMatchObject({ status: 400 });
    expect(await stub.fundTask(id, 1_250_000)).toMatchObject({ budgetMicroUsd: 4_500_000 });
    expect(await stub.resumeTask(id)).toMatchObject({ run_state: "admitted", pause_reason: null });
    await stub.me.viewAs("member");
    expect((await stub.getTask(id)).can_control).toBe(false);
    for (const write of [stub.endTask(id), stub.resumeTask(id), stub.fundTask(id, 1_000_000)]) {
      await expect(write).rejects.toMatchObject({ status: 403 });
    }
  });

  it("ends and resumes a runner-owned task in Verifying in the stub", async () => {
    const stub = createStubApi();
    const { id } = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000026",
    });
    expect((await stub.nextPhase(id)).phase).toBe("Working");
    expect((await stub.nextPhase(id)).phase).toBe("Verifying");
    expect(await stub.endTask(id)).toMatchObject({ phase: "Verifying", run_state: "ended", pause_reason: "ended" });
    expect(await stub.resumeTask(id)).toMatchObject({ phase: "Verifying", run_state: "admitted", pause_reason: null });
  });

  it("keeps a task waiting for its subtasks when the stub ends and resumes it", async () => {
    const stub = createStubApi({ awaitingSubtasks: true });
    const { id } = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000024",
    });
    expect(await stub.getTask(id)).toMatchObject({ run_state: "awaiting", pause_reason: null });
    expect(await stub.endTask(id)).toMatchObject({ run_state: "awaiting", pause_reason: "ended" });
    expect(await stub.resumeTask(id)).toMatchObject({ run_state: "awaiting", pause_reason: null });
  });

  async function endWith(subtasks: Subtask[], endTask?: ApiClient["endTask"]) {
    const stub = createStubApi();
    const { id } = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000026",
    });
    const end = vi.fn<ApiClient["endTask"]>(endTask ?? stub.endTask);
    renderAt(`/tasks/${id}`, {
      ...stub,
      endTask: end,
      getTask: async (taskId) => ({ ...await stub.getTask(taskId), subtasks }),
    });
    fireEvent.click(await screen.findByRole("button", { name: "End" }));
    const dialog = within(await screen.findByRole("dialog", { name: "Stop this run?" }));
    return { id, end, dialog };
  }

  it("UPM-529 asks before ending a run with no open subtasks and Cancel ends nothing", async () => {
    const { end, dialog } = await endWith([{ id: "s1", title: "Sort the receipts", status: "Done" }]);
    expect(dialog.getByText("You can resume this run later.")).toBeTruthy();
    expect(dialog.queryByText(/subtask/)).toBeNull();
    fireEvent.click(dialog.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Stop this run?" })).toBeNull());
    expect(end).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "End" })).toBeTruthy();
    expect(screen.queryByText("Ended by the owner. Resume to continue.")).toBeNull();
  });

  it("UPM-529 names the one open subtask that fails and ends the run on Stop run", async () => {
    const { id, end, dialog } = await endWith([
      { id: "s1", title: "Sort the receipts", status: "Working" },
      { id: "s2", title: "File the scans", status: "Failed" },
    ]);
    expect(dialog.getByText("It permanently fails 1 open subtask. You can resume this run later.")).toBeTruthy();
    fireEvent.click(dialog.getByRole("button", { name: "Stop run" }));
    await toastSays("Task ended.");
    expect(await screen.findByText("Ended by the owner. Resume to continue.")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Stop this run?" })).toBeNull());
    expect(end).toHaveBeenCalledTimes(1);
    expect(end).toHaveBeenCalledWith(id);

    fireEvent.click(screen.getByRole("button", { name: "Resume" }));
    await toastSays("Task resumed.");
    await waitFor(() => expect(screen.queryByText("Ended by the owner. Resume to continue.")).toBeNull());
  });

  it("UPM-599 says when a task was not resumed", async () => {
    const stub = createStubApi();
    const { id } = await stub.createTask("File the receipts", undefined, {
      agentId: "agent-research", budgetMicroUsd: 2_000_000, idempotencyKey: "01990000-0000-7000-8000-000000000027",
    });
    // The page shows a pause the stub does not have, so the stub refuses the resume as the brain does.
    renderAt(`/tasks/${id}`, { ...stub, getTask: async (taskId) => ({ ...await stub.getTask(taskId), pause_reason: "limit" }) });
    fireEvent.click(await screen.findByRole("button", { name: "Resume" }));
    await toastSays("the task cannot take that step");
    await settle();
    expect(within(toaster()).queryByText("Task resumed.")).toBeNull();
  });

  it("UPM-529 counts open subtasks at every depth", async () => {
    const { end, dialog } = await endWith([
      {
        id: "s1", title: "Sort the receipts", status: "Working", children: [
          { id: "s1a", title: "Read the mail", status: "Needs approval" },
          { id: "s1b", title: "Read the drafts", status: "Done" },
        ],
      },
    ]);
    expect(dialog.getByText("It permanently fails 2 open subtasks. You can resume this run later.")).toBeTruthy();
    expect(end).not.toHaveBeenCalled();
  });

  it("UPM-529 keeps the dialog open with the error when ending fails", async () => {
    const { end, dialog } = await endWith([], async () => {
      throw new BrainError(409, "conflict", "The task cannot take that step.");
    });
    fireEvent.click(dialog.getByRole("button", { name: "Stop run" }));
    expect((await dialog.findByRole("alert")).textContent).toBe("The task cannot take that step.");
    expect(end).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("dialog", { name: "Stop this run?" })).toBeTruthy();
    expect(screen.queryByText("Ended by the owner. Resume to continue.")).toBeNull();
    await settle();
    expect(toaster().children).toHaveLength(0);
  });

  it("blocks auto-run submission for an amount with more than two decimal places", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(stub.createTask);
    renderAt("/tasks", { ...stub, createTask });
    const dialog = await openNewTask();
    const budget = await dialog.findByLabelText<HTMLInputElement>("Budget (USD)");
    expect(budget.value).toBe("2.00");
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "File the receipts" } });
    const submit = dialog.getByRole<HTMLButtonElement>("button", { name: "Create task" });
    expect(submit.disabled).toBe(false);
    fireEvent.change(budget, { target: { value: "1.005" } });
    expect(dialog.getByText("Enter an amount from 0.01 to 1000.00 USD.")).toBeTruthy();
    expect(submit.disabled).toBe(true);
    fireEvent.submit(submit.form!);
    expect(createTask).not.toHaveBeenCalled();
  });

  it("explains when the agent selected for auto-run becomes unusable", async () => {
    const stub = createStubApi();
    renderAt("/tasks", {
      ...stub,
      createTask: async () => {
        throw new BrainError(400, "agent not usable");
      },
    });
    const dialog = await openNewTask();
    expect(await dialog.findByLabelText("Agent")).toBeTruthy();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "File the receipts" } });
    fireEvent.click(dialog.getByRole("button", { name: "Create task" }));
    expect((await dialog.findByRole("alert")).textContent).toBe("That agent cannot run tasks right now. Pick another.");
  });

  it("opens and fails a runner task in the stub with the supplied budget", async () => {
    const stub = createStubApi();
    const auto = { agentId: "agent-research", budgetMicroUsd: 10_000, idempotencyKey: "01990000-0000-7000-8000-000000000021" };
    const opened = await stub.createTask("File the receipts", undefined, auto);
    expect(await stub.createTask("File the receipts", undefined, auto)).toEqual(opened);
    await expect(stub.createTask("File the invoices", undefined, auto)).rejects.toMatchObject({ status: 409 });
    expect(await stub.getTask(opened.id)).toMatchObject({
      runner_owned: true, can_control: true, can_edit: true, run_state: "admitted", budgetMicroUsd: 10_000,
    });
    expect(await stub.failTask(opened.id)).toMatchObject({ status: "Failed", run_state: "ended" });
    await expect(stub.failTask(opened.id)).rejects.toMatchObject({ status: 409 });
  });

  it.each([
    ["preferred", "Preferred"],
    ["unusable", "Research"],
  ])("picks %s only if usable and shows %s", async (defaultId, name) => {
    const stub = createStubApi();
    const [first] = await stub.agents.list();
    renderAt("/tasks", {
      ...stub,
      agents: {
        ...stub.agents,
        list: async () => [
          { ...first!, id: "unusable", name: "Unusable", usable: false },
          first!,
          { ...first!, id: "preferred", name: "Preferred" },
        ],
      },
      defaultAgentId: async () => defaultId,
    });
    const dialog = await openNewTask();
    expect((await dialog.findByLabelText<HTMLInputElement>("Agent")).value).toBe(name);
  });

  it.each([
    ["no agents", []],
    ["only unusable agents", [{ usable: false }, { enabled: false }, { can_use: false }]],
  ] as const)("UPM-534 blocks New task with %s and links Add an agent", async (_name, changes) => {
    const stub = createStubApi();
    const [first] = await stub.agents.list();
    const createTask = vi.fn<ApiClient["createTask"]>(stub.createTask);
    renderAt("/tasks", {
      ...stub,
      createTask,
      agents: { ...stub.agents, list: async () => changes.map((change) => ({ ...first!, ...change })) },
    });
    const dialog = await openNewTask();
    const addAgent = await dialog.findByRole("link", { name: "Add an agent" });
    expect(addAgent.getAttribute("href")).toBe("/agents");
    expect(addAgent.parentElement?.textContent).toBe("Add an agent to run tasks.");
    expect(dialog.queryByLabelText("Agent")).toBeNull();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "File the receipts" } });
    const submit = dialog.getByRole<HTMLButtonElement>("button", { name: "Create task" });
    expect(submit.disabled).toBe(true);
    fireEvent.submit(submit.form!);
    expect(createTask).not.toHaveBeenCalled();
  });

  it("UPM-534 UPM-531 says the agents could not be loaded, blocks New task, and Retry loads them", async () => {
    const stub = createStubApi();
    const createTask = vi.fn<ApiClient["createTask"]>(stub.createTask);
    let failing = true;
    renderAt("/tasks", {
      ...stub,
      createTask,
      defaultAgentId: async () => {
        if (failing) throw new BrainError(503, "workspace unavailable");
        return stub.defaultAgentId();
      },
    });
    const dialog = await openNewTask();
    expect((await dialog.findByRole("alert", undefined, { timeout: 3000 })).textContent).toBe(
      "Agents could not be loaded.",
    );
    expect(dialog.queryByRole("link", { name: "Add an agent" })).toBeNull();
    expect(dialog.queryByLabelText("Agent")).toBeNull();
    fireEvent.change(dialog.getByLabelText(/Goal/), { target: { value: "File the receipts" } });
    const submit = dialog.getByRole<HTMLButtonElement>("button", { name: "Create task" });
    expect(submit.disabled).toBe(true);
    fireEvent.submit(submit.form!);
    expect(createTask).not.toHaveBeenCalled();

    failing = false;
    fireEvent.click(dialog.getByRole("button", { name: "Retry" }));
    expect(await dialog.findByLabelText("Agent")).toBeTruthy();
    expect(dialog.queryByRole("alert")).toBeNull();
    expect(submit.disabled).toBe(false);
  });

  it("links Add an agent to the agents page and closes the dialog", async () => {
    const stub = createStubApi();
    renderAt("/tasks", { ...stub, agents: { ...stub.agents, list: async () => [] } });
    const dialog = await openNewTask();
    const addAgent = await dialog.findByRole("link", { name: "Add an agent" });
    expect(addAgent.getAttribute("href")).toBe("/agents");
    act(() => {
      addAgent.click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Agents" })).toBeTruthy();
    expect(screen.queryByRole("dialog", { name: "New task" })).toBeNull();
  });

  it("UPM-199 opens the New task dialog from the empty state", async () => {
    const stub = createStubApi();
    renderAt("/tasks", {
      ...stub,
      async listTasks() {
        return [];
      },
    });
    expect(await screen.findByRole("heading", { level: 3, name: "Your first task" })).toBeTruthy();
    expect(screen.getAllByRole("button", { name: "New task" })).toHaveLength(1);
    expect(screen.queryByRole("link", { name: "Create task" })).toBeNull();
    act(() => {
      screen.getByRole("button", { name: "New task" }).click();
    });
    expect(await screen.findByRole("dialog", { name: "New task" })).toBeTruthy();
  });

  it("UPM-199 posts a message to the task and shows it in the activity", async () => {
    const stub = createStubApi();
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(stub.postTaskMessage);
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task") as HTMLTextAreaElement;
    const send = screen.getByRole("button", { name: "Send message" });
    expect(send.getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByRole("list", { name: "Messages" })).toBeNull();

    fireEvent.change(box, { target: { value: "  Skip the newsletters  " } });
    expect(send.getAttribute("aria-disabled")).toBeNull();
    act(() => {
      send.click();
    });

    const list = await screen.findByRole("list", { name: "Messages" });
    expect(postTaskMessage).toHaveBeenCalledWith("aster-mail", "Skip the newsletters");
    expect(within(list).getByText("Skip the newsletters")).toBeTruthy();
    await waitFor(() => {
      expect(box.value).toBe("");
    });
    await settle();
    expect(toaster().children).toHaveLength(0);

    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    const stream = screen.getByRole("region", { name: "Activity" });
    expect(within(stream).getByText("3 events")).toBeTruthy();
    expect(within(stream).getByText("You: Skip the newsletters")).toBeTruthy();
  });

  it("UPM-492 labels a line the parent task sent", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      async getTask(taskId) {
        const task = await stub.getTask(taskId);
        return {
          ...task,
          events: [
            ...(task.events ?? []),
            { id: "m1", time: "08:20:00", phase: "Working", type: "message", message: "Use the October ledger", fromParent: true },
            { id: "m2", time: "08:21:00", phase: "Working", type: "message", message: "Skip the newsletters" },
          ],
        };
      },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const items = within(await screen.findByRole("list", { name: "Messages" })).getAllByRole("listitem");
    expect(items.map((item) => item.textContent)).toEqual([
      "08:20:00From the parent taskUse the October ledger",
      "08:21:00Skip the newsletters",
    ]);

    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    const stream = screen.getByRole("region", { name: "Activity" });
    expect(within(stream).getByText("From the parent task: Use the October ledger")).toBeTruthy();
    expect(within(stream).getByText("You: Skip the newsletters")).toBeTruthy();
  });

  it("UPM-235 shows the newest saved turn under Agent as plain text, and each turn as Agent: in All events", async () => {
    const stub = createStubApi();
    renderAt("/tasks/aster-mail", {
      ...stub,
      async getTask(taskId) {
        const task = await stub.getTask(taskId);
        return {
          ...task,
          events: [
            ...(task.events ?? []),
            { id: "t1", time: "08:20:00", phase: "Planning", type: "turn", message: "First plan" },
            { id: "t2", time: "08:21:00", phase: "Working", type: "turn", message: "**Not bold**\n<b>two</b>" },
          ],
        };
      },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    expect(screen.getByRole("heading", { level: 2, name: "Agent" })).toBeTruthy();
    const agent = screen.getByTestId("task-agent");
    expect(agent.textContent).toBe("**Not bold**\n<b>two</b>");
    expect(agent.querySelector("b, strong")).toBeNull();
    expect(agent.getAttribute("aria-busy")).toBeNull();
    expect(agent.closest("[aria-live]")).toBeNull();
    expect(screen.queryByRole("list", { name: "Messages" })).toBeNull();

    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    const stream = screen.getByRole("region", { name: "Activity" });
    expect(within(stream).getByText("Agent: First plan")).toBeTruthy();
  });

  it("UPM-199 sends the message with Enter and keeps Shift+Enter for a new line", async () => {
    const stub = createStubApi();
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(stub.postTaskMessage);
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task");
    fireEvent.change(box, { target: { value: "First line" } });
    fireEvent.keyDown(box, { key: "Enter", shiftKey: true });
    expect(postTaskMessage).not.toHaveBeenCalled();
    fireEvent.keyDown(box, { key: "Enter" });
    await waitFor(() => {
      expect(postTaskMessage).toHaveBeenCalledWith("aster-mail", "First line");
    });
  });

  it("UPM-199 refuses a message over 4000 characters", async () => {
    const stub = createStubApi();
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(stub.postTaskMessage);
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task");
    const send = screen.getByRole("button", { name: "Send message" });

    fireEvent.change(box, { target: { value: "y".repeat(4001) } });
    expect(send.getAttribute("aria-disabled")).toBe("true");
    expect(screen.getByRole("alert").textContent).toContain("4000 characters");
    fireEvent.keyDown(box, { key: "Enter" });
    expect(postTaskMessage).not.toHaveBeenCalled();

    fireEvent.change(box, { target: { value: "y".repeat(4000) } });
    expect(send.getAttribute("aria-disabled")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    const stubbed = await stub.postTaskMessage("aster-mail", "y".repeat(4000));
    expect(stubbed.message).toHaveLength(4000);
    await expect(stub.postTaskMessage("aster-mail", "y".repeat(4001))).rejects.toThrow("4000");
  });

  it("UPM-199 does not send the message when Enter confirms an IME candidate", async () => {
    const stub = createStubApi();
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(stub.postTaskMessage);
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task") as HTMLTextAreaElement;
    fireEvent.change(box, { target: { value: "にほん" } });
    fireEvent.keyDown(box, { key: "Enter", isComposing: true });
    expect(postTaskMessage).not.toHaveBeenCalled();
    expect(box.value).toBe("にほん");
    fireEvent.keyDown(box, { key: "Enter" });
    await waitFor(() => {
      expect(postTaskMessage).toHaveBeenCalledWith("aster-mail", "にほん");
    });
  });

  it("UPM-199 keeps what is typed while a message is being posted", async () => {
    const stub = createStubApi();
    let release: () => void = () => {};
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(async (taskId, body) => {
      await new Promise<void>((resolve) => {
        release = resolve;
      });
      return stub.postTaskMessage(taskId, body);
    });
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task") as HTMLTextAreaElement;
    fireEvent.change(box, { target: { value: "First" } });
    act(() => {
      screen.getByRole("button", { name: "Send message" }).click();
    });
    await waitFor(() => {
      expect(postTaskMessage).toHaveBeenCalledWith("aster-mail", "First");
    });
    fireEvent.change(box, { target: { value: "Second" } });
    act(() => {
      release();
    });
    expect(await screen.findByRole("list", { name: "Messages" })).toBeTruthy();
    expect(box.value).toBe("Second");
  });

  it("UPM-199 puts the unsent message back in front of a new draft when the post fails", async () => {
    const stub = createStubApi();
    let fail: (error: Error) => void = () => {};
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(
      () =>
        new Promise((_resolve, reject) => {
          fail = reject;
        }),
    );
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task") as HTMLTextAreaElement;
    fireEvent.change(box, { target: { value: "First" } });
    act(() => {
      screen.getByRole("button", { name: "Send message" }).click();
    });
    await waitFor(() => {
      expect(postTaskMessage).toHaveBeenCalledTimes(1);
    });
    expect(box.value).toBe("");
    fireEvent.change(box, { target: { value: "Second" } });
    act(() => {
      fail(new Error("The task is not taking messages."));
    });
    expect((await screen.findByRole("alert")).textContent).toBe("The task is not taking messages.");
    expect(box.value).toBe("First\nSecond");
  });

  it("UPM-199 keeps the draft and says so when the message cannot be posted", async () => {
    const stub = createStubApi();
    const postTaskMessage = vi.fn<ApiClient["postTaskMessage"]>(async () => {
      throw new Error("The task is not taking messages.");
    });
    renderAt("/tasks/aster-mail", { ...stub, postTaskMessage });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    const box = screen.getByLabelText("Message this task") as HTMLTextAreaElement;
    fireEvent.change(box, { target: { value: "Hello" } });
    act(() => {
      screen.getByRole("button", { name: "Send message" }).click();
    });
    expect((await screen.findByRole("alert")).textContent).toBe("The task is not taking messages.");
    expect(box.value).toBe("Hello");
    expect(screen.queryByRole("list", { name: "Messages" })).toBeNull();
  });

  it("UPM-200 invents no figures for a task that has reported none", async () => {
    const bare: Task = {
      id: "bare",
      title: "Bare task",
      status: "Working",
      phase: "Planning",
      result: "",
      detail: "A task that has reported nothing yet.",
    };
    const stub = createStubApi();
    renderAt("/tasks/bare", {
      ...stub,
      async listTasks() {
        return [bare];
      },
      async getTask() {
        return bare;
      },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Bare task" })).toBeTruthy();
    const header = document.querySelector(".task-header") as HTMLElement;
    for (const invented of ["Run 14", "gpt-5.2", "started 08:00", "US$2.10", "Upmo ·"]) {
      expect(header.textContent).not.toContain(invented);
    }
    expect(header.querySelector(".upmo-task-header__cost")).toBeNull();

    expect(screen.getByText("Spent: Unknown")).toBeTruthy();
    expect(screen.getByText("Limit: Unknown")).toBeTruthy();
    expect(screen.queryByRole("progressbar", { name: "Budget used" })).toBeNull();
    expect(screen.queryByRole("heading", { level: 4, name: "Delivery" })).toBeNull();
    expect(screen.queryByRole("heading", { level: 4, name: "Sources" })).toBeNull();
    expect(screen.queryByText("#finance on Slack")).toBeNull();
    expect(document.body.textContent).not.toContain("Finance mailbox");
    expect(document.body.textContent).not.toContain("38k tokens");

    act(() => {
      screen.getByRole("radio", { name: "All events" }).click();
    });
    expect(screen.getByText("No events yet.")).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Activity" })).toBeNull();
    expect(document.body.textContent).not.toContain("Task initialized by user");
  });

  it("UPM-200 names a missing delivery time Unknown instead of inventing one", async () => {
    const partial: Task = {
      id: "partial",
      title: "Partial task",
      status: "Working",
      phase: "Working",
      result: "",
      detail: "Reports a channel only.",
      deliveryChannel: "#ops on Slack",
      sources: ["Ops mailbox"],
    };
    const stub = createStubApi();
    renderAt("/tasks/partial", {
      ...stub,
      async listTasks() {
        return [partial];
      },
      async getTask() {
        return partial;
      },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Partial task" })).toBeTruthy();
    expect(screen.getByText("#ops on Slack")).toBeTruthy();
    expect(screen.getByText("Unknown")).toBeTruthy();
    expect(screen.queryByText("After the task is done")).toBeNull();
    expect(screen.getByText("Ops mailbox")).toBeTruthy();
    expect(screen.queryByText("Finance mailbox")).toBeNull();
  });

  it("UPM-200 leaves a task tile without cost, tokens or model figures", async () => {
    const stub = createStubApi();
    renderAt("/tasks", {
      ...stub,
      async listTasks() {
        return [
          { id: "bare", title: "Bare task", status: "Working", phase: "Preparing", result: "", detail: "" },
        ];
      },
    });
    const tile = (await screen.findByText("Bare task")).closest("a") as HTMLElement;
    expect(tile.querySelector(".task-tile-meta")).toBeNull();
    expect(tile.textContent).not.toContain("US$0.00");
    expect(tile.textContent).not.toContain("0 tokens");
  });

  it("UPM-200 keeps the fixtures rich so the demo tasks still show their figures", async () => {
    renderAt("/tasks/aster-digest");
    expect(await screen.findByRole("heading", { level: 1, name: "Daily finance digest" })).toBeTruthy();
    const header = document.querySelector(".task-header") as HTMLElement;
    expect(header.textContent).toContain("Run 14 · Upmo · gpt-5.2 · started 08:00 · US$2.10");
    expect(screen.getByText(/US\$2.10 of US\$5.00 · 38k tokens · pauses at 90%/)).toBeTruthy();
    expect(screen.getByText("After the task is done")).toBeTruthy();
    expect(screen.getByText("Finance mailbox")).toBeTruthy();
    cleanup();
    renderAt("/tasks");
    expect(await screen.findByText("Daily finance digest")).toBeTruthy();
    expect(taskList().textContent).toContain("US$2.10");
    expect(taskList().textContent).toContain("38k tokens");
  });

  it("counts the working tasks in the shell", async () => {
    renderAt("/tasks");
    expect(await screen.findByText("1 task underway")).toBeTruthy();
  });

  it.each([
    ["ask", "Approval needed: Send 3 replies"],
    ["plan", "Approval needed: Approve the plan: Send 3 replies"],
  ])("announces a fresh %s approval", (reason, announcement) => {
    const approval = {
      id: "late",
      taskId: "aster-mail",
      title: "Approve the replies",
      action: "Send 3 replies",
      reason,
      state: "pending" as const,
      preview: "",
      untrustedOrigin: false,
      calls: [],
    };
    const { rerender } = render(<ApprovalAnnouncer pending={undefined} />, { wrapper: AppProviders });
    const region = screen.getByRole("status");
    expect(region.getAttribute("aria-live")).toBe("polite");
    rerender(<ApprovalAnnouncer pending={[]} />);
    expect(region.textContent).toBe("");
    rerender(<ApprovalAnnouncer pending={[approval]} />);
    expect(region.textContent).toBe(announcement);
  });

  it("stays quiet about approvals already there on first render", () => {
    const approval = {
      id: "early",
      taskId: "aster-mail",
      title: "Approve the replies",
      action: "Send 3 replies",
      reason: "ask",
      state: "pending" as const,
      preview: "",
      untrustedOrigin: false,
      calls: [],
    };
    render(<ApprovalAnnouncer pending={[approval]} />, { wrapper: AppProviders });
    expect(screen.getByRole("status").textContent).toBe("");
  });
});

describe("UPM-540 task detail polish", () => {
  afterEach(() => {
    cleanup();
  });

  /** The stub, with aster-done's detail replaced and one extra pending approval. */
  function client(opts: { detail?: string; approval?: Partial<Approval> } = {}): ApiClient {
    const base = createStubApi();
    return {
      ...base,
      async getTask(id) {
        const task = await base.getTask(id);
        return id === "aster-done" && opts.detail !== undefined ? { ...task, detail: opts.detail } : task;
      },
      approvals: {
        ...base.approvals,
        async list() {
          const items = await base.approvals.list();
          if (!opts.approval) return items;
          return [
            {
              id: "q-540",
              taskId: "aster-mail",
              title: "Question",
              action: "Which currency should the invoices use?",
              reason: "question",
              state: "pending",
              preview: "",
              untrustedOrigin: false,
              calls: [],
              ...opts.approval,
            },
            ...items,
          ];
        },
      },
    };
  }

  it("opens a Done task on its Result tab, and an open task on Activity", async () => {
    renderAt("/tasks/aster-done");
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    expect(screen.getByRole("tab", { name: "Result" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByTestId("task-result").textContent).toBe("The receipts are filed.");
    act(() => {
      screen.getByRole("tab", { name: "Activity" }).click();
    });
    expect(screen.getByRole("tab", { name: "Activity" }).getAttribute("aria-selected")).toBe("true");
    cleanup();

    renderAt("/tasks/aster-mail");
    await screen.findByRole("list", { name: "Subtasks" });
    expect(screen.getByRole("tab", { name: "Activity" }).getAttribute("aria-selected")).toBe("true");
  });

  it("UPM-227 draws a Done result as markdown, and keeps its markup as text", async () => {
    const base = createStubApi();
    const result = "The **receipts** are filed.\n\n```\ntotal 31\n```\n\n<img src=x onerror=alert(1)>";
    renderAt("/tasks/aster-done", {
      ...base,
      async getTask(id) {
        return { ...(await base.getTask(id)), result };
      },
    });
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    const shown = screen.getByTestId("task-result");
    expect(shown.tagName).not.toBe("P");
    expect(shown.querySelector("strong")?.textContent).toBe("receipts");
    expect(shown.querySelector("pre")?.textContent).toBe("total 31");
    expect(shown.textContent).toContain("<img src=x onerror=alert(1)>");
    expect(shown.querySelector("img")).toBeNull();
  });

  it("leaves out a detail that only repeats the status, and keeps any other detail", async () => {
    renderAt("/tasks/aster-done", client({ detail: "done" }));
    expect(await screen.findByRole("heading", { level: 1, name: "File the receipts" })).toBeTruthy();
    expect(screen.queryByText("done")).toBeNull();
    cleanup();

    renderAt("/tasks/aster-done");
    expect(await screen.findByText("File the receipts for Kodeeo Limited.")).toBeTruthy();
  });

  it("UPM-599 says a question was answered or declined", async () => {
    const base = client({ approval: {} });
    const [first, ...rest] = await base.approvals.list();
    const second: Approval = { ...first, id: "q-541", action: "Which bank should pay them?" };
    const decide = (state: Approval["state"]) => async (id: string) => ({ ...(id === second.id ? second : first), state });
    renderAt("/tasks/aster-mail", {
      ...base,
      approvals: { list: async () => [first, second, ...rest], approve: decide("approved"), deny: decide("denied") },
    });

    const asked = await screen.findByRole("group", { name: first.action });
    fireEvent.change(within(asked).getByLabelText("Your answer"), { target: { value: "Use EUR" } });
    fireEvent.click(within(asked).getByRole("button", { name: "Send answer" }));
    await toastSays("Reply sent.");

    const other = screen.getByRole("group", { name: second.action });
    fireEvent.click(within(other).getByRole("button", { name: "Decline" }));
    await toastSays("Question declined.");
    expect(within(toaster()).getAllByText("Reply sent.")).toHaveLength(1);
  });

  it("shows a question's preview without repeating the question", async () => {
    const question = "Which currency should the invoices use?";
    renderAt("/tasks/aster-mail", client({ approval: { preview: `${question}\nThe supplier quotes in EUR and USD.` } }));
    const card = await screen.findByRole("group", { name: question });
    expect(card.querySelector(".chat-hold-preview")?.textContent).toBe("The supplier quotes in EUR and USD.");
    cleanup();

    renderAt("/tasks/aster-mail", client({ approval: { preview: question } }));
    const bare = await screen.findByRole("group", { name: question });
    expect(bare.querySelector(".chat-hold-preview")).toBeNull();
  });
});

describe("UPM-238 approval cards", () => {
  afterEach(() => {
    cleanup();
  });

  const askSentence = "The agent wants to make a change that needs approval.";
  const planSentence = "The plan needs approval before work starts.";
  const approveWarning = "This came from content the task read. Check it before you approve.";
  const waiting = "Waiting for the task owner";

  /** The stub, with one extra pending ask on aster-mail and the task fields given. */
  function client(opts: { approval?: Partial<Approval>; task?: Partial<Task> } = {}): ApiClient {
    const base = createStubApi();
    return {
      ...base,
      async getTask(id) {
        const task = await base.getTask(id);
        return opts.task ? { ...task, ...opts.task } : task;
      },
      approvals: {
        ...base.approvals,
        async list() {
          const items = await base.approvals.list();
          if (!opts.approval) return items;
          return [
            {
              id: "ask-238",
              taskId: "aster-mail",
              title: "Mail triage",
              action: "Send 2 replies",
              reason: "ask",
              state: "pending",
              preview: "",
              untrustedOrigin: false,
              calls: [],
              ...opts.approval,
            },
            ...items,
          ];
        },
      },
    };
  }

  it("6.a shows each held call and its preview as text, a warning on the untrusted one, and the reason", async () => {
    renderAt("/tasks/aster-mail", client({ approval: { calls: [
      { callId: "c1", toolName: "mail.send", op: "change", action: "Reply to Sam", preview: "to: sam@example.test\nThanks", untrustedOrigin: false },
      { callId: "c2", toolName: "mail.send", op: "change", action: "Reply to Lee", preview: "to: lee@example.test", untrustedOrigin: true },
    ] } }));
    const card = await screen.findByRole("group", { name: "Send 2 replies" });
    const calls = [...card.querySelectorAll(".chat-hold-call")];
    expect(calls.map((call) => call.querySelector(".chat-hold-action")?.textContent)).toEqual(["Reply to Sam", "Reply to Lee"]);
    expect(calls.map((call) => call.querySelector(".chat-hold-preview")?.textContent)).toEqual(["to: sam@example.test\nThanks", "to: lee@example.test"]);
    expect(calls.map((call) => call.querySelector(".chat-hold-warning")?.textContent ?? null)).toEqual([null, approveWarning]);
    expect(within(card).getAllByText(approveWarning)).toHaveLength(1);
    expect(within(card).getByText(askSentence)).toBeTruthy();
  });

  it("6.b shows the approval's preview and its warning when it holds no calls", async () => {
    renderAt("/tasks/aster-mail", client({ approval: { preview: "Thanks for the invoice.", untrustedOrigin: true } }));
    const card = await screen.findByRole("group", { name: "Send 2 replies" });
    expect([...card.querySelectorAll(".chat-hold-preview")].map((node) => node.textContent)).toEqual(["Thanks for the invoice."]);
    expect(within(card).getAllByText(approveWarning)).toHaveLength(1);
    expect(within(card).getByText(askSentence)).toBeTruthy();
  });

  it("6.c shows a preview with HTML and markdown as plain text", async () => {
    const preview = "<b>Pay</b> **now** [here](https://example.test) <script>x()</script>";
    renderAt("/tasks/aster-mail", client({ approval: { preview } }));
    const card = await screen.findByRole("group", { name: "Send 2 replies" });
    expect(card.querySelector(".chat-hold-preview")?.textContent).toBe(preview);
    expect(card.querySelector(".chat-hold-preview b, .chat-hold-preview strong, .chat-hold-preview a, .chat-hold-preview script")).toBeNull();
  });

  it("6.e keeps the action as the group name with nothing to preview, and the plan card's name", async () => {
    renderAt("/tasks/aster-mail", client({ approval: {} }));
    const card = await screen.findByRole("group", { name: "Send 2 replies" });
    expect(card.querySelector(".chat-hold-preview")).toBeNull();
    expect(within(card).queryByText(approveWarning)).toBeNull();
    cleanup();

    renderAt("/tasks/aster-digest");
    const plan = await approvalCard();
    expect(within(plan).getByText(planSentence)).toBeTruthy();
  });

  it("7.a shows another viewer the reason and no decision", async () => {
    renderAt("/tasks/aster-digest", client({ task: { can_control: false, waiting_reason: "plan" } }));
    const card = await screen.findByRole("group", { name: waiting });
    expect(card.textContent).toContain(planSentence);
    expect(within(card).queryAllByRole("button")).toHaveLength(0);
    expect(screen.queryByRole("group", { name: approvalName })).toBeNull();
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Deny" })).toBeNull();
  });

  it("7.b 7.c shows the owner no viewer card, nor anyone when nothing waits", async () => {
    renderAt("/tasks/aster-digest", client({ task: { can_control: true, waiting_reason: "plan" } }));
    expect(await approvalCard()).toBeTruthy();
    expect(screen.queryByRole("group", { name: waiting })).toBeNull();
    cleanup();

    renderAt("/tasks/aster-digest", client({ task: { can_control: false, waiting_reason: null } }));
    expect(await screen.findByRole("heading", { level: 1, name: "Daily finance digest" })).toBeTruthy();
    expect(screen.queryByRole("group", { name: waiting })).toBeNull();
  });

  it("7.d says the fallback sentence for a reason it does not know", async () => {
    renderAt("/tasks/aster-digest", client({ task: { can_control: false, waiting_reason: "brand_new" } }));
    const card = await screen.findByRole("group", { name: waiting });
    expect(card.textContent).toContain("The task needs approval to go on.");
  });

  describe("UPM-456 check hold card", () => {
    const description = "Try again to let the agent fix it, or fail the task.";
    const noteLabel = "Note for the agent (optional)";
    const holds = [
      ["failing", "Verification failed 3 times", "The checks failed 3 times."],
      ["stalled", "Verification stalled on the same problem after a new plan", "The task stalled on the same problem after a new plan."],
      ["review_limit", "Review still finds blocking issues after 3 rounds", "The review still finds blocking issues after 3 rounds."],
      ["unknown", "Verification could not decide every criterion", "The checks could not decide every criterion."],
    ] as const;

    function recording(reason: string, action: string) {
      const base = client({ approval: { reason, action } });
      const calls: Array<[string, string, string | undefined]> = [];
      const recorded: ApiClient = {
        ...base,
        approvals: {
          ...base.approvals,
          approve(id, answer) {
            calls.push(["approve", id, answer]);
            return base.approvals.approve(id, answer);
          },
          deny(id, note) {
            calls.push(["deny", id, note]);
            return base.approvals.deny(id, note);
          },
        },
      };
      return { recorded, calls };
    }

    it.each(holds)("10.a %s shows the action, the sentence, the note and both buttons", async (reason, action, sentence) => {
      renderAt("/tasks/aster-mail", client({ approval: { reason, action } }));
      const card = await screen.findByRole("group", { name: action });
      expect(within(card).getByText(description)).toBeTruthy();
      expect(card.textContent).not.toContain(sentence);
      const note = within(card).getByLabelText(noteLabel) as HTMLTextAreaElement;
      expect(note.maxLength).toBe(4000);
      expect(within(card).getAllByRole("button").map((button) => button.textContent)).toEqual(["Try again", "Fail task"]);
    });

    it.each([
      ["  Use the 2025 figures  ", "Use the 2025 figures"],
      ["", undefined],
      ["   ", undefined],
    ])("10.a Try again with %j sends %j", async (typed, sent) => {
      const { recorded, calls } = recording("failing", holds[0][1]);
      renderAt("/tasks/aster-mail", recorded);
      const card = await screen.findByRole("group", { name: holds[0][1] });
      fireEvent.change(within(card).getByLabelText(noteLabel), { target: { value: typed } });
      fireEvent.click(within(card).getByRole("button", { name: "Try again" }));
      await waitFor(() => expect(calls).toEqual([["approve", "ask-238", sent]]));
    });

    it("10.a Fail task denies with no note", async () => {
      const { recorded, calls } = recording("stalled", holds[1][1]);
      renderAt("/tasks/aster-mail", recorded);
      const card = await screen.findByRole("group", { name: holds[1][1] });
      fireEvent.change(within(card).getByLabelText(noteLabel), { target: { value: "ignored" } });
      fireEvent.click(within(card).getByRole("button", { name: "Fail task" }));
      await waitFor(() => expect(calls).toEqual([["deny", "ask-238", undefined]]));
    });

    it("UPM-599 says a check hold was decided", async () => {
      const base = client({ approval: { reason: "failing", action: holds[0][1] } });
      const [hold] = await base.approvals.list();
      const decide = (state: Approval["state"]) => async () => ({ ...hold, state });
      renderAt("/tasks/aster-mail", { ...base, approvals: { ...base.approvals, approve: decide("approved"), deny: decide("denied") } });
      const card = await screen.findByRole("group", { name: holds[0][1] });

      fireEvent.click(within(card).getByRole("button", { name: "Try again" }));
      await toastSays("Trying again.");
      await waitFor(() => expect((within(card).getByRole("button", { name: "Fail task" }) as HTMLButtonElement).disabled).toBe(false));
      fireEvent.click(within(card).getByRole("button", { name: "Fail task" }));
      await toastSays("Task marked failed.");
    });

    it("10.b a plan card still says Approve and Deny", async () => {
      renderAt("/tasks/aster-digest");
      const plan = await approvalCard();
      expect(within(plan).getByRole("button", { name: "Approve" })).toBeTruthy();
      expect(within(plan).getByRole("button", { name: "Deny" })).toBeTruthy();
      expect(within(plan).queryByText(description)).toBeNull();
    });

    it.each(holds)("10.c %s tells another viewer why", async (reason, _action, sentence) => {
      renderAt("/tasks/aster-digest", client({ task: { can_control: false, waiting_reason: reason } }));
      const card = await screen.findByRole("group", { name: waiting });
      expect(card.textContent).toContain(sentence);
    });
  });
});
