import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { failThenRecover, failingRead, findLoadError, holdTryAgain, loadError, serverError } from "../../test/failing-read";
import { AppProviders } from "../../theme";

function event(uid: string, sequence: number, action: string, extra: Record<string, unknown> = {}) {
  return {
    stream: "audit",
    class_uid: 6003,
    activity_id: 1,
    time: Date.UTC(2026, 11, 23, 10, 5, sequence),
    status_id: 1,
    status_detail: "success",
    metadata: { uid, sequence, product: { name: "Upmo" }, version: "1.3.0" },
    actor: { user: { uid: "ada" }, session: { uid: "s1" } },
    api: { operation: action },
    resources: [{ type: "workspace", uid: "default" }],
    unmapped: {},
    ...extra,
  };
}

const update = event("uid-1", 1, "workspace.update");
const read = event("uid-2", 2, "audit.read", { resources: [{ type: "", uid: "" }] });
const later = event("uid-3", 5, "workspace.update", {
  status_detail: undefined,
  actor: undefined,
  resources: undefined,
});

type Answer = () => Response | Promise<Response>;

/** A live brain for ada as Owner with audit:view; `events(query)` answers GET /api/audit/events with its query string. */
function brain(events: (query: string) => Response | Promise<Response>) {
  const queries: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input) => {
      const path = String(input);
      if (path.startsWith("/api/audit/events")) {
        const query = path.slice("/api/audit/events?".length);
        queries.push(query);
        return events(query);
      }
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "passkey", has_password: true });
      if (path === "/api/members") {
        return Response.json([
          { id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } },
        ]);
      }
      if (path === "/api/roles") {
        return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage", "audit:view"] }]);
      }
      if (path === "/api/workspace") return Response.json({ name: "Northwind" });
      if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
        return Response.json([]);
      }
      return Response.json({ error: "not found" }, { status: 404 });
    }),
  );
  return queries;
}

function page(events: unknown[], next: number, more: boolean) {
  return Response.json({ events, next, more });
}

function held() {
  let release!: (response: Response) => void;
  const promise = new Promise<Response>((resolve) => {
    release = resolve;
  });
  return { answer: (() => promise) as Answer, release };
}

function renderAt(path: string) {
  render(
    <AppProviders>
      <App history={createMemoryHistory({ initialEntries: [path] })} client={createBrainApi()} />
    </AppProviders>,
  );
}

function tableRows() {
  const table = screen.getByRole("table", { name: "Audit log" });
  return within(table)
    .getAllByRole("row")
    .slice(1)
    .map((row) => within(row).getAllByRole("cell").map((cell) => cell.textContent));
}

function chooseOutcome(option: string) {
  const input = screen.getAllByLabelText("Outcome").find((element) => element.tagName === "INPUT")!;
  act(() => {
    fireEvent.click(input);
  });
  const listbox = screen.getByRole("listbox", { name: "Outcome", hidden: true });
  act(() => {
    fireEvent.click(within(listbox).getByRole("option", { name: option, hidden: true }));
  });
}

describe("audit log on a live brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("paginates audit events with active filters and deduplicates by uid", async () => {
    const queries = brain((query) => {
      if (query === "after=0&limit=50") return page([update, read], 2, true);
      if (query === "after=0&limit=50&action=workspace.update&outcome=failure") return page([update], 1, true);
      if (query === "after=1&limit=50&action=workspace.update&outcome=failure") return page([update, later], 5, false);
      return Response.json({ error: "unexpected" }, { status: 400 });
    });
    renderAt("/admin/audit");
    expect(await screen.findByRole("heading", { level: 1, name: "Audit log" })).toBeTruthy();
    expect(await screen.findByText("audit.read")).toBeTruthy();
    expect(queries[0]).toBe("after=0&limit=50");
    expect(tableRows()).toEqual([
      ["2026-12-23 10:05:01", "workspace.update", "success", "ada", "workspace default", "1"],
      ["2026-12-23 10:05:02", "audit.read", "success", "ada", "-", "2"],
    ]);
    expect(screen.getByRole("button", { name: "Load more" })).toBeTruthy();

    fireEvent.change(screen.getByLabelText("Action"), { target: { value: "workspace.update" } });
    chooseOutcome("failure");
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    await waitFor(() => {
      expect(tableRows()).toHaveLength(1);
    });

    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => {
      expect(tableRows()).toHaveLength(2);
    });
    expect(queries).toContain("after=1&limit=50&action=workspace.update&outcome=failure");
    expect(tableRows()).toEqual([
      ["2026-12-23 10:05:01", "workspace.update", "success", "ada", "workspace default", "1"],
      ["2026-12-23 10:05:05", "workspace.update", "-", "-", "-", "5"],
    ]);
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });

  it("ignores a slower response from before Apply and Reset", async () => {
    const first = held();
    const queries = brain((query) => {
      if (query === "after=0&limit=50" && queries.length === 1) return first.answer();
      if (query === "after=0&limit=50&action=member.invite") return page([event("uid-9", 9, "member.invite")], 9, false);
      if (query === "after=0&limit=50") return page([], 0, false);
      return Response.json({ error: "unexpected" }, { status: 400 });
    });
    renderAt("/admin/audit");
    await screen.findByRole("heading", { level: 1, name: "Audit log" });
    await waitFor(() => {
      expect(queries).toHaveLength(1);
    });
    expect(screen.queryByRole("alert")).toBeNull();

    fireEvent.change(screen.getByLabelText("Action"), { target: { value: "member.invite" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    expect(await screen.findByText("member.invite")).toBeTruthy();

    first.release(page([update, read], 2, true));
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByText("audit.read")).toBeNull();
    expect(tableRows()).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Reset" }));
    expect(await screen.findByText("No audit events found.")).toBeTruthy();
    expect((screen.getByLabelText("Action") as HTMLInputElement).value).toBe("");
    expect(queries.at(-1)).toBe("after=0&limit=50");
  });

  it("shows the error and Try again when the read answers a plain-text 500", async () => {
    let up = false;
    brain(() =>
      up ? page([update], 1, false) : new Response("audit", { status: 500, headers: { "content-type": "text/plain" } }),
    );
    renderAt("/admin/audit");
    expect(await screen.findByText("Could not load audit events.", undefined, { timeout: 3000 })).toBeTruthy();

    up = true;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("workspace.update")).toBeTruthy();
    expect(screen.queryByText("Could not load audit events.")).toBeNull();
  });

  it("UPM-593 keeps the audit error while Try again reads", async () => {
    const reads = failingRead();
    brain(reads.answer);
    renderAt("/admin/audit");
    await failThenRecover("Could not load audit events.", reads, () => page([update], 1, false), () => {
      expect(screen.queryByRole("table", { name: "Audit log" })).toBeNull();
      expect(screen.queryByText("No audit events found.")).toBeNull();
      expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    });
    expect(await screen.findByText("workspace.update")).toBeTruthy();
  });

  it("UPM-593 hides Load more while Try again reads", async () => {
    const reads = failingRead();
    reads.next = () => page([update, read], 2, true);
    brain((query) => (query === "after=0&limit=50" ? reads.answer() : serverError()));
    renderAt("/admin/audit");
    fireEvent.click(await screen.findByRole("button", { name: "Load more" }));
    await findLoadError("Could not load audit events.");
    const release = await holdTryAgain("Could not load audit events.", reads);
    expect(tableRows()).toHaveLength(2);
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();

    release(page([update, read], 2, true));
    expect(await screen.findByRole("button", { name: "Load more" })).toBeTruthy();
    expect(loadError("Could not load audit events.").text).toBeUndefined();
  });

  it("UPM-593 a held Try again does not reach a new filter", async () => {
    const reads = failingRead();
    brain((query) =>
      query === "after=0&limit=50&action=member.invite" ? page([event("uid-9", 9, "member.invite")], 9, false) : reads.answer(),
    );
    renderAt("/admin/audit");
    await findLoadError("Could not load audit events.");
    const release = reads.hold();
    fireEvent.click(loadError("Could not load audit events.").button!);
    await waitFor(() => expect(reads.count).toBe(4));

    fireEvent.change(screen.getByLabelText("Action"), { target: { value: "member.invite" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    expect(await screen.findByText("member.invite")).toBeTruthy();
    expect(loadError("Could not load audit events.").text).toBeUndefined();

    release(page([update], 1, false));
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByText("workspace.update")).toBeNull();
    expect(tableRows()).toHaveLength(1);
    expect(loadError("Could not load audit events.").text).toBeUndefined();
  });
});
