import { describe, expect, it } from "vitest";

import { BrainError } from "../../app/api";
import { StepUpCanceled } from "../../app/passkeys";
import {
  awaitingReply,
  chatDay,
  contextMeter,
  costState,
  formatActivity,
  formatCost,
  formatExactMicroUsd,
  groupByDay,
  holdRefusal,
  latestContextReply,
  replyCost,
  sendRefusal,
  spendMeter,
} from "./format";
import type { ChatLine, ChatSummary } from "./types";

// 5 November 2026, 10:30 local time.
const now = new Date(2026, 10, 5, 10, 30);

function at(day: number, hour: number, minute = 0) {
  return new Date(2026, 10, day, hour, minute).toISOString();
}

function chat(id: string, last_activity: string): ChatSummary {
  return { id, title: id, preview: "", last_activity };
}

function line(role: ChatLine["role"]): ChatLine {
  return { id: role, role, body: "", model: null, tokens: 1, cost_usd: null, at: at(5, 9) };
}

describe("UPM-201 chat list days", () => {
  it("UPM-201 puts a chat in Today, Yesterday or Earlier by calendar day", () => {
    expect(chatDay(at(5, 0, 1), now)).toBe("Today");
    expect(chatDay(at(4, 23, 59), now)).toBe("Yesterday");
    expect(chatDay(at(4, 0, 0), now)).toBe("Yesterday");
    expect(chatDay(at(3, 23, 59), now)).toBe("Earlier");
  });

  it("UPM-201 keeps the given order inside a day and drops empty days", () => {
    const groups = groupByDay([chat("b", at(5, 9)), chat("a", at(5, 8)), chat("c", at(1, 8))], now);

    expect(groups.map((group) => group.day)).toEqual(["Today", "Earlier"]);
    expect(groups[0]?.chats.map((item) => item.id)).toEqual(["b", "a"]);
    expect(groups[0]?.chats.map((item) => item.time)).toEqual(["09:00", "08:00"]);
    expect(groups[1]?.chats[0]?.time).toBe("1 Nov");
  });

  it("UPM-201 shows a time for recent chats and a date for older ones", () => {
    expect(formatActivity(at(5, 9, 42), now)).toBe("09:42");
    expect(formatActivity(at(4, 16, 30), now)).toBe("16:30");
    expect(formatActivity(at(1, 11, 5), now)).toBe("1 Nov");
  });
});

describe("UPM-201 chat cost", () => {
  it("UPM-201 shows an unknown cost as Unknown", () => {
    expect(formatCost(null)).toBe("Unknown");
  });

  it("UPM-201 keeps a known sub-cent cost from rounding to nothing", () => {
    expect(formatCost(0.0002)).toBe("US$0.0002");
    expect(formatCost(0.002)).toBe("US$0.002");
    expect(formatCost(1.5)).toBe("US$1.50");
    expect(formatCost(0.00001)).toBe("Under US$0.0001");
  });

  it("UPM-201 shows a genuine zero as zero, distinct from Unknown", () => {
    expect(formatCost(0)).toBe("US$0.00");
    expect(formatCost(0)).not.toBe(formatCost(null));
  });
});

describe("UPM-201 awaiting a reply", () => {
  it("UPM-201 UPM-251 waits only when the newest line is the user's and a reply is owed, by the page or by a pending marker", () => {
    expect(awaitingReply(undefined, true)).toBe(false);
    expect(awaitingReply([], true)).toBe(false);
    expect(awaitingReply([line("user")], true)).toBe(true);
    expect(awaitingReply([line("user"), line("assistant")], true)).toBe(false);
    // Without a pending marker the brain has nothing owed, so a user line there is not a wait.
    expect(awaitingReply([line("user")], false)).toBe(false);
    expect(awaitingReply([{ ...line("user"), pending: true }], false)).toBe(true);
    expect(awaitingReply([{ ...line("user"), pending: true }, line("assistant")], false)).toBe(false);
  });
});

describe("UPM-201 send refusals", () => {
  it("UPM-201 puts a 403 on send as a sentence about reading but not writing", () => {
    expect(sendRefusal(new BrainError(403, "needs a chat you can edit"))).toBe(
      "You can read this chat but not write in it.",
    );
  });

  it("UPM-319 puts a 409 on send as a reply already under way", () => {
    expect(sendRefusal(new BrainError(409, "a reply is already on its way"))).toBe(
      "A reply is already under way in this chat.",
    );
  });

  it("UPM-201 shows any other problem as it comes", () => {
    expect(sendRefusal(new BrainError(400, "a chat needs a line"))).toBe("a chat needs a line");
    expect(sendRefusal(new Error("The brain is offline."))).toBe("The brain is offline.");
    expect(sendRefusal("offline")).toBe("offline");
  });
});

describe("UPM-471 hold refusals", () => {
  it("UPM-471 words a hold refusal", () => {
    expect(holdRefusal(new BrainError(403, "sign in again"))).toBe("Approval needs your passkey.");
    expect(holdRefusal(new BrainError(409, "that hold was already decided"))).toBe(
      "This approval was already decided or has expired.",
    );
    expect(holdRefusal(new BrainError(404, "no such hold"))).toBe("This approval was already decided or has expired.");
    expect(holdRefusal(new BrainError(403, "unauthorized"))).toBe("You can read this chat but not write in it.");
    expect(holdRefusal(new Error("x"))).toBe("x");
  });

  it("UPM-532 8.j says nothing was changed when the step-up before a decision is canceled", () => {
    expect(holdRefusal(new StepUpCanceled())).toBe("Nothing was changed.");
  });
});

describe("UPM-550 reply cost", () => {
  const reply = (extra: Partial<ChatLine>): ChatLine => ({ ...line("assistant"), ...extra });

  it("UPM-550 1.a 1.b words a known micro cost short in the meta row and exact in the detail", () => {
    expect(replyCost(reply({ cost_micro_usd: 17, cost_usd: 0.000017 }))).toBe("Under US$0.0001");
    expect(replyCost(reply({ cost_micro_usd: 3100, cost_usd: 0.0031 }))).toBe("US$0.0031");
    expect(replyCost(reply({ cost_micro_usd: 2000, cost_usd: 0.002 }))).toBe("US$0.002");
    expect(replyCost(reply({ cost_micro_usd: 0, cost_usd: 5 }))).toBe("US$0.00");
    expect(formatExactMicroUsd(17)).toBe("US$0.000017");
    expect(formatExactMicroUsd(3100)).toBe("US$0.0031");
    expect(formatExactMicroUsd(0)).toBe("US$0.00");
    expect(formatExactMicroUsd(8_589_934_592_000_001)).toBe("US$8,589,934,592.000001");
  });

  it("UPM-550 1.c uses cost_usd only without a micro cost, and never makes an unknown cost zero", () => {
    expect(replyCost(reply({ cost_usd: 0.0031 }))).toBe("US$0.0031");
    expect(replyCost(reply({ cost_usd: null }))).toBe("Unknown");
    expect(replyCost(reply({ cost_usd: null, cost_micro_usd: null }))).toBe("Unknown");
  });

  it("UPM-550 1.c names the cost state: not billed, then unknown, then estimated, then exact", () => {
    expect(costState(reply({ price_source: "not_billed", cost_usd: null }))).toBe("not_billed");
    expect(costState(reply({ price_source: "not_billed", cost_micro_usd: 0, estimated: true }))).toBe("not_billed");
    expect(costState(reply({ cost_usd: null, cost_micro_usd: null }))).toBe("unknown");
    expect(costState(reply({ cost_usd: null, estimated: true }))).toBe("unknown");
    expect(costState(reply({ cost_usd: null, price_source: "estimate" }))).toBe("unknown");
    expect(costState(reply({ cost_micro_usd: 17, estimated: true }))).toBe("estimated");
    expect(costState(reply({ cost_micro_usd: 17, price_source: "estimate" }))).toBe("estimated");
    expect(costState(reply({ cost_micro_usd: 17, price_source: "provider", estimated: false }))).toBe("exact");
    expect(costState(reply({ cost_usd: 0 }))).toBe("exact");
  });
});

describe("UPM-550 spend meter", () => {
  const limit = 100_000_000;

  it("UPM-550 4.a warns at exactly 80%, held spend included, and never reads 100% below the limit", () => {
    expect(spendMeter(79_999_999, 0, limit).state).toBe("hidden");
    expect(spendMeter(80_000_000, 0, limit)).toEqual({ state: "near", used: 80_000_000, percent: 80 });
    expect(spendMeter(95_000_000, 0, limit)).toEqual({ state: "near", used: 95_000_000, percent: 95 });
    expect(spendMeter(99_600_000, 0, limit)).toEqual({ state: "near", used: 99_600_000, percent: 99 });
    expect(spendMeter(79_000_000, 1_000_000, limit)).toEqual({ state: "near", used: 80_000_000, percent: 80 });
    expect(spendMeter(79_000_000, 999_999, limit).state).toBe("hidden");
  });

  it("UPM-550 4.a reads a full or zero limit as reached, and no limit as hidden", () => {
    expect(spendMeter(limit, 0, limit)).toEqual({ state: "reached", used: limit, percent: 100 });
    expect(spendMeter(99_000_000, 1_000_000, limit).state).toBe("reached");
    expect(spendMeter(0, 0, 0)).toEqual({ state: "reached", used: 0, percent: 100 });
    expect(spendMeter(limit, 0, null).state).toBe("hidden");
  });

  it("UPM-550 4.a decides past the safe integers and hides on a bad amount", () => {
    const max = Number.MAX_SAFE_INTEGER;
    // As a Number, max - 1 + max cannot be told from its neighbors.
    expect(spendMeter(max - 1, 0, max)).toEqual({ state: "near", used: max - 1, percent: 99 });
    expect(spendMeter(max, max, max).state).toBe("reached");
    for (const bad of [-1, 1.5, Number.NaN, max + 1]) {
      expect(spendMeter(bad, 0, limit).state).toBe("hidden");
      expect(spendMeter(limit, bad, limit).state).toBe("hidden");
      expect(spendMeter(limit, 0, bad).state).toBe("hidden");
    }
  });
});

describe("UPM-550 context meter", () => {
  const reply = (id: string, extra: Partial<ChatLine>): ChatLine => ({ ...line("assistant"), id, ...extra });
  const known = { context_tokens: 41_000, context_window: 200_000 };

  it("UPM-550 3.a floors the percentage, caps only the bar and divides by positive windows alone", () => {
    expect(contextMeter(41_000, 200_000)).toEqual({ text: "Context: 41,000 / 200,000 (20%)", percent: 20 });
    expect(contextMeter(29, 100)).toEqual({ text: "Context: 29 / 100 (29%)", percent: 29 });
    expect(contextMeter(250_000, 200_000)).toEqual({ text: "Context: 250,000 / 200,000 (125%)", percent: 100 });
    expect(contextMeter(0, 200_000)).toEqual({ text: "Context: 0 / 200,000 (0%)", percent: 0 });
    for (const window of [undefined, null, 0, -1, Number.NaN, Number.POSITIVE_INFINITY]) {
      expect(contextMeter(41_000, window)).toBeNull();
    }
  });

  it("UPM-550 3.a 3.b takes the newest done or stopped reply that has its context", () => {
    expect(latestContextReply([reply("a", known), reply("b", { ...known, status: "stopped" })], false)?.id).toBe("b");
    expect(latestContextReply([reply("a", known), reply("b", { ...known, status: "failed" })], false)?.id).toBe("a");
    expect(latestContextReply([reply("a", { ...known, status: "done" }), reply("b", { ...known, status: "pending" })], false)?.id).toBe("a");
    expect(latestContextReply([reply("a", known), { ...line("user"), ...known }], false)?.id).toBe("a");
    expect(latestContextReply([reply("a", { context_tokens: 0, context_window: 1 })], false)?.id).toBe("a");
    // Never tokens, input or output in place of the context.
    expect(latestContextReply([reply("a", { tokens: 9, input_tokens: 8, output_tokens: 1, context_window: 200_000 })], false)).toBeUndefined();
    expect(latestContextReply([], false)).toBeUndefined();
  });

  it("UPM-550 3.a needs the reply's own window only without a pin", () => {
    const lines = [reply("a", known), reply("b", { context_tokens: 7 })];
    expect(latestContextReply(lines, false)?.id).toBe("a");
    expect(latestContextReply(lines, true)?.id).toBe("b");
    expect(latestContextReply([reply("a", { context_tokens: 7, context_window: 0 })], false)).toBeUndefined();
  });
});
