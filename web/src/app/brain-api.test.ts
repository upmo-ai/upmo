import { afterEach, describe, expect, it, vi } from "vitest";

import { parseLine } from "../features/chat/stream";
import { BrainError } from "./api";
import {
  causeSentence,
  createBrainApi,
  providerAddBody,
  priceOverrideBody,
  providerChangeBody,
  providerTestBody,
  shareBody,
  toAgent,
  toApproval,
  toArtifactDiff,
  toArtifactRecord,
  toCatalogModel,
  toChat,
  toChatLine,
  toChatSummary,
  toEvent,
  toGatewayRoute,
  toKnowledgeFolder,
  toKnowledgeSource,
  toModelRole,
  toMember,
  toModelPricing,
  toNotification,
  toProvider,
  toProviderUses,
  toSeenModel,
  toTask,
  toTaskShare,
  toTeam,
  toTestResult,
  toVendor,
} from "./brain-api";
import type { ShareGrant } from "../features/identity/types";

const head = {
  id: "01990000-0000-7000-8000-000000000001",
  title: "Sort the morning mail",
  status: "Working",
  phase: "Planning",
  spent_micro_usd: 2_100_000,
  budget_micro_usd: 5_000_000,
  updated_at: "2026-11-08T09:00:00Z",
};

describe("toTask", () => {
  it("passes status and phase through and writes the money as the stub does", () => {
    expect(toTask(head)).toEqual({
      id: head.id,
      title: head.title,
      status: "Working",
      phase: "Planning",
      result: "",
      detail: "",
      runner_owned: false,
      can_control: false,
      can_edit: false,
      agent_id: null,
      run_state: null,
      pause_reason: null,
      waiting_reason: null,
      cost: "US$2.10",
      spendLimit: "US$5.00",
      spentMicroUsd: 2_100_000,
      budgetMicroUsd: 5_000_000,
    });
  });

  it("reads runner permissions and states from the task view", () => {
    expect(toTask({
      ...head,
      runner_owned: true,
      can_control: true,
      can_edit: true,
      agent_id: "agent-1",
      run_state: "admitted",
      pause_reason: "budget",
    })).toMatchObject({
      runner_owned: true,
      can_control: true,
      can_edit: true,
      agent_id: "agent-1",
      run_state: "admitted",
      pause_reason: "budget",
    });
    expect(toTask({ ...head, runner_owned: "true", can_control: 1, can_edit: null })).toMatchObject({
      runner_owned: false,
      can_control: false,
      can_edit: false,
    });
  });

  it("maps the awaiting run state", () => {
    expect(toTask({ ...head, runner_owned: true, run_state: "awaiting" })).toMatchObject({ run_state: "awaiting" });
  });

  it("UPM-238 maps waiting_reason, null when absent, and refuses a number", () => {
    expect(toTask({ ...head, waiting_reason: "plan" }).waiting_reason).toBe("plan");
    expect(toTask({ ...head, waiting_reason: null }).waiting_reason).toBeNull();
    expect(toTask(head).waiting_reason).toBeNull();
    expect(() => toTask({ ...head, waiting_reason: 7 })).toThrow("The brain sent no waiting_reason.");
  });

  it("refuses unknown run states and pause reasons", () => {
    expect(() => toTask({ ...head, run_state: "running" })).toThrow("The brain sent an unknown run state.");
    expect(() => toTask({ ...head, pause_reason: "timeout" })).toThrow("The brain sent an unknown pause reason.");
  });

  it("shows no money for a task with no budget, and invents nothing else", () => {
    const task = toTask({ ...head, spent_micro_usd: 0, budget_micro_usd: 0 });
    for (const key of ["cost", "spendLimit", "spentMicroUsd", "budgetMicroUsd", "model", "engine", "tokens", "sources", "artifacts", "preparing"]) {
      expect(task).not.toHaveProperty(key);
    }
  });

  it("keeps a tiny spend readable beside its budget", () => {
    expect(toTask({ ...head, spent_micro_usd: 1_200, budget_micro_usd: 2_000_000 })).toMatchObject({
      cost: "US$0.0012",
      spendLimit: "US$2.00",
      spentMicroUsd: 1_200,
      budgetMicroUsd: 2_000_000,
    });
  });

  it("refuses money the brain did not send as a whole micro-USD amount", () => {
    for (const key of ["spent_micro_usd", "budget_micro_usd"] as const) {
      const missing: Record<string, unknown> = { ...head };
      delete missing[key];
      expect(() => toTask(missing)).toThrow(`The brain sent no ${key}.`);
      expect(() => toTask({ ...head, [key]: null })).toThrow(`The brain sent no ${key}.`);
      expect(() => toTask({ ...head, [key]: "210" })).toThrow(`The brain sent no ${key}.`);
      expect(() => toTask({ ...head, [key]: 1.5 })).toThrow(`The brain sent no ${key}.`);
    }
  });

  it("carries the result, detail, subtasks and events of a task in full", () => {
    const task = toTask({
      ...head,
      result: "done",
      detail: "why",
      subtasks: [{ id: "s1", title: "Flag", status: "Done" }],
      events: [{ id: "e1", time: "not a time", phase: "Working", type: "message", message: "hi" }],
    });
    expect(task.result).toBe("done");
    expect(task.detail).toBe("why");
    expect(task.subtasks).toEqual([{ id: "s1", title: "Flag", status: "Done" }]);
    expect(task.events).toEqual([{ id: "e1", time: "not a time", phase: "Working", type: "message", message: "hi" }]);
  });

  it("marks a line from the parent task only when the brain sends from_parent true", () => {
    const event = { id: "e1", time: "not a time", phase: "Working", type: "message", message: "hi" };
    expect(toEvent({ ...event, from_parent: true })).toEqual({ ...event, fromParent: true });
    expect(toEvent(event)).toEqual(event);
    expect(toEvent(event).fromParent ?? false).toBe(false);
    expect(toEvent({ ...event, from_parent: false })).toEqual(event);
    expect(() => toEvent({ ...event, from_parent: "yes" })).toThrow("The brain sent no from_parent.");
    expect(() => toEvent({ ...event, from_parent: 1 })).toThrow("The brain sent no from_parent.");
    expect(() => toEvent({ ...event, from_parent: null })).toThrow("The brain sent no from_parent.");
  });

  it("refuses a status or phase the web does not know", () => {
    expect(() => toTask({ ...head, status: "Paused" })).toThrow("unknown status");
    expect(() => toTask({ ...head, phase: "Idle" })).toThrow("unknown phase");
  });

  it("reads the cause code of a failed task as a sentence, and leaves other details alone", () => {
    expect(toTask({ ...head, status: "Failed", detail: "parent_canceled" }).detail).toBe(
      "The parent task was canceled. Start a new task if you still need this work.",
    );
    expect(toTask({ ...head, status: "Failed", detail: "review_limit" }).detail).toBe(
      "The task reached its review round limit. Review the findings and continue in a new task.",
    );
    expect(toTask({ ...head, status: "Done", detail: "parent_canceled" }).detail).toBe("parent_canceled");
  });

  describe("UPM-292 plan, checks and findings", () => {
    const plan = {
      flow: "standard",
      units: [{
        unit: 1,
        title: "Draft",
        criteria: [
          { criterion: 1, text: "Report exists", kind: "exists", source: "template", target: "report.md", digest: "d1" },
          { criterion: 2, text: "Totals add up", kind: "rule", source: "model" },
        ],
      }],
    };
    const check = {
      unit: 1, criterion: 2, batch: 3, name: "u1c2", kind: "rule", verdict: "fail", code: 1,
      excerpt: "totals differ", model: "m", same_model: true, stale: false,
    };
    const finding = {
      seq: 4, unit: 1, criterion: 2, title: "Totals differ", detail: "Q3 is off", evidence: "total 31",
      blocking: true, state: "open", round: 1, settled_by: null, plan_digest: "pd",
    };
    const full = { ...head, plan, plan_digest: "pd", checks: [check], findings: [finding] };

    it("11.a reads plan, plan_digest, checks and findings", () => {
      expect(toTask(full)).toMatchObject({
        plan: {
          units: [{
            unit: 1,
            title: "Draft",
            criteria: [
              { criterion: 1, text: "Report exists", kind: "exists", target: "report.md" },
              { criterion: 2, text: "Totals add up", kind: "rule" },
            ],
          }],
        },
        plan_digest: "pd",
        checks: [{ unit: 1, criterion: 2, kind: "rule", verdict: "fail", excerpt: "totals differ", same_model: true, stale: false }],
        findings: [{
          seq: 4, unit: 1, criterion: 2, title: "Totals differ", detail: "Q3 is off", evidence: "total 31",
          blocking: true, state: "open", plan_digest: "pd",
        }],
      });
      expect(toTask(full).plan?.units[0]?.criteria[1]).not.toHaveProperty("target");
      expect(toTask({ ...full, plan: null }).plan).toBeNull();
    });

    it("11.a leaves them undefined when absent", () => {
      const task = toTask(head);
      for (const key of ["plan", "plan_digest", "checks", "findings"]) expect(task).not.toHaveProperty(key);
    });

    it("11.a refuses an unknown verdict, kind or state", () => {
      expect(() => toTask({ ...full, checks: [{ ...check, verdict: "maybe" }] })).toThrow("The brain sent an unknown verdict.");
      expect(() => toTask({ ...full, checks: [{ ...check, kind: "vibe" }] })).toThrow("The brain sent an unknown kind.");
      const unit = { ...plan.units[0]!, criteria: [{ ...plan.units[0]!.criteria[1]!, kind: "vibe" }] };
      expect(() => toTask({ ...full, plan: { ...plan, units: [unit] } })).toThrow("The brain sent an unknown kind.");
      expect(() => toTask({ ...full, findings: [{ ...finding, state: "lost" }] })).toThrow("The brain sent an unknown state.");
      expect(() => toTask({ ...full, checks: [{ ...check, stale: "no" }] })).toThrow("The brain sent no stale.");
    });

    it("7.b accepts a finding by POST to its accept route", async () => {
      const calls: string[] = [];
      vi.stubGlobal(
        "fetch",
        vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
          calls.push(`${init?.method ?? "GET"} ${String(input)}`);
          return Response.json(finding);
        }),
      );
      try {
        await createBrainApi().acceptFinding("t 1", 4);
      } finally {
        vi.unstubAllGlobals();
      }
      expect(calls).toEqual(["POST /api/tasks/t%201/findings/4/accept"]);
    });
  });
});

describe("toApproval", () => {
  const sent = {
    id: "01990000-0000-7000-8000-0000000000a1",
    task_id: "01990000-0000-7000-8000-000000000001",
    title: "Email the weekly summary",
    action: "Send the weekly summary to the finance list",
    state: "pending",
  };

  it("maps task_id to taskId and lets the state through", () => {
    expect(toApproval({ ...sent, reason: "plan" })).toEqual({
      id: sent.id,
      taskId: sent.task_id,
      title: sent.title,
      action: sent.action,
      reason: "plan",
      state: "pending",
      preview: "",
      untrustedOrigin: false,
      calls: [],
    });
    expect(toApproval({ ...sent, state: "denied" }).state).toBe("denied");
  });

  it("UPM-238 maps the held calls, [] when absent, and refuses a call with no text preview", () => {
    const call = { call_id: "c1", tool_name: "mail.send", op: "change", action: "Reply to Sam", preview: "to: sam@example.test", untrusted_origin: true };
    expect(toApproval({ ...sent, calls: [call] }).calls).toEqual([
      { callId: "c1", toolName: "mail.send", op: "change", action: "Reply to Sam", preview: "to: sam@example.test", untrustedOrigin: true },
    ]);
    expect(toApproval({ ...sent, calls: [] }).calls).toEqual([]);
    expect(toApproval(sent).calls).toEqual([]);
    expect(() => toApproval({ ...sent, calls: [{ ...call, preview: 7 }] })).toThrow("The brain sent no preview.");
    expect(() => toApproval({ ...sent, calls: [{ ...call, untrusted_origin: "yes" }] })).toThrow("The brain sent no untrusted_origin.");
  });

  it("UPM-432 maps preview and untrusted_origin, with defaults when absent", () => {
    const question = {
      ...sent,
      reason: "question",
      preview: "Which currency?\nThe supplier quotes EUR and USD.",
      untrusted_origin: true,
    };
    const approval = toApproval(question);
    expect(approval.preview).toBe("Which currency?\nThe supplier quotes EUR and USD.");
    expect(approval.untrustedOrigin).toBe(true);
    expect(toApproval({ ...question, untrusted_origin: false }).untrustedOrigin).toBe(false);
    expect(toApproval(sent).preview).toBe("");
    expect(toApproval(sent).untrustedOrigin).toBe(false);
    expect(() => toApproval({ ...question, untrusted_origin: "yes" })).toThrow("no untrusted_origin");
    expect(() => toApproval({ ...question, preview: 7 })).toThrow("no preview");
  });

  it("UPM-432 approve posts the answer only when there is one", async () => {
    const requests: Array<{ path: string; method?: string; body: BodyInit | null | undefined }> = [];
    const decided = { ...sent, reason: "question", state: "approved", preview: "Which currency?", untrusted_origin: false };
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        requests.push({ path, method: init?.method, body: init?.body });
        if (path === "/api/tasks") return Response.json([]);
        return Response.json(decided);
      }),
    );
    try {
      const api = createBrainApi();
      await api.approvals.approve("a-question", "Use EUR");
      await api.approvals.approve("a-plan");
      const posts = requests.filter((r) => r.path.startsWith("/api/approvals/"));
      expect(posts).toEqual([
        { path: "/api/approvals/a-question/approve", method: "POST", body: '{"answer":"Use EUR"}' },
        { path: "/api/approvals/a-plan/approve", method: "POST", body: undefined },
      ]);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("UPM-542 deny posts the note only when there is one", async () => {
    const requests: Array<{ path: string; method?: string; body: BodyInit | null | undefined }> = [];
    const decided = { ...sent, reason: "plan", state: "denied" };
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        requests.push({ path, method: init?.method, body: init?.body });
        if (path === "/api/tasks") return Response.json([]);
        return Response.json(decided);
      }),
    );
    try {
      const api = createBrainApi();
      await api.approvals.deny("a1");
      await api.approvals.deny("a1", "revise");
      const posts = requests.filter((r) => r.path.startsWith("/api/approvals/"));
      expect(posts).toEqual([
        { path: "/api/approvals/a1/deny", method: "POST", body: undefined },
        { path: "/api/approvals/a1/deny", method: "POST", body: '{"note":"revise"}' },
      ]);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("uses an empty reason when absent and preserves other reason strings", () => {
    expect(toApproval(sent).reason).toBe("");
    expect(toApproval({ ...sent, reason: "ask" }).reason).toBe("ask");
    expect(toApproval({ ...sent, reason: "" }).reason).toBe("");
    expect(() => toApproval({ ...sent, reason: null })).toThrow("no reason");
    expect(() => toApproval({ ...sent, reason: 7 })).toThrow("no reason");
  });

  it("refuses a state the web does not know, and an approval that is not one", () => {
    expect(() => toApproval({ ...sent, state: "closed" })).toThrow("unknown approval state");
    expect(() => toApproval({ ...sent, state: 7 })).toThrow("unknown approval state");
    expect(() => toApproval({ ...sent, action: 7 })).toThrow("no action");
    expect(() => toApproval([])).toThrow("no approval");
  });
});

describe("toNotification", () => {
  const sent = {
    id: "01990000-0000-7000-8000-0000000000c4",
    kind: "question",
    title: "Where should the invoices go?",
  };

  it("carries the task the notification is about, and nothing when there is none", () => {
    expect(toNotification(sent)).toEqual({ id: sent.id, kind: "question", title: sent.title });
    expect(toNotification({ ...sent, kind: "finished", task_id: "01990000-0000-7000-8000-000000000003" })).toEqual({
      id: sent.id,
      kind: "finished",
      title: sent.title,
      taskId: "01990000-0000-7000-8000-000000000003",
    });
    expect(toNotification({ ...sent, task_id: null })).not.toHaveProperty("taskId");
  });

  it("refuses a kind the brain does not send, and a notification that is not one", () => {
    expect(() => toNotification({ ...sent, kind: "approval" })).toThrow("unknown kind");
    expect(() => toNotification({ ...sent, kind: "reminder" })).toThrow("unknown kind");
    expect(() => toNotification("x")).toThrow("no notification");
  });
});

describe("causeSentence", () => {
  it.each([
    ["parent_canceled", "The parent task was canceled. Start a new task if you still need this work."],
    ["parent_ended", "The parent task was ended. Start a new task if you still need this work."],
    ["canceled", "This task was canceled. Start a new task if you still need this work."],
    ["access", "The task owner lost access. Ask the owner to restore access or start a new task."],
    ["stalled", "The task stalled while checking progress. Review the timeline and start a new task with clearer steps."],
    ["failing", "The task kept failing verification checks. Review the findings and start a new task."],
    ["review_limit", "The task reached its review round limit. Review the findings and continue in a new task."],
    ["unknown", "A check outcome could not be read. Review the timeline and try again in a new task."],
  ])("turns the cause code %s into a sentence with a next step", (code, sentence) => {
    expect(causeSentence(code)).toBe(sentence);
  });

  it("shows an unknown code as it is, including names that exist on every object", () => {
    expect(causeSentence("disk_full")).toBe("disk_full");
    expect(causeSentence("constructor")).toBe("constructor");
    expect(causeSentence("")).toBe("");
  });
});

describe("toTeam", () => {
  it("maps a team to its id and name", () => {
    expect(toTeam({ id: "01990000-0000-7000-8000-0000000000d1", name: "Finance" })).toEqual({
      id: "01990000-0000-7000-8000-0000000000d1",
      name: "Finance",
    });
    expect(() => toTeam({ id: "01990000-0000-7000-8000-0000000000d1" })).toThrow("no name");
    expect(() => toTeam([])).toThrow("no team");
  });
});

describe("toMember", () => {
  const sent = {
    id: "01990000-0000-7000-8000-0000000000a1",
    name: "Ada Lovelace",
    email: "ada@example.com",
    invited: false,
    teams: ["Finance"],
    role: { id: "01990000-0000-7000-8000-0000000000r1", name: "Owner", system: "owner" },
  };

  it("flattens the role to its system key and keeps the team names", () => {
    expect(toMember(sent)).toEqual({
      id: sent.id,
      name: "Ada Lovelace",
      email: "ada@example.com",
      role: "owner",
      roleName: "Owner",
      roleId: sent.role.id,
      teams: ["Finance"],
    });
    expect(toMember({ ...sent, teams: [] }).teams).toEqual([]);
    expect(toMember({ ...sent, avatar_url: "/api/users/a/avatar?v=k1" }).avatarUrl).toBe("/api/users/a/avatar?v=k1");
    expect(toMember({ ...sent, avatar_url: null }).avatarUrl).toBeNull();
  });

  it("reads a role the web does not know as a member and keeps its name", () => {
    expect(toMember({ ...sent, role: { ...sent.role, system: "" } }).role).toBe("member");
    expect(toMember({ ...sent, role: { ...sent.role, name: "Auditor", system: "" } }).roleName).toBe("Auditor");
    expect(toMember({ ...sent, role: { ...sent.role, system: "billing" } }).role).toBe("member");
    expect(toMember({ ...sent, role: { id: sent.role.id, system: "owner" } }).roleName).toBeUndefined();
    expect(toMember({ ...sent, role: { ...sent.role, name: "Auditor", system: "" } }).roleId).toBe(sent.role.id);
  });

  it("refuses a member with no team list", () => {
    expect(() => toMember({ ...sent, teams: "Finance" })).toThrow("no teams");
    expect(() => toMember({ ...sent, teams: [7] })).toThrow("no teams");
    expect(() => toMember({ ...sent, role: "owner" })).toThrow("no role");
  });
});

describe("toTaskShare", () => {
  const members = [
    { subject_type: "person", subject_id: "01990000-0000-7000-8000-0000000000a1", name: "Ada Lovelace", role: "owner" },
    { subject_type: "team", subject_id: "01990000-0000-7000-8000-0000000000d1", name: "Finance", role: "viewer" },
  ];

  it("carries the team only when the visibility names one", () => {
    expect(toTaskShare({ visibility: "team", team_id: "01990000-0000-7000-8000-0000000000d1", members })).toEqual({
      visibility: "team",
      team_id: "01990000-0000-7000-8000-0000000000d1",
      members,
    });
    expect(toTaskShare({ visibility: "private", members: [members[0]!] })).toEqual({
      visibility: "private",
      members: [members[0]!],
    });
    expect(toTaskShare({ visibility: "everyone", team_id: null, members: [members[0]!] })).not.toHaveProperty(
      "team_id",
    );
  });

  it("refuses a visibility, subject or level the web does not know", () => {
    expect(() => toTaskShare({ visibility: "public", members })).toThrow("unknown visibility");
    expect(() => toTaskShare({ visibility: "private", members: [{ ...members[0]!, subject_type: "bot" }] })).toThrow(
      "unknown subject",
    );
    expect(() => toTaskShare({ visibility: "private", members: [{ ...members[1]!, role: "guest" }] })).toThrow(
      "unknown share level",
    );
    expect(() => toTaskShare({ visibility: "private", members: "ada" })).toThrow("no members");
    expect(() => toTaskShare("private")).toThrow("no share");
  });
});

describe("shareBody", () => {
  const grants: ShareGrant[] = [
    { subject_type: "person", subject_id: "01990000-0000-7000-8000-0000000000a1", role: "owner" },
    { subject_type: "person", subject_id: "01990000-0000-7000-8000-0000000000a2", role: "viewer" },
  ];

  it("sends team_id only for a team visibility that names one", () => {
    expect(shareBody({ visibility: "team", team_id: "01990000-0000-7000-8000-0000000000d1", members: grants })).toEqual(
      { visibility: "team", team_id: "01990000-0000-7000-8000-0000000000d1", members: grants },
    );
    expect(
      shareBody({ visibility: "everyone", team_id: "01990000-0000-7000-8000-0000000000d1", members: grants }),
    ).not.toHaveProperty("team_id");
    expect(
      shareBody({ visibility: "private", team_id: "01990000-0000-7000-8000-0000000000d1", members: grants }),
    ).not.toHaveProperty("team_id");
    expect(shareBody({ visibility: "team", members: grants })).not.toHaveProperty("team_id");
  });
});

describe("toChatSummary", () => {
  const sent = {
    id: "01990000-0000-7000-8000-0000000000c1",
    title: "What should the October close check first?",
    preview: "Start with the supplier statements.",
    last_activity: "2026-11-08T09:10:00Z",
  };

  it("carries the list fields as the wire names them", () => {
    expect(toChatSummary(sent)).toEqual(sent);
  });

  it("refuses a chat with no title, and one that is not a chat", () => {
    expect(() => toChatSummary({ ...sent, title: 7 })).toThrow("no title");
    expect(() => toChatSummary("chat")).toThrow("no chat");
  });
});

describe("UPM-550 reply detail", () => {
  const legacy = {
    id: "r1",
    role: "assistant",
    body: "Done.",
    model: "claude-opus-5-5",
    tokens: 185,
    cost_usd: 0.000017,
    at: "2026-12-28T09:12:00Z",
  };
  const detailed = {
    ...legacy,
    input_tokens: 100,
    output_tokens: 50,
    cache_read: 25,
    cache_write: 10,
    reasoning: 15,
    context_tokens: 185,
    context_window: 200_000,
    cost_micro_usd: 17,
    price_source: "provider",
    estimated: false,
  };

  it("UPM-550 2.a keeps every detail field, real zeros included", () => {
    expect(toChatLine(detailed)).toEqual(detailed);
    const zeros = { ...detailed, input_tokens: 0, output_tokens: 0, cache_read: 0, cache_write: 0, reasoning: 0, context_tokens: 0, cost_micro_usd: 0 };
    expect(toChatLine(zeros)).toEqual(zeros);
  });

  it("UPM-550 2.a refuses a count, window or cost that is negative, fractional, unsafe or not a number", () => {
    for (const key of [
      "tokens",
      "input_tokens",
      "output_tokens",
      "cache_read",
      "cache_write",
      "reasoning",
      "context_tokens",
      "context_window",
      "cost_micro_usd",
    ]) {
      for (const bad of [-1, 1.5, Number.MAX_SAFE_INTEGER + 1, "5", true]) {
        expect(() => toChatLine({ ...detailed, [key]: bad }), `${key} ${String(bad)}`).toThrow(`The brain sent no ${key}.`);
      }
    }
    for (const bad of [-1, Number.POSITIVE_INFINITY, Number.NaN, "5"]) {
      expect(() => toChatLine({ ...detailed, cost_usd: bad }), `cost_usd ${String(bad)}`).toThrow("The brain sent no cost_usd.");
    }
  });

  it("UPM-550 2.a reads each price source and refuses any other", () => {
    for (const source of ["override", "provider", "provider_list", "models_dev", "estimate", "not_billed", null]) {
      expect(toChatLine({ ...detailed, price_source: source }).price_source).toBe(source);
    }
    for (const bad of ["other_provider", "none", "unknown", "", 7]) {
      expect(() => toChatLine({ ...detailed, price_source: bad }), `${bad}`).toThrow("unknown price_source");
    }
    expect(() => toChatLine({ ...detailed, estimated: "true" })).toThrow("no estimated");
  });

  it("UPM-550 2.a accepts a legacy line without the detail, and nulls in its place", () => {
    expect(toChatLine(legacy)).toEqual(legacy);
    const nulls = {
      input_tokens: null,
      output_tokens: null,
      cache_read: null,
      cache_write: null,
      reasoning: null,
      context_tokens: null,
      context_window: null,
      cost_micro_usd: null,
      price_source: null,
    };
    const line = toChatLine({ ...legacy, cost_usd: null, ...nulls });
    for (const key of Object.keys(nulls)) expect(line[key as keyof typeof line] ?? null, `${key}`).toBeNull();
  });
});

describe("toChat and toChatLine", () => {
  const userLine = {
    id: "01990000-0000-7000-8000-00000000l101",
    role: "user",
    body: "What should the October close check first?",
    model: null,
    tokens: 0,
    cost_usd: null,
    at: "2026-11-08T09:11:00Z",
  };
  const assistantLine = {
    id: "01990000-0000-7000-8000-00000000l102",
    role: "assistant",
    body: "Start with the supplier statements.",
    model: "claude-opus-5-5",
    tokens: 412,
    cost_usd: 0.0031,
    at: "2026-11-08T09:12:00Z",
  };

  it("UPM-317 decodes only valid reply details", () => {
    const turn = {
      seq: 2, role: "tool", tool_name: "list_tasks", action: "read list_tasks (limit=2)",
      preview: "read list_tasks(limit=2)", output: "Two tasks", output_hidden: false,
      offloaded: false, is_error: false, reason: "", tainted: false,
    };
    const source = "01990000-0000-7000-8000-0000000000ab";
    const citation = { id: source + ":2:0", source_id: source, revision: 2, seq: 0, title: "Price list" };
    for (const decode of [toChatLine, (value: unknown) => parseLine(JSON.stringify(value))]) {
      const full = { ...assistantLine, turns: [turn], citations: [citation] };
      expect(decode(full)).toStrictEqual(full);
      for (const absent of [undefined, null, [], {}]) {
        expect(decode({ ...full, turns: absent })).toStrictEqual({ ...assistantLine, citations: [citation] });
        expect(decode({ ...full, citations: absent })).toStrictEqual({ ...assistantLine, turns: [turn] });
      }
      const invalid = [{ role: "assistant" }, { seq: 0 }, { seq: 2 ** 53 }, { output_hidden: "false" }, { reason: null }];
      expect(decode({ ...full, turns: [{ ...turn, extra: true }, ...invalid.map((bad) => ({ ...turn, ...bad }))] }))
        .toStrictEqual(full);
      const hidden = { ...turn, output_hidden: true, reason: "WHY317" };
      expect(decode({ ...assistantLine, turns: [hidden] })).toStrictEqual({
        ...assistantLine, turns: [{ ...hidden, action: "list_tasks", preview: "", output: "", reason: "" }],
      });
      for (const bad of [
        {}, { id: "wrong" }, { revision: 0, id: source + ":0:0" }, { seq: -1, id: source + ":2:-1" },
        { title: 1, seq: 1, id: source + ":2:1" }, { source_id: "bad", id: "bad:2:0" },
        { seq: 2 ** 53, id: source + ":2:9007199254740992" },
      ]) {
        expect(decode({ ...full, citations: [citation, { ...citation, ...bad }] }))
          .toStrictEqual({ ...assistantLine, turns: [turn] });
      }
    }
  });

  it("keeps a user line bare and an assistant line's model, tokens and cost", () => {
    expect(toChatLine(userLine)).toEqual(userLine);
    expect(toChatLine(assistantLine)).toEqual(assistantLine);
    expect(toChat({ id: "01990000-0000-7000-8000-0000000000c1", lines: [userLine, assistantLine] })).toEqual({
      id: "01990000-0000-7000-8000-0000000000c1",
      lines: [userLine, assistantLine],
    });
  });

  it("keeps the chat edit and delete permissions", () => {
    expect(toChat({ id: "01990000-0000-7000-8000-0000000000c1", lines: [], can_edit: true, can_delete: false })).toEqual({
      id: "01990000-0000-7000-8000-0000000000c1",
      lines: [],
      can_edit: true,
      can_delete: false,
    });
  });

  it("keeps a reply's status, the line it answers and the models it tried", () => {
    const failed = {
      ...assistantLine,
      model: null,
      status: "failed",
      reply_to: userLine.id,
      attempts: [{ model: "gpt-x", reason: "rate limited" }],
    };
    expect(toChatLine(failed)).toEqual(failed);
    expect(toChatLine({ ...assistantLine, status: "stopped", body: "" })).toEqual({
      ...assistantLine,
      status: "stopped",
      body: "",
    });
    expect(toChatLine({ ...assistantLine, status: "done", reply_to: null, attempts: [] })).toEqual({
      ...assistantLine,
      status: "done",
    });
    expect(() => toChatLine({ ...failed, attempts: [{ model: "gpt-x" }] })).toThrow("no reason");
  });

  it("keeps a spend limit and its reset day only when both are ones chat shows", () => {
    const limited = (limit: unknown, resets_on: unknown) =>
      toChatLine({
        ...assistantLine,
        status: "failed",
        attempts: [{ model: "", reason: "spend limit reached", limit, resets_on }],
      }).attempts;
    for (const kind of ["person", "workspace", "ceiling"]) {
      expect(limited(kind, "2027-01-01")).toEqual([{ model: "", reason: "spend limit reached", limit: kind, resets_on: "2027-01-01" }]);
    }
    for (const [kind, day] of [
      ["automation", "2027-01-01"],
      ["other", "2027-01-01"],
      ["person", "soon"],
      ["person", "2027-02-30"],
      ["person", undefined],
      [undefined, "2027-01-01"],
    ]) {
      expect(limited(kind, day)).toEqual([{ model: "", reason: "spend limit reached" }]);
    }
  });

  it("keeps an unknown assistant cost null, never zero", () => {
    expect(toChatLine({ ...assistantLine, cost_usd: null }).cost_usd).toBeNull();
    expect(toChat({ id: "01990000-0000-7000-8000-0000000000c1", lines: [] }).lines).toEqual([]);
  });

  it("refuses a role the web does not know, and a model or cost that is neither a value nor null", () => {
    expect(() => toChatLine({ ...assistantLine, role: "system" })).toThrow("unknown role");
    expect(() => toChatLine({ ...assistantLine, model: undefined })).toThrow("no model");
    expect(() => toChatLine({ ...assistantLine, cost_usd: "0.0031" })).toThrow("no cost_usd");
    expect(() => toChatLine({ ...assistantLine, cost_usd: -1 })).toThrow("no cost_usd");
    expect(() => toChat({ id: "01990000-0000-7000-8000-0000000000c1", lines: "none" })).toThrow("no lines");
  });

  it("parses compact attachment metadata on a user line", () => {
    const withAtt = {
      ...userLine,
      attachments: [{ name: "notes.md", mime: "text/markdown", size_bytes: 42, sha256: "abc123" }],
    };
    expect(toChatLine(withAtt)).toEqual(withAtt);
  });

  it("sends multipart FormData on POST /api/chats/{id} when files are attached", async () => {
    const requests: Array<{ path: string; method?: string; body: BodyInit | null | undefined; headers: HeadersInit | undefined }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        requests.push({ path, method: init?.method, body: init?.body, headers: init?.headers });
        if (path === "/api/tasks") return Response.json([]);
        return new Response(null, { status: 202 });
      }),
    );
    try {
      const api = createBrainApi();
      const file = new File(["Launch is Friday"], "notes.md", { type: "text/markdown" });
      await api.chats.send("chat-1", "Review this", {
        route: "fast",
        agent_id: "agent-1",
        pin: { account_id: "acc-1", model: "m-1" },
        files: [file],
      });
      const post = requests.find((r) => r.path === "/api/chats/chat-1");
      expect(post?.method).toBe("POST");
      expect(post?.headers).toBeUndefined();
      expect(post?.body).toBeInstanceOf(FormData);
      const form = post?.body as FormData;
      expect(form.get("body")).toBe("Review this");
      expect(form.get("route")).toBe("fast");
      expect(form.get("agent_id")).toBe("agent-1");
      expect(form.get("pin_account_id")).toBe("acc-1");
      expect(form.get("pin_model")).toBe("m-1");
      const uploaded = form.getAll("files");
      expect(uploaded).toHaveLength(1);
      expect((uploaded[0] as File).name).toBe("notes.md");
    } finally {
      vi.unstubAllGlobals();
    }

  });
  it("reads a custom title the brain sends, and leaves it out when the title is derived", () => {
    const chat = { id: "01990000-0000-7000-8000-0000000000c1", title: "Q4 Planning", lines: [userLine] };
    expect(toChat(chat)).toEqual(chat);
    expect(toChat({ id: "01990000-0000-7000-8000-0000000000c1", lines: [userLine] }).title).toBeUndefined();
  });

  const wireCall = {
    call_id: "c1",
    tool_name: "open_task",
    op: "change",
    action: 'change open_task (goal="Plan")',
    preview: 'change open_task(goal="Plan")',
    untrusted_origin: false,
  };
  const wireHold = {
    id: "01990000-0000-7000-8000-0000000000a1",
    line_id: "01990000-0000-7000-8000-0000000000b2",
    reason: "ask",
    action: 'change open_task (goal="Plan")',
    preview: 'change open_task(goal="Plan")',
    untrusted_origin: false,
    can_allow_for_chat: true,
    calls: [wireCall],
  };
  const chatWith = (hold: unknown) => ({ id: "01990000-0000-7000-8000-0000000000c1", lines: [userLine], hold });

  it("UPM-471 reads a pending hold with its calls, and only the fields the card uses", () => {
    expect(toChat(chatWith(wireHold)).hold).toEqual({
      id: "01990000-0000-7000-8000-0000000000a1",
      line_id: "01990000-0000-7000-8000-0000000000b2",
      action: 'change open_task (goal="Plan")',
      can_allow_for_chat: true,
      calls: [
        {
          call_id: "c1",
          tool_name: "open_task",
          action: 'change open_task (goal="Plan")',
          preview: 'change open_task(goal="Plan")',
          untrusted_origin: false,
        },
      ],
    });
  });

  it.each([
    ["null", null],
    ["absent", undefined],
    ["an empty object", {}],
    ["an id that is not a uuid", { ...wireHold, id: "h1" }],
    ["a line_id that is not a string", { ...wireHold, line_id: 7 }],
    ["an empty action", { ...wireHold, action: "" }],
    ["no calls", { ...wireHold, calls: [] }],
    ["a call without a preview", { ...wireHold, calls: [{ ...wireCall, preview: undefined }] }],
    ["a call with an empty preview", { ...wireHold, calls: [{ ...wireCall, preview: "" }] }],
    ["a call with untrusted_origin as text", { ...wireHold, calls: [{ ...wireCall, untrusted_origin: "false" }] }],
  ])("UPM-471 reads no hold for %s", (_name, hold) => {
    const chat = toChat(chatWith(hold));
    expect("hold" in chat).toBe(false);
    expect(chat.lines).toEqual([userLine]);
  });

  it.each([
    [true, true],
    [1, false],
    ["true", false],
    [undefined, false],
  ])("UPM-471 offers allow for this chat only for literal true (%s)", (sent, want) => {
    const hold = toChat(chatWith({ ...wireHold, can_allow_for_chat: sent })).hold;
    expect(hold?.id).toBe("01990000-0000-7000-8000-0000000000a1");
    expect(hold?.can_allow_for_chat).toBe(want);
  });
});

describe("toProvider", () => {
  const sent = {
    id: "01990000-0000-7000-8000-0000000000e1",
    provider: "openai",
    name: "OpenAI Work",
    adapter: "openai_compat",
    plan_kind: "metered",
    base_url: "https://api.openai.com",
    status: "Not connected",
    models: ["gpt-4o", "o3-mini"],
    usable: false,
    usable_models: [],
    visibility: "private",
    team_ids: [],
    team_names: [],
    can_manage: true,
    can_use: false,
    is_owner: true,
    enabled: true,
    key_hint: "9f3c",
    key_changed_at: "2026-11-02T10:00:00Z",
    key_changed_by: "01990000-0000-7000-8000-0000000000f1",
    enabled_models: [
      { id: "gpt-4o", listed: true, retired: false },
      { id: "o3-mini", listed: false, retired: true },
    ],
  };

  it("keeps the account as the brain sends it, status and visibility included", () => {
    expect(toProvider(sent)).toEqual(sent);
    expect(toProvider({ ...sent, visibility: "everyone", status: "Key rejected", can_manage: false })).toMatchObject({
      visibility: "everyone",
      status: "Key rejected",
      can_manage: false,
    });
  });

  it("reads the usable answer with the models that count", () => {
    expect(
      toProvider({ ...sent, status: "Connected", usable: true, usable_models: ["gpt-4o"] }),
    ).toMatchObject({ usable: true, usable_models: ["gpt-4o"] });
    expect(() => toProvider({ ...sent, usable: undefined })).toThrow("no usable");
    expect(() => toProvider({ ...sent, usable_models: ["gpt-4o", 4] })).toThrow("no usable_models");
  });

  it("leaves base_url out when the account has none", () => {
    const { base_url: _gone, ...bare } = sent;
    expect(toProvider(bare)).not.toHaveProperty("base_url");
    expect(toProvider({ ...bare, base_url: "" })).not.toHaveProperty("base_url");
  });

  it("refuses an unknown plan, status or visibility, and models that are not text", () => {
    expect(() => toProvider({ ...sent, plan_kind: "free" })).toThrow("unknown plan kind");
    expect(() => toProvider({ ...sent, status: "Broken" })).toThrow("unknown status");
    expect(() => toProvider({ ...sent, visibility: "workspace" })).toThrow("unknown visibility");
    expect(() => toProvider({ ...sent, visibility: undefined })).toThrow("unknown visibility");
    expect(() => toProvider({ ...sent, can_manage: undefined })).toThrow("no can_manage");
    expect(() => toProvider({ ...sent, can_use: "yes" })).toThrow("no can_use");
    expect(() => toProvider({ ...sent, is_owner: undefined })).toThrow("no is_owner");
    expect(() => toProvider({ ...sent, models: ["gpt-4o", 4] })).toThrow("no models");
    expect(() => toProvider({ ...sent, models: null })).toThrow("no models");
  });

  it("reads no key, even if one were sent", () => {
    expect(toProvider({ ...sent, api_key: "sk-secret" })).not.toHaveProperty("api_key");
  });

  it("reads a switched off account and the workspace's policy state", () => {
    expect(toProvider({ ...sent, enabled: false }).enabled).toBe(false);
    expect(toProvider({ ...sent, status: "Turned off by your workspace" }).status).toBe("Turned off by your workspace");
  });

  it("reads an account from an older brain as on, with every model listed", () => {
    const { enabled: _on, enabled_models: _models, key_hint: _hint, ...older } = sent;
    expect(toProvider(older)).toMatchObject({
      enabled: true,
      enabled_models: [
        { id: "gpt-4o", listed: true, retired: false },
        { id: "o3-mini", listed: true, retired: false },
      ],
    });
    expect(toProvider(older)).not.toHaveProperty("key_hint");
  });
});

describe("provider catalog and prices", () => {
  it("reads a vendor and drops a plan the web does not know", () => {
    const row = { key: "ollama", name: "Ollama", adapter: "openai_compat", default_base_url: "http://localhost:11434" };
    expect(toVendor({ ...row, suggested_plan: "local" })).toEqual({ ...row, suggested_plan: "local" });
    expect(toVendor({ ...row, suggested_plan: "free" })).toEqual(row);
    expect(() => toVendor({ ...row, key: 4 })).toThrow("no key");
  });

  it("reads the models a test found, with only text rates", () => {
    expect(
      toTestResult({ ok: true, models: [{ id: "model-a", context_length: 8000, pricing: { prompt: "0.000001", x: 2 } }] }),
    ).toEqual({ ok: true, models: [{ id: "model-a", context_length: 8000, pricing: { prompt: "0.000001" } }] });
    expect(toSeenModel({ id: "model-b", display_name: "" })).toEqual({ id: "model-b" });
  });

  it("reads a catalog row with absent rates as null", () => {
    expect(
      toCatalogModel({ model: "model-a", kind: "chat", context_window: 8000, input_usd_per_mtok: 0.5, retires_at: "2027-01-01" }),
    ).toEqual({
      model: "model-a",
      kind: "chat",
      context_window: 8000,
      retires_at: "2027-01-01",
      input_usd_per_mtok: 0.5,
      output_usd_per_mtok: null,
      cache_read_usd_per_mtok: null,
      cache_write_usd_per_mtok: null,
      inputs: [],
      tools: false,
      structured: false,
      reasoning: false,
    });
  });

  it("reads a price view, taking an override rate exactly from micro-USD", () => {
    const view = toModelPricing({
      merged: {
        model: "model-a",
        input_usd_per_mtok: 0.29,
        output_usd_per_mtok: 0.075,
        lifecycle: "deprecated",
        sources: {
          input_usd_per_mtok: "override",
          output_usd_per_mtok: "models_dev",
          cache_read_usd_per_mtok: "none",
          cache_write_usd_per_mtok: "something_new",
        },
      },
      override: {
        model: "model-a",
        input_micro_usd_per_mtok: 290_000,
        output_micro_usd_per_mtok: null,
        cache_read_micro_usd_per_mtok: null,
        cache_write_micro_usd_per_mtok: null,
        updated_by: "01990000-0000-7000-8000-0000000000f1",
        updated_at: "2026-11-10T09:00:00Z",
      },
      warnings: [
        { field: "input_micro_usd_per_mtok", override_micro_usd_per_mtok: 290_000, base_micro_usd_per_mtok: 3_000_000, base_source: "provider" },
        { field: "unknown_field", override_micro_usd_per_mtok: 1, base_micro_usd_per_mtok: 2, base_source: "provider" },
      ],
    });
    expect(view).toEqual({
      model: "model-a",
      rates: { input: 290_000, output: 75_000, cache_read: null, cache_write: null },
      sources: { input: "override", output: "models_dev", cache_read: "none", cache_write: "none" },
      lifecycle: "deprecated",
      override: {
        input: 290_000,
        output: null,
        cache_read: null,
        cache_write: null,
        updated_by: "01990000-0000-7000-8000-0000000000f1",
        updated_at: "2026-11-10T09:00:00Z",
      },
      warnings: [{ rate: "input", override: 290_000, base: 3_000_000, base_source: "provider" }],
    });
  });

  it("UPM-550 2.b keeps a context window, leaves an absent one out and refuses a bad one", () => {
    const merged = { model: "model-a", sources: {} };
    expect("context_window" in toModelPricing({ merged })).toBe(false);
    expect(toModelPricing({ merged: { ...merged, context_window: 200_000 } }).context_window).toBe(200_000);
    expect(toModelPricing({ merged: { ...merged, context_window: 0 } }).context_window).toBe(0);
    for (const bad of [-1, 1.5, "200000", Number.MAX_SAFE_INTEGER + 1]) {
      expect(() => toModelPricing({ merged: { ...merged, context_window: bad } }), `${bad}`).toThrow("no context_window");
    }
  });

  it("sends every override rate in micro-USD, null where it is not set", () => {
    expect(priceOverrideBody("model-a", { input: 2_500_000, output: null, cache_read: 0, cache_write: null })).toEqual({
      model: "model-a",
      input_micro_usd_per_mtok: 2_500_000,
      output_micro_usd_per_mtok: null,
      cache_read_micro_usd_per_mtok: 0,
      cache_write_micro_usd_per_mtok: null,
    });
  });

  it("reads what uses an account", () => {
    expect(toProviderUses({ routes: ["daily"], agents: [], automations: ["Digest"] })).toEqual({
      routes: ["daily"],
      agents: [],
      automations: ["Digest"],
    });
    expect(toProviderUses({ routes: ["daily"] })).toEqual({ routes: ["daily"], agents: [], automations: [] });
  });
});

describe("toTestResult", () => {
  it("keeps ok and the sentence of a failed test", () => {
    expect(toTestResult({ ok: true })).toEqual({ ok: true });
    expect(toTestResult({ ok: true, error: "" })).toEqual({ ok: true });
    expect(toTestResult({ ok: false, error: "The key was rejected." })).toEqual({
      ok: false,
      error: "The key was rejected.",
    });
  });

  it("refuses an answer with no ok", () => {
    expect(() => toTestResult({ error: "x" })).toThrow("no ok");
    expect(() => toTestResult({ ok: "yes" })).toThrow("no ok");
  });
});

describe("provider request bodies", () => {
  const add = {
    provider: "anthropic",
    name: "Claude Team",
    adapter: "anthropic",
    plan_kind: "metered" as const,
    base_url: "https://api.anthropic.com",
    api_key: "sk-ant-1",
    models: ["claude-3-7-sonnet"],
  };

  it("sends the brain's adapter key for a new account and the key only in the body", () => {
    expect(providerAddBody(add)).toEqual({
      provider: "anthropic",
      name: "Claude Team",
      adapter: "anthropic",
      plan_kind: "metered",
      base_url: "https://api.anthropic.com",
      api_key: "sk-ant-1",
      models: ["claude-3-7-sonnet"],
    });
    expect(providerAddBody({ ...add, provider: "openai", adapter: "openai" })).toMatchObject({
      provider: "openai",
      adapter: "openai_compat",
    });
    expect(providerAddBody({ ...add, adapter: "fake", plan_kind: "local" })).toMatchObject({ adapter: "fake" });
  });

  it("leaves out an empty base URL and an empty key", () => {
    const body = providerAddBody({ ...add, base_url: "", api_key: "" });
    expect(body).not.toHaveProperty("base_url");
    expect(body).not.toHaveProperty("api_key");
    expect(providerAddBody({ ...add, base_url: undefined, api_key: undefined })).not.toHaveProperty("api_key");
  });

  it("sends a change with only what was given, and no api_key keeps the saved key", () => {
    expect(providerChangeBody({ name: "Renamed", models: ["a"] })).toEqual({ name: "Renamed", models: ["a"] });
    expect(providerChangeBody({ plan_kind: "local", api_key: "" })).toEqual({ plan_kind: "local" });
    expect(providerChangeBody({ api_key: "sk-new" })).toEqual({ api_key: "sk-new" });
    expect(providerChangeBody({})).toEqual({});
    expect(providerChangeBody({ models: [] })).toEqual({ models: [] });
    expect(providerChangeBody({ base_url: "" })).toEqual({ base_url: "" });
    expect(providerChangeBody({ base_url: undefined })).toEqual({});
    expect(providerChangeBody({ enabled: false })).toEqual({ enabled: false });
  });

  it("always sends plan_kind in a test when it is known, with the brain's adapter key", () => {
    expect(
      providerTestBody({ provider: "ollama", adapter: "ollama", plan_kind: "local", base_url: "http://ollama:11434", model: "llama3.3:70b" }),
    ).toEqual({
      provider: "ollama",
      adapter: "openai_compat",
      plan_kind: "local",
      base_url: "http://ollama:11434",
      model: "llama3.3:70b",
    });
    expect(providerTestBody({ provider: "anthropic", adapter: "anthropic", plan_kind: "metered" })).toMatchObject({
      adapter: "anthropic",
    });
  });

  it("tests a saved account by id with no key, and a typed key by value", () => {
    expect(providerTestBody({ provider: "openai", plan_kind: "metered", id: "p1" })).toEqual({
      provider: "openai",
      plan_kind: "metered",
      id: "p1",
    });
    expect(providerTestBody({ provider: "openai", plan_kind: "metered", api_key: "sk-typed" })).toEqual({
      provider: "openai",
      plan_kind: "metered",
      api_key: "sk-typed",
    });
  });
});

describe("toGatewayRoute", () => {
  const sent = {
    name: "chat",
    capability: "chat",
    decision: "",
    usable: true,
    hops: [
      {
        position: 1,
        adapter: "anthropic",
        model: "claude-opus-5-5",
        weight: 3,
        retry: 1,
        link_id: "01990000-0000-7000-8000-0000000000a1",
      },
    ],
    installed: false,
    visibility: "team",
    team_ids: ["01990000-0000-7000-8000-0000000000c1"],
    team_names: ["Finance"],
    can_manage: true,
    is_owner: false,
  };

  it("reads a route and its hops, as a workspace route since the brain sends no scope", () => {
    expect(toGatewayRoute(sent)).toEqual({ ...sent, scope: "global", hops: [{ ...sent.hops[0], unavailable: false }] });
    expect(toGatewayRoute({ ...sent, scope: "own", capability: "decide", decision: "yesno" })).toMatchObject({
      scope: "own",
      capability: "decide",
      decision: "yesno",
    });
  });

  it("reads the account a hop names, when the brain sends one", () => {
    expect(
      toGatewayRoute({ ...sent, hops: [{ ...sent.hops[0], account_id: "01990000-0000-7000-8000-0000000000e1" }] }),
    ).toMatchObject({ hops: [{ account_id: "01990000-0000-7000-8000-0000000000e1" }] });
    expect(toGatewayRoute(sent).hops[0]).not.toHaveProperty("account_id");
  });

  it("UPM-487 reads a step's link id and whether its account is hidden", () => {
    const hidden = { position: 2, adapter: "", model: "", weight: 2, retry: 3, link_id: "01990000-0000-7000-8000-0000000000a2", unavailable: true };
    expect(toGatewayRoute({ ...sent, hops: [...sent.hops, hidden] }).hops).toEqual([
      { ...sent.hops[0], unavailable: false },
      hidden,
    ]);
    const { link_id: _dropped, ...noLink } = sent.hops[0]!;
    expect(() => toGatewayRoute({ ...sent, hops: [noLink] })).toThrow("no link_id");
  });

  it("refuses a capability or decision the web does not know, and a hop with no model", () => {
    expect(() => toGatewayRoute({ ...sent, capability: "image" })).toThrow("capability");
    expect(() => toGatewayRoute({ ...sent, decision: "maybe" })).toThrow("decision");
    expect(() => toGatewayRoute({ ...sent, hops: [{ ...sent.hops[0], model: 4 }] })).toThrow("no model");
    expect(() => toGatewayRoute("chat")).toThrow("no route");
  });

  it("UPM-477 reads the share and manage fields strictly", () => {
    expect(toGatewayRoute(sent)).toMatchObject({
      installed: false,
      visibility: "team",
      team_ids: ["01990000-0000-7000-8000-0000000000c1"],
      team_names: ["Finance"],
      can_manage: true,
      is_owner: false,
    });
    expect(toGatewayRoute({ ...sent, team_ids: [], team_names: [], visibility: "private" })).toMatchObject({
      team_ids: [],
      team_names: [],
      visibility: "private",
    });
    const wrong: Record<string, unknown> = {
      installed: "false",
      visibility: "public",
      team_ids: ["ok", 4],
      team_names: "Finance",
      can_manage: 1,
      is_owner: "true",
    };
    for (const key of Object.keys(wrong)) {
      const message = key === "visibility" ? "unknown route visibility" : `no ${key}`;
      const { [key]: _gone, ...absent } = sent as Record<string, unknown>;
      expect(() => toGatewayRoute(absent), `${key} absent`).toThrow(message);
      expect(() => toGatewayRoute({ ...sent, [key]: null }), `${key} null`).toThrow(message);
      expect(() => toGatewayRoute({ ...sent, [key]: wrong[key] }), `${key} wrong type`).toThrow(message);
    }
    expect(() => toGatewayRoute({ ...sent, visibility: "" })).toThrow("unknown route visibility");
  });

  it("UPM-477 reads a step's link id and unavailable strictly", () => {
    const hop = sent.hops[0]!;
    const withHop = (over: Record<string, unknown>) => toGatewayRoute({ ...sent, hops: [{ ...hop, ...over }] }).hops[0];
    expect(() => withHop({ link_id: "" })).toThrow("no link_id");
    expect(() => withHop({ link_id: null })).toThrow("no link_id");
    const { link_id: _dropped, ...noLink } = hop;
    expect(() => toGatewayRoute({ ...sent, hops: [noLink] })).toThrow("no link_id");
    expect(withHop({})?.unavailable).toBe(false);
    expect(withHop({ unavailable: true })?.unavailable).toBe(true);
    expect(withHop({ unavailable: false })?.unavailable).toBe(false);
    expect(() => withHop({ unavailable: null })).toThrow("no unavailable");
    expect(() => withHop({ unavailable: "true" })).toThrow("no unavailable");
    expect(() => withHop({ unavailable: 1 })).toThrow("no unavailable");
  });

  it("refuses an answer with no usable flag", () => {
    expect(() => toGatewayRoute({ ...sent, usable: undefined })).toThrow("no usable");
  });

  it("reads the route id and can_use the Models picker needs", () => {
    expect(toGatewayRoute({ ...sent, id: "01990000-0000-7000-8000-0000000000f1", can_use: false })).toMatchObject({
      id: "01990000-0000-7000-8000-0000000000f1",
      can_use: false,
    });
  });
});

describe("createBrainApi gateway routes", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("UPM-477 saves a route by PATCH with its name and steps only, and reads the route back", async () => {
    const stored = {
      id: "01990000-0000-7000-8000-0000000000f1",
      name: "mine",
      capability: "chat",
      decision: "",
      usable: true,
      hops: [{ position: 1, adapter: "fake", model: "m1", weight: 1, retry: 0, link_id: "01990000-0000-7000-8000-0000000000a9" }],
      installed: false,
      visibility: "private",
      team_ids: [],
      team_names: [],
      can_manage: true,
      is_owner: true,
    };
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(`${init?.method ?? "GET"} ${path} ${typeof init?.body === "string" ? init.body : ""}`.trim());
        if (path === "/api/tasks") return Response.json([]);
        if (path === `/api/gateway/routes/${stored.id}` && init?.method === "PATCH") return Response.json(stored);
        return Response.json({ error: "not found" }, { status: 404 });
      }),
    );
    const api = createBrainApi();
    const saved = await api.gateway.updateRoute(stored.id, {
      name: "mine",
      hops: [
        { link_id: "01990000-0000-7000-8000-0000000000a8", position: 1 },
        { account_id: "01990000-0000-7000-8000-0000000000e1", model: "m1", position: 2 },
      ],
    });
    expect(saved.hops[0]?.link_id).toBe("01990000-0000-7000-8000-0000000000a9");
    expect(calls).toEqual([
      `PATCH /api/gateway/routes/${stored.id} {"name":"mine","hops":[{"link_id":"01990000-0000-7000-8000-0000000000a8","position":1},{"account_id":"01990000-0000-7000-8000-0000000000e1","model":"m1","position":2}]}`,
    ]);
  });

  it("UPM-477 makes, shares and deletes a route on the brain's own paths", async () => {
    const stored = {
      id: "01990000-0000-7000-8000-0000000000f1",
      name: "mine",
      capability: "chat",
      decision: "",
      usable: true,
      hops: [{ position: 1, adapter: "fake", model: "m1", weight: 1, retry: 0, link_id: "01990000-0000-7000-8000-0000000000a9" }],
      installed: false,
      visibility: "everyone",
      team_ids: [],
      team_names: [],
      can_manage: true,
      is_owner: true,
    };
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(`${init?.method ?? "GET"} ${path} ${typeof init?.body === "string" ? init.body : ""}`.trim());
        if (path === "/api/tasks") return Response.json([]);
        if (path === "/api/gateway/routes" && init?.method === "POST") return Response.json(stored, { status: 201 });
        if (path === `/api/gateway/routes/${stored.id}/share`) return Response.json(stored);
        if (path === `/api/gateway/routes/${stored.id}` && init?.method === "DELETE") {
          return new Response(null, { status: 204 });
        }
        return Response.json({ error: "not found" }, { status: 404 });
      }),
    );
    const api = createBrainApi();
    const made = await api.gateway.createRoute({
      name: "mine",
      capability: "chat",
      decision: "",
      hops: [{ account_id: "01990000-0000-7000-8000-0000000000e1", model: "m1", position: 1 }],
    });
    expect(made.id).toBe(stored.id);
    expect((await api.gateway.shareRoute(stored.id, { visibility: "everyone", team_ids: [] })).visibility).toBe("everyone");
    await api.gateway.removeRoute(stored.id);
    expect(calls).toEqual([
      'POST /api/gateway/routes {"name":"mine","capability":"chat","decision":"","hops":[{"account_id":"01990000-0000-7000-8000-0000000000e1","model":"m1","position":1}]}',
      `PUT /api/gateway/routes/${stored.id}/share {"visibility":"everyone","team_ids":[]}`,
      `DELETE /api/gateway/routes/${stored.id}`,
    ]);
  });
});

describe("createBrainApi task refusals", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("keeps the failed task id a 503 sends, and none when the body has no id", async () => {
    const answers = [
      Response.json({ id: "t-fail", status: "Failed", goal: "G", error: "the task sandbox could not start" }, { status: 503 }),
      Response.json({ error: "task runner unavailable" }, { status: 503 }),
    ];
    vi.stubGlobal("fetch", vi.fn<typeof fetch>(async () => answers.shift() ?? new Response(null, { status: 500 })));
    const api = createBrainApi();
    const failed = await api.createTask("G").catch((cause: unknown) => cause);
    expect(failed).toBeInstanceOf(BrainError);
    expect(failed).toMatchObject({ status: 503, error: "the task sandbox could not start", taskId: "t-fail" });
    const busy = await api.createTask("G").catch((cause: unknown) => cause);
    expect(busy).toMatchObject({ status: 503, error: "task runner unavailable" });
    expect((busy as BrainError).taskId).toBeUndefined();
  });

  it("UPM-241 sends proposal_id only when the open names a proposal", async () => {
    const bodies: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (_input: RequestInfo | URL, init?: RequestInit) => {
        bodies.push(typeof init?.body === "string" ? init.body : "");
        return Response.json(head, { status: 201 });
      }),
    );
    const api = createBrainApi();
    const auto = { agentId: "a1", budgetMicroUsd: 2_000_000, idempotencyKey: "k1" };
    await api.createTask("Archive", undefined, auto);
    await api.createTask("Archive", undefined, { ...auto, proposalId: "p1" });
    expect(bodies).toEqual([
      '{"goal":"Archive","auto_run":true,"agent_id":"a1","budget":2000000}',
      '{"goal":"Archive","auto_run":true,"agent_id":"a1","budget":2000000,"proposal_id":"p1"}',
    ]);
  });
});

describe("createBrainApi models", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  const roles = [
    { role: "chat", source: "saved", state: "ready", route: null, model: { account_id: "a1", model_id: "m1" } },
    { role: "summarize", source: "reply", state: "same_as_reply", route: null, model: null },
    { role: "memory_extract", source: "configured", state: "route_missing", route: { id: null, name: "memory-extract" }, model: null },
    { role: "memory_embed", source: "configured", state: "memory_off", route: null, model: null },
  ];

  it("reads the roles, saves and clears the chat default, and has no decisions client", async () => {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(`${init?.method ?? "GET"} ${path} ${typeof init?.body === "string" ? init.body : ""}`.trim());
        if (path === "/api/tasks") return Response.json([]);
        if (path === "/api/models/roles") return Response.json({ roles });
        if (path === "/api/chat/default" && init?.method === "PUT") return Response.json({ role: "chat" });
        if (path === "/api/chat/default" && init?.method === "DELETE") return new Response(null, { status: 204 });
        return Response.json({ error: "not found" }, { status: 404 });
      }),
    );
    const api = createBrainApi();
    expect("decisions" in api).toBe(false);
    expect(await api.models.roles()).toEqual(roles);
    await api.models.setChatDefault({ route_id: "r1" });
    await api.models.clearChatDefault();
    expect(calls).toEqual([
      "GET /api/models/roles",
      'PUT /api/chat/default {"route_id":"r1"}',
      "DELETE /api/chat/default",
    ]);
  });

  it("refuses a role row with a missing key or an unknown state", () => {
    const { model: _model, ...noModel } = roles[1]!;
    expect(() => toModelRole(noModel)).toThrow("no route or model");
    expect(() => toModelRole({ ...roles[0], state: "maybe" })).toThrow("unknown role state");
  });

  it("UPM-370 preserves catalog capabilities and reads effective pricing for mapped models", async () => {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL) => {
        const path = String(input);
        calls.push(path);
        if (path === "/api/providers/catalog?vendor=openai") {
          return Response.json([
            {
              model: "text-embedding-3-small",
              kind: "embedding",
              inputs: ["text"],
              tools: false,
              structured: false,
              reasoning: false,
              context_window: 8192,
              lifecycle: "active",
              input_usd_per_mtok: null,
              output_usd_per_mtok: null,
            },
          ]);
        }
        if (path === "/api/providers/account-1/pricing?model=text-embedding-3-small") {
          return Response.json({
            merged: {
              model: "text-embedding-3-small",
              input_usd_per_mtok: null,
              output_usd_per_mtok: null,
              cache_read_usd_per_mtok: null,
              cache_write_usd_per_mtok: null,
              sources: { input_usd_per_mtok: "none", output_usd_per_mtok: "none", cache_read_usd_per_mtok: "none", cache_write_usd_per_mtok: "none" },
            },
            warnings: [],
          });
        }
        return Response.json({ error: "not found" }, { status: 404 });
      }),
    );

    const api = createBrainApi();
    await expect(api.providers.catalog("openai")).resolves.toEqual([
      expect.objectContaining({
        model: "text-embedding-3-small",
        kind: "embedding",
        inputs: ["text"],
        tools: false,
        structured: false,
        reasoning: false,
        context_window: 8192,
        lifecycle: "active",
        input_usd_per_mtok: null,
      }),
    ]);
    await expect(api.providers.pricing("account-1", "text-embedding-3-small")).resolves.toMatchObject({
      rates: { input: null },
      sources: { input: "none" },
    });
    expect(calls).toEqual([
      "/api/providers/catalog?vendor=openai",
      "/api/providers/account-1/pricing?model=text-embedding-3-small",
    ]);
  });
});

describe("toAgent", () => {
  const sent = {
    id: "01990000-0000-7000-8000-0000000000a1",
    name: "Research",
    description: "Reads widely",
    prompt_overlay: "Cite sources.",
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

  it("reads an agent as the brain sends it", () => {
    expect(toAgent(sent)).toEqual({
      ...sent,
      plan_approval: "risky",
      tool_classes: [],
      connector_ids: [],
      knowledge_folder_ids: [],
      check_criteria: [],
    });
    expect(toAgent({ ...sent, visibility: "everyone", can_manage: false, route: "", model_provider: "", model_id: "" })).toMatchObject({
      visibility: "everyone",
      can_manage: false,
      route: "",
    });
  });

  it("refuses what is not an agent", () => {
    expect(() => toAgent(null)).toThrow("The brain sent no agent.");
    expect(() => toAgent({ ...sent, visibility: "workspace" })).toThrow("unknown visibility");
    expect(() => toAgent({ ...sent, enabled: "yes" })).toThrow("The brain sent no enabled.");
    expect(() => toAgent({ ...sent, usable: undefined })).toThrow("The brain sent no usable.");
    expect(() => toAgent({ ...sent, can_manage: undefined })).toThrow("no can_manage");
    expect(() => toAgent({ ...sent, name: 5 })).toThrow("The brain sent no name.");
  });

  it("UPM-543 reads the plan approval, tools, connectors, folders and checks", () => {
    const full = {
      ...sent,
      plan_approval: "always",
      tool_classes: ["shell", "web"],
      connector_ids: ["github"],
      knowledge_folder_ids: ["00000000-0000-0000-0000-000000000001"],
      check_criteria: [{ rule: "vat" }],
    };
    expect(toAgent(full)).toEqual(full);
    expect(toAgent({ ...sent, plan_approval: "never" }).plan_approval).toBe("never");
    expect(() => toAgent({ ...sent, plan_approval: "maybe" })).toThrow("The brain sent an unknown plan approval mode.");
    expect(() => toAgent({ ...sent, plan_approval: null })).toThrow("The brain sent an unknown plan approval mode.");
    expect(() => toAgent({ ...sent, tool_classes: "shell" })).toThrow("The brain sent no tool_classes.");
  });
});

describe("toArtifactRecord", () => {
  const sent = {
    id: "018f3b2c-7a10-7c4a-8e11-444444444444",
    name: "run-notes.txt",
    kind: "text",
    mime: "text/plain",
    size: 128,
    created_at: "2026-11-18T10:00:00Z",
  };

  it("reads an artifact as the brain sends it", () => {
    expect(toArtifactRecord(sent)).toEqual(sent);
    expect(toArtifactRecord({ ...sent, size: 0, kind: "diff" })).toMatchObject({ size: 0, kind: "diff" });
  });

  it("reads a kind the web does not know as a plain file", () => {
    expect(toArtifactRecord({ ...sent, kind: "video" }).kind).toBe("binary");
    expect(toArtifactRecord({ ...sent, kind: "" }).kind).toBe("binary");
  });

  it("refuses an artifact that is not one", () => {
    expect(() => toArtifactRecord(null)).toThrow("no artifact");
    expect(() => toArtifactRecord([])).toThrow("no artifact");
    expect(() => toArtifactRecord({ ...sent, id: 1 })).toThrow("no id");
    expect(() => toArtifactRecord({ ...sent, name: 1 })).toThrow("no name");
    expect(() => toArtifactRecord({ ...sent, kind: 1 })).toThrow("no kind");
    expect(() => toArtifactRecord({ ...sent, mime: 1 })).toThrow("no mime");
    expect(() => toArtifactRecord({ ...sent, size: "128" })).toThrow("no size");
    expect(() => toArtifactRecord({ ...sent, size: -1 })).toThrow("no size");
    expect(() => toArtifactRecord({ ...sent, size: 1.5 })).toThrow("no size");
    expect(() => toArtifactRecord({ ...sent, created_at: 1 })).toThrow("no created_at");
  });
});

describe("toArtifactDiff", () => {
  const sent = {
    files: [
      { path: "triage.py", before: "old", after: "new" },
      { path: "rules/receipts.yaml", before: null, after: "added" },
      { path: "rules/legacy.yaml", before: "gone", after: null },
    ],
  };

  it("reads a diff, including one with no changes", () => {
    expect(toArtifactDiff(sent)).toEqual(sent);
    expect(toArtifactDiff({ files: [] })).toEqual({ files: [] });
  });

  it("refuses a diff that is not one", () => {
    expect(() => toArtifactDiff(null)).toThrow("no diff");
    expect(() => toArtifactDiff({ files: null })).toThrow("no files");
    expect(() => toArtifactDiff({})).toThrow("no files");
    expect(() => toArtifactDiff({ files: [null] })).toThrow("no file");
    expect(() => toArtifactDiff({ files: [{ before: "a", after: "b" }] })).toThrow("no path");
    expect(() => toArtifactDiff({ files: [{ path: "  ", before: "a", after: "b" }] })).toThrow("no path");
    expect(() => toArtifactDiff({ files: [{ path: "a.py", after: "b" }] })).toThrow("no before");
    expect(() => toArtifactDiff({ files: [{ path: "a.py", before: 1, after: "b" }] })).toThrow("no before");
    expect(() => toArtifactDiff({ files: [{ path: "a.py", before: null, after: null }] })).toThrow("no change");
  });
});

const taskId = "01990000-0000-7000-8000-000000000001";
const artifactId = "018f3b2c-7a10-7c4a-8e11-444444444444";

describe("createBrainApi artifacts", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("reads the live routes, and maps an unknown kind to a file", async () => {
    const record = {
      id: artifactId,
      name: "run-notes.txt",
      kind: "text",
      mime: "text/plain",
      size: 128,
      created_at: "2026-11-18T10:00:00Z",
    };
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(`${init?.method ?? "GET"} ${path}`);
        expect(init?.credentials).toBe("include");
        if (path === "/api/tasks") return Response.json([]);
        if (path === `/api/tasks/${taskId}/artifacts`) {
          return Response.json([record, { ...record, id: "other", name: "clip.mov", kind: "video" }]);
        }
        if (path === `/api/tasks/empty/artifacts`) return Response.json([]);
        if (path === `/api/artifacts/${artifactId}/text`) {
          return new Response("Run 14", { status: 200, headers: { "content-type": "text/plain; charset=utf-8" } });
        }
        if (path === `/api/artifacts/${artifactId}/diff`) {
          return Response.json({ files: [{ path: "a.py", before: null, after: "x" }] });
        }
        return Response.json({ error: "no such artifact" }, { status: 404 });
      }),
    );

    const api = createBrainApi();
    expect(api.artifacts.downloadUrl("run-notes")).toBe("/api/artifacts/run-notes/download");

    const listed = await api.artifacts.list(taskId);
    expect(listed[0]).toEqual(record);
    expect(listed[1]).toMatchObject({ id: "other", kind: "binary" });
    expect(await api.artifacts.list("empty")).toEqual([]);
    expect(await api.artifacts.text(artifactId)).toBe("Run 14");
    expect(await api.artifacts.diff(artifactId)).toEqual({ files: [{ path: "a.py", before: null, after: "x" }] });
    expect(api.artifacts.downloadUrl(artifactId)).toBe(`/api/artifacts/${artifactId}/download`);
    expect(api.artifacts.downloadUrl("a/b")).toBe("/api/artifacts/a%2Fb/download");
    expect(calls).toEqual([
      `GET /api/tasks/${taskId}/artifacts`,
      "GET /api/tasks/empty/artifacts",
      `GET /api/artifacts/${artifactId}/text`,
      `GET /api/artifacts/${artifactId}/diff`,
    ]);
  });

  it("reports a text or diff the brain refuses", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL) => {
        const path = String(input);
        if (path === "/api/tasks") return Response.json([]);
        if (path.endsWith("/text")) return Response.json({ error: "artifact is not text" }, { status: 415 });
        if (path.endsWith("/diff")) return Response.json({ error: "artifact is not a diff" }, { status: 415 });
        return Response.json({ error: "no such artifact" }, { status: 404 });
      }),
    );
    const api = createBrainApi();
    await expect(api.artifacts.text(artifactId)).rejects.toBeInstanceOf(BrainError);
    await expect(api.artifacts.text(artifactId)).rejects.toMatchObject({ status: 415, error: "artifact is not text" });
    await expect(api.artifacts.diff(artifactId)).rejects.toMatchObject({ status: 415, error: "artifact is not a diff" });
  });

  it("UPM-498 rejects every artifact read when the brain answers 404, with no sample files", async () => {
    const fetcher = vi.fn<typeof fetch>(async () => Response.json({ error: "missing" }, { status: 404 }));
    vi.stubGlobal("fetch", fetcher);
    const api = createBrainApi();

    expect(api.artifacts.downloadUrl("run-notes")).toBe("/api/artifacts/run-notes/download");
    await expect(api.artifacts.list("aster-digest")).rejects.toMatchObject({ name: "BrainError", status: 404 });
    await expect(api.artifacts.text("run-notes")).rejects.toMatchObject({ name: "BrainError", status: 404 });
    await expect(api.artifacts.diff("triage-changes")).rejects.toMatchObject({ name: "BrainError", status: 404 });
    expect(fetcher.mock.calls.map(([input]) => String(input))).toEqual([
      "/api/tasks/aster-digest/artifacts",
      "/api/artifacts/run-notes/text",
      "/api/artifacts/triage-changes/diff",
    ]);
  });

  it("uploads and removes avatars against /api/me/avatar", async () => {
    const calls: { method: string; path: string; hasAvatarFile: boolean }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        const method = init?.method ?? "GET";
        const hasAvatarFile = init?.body instanceof FormData && init.body.get("avatar") instanceof File;
        calls.push({ method, path, hasAvatarFile });
        if (path === "/api/tasks") return Response.json([]);
        if (path === "/api/me/avatar" && method === "PUT") {
          return Response.json({ avatar_url: "/api/users/u1/avatar?v=k1" });
        }
        if (path === "/api/me/avatar" && method === "DELETE") {
          return new Response(null, { status: 204 });
        }
        return Response.json({ error: "not found" }, { status: 404 });
      }),
    );

    const api = createBrainApi();
    const file = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "avatar.png", { type: "image/png" });
    const uploaded = await api.me.uploadAvatar(file);
    expect(uploaded).toEqual({ avatar_url: "/api/users/u1/avatar?v=k1" });
    await api.me.removeAvatar();

    expect(calls).toEqual([
      { method: "PUT", path: "/api/me/avatar", hasAvatarFile: true },
      { method: "DELETE", path: "/api/me/avatar", hasAvatarFile: false },
    ]);
  });
});

describe("createBrainApi chats", () => {
  const summary = {
    id: "01990000-0000-7000-8000-0000000000c1",
    title: "Roadmap",
    preview: "Revenue is up.",
    last_activity: "2026-11-08T09:10:00Z",
  };

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("reads the chats by server search, renames and removes them", async () => {
    const calls: string[] = [];
    let renameBody: string | undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(`${init?.method ?? "GET"} ${path}`);
        expect(init?.credentials).toBe("include");
        if (path === "/api/tasks") return Response.json([]);
        if (path === "/api/chats?q=Roadmap") return Response.json([summary]);
        if (path === `/api/chats/${summary.id}` && init?.method === "PATCH") {
          if (typeof init?.body === "string") renameBody = init.body;
          return Response.json({ ...summary, title: "Q4 Planning" });
        }
        if (path === `/api/chats/${summary.id}` && init?.method === "DELETE") {
          return new Response(null, { status: 204 });
        }
        return Response.json({ error: "no such chat" }, { status: 404 });
      }),
    );

    const api = createBrainApi();
    expect(await api.chats.list("Roadmap")).toEqual([summary]);
    expect(await api.chats.rename(summary.id, "Q4 Planning")).toEqual({ ...summary, title: "Q4 Planning" });
    expect(renameBody).toBe(JSON.stringify({ title: "Q4 Planning" }));
    await api.chats.remove(summary.id);
    expect(calls).toEqual([
      "GET /api/chats?q=Roadmap",
      `PATCH /api/chats/${summary.id}`,
      `DELETE /api/chats/${summary.id}`,
    ]);
  });

  it("UPM-539 reads a chat's allowances and revokes one by its encoded name", async () => {
    const calls: string[] = [];
    let rows: unknown = [{ tool: "open_task", created_at: "2026-12-01T09:30:00.123456789Z" }];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(`${init?.method ?? "GET"} ${path}`);
        if (path === `/api/chats/${summary.id}/allowances`) return Response.json(rows);
        if (path === `/api/chats/${summary.id}/allowances/open%2Ftask%20%23x` && init?.method === "DELETE") {
          return new Response(null, { status: 204 });
        }
        return Response.json({ error: "no such allowance" }, { status: 404 });
      }),
    );

    const api = createBrainApi();
    expect(await api.chats.listAllowances(summary.id)).toEqual([{ tool: "open_task", created_at: "2026-12-01T09:30:00.123456789Z" }]);
    await api.chats.revokeAllowance(summary.id, "open/task #x");
    expect(calls).toEqual([
      `GET /api/chats/${summary.id}/allowances`,
      `DELETE /api/chats/${summary.id}/allowances/open%2Ftask%20%23x`,
    ]);
    await expect(api.chats.revokeAllowance(summary.id, "open_task")).rejects.toMatchObject({ status: 404 });
    for (const [bad, message] of [
      [null, "The brain sent no allowances."],
      [{}, "The brain sent no allowances."],
      [[{ tool: 7, created_at: "2026-12-01T09:30:00Z" }], "The brain sent no tool."],
      [[{ tool: "open_task" }], "The brain sent no created_at."],
    ] as const) {
      rows = bad;
      await expect(api.chats.listAllowances(summary.id)).rejects.toThrow(message);
    }
  });
});

describe("createBrainApi knowledge", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  const F = "01990000-0000-7000-8000-0000000000c1";
  const F2 = "01990000-0000-7000-8000-0000000000c2";
  const S = "01990000-0000-7000-8000-0000000000d1";
  const base = `/api/knowledge/folders/${F}`;

  /** One line per request: method, path and the JSON body, or the form fields as JSON. */
  function logLine(path: string, init?: RequestInit) {
    const body = init?.body;
    let shown = "";
    if (typeof body === "string") shown = body;
    else if (body instanceof FormData) {
      const fields: Record<string, string> = {};
      body.forEach((value, key) => {
        fields[key] = typeof value === "string" ? value : value.name;
      });
      shown = JSON.stringify(fields);
    }
    return `${init?.method ?? "GET"} ${path} ${shown}`.trim();
  }

  /** Fakes only fetch; answer decides each reply, and anything it leaves is 404. */
  function fakeBrain(answer: (method: string, path: string) => Response | undefined) {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        calls.push(logLine(path, init));
        return answer(init?.method ?? "GET", path) ?? Response.json({ error: "not found" }, { status: 404 });
      }),
    );
    return calls;
  }

  async function refusal(promise: Promise<unknown>): Promise<Error> {
    try {
      await promise;
    } catch (cause) {
      return cause as Error;
    }
    throw new Error("the call did not fail");
  }

  function fileOf(name: string, size?: number) {
    const file = new File(["Ada brings the ledger."], name, { type: "text/plain" });
    if (size !== undefined) Object.defineProperty(file, "size", { value: size });
    return file;
  }

  const folderRow = { id: F, name: "Specs", source_count: 2, updated_at: "2026-12-02T11:30:00Z", can_edit: false };
  const sourceRows = [
    { id: S, title: "Notes", kind: "markdown", source_ref: "", provenance: "curated", status: "ready", revision: 1, updated_at: "2026-12-02T11:30:00Z", error: "" },
    { id: F2, title: "unreachable.invalid", kind: "url", source_ref: "https://unreachable.invalid/", provenance: "web", status: "failed", revision: 0, updated_at: "2026-12-02T11:31:00Z", error: "fetch failed" },
  ];

  it("UPM-494 reads and writes knowledge on the brain", async () => {
    const calls = fakeBrain((method, path) => {
      const key = `${method} ${path}`;
      if (key === "GET /api/knowledge/folders") return Response.json([folderRow]);
      if (key === "POST /api/knowledge/folders") return Response.json({ id: F2 }, { status: 201 });
      if (key === `PATCH ${base}`) return new Response(null, { status: 204 });
      if (key === `DELETE ${base}`) return new Response(null, { status: 204 });
      if (key === `GET ${base}/sources`) return Response.json(sourceRows);
      if (key === `POST ${base}/sources`) return Response.json({ id: S, revision: 1, chunks: 1, skipped: false }, { status: 201 });
      if (key === `POST ${base}/sources/url`) return Response.json({ id: F2, status: "pending" }, { status: 202 });
      if (key === `POST ${base}/sources/file`) return Response.json({ id: F2, status: "pending" }, { status: 202 });
      if (key === `POST ${base}/sources/${S}/reingest`) return Response.json({ id: S, status: "pending" }, { status: 202 });
      if (key === `DELETE ${base}/sources/${S}`) return new Response(null, { status: 204 });
      if (key === `GET ${base}/search?q=bring%20ledger`) return Response.json([{ source_id: S, seq: 0, body: "Bring the ledger." }]);
      return undefined;
    });
    const api = createBrainApi();
    expect(await api.knowledge.folders.list()).toEqual([folderRow]);
    expect(await api.knowledge.folders.create("  Plans  ")).toEqual({ id: F2 });
    expect(await api.knowledge.folders.rename(F, " Specs 2 ")).toBeUndefined();
    expect(await api.knowledge.sources.list(F)).toEqual([
      { id: S, title: "Notes", kind: "markdown", source_ref: "", provenance: "curated", status: "ready", revision: 1, updated_at: "2026-12-02T11:30:00Z" },
      {
        id: F2,
        title: "unreachable.invalid",
        kind: "url",
        source_ref: "https://unreachable.invalid/",
        provenance: "web",
        status: "failed",
        revision: 0,
        updated_at: "2026-12-02T11:31:00Z",
        error: "fetch failed",
      },
    ]);
    expect(await api.knowledge.sources.addMarkdown(F, { title: " Standup ", body: "Bring the ledger.\n" })).toBeUndefined();
    expect(await api.knowledge.sources.addUrl(F, { url: " https://unreachable.invalid/ " })).toBeUndefined();
    expect(await api.knowledge.sources.addFile(F, { file: fileOf("Rota.txt") })).toBeUndefined();
    expect(await api.knowledge.sources.reingest(F, S)).toBeUndefined();
    expect(await api.knowledge.search(F, "bring ledger")).toEqual([{ source_id: S, seq: 0, body: "Bring the ledger." }]);
    expect(await api.knowledge.sources.remove(F, S)).toBeUndefined();
    expect(await api.knowledge.folders.remove(F)).toBeUndefined();
    expect(calls).toEqual([
      "GET /api/knowledge/folders",
      'POST /api/knowledge/folders {"name":"Plans"}',
      `PATCH ${base} {"name":"Specs 2"}`,
      `GET ${base}/sources`,
      `POST ${base}/sources {"title":"Standup","body":"Bring the ledger.\\n"}`,
      `POST ${base}/sources/url {"url":"https://unreachable.invalid/","title":""}`,
      `POST ${base}/sources/file {"file":"Rota.txt","title":""}`,
      `POST ${base}/sources/${S}/reingest`,
      `GET ${base}/search?q=bring%20ledger`,
      `DELETE ${base}/sources/${S}`,
      `DELETE ${base}`,
    ]);
  });

  it("UPM-581 reads an indexing source and refuses a status it does not know", () => {
    expect(toKnowledgeSource({ ...sourceRows[0], status: "indexing" }).status).toBe("indexing");
    expect(() => toKnowledgeSource({ ...sourceRows[0], status: "unknown" })).toThrow("The brain sent an unknown status.");
  });

  it("UPM-498 refuses knowledge calls when the brain answers 404, with no sample folders", async () => {
    const calls = fakeBrain(() => undefined);
    const api = createBrainApi();
    await expect(api.knowledge.folders.list()).rejects.toMatchObject({ name: "BrainError", status: 404 });
    await expect(api.knowledge.folders.create("Plans")).rejects.toMatchObject({ name: "BrainError", status: 404 });
    await expect(api.knowledge.sources.list("folder-product")).rejects.toMatchObject({
      name: "BrainError",
      status: 404,
      message: "That folder is not in the workspace.",
    });
    await expect(api.knowledge.search("folder-product", "ledger")).rejects.toMatchObject({ name: "BrainError", status: 404 });
    expect(calls).toEqual([
      "GET /api/knowledge/folders",
      'POST /api/knowledge/folders {"name":"Plans"}',
      "GET /api/knowledge/folders/folder-product/sources",
      "GET /api/knowledge/folders/folder-product/search?q=ledger",
    ]);
  });

  it("UPM-494 shows today's sentence before any request and the brain's text after", async () => {
    let answer: (method: string, path: string) => Response | undefined = () => undefined;
    const calls = fakeBrain((method, path) => answer(method, path));
    const api = createBrainApi();
    await api.knowledge.folders.list().catch(() => undefined);
    calls.length = 0;

    expect((await refusal(api.knowledge.folders.create("  "))).message).toBe("Name the folder.");
    expect((await refusal(api.knowledge.folders.rename(F, ""))).message).toBe("Name the folder.");
    expect((await refusal(api.knowledge.sources.addMarkdown(F, { title: "", body: "x" }))).message).toBe("Give the source a title.");
    expect((await refusal(api.knowledge.sources.addMarkdown(F, { title: "T", body: "  " }))).message).toBe("Paste some Markdown.");
    expect((await refusal(api.knowledge.sources.addUrl(F, { url: "ftp://x" }))).message).toBe(
      "Enter a web address that starts with http:// or https://.",
    );
    expect((await refusal(api.knowledge.sources.addFile(F, { file: fileOf("Big.txt", 32 * 1024 * 1024 + 1) }))).message).toBe(
      "That file is 32.0 MiB. The limit is 32 MiB.",
    );
    expect(calls).toEqual([]);

    answer = () => Response.json({ error: "the knowledge input was refused" }, { status: 400 });
    const refused = await refusal(api.knowledge.sources.addUrl(F, { url: "https://localhost/" }));
    expect(refused).toBeInstanceOf(BrainError);
    expect((refused as BrainError).status).toBe(400);
    expect(refused.message).toBe("the knowledge input was refused");

    const every: Array<[string, () => Promise<unknown>, string | null]> = [
      ["folders.list", () => api.knowledge.folders.list(), null],
      ["folders.create", () => api.knowledge.folders.create("Plans"), null],
      ["folders.rename", () => api.knowledge.folders.rename(F, "Plans"), "That folder is not in the workspace."],
      ["folders.remove", () => api.knowledge.folders.remove(F), "That folder is not in the workspace."],
      ["sources.list", () => api.knowledge.sources.list(F), "That folder is not in the workspace."],
      ["sources.addMarkdown", () => api.knowledge.sources.addMarkdown(F, { title: "T", body: "B" }), "That folder is not in the workspace."],
      ["sources.addUrl", () => api.knowledge.sources.addUrl(F, { url: "https://example.com/" }), "That folder is not in the workspace."],
      ["sources.addFile", () => api.knowledge.sources.addFile(F, { file: fileOf("Rota.txt") }), "That folder is not in the workspace."],
      ["sources.reingest", () => api.knowledge.sources.reingest(F, S), "That source is not in this folder."],
      ["sources.remove", () => api.knowledge.sources.remove(F, S), "That source is not in this folder."],
      ["search", () => api.knowledge.search(F, "ledger"), "That folder is not in the workspace."],
    ];

    answer = () => Response.json({ error: "knowledge" }, { status: 500 });
    for (const [name, run] of every) {
      const cause = await refusal(run());
      expect([name, cause instanceof BrainError, (cause as BrainError).status, cause.message]).toEqual([name, true, 500, "knowledge"]);
    }

    answer = () => Response.json({ error: "not found" }, { status: 404 });
    for (const [name, run, sentence] of every) {
      const cause = await refusal(run());
      expect([name, cause instanceof BrainError, (cause as BrainError).status, cause.message]).toEqual([
        name,
        true,
        404,
        sentence ?? "not found",
      ]);
    }
  });

  it("UPM-494 refuses a folder row without can_edit", () => {
    const partial: Record<string, unknown> = { ...folderRow };
    delete partial.can_edit;
    expect(() => toKnowledgeFolder(partial)).toThrow("The brain sent no can_edit.");
  });

  it("UPM-52.1 saves a clip with the session cookie and reads the 201 body", async () => {
    const fetcher = vi.fn<typeof fetch>(async () =>
      Response.json({ id: "src-1", revision: 1, chunks: 1, skipped: false }, { status: 201 }),
    );
    vi.stubGlobal("fetch", fetcher);
    const api = createBrainApi();
    const saved = await api.knowledge.sources.addClip(F, {
      url: "https://example.com/page",
      title: "Page",
      markdown: "Hello clip.",
    });
    expect(saved).toEqual({ id: "src-1", revision: 1, chunks: 1, skipped: false });
    expect(fetcher.mock.calls).toEqual([
      [
        `${base}/sources/clip`,
        {
          credentials: "include",
          method: "POST",
          headers: { "content-type": "application/json" },
          body: '{"url":"https://example.com/page","title":"Page","markdown":"Hello clip."}',
        },
      ],
    ]);
  });
});

describe("createBrainApi with no brain", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("UPM-498 rejects the task list with the brain's 404 and never shows sample tasks", async () => {
    const fetcher = vi.fn<typeof fetch>(async () => Response.json({ error: "missing" }, { status: 404 }));
    vi.stubGlobal("fetch", fetcher);
    const api = createBrainApi();

    await expect(api.listTasks()).rejects.toMatchObject({ name: "BrainError", status: 404, error: "missing" });
    await expect(api.listTasks()).rejects.toMatchObject({ name: "BrainError", status: 404 });
    expect(fetcher.mock.calls.map(([input]) => String(input))).toEqual(["/api/tasks", "/api/tasks"]);
  });

  it("UPM-498 rejects tasks and chats when there is no network, with no sample data", async () => {
    const fetcher = vi.fn<typeof fetch>(async () => {
      throw new TypeError("Failed to fetch");
    });
    vi.stubGlobal("fetch", fetcher);
    const api = createBrainApi();

    await expect(api.listTasks()).rejects.toThrow("Failed to fetch");
    await expect(api.chats.list()).rejects.toThrow("Failed to fetch");
    expect(fetcher.mock.calls.map(([input]) => String(input))).toEqual(["/api/tasks", "/api/chats"]);
  });
});

describe("createBrainApi session", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  function answer(response: () => Response) {
    const fetcher = vi.fn<typeof fetch>(async () => response());
    vi.stubGlobal("fetch", fetcher);
    return fetcher;
  }

  const html = "<html><body>Bad gateway</body></html>";

  it("UPM-498 reads the signed-in person the brain names", async () => {
    const fetcher = answer(() => Response.json({ user_id: "ada", sign_in_method: "password", has_password: true }));
    const api = createBrainApi();
    expect(await api.session.get()).toEqual({
      memberId: "ada",
      view: "admin",
      signIn: "password",
      passwordSet: true,
      offerDismissed: false,
      avatarUrl: null,
    });
    expect(await api.me.current()).toMatchObject({ memberId: "ada" });
    expect(fetcher.mock.calls.map(([input]) => String(input))).toEqual(["/api/session", "/api/session"]);
  });

  it("UPM-498 rejects a 401 unauthorized as a sign-out", async () => {
    answer(() => Response.json({ error: "unauthorized" }, { status: 401 }));
    await expect(createBrainApi().session.get()).rejects.toMatchObject({ name: "BrainError", status: 401, error: "unauthorized" });
  });

  it("UPM-498 rejects a 401 with an empty body with no error text", async () => {
    answer(() => new Response(null, { status: 401 }));
    const cause = await createBrainApi().session.get().catch((error: unknown) => error);
    expect(cause).toBeInstanceOf(BrainError);
    expect(cause).toMatchObject({ status: 401, error: undefined });
  });

  it("UPM-498 rejects a 503", async () => {
    answer(() => Response.json({ error: "unavailable" }, { status: 503 }));
    await expect(createBrainApi().session.get()).rejects.toMatchObject({ name: "BrainError", status: 503 });
  });

  it("UPM-498 rejects a 502 proxy page", async () => {
    answer(() => new Response(html, { status: 502, headers: { "content-type": "text/html" } }));
    await expect(createBrainApi().session.get()).rejects.toMatchObject({ name: "BrainError", status: 502, error: undefined });
  });

  it("UPM-498 rejects a 200 that is not JSON", async () => {
    answer(() => new Response(html, { status: 200, headers: { "content-type": "text/html" } }));
    await expect(createBrainApi().session.get()).rejects.toThrow("The brain sent no JSON.");
  });

  it("UPM-498 rejects a network failure as status 0", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async () => {
        throw new TypeError("Failed to fetch");
      }),
    );
    await expect(createBrainApi().session.get()).rejects.toMatchObject({ name: "BrainError", status: 0 });
  });
});

describe("connector rules", () => {
  it("UPM-219 reads and saves connector rules on the brain", async () => {
    const requests: Array<{ path: string; method?: string; body: BodyInit | null | undefined }> = [];
    let answer: unknown = { read: "allow", change: "ask", delete: "ask" };
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = String(input);
        if (path.startsWith("/api/connectors/")) requests.push({ path, method: init?.method, body: init?.body });
        return Response.json(answer);
      }),
    );
    try {
      const api = createBrainApi();
      expect(await api.connectors.rules.get("github")).toEqual({ read: "allow", change: "ask", delete: "ask" });
      answer = { read: "allow", change: "block", delete: "ask" };
      expect(await api.connectors.rules.put("github", { change: "block" })).toEqual({
        read: "allow",
        change: "block",
        delete: "ask",
      });
      expect(requests).toEqual([
        { path: "/api/connectors/github/rules", method: undefined, body: undefined },
        { path: "/api/connectors/github/rules", method: "PUT", body: '{"change":"block"}' },
      ]);

      answer = { read: "allow", change: "ask", delete: "allow" };
      await expect(api.connectors.rules.get("github")).rejects.toThrow("The brain sent an unknown delete.");
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
