import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { App } from "../../App";
import { BrainError, type ApiClient, type Approval, type Task } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { AppProviders } from "../../theme";

const taskId = "aster-mail";
const digest = "plan-2";
const owner = { runner_owned: true, can_control: true, can_edit: true };

const plan = {
  units: [
    {
      unit: 1,
      title: "Draft the report",
      criteria: [
        { criterion: 1, text: "Report exists", kind: "exists" as const, target: "report.md" },
        { criterion: 2, text: "Totals add up", kind: "rule" as const },
      ],
    },
    { unit: 2, title: "Send it", criteria: [{ criterion: 1, text: "Email sent to finance", kind: "rule" as const }] },
  ],
};

type Check = NonNullable<Task["checks"]>[number];
type Finding = NonNullable<Task["findings"]>[number];

function check(unit: number, criterion: number, verdict: Check["verdict"], more: Partial<Check> = {}): Check {
  return { unit, criterion, kind: "rule", verdict, excerpt: "", same_model: false, stale: false, ...more };
}

function finding(seq: number, more: Partial<Finding> = {}): Finding {
  return {
    seq, unit: 1, criterion: 2, title: `Finding ${seq}`, detail: "", evidence: "",
    blocking: true, state: "open", plan_digest: digest, ...more,
  };
}

/** The stub, with aster-mail replaced by a runner task with the plan fields given. */
function client(task: Partial<Task>, accept?: ApiClient["acceptFinding"]) {
  const base = createStubApi();
  const calls = { reads: 0, approvals: 0, accepted: [] as Array<[string, number]> };
  const api: ApiClient = {
    ...base,
    async getTask(id) {
      const read = await base.getTask(id);
      if (id !== taskId) return read;
      calls.reads++;
      return { ...read, status: "Working", phase: "Working", ...owner, plan, plan_digest: digest, checks: [], findings: [], ...task };
    },
    approvals: {
      ...base.approvals,
      async list() {
        calls.approvals++;
        return base.approvals.list();
      },
    },
    async acceptFinding(id, seq) {
      calls.accepted.push([id, seq]);
      if (accept) return accept(id, seq);
    },
  };
  return { api, calls };
}

function renderTask(api: ApiClient, path = `/tasks/${taskId}`) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={api} />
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

async function planRegion() {
  return screen.findByRole("region", { name: "Plan" });
}

/** The list item of one criterion, found by its text. */
function criterionItem(region: HTMLElement, text: string) {
  const item = within(region).getByText(text).closest("li");
  if (!item) throw new Error(`no list item for ${text}`);
  return item as HTMLElement;
}

describe("UPM-292 plan section", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("2.a shows a stale pass as Not checked yet and leaves it out of the count", async () => {
    renderTask(client({ checks: [check(1, 1, "pass", { stale: true, kind: "exists" }), check(1, 2, "pass")] }).api);
    const region = await planRegion();
    expect(within(region).getByText("1 of 3 checks passed")).toBeTruthy();
    expect(within(criterionItem(region, "Report exists")).getByText("Not checked yet")).toBeTruthy();
    expect(within(criterionItem(region, "Report exists")).queryByText("Passed")).toBeNull();
    expect(within(criterionItem(region, "Totals add up")).getByText("Passed")).toBeTruthy();
  });

  it("3.a has the heading, the count and the units in order after the phase rail", async () => {
    renderTask(client({ checks: [check(1, 2, "pass")] }).api);
    const region = await planRegion();
    expect(within(region).getByRole("heading", { name: "Plan" })).toBeTruthy();
    expect(within(region).getByText("1 of 3 checks passed")).toBeTruthy();
    const units = within(region).getAllByRole("list")[0]!;
    expect(units.tagName).toBe("OL");
    const titles = within(units).getAllByTestId("plan-unit-title").map((title) => title.textContent);
    expect(titles).toEqual(["Draft the report", "Send it"]);
    const rail = document.querySelector(".task-phases");
    expect(rail && rail.compareDocumentPosition(region) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("4.a says each verdict in a word, a failed or undecided excerpt, and a target as code", async () => {
    renderTask(client({
      checks: [
        check(1, 1, "pass", { kind: "exists", excerpt: "found report.md" }),
        check(1, 2, "fail", { excerpt: "totals differ by 4" }),
        check(2, 1, "unknown", { excerpt: "" }),
      ],
    }).api);
    const region = await planRegion();
    const exists = criterionItem(region, "Report exists");
    expect(within(exists).getByText("Passed")).toBeTruthy();
    expect(exists.textContent).not.toContain("found report.md");
    const target = within(exists).getByText("report.md");
    expect(target.tagName).toBe("CODE");
    const totals = criterionItem(region, "Totals add up");
    expect(within(totals).getByText("Failed")).toBeTruthy();
    expect(within(totals).getByText("totals differ by 4")).toBeTruthy();
    const email = criterionItem(region, "Email sent to finance");
    expect(within(email).getByText("Undecided")).toBeTruthy();
    expect(email.querySelector("code")).toBeNull();
    expect(within(region).getByText("1 of 3 checks passed")).toBeTruthy();
    cleanup();

    renderTask(client({ checks: [check(1, 2, "unknown", { excerpt: "the result says nothing" })] }).api);
    const second = await planRegion();
    expect(within(criterionItem(second, "Totals add up")).getByText("the result says nothing")).toBeTruthy();
    expect(within(criterionItem(second, "Report exists")).getByText("Not checked yet")).toBeTruthy();
    expect(within(second).getByText("0 of 3 checks passed")).toBeTruthy();
  });

  it("5.a says when the same model judged, never when false or stale", async () => {
    const line = "Judged by the same model that did the work.";
    renderTask(client({
      checks: [
        check(1, 1, "pass", { kind: "exists", same_model: false }),
        check(1, 2, "fail", { same_model: true }),
        check(2, 1, "pass", { same_model: true, stale: true }),
      ],
    }).api);
    const region = await planRegion();
    expect(within(criterionItem(region, "Totals add up")).getByText(line)).toBeTruthy();
    expect(within(region).getAllByText(line)).toHaveLength(1);
  });

  it("6.a shows findings of this plan under their criterion with their state", async () => {
    renderTask(client({
      findings: [
        finding(1, { title: "Q3 total is off", detail: "The sum is 31, not 35.", evidence: "total 31" }),
        finding(2, { title: "Wording is vague", blocking: false }),
        finding(3, { title: "Missing ledger", state: "fixed" }),
        finding(4, { title: "Rounding", state: "accepted" }),
        finding(5, { title: "Dismissed one", state: "dismissed" }),
        finding(6, { title: "Old plan one", plan_digest: "plan-1" }),
      ],
    }).api);
    const region = await planRegion();
    const totals = criterionItem(region, "Totals add up");
    const states = (title: string) => {
      const item = within(totals).getByText(title).closest("li");
      return within(item as HTMLElement).getByTestId("finding-state").textContent;
    };
    expect(within(totals).getByText("The sum is 31, not 35.")).toBeTruthy();
    expect(within(totals).getByText("total 31")).toBeTruthy();
    expect(states("Q3 total is off")).toBe("Open");
    expect(states("Wording is vague")).toBe("Open, does not block");
    expect(states("Missing ledger")).toBe("Fixed");
    expect(states("Rounding")).toBe("Accepted");
    expect(within(region).queryByText("Dismissed one")).toBeNull();
    expect(within(region).queryByText("Old plan one")).toBeNull();
    expect(within(criterionItem(region, "Report exists")).queryAllByTestId("finding-state")).toHaveLength(0);
  });

  const findings = [finding(1), finding(2, { blocking: false })];
  const buttonCases: Array<[string, Partial<Task>, number]> = [
    ["owner, Working", { status: "Working", phase: "Working" }, 1],
    ["owner, a review_limit hold", { status: "Needs approval", phase: "Verifying" }, 1],
    ["owner, Verifying", { status: "Working", phase: "Verifying" }, 0],
    ["owner, Done", { status: "Done", phase: "Verifying" }, 0],
    ["owner, Failed", { status: "Failed", phase: "Working" }, 0],
    ["a viewer", { can_control: false, can_edit: false }, 0],
    ["an editor", { can_control: false, can_edit: true }, 0],
  ];

  it.each(buttonCases)("7.a %s", async (_name, task, count) => {
    renderTask(client({ findings, ...task }).api);
    if (task.status === "Done") {
      const tab = await screen.findByRole("tab", { name: "Activity" });
      act(() => {
        tab.click();
      });
    }
    const region = await planRegion();
    expect(within(region).getByText("Finding 2")).toBeTruthy();
    expect(within(region).queryAllByRole("button", { name: "Accept finding" })).toHaveLength(count);
  });

  it("7.b confirms, accepts the finding, closes and reads the task again", async () => {
    const { api, calls } = client({ findings });
    renderTask(api);
    const region = await planRegion();
    fireEvent.click(within(region).getByRole("button", { name: "Accept finding" }));
    const dialog = await screen.findByRole("dialog", { name: "Accept this finding?" });
    expect(within(dialog).getByText("The checks stop counting it against this task. You cannot undo this.")).toBeTruthy();
    const reads = calls.reads;
    const approvals = calls.approvals;
    fireEvent.click(within(dialog).getByRole("button", { name: "Accept finding" }));
    await toastSays("Finding accepted.");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Accept this finding?" })).toBeNull());
    expect(calls.accepted).toEqual([[taskId, 1]]);
    await waitFor(() => expect(calls.reads).toBeGreaterThan(reads));
    await waitFor(() => expect(calls.approvals).toBeGreaterThan(approvals));
  });

  it("7.c keeps the dialog open with the server's message on a 409, and reads the task on close", async () => {
    const { api, calls } = client({ findings }, async () => {
      throw new BrainError(409, "the finding is already settled");
    });
    renderTask(api);
    const region = await planRegion();
    fireEvent.click(within(region).getByRole("button", { name: "Accept finding" }));
    const dialog = await screen.findByRole("dialog", { name: "Accept this finding?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Accept finding" }));
    expect((await within(dialog).findByRole("alert")).textContent).toBe("the finding is already settled");
    expect(screen.getByRole("dialog", { name: "Accept this finding?" })).toBeTruthy();
    await act(async () => new Promise<void>((resolve) => setTimeout(resolve, 50)));
    expect(toaster().children).toHaveLength(0);
    const reads = calls.reads;
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Accept this finding?" })).toBeNull());
    await waitFor(() => expect(calls.reads).toBeGreaterThan(reads));
  });

  it("8.a shows model text as plain text", async () => {
    const html = "<img src=x onerror=alert(1)>";
    const bold = "**bold**";
    renderTask(client({
      plan: { ...plan, units: [{ ...plan.units[0]!, title: `${html} ${bold}` }] },
      checks: [check(1, 2, "fail", { excerpt: `${html} ${bold}` })],
      findings: [finding(1, { title: `${html} ${bold}`, detail: bold, evidence: html })],
    }).api);
    const region = await planRegion();
    expect(within(region).getByTestId("plan-unit-title").textContent).toBe(`${html} ${bold}`);
    expect(within(region).getAllByText(`${html} ${bold}`)).toHaveLength(3);
    expect(within(region).getByText(bold)).toBeTruthy();
    expect(within(region).getByText(html)).toBeTruthy();
    expect(region.querySelector("img, strong, b")).toBeNull();
  });

  it("10.a shows no plan section for a task without a plan", async () => {
    renderTask(client({ plan: null }).api);
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Plan" })).toBeNull();
    cleanup();

    renderTask(createStubApi());
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Plan" })).toBeNull();
  });
});

describe("UPM-292 plan approval card", () => {
  afterEach(() => {
    cleanup();
  });

  it("9.a describes the plan card, and leaves the other cards alone", async () => {
    const base = createStubApi();
    const extra = (reason: string, id: string, action: string): Approval => ({
      id, taskId: "aster-digest", title: "Daily finance digest", action, reason, state: "pending",
      preview: "", untrustedOrigin: false, calls: [],
    });
    renderTask({
      ...base,
      approvals: {
        ...base.approvals,
        async list() {
          return [extra("ask", "ask-1", "Send 3 replies"), extra("failing", "hold-1", "Verification failed 3 times"), ...(await base.approvals.list())];
        },
      },
    }, "/tasks/aster-digest");
    const planCard = await screen.findByRole("group", { name: "Approve the plan: Send the daily finance digest" });
    expect(within(planCard).getByText("Read the plan below, then approve it or say what should change.")).toBeTruthy();
    const ask = screen.getByRole("group", { name: "Send 3 replies" });
    expect(within(ask).getByText("Approve to continue, deny to let the agent find another way.")).toBeTruthy();
    const hold = screen.getByRole("group", { name: "Verification failed 3 times" });
    expect(within(hold).getByText("Try again to let the agent fix it, or fail the task.")).toBeTruthy();
  });
});
