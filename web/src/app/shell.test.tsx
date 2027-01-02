import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../App";
import { AppProviders } from "../theme";
import {
  BrainError,
  type ApiClient,
  type ApiToken,
  type AppNotification,
  type CreatedToken,
  type CurrentUser,
  type Member,
  type Passkey,
  type TaskShare,
  type Team,
  useWrite,
} from "./api";
import { ActionMessages } from "./shell";
import { createStubApi } from "../test/stub-api";
import { createBrainApi } from "./brain-api";
import { isSigningOut } from "../features/knowledge/clip";

const sidebarRoutes = [
  ["/", "Home", "Home"],
  ["/chat", "Chat", "Chat"],
  ["/tasks", "Tasks", "Tasks"],
  ["/automations", "Automations", "Automations"],
  ["/agents", "Agents", "Agents"],
  ["/knowledge", "Knowledge", "Knowledge"],
  ["/usage", "Usage", "Usage"],
  ["/settings/providers", "Providers", "Providers"],
  ["/connectors", "Connectors", "Connectors"],
  ["/admin/members", "Members", "Members"],
  ["/admin/teams", "Teams", "Teams"],
  ["/admin/roles", "Roles", "Roles"],
  ["/admin/workspace", "Workspace", "Workspace"],
  ["/admin/audit", "Audit log", "Audit log"],
] as const;

const userSettingsRoutes = [
  ["/security", "Security"],
  ["/personalization", "Personalization"],
  ["/tokens", "API tokens"],
] as const;

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

// With another approval left, focus moves to its button instead of the body.
// jsdom reports the popover dropdown as display: none, which makes focus() a
// no-op there, so the check is on which element was asked to take focus.
async function expectFocusOnRowButton(
  dialog: HTMLElement,
  focus: { mock: { contexts: unknown[] } },
  title: string,
) {
  await waitFor(() => {
    const row = within(dialog)
      .getAllByRole("listitem", { hidden: true })
      .find((item) => item.textContent?.includes(title));
    if (!row) throw new Error(`no row for ${title}`);
    expect(focus.mock.contexts.at(-1)).toBe(within(row).getByRole("button", { hidden: true }));
  });
}

// Presses the one button of the row with this title, as a keyboard user would.
function pressRowButton(dialog: HTMLElement, title: string) {
  const row = within(dialog)
    .getAllByRole("listitem", { hidden: true })
    .find((item) => item.textContent?.includes(title));
  if (!row) throw new Error(`no row for ${title}`);
  const button = within(row).getByRole("button", { hidden: true });
  act(() => {
    button.focus();
    button.click();
  });
}

// The bell's live region holds the empty-state line for a moment after the
// last approval.
function announced() {
  return document.querySelector(".shell-bell [role='status']")?.textContent ?? "";
}

// The sample data with its plan approval turned into an ask, which the bell
// approves in place. A plan or a review hold only sends the owner to its task.
function askApi(): ApiClient {
  const stub = createStubApi();
  return {
    ...stub,
    approvals: {
      ...stub.approvals,
      async list() {
        return (await stub.approvals.list()).map((item) => ({ ...item, reason: "ask" }));
      },
    },
  };
}

function sidebar() {
  return screen.getByRole("navigation", { name: "Main" });
}

// The sample data holds a pending approval and a proposal, which Home lists
// before any setup prompt; these empty both.
function emptyFeed(stub: ApiClient): Pick<ApiClient, "approvals" | "listNotifications"> {
  return { approvals: { ...stub.approvals, list: async () => [] }, listNotifications: async () => [] };
}

function rail() {
  const element = document.querySelector<HTMLElement>(".upmo-app-frame__rail");
  if (!element) throw new Error("the rail is not rendered");
  return element;
}

function setWidth(width: number) {
  Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: width });
}

function linkLabels(container: HTMLElement) {
  return within(container)
    .getAllByRole("link")
    .map((link) => link.textContent?.trim());
}

const signedOut: CurrentUser = {
  memberId: "sam",
  view: "admin",
  signIn: null,
  passwordSet: false,
  offerDismissed: false,
};

function identityStub(): Pick<ApiClient, "session" | "me" | "passkeys" | "password" | "members" | "shares" | "tokens" | "connectors" | "providers" | "agents" | "knowledge" | "createTask" | "failTask" | "fundTask" | "endTask" | "resumeTask" | "acceptFinding" | "defaultAgentId" | "workspaceName" | "postTaskMessage" | "gateway" | "models"> {
  const passkey: Passkey = { id: "pk", name: "Passkey", added: "", lastUsed: "" };
  const member: Member = { id: "m", name: "Member", email: "member@aster.example", role: "member", teams: [] };
  const share: TaskShare = { visibility: "private", members: [] };
  const token: ApiToken = {
    id: "token",
    name: "Token",
    hint: "upmo_pat_stub",
    scopes: [],
    created: "",
    lastUsed: null,
    expires: "",
  };
  return {
    async createTask() {
      throw new Error("not used");
    },
    async failTask() {
      throw new Error("not used");
    },
    async fundTask() {
      throw new Error("not used");
    },
    async endTask() {
      throw new Error("not used");
    },
    async resumeTask() {
      throw new Error("not used");
    },
    async acceptFinding() {
      throw new Error("not used");
    },
    async defaultAgentId() {
      return null;
    },
    async workspaceName() {
      return "Kodeeo Limited";
    },
    async postTaskMessage() {
      throw new Error("not used");
    },
    session: {
      async get() {
        return signedOut;
      },
    },
    me: {
      async current() {
        return signedOut;
      },
      async signIn(method) {
        return { ...signedOut, signIn: method };
      },
      async dismissPasskeyOffer() {},
      async viewAs(role) {
        return { ...signedOut, view: role, memberId: "lee" };
      },
      async uploadAvatar() {
        return { avatar_url: "/api/users/sam/avatar?v=stub" };
      },
      async removeAvatar() {},
    },
    passkeys: {
      async list() {
        return [];
      },
      async add(name) {
        return { ...passkey, name };
      },
      async rename(id, name) {
        return { ...passkey, id, name };
      },
      async remove() {},
    },
    password: {
      async set() {},
      async change() {},
      async remove() {},
    },
    members: {
      async list() {
        return [];
      },
      async invite(input) {
        return { ...member, email: input.email, role: input.role };
      },
      async setRole(id, role) {
        return { ...member, id, role };
      },
      async remove() {},
    },
    shares: {
      async teams() {
        return [] as Team[];
      },
      async get() {
        return share;
      },
      async put() {
        return share;
      },
    },
    tokens: {
      async list() {
        return [];
      },
      async create(input): Promise<CreatedToken> {
        return {
          token: { ...token, name: input.name, scopes: input.scopes },
          secret: "upmo_pat_secret",
        };
      },
      async revoke() {},
    },
    connectors: {
      rules: {
        async get() {
          return { read: "allow", change: "ask", delete: "ask" };
        },
        async put() {
          return { read: "allow", change: "ask", delete: "ask" };
        },
      },
      async list() {
        return [];
      },
      async put(grant) {
        return grant;
      },
      async remove() {},
      async test() {
        return { ok: true, latency_ms: 50 };
      },
    },
    providers: {
      ...createStubApi().providers,
      async list() {
        return [];
      },
      async add(input) {
        return {
          id: "prov",
          provider: input.provider,
          name: input.name,
          adapter: input.adapter,
          plan_kind: input.plan_kind,
          status: "Connected",
          models: input.models,
          usable: true,
          usable_models: input.models,
          visibility: "private",
          team_ids: [],
          team_names: [],
          can_manage: true,
          can_use: true,
          is_owner: true,
        };
      },
      async update(id, input) {
        return {
          id,
          provider: "openai",
          name: input.name ?? "OpenAI",
          adapter: "openai",
          plan_kind: input.plan_kind ?? "metered",
          status: "Connected",
          models: input.models ?? [],
          usable: true,
          usable_models: input.models ?? [],
          visibility: "private",
          team_ids: [],
          team_names: [],
          can_manage: true,
          can_use: true,
          is_owner: true,
        };
      },
      async remove() {},
      async test() {
        return { ok: true, latency_ms: 50 };
      },
    },
    knowledge: createStubApi().knowledge,
    agents: createStubApi().agents,
    gateway: {
      ...createStubApi().gateway,
      async routes() {
        return [];
      },
    },
    models: createStubApi().models,
  };
}

describe("app shell", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    setWidth(1024);
  });

  it("shows a forward path on the home empty state", async () => {
    const stub = createStubApi();
    renderAt("/", {
      ...stub,
      ...emptyFeed(stub),
      async listTasks() {
        return [];
      },
    });
    expect(await screen.findByRole("heading", { level: 3, name: "Your first task" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Create task" }).getAttribute("href")).toBe("/tasks");
    expect(screen.getAllByRole("link")[0]?.textContent).toBe("Skip to content");
    const target = screen.getByRole("link", { name: "Skip to content" }).getAttribute("href")?.slice(1);
    expect(target).toBeTruthy();
    expect(target).not.toBe("content");
    expect(document.getElementById(target ?? "")).toBe(screen.getByRole("main"));
    const empty = document.querySelector(".upmo-empty-state--first-run") as HTMLElement | null;
    expect(empty).not.toBeNull();
    expect(within(empty as HTMLElement).getByRole("heading", { level: 3, name: "Your first task" })).toBeTruthy();
    expect(within(empty as HTMLElement).getByRole("link", { name: "Create task" })).toBeTruthy();
  });

  it("asks for a provider first on home when none is connected", async () => {
    const stub = createStubApi();
    renderAt("/", {
      ...stub,
      ...emptyFeed(stub),
      providers: {
        ...stub.providers,
        async list() {
          return [];
        },
      },
      async listTasks() {
        return [];
      },
    });
    expect(await screen.findByRole("heading", { level: 3, name: "Connect a provider" })).toBeTruthy();
    expect(screen.getByRole("link", { name: "Add provider" }).getAttribute("href")).toBe("/settings/providers/new");
    expect(screen.queryByText("Your first task")).toBeNull();
  });

  it.each([
    ["no agents", []],
    ["only unusable agents", [{ usable: false }, { enabled: false }, { can_use: false }]],
  ] as const)("UPM-534 asks for an agent on home with a provider and %s", async (_name, changes) => {
    const stub = createStubApi();
    const [first] = await stub.agents.list();
    renderAt("/", {
      ...stub,
      ...emptyFeed(stub),
      agents: { ...stub.agents, list: async () => changes.map((change) => ({ ...first!, ...change })) },
      async listTasks() {
        return [];
      },
    });
    expect(await screen.findByRole("heading", { level: 3, name: "Add an agent" })).toBeTruthy();
    expect(screen.getByText("Upmo needs an agent before it can run tasks. Add one first.")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Add an agent" }).getAttribute("href")).toBe("/agents");
    expect(screen.queryByText("Your first task")).toBeNull();
    expect(screen.queryByText("Connect a provider")).toBeNull();
  });

  it("sends a person with tasks to them instead of the first-task prompt", async () => {
    renderAt("/");
    const underway = await screen.findByRole("region", { name: "Underway" });
    expect(within(underway).getByText("Mail triage")).toBeTruthy();
    expect(within(screen.getByRole("region", { name: "Recent" })).getByText("Weekly close")).toBeTruthy();
    expect(screen.getByRole("link", { name: "All tasks" }).getAttribute("href")).toBe("/tasks");
    expect(screen.queryByText("Your first task")).toBeNull();
  });

  it.each(["providers", "tasks", "agents"])("shows an alert on home when the %s fail to load", async (failing) => {
    const stub = createStubApi();
    renderAt("/", {
      ...stub,
      ...emptyFeed(stub),
      agents: {
        ...stub.agents,
        async list() {
          if (failing === "agents") throw new BrainError(503, "unavailable");
          return stub.agents.list();
        },
      },
      providers: {
        ...stub.providers,
        async list() {
          if (failing === "providers") throw new BrainError(503, "unavailable");
          return stub.providers.list();
        },
      },
      async listTasks() {
        if (failing === "tasks") throw new BrainError(503, "unavailable");
        return [];
      },
    });
    const title = await screen.findByText("Home could not be loaded");
    expect(title.closest('[role="alert"]')?.textContent).toBe("Home could not be loadedReload the page to try again.");
    expect(screen.queryByText("Your first task")).toBeNull();
  });

  it("opens navigation from the command launcher", async () => {
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "k", metaKey: true, bubbles: true }));
    });
    const dialog = await screen.findByRole("dialog", { name: "Go to" });
    expect(within(dialog).getByRole("link", { name: "Tasks" }).getAttribute("href")).toBe("/tasks");
  });

  it("UPM-540 moves through the launcher options by keyboard as a combobox", async () => {
    const scroll = vi.spyOn(Element.prototype, "scrollIntoView");
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "k", metaKey: true, bubbles: true }));
    });
    const dialog = await screen.findByRole("dialog", { name: "Go to" });
    const search = within(dialog).getByRole("combobox", { name: "Search or jump to" });
    const list = within(dialog).getByRole("listbox");
    expect(search.getAttribute("aria-expanded")).toBe("true");
    expect(search.getAttribute("aria-controls")).toBe(list.id);
    const options = within(list).getAllByRole("option");
    expect(new Set(options.map((option) => option.id)).size).toBe(options.length);
    expect(search.getAttribute("aria-activedescendant")).toBe(options[0].id);

    fireEvent.keyDown(search, { key: "ArrowDown" });
    expect(search.getAttribute("aria-activedescendant")).toBe(options[1].id);
    expect(options[1].getAttribute("aria-selected")).toBe("true");
    expect(options[0].getAttribute("aria-selected")).toBe("false");
    expect(options[1].textContent).toContain("Chat");
    expect(scroll).toHaveBeenLastCalledWith({ block: "nearest" });
    expect(scroll.mock.contexts.at(-1)).toBe(options[1]);

    fireEvent.keyDown(search, { key: "ArrowUp" });
    fireEvent.keyDown(search, { key: "ArrowUp" });
    expect(search.getAttribute("aria-activedescendant")).toBe(options.at(-1)?.id);
    expect(scroll.mock.contexts.at(-1)).toBe(options.at(-1));
    scroll.mockRestore();
  });

  it("UPM-503 reaches Models and routes from the command launcher", async () => {
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "k", metaKey: true, bubbles: true }));
    });
    const dialog = await screen.findByRole("dialog", { name: "Go to" });
    const search = within(dialog).getByRole("combobox", { name: "Search or jump to" });
    fireEvent.change(search, { target: { value: "models" } });
    const links = within(dialog).getAllByRole("link");
    expect(links.map((link) => [link.textContent, link.getAttribute("href")])).toEqual([
      ["Models and routesGo to", "/settings/models"],
    ]);
    fireEvent.keyDown(search, { key: "Enter" });
    expect(await screen.findByRole("heading", { level: 1, name: "Models and routes" })).toBeTruthy();
  });

  it("UPM-503 offers no Add automation button on the empty Automations page", async () => {
    renderAt("/automations");
    expect(await screen.findByRole("heading", { level: 3, name: "Run tasks on a schedule" })).toBeTruthy();
    expect(screen.getByText("A daily digest, a weekly review, a check every hour.")).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Add automation" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add automation" })).toBeNull();
    expect(screen.getByText("Not available yet")).toBeTruthy();
    const main = screen.getByRole("main");
    expect(within(main).queryAllByRole("link").filter((link) => link.getAttribute("href") === "/automations")).toEqual([]);
  });

  it("lists the primary items, the Workspace section and a closed Management group", async () => {
    vi.stubEnv("VITE_VERSION", "");
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    expect(linkLabels(sidebar())).toEqual([
      "Home",
      "Chat",
      "Tasks",
      "Automations",
      "Agents",
      "Knowledge",
      "Usage",
      "Providers",
      "Connectors",
      "Models and routes",
    ]);
    const workspace = within(sidebar()).getByRole("group", { name: "Workspace" });
    expect(linkLabels(workspace)).toEqual(["Providers", "Connectors", "Models and routes"]);
    const management = within(sidebar()).getByRole("button", { name: "Management" });
    expect(management.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("link", { name: "Members" })).toBeNull();
    expect(screen.getByText("Kodeeo Limited")).toBeTruthy();
    expect(screen.queryByRole("menu", { name: "Workspaces" })).toBeNull();
    expect(screen.getByTestId("theme-switch")).toBeTruthy();
    expect(screen.getByText("dev")).toBeTruthy();
  });

  it("renders a trimmed VITE_VERSION in the sidebar footer", async () => {
    vi.stubEnv("VITE_VERSION", "  v0.1.0  ");
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    expect(screen.getByText("v0.1.0").textContent).toBe("v0.1.0");
  });

  it("opens the Management group under /admin and from its button", async () => {
    renderAt("/admin/teams");
    await screen.findByRole("heading", { level: 1, name: "Teams" });
    const management = within(sidebar()).getByRole("button", { name: "Management" });
    expect(management.getAttribute("aria-expanded")).toBe("true");
    expect(linkLabels(sidebar()).slice(-5)).toEqual(["Members", "Teams", "Roles", "Workspace", "Audit log"]);

    cleanup();
    renderAt("/tasks");
    await screen.findByRole("heading", { level: 1, name: "Tasks" });
    const closed = within(sidebar()).getByRole("button", { name: "Management" });
    expect(closed.getAttribute("aria-expanded")).toBe("false");
    act(() => {
      closed.click();
    });
    await waitFor(() => {
      expect(closed.getAttribute("aria-expanded")).toBe("true");
      expect(linkLabels(sidebar()).slice(-5)).toEqual(["Members", "Teams", "Roles", "Workspace", "Audit log"]);
    });
  });

  it("names the brand link and sends it home", async () => {
    renderAt("/tasks");
    await screen.findByRole("heading", { level: 1, name: "Tasks" });
    const brand = screen.getByRole("link", { name: "Upmo" });
    expect(brand.getAttribute("href")).toBe("/");
    expect(brand.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
    expect(within(brand).queryByRole("img")).toBeNull();
  });

  it("exposes one Main navigation landmark", async () => {
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    const landmarks = screen.getAllByRole("navigation");
    expect(landmarks.map((landmark) => landmark.getAttribute("aria-label"))).toEqual(["Main"]);
    expect(screen.getAllByRole("banner")).toHaveLength(1);
    expect(screen.getAllByRole("main")).toHaveLength(1);
  });

  it("collapses to the rail with the toggle button and the keyboard shortcut", async () => {
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    const header = screen.getByRole("banner");
    expect(rail().getAttribute("data-rail")).toBeNull();

    act(() => {
      within(header).getByRole("button", { name: "Collapse navigation" }).click();
    });
    expect(rail().getAttribute("data-rail")).toBe("true");
    expect(within(header).getByRole("button", { name: "Expand navigation" })).toBeTruthy();
    expect(screen.queryByText("Kodeeo Limited")).toBeNull();
    expect(screen.getByRole("button", { name: "Toggle color scheme" })).toBeTruthy();
    expect(screen.queryByTestId("theme-switch")).toBeNull();
    expect(screen.getByRole("link", { name: "Home" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Management" })).toBeTruthy();
    expect(screen.getByRole("button", { name: /^User account:/ })).toBeTruthy();

    act(() => {
      within(header).getByRole("button", { name: "Expand navigation" }).click();
    });
    expect(rail().getAttribute("data-rail")).toBeNull();

    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "b", metaKey: true }));
    });
    expect(rail().getAttribute("data-rail")).toBe("true");
    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "B", ctrlKey: true }));
    });
    expect(rail().getAttribute("data-rail")).toBeNull();
    expect(within(header).getByRole("button", { name: "Collapse navigation" })).toBeTruthy();
  });

  it("shows the icon rail between sm and md and opens the full navigation in a drawer", async () => {
    setWidth(800);
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    expect(rail().getAttribute("data-rail")).toBe("true");
    expect(screen.queryByRole("button", { name: "Collapse navigation" })).toBeNull();
    const toggle = screen.getByRole("button", { name: "Open navigation" });

    act(() => {
      toggle.click();
    });
    const drawer = await screen.findByRole("dialog", { name: "Navigation" });
    expect(rail().hasAttribute("inert")).toBe(true);
    expect(within(drawer).getByRole("navigation", { name: "Main" })).toBeTruthy();
    expect(within(drawer).getByText("Kodeeo Limited")).toBeTruthy();
    expect(within(drawer).getByTestId("theme-switch")).toBeTruthy();
    expect(within(drawer).getByRole("button", { name: "Close navigation" })).toBeTruthy();

    act(() => {
      within(drawer).getByRole("link", { name: "Tasks" }).click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Tasks" })).toBeTruthy();
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Navigation" })).toBeNull();
    });
    expect(rail().hasAttribute("inert")).toBe(false);
  });

  it("has no rail on a phone, only the drawer", async () => {
    setWidth(360);
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    expect(document.querySelector(".upmo-app-frame__rail")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();

    act(() => {
      screen.getByRole("button", { name: "Open navigation" }).click();
    });
    const drawer = await screen.findByRole("dialog", { name: "Navigation" });
    expect(screen.getAllByRole("navigation")).toHaveLength(1);
    expect(linkLabels(within(drawer).getByRole("navigation", { name: "Main" }))).toContain("Chat");
  });

  it("closes the drawer when the route changes without a nav click", async () => {
    setWidth(360);
    const history = createMemoryHistory({ initialEntries: ["/"] });
    render(
      <AppProviders>
        <App history={history} client={createStubApi()} />
      </AppProviders>,
    );
    await screen.findByRole("heading", { level: 1, name: "Home" });

    act(() => {
      screen.getByRole("button", { name: "Open navigation" }).click();
    });
    await screen.findByRole("dialog", { name: "Navigation" });

    act(() => {
      history.push("/tasks");
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Tasks" })).toBeTruthy();
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Navigation" })).toBeNull();
    });
  });

  it("UPM-196 toggles the navigation drawer with Ctrl+B below md and leaves the rail state alone", async () => {
    setWidth(800);
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    expect(rail().getAttribute("data-rail")).toBe("true");

    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "b", ctrlKey: true }));
    });
    await screen.findByRole("dialog", { name: "Navigation" });
    expect(screen.getByRole("button", { name: "Open navigation" }).getAttribute("aria-expanded")).toBe("true");
    expect(rail().getAttribute("data-rail")).toBe("true");

    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "b", ctrlKey: true }));
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Navigation" })).toBeNull();
    });
    expect(rail().getAttribute("data-rail")).toBe("true");

    setWidth(1024);
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(rail().getAttribute("data-rail")).toBeNull();
    });
    expect(screen.getByRole("button", { name: "Collapse navigation" })).toBeTruthy();
    expect(screen.getByTestId("theme-switch")).toBeTruthy();

    // From md the same shortcut collapses the rail and opens no drawer.
    act(() => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "b", ctrlKey: true }));
    });
    expect(rail().getAttribute("data-rail")).toBe("true");
    expect(screen.queryByRole("dialog", { name: "Navigation" })).toBeNull();
  });

  it("UPM-196 does not bring the drawer back when the viewport widens and narrows again", async () => {
    setWidth(800);
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    act(() => {
      screen.getByRole("button", { name: "Open navigation" }).click();
    });
    await screen.findByRole("dialog", { name: "Navigation" });

    setWidth(1024);
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Navigation" })).toBeNull();
    });
    expect(rail().hasAttribute("inert")).toBe(false);

    setWidth(800);
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Open navigation" })).toBeTruthy();
    });
    expect(screen.queryByRole("dialog", { name: "Navigation" })).toBeNull();
    expect(screen.getByRole("button", { name: "Open navigation" }).getAttribute("aria-expanded")).toBe("false");
  });

  it("uses an injected API client", async () => {
    const client: ApiClient = {
      async listTasks() {
        return [
          {
            id: "custom-task",
            title: "Custom task",
            status: "Working",
            phase: "Preparing",
            result: "Custom task is finished.",
            detail: "A custom task.",
          },
        ];
      },
      async getTask() {
        return {
          id: "custom-task",
          title: "Custom task",
          status: "Working",
          phase: "Preparing",
          result: "Custom task is finished.",
          detail: "A custom task.",
        };
      },
      async listNotifications() {
        return [];
      },
      async dismissNotification() {},
      async nextPhase() {
        return {
          id: "custom-task",
          title: "Custom task",
          status: "Working",
          phase: "Planning",
          result: "Custom task is finished.",
          detail: "A custom task.",
        };
      },
      live: false,
      taskEventsStream: false,
      accountStream: false,
      chatStream: false,
      approvals: {
        async list() {
          return [];
        },
        async approve(id) {
          return { id, taskId: id, title: "", action: "", reason: "ask", state: "approved", preview: "", untrustedOrigin: false, calls: [] };
        },
        async deny(id) {
          return { id, taskId: id, title: "", action: "", reason: "ask", state: "denied", preview: "", untrustedOrigin: false, calls: [] };
        },
      },
      ...identityStub(),
      embedding: createStubApi().embedding,
      chats: createStubApi().chats,
      artifacts: createStubApi().artifacts,
      async usage(range) {
        return createStubApi({ emptyUsage: true }).usage(range);
      },
      async usageLimits() {
        return createStubApi().usageLimits();
      },
      async workspaceUsage(range, group) {
        return createStubApi({ emptyUsage: true }).workspaceUsage(range, group);
      },
      workspace: createStubApi().workspace,
      updateWorkspace: createStubApi().updateWorkspace,
      setUsageLimit: createStubApi().setUsageLimit,
      auditEvents: createStubApi().auditEvents,
    };
    renderAt("/tasks", client);
    expect(await screen.findByText("Custom task")).toBeTruthy();
    fireEvent.click(screen.getByRole("link", { name: /Custom task/ }));
    expect(await screen.findByRole("heading", { name: "Custom task", level: 1 })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Fail" })).toBeNull();
  });

  it("UPM-203 lists approvals, questions, proposals and finished tasks in that order, each with its action", async () => {
    renderAt("/", askApi());
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const list = await screen.findByRole("list", { name: "Notifications", hidden: true });
    const items = within(list).getAllByRole("listitem", { hidden: true });
    // Every listed notification is counted as unread, so each one says so.
    expect(items.map((item) => item.textContent)).toEqual([
      "Unread: Approve the digestNeeds your approvalApprove",
      "Unread: Question about the budgetQuestionDismiss",
      "Unread: Archive the filed receiptsProposalDismiss",
      "Unread: Mail triage doneFinishedDismiss",
      "Unread: Weekly close failedFailedDismiss",
    ]);
    // Only an approval is approved. Everything else is dismissed.
    expect(within(items[0]!).queryByRole("button", { name: "Dismiss", hidden: true })).toBeNull();
    for (const item of items.slice(1)) {
      expect(within(item).queryByRole("button", { name: "Approve", hidden: true })).toBeNull();
      expect(within(item).getByRole("button", { name: "Dismiss", hidden: true })).toBeTruthy();
    }
  });

  it("UPM-203 links a notification to its task when it has one", async () => {
    renderAt("/");
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const hrefs = within(dialog)
      .getAllByRole("link", { hidden: true })
      .map((link) => [link.textContent, link.getAttribute("href")]);
    expect(hrefs).toEqual([
      ["Approve the digest", "/tasks/aster-digest"],
      ["Archive the filed receipts", "/tasks/aster-done"],
      ["Mail triage done", "/tasks/aster-mail"],
      ["Weekly close failed", "/tasks/aster-failed"],
    ]);
    // The question has no task, so its title is plain text.
    const question = screen.getByText("Question about the budget");
    expect(question.closest("a")).toBeNull();

    act(() => {
      within(dialog).getByRole("link", { name: "Mail triage done", hidden: true }).click();
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Mail triage" })).toBeTruthy();
  });

  it("UPM-203 dismisses a proposal and drops the unread count", async () => {
    renderAt("/");
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const row = within(dialog)
      .getAllByRole("listitem", { hidden: true })
      .find((item) => item.textContent?.includes("Archive the filed receipts"));
    act(() => {
      within(row!).getByRole("button", { name: "Dismiss", hidden: true }).click();
    });
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    });
    expect(screen.queryByText("Archive the filed receipts")).toBeNull();
    expect(screen.getByText("Question about the budget")).toBeTruthy();
  });

  it("UPM-203 lists a proposal that arrives from the API", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      async listNotifications() {
        return [
          { id: "n-failed", kind: "failed", title: "Close failed" },
          { id: "n-proposal", kind: "proposal", title: "Proposal to rerun" },
          { id: "n-finished", kind: "finished", title: "Digest sent" },
        ];
      },
      approvals: {
        ...stub.approvals,
        async list() {
          return [];
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 3 unread" });
    act(() => {
      bell.click();
    });
    const list = await screen.findByRole("list", { name: "Notifications", hidden: true });
    expect(
      within(list)
        .getAllByRole("listitem", { hidden: true })
        .map((item) => item.textContent),
    ).toEqual([
      "Unread: Proposal to rerunProposalDismiss",
      "Unread: Digest sentFinishedDismiss",
      "Unread: Close failedFailedDismiss",
    ]);
  });

  it("UPM-203 shows the latest 50 and says so when more exist", async () => {
    const stub = createStubApi();
    const asked: Array<number | undefined> = [];
    const all: AppNotification[] = Array.from({ length: 60 }, (_, index) => ({
      id: `n-${index}`,
      kind: "finished",
      title: `Finished ${index}`,
    }));
    const client: ApiClient = {
      ...stub,
      async listNotifications(options) {
        asked.push(options?.limit);
        return all.slice(0, options?.limit);
      },
      approvals: {
        ...stub.approvals,
        async list() {
          return [];
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 50 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const rows = within(dialog).getAllByRole("listitem", { hidden: true });
    expect(rows).toHaveLength(51);
    expect(rows[0]!.textContent).toContain("Finished 0");
    expect(rows[49]!.textContent).toContain("Finished 49");
    expect(within(dialog).queryByText("Finished 50")).toBeNull();
    expect(rows[50]!.textContent).toBe("Showing the latest 50 notifications");
    // One more than is shown is asked for, which is how the bell knows.
    expect(asked[0]).toBe(51);
  });

  it("UPM-203 says the cap leaves approvals out when approvals are listed beside a full page", async () => {
    const stub = createStubApi();
    const all: AppNotification[] = Array.from({ length: 60 }, (_, index) => ({
      id: `n-${index}`,
      kind: "finished",
      title: `Finished ${index}`,
    }));
    const client: ApiClient = {
      ...stub,
      async listNotifications(options) {
        return all.slice(0, options?.limit);
      },
      approvals: {
        ...stub.approvals,
        async list() {
          return [
            { id: "a-1", taskId: "t-1", title: "Approve one", action: "Send", reason: "ask", state: "pending", preview: "", untrustedOrigin: false, calls: [] },
            { id: "a-2", taskId: "t-2", title: "Approve two", action: "Send", reason: "ask", state: "pending", preview: "", untrustedOrigin: false, calls: [] },
          ];
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 52 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const rows = within(dialog).getAllByRole("listitem", { hidden: true });
    // 2 approvals and 50 notifications, then the line. The line must not claim
    // a total of 50 when 52 rows are shown above it.
    expect(rows).toHaveLength(53);
    expect(rows[52]!.textContent).toBe("Showing the latest 50 notifications, besides approvals");
  });

  it("UPM-203 does not show the overflow line at exactly 50", async () => {
    const stub = createStubApi();
    const all: AppNotification[] = Array.from({ length: 50 }, (_, index) => ({
      id: `n-${index}`,
      kind: "finished",
      title: `Finished ${index}`,
    }));
    const client: ApiClient = {
      ...stub,
      async listNotifications(options) {
        return all.slice(0, options?.limit);
      },
      approvals: {
        ...stub.approvals,
        async list() {
          return [];
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 50 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    expect(within(dialog).getAllByRole("listitem", { hidden: true })).toHaveLength(50);
    expect(within(dialog).queryByText(/Showing the latest/)).toBeNull();
  });

  it("removes an approval and drops the unread count", async () => {
    renderAt("/", askApi());
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const [approval] = within(await screen.findByRole("list", { name: "Notifications", hidden: true })).getAllByRole(
      "listitem",
      { hidden: true },
    );
    const approve = within(approval!).getByRole("button", { name: "Approve", hidden: true });
    act(() => {
      approve.click();
    });
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    });
    const remaining = screen
      .getAllByRole("listitem", { hidden: true })
      .map((item) => item.textContent ?? "");
    expect(remaining.some((text) => text.includes("Approve the digest"))).toBe(false);
    expect(remaining.some((text) => text.includes("Question about the budget"))).toBe(true);
  });

  it("shows the empty bell copy", async () => {
    renderAt("/", {
      async listTasks() {
        return [];
      },
      async getTask() {
        throw new Error("task missing");
      },
      async listNotifications() {
        return [];
      },
      async dismissNotification() {},
      async nextPhase() {
        throw new Error("task missing");
      },
      live: false,
      taskEventsStream: false,
      accountStream: false,
      chatStream: false,
      approvals: {
        async list() {
          return [];
        },
        async approve() {
          throw new Error("approval missing");
        },
        async deny() {
          throw new Error("approval missing");
        },
      },
      ...identityStub(),
      embedding: createStubApi().embedding,
      chats: createStubApi().chats,
      artifacts: createStubApi().artifacts,
      async usage(range) {
        return createStubApi({ emptyUsage: true }).usage(range);
      },
      async usageLimits() {
        return createStubApi().usageLimits();
      },
      async workspaceUsage(range, group) {
        return createStubApi({ emptyUsage: true }).workspaceUsage(range, group);
      },
      workspace: createStubApi().workspace,
      updateWorkspace: createStubApi().updateWorkspace,
      setUsageLimit: createStubApi().setUsageLimit,
      auditEvents: createStubApi().auditEvents,
    });
    const bell = await screen.findByRole("button", { name: /^Notifications$/ });
    act(() => {
      bell.click();
    });
    expect(await screen.findByRole("heading", { level: 3, name: "You are up to date" })).toBeTruthy();
    expect(screen.getByText("Approvals, proposals and finished tasks show up here.")).toBeTruthy();
  });

  it("UPM-196 shows a spinner and holds back the empty state while the notifications load", async () => {
    const stub = createStubApi();
    let release: (items: AppNotification[]) => void = () => {};
    const client: ApiClient = {
      ...stub,
      listNotifications: () =>
        new Promise<AppNotification[]>((resolve) => {
          release = resolve;
        }),
      approvals: {
        ...stub.approvals,
        async list() {
          return [];
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: /^Notifications$/ });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    expect(dialog.getAttribute("aria-busy")).toBe("true");
    expect(within(dialog).getByRole("img", { name: "Loading", hidden: true })).toBeTruthy();
    expect(within(dialog).queryByRole("heading", { level: 3, hidden: true })).toBeNull();

    await act(async () => {
      release([]);
    });
    expect(
      await within(dialog).findByRole("heading", { level: 3, name: "You are up to date", hidden: true }),
    ).toBeTruthy();
    expect(dialog.getAttribute("aria-busy")).toBeNull();
    expect(within(dialog).queryByRole("img", { name: "Loading", hidden: true })).toBeNull();
  });

  it("shows a spinner while the approvals load, even once the notifications have", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      async listNotifications() {
        return [];
      },
      approvals: {
        ...stub.approvals,
        list: () => new Promise(() => {}),
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: /^Notifications$/ });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    // Give the notifications time to settle: only the approvals are pending.
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 50));
    });
    expect(dialog.getAttribute("aria-busy")).toBe("true");
    expect(within(dialog).getByRole("img", { name: "Loading", hidden: true })).toBeTruthy();
    expect(within(dialog).queryByRole("heading", { level: 3, hidden: true })).toBeNull();
  });

  it("UPM-196 does not claim the user is up to date when the notifications fail to load", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      async listNotifications() {
        throw new Error("notifications unavailable");
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: /^Notifications$/ });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    await waitFor(() => {
      expect(dialog.getAttribute("aria-busy")).toBeNull();
    });
    expect(within(dialog).queryByRole("heading", { level: 3, hidden: true })).toBeNull();
    expect(within(dialog).queryByRole("img", { name: "Loading", hidden: true })).toBeNull();
    expect(within(dialog).queryByRole("list", { hidden: true })).toBeNull();
  });

  it("shows the empty state, a plain label and no badge after the last row is settled", async () => {
    const stub = createStubApi();
    let notes: AppNotification[] = [{ id: "note-question", kind: "question", title: "Which budget?" }];
    let pending = true;
    const client: ApiClient = {
      ...stub,
      async listNotifications() {
        return notes;
      },
      async dismissNotification(id) {
        notes = notes.filter((item) => item.id !== id);
      },
      approvals: {
        ...stub.approvals,
        async list() {
          return [
            {
              id: "approval-digest",
              taskId: "task-digest",
              title: "Approve the plan",
              action: "Send",
              reason: "ask",
              state: pending ? "pending" : "approved",
              preview: "",
              untrustedOrigin: false,
              calls: [],
            },
          ];
        },
        async approve(id) {
          pending = false;
          return { id, taskId: "task-digest", title: "Approve the plan", action: "Send", reason: "ask", state: "approved", preview: "", untrustedOrigin: false, calls: [] };
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 2 unread" });
    // The badge is hidden from assistive tech, so its text is the count itself.
    expect(bell.textContent).toBe("2");
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });

    for (const [title, action] of [
      ["Approve the plan", "Approve"],
      ["Which budget?", "Dismiss"],
    ] as const) {
      const row = within(dialog)
        .getAllByRole("listitem", { hidden: true })
        .find((item) => item.textContent?.includes(title));
      if (!row) throw new Error(`no row for ${title}`);
      const button = within(row).getByRole("button", { name: action, hidden: true });
      act(() => {
        button.focus();
        button.click();
      });
      await waitFor(() => {
        expect(screen.queryByText(title)).toBeNull();
      });
    }

    // Nothing is left, so the popover closes and the empty state is said
    // through the status line instead.
    await waitFor(() => {
      expect(announced()).toContain("You are up to date");
    });
    const plain = screen.getByRole("button", { name: /^Notifications$/ });
    expect(plain.textContent).toBe("");
    expect(screen.queryByRole("button", { name: /unread/ })).toBeNull();
    expect(screen.queryByRole("list", { name: "Notifications", hidden: true })).toBeNull();
  });

  it("UPM-432 sends a question to its task page instead of approving it", async () => {
    const stub = createStubApi();
    const decided: string[] = [];
    const client: ApiClient = {
      ...stub,
      async listNotifications() {
        return [];
      },
      approvals: {
        async list() {
          return [
            {
              id: "approval-question",
              taskId: "aster-digest",
              title: "Confirm the invoice currency",
              action: "Which currency?",
              reason: "question",
              state: "pending",
              preview: "Which currency?",
              untrustedOrigin: false,
              calls: [],
            },
          ];
        },
        async approve(id) {
          decided.push(`approve ${id}`);
          throw new Error("the bell must not approve a question");
        },
        async deny(id) {
          decided.push(`deny ${id}`);
          throw new Error("the bell must not deny a question");
        },
      },
    };
    const history = createMemoryHistory({ initialEntries: ["/"] });
    render(
      <AppProviders>
        <App history={history} client={client} />
      </AppProviders>,
    );
    const bell = await screen.findByRole("button", { name: "Notifications, 1 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const row = within(dialog)
      .getAllByRole("listitem", { hidden: true })
      .find((item) => item.textContent?.includes("Confirm the invoice currency"));
    if (!row) throw new Error("no row for the question");
    expect(within(row).queryByRole("button", { name: "Approve", hidden: true })).toBeNull();
    act(() => {
      within(row).getByRole("button", { name: "Answer", hidden: true }).click();
    });
    await waitFor(() => expect(history.location.pathname).toBe("/tasks/aster-digest"));
    await screen.findByRole("group", { name: "Which currency?" });
    expect(decided).toEqual([]);
  });

  describe("UPM-542 sends a plan or a review hold to its task page instead of approving it", () => {
    function reviewClient(reason: string, taskId: string) {
      const stub = createStubApi();
      const decided: string[] = [];
      const client: ApiClient = {
        ...stub,
        async listNotifications() {
          return [];
        },
        approvals: {
          async list() {
            return [
              { id: "approval-review", taskId, title: "Check the digest", action: "Send the digest", reason, state: "pending", preview: "", untrustedOrigin: false, calls: [] },
            ];
          },
          async approve(id) {
            decided.push(`approve ${id}`);
            throw new Error("the bell must not approve a review");
          },
          async deny(id) {
            decided.push(`deny ${id}`);
            throw new Error("the bell must not deny a review");
          },
        },
      };
      return { client, decided };
    }

    async function reviewRow() {
      const bell = await screen.findByRole("button", { name: "Notifications, 1 unread" });
      act(() => {
        bell.click();
      });
      const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
      const [row] = within(dialog).getAllByRole("listitem", { hidden: true });
      if (!row) throw new Error("no row for the review");
      expect(within(row).queryByRole("button", { name: "Approve", hidden: true })).toBeNull();
      return within(row).getByRole("button", { name: "Review", hidden: true }) as HTMLButtonElement;
    }

    it.each(["plan", "stalled", "failing", "review_limit", "unknown"])("%s shows Review and opens the task", async (reason) => {
      const { client, decided } = reviewClient(reason, "aster-digest");
      const history = createMemoryHistory({ initialEntries: ["/"] });
      render(
        <AppProviders>
          <App history={history} client={client} />
        </AppProviders>,
      );
      const review = await reviewRow();
      act(() => {
        review.click();
      });
      await waitFor(() => expect(history.location.pathname).toBe("/tasks/aster-digest"));
      await waitFor(() => {
        expect(screen.getByRole("button", { name: "Notifications, 1 unread" }).getAttribute("aria-expanded")).toBe("false");
      });
      expect(decided).toEqual([]);
    });

    it("turns Review off when the approval has no task", async () => {
      const { client, decided } = reviewClient("plan", "");
      const history = createMemoryHistory({ initialEntries: ["/"] });
      render(
        <AppProviders>
          <App history={history} client={client} />
        </AppProviders>,
      );
      const review = await reviewRow();
      expect(review.disabled).toBe(true);
      fireEvent.click(review);
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 50));
      });
      expect(history.location.pathname).toBe("/");
      expect(decided).toEqual([]);
    });
  });

  it("returns focus to the bell and announces the empty state after the last dismissal", async () => {
    const stub = createStubApi();
    let notes: AppNotification[] = [{ id: "note-question", kind: "question", title: "Which budget?" }];
    const client: ApiClient = {
      ...stub,
      async listNotifications() {
        return notes;
      },
      async dismissNotification(id) {
        notes = notes.filter((item) => item.id !== id);
      },
      approvals: {
        ...stub.approvals,
        async list() {
          return [];
        },
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 1 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const dismiss = within(dialog).getByRole("button", { name: "Dismiss", hidden: true });
    act(() => {
      dismiss.focus();
      dismiss.click();
    });

    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByRole("button", { name: /^Notifications$/ }));
    });
    await waitFor(() => {
      expect(announced()).toContain("You are up to date");
    });
    // The line does not linger in the reading order.
    await waitFor(
      () => {
        expect(announced()).toBe("");
      },
      { timeout: 4000 },
    );
  }, 10_000);

  it("UPM-203 keeps focus in the list after each press and returns it to the bell after the last row", async () => {
    renderAt("/", askApi());
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const focus = vi.spyOn(HTMLElement.prototype, "focus");

    // A row in the middle: focus lands on the button that took its place.
    pressRowButton(dialog, "Approve the digest");
    await waitFor(() => {
      expect(screen.queryByText("Approve the digest")).toBeNull();
    });
    await expectFocusOnRowButton(dialog, focus, "Question about the budget");

    // The last row: focus wraps to the first one.
    pressRowButton(dialog, "Weekly close failed");
    await waitFor(() => {
      expect(screen.queryByText("Weekly close failed")).toBeNull();
    });
    await expectFocusOnRowButton(dialog, focus, "Question about the budget");

    for (const title of ["Question about the budget", "Archive the filed receipts", "Mail triage done"]) {
      pressRowButton(dialog, title);
      await waitFor(() => {
        expect(screen.queryByText(title)).toBeNull();
      });
    }

    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByRole("button", { name: /^Notifications$/ }));
    });
    await waitFor(() => {
      expect(announced()).toContain("You are up to date");
    });

    // The popover traps focus while it is open and swallows Tab when nothing
    // inside can take it. With focus back on the bell it must be closed, so Tab
    // and Shift+Tab are left to the browser.
    const settled = screen.getByRole("button", { name: /^Notifications$/ });
    await waitFor(() => {
      expect(settled.getAttribute("aria-expanded")).toBe("false");
    });
    expect(fireEvent.keyDown(settled, { key: "Tab" })).toBe(true);
    expect(fireEvent.keyDown(settled, { key: "Tab", shiftKey: true })).toBe(true);
  });

  it("UPM-203 places focus on a button of the list, not on one elsewhere in the page", async () => {
    // Another control that happens to share the attribute, earlier in the page.
    const stray = document.createElement("button");
    stray.setAttribute("data-notification-action", "");
    document.body.prepend(stray);
    try {
      renderAt("/", askApi());
      const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
      act(() => {
        bell.click();
      });
      const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
      const focus = vi.spyOn(HTMLElement.prototype, "focus");

      pressRowButton(dialog, "Approve the digest");
      await waitFor(() => {
        expect(screen.queryByText("Approve the digest")).toBeNull();
      });
      await expectFocusOnRowButton(dialog, focus, "Question about the budget");
      expect(focus.mock.contexts).not.toContain(stray);
    } finally {
      stray.remove();
    }
  });

  it("UPM-203 keeps the popover open while a row is left", async () => {
    renderAt("/", askApi());
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const [first] = within(dialog).getAllByRole("button", { name: "Approve", hidden: true });
    act(() => {
      first!.focus();
      first!.click();
    });
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Notifications, 4 unread" })).toBeTruthy();
    });
    expect(screen.getByRole("button", { name: "Notifications, 4 unread" }).getAttribute("aria-expanded")).toBe("true");
  });

  it("UPM-203 keeps a row and its button when a dismissal fails", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      async dismissNotification() {
        throw new Error("offline");
      },
    };
    renderAt("/", client);
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    pressRowButton(dialog, "Mail triage done");
    await waitFor(() => {
      const row = within(dialog)
        .getAllByRole("listitem", { hidden: true })
        .find((item) => item.textContent?.includes("Mail triage done"));
      expect(within(row!).getByRole("button", { name: "Dismiss", hidden: true }).hasAttribute("disabled")).toBe(false);
    });
    expect(screen.getByRole("button", { name: "Notifications, 5 unread" })).toBeTruthy();
  });

  it.each(sidebarRoutes)("%s has one h1 %s and current nav %s", async (path, title, navLabel) => {
    renderAt(path);
    const headings = await screen.findAllByRole("heading", { level: 1 });
    expect(headings).toHaveLength(1);
    expect(headings[0]?.textContent).toBe(title);
    const links = within(sidebar()).getAllByRole("link");
    const current = links.filter((link) => link.getAttribute("aria-current") === "page");
    expect(current.map((link) => link.textContent?.trim())).toEqual([navLabel]);
    // data-active drives the selected styling, so it must agree with aria-current.
    const selected = links.filter((link) => link.hasAttribute("data-active"));
    expect(selected.map((link) => link.textContent?.trim())).toEqual([navLabel]);
  });

  it.each(userSettingsRoutes)("%s has one h1 %s", async (path, title) => {
    renderAt(path);
    const headings = await screen.findAllByRole("heading", { level: 1 });
    expect(headings).toHaveLength(1);
    expect(headings[0]?.textContent).toBe(title);
  });

  it("opens user profile menu with Personalization, Security, API tokens, and Log out", async () => {
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    const userCard = screen.getByRole("button", { name: /^User account:/ });
    expect(userCard).toBeTruthy();
    act(() => {
      userCard.click();
    });
    const items = await screen.findAllByRole("menuitem");
    expect(items.map((i) => i.textContent?.trim())).toEqual([
      "Personalization",
      "Security",
      "API tokens",
      "Log out",
    ]);
  });

  function adminClient(): ApiClient {
    const view = "admin";
    const stub = createStubApi();
    return {
      ...stub,
      session: {
        async get() {
          return { ...signedOut, view };
        },
      },
      me: {
        ...stub.me,
        async current() {
          return { ...signedOut, view };
        },
      },
    };
  }

  it("lists a closed Management group for an admin at /", async () => {
    renderAt("/", adminClient());
    await screen.findByRole("heading", { level: 1, name: "Home" });
    const management = within(sidebar()).getByRole("button", { name: "Management" });
    expect(management.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("link", { name: "Members" })).toBeNull();
  });

  it("opens the Management group for an admin at /admin/roles", async () => {
    renderAt("/admin/roles", adminClient());
    await screen.findByRole("heading", { level: 1, name: "Roles" });
    const management = within(sidebar()).getByRole("button", { name: "Management" });
    expect(management.getAttribute("aria-expanded")).toBe("true");
    expect(linkLabels(sidebar())).toEqual(expect.arrayContaining(["Members", "Teams", "Roles"]));
  });

  it.each(["member", "viewer"] as const)("shows Connectors but hides Management from a %s", async (view) => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      session: {
        async get() {
          return { ...signedOut, view };
        },
      },
      me: {
        ...stub.me,
        async current() {
          return { ...signedOut, view };
        },
      },
    };
    renderAt("/", client);
    await screen.findByRole("heading", { level: 1, name: "Home" });
    expect(linkLabels(sidebar())).toContain("Connectors");
    expect(within(sidebar()).queryByText("Management")).toBeNull();
    expect(within(sidebar()).queryByRole("button", { name: "Management" })).toBeNull();
  });

  it("unauthorized 401 sends a signed-in route to /login and does not retry; /login still renders with no session", async () => {
    let sessionFetches = 0;
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      session: {
        async get() {
          sessionFetches += 1;
          throw new BrainError(401, "unauthorized");
        },
      },
      me: {
        ...stub.me,
        async current() {
          sessionFetches += 1;
          throw new BrainError(401, "unauthorized");
        },
      },
    };
    renderAt("/", client);
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
    expect(sessionFetches).toBe(1);

    cleanup();

    renderAt("/login", client);
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
  });

  it("a 403 query error does not redirect a signed-in person", async () => {
    const stub = createStubApi();
    let sessionFetches = 0;
    const client: ApiClient = {
      ...stub,
      session: {
        async get() {
          sessionFetches += 1;
          return { ...signedOut, memberId: "ada" };
        },
      },
      members: {
        ...stub.members,
        async list() {
          throw new BrainError(403, "unauthorized");
        },
      },
    };
    renderAt("/", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^Log in$/ })).toBeNull();
    expect(sessionFetches).toBe(1);
  });

  it("a 401 unauthorized query error redirects a signed-in person", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      session: { async get() { return { ...signedOut, memberId: "ada" }; } },
      members: {
        ...stub.members,
        async list() { throw new BrainError(401, "unauthorized"); },
      },
    };
    renderAt("/", client);
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
  });

  it("a 401 with a different error body does not redirect a signed-in person", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      session: { async get() { return { ...signedOut, memberId: "ada" }; } },
      members: {
        ...stub.members,
        async list() { throw new BrainError(401, "temporarily_unavailable"); },
      },
    };
    renderAt("/", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^Log in$/ })).toBeNull();
  });

  it("sign-out clears the query cache", async () => {
    let sessionCalls = 0;
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      session: {
        async get() {
          sessionCalls += 1;
          return { ...signedOut, signIn: "password" };
        },
      },
      me: {
        ...stub.me,
        async current() {
          sessionCalls += 1;
          return { ...signedOut, signIn: "password" };
        },
      },
    };
    renderAt("/", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    const beforeCalls = sessionCalls;
    act(() => {
      screen.getByRole("button", { name: /^User account:/ }).click();
    });
    const logoutItem = await screen.findByRole("menuitem", { name: "Log out" });
    act(() => {
      logoutItem.click();
    });
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
    expect(beforeCalls).toBeGreaterThan(0);
  });

  it("/api/session is fetched once per shell load", async () => {
    let sessionFetches = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn<(input: RequestInfo | URL) => Promise<Response>>(async (input) => {
        if (String(input).includes("/api/session")) {
          sessionFetches += 1;
          return new Response(
            JSON.stringify({
              user_id: "sam",
              sign_in_method: "password",
              signed_in_at: new Date().toISOString(),
              has_password: true,
            }),
            { status: 200, headers: { "content-type": "application/json" } },
          );
        }
        return new Response("{}", { status: 200 });
      }),
    );

    renderAt("/");
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole("link", { name: "Upmo" }).getAttribute("href")).toBe("/");
    });
    expect(sessionFetches).toBe(1);
  });

  it("redirects legacy paths to where the pages live now", async () => {
    renderAt("/settings");
    expect(await screen.findByRole("heading", { level: 1, name: "Security" })).toBeTruthy();

    cleanup();
    renderAt("/settings/connectors");
    expect(await screen.findByRole("heading", { level: 1, name: "Connectors" })).toBeTruthy();

    cleanup();
    renderAt("/settings/providers");
    expect(await screen.findByRole("heading", { level: 1, name: "Providers" })).toBeTruthy();

    cleanup();
    renderAt("/providers");
    expect(await screen.findByRole("heading", { level: 1, name: "Providers" })).toBeTruthy();

    cleanup();
    renderAt("/providers/new");
    expect(await screen.findByRole("heading", { level: 1, name: "Connect a provider" })).toBeTruthy();

    for (const path of ["/personalisation", "/settings/personalization", "/settings/personalisation"]) {
      cleanup();
      const history = renderAt(path);
      expect(await screen.findByRole("heading", { level: 1, name: "Personalization" })).toBeTruthy();
      expect(history.location.pathname).toBe("/personalization");
    }

    cleanup();
    renderAt("/settings/tokens");
    expect(await screen.findByRole("heading", { level: 1, name: "API tokens" })).toBeTruthy();
  });

  it("UPM-415 renders the user avatar image in the shell card and falls back to initials on error", async () => {
    const base = createStubApi();
    const avatarUrl = "/api/users/sam/avatar?v=01990000-0000-7000-8000-000000000001";
    const client: ApiClient = {
      ...base,
      session: {
        async get() {
          return { ...(await base.session.get()), avatarUrl };
        },
      },
    };
    renderAt("/", client);
    const card = await screen.findByRole("button", { name: /User account: Sam Rivera/ });
    const img = card.querySelector("img.shell-avatar-img") as HTMLImageElement | null;
    expect(img).toBeTruthy();
    expect(img?.getAttribute("src")).toBe(avatarUrl);

    fireEvent.error(img!);
    await waitFor(() => {
      expect(card.querySelector("img.shell-avatar-img")).toBeNull();
    });
    expect(card.querySelector(".shell-avatar")?.textContent).toBe("SR");
  });
});

describe("the live shell", () => {
  type Answer = () => Response | Promise<Response>;

  function row(roleName: string, system: string, id = "ada", name = "Ada Lovelace") {
    return {
      id,
      name,
      email: `${id}@example.com`,
      invited: false,
      teams: [],
      avatar_url: null,
      role: { id: `role-${roleName.toLowerCase()}`, name: roleName, system },
    };
  }

  const members = (roleName: string, system: string): Answer => () => Response.json([row(roleName, system)]);
  const northwind: Answer = () => Response.json({ name: "Northwind", default_agent_id: null });
  const failed: Answer = () => Response.json({ error: "unavailable" }, { status: 500 });

  /** A held answer: the read stays pending until release. */
  function held() {
    let release!: (response: Response) => void;
    const promise = new Promise<Response>((resolve) => {
      release = resolve;
    });
    return { answer: () => promise, release };
  }

  /** A brain for ada, signed in with a passkey so no offer shows. `answers` can be changed while the test runs. */
  // After a confirmed logout every read answers 401 unauthorized until a password sign-in, as the brain does.
  /** The roles the brain lists: owner and admin hold the three admin permissions, Coach teams:manage alone, Keeper roles:manage alone. */
  const roleList: Answer = () =>
    Response.json([
      { id: "role-owner", name: "Owner", system: "owner", permissions: ["members:manage", "teams:manage", "roles:manage", "owners:manage"] },
      { id: "role-admin", name: "Admin", system: "admin", permissions: ["members:manage", "teams:manage", "roles:manage"] },
      { id: "role-member", name: "Member", system: "member", permissions: ["task:view"] },
      { id: "role-viewer", name: "Viewer", system: "viewer", permissions: ["task:view"] },
      { id: "role-auditor", name: "Auditor", system: "", permissions: ["task:view", "audit:view"] },
      { id: "role-coach", name: "Coach", system: "", permissions: ["teams:manage", "task:view"] },
      { id: "role-keeper", name: "Keeper", system: "", permissions: ["roles:manage", "task:view"] },
      { id: "role-steward", name: "Steward", system: "", permissions: ["settings:manage", "task:view"] },
      { id: "role-reader", name: "Reader", system: "", permissions: ["task:view"] },
    ]);

  function brain(answers: { members: Answer; workspace: Answer; roles?: Answer; logout?: Answer; tasks?: Answer }) {
    let loggedOut = false;
    const fetcher = vi.fn<typeof fetch>(async (input, init) => {
      const path = String(input);
      if (path === "/api/session" && init?.method === "DELETE") {
        const response = await (answers.logout ? answers.logout() : new Response(null, { status: 204 }));
        loggedOut ||= response.ok;
        return response;
      }
      if (path === "/api/sign-in/password" && init?.method === "POST") {
        loggedOut = false;
        return Response.json({ offer_passkey: false });
      }
      if (loggedOut) return Response.json({ error: "unauthorized" }, { status: 401 });
      if (path === "/api/session") {
        return Response.json({ user_id: "ada", sign_in_method: "passkey", signed_in_at: "2026-12-20T09:00:00Z", has_password: false });
      }
      if (path === "/api/members") return answers.members();
      if (path === "/api/roles") return (answers.roles ?? roleList)();
      if (path === "/api/workspace") return answers.workspace();
      if (path === "/api/tasks" && answers.tasks) return answers.tasks();
      if (path === "/api/tasks" || path === "/api/approvals" || path === "/api/providers" || path.startsWith("/api/notifications")) {
        return Response.json([]);
      }
      return Response.json({ error: "not found" }, { status: 404 });
    });
    vi.stubGlobal("fetch", fetcher);
    return answers;
  }

  function summary() {
    return document.querySelector(".shell-user-card .shell-user-desc")?.textContent ?? null;
  }

  function workspaceLabel() {
    return document.querySelector(".shell-workspace")?.textContent ?? "";
  }

  function management() {
    return within(sidebar()).queryByRole("button", { name: "Management" });
  }

  // Makes every read stale and fires the tab's focus, so the shell reads members and workspace again.
  function readAgainOnFocus() {
    const later = Date.now() + 60_000;
    vi.spyOn(Date, "now").mockReturnValue(later);
    act(() => {
      window.dispatchEvent(new Event("visibilitychange"));
    });
  }

  async function home() {
    renderAt("/", createBrainApi());
    await screen.findByRole("heading", { level: 1, name: "Home" });
  }

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it.each([
    ["Viewer", "viewer", false],
    ["Owner", "owner", true],
    ["Auditor", "", true],
    ["Admin", "admin", true],
  ] as const)("UPM-499 shows the %s role from the member record and Management only for a role with an admin permission", async (roleName, system, shown) => {
    brain({ members: members(roleName, system), workspace: northwind });
    await home();
    await waitFor(() => {
      expect(summary()).toBe(`${roleName} · Northwind`);
    });
    expect(screen.getByRole("button", { name: "User account: Ada Lovelace" })).toBeTruthy();
    expect(management() !== null).toBe(shown);
    // No "Admin" from the session shortcut: only the Admin role's own name says it.
    expect(document.body.textContent?.includes("Admin")).toBe(roleName === "Admin");
  });

  function launcherLinks() {
    return within(screen.getByRole("dialog", { name: "Go to" }))
      .getAllByRole("link")
      .map((link) => link.getAttribute("href"));
  }

  async function openLauncher() {
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "k", metaKey: true, bubbles: true }));
    });
    await screen.findByRole("dialog", { name: "Go to" });
  }

  it("shows only Teams in Management, the breadcrumb and the launcher for a custom role with teams:manage alone", async () => {
    brain({ members: members("Coach", ""), workspace: northwind });
    renderAt("/admin/teams", createBrainApi());
    expect(await screen.findByRole("heading", { level: 1, name: "Teams" })).toBeTruthy();
    await waitFor(() => {
      expect(within(sidebar()).getByRole("link", { name: "Teams" })).toBeTruthy();
    });
    expect(within(sidebar()).queryByRole("link", { name: "Members" })).toBeNull();
    expect(within(sidebar()).queryByRole("link", { name: "Roles" })).toBeNull();
    const topBar = document.querySelector<HTMLElement>(".shell-top-bar")!;
    expect(within(topBar).getByRole("link", { name: "Management" }).getAttribute("href")).toBe("/admin/teams");

    await openLauncher();
    const links = launcherLinks();
    expect(links).toContain("/admin/teams");
    expect(links).not.toContain("/admin/members");
    expect(links).not.toContain("/admin/roles");
  });

  it("shows only Roles in Management for a custom role with roles:manage alone", async () => {
    brain({ members: members("Keeper", ""), workspace: northwind });
    renderAt("/admin/roles", createBrainApi());
    expect(await screen.findByRole("heading", { level: 1, name: "Roles" })).toBeTruthy();
    await waitFor(() => {
      expect(within(sidebar()).getByRole("link", { name: "Roles" })).toBeTruthy();
    });
    expect(within(sidebar()).queryByRole("link", { name: "Members" })).toBeNull();
    expect(within(sidebar()).queryByRole("link", { name: "Teams" })).toBeNull();
  });

  it.each([
    ["Steward", "/admin/workspace", "Workspace"],
    ["Auditor", "/admin/audit", "Audit log"],
  ] as const)("shows only one Management page, its breadcrumb and launcher entry for %s", async (roleName, path, label) => {
    brain({ members: members(roleName, ""), workspace: northwind });
    renderAt(path, createBrainApi());
    expect(await screen.findByRole("heading", { level: 1, name: label })).toBeTruthy();
    await waitFor(() => {
      expect(within(sidebar()).getByRole("link", { name: label })).toBeTruthy();
    });
    for (const other of ["Members", "Teams", "Roles", "Workspace", "Audit log"].filter((name) => name !== label)) {
      expect(within(sidebar()).queryByRole("link", { name: other })).toBeNull();
    }
    const topBar = document.querySelector<HTMLElement>(".shell-top-bar")!;
    expect(within(topBar).getByRole("link", { name: "Management" }).getAttribute("href")).toBe(path);

    await openLauncher();
    const links = launcherLinks();
    const adminLinks = links.filter((href) => href?.startsWith("/admin/"));
    expect(adminLinks).toEqual([path]);
  });

  it("hides Management for a custom role with none of the admin permissions", async () => {
    brain({ members: members("Reader", ""), workspace: northwind });
    await home();
    await waitFor(() => {
      expect(summary()).toBe("Reader · Northwind");
    });
    expect(management()).toBeNull();
  });

  it("shows the roles error and Try again, then Management after Try again", async () => {
    const answers = brain({ members: members("Owner", "owner"), workspace: northwind, roles: failed });
    await home();
    expect(await screen.findByText("Failed to load roles.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(management()).toBeNull();

    answers.roles = roleList;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => {
      expect(management()).not.toBeNull();
    });
    expect(screen.queryByText("Failed to load roles.")).toBeNull();
  });

  it("UPM-499 shows the workspace name from GET /api/workspace", async () => {
    brain({ members: members("Owner", "owner"), workspace: northwind });
    await home();
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Northwind");
    });
    expect(screen.queryByText("Kodeeo Limited")).toBeNull();
    expect(document.body.textContent).not.toContain("Kodeeo Limited");
  });

  it("UPM-499 shows the members error and Try again, then the role after Try again", async () => {
    const answers = brain({ members: failed, workspace: northwind });
    await home();
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();
    expect(management()).toBeNull();
    expect(document.body.textContent).not.toContain("Admin");

    answers.members = members("Viewer", "viewer");
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => {
      expect(summary()).toBe("Viewer · Northwind");
    });
    expect(screen.queryByText("Failed to load members.")).toBeNull();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  });

  it("UPM-499 shows the members error when the list has no row for the signed-in person", async () => {
    brain({ members: () => Response.json([row("Owner", "owner", "lin", "Lin Park")]), workspace: northwind });
    await home();
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    expect(management()).toBeNull();
    expect(document.body.textContent).not.toContain("Admin");
  });

  it("UPM-499 shows the workspace error and Try again, then the name after Try again", async () => {
    const answers = brain({ members: members("Owner", "owner"), workspace: failed });
    await home();
    expect(await screen.findByText("Failed to load workspace.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    expect(management()).toBeNull();
    expect(document.body.textContent).not.toContain("Kodeeo Limited");

    answers.workspace = northwind;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Northwind");
    });
    expect(screen.queryByText("Failed to load workspace.")).toBeNull();
    expect(summary()).toBe("Owner · Northwind");
    expect(management()).not.toBeNull();
  });

  it("UPM-499 refuses a blank workspace name", async () => {
    brain({ members: members("Owner", "owner"), workspace: () => Response.json({ name: "   " }) });
    await home();
    expect(await screen.findByText("Failed to load workspace.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Try again" })).toBeTruthy();
    expect(management()).toBeNull();
    expect(document.body.textContent).not.toContain("Kodeeo Limited");
  });

  /** The shell's load error with this message. */
  function readError(message: string) {
    return screen.getByText(message).closest<HTMLElement>('.shell-message[role="alert"]')!;
  }

  function tryAgain(message: string) {
    return within(readError(message)).getByRole<HTMLButtonElement>("button", { name: "Try again" });
  }

  function reads(path: string) {
    return vi.mocked(fetch).mock.calls.filter(([input]) => String(input) === path).length;
  }

  it("UPM-598 a members error has no Dismiss and stays until Try again succeeds", async () => {
    const answers = brain({ members: failed, workspace: northwind });
    await home();
    await screen.findByText("Failed to load members.", undefined, { timeout: 3000 });
    expect(within(readError("Failed to load members.")).queryByRole("button", { name: "Dismiss" })).toBeNull();

    answers.members = members("Owner", "owner");
    fireEvent.click(tryAgain("Failed to load members."));
    await waitFor(() => {
      expect(screen.queryByText("Failed to load members.")).toBeNull();
    });
    expect(management()).not.toBeNull();
  });

  const otherRow: Answer = () => Response.json([row("Owner", "owner", "lin", "Lin Park")]);
  it.each([
    ["members", "members", failed, "Failed to load members."],
    ["missing member row", "members", otherRow, "Failed to load members."],
    ["roles", "roles", failed, "Failed to load roles."],
    ["workspace", "workspace", failed, "Failed to load workspace."],
  ] as const)("UPM-598 keeps the %s error and hides Management while Try again reads", async (_, read, first, message) => {
    const good = { members: members("Owner", "owner"), roles: roleList, workspace: northwind };
    const answers = brain({ ...good, [read]: first });
    await home();
    await screen.findByText(message, undefined, { timeout: 3000 });

    const pending = held();
    answers[read] = pending.answer;
    const before = reads(`/api/${read}`);
    fireEvent.click(tryAgain(message));
    await waitFor(() => expect(reads(`/api/${read}`)).toBe(before + 1));
    await waitFor(() => expect(tryAgain(message).disabled).toBe(true));
    expect(readError(message).textContent).toBe(`${message}Try again`);
    expect(management()).toBeNull();
    fireEvent.click(tryAgain(message));
    expect(reads(`/api/${read}`)).toBe(before + 1);

    pending.release(await good[read]());
    await waitFor(() => expect(screen.queryByText(message)).toBeNull());
    expect(management()).not.toBeNull();
  });

  it("UPM-598 keeps the workspace error when Try again fails again", async () => {
    const message = "Failed to load workspace.";
    const answers = brain({ members: members("Owner", "owner"), workspace: failed });
    await home();
    await screen.findByText(message, undefined, { timeout: 3000 });
    const alert = readError(message);

    const before = reads("/api/workspace");
    fireEvent.click(tryAgain(message));
    // A 5xx is tried three times before the read fails.
    await waitFor(() => expect(reads("/api/workspace")).toBe(before + 3), { timeout: 3000 });
    await waitFor(() => expect(tryAgain(message).disabled).toBe(false));
    expect(readError(message)).toBe(alert);
    expect(alert.textContent).toBe(`${message}Try again`);
    expect(management()).toBeNull();
    expect(workspaceLabel()).toBe("");

    answers.workspace = northwind;
    fireEvent.click(tryAgain(message));
    await waitFor(() => expect(workspaceLabel()).toBe("Northwind"));
    expect(management()).not.toBeNull();
    expect(screen.queryByText(message)).toBeNull();
  });

  it("UPM-598 keeps a later workspace error while Try again reads", async () => {
    const message = "Failed to load workspace.";
    const answers = brain({ members: members("Owner", "owner"), workspace: northwind });
    await home();
    await waitFor(() => expect(workspaceLabel()).toBe("Northwind"));

    answers.workspace = failed;
    readAgainOnFocus();
    await screen.findByText(message, undefined, { timeout: 3000 });

    const pending = held();
    answers.workspace = pending.answer;
    fireEvent.click(tryAgain(message));
    await waitFor(() => expect(tryAgain(message).disabled).toBe(true));
    expect(readError(message).textContent).toBe(`${message}Try again`);
    expect(workspaceLabel()).toBe("");
    expect(management()).toBeNull();

    pending.release(await northwind());
    await waitFor(() => expect(workspaceLabel()).toBe("Northwind"));
    expect(management()).not.toBeNull();
    expect(screen.queryByText(message)).toBeNull();
  });

  it.each([
    ["Member", "member"],
    ["Viewer", "viewer"],
    ["Auditor", ""],
  ] as const)("UPM-499 lists no Members, Teams or Roles in the command launcher for a %s", async (roleName, system) => {
    brain({ members: members(roleName, system), workspace: northwind });
    await home();
    await waitFor(() => {
      expect(summary()).toBe(`${roleName} · Northwind`);
    });
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "k", metaKey: true, bubbles: true }));
    });
    const dialog = await screen.findByRole("dialog", { name: "Go to" });
    const labels = within(dialog).getAllByRole("link").map((link) => link.getAttribute("href"));
    expect(labels).toContain("/security");
    expect(labels).toContain("/tokens");
    expect(labels).not.toContain("/admin/members");
    expect(labels).not.toContain("/admin/teams");
    expect(labels).not.toContain("/admin/roles");
  });

  it("UPM-499 hides Management while the members read is pending", async () => {
    const pending = held();
    brain({ members: pending.answer, workspace: northwind });
    await home();
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Northwind");
    });
    expect(management()).toBeNull();
    expect(screen.queryByText("Failed to load members.")).toBeNull();
    expect(document.body.textContent).not.toContain("Admin");

    pending.release(Response.json([row("Viewer", "viewer")]));
    await waitFor(() => {
      expect(summary()).toBe("Viewer · Northwind");
    });
    expect(management()).toBeNull();
  });

  it("UPM-499 leaves the workspace label blank while the workspace read is pending", async () => {
    const pending = held();
    brain({ members: members("Owner", "owner"), workspace: pending.answer });
    await home();
    await waitFor(() => {
      expect(management()).not.toBeNull();
    });
    expect(workspaceLabel()).toBe("");
    expect(screen.queryByText("Failed to load workspace.")).toBeNull();
    expect(document.body.textContent).not.toContain("Kodeeo Limited");

    pending.release(Response.json({ name: "Northwind" }));
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Northwind");
    });
  });

  it("UPM-499 drops a cached Owner and Management when a later members read fails, and Try again brings them back", async () => {
    const answers = brain({ members: members("Owner", "owner"), workspace: northwind });
    await home();
    await waitFor(() => {
      expect(management()).not.toBeNull();
    });

    answers.members = failed;
    readAgainOnFocus();
    expect(await screen.findByText("Failed to load members.")).toBeTruthy();
    expect(management()).toBeNull();
    expect(summary()).toBe("Northwind");

    answers.members = members("Owner", "owner");
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => {
      expect(management()).not.toBeNull();
    });
    expect(summary()).toBe("Owner · Northwind");
    expect(screen.queryByText("Failed to load members.")).toBeNull();
  });

  it("UPM-499 drops a cached workspace name when a later workspace read fails, and Try again brings it back", async () => {
    const answers = brain({ members: members("Owner", "owner"), workspace: northwind });
    await home();
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Northwind");
    });

    answers.workspace = failed;
    readAgainOnFocus();
    expect(await screen.findByText("Failed to load workspace.")).toBeTruthy();
    expect(workspaceLabel()).toBe("");
    expect(management()).toBeNull();
    expect(document.body.textContent).not.toContain("Kodeeo Limited");

    answers.workspace = northwind;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await waitFor(() => {
      expect(workspaceLabel()).toBe("Northwind");
    });
    expect(screen.queryByText("Failed to load workspace.")).toBeNull();
    expect(management()).not.toBeNull();
  });

  it("UPM-535 a failed logout hides the app and says so, and Retry logs out", async () => {
    const answers = brain({ members: members("Owner", "owner"), workspace: northwind, logout: failed });
    await home();
    act(() => {
      screen.getByRole("button", { name: /^User account:/ }).click();
    });
    const logoutItem = await screen.findByRole("menuitem", { name: "Log out" });
    act(() => {
      logoutItem.click();
    });
    expect(await screen.findByText("Could not confirm logout")).toBeTruthy();
    expect(screen.queryByRole("navigation", { name: "Main" })).toBeNull();
    expect(screen.queryByRole("heading", { level: 1, name: "Home" })).toBeNull();

    answers.logout = () => new Response(null, { status: 204 });
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(screen.queryByText("Could not confirm logout")).toBeNull();
    const deletes = vi.mocked(fetch).mock.calls.filter(([path, init]) => path === "/api/session" && init?.method === "DELETE");
    expect(deletes).toHaveLength(2);
  });

  /** Opens /tasks with its first GET /api/tasks held, then clicks Log out with DELETE /api/session held too. */
  async function logOutAcrossHeldPoll() {
    sessionStorage.clear();
    const poll = held();
    const logout = held();
    let polled = false;
    brain({
      members: members("Owner", "owner"),
      workspace: northwind,
      logout: logout.answer,
      tasks: () => (polled ? Response.json([]) : ((polled = true), poll.answer())),
    });
    renderAt("/tasks", createBrainApi());
    await screen.findByRole("heading", { level: 1, name: "Tasks" });
    expect(polled).toBe(true);
    act(() => {
      screen.getByRole("button", { name: /^User account:/ }).click();
    });
    const logoutItem = await screen.findByRole("menuitem", { name: "Log out" });
    act(() => {
      logoutItem.click();
    });
    await waitFor(() => {
      expect(vi.mocked(fetch).mock.calls.some(([path, init]) => path === "/api/session" && init?.method === "DELETE")).toBe(true);
    });
    // The brain has ended the session: the held poll answers 401 while DELETE is still on its way.
    poll.release(Response.json({ error: "unauthorized" }, { status: 401 }));
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    return logout;
  }

  it("UPM-535 a poll answering 401 during Log out keeps no return page, so signing back in lands on Home", async () => {
    const logout = await logOutAcrossHeldPoll();
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    logout.release(new Response(null, { status: 204 }));
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();
    expect(isSigningOut()).toBe(false);

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    fireEvent.click(screen.getByRole("button", { name: /^Log in$/ }));
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  });

  it("UPM-535 a poll answering 401 before Log out fails still shows Could not confirm logout", async () => {
    const logout = await logOutAcrossHeldPoll();
    logout.release(Response.json({ error: "unavailable" }, { status: 500 }));
    expect(await screen.findByText("Could not confirm logout")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^Log in$/ })).toBeNull();
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    expect(isSigningOut()).toBe(false);
  });

  it("UPM-535 Log out keeps no return page, so signing back in lands on Home", async () => {
    sessionStorage.clear();
    brain({ members: members("Owner", "owner"), workspace: northwind });
    renderAt("/tasks", createBrainApi());
    await screen.findByRole("heading", { level: 1, name: "Tasks" });
    act(() => {
      screen.getByRole("button", { name: /^User account:/ }).click();
    });
    const logoutItem = await screen.findByRole("menuitem", { name: "Log out" });
    act(() => {
      logoutItem.click();
    });
    expect(await screen.findByRole("button", { name: /^Log in$/ })).toBeTruthy();
    // Any read that was still on its way answers 401 now; give it the time to land.
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(sessionStorage.getItem("upmo.return")).toBeNull();
    expect(sessionStorage.getItem("upmo.clip.return")).toBeNull();

    fireEvent.change(screen.getByLabelText("Email"), { target: { value: "ada@example.com" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    fireEvent.click(screen.getByRole("button", { name: /^Log in$/ }));
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
  });
});

describe("UPM-597 action messages", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  function toaster(): HTMLElement {
    const root = document.querySelector<HTMLElement>(".upmo-toaster");
    if (!root) throw new Error("no .upmo-toaster");
    return root;
  }

  it("keeps a failed action in a toast until dismissed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const stub = createStubApi();
    renderAt("/", {
      ...stub,
      async dismissNotification() {
        throw new Error("Could not dismiss the notification.");
      },
    });
    const bell = await screen.findByRole("button", { name: "Notifications, 5 unread" });
    act(() => {
      bell.click();
    });
    const dialog = await screen.findByRole("dialog", { name: /^Notifications/ });
    const row = within(dialog)
      .getAllByRole("listitem", { hidden: true })
      .find((item) => item.textContent?.includes("Archive the filed receipts"));
    act(() => {
      within(row!).getByRole("button", { name: "Dismiss", hidden: true }).click();
    });
    const toast = await waitFor(() => within(toaster()).getByRole("alert"));
    expect(toast.textContent).toContain("Could not dismiss the notification.");
    expect(document.querySelector(".shell-message")).toBeNull();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    expect(within(toaster()).getByRole("alert").textContent).toContain("Could not dismiss the notification.");

    act(() => {
      within(toaster()).getByRole("button", { name: "Dismiss" }).click();
    });
    await waitFor(() => expect(toaster().children).toHaveLength(0));
    expect(screen.queryByText("Could not dismiss the notification.")).toBeNull();
  });

  it("does not bring a closed message back", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const history = renderAt("/settings/models");
    const table = await screen.findByRole("table", { name: "Models" });
    const [setDefault] = await within(table).findAllByRole("button", { name: /^Set .* as default$/ });
    act(() => {
      setDefault!.click();
    });
    await waitFor(() => expect(within(toaster()).getByText("Chat default saved.")).toBeTruthy());

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    await waitFor(() => expect(toaster().children).toHaveLength(0));

    act(() => {
      history.push("/");
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Home" })).toBeTruthy();
    act(() => {
      history.push("/settings/models");
    });
    await screen.findByRole("table", { name: "Models" });
    expect(toaster().children).toHaveLength(0);
    expect(screen.queryByText("Chat default saved.")).toBeNull();
  });

  it("shows the message a useWrite names", async () => {
    function Save() {
      const save = useWrite(async (name: string) => ({ name }), [], {
        done: (data, name) => (data.name === name ? `${name} saved.` : null),
      });
      return (
        <button type="button" onClick={() => save.mutate("Plan")}>
          Save
        </button>
      );
    }
    render(
      <AppProviders>
        <QueryClientProvider client={new QueryClient()}>
          <ActionMessages />
          <Save />
        </QueryClientProvider>
      </AppProviders>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(within(toaster()).getByText("Plan saved.")).toBeTruthy());
    expect(within(toaster()).getByRole("status").textContent).toContain("Plan saved.");
  });
});
