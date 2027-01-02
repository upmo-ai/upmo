import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import { type ApiClient } from "./api";
import { createStubApi } from "../test/stub-api";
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

const admin = ["members:manage", "teams:manage", "roles:manage"];

/** The roles the brain lists: owner and admin hold the three admin permissions, the rest none. */
function roles(custom: Record<string, string[]> = {}) {
  return () =>
    Response.json([
      { id: "role-owner", name: "Owner", system: "owner", permissions: [...admin, "owners:manage"] },
      { id: "role-admin", name: "Admin", system: "admin", permissions: admin },
      { id: "role-member", name: "Member", system: "member", permissions: ["task:view"] },
      { id: "role-viewer", name: "Viewer", system: "viewer", permissions: ["task:view"] },
      { id: "role-auditor", name: "Auditor", system: "", permissions: ["task:view", "audit:view"] },
      ...Object.entries(custom).map(([name, permissions]) => ({
        id: `role-${name.toLowerCase()}`,
        name,
        system: "",
        permissions,
      })),
    ]);
}

/** A brain whose GET /api/session gives `session()`, GET /api/members `members()` and GET /api/roles `roleList()`; the rest is empty. */
function brain(
  session: () => Response | Promise<Response>,
  members: () => Response = () => Response.json([ada]),
  roleList: () => Response = roles(),
) {
  const fetcher = vi.fn<typeof fetch>(async (input) => {
    const path = String(input);
    if (path === "/api/session") return session();
    if (path === "/api/members") return members();
    if (path === "/api/roles") return roleList();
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

function renderAt(path: string, client: ApiClient = createBrainApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

const notice = "You do not have permission to view that page.";

const html = "<html><body>Bad gateway</body></html>";

describe("the session read on a live brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-498 shows an error page with Try again when the session read fails, then the person after Try again", async () => {
    let up = false;
    const fetcher = brain(() =>
      up
        ? Response.json({ user_id: "ada", sign_in_method: "password", has_password: true })
        : Response.json({ error: "unavailable" }, { status: 503 }),
    );
    renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toBe("Upmo can't reach the server.Try again");
    expect(screen.queryByText("You")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    up = true;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("button", { name: "User account: Ada Lovelace" })).toBeTruthy();
    expect(screen.queryByText("Upmo can't reach the server.")).toBeNull();
    expect(fetcher.mock.calls.filter(([input]) => String(input) === "/api/session").length).toBeGreaterThanOrEqual(2);
  });

  it("UPM-498 shows the same page when the session read answers 200 with an HTML page", async () => {
    brain(() => new Response(html, { status: 200, headers: { "content-type": "text/html" } }));
    renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    expect(screen.queryByText("You")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });

  const sessionCalls = (fetcher: ReturnType<typeof brain>) =>
    fetcher.mock.calls.filter(([input]) => String(input) === "/api/session").length;

  it("UPM-592 keeps the session error page mounted while Try again reads the session", async () => {
    let shown = false;
    let release: (res: Response) => void = () => {};
    const held = new Promise<Response>((resolve) => {
      release = resolve;
    });
    const fetcher = brain(() => (shown ? held : Response.json({ error: "unavailable" }, { status: 503 })));
    renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.", {}, { timeout: 3000 })).toBeTruthy();
    shown = true;
    const before = sessionCalls(fetcher);
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(sessionCalls(fetcher)).toBe(before + 1));

    expect(screen.getByRole("alert").textContent).toBe("Upmo can't reach the server.Try again");
    expect((screen.getByRole("button", { name: "Try again" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(sessionCalls(fetcher)).toBe(before + 1);

    await act(async () => {
      release(Response.json({ user_id: "ada", sign_in_method: "password", has_password: true }));
    });
    expect(await screen.findByRole("button", { name: "User account: Ada Lovelace" })).toBeTruthy();
    expect(screen.queryByText("Upmo can't reach the server.")).toBeNull();
  });

  it("UPM-592 stays on the session error page when Try again fails again", async () => {
    const fetcher = brain(() => Response.json({ error: "unavailable" }, { status: 503 }));
    renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.", {}, { timeout: 3000 })).toBeTruthy();
    const before = sessionCalls(fetcher);
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(
      () => expect((screen.getByRole("button", { name: "Try again" }) as HTMLButtonElement).disabled).toBe(false),
      { timeout: 3000 },
    );

    expect(sessionCalls(fetcher)).toBeGreaterThan(before);
    expect(screen.getByText("Upmo can't reach the server.")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toBe("Upmo can't reach the server.Try again");
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });

  it("UPM-592 session Try again that answers 401 unauthorized goes to /login", async () => {
    let shown = false;
    brain(() =>
      shown
        ? Response.json({ error: "unauthorized" }, { status: 401 })
        : Response.json({ error: "unavailable" }, { status: 503 }),
    );
    const history = renderAt("/tasks");

    expect(await screen.findByText("Upmo can't reach the server.", {}, { timeout: 3000 })).toBeTruthy();
    shown = true;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(history.location.pathname).toBe("/login"), { timeout: 3000 });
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
  ] as const)("UPM-499 sends a %s who opens /admin to Home", async (roleName, system) => {
    brain(signedIn, () => Response.json([row(roleName, system)]));
    renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Members" })).toBeNull();
    expect(screen.getByText(notice)).toBeTruthy();
  });

  it("UPM-499 sends a person to Home when the members read fails on /admin, with the error and Try again", async () => {
    brain(signedIn, () => Response.json({ error: "unavailable" }, { status: 500 }));
    renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Members" })).toBeNull();
    expect(screen.queryByText(notice)).toBeNull();
  });

  it("sends a person to Home when the roles read fails on /admin, with the error and Try again and no notice", async () => {
    brain(signedIn, () => Response.json([ada]), () => Response.json({ error: "unavailable" }, { status: 500 }));
    const history = renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" }, { timeout: 3000 })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(await screen.findByText("Failed to load roles.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Members" })).toBeNull();
    expect(screen.queryByText(notice)).toBeNull();
  });

  it("opens only the Teams page for a custom role that holds teams:manage alone", async () => {
    brain(signedIn, () => Response.json([row("Coach", "")]), roles({ Coach: ["teams:manage", "task:view"] }));
    renderAt("/admin/teams");
    expect(await screen.findByRole("heading", { level: 1, name: "Teams" })).toBeTruthy();
    cleanup();

    let history = renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Teams" })).toBeTruthy();
    expect(history.location.pathname).toBe("/admin/teams");
    cleanup();

    history = renderAt("/admin/roles");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(screen.getByText(notice)).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Roles" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    await waitFor(() => {
      expect(screen.queryByText(notice)).toBeNull();
    });

    act(() => {
      history.push("/admin/roles");
    });
    expect(await screen.findByText(notice)).toBeTruthy();
    expect(history.location.pathname).toBe("/");
  });

  it("opens only the Roles page for a custom role that holds roles:manage alone", async () => {
    brain(signedIn, () => Response.json([row("Keeper", "")]), roles({ Keeper: ["roles:manage", "task:view"] }));
    renderAt("/admin/roles");
    expect(await screen.findByRole("heading", { level: 1, name: "Roles" })).toBeTruthy();
    cleanup();

    const history = renderAt("/admin/members");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(screen.getByText(notice)).toBeTruthy();
  });

  it("sends a custom role with no admin permission from /admin and /admin/members to Home with the notice", async () => {
    brain(signedIn, () => Response.json([row("Reader", "")]), roles({ Reader: ["task:view"] }));
    for (const path of ["/admin", "/admin/members", "/admin/workspace", "/admin/audit"]) {
      const history = renderAt(path);
      expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
      expect(history.location.pathname).toBe("/");
      expect(screen.getByText(notice)).toBeTruthy();
      cleanup();
    }
  });

  it("opens only the Workspace page for a custom role that holds settings:manage alone", async () => {
    brain(signedIn, () => Response.json([row("Steward", "")]), roles({ Steward: ["settings:manage", "task:view"] }));
    renderAt("/admin/workspace");
    expect(await screen.findByRole("heading", { level: 1, name: "Workspace" })).toBeTruthy();
    cleanup();

    let history = renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Workspace" })).toBeTruthy();
    expect(history.location.pathname).toBe("/admin/workspace");
    cleanup();

    history = renderAt("/admin/audit");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(screen.getByText(notice)).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Audit log" })).toBeNull();
  });

  it("opens only the Audit log page for a custom role that holds audit:view alone", async () => {
    brain(signedIn, () => Response.json([row("Auditor", "")]));
    renderAt("/admin/audit");
    expect(await screen.findByRole("heading", { level: 1, name: "Audit log" })).toBeTruthy();
    cleanup();

    let history = renderAt("/admin");
    expect(await screen.findByRole("heading", { level: 1, name: "Audit log" })).toBeTruthy();
    expect(history.location.pathname).toBe("/admin/audit");
    cleanup();

    history = renderAt("/admin/workspace");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(screen.getByText(notice)).toBeTruthy();
    expect(screen.queryByRole("heading", { level: 1, name: "Workspace" })).toBeNull();
  });

  it.each(["/admin/workspace", "/admin/audit"])("sends a person to Home from %s when the roles read fails, with no notice", async (path) => {
    brain(signedIn, () => Response.json([ada]), () => Response.json({ error: "unavailable" }, { status: 500 }));
    const history = renderAt(path);
    expect(await screen.findByRole("heading", { level: 1, name: "Home" }, { timeout: 3000 })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(screen.queryByText(notice)).toBeNull();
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

describe("the /admin guard in the sample", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it.each(["member", "viewer"] as const)("sends a %s from /admin to Home with the notice", async (view) => {
    const api = createStubApi();
    await api.me.viewAs(view);
    const history = renderAt("/admin", api);
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(history.location.pathname).toBe("/");
    expect(screen.getByText(notice)).toBeTruthy();
  });

  it("keeps Members, Teams and Roles for an admin", async () => {
    const api = createStubApi();
    await api.me.viewAs("admin");
    renderAt("/admin", api);
    expect(await screen.findByRole("heading", { level: 1, name: "Members" })).toBeTruthy();
    const nav = screen.getByRole("navigation", { name: "Main" });
    for (const name of ["Members", "Teams", "Roles"]) {
      expect(within(nav).getByRole("link", { name })).toBeTruthy();
    }
    expect(screen.queryByText(notice)).toBeNull();
  });
});
