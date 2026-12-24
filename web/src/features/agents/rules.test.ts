import { describe, expect, it } from "vitest";

import { BrainError, type AgentProfile, type ProviderAccount } from "../../app/api";
import { StepUpCanceled, StepUpRefused } from "../../app/passkeys";
import {
  agentProblem,
  changesOf,
  checkCriteriaProblem,
  savePatch,
  choiceOf,
  choiceValue,
  draftOf,
  draftProblem,
  emptyDraft,
  modelChoices,
  nameProblem,
  routeProblem,
  trimmedDraft,
} from "./rules";

const agent: AgentProfile = {
  id: "a1",
  name: "Research",
  description: "d",
  prompt_overlay: "Be brief.",
  route: "deep",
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

describe("agent rules", () => {
  it("asks for a name of 1 to 60 characters", () => {
    expect(nameProblem("")).toBe("Give the agent a name.");
    expect(nameProblem("   ")).toBe("Give the agent a name.");
    expect(nameProblem("é".repeat(60))).toBeNull();
    expect(nameProblem("n".repeat(61))).toBe("The name must be 1 to 60 characters.");
  });

  it("takes a route name or nothing", () => {
    expect(routeProblem("")).toBeNull();
    expect(routeProblem(" fast ")).toBeNull();
    expect(routeProblem("has space")).toBe("The route is not a valid route name.");
    expect(routeProblem("-lead")).toBe("The route is not a valid route name.");
  });

  it("reports the first problem of a draft and none for a good one", () => {
    expect(draftProblem(emptyDraft())).toBe("Give the agent a name.");
    expect(draftProblem({ ...emptyDraft(), name: "a" })).toBeNull();
    expect(draftProblem({ ...emptyDraft(), name: "a", prompt_overlay: "o".repeat(4001) })).toBe(
      "The instructions must be at most 4000 characters.",
    );
    expect(draftProblem({ ...emptyDraft(), name: "a", description: "d".repeat(301) })).toBe(
      "The description must be at most 300 characters.",
    );
  });

  it("trims every text before it is sent", () => {
    expect(trimmedDraft({ ...emptyDraft(), name: " a ", description: " d ", prompt_overlay: " p ", route: " r " })).toEqual({
      name: "a",
      description: "d",
      prompt_overlay: "p",
      route: "r",
      model_provider: "",
      model_id: "",
      enabled: true,
    });
  });

  it("builds a team to workspace patch without team_ids", () => {
    const teamAgent: AgentProfile = {
      ...agent,
      visibility: "team",
      team_ids: ["t1"],
      team_names: ["Finance"],
    };
    expect(savePatch(teamAgent, draftOf(teamAgent), "everyone", ["t1"], true)).toEqual({ visibility: "everyone" });
  });

  it("sends only what changed, and an empty string to clear", () => {
    expect(changesOf(agent, draftOf(agent))).toEqual({});
    expect(changesOf(agent, { ...draftOf(agent), name: " Renamed ", route: "", enabled: false })).toEqual({
      name: "Renamed",
      route: "",
      enabled: false,
    });
    expect(changesOf(agent, { ...draftOf(agent), model_provider: "", model_id: "" })).toEqual({
      model_provider: "",
      model_id: "",
    });
  });

  it("UPM-543 sends only the name when the lists come back in another order", () => {
    const saved: AgentProfile = {
      ...agent,
      plan_approval: "always",
      tool_classes: ["shell", "web"],
      connector_ids: ["github", "slack"],
      knowledge_folder_ids: ["00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"],
      check_criteria: [{ rule: "vat" }],
    };
    const draft = {
      ...draftOf(saved),
      name: "Writer 2",
      tool_classes: ["web", "shell"],
      connector_ids: ["slack", "github"],
      knowledge_folder_ids: ["00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000001"],
      check_criteria: '[ { "rule": "vat" } ]',
    };
    expect(changesOf(saved, draft)).toEqual({ name: "Writer 2" });
    expect(changesOf(saved, { ...draftOf(saved), plan_approval: "risky", tool_classes: [], check_criteria: "[]" })).toEqual({
      plan_approval: "risky",
      tool_classes: [],
      check_criteria: [],
    });
  });

  it("UPM-543 sends nothing when the check criteria come back in another order", () => {
    const saved: AgentProfile = { ...agent, check_criteria: [{ rule: "vat", max: 2 }, { rule: "iban" }] };
    const draft = { ...draftOf(saved), check_criteria: '[{ "rule": "iban" }, { "max": 2, "rule": "vat" }]' };
    expect(changesOf(saved, draft)).toEqual({});
    expect(changesOf(saved, { ...draft, check_criteria: '[{ "rule": "iban" }, { "rule": "iban" }]' })).toEqual({
      check_criteria: [{ rule: "iban" }, { rule: "iban" }],
    });
  });

  it("UPM-543 takes check criteria only as a JSON array of at most 64 items", () => {
    expect(checkCriteriaProblem("{bad")).toBe("The check criteria are not valid JSON.");
    expect(checkCriteriaProblem("{}")).toBe("The check criteria must be a JSON array.");
    expect(checkCriteriaProblem(JSON.stringify(Array.from({ length: 65 }, () => ({}))))).toBe(
      "The check criteria can have at most 64 items.",
    );
    expect(checkCriteriaProblem("[]")).toBeNull();
    expect(checkCriteriaProblem('[{"rule":"vat"}]')).toBeNull();
  });

  it("UPM-543 caps each list at 64 and wants folder UUIDs only from the brain", () => {
    const named = { ...emptyDraft(), name: "a" };
    const many = Array.from({ length: 65 }, (_, i) => `x${i}`);
    expect(draftProblem({ ...named, tool_classes: many })).toBe("Pick at most 64 tool classes.");
    expect(draftProblem({ ...named, connector_ids: many })).toBe("Pick at most 64 connectors.");
    expect(draftProblem({ ...named, knowledge_folder_ids: many })).toBe("Pick at most 64 knowledge folders.");
    expect(draftProblem({ ...named, check_criteria: "{}" })).toBe("The check criteria must be a JSON array.");
    expect(draftProblem({ ...named, tool_classes: many.slice(0, 64) })).toBeNull();
    expect(draftProblem({ ...named, knowledge_folder_ids: ["folder-product"] }, true)).toBe(
      "A knowledge folder is not a valid folder id.",
    );
    expect(draftProblem({ ...named, knowledge_folder_ids: ["folder-product"] }, false)).toBeNull();
    expect(draftProblem({ ...named, knowledge_folder_ids: ["00000000-0000-0000-0000-000000000099"] }, true)).toBeNull();
  });

  it("lists each provider and model once from the accounts", () => {
    const account = (id: string, provider: string, models: string[]): ProviderAccount => ({
      id,
      provider,
      name: id,
      adapter: "openai_compat",
      plan_kind: "metered",
      status: "Connected",
      models,
      usable: models.length > 0,
      usable_models: models,
      visibility: "private",
      team_ids: [],
      team_names: [],
      can_manage: true,
      can_use: true,
      is_owner: true,
    });
    const choices = modelChoices([
      account("a", "OpenAI", ["gpt-x", "meta/llama"]),
      account("b", "OpenAI", ["gpt-x"]),
      account("c", "Nebius", ["gpt-x"]),
    ]);
    expect(choices).toEqual([
      { provider: "OpenAI", model: "gpt-x" },
      { provider: "OpenAI", model: "meta/llama" },
      { provider: "Nebius", model: "gpt-x" },
    ]);
  });

  it("UPM-265 lists only the usable models of the accounts", () => {
    const broken: ProviderAccount = {
      id: "b",
      provider: "Nebius",
      name: "b",
      adapter: "openai_compat",
      plan_kind: "metered",
      status: "Not connected",
      models: ["gpt-x"],
      usable: false,
      usable_models: [],
      visibility: "private",
      team_ids: [],
      team_names: [],
      can_manage: true,
      can_use: true,
      is_owner: true,
    };
    const working: ProviderAccount = { ...broken, id: "w", status: "Connected", usable: true, usable_models: ["gpt-x"] };
    const blocked: ProviderAccount = { ...working, id: "x", can_use: false };
    expect(modelChoices([broken, working, blocked])).toEqual([{ provider: "Nebius", model: "gpt-x" }]);
  });

  it("round-trips a choice whatever the model id holds", () => {
    const choice = { provider: "a::b", model: 'we"ird/model:1' };
    expect(choiceOf(choiceValue(choice))).toEqual(choice);
    expect(choiceOf("not a choice")).toBeNull();
    expect(choiceOf('["only one"]')).toBeNull();
  });

  it("passes on only a sentence the brain wrote", () => {
    expect(agentProblem(new BrainError(409, "An agent with that name already exists."))).toBe(
      "An agent with that name already exists.",
    );
    expect(agentProblem(new BrainError(422, "Give the agent a name."))).toBe("Give the agent a name.");
    expect(agentProblem(new BrainError(500, "boom with secrets"))).toBe("Something went wrong. Try again.");
    expect(agentProblem(new Error("network down"))).toBe("Something went wrong. Try again.");
  });

  it("says the passkey was not accepted when the step-up before a write is refused", () => {
    expect(agentProblem(new StepUpRefused())).toBe("That passkey was not accepted. Use a passkey saved for this account.");
  });

  it("UPM-532 8.j says nothing was changed when the step-up before a write is canceled", () => {
    expect(agentProblem(new StepUpCanceled())).toBe("Nothing was changed.");
  });
});
