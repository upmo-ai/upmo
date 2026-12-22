import { createMemoryHistory } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { type ApiClient } from "../../app/api";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";

function renderAt(path: string, client?: ApiClient) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
}

describe("teams page", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-498 shows the error and Retry when the brain cannot list teams, never the sample teams", async () => {
    let reads = 0;
    let failing = true;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const url = String(input);
        if (url.endsWith("/api/teams")) {
          reads += 1;
          if (failing) return Response.json({ error: "internal" }, { status: 500 });
          return Response.json([{ id: "team-design", name: "Design" }]);
        }
        if (url.endsWith("/api/session")) {
          return Response.json({ user_id: "ada", has_password: true, sign_in_method: "passkey" });
        }
        if (url.endsWith("/api/passkeys")) return Response.json([{ id: "passkey" }]);
        if (url.endsWith("/api/roles")) {
          return Response.json([{ id: "role-owner", name: "Owner", system: "owner", permissions: ["teams:manage"] }]);
        }
        if (url.endsWith("/api/members")) {
          return Response.json([
            {
              id: "ada",
              name: "Ada",
              email: "ada@example.com",
              invited: false,
              teams: ["Design"],
              role: { id: "role-owner", name: "Owner", system: "owner" },
            },
          ]);
        }
        return shellRead(String(input)) ?? new Response("missing", { status: 404 });
      }),
    );
    renderAt("/admin/teams", createBrainApi());

    expect(await screen.findByText("Failed to load teams.", undefined, { timeout: 3000 })).toBeTruthy();
    const table = screen.getByRole("table", { name: "Teams" });
    expect(within(table).queryByText("Finance")).toBeNull();
    expect(within(table).queryByText("Ops")).toBeNull();
    // The first read and two retries on a 500.
    expect(reads).toBe(3);

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await within(table).findByText("Design")).toBeTruthy();
    expect(within(table).getByText("Ada")).toBeTruthy();
    expect(screen.queryByText("Failed to load teams.")).toBeNull();
    expect(reads).toBe(4);
  });

  it("shows the sample teams on the stub without asking the brain", async () => {
    const fetcher = vi.fn<typeof fetch>(async () => new Response("missing", { status: 404 }));
    vi.stubGlobal("fetch", fetcher);
    renderAt("/admin/teams");

    const table = await screen.findByRole("table", { name: "Teams" });
    expect(await within(table).findByText("Finance")).toBeTruthy();
    expect(within(table).getByText("Ops")).toBeTruthy();
    const asked = fetcher.mock.calls.map(([input]) => String(input));
    expect(asked.filter((url) => url !== "/api/session")).toEqual([]);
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
