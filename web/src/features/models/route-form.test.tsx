import { createMemoryHistory } from "@tanstack/react-router";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { App } from "../../App";
import { createStubApi, type ApiClient, type GatewayRoute, type RouteHopInput, type RouteUpdate } from "../../app/api";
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

/** A stub whose routes are the given list and whose saves are recorded and answered with fresh link ids. */
function clientWith(routes: GatewayRoute[]) {
  const stub = createStubApi();
  const saves: RouteUpdate[] = [];
  let next = 100;
  const client: ApiClient = {
    ...stub,
    gateway: {
      ...stub.gateway,
      async routes() {
        return clone(routes);
      },
      async updateRoute(id, input) {
        saves.push(clone(input));
        const route = routes.find((item) => item.id === id)!;
        route.name = input.name;
        route.hops = input.hops.map((item) => {
          const old = "link_id" in item ? route.hops.find((hop) => hop.link_id === item.link_id)! : undefined;
          if (old) return { ...old, position: item.position };
          next += 1;
          return { position: item.position, adapter: "x", model: "model" in item ? item.model : "", weight: 1, retry: 0, account_id: "account_id" in item ? item.account_id : "", link_id: `link-${next}`, unavailable: false };
        });
        return clone(route);
      },
    },
  };
  return { client, saves };
}

describe("UPM-477 route form", () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    cleanup();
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
    await screen.findByText("Route saved.");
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
