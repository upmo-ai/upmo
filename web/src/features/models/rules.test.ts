import { describe, expect, it } from "vitest";

import type { ProviderAccount } from "../../app/api";
import { chatValue, defaultRoutes, modelRows, roleLine } from "./rules";
import { sampleRoutes } from "../../test/models-sample";

function account(over: Partial<ProviderAccount>): ProviderAccount {
  return {
    id: "a1",
    provider: "openai",
    name: "Own",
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
  };
}

describe("UPM-483 models rules", () => {
  it("UPM-483 lists usable models first and says why the others cannot be used", () => {
    const rows = modelRows([
      account({ id: "off", name: "Offline", status: "Offline", models: ["o1"], usable: false, usable_models: [] }),
      account({ id: "own", name: "Own", models: ["embed", "m1"], usable_models: ["m1"] }),
      account({ id: "team", name: "Team", visibility: "team", can_use: false, models: ["t1"], usable: false, usable_models: [] }),
    ]);
    expect(rows.map((row) => [row.model, row.usable, row.reason])).toEqual([
      ["m1", true, ""],
      ["o1", false, "Offline"],
      ["embed", false, "Not a chat model"],
      ["t1", false, "You cannot use this account"],
    ]);
  });

  it("UPM-483 offers only usable chat routes the person may use, with an id", () => {
    const routes = [
      { ...sampleRoutes[0]!, id: "r1", can_use: true },
      { ...sampleRoutes[0]!, id: "r2", name: "no-use", can_use: false },
      { ...sampleRoutes[0]!, id: "r3", name: "dead", usable: false, can_use: true },
      { ...sampleRoutes[1]!, id: "r4", can_use: true },
    ];
    expect(defaultRoutes(routes).map((route) => route.id)).toEqual(["r1"]);
  });

  it("UPM-483 reads the picker value and the roles strip from the roles", () => {
    const name = (id: string) => (id === "a1" ? "Own" : id);
    const automatic = { role: "chat", source: "automatic", state: "ready", route: { id: "r1", name: "chat" }, model: null } as const;
    expect(chatValue(automatic)).toBe("automatic");
    expect(roleLine(automatic, name)).toBe("Chat: Default (automatic), route chat");
    const saved = { role: "chat", source: "saved", state: "ready", route: null, model: { account_id: "a1", model_id: "m1" } } as const;
    expect(chatValue(saved)).toBe("model:a1/m1");
    expect(roleLine(saved, name)).toBe("Chat: m1 on Own");
    const stale = { role: "chat", source: "saved", state: "stale", route: null, model: null } as const;
    expect(chatValue(stale)).toBeNull();
    expect(roleLine(stale, name)).toBe("Chat: your saved choice is no longer available");
    expect(roleLine({ role: "chat", source: "automatic", state: "no_usable_model", route: null, model: null }, name)).toBe(
      "Chat: Default (automatic), No usable model",
    );
    expect(roleLine({ role: "summarize", source: "reply", state: "same_as_reply", route: null, model: null }, name)).toBe(
      "Summarize: same as the reply",
    );
    expect(
      roleLine({ role: "memory_embed", source: "configured", state: "memory_off", route: null, model: null }, name),
    ).toBe("Memory embed: memory is off");
    expect(roleLine({ role: "memory_embed", source: "configured", state: "no_usable_model", route: null, model: null }, name)).toBe("Memory embed: No usable model");
    expect(roleLine({ role: "memory_embed", source: "configured", state: "ready", route: null, model: { account_id: "a1", model_id: "m1" } }, name)).toBe("Memory embed: m1 on Own");
    expect(
      roleLine({ role: "memory_extract", source: "configured", state: "route_missing", route: { id: null, name: "memory-extract" }, model: null }, name),
    ).toBe("Memory extract: route memory-extract is missing");
  });
});
