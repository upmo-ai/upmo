import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { App } from "../../App";
import {
  BrainError,
  type ApiClient,
  type GatewayRoute,
  type ProviderAccount,
  type RouteCreate,
  type RouteHopInput,
  type RouteShare,
  type RouteUpdate,
} from "../../app/api";
import { createStubApi } from "../../test/stub-api";
import { StepUpRefused } from "../../app/passkeys";
import { AppProviders } from "../../theme";
import { buildRouteHops, type StepRow } from "./route-form";

const clone = <T,>(value: T): T => JSON.parse(JSON.stringify(value)) as T;

function renderAt(path: string, client: ApiClient) {
  const history = createMemoryHistory({ initialEntries: [path] });
  render(
    <AppProviders>
      <App history={history} client={client} />
    </AppProviders>,
  );
  return history;
}

const mine: GatewayRoute = {
  id: "route-mine",
  name: "mine",
  scope: "global",
  capability: "chat",
  decision: "",
  usable: true,
  hops: [
    { position: 1, adapter: "anthropic", model: "claude-3-7-sonnet", weight: 2, retry: 1, account_id: "provider-anthropic", link_id: "link-1", unavailable: false },
    { position: 2, adapter: "ollama", model: "llama3.3:70b", weight: 1, retry: 0, account_id: "provider-ollama", link_id: "link-2", unavailable: false },
  ],
  installed: false,
  visibility: "private",
  team_ids: [],
  team_names: [],
  can_manage: true,
  is_owner: true,
};

/** A stub whose routes are the given list and whose writes are recorded and answered with fresh link ids. */
function clientWith(routes: GatewayRoute[], refusal?: Error) {
  const stub = createStubApi();
  const saves: RouteUpdate[] = [];
  const creates: RouteCreate[] = [];
  const shares: RouteShare[] = [];
  const removed: string[] = [];
  let next = 100;
  const stored = (route: GatewayRoute, items: RouteHopInput[]) =>
    items.map((item) => {
      const old = "link_id" in item ? route.hops.find((hop) => hop.link_id === item.link_id)! : undefined;
      if (old) return { ...old, position: item.position };
      next += 1;
      return {
        position: item.position,
        adapter: "x",
        model: "model" in item ? item.model : "",
        weight: 1,
        retry: 0,
        account_id: "account_id" in item ? item.account_id : "",
        link_id: `link-${next}`,
        unavailable: false,
      };
    });
  const client: ApiClient = {
    ...stub,
    gateway: {
      ...stub.gateway,
      async routes() {
        return clone(routes);
      },
      async createRoute(input) {
        creates.push(clone(input));
        if (refusal) throw refusal;
        const made: GatewayRoute = {
          id: "route-made",
          name: input.name,
          scope: "own",
          capability: input.capability,
          decision: input.decision,
          usable: true,
          hops: [],
          installed: false,
          visibility: "private",
          team_ids: [],
          team_names: [],
          can_manage: true,
          is_owner: true,
        };
        made.hops = stored(made, input.hops);
        routes.push(made);
        return clone(made);
      },
      async updateRoute(id, input) {
        saves.push(clone(input));
        if (refusal) throw refusal;
        const route = routes.find((item) => item.id === id)!;
        route.name = input.name;
        route.hops = stored(route, input.hops);
        return clone(route);
      },
      async shareRoute(id, share) {
        shares.push(clone(share));
        if (refusal) throw refusal;
        const route = routes.find((item) => item.id === id)!;
        route.visibility = share.visibility;
        route.team_ids = [...share.team_ids];
        return clone(route);
      },
      async removeRoute(id) {
        removed.push(id);
        if (refusal) throw refusal;
        routes.splice(
          routes.findIndex((item) => item.id === id),
          1,
        );
      },
    },
  };
  return { client, saves, creates, shares, removed };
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

/** The text shows in a toast and nowhere else on the page. */
async function toastSays(text: string) {
  await waitFor(() => expect(within(toaster()).getByText(text)).toBeTruthy());
  expect(screen.getAllByText(text)).toHaveLength(1);
}

/** Picks a model in a step row's searchable picker. */
async function pickModel(step: number, option: string) {
  act(() => {
    fireEvent.click(screen.getByRole("combobox", { name: `Step ${step}` }));
  });
  const listbox = await waitFor(() => screen.getByRole("listbox", { name: `Step ${step}`, hidden: true }));
  const choice = await waitFor(() => within(listbox).getByRole("option", { name: option, hidden: true }));
  act(() => {
    fireEvent.click(choice);
  });
}

/** The brain's answer to GET /api/providers/sharing, the only call the form makes with fetch. */
function sharingAnswers(canShare: boolean) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      if (String(input) === "/api/providers/sharing") return Response.json({ can_share: canShare });
      return new Response("{}", { status: 404 });
    }),
  );
}

describe("UPM-477 route form", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("UPM-477 buildRouteHops sends a kept step as link id and position only, a new or changed one as account, model and position", () => {
    const kept: StepRow = { key: "link-1", link_id: "link-1", account_id: "acc-1", model: "m1", unavailable: false };
    const hidden: StepRow = { key: "link-2", link_id: "link-2", account_id: "", model: "", unavailable: true };
    const changed: StepRow = { key: "link-3", link_id: null, account_id: "acc-2", model: "m2", unavailable: false };
    const added: StepRow = { key: "new-1", link_id: null, account_id: "acc-3", model: "m3", unavailable: false };
    const removed: StepRow = { key: "link-4", link_id: "link-4", account_id: "acc-4", model: "m4", unavailable: false };
    const rows = [kept, hidden, changed, added, removed];

    // Shown order after moving the hidden step to the top and removing the last row.
    const shown = [hidden, kept, changed, added];
    const hops: RouteHopInput[] = buildRouteHops(shown);
    expect(hops).toEqual([
      { link_id: "link-2", position: 1 },
      { link_id: "link-1", position: 2 },
      { account_id: "acc-2", model: "m2", position: 3 },
      { account_id: "acc-3", model: "m3", position: 4 },
    ]);
    expect(hops.map((hop) => Object.keys(hop).sort())).toEqual([
      ["link_id", "position"],
      ["link_id", "position"],
      ["account_id", "model", "position"],
      ["account_id", "model", "position"],
    ]);
    expect(hops.some((hop) => "link_id" in hop && hop.link_id === "link-4")).toBe(false);
    expect(buildRouteHops(rows).map((hop) => hop.position)).toEqual([1, 2, 3, 4, 5]);
  });

  it("UPM-477 a second save with no edits sends kept steps only", async () => {
    const { client, saves } = clientWith([clone(mine)]);
    renderAt("/settings/models/routes/route-mine/edit", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Edit route mine" })).toBeTruthy();

    // Change step 2 to another model: it goes out as a new step.
    const listbox = await waitFor(() => screen.getByRole("listbox", { name: "Step 2", hidden: true }));
    await waitFor(() => within(listbox).getByRole("option", { name: "claude-3-5-haiku on Anthropic Claude", hidden: true }));
    act(() => {
      fireEvent.click(within(listbox).getByRole("option", { name: "claude-3-5-haiku on Anthropic Claude", hidden: true }));
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await toastSays("Route saved.");
    expect(saves[0]).toEqual({
      name: "mine",
      hops: [
        { link_id: "link-1", position: 1 },
        { account_id: "provider-anthropic", model: "claude-3-5-haiku", position: 2 },
      ],
    });

    // Nothing changed since: the second save keeps both steps by their link ids, the new one included.
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await waitFor(() => expect(saves).toHaveLength(2));
    expect(saves[1]).toEqual({
      name: "mine",
      hops: [
        { link_id: "link-1", position: 1 },
        { link_id: "link-101", position: 2 },
      ],
    });
    expect(Object.keys(saves[1]!).sort()).toEqual(["hops", "name"]);
  });

  it("UPM-477 moving a step up saves the new order with positions 1..n", async () => {
    const { client, saves } = clientWith([clone(mine)]);
    renderAt("/settings/models/routes/route-mine/edit", client);
    const steps = await screen.findByRole("list", { name: "Steps" });
    expect(within(steps).queryByRole("button", { name: "Move step 1 up" })).toBeNull();
    expect(within(steps).queryByRole("button", { name: "Move step 2 down" })).toBeNull();
    act(() => {
      fireEvent.click(within(steps).getByRole("button", { name: "Move step 2 up" }));
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]!.hops).toEqual([
      { link_id: "link-2", position: 1 },
      { link_id: "link-1", position: 2 },
    ]);
  });

  it("UPM-477 an unavailable step can be moved or removed, never edited", async () => {
    const hidden: GatewayRoute = {
      ...clone(mine),
      id: "route-hidden",
      name: "hidden",
      hops: [
        { position: 1, adapter: "anthropic", model: "claude-3-7-sonnet", weight: 1, retry: 0, account_id: "provider-anthropic", link_id: "link-1", unavailable: false },
        { position: 2, adapter: "", model: "", weight: 1, retry: 0, link_id: "link-2", unavailable: true },
        { position: 3, adapter: "ollama", model: "llama3.3:70b", weight: 1, retry: 0, account_id: "provider-ollama", link_id: "link-3", unavailable: false },
      ],
    };
    const { client, saves } = clientWith([hidden]);
    renderAt("/settings/models/routes/route-hidden/edit", client);
    const steps = await screen.findByRole("list", { name: "Steps" });
    const row = within(steps).getAllByRole("listitem")[1]!;
    expect(within(row).getByText("Unavailable step")).toBeTruthy();
    expect(within(row).queryByRole("combobox")).toBeNull();
    expect(within(row).getByRole("button", { name: "Move step 2 up" })).toBeTruthy();
    expect(within(row).getByRole("button", { name: "Move step 2 down" })).toBeTruthy();
    expect(within(row).getByRole("button", { name: "Remove step 2" })).toBeTruthy();

    // Moved, it is still sent back as the stored step it is.
    act(() => {
      fireEvent.click(within(row).getByRole("button", { name: "Move step 2 up" }));
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]!.hops).toEqual([
      { link_id: "link-2", position: 1 },
      { link_id: "link-1", position: 2 },
      { link_id: "link-3", position: 3 },
    ]);
  });

  it("UPM-477 does not save over a route whose steps changed since it opened", async () => {
    const stored = clone(mine);
    const { client, saves } = clientWith([stored]);
    renderAt("/settings/models/routes/route-mine/edit", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Edit route mine" })).toBeTruthy();

    // Someone else replaced step 2 while the form was open.
    stored.hops = [
      stored.hops[0]!,
      { position: 2, adapter: "anthropic", model: "claude-3-5-haiku", weight: 1, retry: 0, account_id: "provider-anthropic", link_id: "link-9", unavailable: false },
    ];
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    expect(await screen.findByText("This route changed since you opened it. Review the steps and save again.")).toBeTruthy();
    expect(saves).toHaveLength(0);
    expect(screen.queryByText("Route saved.")).toBeNull();
    await waitFor(() => {
      const step2 = screen.getByRole("combobox", { name: "Step 2" }) as HTMLInputElement;
      expect(step2.value).toBe("claude-3-5-haiku on Anthropic Claude");
    });
  });

  it("UPM-477 does not save over a route renamed since it opened", async () => {
    const stored = clone(mine);
    const { client, saves } = clientWith([stored]);
    renderAt("/settings/models/routes/route-mine/edit", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Edit route mine" })).toBeTruthy();

    // The steps are untouched; only the name changed.
    stored.name = "renamed";
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    expect(await screen.findByText("This route changed since you opened it. Review the steps and save again.")).toBeTruthy();
    expect(saves).toHaveLength(0);
    expect(screen.queryByText("Route saved.")).toBeNull();
    await waitFor(() => expect((screen.getByRole("textbox", { name: "Name" }) as HTMLInputElement).value).toBe("renamed"));
  });

  it("says nothing was saved when the route is gone", async () => {
    const routes = [clone(mine)];
    const { client, saves } = clientWith(routes);
    renderAt("/settings/models/routes/route-mine/edit", client);
    expect(await screen.findByRole("heading", { level: 1, name: "Edit route mine" })).toBeTruthy();

    // Someone else deleted the route while the form was open.
    routes.splice(0, 1);
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    expect(await screen.findByText("This route no longer exists.")).toBeTruthy();
    expect(saves).toHaveLength(0);
    expect(screen.queryByText("Route saved.")).toBeNull();
    expect(toaster().children).toHaveLength(0);
  });

  it("UPM-477 a refusal shows the server text and keeps the form", async () => {
    const refusal = new BrainError(422, "A kept step takes only its position.");
    const { client, saves } = clientWith([clone(mine)], refusal);
    renderAt("/settings/models/routes/route-mine/edit", client);
    const steps = await screen.findByRole("list", { name: "Steps" });
    act(() => {
      fireEvent.click(within(steps).getByRole("button", { name: "Move step 2 up" }));
    });
    const before = (screen.getByRole("combobox", { name: "Step 1" }) as HTMLInputElement).value;
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await pageSays("A kept step takes only its position.");
    expect(toaster().children).toHaveLength(0);
    expect(saves).toHaveLength(1);
    expect((screen.getByRole("combobox", { name: "Step 1" }) as HTMLInputElement).value).toBe(before);
    expect(screen.queryByText("Route saved.")).toBeNull();
  });

  it("UPM-510 says the passkey was not accepted when the step-up before a route save is refused", async () => {
    const { client, saves } = clientWith([clone(mine)], new StepUpRefused());
    renderAt("/settings/models/routes/route-mine/edit", client);
    const steps = await screen.findByRole("list", { name: "Steps" });
    act(() => {
      fireEvent.click(within(steps).getByRole("button", { name: "Move step 2 up" }));
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await pageSays("That passkey was not accepted. Use a passkey saved for this account.");
    expect(toaster().children).toHaveLength(0);
    expect(saves).toHaveLength(1);
    expect(screen.queryByText("Could not save the route.")).toBeNull();
  });

  it("UPM-510 says the passkey was not accepted when the step-up before a route share is refused", async () => {
    sharingAnswers(true);
    const { client, shares } = clientWith([clone(mine)], new StepUpRefused());
    renderAt("/settings/models/routes/route-mine/edit", client);
    const everyone = await screen.findByRole("radio", { name: "Everyone" });
    act(() => {
      fireEvent.click(everyone);
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save sharing" }));
    });
    await pageSays("That passkey was not accepted. Use a passkey saved for this account.");
    expect(toaster().children).toHaveLength(0);
    expect(shares).toEqual([{ visibility: "everyone", team_ids: [] }]);
    expect(screen.queryByText("Could not share the route.")).toBeNull();
  });

  it("says sharing was saved in a toast", async () => {
    sharingAnswers(true);
    const { client, shares } = clientWith([clone(mine)]);
    renderAt("/settings/models/routes/route-mine/edit", client);
    const everyone = await screen.findByRole("radio", { name: "Everyone" });
    act(() => {
      fireEvent.click(everyone);
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save sharing" }));
    });
    await toastSays("Sharing saved.");
    expect(shares).toEqual([{ visibility: "everyone", team_ids: [] }]);
  });

  it("UPM-477 create sends chat and no decision, edit sends neither", async () => {
    const { client, creates, saves } = clientWith([clone(mine)]);
    renderAt("/settings/models/routes/new", client);
    expect(await screen.findByRole("heading", { level: 1, name: "New route" })).toBeTruthy();
    act(() => {
      fireEvent.change(screen.getByRole("textbox", { name: "Name" }), { target: { value: "spare" } });
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Add step" }));
    });
    await pickModel(1, "claude-3-5-haiku on Anthropic Claude");
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await waitFor(() => expect(creates).toHaveLength(1));
    expect(creates[0]).toEqual({
      name: "spare",
      capability: "chat",
      decision: "",
      hops: [{ account_id: "provider-anthropic", model: "claude-3-5-haiku", position: 1 }],
    });
    expect(Object.keys(creates[0]!).sort()).toEqual(["capability", "decision", "hops", "name"]);
    cleanup();

    renderAt("/settings/models/routes/route-mine/edit", client);
    const steps = await screen.findByRole("list", { name: "Steps" });
    act(() => {
      fireEvent.click(within(steps).getByRole("button", { name: "Move step 2 up" }));
    });
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
    });
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(Object.keys(saves[0]!).sort()).toEqual(["hops", "name"]);
  });

  it("UPM-477 share offers only what the server allows", async () => {
    sharingAnswers(false);
    const first = clientWith([clone(mine)]);
    renderAt("/settings/models/routes/route-mine/edit", first.client);
    expect(await screen.findByRole("button", { name: "Save" })).toBeTruthy();
    // The block renders nothing either way until the answer lands, so let the "no" arrive and render first.
    await waitFor(() => expect(vi.mocked(fetch)).toHaveBeenCalledWith("/api/providers/sharing", expect.anything()));
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    expect(screen.queryByRole("button", { name: "Save sharing" })).toBeNull();
    for (const option of ["Only me", "Teams", "Everyone"]) {
      expect(screen.queryByRole("radio", { name: option })).toBeNull();
    }
    cleanup();

    // A route someone else owns: it can be shared further, never taken private here.
    sharingAnswers(true);
    const theirs: GatewayRoute = { ...clone(mine), id: "route-theirs", name: "theirs", is_owner: false, visibility: "everyone" };
    const second = clientWith([theirs]);
    renderAt("/settings/models/routes/route-theirs/edit", second.client);
    expect(await screen.findByRole("button", { name: "Save sharing" })).toBeTruthy();
    expect(screen.queryByRole("radio", { name: "Only me" })).toBeNull();
    expect(screen.getByRole("radio", { name: "Teams" })).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Everyone" })).toBeTruthy();
    cleanup();

    sharingAnswers(true);
    const third = clientWith([clone(mine)]);
    renderAt("/settings/models/routes/route-mine/edit", third.client);
    expect(await screen.findByRole("radio", { name: "Only me" })).toBeTruthy();
    act(() => {
      fireEvent.click(screen.getByRole("radio", { name: "Teams" }));
    });
    const sharing = () => screen.getByRole("button", { name: "Save sharing" }) as HTMLButtonElement;
    await waitFor(() => expect(sharing().disabled).toBe(true));
    act(() => {
      fireEvent.click(screen.getByRole("checkbox", { name: "Finance" }));
    });
    expect(sharing().disabled).toBe(false);
    act(() => {
      fireEvent.click(sharing());
    });
    await waitFor(() => expect(third.shares).toEqual([{ visibility: "team", team_ids: ["finance"] }]));
  });

  it("UPM-477 the step picker lists only usable models", async () => {
    const stub = createStubApi();
    const base = (await stub.providers.list())[0]!;
    const accounts: ProviderAccount[] = [
      { ...base, id: "open", name: "Open", provider: "openai", models: ["m-open"], usable_models: ["m-open"], usable: true, can_use: true },
      { ...base, id: "shut", name: "Shut", provider: "openai", models: ["m-shut"], usable_models: ["m-shut"], usable: true, can_use: false },
    ];
    const client: ApiClient = { ...stub, providers: { ...stub.providers, async list() { return clone(accounts); } } };
    renderAt("/settings/models/routes/new", client);
    expect(await screen.findByRole("heading", { level: 1, name: "New route" })).toBeTruthy();
    act(() => {
      fireEvent.click(screen.getByRole("button", { name: "Add step" }));
    });
    act(() => {
      fireEvent.click(screen.getByRole("combobox", { name: "Step 1" }));
    });
    const listbox = await waitFor(() => screen.getByRole("listbox", { name: "Step 1", hidden: true }));
    await waitFor(() => expect(within(listbox).getAllByRole("option", { hidden: true })).toHaveLength(1));
    expect(within(listbox).getAllByRole("option", { hidden: true }).map((option) => option.textContent)).toEqual([
      "m-open on Open",
    ]);
  });

  it("UPM-477 the edit page refuses an installed, unmanageable or unknown route", async () => {
    const installed: GatewayRoute = { ...clone(mine), id: "route-installed", name: "house", installed: true };
    const shared: GatewayRoute = { ...clone(mine), id: "route-shared", name: "theirs", can_manage: false, is_owner: false, visibility: "everyone" };
    for (const id of ["route-installed", "route-shared", "route-gone"]) {
      const { client, saves } = clientWith([installed, shared]);
      renderAt(`/settings/models/routes/${id}/edit`, client);
      expect(await screen.findByText("You cannot edit this route.")).toBeTruthy();
      expect(screen.getByRole("link", { name: "Back to Models and routes" }).getAttribute("href")).toBe("/settings/models");
      expect(screen.queryByRole("textbox", { name: "Name" })).toBeNull();
      expect(screen.queryByRole("list", { name: "Steps" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
      for (const share of ["Only me", "Teams", "Everyone"]) expect(screen.queryByRole("radio", { name: share })).toBeNull();
      expect(screen.queryByRole("button", { name: "Save sharing" })).toBeNull();
      expect(saves).toHaveLength(0);
      cleanup();
    }
  });
});

describe("member routes switch on the New route page", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  function newRouteWith(memberRoutes: boolean, canShare: boolean) {
    const { client } = clientWith([]);
    sharingAnswers(canShare);
    renderAt("/settings/models/routes/new", {
      ...client,
      async workspace() {
        return { ...(await client.workspace()), allow_member_routes: memberRoutes };
      },
    });
  }

  it("says member routes are off and shows no form while off and the person may not share", async () => {
    newRouteWith(false, false);
    expect(await screen.findByRole("heading", { level: 1, name: "New route" })).toBeTruthy();
    expect(await screen.findByText("Your workspace has turned off member routes.")).toBeTruthy();
    expect(screen.queryByRole("textbox", { name: "Name" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it.each([
    ["off and may share", false, true],
    ["on and may not share", true, false],
  ])("shows the form with the switch %s", async (_, memberRoutes, canShare) => {
    newRouteWith(memberRoutes, canShare);
    expect(await screen.findByRole("heading", { level: 1, name: "New route" })).toBeTruthy();
    await waitFor(() => expect(vi.mocked(fetch)).toHaveBeenCalledWith("/api/providers/sharing", expect.anything()));
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByRole("textbox", { name: "Name" })).toBeTruthy();
    expect(screen.queryByText("Your workspace has turned off member routes.")).toBeNull();
  });
});
