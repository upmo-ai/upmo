import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import { createBrainApi } from "./brain-api";

function row(roleName: string, system: string) {
  return {
    id: "ada",
    name: "Ada Lovelace",
    email: "ada@example.com",
    invited: false,
    teams: [],
    role: { id: `role-${roleName.toLowerCase()}`, name: roleName, system },
  };
}

const ada = row("Owner", "owner");

/** A brain whose GET /api/session gives `session()` and GET /api/members gives `members()`; the rest is empty. */
function brain(session: () => Response, members: () => Response = () => Response.json([ada])) {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const path = String(input);
    if (path === "/api/session") return session();
    if (path === "/api/members") return members();
    if (path === "/api/workspace") return Response.json({ name: "Northwind" });
    if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
      return Response.json([]);
    }
    return Response.json({ error: "not found" }, { status: 404 });
  });
  vi.stubGlobal("fetch", fetcher);
  return fetcher;
}

const signedIn = () => Response.json({ user_id: "ada", sign_in_method: "passkey", has_password: false });

function renderAt(path: string) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
    </AppProviders>,
  );
  return history;
}

const html = "<html><body>Bad gateway</body></html>";

describe("the session read on a live brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-498 shows an error page with Retry when the session read fails, then the person after Retry", async () => {
    let up = false;
    const fetcher = brain(() =>
      up
        ? Response.json({ user_id: "ada", sign_in_method: "password", has_password: true })
        : Response.json({ error: "unavailable" }, { status: 503 }),
    );
    renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.")).toBeTruthy();
    expect(screen.queryByText("You")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    up = true;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("button", { name: "User account: Ada Lovelace" })).toBeTruthy();
    expect(screen.queryByText("Upmo can't reach the server.")).toBeNull();
    expect(fetcher.mock.calls.filter(([input]) => String(input) === "/api/session").length).toBeGreaterThanOrEqual(2);
  });

  it("UPM-498 shows the same page when the session read answers 200 with an HTML page", async () => {
    brain(() => new Response(html, { status: 200, headers: { "content-type": "text/html" } }));
    renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(screen.queryByText("You")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });
});

describe("the /admin guard on a live brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it.each([
    ["Member", "member"],
    ["Viewer", "viewer"],
    ["Auditor", ""],
  ] as const)("UPM-499 sends a %s who opens /admin to Home", async (roleName, system) => {
    brain(signedIn, () => Response.json([row(roleName, system)]));
    renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Members" })).toBeNull();
  });

  it("UPM-499 sends a person to Home when the members read fails on /admin, with the error and Retry", async () => {
    brain(signedIn, () => Response.json({ error: "unavailable" }, { status: 500 }));
    renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Members" })).toBeNull();
  });

  it("UPM-499 sends an Owner to Home from /admin once a later members read fails", async () => {
    let up = true;
    brain(signedIn, () => (up ? Response.json([ada]) : Response.json({ error: "unavailable" }, { status: 500 })));
    const history = renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    await waitFor(() => {
      expect(within(screen.getByRole("navigation", { name: "Main" })).queryByRole("button", { name: "Management" })).not.toBeNull();
    });

    // Every read goes stale and the tab's focus reads them again; this time GET /api/members fails.
    up = false;
    const later = Date.now() + 60_000;
    vi.spyOn(Date, "now").mockReturnValue(later);
    act(() => {
      window.dispatchEvent(new Event("visibilitychange"));
    });
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();

    act(() => {
      history.push("/admin");
    });
    await waitFor(() => {
      expect(history.location.pathname).toBe("/");
    });
    expect(screen.getByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.getByText("Failed to load members.")).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Members" })).toBeNull();
  });
});
