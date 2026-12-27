import { describe, expect, it } from "vitest";

import type { AgentProfile, ProviderAccount } from "../../app/api";
import type { GatewayRoute } from "../models/types";
import {
  AUTO,
  autoPicks,
  chatPicks,
  chatRoutes,
  loadPicks,
  modelChoices,
  modelDescription,
  pickableAgents,
  validPicks,
} from "./picks";

const account = (id: string, provider: string, over: Partial<ProviderAccount> = {}): ProviderAccount => ({
  id,
  provider,
  name: `${provider} account`,
  adapter: "openai_compat",
  plan_kind: "metered",
  status: "Connected",
  models: ["m1"],
  usable: true,
  usable_models: ["m1"],
  visibility: "private",
  team_ids: [],
  team_names: [],
  can_manage: true,
  can_use: true,
  is_owner: true,
  ...over,
});

const route = (name: string, over: Partial<GatewayRoute> = {}): GatewayRoute => ({
  name,
  scope: "global",
  capability: "chat",
  decision: "",
  usable: true,
  hops: [],
  installed: true,
  visibility: "everyone",
  team_ids: [],
  team_names: [],
  can_manage: false,
  is_owner: false,
  ...over,
});

const agent = (id: string, over: Partial<AgentProfile> = {}): AgentProfile => ({
  id,
  name: id,
  description: "",
  prompt_overlay: "",
  route: "",
  model_provider: "",
  model_id: "",
  enabled: true,
  usable: true,
  visibility: "private",
  team_ids: [],
  team_names: [],
  can_use: true,
  can_manage: true,
  ...over,
});

describe("UPM-265 picker filters", () => {
  it("offers only the usable models of the accounts", () => {
    const accounts = [
      account("a1", "openai", { models: ["m1", "m2"], usable_models: ["m1", "m2"] }),
      account("a2", "anthropic", { status: "Not connected", usable: false, usable_models: [], models: ["claude"] }),
    ];
    expect(modelChoices(accounts).map((choice) => choice.model)).toEqual(["m1", "m2"]);
    // The pin still carries the account the model came from.
    expect(modelChoices(accounts)[0]).toMatchObject({ account_id: "a1", provider: "openai" });
  });

  it("UPM-370 excludes embedding models and retains chat input and reasoning labels", () => {
    const choices = modelChoices([
      account("a1", "openai", {
        models: ["gpt-vision", "text-embedding-3-small"],
        usable_models: ["gpt-vision", "text-embedding-3-small"],
        enabled_models: [
          { id: "gpt-vision", listed: true, retired: false, kind: "chat", inputs: ["text", "image"], reasoning: true },
          { id: "text-embedding-3-small", listed: true, retired: false, kind: "embedding", inputs: ["text"], reasoning: false },
        ] as ProviderAccount["enabled_models"],
      }),
    ]);

    expect(choices).toEqual([
      expect.objectContaining({ model: "gpt-vision", inputs: ["text", "image"], reasoning: true }),
    ]);
  });

  it("offers chat and stream routes that are usable, and marks the rest inactive", () => {
    const routes = [
      route("chat"),
      route("chat-stream", { capability: "stream" }),
      route("embed", { capability: "embed" }),
      route("decide", { capability: "decide", decision: "yesno" }),
      route("dead", { usable: false }),
    ];
    expect(chatRoutes(routes).map((item) => item.name)).toEqual(["chat", "chat-stream"]);
  });

  it("offers enabled agents whose model or route resolves, and no others", () => {
    const agents = [
      agent("working"),
      agent("broken", { usable: false }),
      agent("off", { enabled: false }),
      agent("off-and-broken", { enabled: false, usable: false }),
      agent("managed-not-on-team", { can_use: false }),
    ];
    expect(pickableAgents(agents).map((item) => item.id)).toEqual(["working"]);
  });

  it("returns a remembered pick to Auto when it is no longer offered", () => {
    const agents = [agent("working"), agent("broken", { usable: false })];
    const routes = [route("chat"), route("dead", { usable: false })];
    const models = modelChoices([
      account("a1", "openai"),
      account("a2", "anthropic", { usable: false, usable_models: [] }),
      account("a3", "openai", { can_use: false }),
    ]);
    // The page hands the filtered lists over, exactly as the pickers show them.
    const valid = (target: string) => validPicks({ agent: "broken", target }, pickableAgents(agents), chatRoutes(routes), models);
    // A removed model, a removed route, an unknown prefix and an empty target are Auto.
    for (const target of ["a2/m1", "route:dead", "route:gone", "model:a1/m1", "chat", ""]) {
      expect(valid(target)).toEqual(autoPicks);
    }
    // A model or a route still offered stays.
    expect(valid("a1/m1")).toEqual({ agent: AUTO, target: "a1/m1" });
    expect(valid("route:chat")).toEqual({ agent: AUTO, target: "route:chat" });
  });
});

describe("UPM-478 one target", () => {
  const models = modelChoices([account("a1", "openai")]);

  it("sends a route target as the route alone and a model target as the pin alone", () => {
    expect(chatPicks({ agent: "ag", target: "route:e2e-main" }, models)).toEqual({ agent_id: "ag", route: "e2e-main" });
    expect(chatPicks({ agent: AUTO, target: "a1/m1" }, models)).toEqual({ pin: { account_id: "a1", model: "m1" } });
    expect(chatPicks(autoPicks, models)).toEqual({});
  });

  it("reads a stored target that is absent, null, empty or not a string as Auto", () => {
    for (const stored of [{ agent: "ag" }, { agent: "ag", target: null }, { agent: "ag", target: "" }, { agent: "ag", target: 7 }]) {
      localStorage.setItem("upmo.chat.picks", JSON.stringify(stored));
      expect(loadPicks()).toEqual({ agent: "ag", target: AUTO });
    }
    localStorage.setItem("upmo.chat.picks", JSON.stringify({ agent: "ag", target: "route:fast" }));
    expect(loadPicks()).toEqual({ agent: "ag", target: "route:fast" });
    localStorage.clear();
  });
});

describe("modelDescription", () => {
  const sharedAccount: ProviderAccount = {
    id: "account-1",
    provider: "openai",
    name: "Shared models",
    adapter: "openai_compat",
    plan_kind: "local",
    status: "Connected",
    models: ["gpt-x"],
    usable: true,
    usable_models: ["gpt-x"],
    visibility: "everyone",
    team_ids: [],
    team_names: [],
    can_manage: false,
    can_use: true,
    is_owner: false,
  };

  it("labels a workspace account and a team account, and leaves a personal one as its name", () => {
    const workspace = modelChoices([sharedAccount])[0];
    const team = modelChoices([
      { ...sharedAccount, visibility: "team", team_ids: ["team-1"], team_names: ["Finance", "Ops"] },
    ])[0];
    const unnamedTeam = modelChoices([
      { ...sharedAccount, visibility: "team", team_ids: ["team-1"], team_names: [] },
    ])[0];
    const personal = modelChoices([{ ...sharedAccount, visibility: "private", can_manage: true }])[0];

    expect(modelDescription(workspace)).toBe("Shared models (workspace)");
    expect(modelDescription(team)).toBe("Shared models (Finance, Ops)");
    expect(modelDescription(unnamedTeam)).toBe("Shared models (team)");
    expect(modelDescription(personal)).toBe("Shared models");
  });

  it("offers a model only when the person may use the account and it has a usable model", () => {
    const blocked = { ...sharedAccount, id: "blocked", can_use: false };
    const empty = { ...sharedAccount, id: "empty", usable_models: [] };
    expect(modelChoices([blocked, empty]).map((choice) => choice.account_id)).toEqual([]);
    expect(modelChoices([sharedAccount]).map((choice) => choice.model)).toEqual(["gpt-x"]);
  });
});
