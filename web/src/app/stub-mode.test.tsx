import { createMemoryHistory } from "@tanstack/react-router";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import { stubMode } from "./stub-mode";

describe("stubMode", () => {
  it("UPM-498 is on only in a dev build with VITE_UPMO_STUB=1", () => {
    expect(stubMode({ DEV: true, VITE_UPMO_STUB: "1" })).toBe(true);
    expect(stubMode({ DEV: false, VITE_UPMO_STUB: "1" })).toBe(false);
    expect(stubMode({ DEV: true, VITE_UPMO_STUB: "" })).toBe(false);
    expect(stubMode({ DEV: true })).toBe(false);
    expect(stubMode({ DEV: true, VITE_UPMO_STUB: "true" })).toBe(false);
  });
});

/** The brain lists one task; the stub's session read would fetch /api/session too, so only the list tells them apart. */
function brain() {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input) => {
      const path = String(input);
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      if (path === "/api/tasks") {
        return Response.json([
          {
            id: "01990000-0000-7000-8000-000000000001",
            title: "Reconcile the accounts",
            status: "Working",
            phase: "Working",
            spent_micro_usd: 0,
            budget_micro_usd: 0,
            updated_at: "2026-11-08T09:00:00Z",
          },
        ]);
      }
      if (path === "/api/approvals" || path.startsWith("/api/notifications")) return Response.json([]);
      return shellRead(String(input)) ?? Response.json({ error: "not found" }, { status: 404 });
    }),
  );
}

function renderTasks() {
  render(
    <AppProviders>
      <App history={createMemoryHistory({ initialEntries: ["/tasks"] })} />
    </AppProviders>,
  );
}

describe("which client the app builds", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
  });

  it("UPM-498 a dev build without the flag uses the brain", async () => {
    vi.stubEnv("VITE_UPMO_STUB", "");
    brain();
    renderTasks();

    expect(await screen.findByText("Reconcile the accounts")).toBeTruthy();
    expect(screen.getByTestId("task-count").textContent).toBe("1 task");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
  });

  it("UPM-498 a production build uses the brain even with the flag", async () => {
    vi.stubEnv("DEV", false);
    vi.stubEnv("VITE_UPMO_STUB", "1");
    brain();
    renderTasks();

    expect(await screen.findByText("Reconcile the accounts")).toBeTruthy();
    expect(screen.getByTestId("task-count").textContent).toBe("1 task");
    expect(screen.queryByText("Daily finance digest")).toBeNull();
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
