import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import { BrainError, type ApiClient, type EmbeddingSetting, type GatewayRoute, type ModelRole } from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { StepUpRefused } from "../../app/passkeys";
import { AppProviders } from "../../theme";
import { sampleRoutes } from "../../test/models-sample";

function renderAt(path: string, client: ApiClient = createStubApi()) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

function rowFor(table: HTMLElement, first: string): HTMLTableRowElement {
  const row = within(table)
    .getAllByRole("row")
    .find((candidate) => (candidate as HTMLTableRowElement).cells[0]?.textContent === first);
  if (!row) throw new Error(`no row starting with ${first}`);
  return row as HTMLTableRowElement;
}

/** The page's own alert reads the text; the shell's messages (.upmo-toaster) do not count. */
async function pageSays(text: string) {
  await waitFor(() =>
    expect(screen.getAllByText(text).filter((element) => !element.closest(".upmo-toaster"))).toHaveLength(1),
  );
}

function toaster(): HTMLElement {
  const root = document.querySelector<HTMLElement>(".upmo-toaster");
  if (!root) throw new Error("no .upmo-toaster");
  return root;
}

async function toastSays(text: string) {
  await waitFor(() => expect(within(toaster()).getByText(text)).toBeTruthy());
}

/** A route the signed-in person owns and may delete. */
const ownRoute: GatewayRoute = {
  id: "r-mine",
  name: "mine",
  scope: "global",
  capability: "chat",
  decision: "",
  usable: true,
  hops: [],
  installed: false,
  can_manage: true,
  is_owner: true,
  visibility: "private",
  team_ids: [],
  team_names: [],
};

async function deleteOwnRoute() {
  const table = await screen.findByRole("table", { name: "Routes" });
  act(() => {
    fireEvent.click(within(rowFor(table, "mine")).getByRole("button", { name: "Delete mine" }));
  });
  const dialog = await screen.findByRole("dialog", { name: "Delete route mine?" });
  act(() => {
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete route" }));
  });
  return dialog;
}

async function confirmEmbeddingChange() {
  const section = await screen.findByRole("region", { name: "Embeddings" });
  const changeButton = await within(section).findByRole("button", { name: "Change embedding model" });
  await waitFor(() => expect((changeButton as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(changeButton);
  const confirm = await screen.findByRole("dialog", { name: "Change embedding model" });
  fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));
  return section;
}

function cellTexts(row: HTMLTableRowElement): string[] {
  return Array.from(row.cells).map((cell) => cell.textContent ?? "");
}

describe("UPM-202 models and routes", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("UPM-202 lists every route with its capability and decision", async () => {
    renderAt("/settings/models");
    expect(await screen.findByRole("heading", { level: 1, name: "Models and routes" })).toBeTruthy();

    const table = await screen.findByRole("table", { name: "Routes" });
    const body = within(table).getAllByRole("row").slice(1);
    expect(body).toHaveLength(sampleRoutes.length);

    const chat = cellTexts(rowFor(table, "chat"));
    expect(chat.slice(0, 3)).toEqual(["chat", "chat", "None"]);
    const dispatch = cellTexts(rowFor(table, "agent-dispatch"));
    expect(dispatch.slice(0, 3)).toEqual(["agent-dispatch", "decide", "choice"]);
    const confidence = cellTexts(rowFor(table, "result-confidence"));
    expect(confidence.slice(0, 3)).toEqual(["result-confidence", "decide", "yesno"]);
    const stream = cellTexts(rowFor(table, "chat-stream"));
    expect(stream[1]).toBe("stream");
    const embed = cellTexts(rowFor(table, "embed"));
    expect(embed[1]).toBe("embed");
  });

  it("UPM-202 opens a route to show its hops in order and closes it again", async () => {
    renderAt("/settings/models");
    const table = await screen.findByRole("table", { name: "Routes" });
    const toggle = within(table).getByRole("button", { name: "Show 3 hops for chat" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("table", { name: "Hops for chat" })).toBeNull();
    expect(within(table).getByRole("button", { name: "Show 1 hop for embed" })).toBeTruthy();

    act(() => {
      fireEvent.click(toggle);
    });

    const open = within(table).getByRole("button", { name: "Hide 3 hops for chat" });
    expect(open.getAttribute("aria-expanded")).toBe("true");
    const hops = screen.getByRole("table", { name: "Hops for chat" });
    const rows = within(hops).getAllByRole("row");
    expect(cellTexts(rows[0] as HTMLTableRowElement)).toEqual([
      "Position",
      "Adapter",
      "Model",
      "Weight",
      "Retry",
    ]);
    expect(rows.slice(1).map((row) => cellTexts(row as HTMLTableRowElement))).toEqual([
      ["1", "anthropic", "claude-3-7-sonnet", "3", "1"],
      ["2", "openai_compat", "gpt-4.1", "1", "1"],
      ["3", "ollama", "llama3.3:70b", "1", "0"],
    ]);
    expect(open.getAttribute("aria-controls")).toBe(hops.parentElement?.id);
    // Opening one route leaves the others closed.
    expect(screen.queryByRole("table", { name: "Hops for embed" })).toBeNull();

    act(() => {
      fireEvent.click(open);
    });
    expect(screen.queryByRole("table", { name: "Hops for chat" })).toBeNull();
    expect(within(table).getByRole("button", { name: "Show 3 hops for chat" })).toBeTruthy();
  });

  it("UPM-202 right-aligns each hops header over its numeric cells", async () => {
    renderAt("/settings/models");
    const table = await screen.findByRole("table", { name: "Routes" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Show 3 hops for chat" }));
    });
    const hops = screen.getByRole("table", { name: "Hops for chat" });
    const [head, first] = within(hops).getAllByRole("row") as HTMLTableRowElement[];
    const headers = Array.from(head!.cells);
    const cells = Array.from(first!.cells);
    expect(headers.map((cell) => cell.textContent)).toEqual(["Position", "Adapter", "Model", "Weight", "Retry"]);
    const aligned = headers.map((header) => header.style.textAlign);
    const numeric = cells.map((cell) => (cell.classList.contains("upmo-table__num") ? "right" : ""));
    expect(aligned).toEqual(numeric);
    expect(headers[0]!.style.textAlign).toBe("right");
  });

  it("UPM-202 sorts hops by position whatever order the server sends", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          return [
            {
              name: "shuffled",
              scope: "global",
              installed: true,
              visibility: "everyone",
              team_ids: [],
              team_names: [],
              can_manage: false,
              is_owner: false,
              capability: "chat",
              decision: "",
              usable: true,
              hops: [
                { position: 2, adapter: "b", model: "second", weight: 1, retry: 0, link_id: "l2", unavailable: false },
                { position: 1, adapter: "a", model: "first", weight: 1, retry: 0, link_id: "l1", unavailable: false },
              ],
            },
          ];
        },
      },
    };
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Routes" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Show 2 hops for shuffled" }));
    });
    const hops = screen.getByRole("table", { name: "Hops for shuffled" });
    const models = within(hops)
      .getAllByRole("row")
      .slice(1)
      .map((row) => (row as HTMLTableRowElement).cells[2]?.textContent);
    expect(models).toEqual(["first", "second"]);
  });

  it("UPM-487 shows a step whose account the person cannot see as an unavailable step", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          return [
            {
              name: "mixed",
              scope: "global",
              installed: true,
              visibility: "everyone",
              team_ids: [],
              team_names: [],
              can_manage: false,
              is_owner: false,
              capability: "chat",
              decision: "",
              usable: true,
              hops: [
                { position: 1, adapter: "a", model: "seen", weight: 1, retry: 1, link_id: "l1", unavailable: false },
                { position: 2, adapter: "", model: "", weight: 2, retry: 3, link_id: "l2", unavailable: true },
              ],
            },
          ];
        },
      },
    };
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Routes" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Show 2 hops for mixed" }));
    });
    const hops = screen.getByRole("table", { name: "Hops for mixed" });
    const rows = within(hops)
      .getAllByRole("row")
      .slice(1)
      .map((row) => Array.from((row as HTMLTableRowElement).cells).map((cell) => cell.textContent));
    expect(rows).toEqual([
      ["1", "a", "seen", "1", "1"],
      ["2", "", "Unavailable step", "2", "3"],
    ]);
  });

  it("UPM-477 marks an installed route and the person's own route differently", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          const routes = await stub.gateway.routes();
          return [...routes, { name: "mine", scope: "own", capability: "chat", decision: "", usable: true, hops: [], installed: false, visibility: "private", team_ids: [], team_names: [], can_manage: true, is_owner: true }];
        },
      },
    };
    renderAt("/settings/models", client);
    const routes = await screen.findByRole("table", { name: "Routes" });
    expect(within(routes).getAllByRole("columnheader").map((cell) => cell.textContent)).toEqual([
      "Name",
      "Capability",
      "Decision",
      "Hops",
      "Source",
      "Actions",
    ]);
    expect(cellTexts(rowFor(routes, "chat"))[4]).toBe("Installed");
    expect(cellTexts(rowFor(routes, "mine"))[4]).toBe("Yours");
  });

  it("UPM-477 Edit and Delete only on routes the person manages, badges from fields", async () => {
    const stub = createStubApi();
    const shape = {
      scope: "global" as const,
      capability: "chat" as const,
      decision: "" as const,
      usable: true,
      hops: [],
      team_ids: [],
      team_names: [],
    };
    const routes: GatewayRoute[] = [
      { ...shape, id: "r-house", name: "house", installed: true, can_manage: true, is_owner: false, visibility: "everyone" },
      { ...shape, id: "r-mine", name: "mine", installed: false, can_manage: true, is_owner: true, visibility: "private" },
      { ...shape, id: "r-theirs", name: "theirs", installed: false, can_manage: false, is_owner: false, visibility: "everyone" },
    ];
    const removed: string[] = [];
    const client: ApiClient = {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          return routes.map((route) => ({ ...route }));
        },
        async removeRoute(id) {
          removed.push(id);
          routes.splice(
            routes.findIndex((route) => route.id === id),
            1,
          );
        },
      },
    };
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Routes" });
    expect(screen.getByRole("link", { name: "New route" }).getAttribute("href")).toBe("/settings/models/routes/new");

    // Installed: the badge says so and nothing here changes it.
    const house = rowFor(table, "house");
    expect(cellTexts(house)[4]).toBe("Installed");
    expect(within(house).queryByRole("link", { name: "Edit house" })).toBeNull();
    expect(within(house).queryByRole("button", { name: "Delete house" })).toBeNull();

    // Someone else's shared route: the person may use it, not manage it.
    const theirs = rowFor(table, "theirs");
    expect(cellTexts(theirs)[4]).toBe("");
    expect(within(theirs).queryByRole("link", { name: "Edit theirs" })).toBeNull();
    expect(within(theirs).queryByRole("button", { name: "Delete theirs" })).toBeNull();

    const own = rowFor(table, "mine");
    expect(cellTexts(own)[4]).toBe("Yours");
    expect(within(own).getByRole("link", { name: "Edit mine" }).getAttribute("href")).toBe(
      "/settings/models/routes/r-mine/edit",
    );
    act(() => {
      fireEvent.click(within(own).getByRole("button", { name: "Delete mine" }));
    });
    const dialog = await screen.findByRole("dialog", { name: "Delete route mine?" });
    expect(within(dialog).getByText("Chat and agents that use it fall back to the automatic order.")).toBeTruthy();
    act(() => {
      fireEvent.click(within(dialog).getByRole("button", { name: "Delete route" }));
    });
    await waitFor(() => expect(removed).toEqual(["r-mine"]));
    await waitFor(() => {
      expect(within(screen.getByRole("table", { name: "Routes" })).queryByText("mine")).toBeNull();
    });
  });

  it("UPM-510 says the passkey was not accepted when the step-up before a route delete is refused", async () => {
    const stub = createStubApi();
    const route: GatewayRoute = {
      id: "r-mine",
      name: "mine",
      scope: "global",
      capability: "chat",
      decision: "",
      usable: true,
      hops: [],
      installed: false,
      can_manage: true,
      is_owner: true,
      visibility: "private",
      team_ids: [],
      team_names: [],
    };
    const client: ApiClient = {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          return [{ ...route }];
        },
        async removeRoute() {
          throw new StepUpRefused();
        },
      },
    };
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Routes" });
    act(() => {
      fireEvent.click(within(rowFor(table, "mine")).getByRole("button", { name: "Delete mine" }));
    });
    const dialog = await screen.findByRole("dialog", { name: "Delete route mine?" });
    act(() => {
      fireEvent.click(within(dialog).getByRole("button", { name: "Delete route" }));
    });
    expect(await within(dialog).findByText("That passkey was not accepted. Use a passkey saved for this account.")).toBeTruthy();
    expect(screen.queryByText("Could not delete the route.")).toBeNull();
  });

  it("UPM-202 shows an empty state when there are no routes", async () => {
    const stub = createStubApi();
    renderAt("/settings/models", { ...stub, gateway: { ...stub.gateway, routes: async () => [] } });
    expect(await screen.findByRole("heading", { name: "No routes yet" })).toBeTruthy();
    expect(screen.queryByRole("table", { name: "Routes" })).toBeNull();
    expect(await screen.findByRole("table", { name: "Models" })).toBeTruthy();
  });

  it("UPM-51 shows a server refusal as a failed load, not as a missing permission", async () => {
    const stub = createStubApi();
    const refuse = async (): Promise<never> => {
      throw new BrainError(403, "forbidden", "Refused.");
    };
    const history = renderAt("/settings/models", { ...stub, gateway: { ...stub.gateway, routes: refuse } });
    expect((await screen.findByText("Routes could not be loaded.")).closest("[role='alert']")).toBeTruthy();
    expect(screen.queryByText("Needs settings access")).toBeNull();
    expect(history.location.pathname).toBe("/settings/models");
  });

  it("UPM-51 has the stub hand out copies, with a scope, to every signed-in role", async () => {
    const api = createStubApi();
    const routes = await api.gateway.routes();
    routes[0]!.name = "mutated";
    routes[0]!.hops[0]!.model = "mutated";
    expect((await api.gateway.routes())[0]?.name).toBe("chat");
    expect((await api.gateway.routes())[0]?.hops[0]?.model).toBe("claude-3-7-sonnet");

    for (const role of ["admin", "member", "viewer"] as const) {
      await api.me.viewAs(role);
      expect(await api.gateway.routes()).toHaveLength(sampleRoutes.length);
    }
    expect((await api.gateway.routes()).every((row) => row.scope === "global")).toBe(true);
    expect("decisions" in api).toBe(false);
  });
});

describe("UPM-531 failed reads", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  it("reads routes three times on a 500, then shows the failure", async () => {
    const stub = createStubApi();
    let calls = 0;
    const routes = async (): Promise<GatewayRoute[]> => {
      calls += 1;
      throw new BrainError(500, "internal");
    };
    renderAt("/settings/models", { ...stub, gateway: { ...stub.gateway, routes } });
    expect(await screen.findByText("Routes could not be loaded.", undefined, { timeout: 3000 })).toBeTruthy();
    expect(calls).toBe(3);
  });

  it("offers Retry and blocks Save on New route when the providers fail, and Retry loads them", async () => {
    const stub = createStubApi();
    let failing = true;
    const list = async () => {
      if (failing) throw new BrainError(403, "forbidden");
      return stub.providers.list();
    };
    renderAt("/settings/models/routes/new", { ...stub, providers: { ...stub.providers, list } });
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("Providers could not be loaded.Retry");
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "fast" } });
    expect(screen.getByRole<HTMLButtonElement>("button", { name: "Save" }).disabled).toBe(true);

    failing = false;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("keeps Save blocked on Edit route while the providers Retry is still loading", async () => {
    const stub = createStubApi();
    const route: GatewayRoute = {
      ...sampleRoutes[0]!,
      id: "r-mine",
      name: "mine",
      scope: "own",
      installed: false,
      can_manage: true,
      is_owner: true,
    };
    let release: () => void = () => {};
    let failing = true;
    const list = async () => {
      if (failing) throw new BrainError(403, "forbidden");
      await new Promise<void>((resolve) => (release = resolve));
      return stub.providers.list();
    };
    renderAt("/settings/models/routes/r-mine/edit", {
      ...stub,
      gateway: { ...stub.gateway, routes: async () => [{ ...route }] },
      providers: { ...stub.providers, list },
    });
    const alert = await screen.findByRole("alert");
    const save = () => screen.getByRole<HTMLButtonElement>("button", { name: "Save" });
    expect(save().disabled).toBe(true);

    failing = false;
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(save().disabled).toBe(true);

    act(() => release());
    await waitFor(() => expect(save().disabled).toBe(false));
  });
});

describe("UPM-483 Models settings", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  const roles = (chat: ModelRole): ModelRole[] => [
    chat,
    { role: "summarize", source: "reply", state: "same_as_reply", route: null, model: null },
    { role: "memory_extract", source: "configured", state: "ready", route: { id: "x1", name: "memory-extract" }, model: null },
    { role: "memory_embed", source: "configured", state: "memory_off", route: null, model: null },
  ];
  const automatic: ModelRole = { role: "chat", source: "automatic", state: "ready", route: { id: "r1", name: "chat" }, model: null };

  function settingsClient(fail?: string | Error) {
    const stub = createStubApi();
    let current = automatic;
    const saves: unknown[] = [];
    let reads = 0;
    const client: ApiClient = {
      ...stub,
      providers: {
        ...stub.providers,
        async list() {
          const [own] = await stub.providers.list();
          return [
            { ...own!, id: "off", name: "Offline", status: "Offline", models: ["o1"], usable: false, usable_models: [] },
            { ...own!, id: "own", name: "Own", models: ["m1"], usable: true, usable_models: ["m1"] },
          ];
        },
      },
      models: {
        async roles() {
          reads += 1;
          return roles(current);
        },
        async setChatDefault(choice) {
          saves.push(choice);
          if (fail instanceof Error) throw fail;
          if (fail) throw new BrainError(400, fail);
          if ("account_id" in choice) {
            current = { role: "chat", source: "saved", state: "ready", route: null, model: { ...choice } };
          }
        },
        async clearChatDefault() {
          saves.push(null);
          current = automatic;
        },
      },
    };
    return { client, saves, reads: () => reads };
  }

  it("UPM-483 lists usable models first, says why the others cannot be used, and shows the roles", async () => {
    const { client } = settingsClient();
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    const body = within(table).getAllByRole("row").slice(1) as HTMLTableRowElement[];
    expect(body.map((row) => cellTexts(row).slice(0, 3))).toEqual([
      ["m1", "Own", "Available"],
      ["o1", "Offline", "Offline"],
    ]);
    expect(within(body[0]!).getByRole("button", { name: "Set m1 on Own as default" })).toBeTruthy();
    expect(within(body[1]!).queryAllByRole("button")).toHaveLength(0);
    const strip = await screen.findByRole("list", { name: "Roles" });
    expect(within(strip).getAllByRole("listitem").map((item) => item.textContent)).toEqual([
      "Chat: Default (automatic), route chat",
      "Summarize: same as the reply",
      "Memory extract: route memory-extract",
      "Memory embed: memory is off",
    ]);
    // Only the chat default can be changed: the roles strip has no controls.
    expect(within(strip).queryAllByRole("button")).toHaveLength(0);
    expect(within(strip).queryAllByRole("textbox")).toHaveLength(0);
    expect(screen.queryByRole("table", { name: "Decision gates" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Decision gates" })).toBeNull();
    expect(screen.queryByText(/Decisions/)).toBeNull();
  });

  it("UPM-483 saves a model from its row, refreshes the roles, and clears back to automatic", async () => {
    const { client, saves, reads } = settingsClient();
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    await screen.findByRole("list", { name: "Roles" });
    const before = reads();
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Set m1 on Own as default" }));
    });
    await waitFor(() => expect(screen.getByText("Chat: m1 on Own")).toBeTruthy());
    expect(saves).toEqual([{ account_id: "own", model_id: "m1" }]);
    expect(reads()).toBeGreaterThan(before);
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    });
    await waitFor(() => expect(screen.getByText("Chat: Default (automatic), route chat")).toBeTruthy());
    expect(saves).toEqual([{ account_id: "own", model_id: "m1" }, null]);
  });

  it("UPM-483 shows the refusal sentence and keeps the last confirmed choice", async () => {
    const { client } = settingsClient("You cannot use that model for chat.");
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    await screen.findByRole("list", { name: "Roles" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Set m1 on Own as default" }));
    });
    expect(await screen.findByText("You cannot use that model for chat.")).toBeTruthy();
    expect(screen.getByText("Chat: Default (automatic), route chat")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Clear" })).toBeNull();
  });

  it("UPM-510 says the passkey was not accepted when the step-up before a chat default save is refused", async () => {
    const { client } = settingsClient(new StepUpRefused());
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    await screen.findByRole("list", { name: "Roles" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Set m1 on Own as default" }));
    });
    await pageSays("That passkey was not accepted. Use a passkey saved for this account.");
    expect(screen.queryByText("Could not save your chat default.")).toBeNull();
  });

  it("says the chat default was saved", async () => {
    const { client, saves } = settingsClient();
    renderAt("/settings/models", client);
    await screen.findByRole("list", { name: "Roles" });
    const listbox = await waitFor(() => screen.getByRole("listbox", { name: "Chat default", hidden: true }));
    act(() => {
      fireEvent.click(within(listbox).getByRole("option", { name: /^m1 on Own/, hidden: true }));
    });
    await toastSays("Chat default saved.");
    expect(saves).toEqual([{ account_id: "own", model_id: "m1" }]);
  });

  it("says the chat default was cleared", async () => {
    const { client, saves } = settingsClient();
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    await screen.findByRole("list", { name: "Roles" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Set m1 on Own as default" }));
    });
    const clear = await screen.findByRole("button", { name: "Clear" });
    act(() => {
      fireEvent.click(clear);
    });
    await toastSays("Chat default cleared.");
    expect(saves).toEqual([{ account_id: "own", model_id: "m1" }, null]);
  });

  it("says a default set from the table was saved", async () => {
    const { client } = settingsClient();
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    await screen.findByRole("list", { name: "Roles" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Set m1 on Own as default" }));
    });
    await toastSays("Chat default saved.");
    expect(within(toaster()).queryByText("Chat default cleared.")).toBeNull();
  });

  it("shows a failed chat default once", async () => {
    const { client } = settingsClient("You cannot use that model for chat.");
    renderAt("/settings/models", client);
    const table = await screen.findByRole("table", { name: "Models" });
    await screen.findByRole("list", { name: "Roles" });
    act(() => {
      fireEvent.click(within(table).getByRole("button", { name: "Set m1 on Own as default" }));
    });
    await pageSays("You cannot use that model for chat.");
    expect(toaster().children).toHaveLength(0);
  });

  it("shows a failed Models action once", async () => {
    // A route delete the brain refuses.
    const stub = createStubApi();
    renderAt("/settings/models", {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          return [{ ...ownRoute }];
        },
        async removeRoute() {
          throw new BrainError(409, "The route is in use.");
        },
      },
    });
    await deleteOwnRoute();
    await pageSays("The route is in use.");
    expect(toaster().children).toHaveLength(0);
    cleanup();

    // An embedding estimate that fails.
    const noEstimate = createStubApi();
    renderAt("/settings/models", {
      ...noEstimate,
      embedding: {
        ...noEstimate.embedding,
        async estimate() {
          throw new BrainError(500, "estimate down");
        },
      },
    });
    await pageSays("Embedding estimate could not be loaded.");
    expect(toaster().children).toHaveLength(0);
    cleanup();

    // An embedding change the brain refuses.
    const noChange = createStubApi();
    renderAt("/settings/models", {
      ...noChange,
      embedding: {
        ...noChange.embedding,
        async update() {
          throw new BrainError(409, "A reindex is already running.");
        },
      },
    });
    await confirmEmbeddingChange();
    await pageSays("A reindex is already running.");
    expect(toaster().children).toHaveLength(0);
  });

  it("says a route was removed", async () => {
    const stub = createStubApi();
    const routes = [{ ...ownRoute }];
    const removed: string[] = [];
    renderAt("/settings/models", {
      ...stub,
      gateway: {
        ...stub.gateway,
        async routes() {
          return routes.map((route) => ({ ...route }));
        },
        async removeRoute(id) {
          removed.push(id);
          routes.splice(0, 1);
        },
      },
    });
    await deleteOwnRoute();
    await toastSays("Route removed.");
    expect(removed).toEqual(["r-mine"]);
  });

  it("says an embedding change started", async () => {
    renderAt("/settings/models", createStubApi());
    const section = await confirmEmbeddingChange();
    expect(await within(section).findByText(/Reindexing/)).toBeTruthy();
    await toastSays("Embedding model change started.");
  });

  it("UPM-483 keeps the routes and their hops under Advanced, after the models", async () => {
    const { client } = settingsClient();
    renderAt("/settings/models", client);
    const advanced = await screen.findByRole("region", { name: "Advanced" });
    const routes = await within(advanced).findByRole("table", { name: "Routes" });
    expect(within(advanced).queryByRole("table", { name: "Models" })).toBeNull();
    const models = await screen.findByRole("table", { name: "Models" });
    expect(models.compareDocumentPosition(routes) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    act(() => {
      fireEvent.click(within(routes).getByRole("button", { name: "Show 3 hops for chat" }));
    });
    const hops = within(advanced).getByRole("table", { name: "Hops for chat" });
    expect(within(hops).getAllByRole("row")).toHaveLength(4);
    expect(within(advanced).queryAllByRole("button", { name: /default/i })).toHaveLength(0);
  });

  it("UPM-370 lists catalog models with effective prices, filters, and no sample fallback", async () => {
    const stub = createStubApi();
    const client: ApiClient = {
      ...stub,
      providers: {
        ...stub.providers,
        async list() {
          const [account] = await stub.providers.list();
          return [{ ...account!, id: "priced", name: "OpenAI production", provider: "openai", pricing_provider: "openai", pricing_models: { "text-embedding-3-small": "text-embedding-3-small" }, models: ["gpt-vision", "text-embedding-3-small"], usable_models: ["gpt-vision", "text-embedding-3-small"] }];
        },
        async catalog() {
          return [
            { model: "gpt-vision", kind: "chat", inputs: ["text", "image"], tools: true, structured: true, reasoning: true, lifecycle: "active", context_window: 128000, input_usd_per_mtok: 2.5, output_usd_per_mtok: 10, cache_read_usd_per_mtok: null, cache_write_usd_per_mtok: null },
            { model: "text-embedding-3-small", kind: "embedding", inputs: ["text"], tools: false, structured: false, reasoning: false, lifecycle: "active", context_window: 8192, input_usd_per_mtok: null, output_usd_per_mtok: null, cache_read_usd_per_mtok: null, cache_write_usd_per_mtok: null },
          ] as unknown as Awaited<ReturnType<typeof stub.providers.catalog>>;
        },
        async pricing(id, model) {
          if (id === "priced" && model === "gpt-vision") {
            return {
              model,
              rates: { input: 2_500_000, output: 10_000_000, cache_read: null, cache_write: null },
              sources: { input: "override", output: "catalog", cache_read: "none", cache_write: "none" },
              warnings: [],
            } as unknown as Awaited<ReturnType<typeof stub.providers.pricing>>;
          }
          if (id === "priced") {
            return {
              model,
              rates: { input: null, output: null, cache_read: null, cache_write: null },
              sources: { input: "none", output: "none", cache_read: "none", cache_write: "none" },
              warnings: [],
            } as unknown as Awaited<ReturnType<typeof stub.providers.pricing>>;
          }
          return stub.providers.pricing(id, model);
        },
      },
    };
    renderAt("/settings/models", client);

    const catalog = await screen.findByRole("table", { name: "Catalog models" });
    expect((await within(catalog).findAllByText("OpenAI production")).length).toBeGreaterThan(0);
    expect(within(catalog).getByText("embedding")).toBeTruthy();
    expect(within(catalog).getByText("8192")).toBeTruthy();
    expect(within(catalog).getByText("override")).toBeTruthy();
    expect(within(catalog).getByText("catalog")).toBeTruthy();
    expect(within(catalog).getByText(/image/)).toBeTruthy();
    expect(within(catalog).getAllByText(/Available/).length).toBeGreaterThan(0);
    expect(within(catalog).getByText("Unknown")).toBeTruthy();
    expect(within(catalog).queryByText(/\$0(?:\.00)?/)).toBeNull();
    fireEvent.change(screen.getByRole("textbox", { name: "Search models" }), { target: { value: "embedding" } });
    expect(within(catalog).queryByText("gpt-vision")).toBeNull();
    expect(within(catalog).getByText("text-embedding-3-small")).toBeTruthy();
    const kindListbox = screen.getByRole("listbox", { name: "Kind", hidden: true });
    fireEvent.click(within(kindListbox).getByRole("option", { name: "Chat", hidden: true }));
    expect(within(catalog).getByText("gpt-vision")).toBeTruthy();
    expect(within(catalog).queryByText("text-embedding-3-small")).toBeNull();
  });

  it("UPM-370 shows catalog and pricing loading or errors without sample rows", async () => {
    const stub = createStubApi();
    const client: ApiClient = { ...stub, providers: { ...stub.providers, async catalog() { throw new BrainError(500, "catalog down"); } } };
    renderAt("/settings/models", client);
    await pageSays("Catalog models could not be loaded.");
    const catalogSection = screen.getByRole("region", { name: "Catalog models" });
    expect(within(catalogSection).queryByText("claude-3-7-sonnet")).toBeNull();
    expect(within(catalogSection).getByRole("button", { name: "Retry catalog models" })).toBeTruthy();
  });

  it("UPM-370 estimates, confirms, saves, and displays a running embedding reindex", async () => {
    renderAt("/settings/models", createStubApi());
    const section = await screen.findByRole("region", { name: "Embeddings" });
    expect(await within(section).findByRole("combobox", { name: "Embedding model" })).toBeTruthy();
    expect(await within(section).findByText(/Document size/)).toBeTruthy();
    expect(within(section).getByText(/Estimated cost/)).toBeTruthy();
    expect(within(section).getByText(/Receiving provider/)).toBeTruthy();
    const changeButton = within(section).getByRole("button", { name: "Change embedding model" });
    await waitFor(() => expect((changeButton as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(changeButton);
    const confirm = await screen.findByRole("dialog", { name: "Change embedding model" });
    expect(within(confirm).getByText(/Document size/)).toBeTruthy();
    expect(within(confirm).getByText(/Estimated cost/)).toBeTruthy();
    expect(within(confirm).getByText(/Receiving provider/)).toBeTruthy();
    fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));
    expect(await within(section).findByText(/Reindexing/)).toBeTruthy();
    expect(within(section).getByText(/progress/i)).toBeTruthy();
  });

  it("UPM-370 keeps embeddings read only without settings:manage", async () => {
    const stub = createStubApi();
    await stub.me.viewAs("member");
    renderAt("/settings/models", stub);
    const section = await screen.findByRole("region", { name: "Embeddings" });
    expect(await within(section).findByText("Read only")).toBeTruthy();
    expect(within(section).queryByRole("button", { name: "Change embedding model" })).toBeNull();
  });

  it("UPM-202 puts Models and routes in the navigation for an admin and opens the page", async () => {
    renderAt("/");
    await screen.findByRole("heading", { level: 1, name: "Home" });
    const nav = screen.getByRole("navigation", { name: "Main" });
    const link = within(nav).getByRole("link", { name: "Models and routes" });
    expect(link.getAttribute("href")).toBe("/settings/models");

    act(() => {
      fireEvent.click(link);
    });
    expect(await screen.findByRole("heading", { level: 1, name: "Models and routes" })).toBeTruthy();
    await waitFor(() => {
      expect(within(nav).getByRole("link", { name: "Models and routes" }).getAttribute("aria-current")).toBe("page");
    });
    expect(await screen.findByRole("table", { name: "Routes" })).toBeTruthy();
  });

  it.each(["member", "viewer"] as const)("UPM-51 shows the navigation item to a %s and opens the page", async (role) => {
    const stub = createStubApi();
    await stub.me.viewAs(role);
    renderAt("/", stub);
    await screen.findByRole("heading", { level: 1, name: "Home" });
    const nav = screen.getByRole("navigation", { name: "Main" });
    const link = within(nav).getByRole("link", { name: "Models and routes" });
    expect(link.getAttribute("href")).toBe("/settings/models");
    act(() => {
      fireEvent.click(link);
    });
    expect(await screen.findByRole("table", { name: "Routes" })).toBeTruthy();
  });
});

describe("member routes switch on the Models page", () => {
  const mine: GatewayRoute = {
    id: "route-mine",
    name: "mine",
    scope: "own",
    capability: "chat",
    decision: "",
    usable: false,
    hops: [],
    installed: false,
    visibility: "private",
    team_ids: [],
    team_names: [],
    can_manage: false,
    can_use: false,
    is_owner: true,
  };

  /** A stub whose switch read and sharing read answer as given; "pending" never answers, "failed" refuses, "empty" answers 200 {}. */
  function clientWith(
    memberRoutes: boolean | "pending" | "failed",
    canShare: boolean | "pending" | "failed" | "empty",
  ): ApiClient {
    const stub = createStubApi();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        if (String(input) !== "/api/providers/sharing") return new Response("{}", { status: 404 });
        if (canShare === "pending") return new Promise<Response>(() => {});
        if (canShare === "failed") return Response.json({ error: "gateway" }, { status: 500 });
        if (canShare === "empty") return Response.json({});
        return Response.json({ can_share: canShare });
      }),
    );
    return {
      ...stub,
      async workspace() {
        if (memberRoutes === "pending") return new Promise(() => {});
        if (memberRoutes === "failed") throw new BrainError(500, "workspace");
        return { ...(await stub.workspace()), allow_member_routes: memberRoutes };
      },
      gateway: {
        ...stub.gateway,
        async routes() {
          return [{ ...mine }];
        },
      },
    };
  }

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("hides New route and marks the person's own route off while the switch is off and they may not share", async () => {
    renderAt("/settings/models", clientWith(false, false));
    const table = await screen.findByRole("table", { name: "Routes" });
    await waitFor(() => expect(within(table).getByText("Turned off by your workspace")).toBeTruthy());
    expect(screen.queryByRole("link", { name: "New route" })).toBeNull();
    expect(within(table).queryByText("Inactive")).toBeNull();
    expect(within(table).queryByRole("link", { name: "Edit mine" })).toBeNull();
    expect(within(table).queryByRole("button", { name: "Delete mine" })).toBeNull();
  });

  it.each([
    ["off and may share", false, true],
    ["on and may not share", true, false],
    ["the switch still loading", "pending", false],
    ["the switch failed to load", "failed", false],
    ["sharing still loading", false, "pending"],
    ["sharing failed to load", false, "failed"],
    ["sharing answering 200 without can_share", false, "empty"],
  ] as const)("shows New route with %s", async (_, memberRoutes, canShare) => {
    renderAt("/settings/models", clientWith(memberRoutes, canShare));
    const table = await screen.findByRole("table", { name: "Routes" });
    expect(await screen.findByRole("link", { name: "New route" })).toBeTruthy();
    // Give both reads time to settle; the server decides, so the link stays.
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByRole("link", { name: "New route" })).toBeTruthy();
    expect(within(table).queryByText("Turned off by your workspace")).toBeNull();
  });
});

describe("UPM-595 embedding change status", () => {
  const workerError = "The worker needs UPMO_GATEWAY_URL and UPMO_GATEWAY_KEY.";
  type Reindex = NonNullable<EmbeddingSetting["reindex"]>;
  const failed: Reindex = { state: "failed", account_id: "provider-anthropic", model: "gemini-embedding-2", total: 4, done: 0, error: workerError };

  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
  });

  /** The Embeddings region, once the setting the reads answer in turn (the last one repeats) is on it. */
  async function embeddings(model: string, ...reads: (Reindex | null)[]) {
    const stub = createStubApi();
    let at = 0;
    const client: ApiClient = {
      ...stub,
      embedding: {
        ...stub.embedding,
        async get() {
          return { ...(await stub.embedding.get()), model, reindex: reads[Math.min(at++, reads.length - 1)] ?? null };
        },
      },
    };
    renderAt("/settings/models", client);
    const section = await screen.findByRole("region", { name: "Embeddings" });
    await within(section).findByRole("combobox", { name: "Embedding model" });
    return section;
  }

  const alerts = (section: HTMLElement) => Array.from(section.querySelectorAll<HTMLElement>("[data-tone]"));

  function onlyAlert(section: HTMLElement, tone: string): HTMLElement {
    const found = alerts(section);
    expect(found.map((alert) => alert.getAttribute("data-tone"))).toEqual([tone]);
    return found[0]!;
  }

  it("says a failed change did not happen, with the model and the reason", async () => {
    const alert = onlyAlert(await embeddings("", failed), "critical");
    expect(within(alert).getByText("Embedding model not changed")).toBeTruthy();
    expect(within(alert).getByText(`gemini-embedding-2: ${workerError}`)).toBeTruthy();
    expect(within(alert).queryByText(/Search still uses/)).toBeNull();
  });

  it("says which model search still uses after a failed change", async () => {
    const alert = onlyAlert(await embeddings("old-embed", failed), "critical");
    expect(within(alert).getByText(`gemini-embedding-2: ${workerError}`)).toBeTruthy();
    expect(within(alert).getByText("Search still uses old-embed.")).toBeTruthy();
  });

  it("says the reindex failed when the error is empty", async () => {
    const alert = onlyAlert(await embeddings("", { ...failed, error: "" }), "critical");
    expect(within(alert).getByText("gemini-embedding-2: The reindex failed.")).toBeTruthy();
  });

  it("says a done change succeeded", async () => {
    const alert = onlyAlert(await embeddings("gemini-embedding-2", { ...failed, state: "done", error: "" }), "positive");
    expect(within(alert).getByText("Embedding model changed to gemini-embedding-2.")).toBeTruthy();
  });

  it.each([
    ["a done change the setting has moved on from", { ...failed, state: "done", error: "" }],
    ["no reindex", null],
  ])("shows no alert for %s", async (_, reindex) => {
    expect(alerts(await embeddings("old-embed", reindex))).toEqual([]);
  });

  it("keeps the progress text and shows no alert while running", async () => {
    const section = await embeddings("old-embed", { ...failed, state: "running", done: 1, error: "" });
    expect(within(section).getByText("Reindexing: progress 1 of 4")).toBeTruthy();
    expect(alerts(section)).toEqual([]);
  });

  it("shows the failure when a poll goes from running to failed", async () => {
    const section = await embeddings("", { ...failed, state: "running", error: "" }, failed);
    expect(within(section).getByText("Reindexing: progress 0 of 4")).toBeTruthy();
    expect(await within(section).findByText("Embedding model not changed", {}, { timeout: 3000 })).toBeTruthy();
    expect(within(onlyAlert(section, "critical")).getByText(`gemini-embedding-2: ${workerError}`)).toBeTruthy();
  });
});
