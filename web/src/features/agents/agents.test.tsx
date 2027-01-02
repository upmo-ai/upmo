import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { createBrainApi } from "../../app/brain-api";
import { AppProviders } from "../../theme";
import { createStubApi } from "../../test/stub-api";

/** The sample app on the test stub. */
function renderAgents(path = "/agents") {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={createStubApi()} />
    </AppProviders>,
  );
  return history;
}

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

/** The text shows in the shell's messages (.upmo-toaster). */
async function toastSays(text: string) {
  await waitFor(() => expect(within(toaster()).getByText(text)).toBeTruthy());
}

/** The page on the brain client, for a test whose fetch is a brain. */
function renderLive(path = "/agents") {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={createBrainApi()} />
    </AppProviders>,
  );
  return history;
}

type Row = {
  id: string;
  name: string;
  description: string;
  prompt_overlay: string;
  route: string;
  model_provider: string;
  model_id: string;
  enabled: boolean;
  usable: boolean;
  visibility: "private" | "team" | "everyone";
  team_ids: string[];
  team_names: string[];
  can_use: boolean;
  can_manage: boolean;
  plan_approval?: string;
  tool_classes?: string[];
  connector_ids?: string[];
  knowledge_folder_ids?: string[];
  check_criteria?: unknown[];
};

const mine: Row = {
  id: "a1",
  name: "Writer",
  description: "Drafts and edits",
  prompt_overlay: "Write plainly.",
  route: "fast",
  model_provider: "OpenAI",
  model_id: "gpt-x",
  enabled: true,
  usable: true,
  visibility: "private",
  team_ids: [],
  team_names: [],
  can_use: true,
  can_manage: true,
};
const house: Row = {
  id: "g1",
  name: "House style",
  description: "The workspace way",
  prompt_overlay: "Follow the house style.",
  route: "",
  model_provider: "",
  model_id: "",
  enabled: true,
  usable: true,
  visibility: "everyone",
  team_ids: [],
  team_names: [],
  can_use: true,
  can_manage: false,
};
const managed: Row = { ...house, id: "g2", name: "Managed", can_manage: true };

type Call = { method: string; path: string; body: Record<string, unknown> | undefined };

/**
 * A brain that keeps agents in memory and answers the agent routes the way
 * the real ones do, with every request recorded. A refusal is a status with
 * {"error": ...}. Without routes, GET /api/gateway/routes is a 404, a failed GET.
 */
function brain(rows: Row[], refuse?: (call: Call) => Response | undefined, routes?: unknown[]) {
  const agents = [...rows];
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input);
      const method = init?.method ?? "GET";
      const body = typeof init?.body === "string" ? (JSON.parse(init.body) as Record<string, unknown>) : undefined;
      calls.push({ method, path, body });
      const refused = refuse?.({ method, path, body });
      if (refused) return refused;
      if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
      if (path === "/api/tasks") return Response.json([]);
      if (path === "/api/providers/sharing") return Response.json({ can_share: false });
      if (path === "/api/shares/teams") return Response.json([]);
      if (path === "/api/gateway/routes" && method === "GET" && routes) return Response.json(routes);
      if (path === "/api/providers") {
        return Response.json([
          {
            id: "p1",
            provider: "OpenAI",
            name: "My OpenAI",
            adapter: "openai_compat",
            plan_kind: "metered",
            status: "Connected",
            models: ["gpt-x", "gpt-y"],
            usable: true,
            usable_models: ["gpt-x", "gpt-y"],
            visibility: "private",
            team_ids: [],
            team_names: [],
            can_manage: true,
            can_use: true,
            is_owner: true,
          },
        ]);
      }
      if (path === "/api/agents" && method === "GET") return Response.json(agents);
      if (path === "/api/agents" && method === "POST") {
        const made: Row = {
          id: "new1",
          name: "",
          enabled: true,
          usable: true,
          visibility: "private",
          team_ids: [],
          team_names: [],
          can_use: true,
          can_manage: true,
          description: "",
          prompt_overlay: "",
          route: "",
          model_provider: "",
          model_id: "",
          ...(body as Partial<Row>),
        };
        agents.push(made);
        return Response.json(made, { status: 201 });
      }
      const target = agents.find((row) => path === `/api/agents/${row.id}`);
      if (target && method === "PATCH") {
        Object.assign(target, body);
        return Response.json(target);
      }
      if (target && method === "DELETE") {
        agents.splice(agents.indexOf(target), 1);
        return new Response(null, { status: 204 });
      }
      return shellRead(path) ?? new Response(null, { status: 404 });
    }),
  );
  return calls;
}

function click(element: HTMLElement) {
  fireEvent.click(element);
}

describe("agents page", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("lists own agents first and marks a workspace agent as shared and read only", async () => {
    brain([mine, house]);
    renderLive();

    expect(await screen.findByRole("heading", { level: 1, name: "Agents" })).toBeTruthy();
    const own = await screen.findByTestId("agent-card-a1");
    expect(within(own).getByText("Writer")).toBeTruthy();
    expect(within(own).getByText("Route: fast")).toBeTruthy();
    expect(within(own).getByText("Model: OpenAI / gpt-x")).toBeTruthy();
    expect(within(own).getByRole("button", { name: "Edit Writer" })).toBeTruthy();
    expect(within(own).getByRole("button", { name: "Delete Writer" })).toBeTruthy();
    expect(within(own).queryByText("Shared")).toBeNull();

    const shared = screen.getByTestId("agent-card-g1");
    expect(within(shared).getByText("Workspace")).toBeTruthy();
    expect(within(shared).getByText("Shared with the whole workspace. Read only.")).toBeTruthy();
    expect(within(shared).queryByRole("button", { name: /Edit|Delete/ })).toBeNull();
    const cards = screen.getAllByTestId(/^agent-card-/).map((card) => card.getAttribute("data-testid"));
    expect(cards).toEqual(["agent-card-a1", "agent-card-g1"]);
  });

  it("offers edit and delete on a workspace agent only when the brain says the person may change it", async () => {
    brain([managed]);
    renderLive();

    const card = await screen.findByTestId("agent-card-g2");
    expect(within(card).getByText("Workspace")).toBeTruthy();
    expect(within(card).getByRole("button", { name: "Edit Managed" })).toBeTruthy();
    expect(within(card).queryByText(/Read only/)).toBeNull();
  });

  it("creates an agent with its instructions, route and a model from the person's accounts", async () => {
    const calls = brain([house]);
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("button", { name: "Create agent" }).hasAttribute("disabled")).toBe(true);
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "  Research  " } });
    fireEvent.change(within(dialog).getByLabelText(/^Instructions/), { target: { value: "Answer as a researcher." } });
    fireEvent.change(await within(dialog).findByRole("textbox", { name: "Route" }), { target: { value: "deep" } });
    const listbox = await waitFor(() => screen.getByRole("listbox", { name: "Model", hidden: true }));
    await waitFor(() => within(listbox).getByRole("option", { name: "gpt-y", hidden: true }));
    click(within(listbox).getByRole("option", { name: "gpt-y", hidden: true }));
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "POST")).toBe(true));
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({
      name: "Research",
      description: "",
      prompt_overlay: "Answer as a researcher.",
      route: "deep",
      model_provider: "OpenAI",
      model_id: "gpt-y",
      enabled: true,
    });
    expect(await screen.findByTestId("agent-card-new1")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await toastSays("Agent saved.");
  });

  it("shows the brain's plain sentence when a name is taken and keeps the dialog open", async () => {
    brain([mine], (call) =>
      call.method === "POST"
        ? Response.json({ error: "An agent with that name already exists." }, { status: 409 })
        : undefined,
    );
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "writer" } });
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    expect((await within(dialog).findByRole("alert")).textContent).toBe("An agent with that name already exists.");
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(within(toaster()).queryByText("Agent saved.")).toBeNull();
  });

  it("edits an agent by sending only the fields that changed", async () => {
    const calls = brain([mine]);
    renderLive();

    click(await screen.findByRole("button", { name: "Edit Writer" }));
    const dialog = await screen.findByRole("dialog");
    expect((within(dialog).getByLabelText(/^Name/) as HTMLInputElement).value).toBe("Writer");
    fireEvent.change(await within(dialog).findByRole("textbox", { name: "Route" }), { target: { value: "" } });
    fireEvent.click(within(dialog).getByLabelText("Available to pick"));
    click(within(dialog).getByRole("button", { name: "Save agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "PATCH")).toBe(true));
    const patch = calls.find((c) => c.method === "PATCH");
    expect(patch?.path).toBe("/api/agents/a1");
    expect(patch?.body).toEqual({ route: "", enabled: false });
    expect(await screen.findByText("Off")).toBeTruthy();
  });

  it("deletes an agent after a confirmation", async () => {
    const calls = brain([mine]);
    renderLive();

    click(await screen.findByRole("button", { name: "Delete Writer" }));
    expect(calls.some((c) => c.method === "DELETE")).toBe(false);
    click(await screen.findByRole("button", { name: "Delete agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
    expect(calls.find((c) => c.method === "DELETE")?.path).toBe("/api/agents/a1");
    await waitFor(() => expect(screen.queryByTestId("agent-card-a1")).toBeNull());
    await toastSays("Agent deleted.");
  });

  it("filters the list by what the person types", async () => {
    brain([mine, house]);
    renderLive();

    await screen.findByTestId("agent-card-a1");
    fireEvent.change(screen.getByLabelText("Search agents"), { target: { value: "house" } });
    expect(screen.queryByTestId("agent-card-a1")).toBeNull();
    expect(screen.getByTestId("agent-card-g1")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Search agents"), { target: { value: "zzz" } });
    expect(screen.getByText(/No agents found matching/)).toBeTruthy();
  });

  it("invites the first agent when there are none", async () => {
    brain([]);
    renderLive();
    expect(await screen.findByRole("heading", { name: "Add an agent" })).toBeTruthy();
    expect(
      screen.getByText("An agent is a saved profile you pick for chat and tasks: instructions, route, model, tools, and checks."),
    ).toBeTruthy();
    expect(screen.getByText("Give a way of working a name, then pick it when you start a chat or a task.")).toBeTruthy();
  });

  it("omits the sharing choice when the brain says the person may not share", async () => {
    brain([managed]);
    renderLive();
    click(await screen.findByRole("button", { name: "Edit Managed" }));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(within(dialog).queryByText("Who can use this agent")).toBeNull());
  });

  it("hides the sharing choice unless the brain says the person may share", async () => {
    const calls: Call[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        const method = init?.method ?? "GET";
        calls.push({ method, path, body: undefined });
        if (path === "/api/providers/sharing") return Response.json({ can_share: true });
        if (path === "/api/shares/teams") return Response.json([{ id: "t1", name: "Finance" }]);
        if (path === "/api/session") return Response.json({ user_id: "ada", sign_in_method: "password", has_password: true });
        if (path === "/api/tasks") return Response.json([]);
        if (path === "/api/providers") return Response.json([]);
        if (path === "/api/agents") return Response.json([]);
        return shellRead(String(input)) ?? new Response(null, { status: 404 });
      }),
    );
    renderLive();
    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(within(dialog).getByText("Who can use this agent")).toBeTruthy());
    expect(calls.some((c) => c.path === "/api/providers/sharing")).toBe(true);
  });

  it("says plainly when the list could not be loaded, never with the server's own words", async () => {
    brain([], (call) =>
      call.path === "/api/agents" ? Response.json({ error: "pq: relation secret" }, { status: 500 }) : undefined,
    );
    renderLive();
    expect(await screen.findByText("Agents could not be loaded")).toBeTruthy();
    expect(screen.getByText("Something went wrong. Try again.")).toBeTruthy();
    expect(screen.queryByText(/secret/)).toBeNull();
  });
});

/** A route as GET /api/gateway/routes sends it: a usable chat route unless told otherwise. */
function route(name: string, over: Record<string, unknown> = {}) {
  return {
    id: `r-${name}`,
    name,
    capability: "chat",
    decision: "",
    usable: true,
    can_use: true,
    hops: [],
    installed: false,
    visibility: "everyone",
    team_ids: [],
    team_names: [],
    can_manage: false,
    is_owner: false,
    ...over,
  };
}

const routesDown = (call: Call) =>
  call.path === "/api/gateway/routes" ? Response.json({ error: "down" }, { status: 500 }) : undefined;

/** The Route select once the routes have loaded: it is disabled while they load. */
async function routeSelect(dialog: HTMLElement) {
  const select = (await within(dialog).findByRole("combobox", { name: "Route" })) as HTMLInputElement;
  await waitFor(() => expect(select.disabled).toBe(false));
  return select;
}

function routeListbox() {
  return screen.getByRole("listbox", { name: "Route", hidden: true });
}

function routeOptions() {
  return within(routeListbox())
    .getAllByRole("option", { hidden: true })
    .map((option) => option.textContent);
}

describe("UPM-503 the agent route is picked from the person's routes", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-503 offers only the routes the person can use, and sends the one picked", async () => {
    const calls = brain([house], undefined, [route("chat"), route("ops", { can_use: false, usable: false })]);
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    const select = await routeSelect(dialog);
    expect(select.placeholder).toBe("Default route");
    expect(routeOptions()).toEqual(["chat"]);
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Research" } });
    click(within(routeListbox()).getByRole("option", { name: "chat", hidden: true }));
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "POST")).toBe(true));
    expect(calls.find((c) => c.method === "POST")?.body?.route).toBe("chat");
    expect(within(await screen.findByTestId("agent-card-new1")).getByText("Route: chat")).toBeTruthy();
  });

  it("UPM-503 leaves out embed routes and routes that are not usable", async () => {
    brain([house], undefined, [
      route("chat"),
      route("emb", { capability: "embed" }),
      route("dead", { usable: false }),
    ]);
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    await routeSelect(await screen.findByRole("dialog"));
    expect(routeOptions()).toEqual(["chat"]);
  });

  it("UPM-503 sends an empty route when none is picked", async () => {
    const calls = brain([house], undefined, [route("chat")]);
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    expect((await routeSelect(dialog)).value).toBe("");
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Plain" } });
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "POST")).toBe(true));
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({
      name: "Plain",
      description: "",
      prompt_overlay: "",
      route: "",
      model_provider: "",
      model_id: "",
      enabled: true,
    });
  });

  it("UPM-503 keeps a route that is no longer offered and does not send it when only the name changes", async () => {
    const calls = brain([{ ...mine, route: "old" }], undefined, [route("chat")]);
    renderLive();

    click(await screen.findByRole("button", { name: "Edit Writer" }));
    const dialog = await screen.findByRole("dialog");
    expect((await routeSelect(dialog)).value).toBe("old (not available)");
    expect(routeOptions()).toEqual(["chat", "old (not available)"]);
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Writer 2" } });
    click(within(dialog).getByRole("button", { name: "Save agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "PATCH")).toBe(true));
    expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ name: "Writer 2" });
    const card = await screen.findByTestId("agent-card-a1");
    await waitFor(() => expect(within(card).getByText("Writer 2")).toBeTruthy());
    expect(within(card).getByText("Route: old")).toBeTruthy();
  });

  it("UPM-503 falls back to typing the route when the routes cannot be loaded", async () => {
    const calls = brain([house], routesDown);
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    const input = await within(dialog).findByRole("textbox", { name: "Route" });
    expect(within(dialog).queryByRole("combobox", { name: "Route" })).toBeNull();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Research" } });
    fireEvent.change(input, { target: { value: "has space" } });
    expect(within(dialog).getByText("The route is not a valid route name.")).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Create agent" }).hasAttribute("disabled")).toBe(true);
    fireEvent.change(input, { target: { value: "deep" } });
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "POST")).toBe(true));
    expect(calls.find((c) => c.method === "POST")?.body?.route).toBe("deep");
  });

  it("UPM-503 reads a routes list the chat page could not load as a failed GET", async () => {
    const calls = brain([house], routesDown);
    const history = renderLive("/chat");
    // Chat reads twice more on a 500, then keeps the failure in the cache.
    await waitFor(() => expect(calls.filter((c) => c.path === "/api/gateway/routes")).toHaveLength(3), { timeout: 3000 });
    act(() => {
      history.push("/agents");
    });

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByRole("textbox", { name: "Route" })).toBeTruthy();
    expect(within(dialog).queryByRole("combobox", { name: "Route" })).toBeNull();
    // The dialog read the failure chat left in the cache; it asked for no routes itself.
    expect(calls.filter((c) => c.path === "/api/gateway/routes")).toHaveLength(3);
  });
});

const folderId = "00000000-0000-0000-0000-000000000001";

/** The connector grants and knowledge folders the person can see. */
const lists = (call: Call): Response | undefined => {
  if (call.path === "/api/connector-grants") {
    return Response.json([{ connector: "github", resource_scope: "all", resource_ids: [], changes: "ask" }]);
  }
  if (call.path === "/api/knowledge/folders") {
    return Response.json([
      { id: folderId, name: "Policies", source_count: 0, updated_at: "2026-12-01T00:00:00Z", can_edit: true },
    ]);
  }
  return undefined;
};

describe("UPM-543 plan approval, tools, connectors, folders and checks", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-543 sends all five fields when an agent is created with them", async () => {
    const calls = brain([house], lists);
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Auditor" } });
    expect(
      within(dialog).getByText(
        "When a task on this agent waits for you to approve its plan. Whatever you choose, a plan always waits if the agent can use a shell or files, the task read untrusted content, its budget is above $2, or the plan changed.",
      ),
    ).toBeTruthy();
    const plan = screen.getByRole("listbox", { name: "Plan approval", hidden: true });
    click(within(plan).getByRole("option", { name: "Always", hidden: true }));
    click(within(dialog).getByRole("checkbox", { name: "shell" }));
    click(within(dialog).getByRole("checkbox", { name: "web" }));
    click(await within(dialog).findByRole("checkbox", { name: "GitHub" }));
    click(await within(dialog).findByRole("checkbox", { name: "Policies" }));
    fireEvent.change(within(dialog).getByLabelText(/^Check criteria/), { target: { value: '[{"rule":"vat"}]' } });
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    await waitFor(() => expect(calls.some((c) => c.method === "POST")).toBe(true));
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({
      name: "Auditor",
      description: "",
      prompt_overlay: "",
      route: "",
      model_provider: "",
      model_id: "",
      enabled: true,
      plan_approval: "always",
      tool_classes: ["shell", "web"],
      connector_ids: ["github"],
      knowledge_folder_ids: [folderId],
      check_criteria: [{ rule: "vat" }],
    });
    expect(calls.some((c) => c.path === "/api/connectors")).toBe(false);
  });

  it("UPM-543 keeps saved ids no list offers and sends only the new name", async () => {
    const saved = "00000000-0000-0000-0000-000000000099";
    const calls = brain([
      { ...mine, connector_ids: ["legacy-conn"], tool_classes: ["custom"], knowledge_folder_ids: [saved] },
    ]);
    renderLive();

    click(await screen.findByRole("button", { name: "Edit Writer" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText("Connectors could not be loaded.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(await within(dialog).findByText("Knowledge folders could not be loaded.", undefined, { timeout: 3000 })).toBeTruthy();
    for (const name of ["custom", "legacy-conn", saved]) {
      expect((within(dialog).getByRole("checkbox", { name }) as HTMLInputElement).checked).toBe(true);
    }

    const criteria = within(dialog).getByLabelText(/^Check criteria/);
    fireEvent.change(criteria, { target: { value: "{bad" } });
    expect(within(dialog).getByText("The check criteria are not valid JSON.")).toBeTruthy();
    expect(within(dialog).getByRole("button", { name: "Save agent" }).hasAttribute("disabled")).toBe(true);
    fireEvent.change(criteria, { target: { value: "[]" } });

    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Writer 2" } });
    click(within(dialog).getByRole("button", { name: "Save agent" }));
    await waitFor(() => expect(calls.some((c) => c.method === "PATCH")).toBe(true));
    expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ name: "Writer 2" });
  });
});

/**
 * The brain asks for a fresh passkey on the agent write (403 "sign in again")
 * and step-up finish refuses the passkey with 401. The browser hands over a
 * passkey without a prompt.
 */
function refusedStepUp(write: string) {
  vi.stubGlobal("PublicKeyCredential", { parseRequestOptionsFromJSON: (value: unknown) => value });
  const { platform, userAgent } = navigator;
  vi.stubGlobal("navigator", {
    platform,
    userAgent,
    credentials: { get: async () => ({ toJSON: () => ({ id: "cred-1" }) }) },
  });
  return (call: Call): Response | undefined => {
    if (call.path === "/api/passkeys/step-up/options") return Response.json({ publicKey: {} });
    if (call.path === "/api/passkeys/step-up/finish") return Response.json({ error: "unauthorized" }, { status: 401 });
    if (call.method === write && call.path.startsWith("/api/agents")) {
      return Response.json({ error: "sign in again" }, { status: 403 });
    }
    return undefined;
  };
}

const notAccepted = "That passkey was not accepted. Use a passkey saved for this account.";

describe("agents page when the step-up passkey is refused", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("says the passkey was not accepted on create", async () => {
    brain([mine], refusedStepUp("POST"));
    renderLive();

    click(await screen.findByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Research" } });
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    expect((await within(dialog).findByRole("alert")).textContent).toBe(notAccepted);
  });

  it("says the passkey was not accepted on edit", async () => {
    brain([mine], refusedStepUp("PATCH"));
    renderLive();

    click(await screen.findByRole("button", { name: "Edit Writer" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(await within(dialog).findByRole("textbox", { name: "Route" }), { target: { value: "" } });
    click(within(dialog).getByRole("button", { name: "Save agent" }));

    expect((await within(dialog).findByRole("alert")).textContent).toBe(notAccepted);
  });

  it("says the passkey was not accepted on delete", async () => {
    brain([mine], refusedStepUp("DELETE"));
    renderLive();

    click(await screen.findByRole("button", { name: "Delete Writer" }));
    click(await screen.findByRole("button", { name: "Delete agent" }));

    expect(await screen.findByText(notAccepted)).toBeTruthy();
    expect(screen.getByTestId("agent-card-a1")).toBeTruthy();
  });
});

describe("agents page without a brain", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => cleanup());

  it("works on the stub: a workspace sample, and an agent made and removed here", async () => {
    renderAgents();

    const sample = await screen.findByTestId("agent-card-agent-research");
    expect(within(sample).getByText("Workspace")).toBeTruthy();
    expect(within(sample).queryByRole("button", { name: /Edit|Delete/ })).toBeNull();

    click(screen.getByRole("button", { name: "New agent" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByRole("checkbox", { name: "GitHub" })).toBeTruthy();
    expect(await within(dialog).findByRole("checkbox", { name: "Product" })).toBeTruthy();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Mine" } });
    click(within(dialog).getByRole("button", { name: "Create agent" }));

    const made = await screen.findByRole("button", { name: "Delete Mine" });
    click(made);
    click(await screen.findByRole("button", { name: "Delete agent" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Delete Mine" })).toBeNull());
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

const memberAgentsOff = "Your workspace has turned off member agents.";

/** Answers the workspace with the member agents switch as given and the sharing read as canShare. */
function switchAnswers(memberAgents: boolean, canShare: boolean) {
  return (call: Call): Response | undefined => {
    if (call.path === "/api/providers/sharing") return Response.json({ can_share: canShare });
    if (call.path === "/api/workspace") {
      return Response.json({
        name: "Northwind",
        logo_url: "",
        time_zone: "UTC",
        locale: "en-US",
        default_route: "",
        default_agent_id: null,
        allow_member_providers: true,
        allow_member_routes: true,
        allow_member_connectors: true,
        allow_member_agents: memberAgents,
        audit_client_details: true,
        sso_required: false,
        updated_at: "2026-12-01T00:00:00Z",
      });
    }
    return undefined;
  };
}

describe("UPM-560 member agents switch", () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-560 5.a says member agents are off and offers no New agent, Edit or Delete", async () => {
    // The brain answers can_manage false on the person's own agent while the switch is off.
    brain([{ ...mine, can_manage: false }, house], switchAnswers(false, false));
    renderLive();

    expect(await screen.findByText(memberAgentsOff)).toBeTruthy();
    const own = await screen.findByTestId("agent-card-a1");
    expect(screen.queryByRole("button", { name: "New agent" })).toBeNull();
    expect(within(own).queryByRole("button", { name: /Edit|Delete/ })).toBeNull();
  });

  it("UPM-560 5.a offers no New agent on the empty page while off", async () => {
    brain([], switchAnswers(false, false));
    renderLive();

    expect(await screen.findByText(memberAgentsOff)).toBeTruthy();
    expect(await screen.findByRole("heading", { name: "Add an agent" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "New agent" })).toBeNull();
  });

  it.each([
    ["off and may manage settings", false, true],
    ["on and may not manage settings", true, false],
  ])("UPM-560 offers New agent with the switch %s", async (_, memberAgents, canShare) => {
    const calls = brain([mine], switchAnswers(memberAgents, canShare));
    renderLive();

    expect(await screen.findByTestId("agent-card-a1")).toBeTruthy();
    await waitFor(() => {
      expect(calls.some((call) => call.path === "/api/providers/sharing")).toBe(true);
      expect(calls.some((call) => call.path === "/api/workspace")).toBe(true);
    });
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByRole("button", { name: "New agent" })).toBeTruthy();
    expect(screen.queryByText(memberAgentsOff)).toBeNull();
  });
});
