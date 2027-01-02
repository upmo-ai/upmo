import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { failThenRecover, failingRead, findLoadError, holdTryAgain, loadError, serverError } from "../../test/failing-read";
import { AppProviders } from "../../theme";

const helperId = "11111111-1111-4111-8111-111111111111";
const goneId = "22222222-2222-4222-8222-222222222222";

const helper = {
  id: helperId, name: "Helper", description: "", prompt_overlay: "", route: "", model_provider: "", model_id: "",
  enabled: true, usable: true, visibility: "everyone", team_ids: [], team_names: [], can_use: true, can_manage: true,
};

const stored = {
  name: "Northwind",
  logo_url: "https://northwind.example/logo.png",
  time_zone: "UTC",
  locale: "en-US",
  default_route: "auto",
  default_agent_id: null as string | null,
  allow_member_providers: true,
  allow_member_routes: false,
  allow_member_connectors: true,
  allow_member_agents: false,
  audit_client_details: true,
  sso_required: false,
  updated_at: "2026-12-01T00:00:00Z",
};

const withRows = {
  period_start: "2026-12-01",
  own: {
    limit_micro_usd: 50_000_000,
    workspace_limit_micro_usd: 100_000_000,
    spent_micro_usd: 0,
    held_micro_usd: 0,
    workspace_spent_micro_usd: 0,
    workspace_held_micro_usd: 0,
  },
  rows: [
    { kind: "ceiling", amount_micro_usd: 100_000_000, spent_micro_usd: 0, held_micro_usd: 0 },
    { kind: "workspace", amount_micro_usd: 200_000_000, spent_micro_usd: 0, held_micro_usd: 0 },
    { kind: "person_default", amount_micro_usd: 50_000_000, spent_micro_usd: 0, held_micro_usd: 0 },
  ],
};

const withoutRows = {
  period_start: "2026-12-01",
  own: { limit_micro_usd: 50_000_000, workspace_limit_micro_usd: 100_000_000, spent_micro_usd: 0, held_micro_usd: 0 },
};

type Answer = (init?: RequestInit) => Response | Promise<Response>;

/**
 * A live brain for ada as Owner with settings:manage. Answers can change while a test runs; `log` records each call.
 * `workspace` answers GET /api/workspace, which the shell reads too.
 */
function brain(
  { workspace, ...overrides }: Partial<Record<"workspace" | "agents" | "limits" | "passkeys" | "putWorkspace" | "putLimit" | "verify" | "options", Answer>> = {},
) {
  const state = { workspace: { ...stored }, log: [] as string[], bodies: {} as Record<string, unknown[]>, ...overrides };
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (request, init) => {
      const path = String(request);
      const method = init?.method ?? "GET";
      state.log.push(`${method} ${path}`);
      if (typeof init?.body === "string") (state.bodies[`${method} ${path}`] ??= []).push(JSON.parse(init.body));
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "passkey", has_password: true });
      if (path === "/api/members") {
        return Response.json([
          { id: "ada", name: "Ada Lovelace", email: "ada@example.com", invited: false, teams: [], role: { id: "role-owner", name: "Owner", system: "owner" } },
        ]);
      }
      if (path === "/api/roles") {
        return Response.json([
          { id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage", "teams:manage", "roles:manage", "settings:manage", "audit:view", "usage:view"] },
        ]);
      }
      if (path === "/api/workspace" && method === "PUT") {
        if (state.putWorkspace) return state.putWorkspace(init);
        const sent = JSON.parse(String(init?.body)) as typeof stored;
        state.workspace = { ...sent, updated_at: "2026-12-23T10:00:00Z" };
        return Response.json(state.workspace);
      }
      if (path === "/api/workspace") return workspace ? workspace() : Response.json(state.workspace);
      if (path === "/api/agents") return state.agents ? state.agents() : Response.json([helper]);
      if (path === "/api/usage/limits" && method === "PUT") {
        if (state.putLimit) return state.putLimit(init);
        return Response.json(JSON.parse(String(init?.body)));
      }
      if (path === "/api/usage/limits") return state.limits ? state.limits() : Response.json(withRows);
      if (path === "/api/passkeys") return state.passkeys ? state.passkeys() : Response.json([{ id: "passkey" }]);
      if (path === "/api/session/verify/password") return state.verify ? state.verify(init) : Response.json({});
      if (path === "/api/passkeys/step-up/options") return state.options ? state.options() : Response.json({ publicKey: {} });
      if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
        return Response.json([]);
      }
      return Response.json({ error: "not found" }, { status: 404 });
    }),
  );
  return state;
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

function selectInput(name: string) {
  const found = screen.getAllByLabelText(name).find((element) => element.tagName === "INPUT");
  if (!found) throw new Error(`no select named ${name}`);
  return found as HTMLInputElement;
}

function chooseOption(name: string, option: string) {
  act(() => {
    fireEvent.click(selectInput(name));
  });
  const listbox = screen.getByRole("listbox", { name, hidden: true });
  act(() => {
    fireEvent.click(within(listbox).getByRole("option", { name: option, hidden: true }));
  });
}

function input(name: string) {
  return selectInput(name);
}

function type(name: string, value: string) {
  fireEvent.change(input(name), { target: { value } });
}

async function loaded() {
  expect(await screen.findByRole("heading", { level: 1, name: "Workspace" })).toBeTruthy();
  await waitFor(() => {
    expect(input("Name").value).toBe("Northwind");
  });
}

function workspaceLabel() {
  return document.querySelector(".shell-workspace")?.textContent ?? "";
}

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(toaster().textContent).toContain(text));
}

/** The save is said in the shell's toaster and nowhere on the page. */
async function workspaceSaved() {
  await toastSays("Workspace saved.");
  expect(screen.getAllByText("Workspace saved.").filter((element) => !element.closest(".upmo-toaster"))).toEqual([]);
}

describe("workspace settings on a live brain", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("saves workspace name and default agent with fresh snapshot and no updated_at", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    expect(selectInput("Default agent").value).toBe("None");

    // Someone else changes the time zone after the page loaded; the save must not revert it.
    state.workspace = { ...state.workspace, time_zone: "Asia/Dhaka", updated_at: "2026-12-22T00:00:00Z" };
    type("Name", "Acme Labs");
    chooseOption("Default agent", "Helper");
    const clicked = state.log.length;
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    await workspaceSaved();
    const put = state.log.indexOf("PUT /api/workspace");
    expect(state.log.slice(clicked, put)).toContain("GET /api/workspace");
    expect(state.bodies["PUT /api/workspace"]).toEqual([
      {
        name: "Acme Labs",
        logo_url: "https://northwind.example/logo.png",
        time_zone: "Asia/Dhaka",
        locale: "en-US",
        default_route: "auto",
        default_agent_id: helperId,
        allow_member_providers: true,
        allow_member_routes: false,
        allow_member_connectors: true,
        allow_member_agents: false,
        audit_client_details: true,
        sso_required: false,
      },
    ]);
    // The shell's name read is invalidated and stays a string.
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Acme Labs");
    });

    chooseOption("Default agent", "None");
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));
    await waitFor(() => {
      expect(state.bodies["PUT /api/workspace"]).toHaveLength(2);
    });
    expect((state.bodies["PUT /api/workspace"]![1] as { default_agent_id: unknown }).default_agent_id).toBeNull();
    expect(Object.keys(state.bodies["PUT /api/workspace"]![1] as object)).not.toContain("updated_at");
  });

  it("turns member routes on and saves the switch with every other field from the fresh read", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    const toggle = screen.getByRole("switch", { name: "Members can have their own routes" }) as HTMLInputElement;
    expect(toggle.checked).toBe(false);

    state.workspace = { ...state.workspace, time_zone: "Asia/Dhaka", updated_at: "2026-12-22T00:00:00Z" };
    fireEvent.click(toggle);
    expect(toggle.checked).toBe(true);
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    await workspaceSaved();
    expect(state.bodies["PUT /api/workspace"]).toEqual([
      {
        name: "Northwind",
        logo_url: "https://northwind.example/logo.png",
        time_zone: "Asia/Dhaka",
        locale: "en-US",
        default_route: "auto",
        default_agent_id: null,
        allow_member_providers: true,
        allow_member_routes: true,
        allow_member_connectors: true,
        allow_member_agents: false,
        audit_client_details: true,
        sso_required: false,
      },
    ]);
  });

  it("a save that leaves the switch alone sends the fresh member routes value", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    expect((screen.getByRole("switch", { name: "Members can have their own routes" }) as HTMLInputElement).checked).toBe(false);

    // Someone else turns member routes on after the page loaded.
    state.workspace = { ...state.workspace, allow_member_routes: true, updated_at: "2026-12-22T00:00:00Z" };
    type("Name", "Acme Labs");
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    expect(state.bodies["PUT /api/workspace"]).toHaveLength(1);
    const sent = state.bodies["PUT /api/workspace"]![0] as { name: string; allow_member_routes: boolean };
    expect(sent.name).toBe("Acme Labs");
    expect(sent.allow_member_routes).toBe(true);
  });

  it("UPM-560 4.a turns member connectors off and member agents on and saves both with the fresh read", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    const connectors = screen.getByRole("switch", { name: "Members can have their own connectors" }) as HTMLInputElement;
    const agents = screen.getByRole("switch", { name: "Members can have their own agents" }) as HTMLInputElement;
    expect(connectors.checked).toBe(true);
    expect(agents.checked).toBe(false);

    state.workspace = { ...state.workspace, time_zone: "Asia/Dhaka", updated_at: "2026-12-22T00:00:00Z" };
    fireEvent.click(connectors);
    fireEvent.click(agents);
    expect(connectors.checked).toBe(false);
    expect(agents.checked).toBe(true);
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    expect(state.bodies["PUT /api/workspace"]).toEqual([
      {
        name: "Northwind",
        logo_url: "https://northwind.example/logo.png",
        time_zone: "Asia/Dhaka",
        locale: "en-US",
        default_route: "auto",
        default_agent_id: null,
        allow_member_providers: true,
        allow_member_routes: false,
        allow_member_connectors: false,
        allow_member_agents: true,
        audit_client_details: true,
        sso_required: false,
      },
    ]);
  });

  it("UPM-560 a save that leaves both member switches alone sends their fresh values and shows them after", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    expect((screen.getByRole("switch", { name: "Members can have their own connectors" }) as HTMLInputElement).checked).toBe(true);
    expect((screen.getByRole("switch", { name: "Members can have their own agents" }) as HTMLInputElement).checked).toBe(false);

    // Someone else flips both after the page loaded.
    state.workspace = { ...state.workspace, allow_member_connectors: false, allow_member_agents: true, updated_at: "2026-12-22T00:00:00Z" };
    type("Name", "Acme Labs");
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    const sent = state.bodies["PUT /api/workspace"]![0] as { allow_member_connectors: boolean; allow_member_agents: boolean };
    expect([sent.allow_member_connectors, sent.allow_member_agents]).toEqual([false, true]);
    // The refetched settings, not a value frozen at mount, drive both switches.
    await waitFor(() => {
      expect((screen.getByRole("switch", { name: "Members can have their own connectors" }) as HTMLInputElement).checked).toBe(false);
      expect((screen.getByRole("switch", { name: "Members can have their own agents" }) as HTMLInputElement).checked).toBe(true);
    });
  });

  it("records client details only when the saved workspace setting is on", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    const toggle = screen.getByRole("switch", { name: /^Record IP address and user agent in audit events/ }) as HTMLInputElement;
    expect(toggle.checked).toBe(true);

    fireEvent.click(toggle);
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    expect(state.bodies["PUT /api/workspace"]).toEqual([
      {
        name: "Northwind",
        logo_url: "https://northwind.example/logo.png",
        time_zone: "UTC",
        locale: "en-US",
        default_route: "auto",
        default_agent_id: null,
        allow_member_providers: true,
        allow_member_routes: false,
        allow_member_connectors: true,
        allow_member_agents: false,
        audit_client_details: false,
        sso_required: false,
      },
    ]);
  });

  it("sends the freshly read client details setting when the switch is untouched", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    expect((screen.getByRole("switch", { name: /^Record IP address and user agent in audit events/ }) as HTMLInputElement).checked).toBe(true);

    state.workspace = { ...state.workspace, audit_client_details: false, updated_at: "2026-12-22T00:00:00Z" };
    type("Name", "Acme Labs");
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    expect((state.bodies["PUT /api/workspace"]![0] as { audit_client_details: boolean }).audit_client_details).toBe(false);
  });

  it("shows the agents error with Try again and disables Save workspace until the agents load", async () => {
    let up = false;
    brain({ agents: () => (up ? Response.json([helper]) : Response.json({ error: "unavailable" }, { status: 500 })) });
    renderAt("/admin/workspace");
    await loaded();
    expect(await screen.findByText("Could not load agents.", undefined, { timeout: 3000 })).toBeTruthy();
    expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(true);

    up = true;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    expect(screen.queryByText("Could not load agents.")).toBeNull();
  });

  const saveWorkspace = () => screen.queryByRole<HTMLButtonElement>("button", { name: "Save workspace" });
  const limitsPanel = () => screen.queryByRole("heading", { level: 2, name: "Monthly limits" });

  it.each([
    {
      name: "settings",
      override: "workspace",
      message: "Could not load workspace settings.",
      // The page's three attempts and the shell's three for the workspace name.
      reads: 6,
      good: () => Response.json(stored),
      whileHeld: () => expect(saveWorkspace()).toBeNull(),
      after: () => expect(input("Name").value).toBe("Northwind"),
    },
    {
      name: "agents",
      override: "agents",
      message: "Could not load agents.",
      reads: 3,
      good: () => Response.json([helper]),
      whileHeld: () => {
        expect(input("Name").value).toBe("Northwind");
        expect(saveWorkspace()?.disabled).toBe(true);
      },
      after: () => expect(saveWorkspace()?.disabled).toBe(false),
    },
    {
      name: "monthly limits",
      override: "limits",
      message: "Could not load monthly limits.",
      reads: 3,
      good: () => Response.json(withRows),
      whileHeld: () => {
        expect(limitsPanel()).toBeNull();
        expect(saveWorkspace()?.disabled).toBe(false);
      },
      after: () => expect(limitsPanel()).toBeTruthy(),
    },
  ])("UPM-593 keeps the $name error while Try again reads", async ({ override, message, reads, good, whileHeld, after }) => {
    const read = failingRead();
    brain({ [override]: read.answer });
    renderAt("/admin/workspace");
    await waitFor(() => expect(read.count).toBe(reads), { timeout: 3000 });
    await failThenRecover(message, read, good, whileHeld);
    await waitFor(after);
  });

  it("UPM-593 keeps a later monthly limits error while Try again reads", async () => {
    const read = failingRead();
    read.next = () => Response.json(withRows);
    brain({ limits: read.answer });
    renderAt("/admin/workspace");
    await loaded();
    await waitFor(() => expect(input("Workspace limit").value).toBe("200"));

    read.next = serverError;
    type("Workspace limit", "25");
    fireEvent.click(screen.getByRole("button", { name: "Save workspace limit" }));
    await findLoadError("Could not load monthly limits.");
    const release = await holdTryAgain("Could not load monthly limits.", read);
    expect(limitsPanel()).toBeTruthy();

    release(Response.json(withRows));
    await waitFor(() => expect(loadError("Could not load monthly limits.").text).toBeUndefined());
    expect(limitsPanel()).toBeTruthy();
  });

  it("keeps a default agent missing from the agents list selected as Current agent (unavailable)", async () => {
    const state = brain();
    state.workspace = { ...state.workspace, default_agent_id: goneId };
    renderAt("/admin/workspace");
    await loaded();
    await waitFor(() => {
      expect(selectInput("Default agent").value).toBe("Current agent (unavailable)");
    });
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));
    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    expect((state.bodies["PUT /api/workspace"]![0] as { default_agent_id: unknown }).default_agent_id).toBe(goneId);
  });

  it("handles password step-up on workspace save", async () => {
    let puts = 0;
    // The server finds no passkey, so it asks for the password. The dialog is the shell's.
    const state = brain({
      options: () => Response.json({ error: "use password" }, { status: 409 }),
      putWorkspace: (init) => {
        puts += 1;
        if (puts === 1) return Response.json({ error: "sign in again" }, { status: 403 });
        return Response.json({ ...(JSON.parse(String(init?.body)) as object), updated_at: "2026-12-23T10:00:00Z" });
      },
    });
    renderAt("/admin/workspace");
    await loaded();
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    type("Name", "Acme Labs");
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    const dialog = await screen.findByRole("dialog", { name: "Confirm your password" });
    // The shell's one dialog: the page has none of its own.
    expect(screen.getAllByRole("dialog", { name: "Confirm your password" })).toHaveLength(1);
    expect(within(dialog).getByLabelText("Password").getAttribute("autocomplete")).toBe("current-password");
    fireEvent.change(within(dialog).getByLabelText("Password"), { target: { value: "correct horse" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Confirm password" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    expect(state.bodies["POST /api/session/verify/password"]).toEqual([{ password: "correct horse" }]);
    expect(state.bodies["PUT /api/workspace"]).toHaveLength(2);
    expect((state.bodies["PUT /api/workspace"]![1] as { name: string }).name).toBe("Acme Labs");
  });

  it("UPM-532 6.a two stale saves share one password dialog and each is sent again once", async () => {
    const tries: Record<string, number> = {};
    const staleFirst = (name: string) => (init?: RequestInit) => {
      tries[name] = (tries[name] ?? 0) + 1;
      if (tries[name] === 1) return Response.json({ error: "sign in again" }, { status: 403 });
      return Response.json(JSON.parse(String(init?.body)));
    };
    const state = brain({
      options: () => Response.json({ error: "use password" }, { status: 409 }),
      putWorkspace: staleFirst("workspace"),
      putLimit: staleFirst("limit"),
    });
    renderAt("/admin/workspace");
    await loaded();
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
      expect(input("Workspace limit").value).toBe("200");
    });
    fireEvent.click(screen.getByRole("button", { name: "Save workspace limit" }));
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    const dialog = await screen.findByRole("dialog", { name: "Confirm your password" });
    await waitFor(() => {
      expect(state.bodies["PUT /api/workspace"]).toHaveLength(1);
      expect(state.bodies["PUT /api/usage/limits"]).toHaveLength(1);
    });
    expect(screen.getAllByRole("dialog", { name: "Confirm your password" })).toHaveLength(1);
    fireEvent.change(within(dialog).getByLabelText("Password"), { target: { value: "correct horse" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Confirm password" }));

    expect(await screen.findByText("Workspace saved.")).toBeTruthy();
    await waitFor(() => expect(state.bodies["PUT /api/usage/limits"]).toHaveLength(2));
    expect(state.bodies["PUT /api/workspace"]).toHaveLength(2);
    expect(state.log.filter((line) => line === "POST /api/passkeys/step-up/options")).toHaveLength(1);
    expect(state.bodies["POST /api/session/verify/password"]).toEqual([{ password: "correct horse" }]);
  });

  it("keeps typed values and shows no success when the passkey step-up is canceled", async () => {
    const state = brain({ putWorkspace: () => Response.json({ error: "sign in again" }, { status: 403 }) });
    vi.stubGlobal("PublicKeyCredential", { parseRequestOptionsFromJSON: (value: unknown) => value });
    const { platform, userAgent } = navigator;
    vi.stubGlobal("navigator", {
      platform,
      userAgent,
      credentials: { get: async () => Promise.reject(new DOMException("dismissed", "NotAllowedError")) },
    });
    renderAt("/admin/workspace");
    await loaded();
    await waitFor(() => {
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    type("Name", "Acme Labs");
    fireEvent.click(screen.getByRole("button", { name: "Save workspace" }));

    await waitFor(() => {
      expect(state.log).toContain("POST /api/passkeys/step-up/options");
      expect((screen.getByRole("button", { name: "Save workspace" }) as HTMLButtonElement).disabled).toBe(false);
    });
    const put = state.log.indexOf("PUT /api/workspace");
    expect(state.log.slice(put)).not.toContain("GET /api/workspace");
    expect(screen.queryByText("Workspace saved.")).toBeNull();
    expect(screen.getByRole("alert").textContent).toBe("Nothing was changed.");
    expect(input("Name").value).toBe("Acme Labs");
    expect(state.bodies["PUT /api/workspace"]).toHaveLength(1);
  });

  it("saves and clears limits from rows in micro-USD and ignores ceiling", async () => {
    const state = brain();
    renderAt("/admin/workspace");
    await loaded();
    await waitFor(() => {
      expect(input("Workspace limit").value).toBe("200");
    });
    expect(input("Default per-person limit").value).toBe("50");

    for (const bad of ["abc", "-1", "1.1234567"]) {
      type("Workspace limit", bad);
      fireEvent.click(screen.getByRole("button", { name: "Save workspace limit" }));
      expect(await screen.findByText("Enter an amount in USD, 0 or more, with at most 6 decimals.")).toBeTruthy();
    }
    expect(state.log).not.toContain("PUT /api/usage/limits");

    type("Workspace limit", "25.50");
    fireEvent.click(screen.getByRole("button", { name: "Save workspace limit" }));
    await waitFor(() => {
      expect(state.bodies["PUT /api/usage/limits"]).toEqual([{ kind: "workspace", amount_micro_usd: 25_500_000 }]);
    });
    await toastSays("Usage limit saved.");

    fireEvent.click(screen.getByRole("button", { name: "Clear workspace limit" }));
    await waitFor(() => {
      expect(state.bodies["PUT /api/usage/limits"]).toHaveLength(2);
    });
    await toastSays("Usage limit cleared.");
    expect(state.bodies["PUT /api/usage/limits"]![1]).toEqual({ kind: "workspace", amount_micro_usd: null });

    type("Default per-person limit", "7");
    fireEvent.click(screen.getByRole("button", { name: "Save default per-person limit" }));
    await waitFor(() => {
      expect(state.bodies["PUT /api/usage/limits"]).toHaveLength(3);
    });
    expect(state.bodies["PUT /api/usage/limits"]![2]).toEqual({ kind: "person_default", amount_micro_usd: 7_000_000 });
    expect(JSON.stringify(state.bodies["PUT /api/usage/limits"])).not.toContain("ceiling");
  });

  it("shows read-only note when caller lacks usage:view", async () => {
    const state = brain({ limits: () => Response.json(withoutRows) });
    renderAt("/admin/workspace");
    await loaded();
    expect(await screen.findByText("Viewing and editing raw monthly limits requires usage:view.")).toBeTruthy();
    expect(screen.getByText("US$100.00")).toBeTruthy();
    expect(screen.queryByLabelText("Workspace limit")).toBeNull();
    expect(screen.queryByLabelText("Default per-person limit")).toBeNull();
    expect(screen.queryByRole("button", { name: /limit$/ })).toBeNull();
    expect(state.log).not.toContain("PUT /api/usage/limits");
  });
});
