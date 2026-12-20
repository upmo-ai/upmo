import { createMemoryHistory } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import { createBrainApi } from "./brain-api";

const ada = {
  id: "ada",
  name: "Ada Lovelace",
  email: "ada@example.com",
  invited: false,
  teams: [],
  role: { id: "r1", name: "Owner", system: "owner" },
};

/** A brain whose GET /api/session gives `session()`; members list Ada, the rest is empty. */
function brain(session: () => Response) {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const path = String(input);
    if (path === "/api/session") return session();
    if (path === "/api/members") return Response.json([ada]);
    if (path === "/api/tasks" || path === "/api/approvals" || path.startsWith("/api/notifications")) {
      return Response.json([]);
    }
    return Response.json({ error: "not found" }, { status: 404 });
  });
  vi.stubGlobal("fetch", fetcher);
  return fetcher;
}

function renderAt(path: string) {
  render(
    <AppProviders>
      <App history={createMemoryHistory({ initialEntries: [path] })} client={createBrainApi()} />
    </AppProviders>,
  );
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
