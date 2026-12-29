import { BrainError } from "../../app/api";
import { formatTokens, formatUsd } from "../usage/format";
import type { ChatLine, ChatSummary } from "./types";

export const chatDays = ["Today", "Yesterday", "Earlier"] as const;

export type ChatDay = (typeof chatDays)[number];

const dayMs = 24 * 60 * 60 * 1000;

const clock = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit", hour12: false });
const date = new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short" });

function startOfDay(value: Date) {
  return new Date(value.getFullYear(), value.getMonth(), value.getDate());
}

export function chatDay(iso: string, now: Date): ChatDay {
  const at = new Date(iso).getTime();
  const today = startOfDay(now).getTime();
  if (at >= today) return "Today";
  // A day is not always 24 hours when the clocks change, so step by calendar day.
  const yesterday = startOfDay(new Date(today - dayMs / 2)).getTime();
  if (at >= yesterday) return "Yesterday";
  return "Earlier";
}

/** The time of day for today and yesterday, the date for anything older. */
export function formatActivity(iso: string, now: Date): string {
  const at = new Date(iso);
  return chatDay(iso, now) === "Earlier" ? date.format(at) : clock.format(at);
}

export type ListedChat = ChatSummary & { time: string };

/**
 * Groups keep the order they are given, so a newest first list stays newest
 * first. Each chat carries the time or date to show beside it.
 */
export function groupByDay(chats: readonly ChatSummary[], now: Date) {
  return chatDays
    .map((day) => ({
      day,
      chats: chats
        .filter((chat) => chatDay(chat.last_activity, now) === day)
        .map((chat): ListedChat => ({ ...chat, time: formatActivity(chat.last_activity, now) })),
    }))
    .filter((group) => group.chats.length > 0);
}

// A message costs fractions of a cent, so the usual two decimals would turn a
// known cost into $0.00. Show up to four, and never fewer than two.
const cost = new Intl.NumberFormat("en-GB", {
  style: "currency",
  currency: "USD",
  minimumFractionDigits: 2,
  maximumFractionDigits: 4,
});

/**
 * Unknown stays Unknown, and a known cost is never rounded down to nothing.
 */
export function formatCost(value: number | null): string {
  if (value === null) return formatUsd(null);
  if (value > 0 && value < 0.0001) return `Under ${cost.format(0.0001)}`;
  return cost.format(value);
}

const wholeDollars = new Intl.NumberFormat("en-GB", {
  style: "currency",
  currency: "USD",
  maximumFractionDigits: 0,
});

/** A cost to the micro-dollar, for the reply's detail only. */
export function formatExactMicroUsd(micro: number): string {
  const dollars = Math.floor(micro / 1_000_000);
  const frac = String(micro % 1_000_000).padStart(6, "0").replace(/0+$/, "");
  const padded = frac.length < 2 ? frac.padEnd(2, "0") : frac;
  return `${wholeDollars.format(dollars)}.${padded}`;
}

/** A reply's cost in its short form. cost_usd stands in only where the exact cost is missing. */
export function replyCost(line: ChatLine): string {
  return formatCost(line.cost_micro_usd != null ? line.cost_micro_usd / 1_000_000 : line.cost_usd);
}

export type CostState = "not_billed" | "unknown" | "estimated" | "exact";

/** What is known of a reply's cost. An estimate with no cost is unknown. */
export function costState(line: ChatLine): CostState {
  if (line.price_source === "not_billed") return "not_billed";
  if (line.cost_micro_usd == null && line.cost_usd == null) return "unknown";
  return line.estimated === true || line.price_source === "estimate" ? "estimated" : "exact";
}

/**
 * The newest finished reply that knows its last call's context. A pinned model
 * brings its own window; without one the reply must carry the window it had.
 */
export function latestContextReply(lines: readonly ChatLine[], hasPin: boolean): ChatLine | undefined {
  return [...lines].reverse().find((line) => {
    const status = line.status ?? "done";
    return (
      line.role === "assistant" &&
      (status === "done" || status === "stopped") &&
      line.context_tokens != null &&
      line.context_tokens >= 0 &&
      (hasPin || (line.context_window ?? 0) > 0)
    );
  });
}

/** How full a context window is, or null with no window to measure against. percent is for the bar, so it stops at 100. */
export function contextMeter(tokens: number, window: number | null | undefined): { text: string; percent: number } | null {
  if (window == null || !Number.isFinite(window) || window <= 0) return null;
  const percent = Math.floor((tokens * 100) / window);
  return {
    text: `Context: ${formatTokens(tokens)} / ${formatTokens(window)} (${percent}%)`,
    percent: Math.min(100, percent),
  };
}

export type SpendMeter = { state: "hidden" | "near" | "reached"; used: number; percent: number };

/**
 * Where a monthly limit stands, held spend included. The state is decided on
 * whole micro-USD, so 80% is near exactly, and the percentage is rounded down,
 * so it never reads 100% below the limit. A limit of 0 is always reached.
 */
export function spendMeter(spent: number, held: number, limit: number | null): SpendMeter {
  if (limit === null || ![spent, held, limit].every((amount) => Number.isSafeInteger(amount) && amount >= 0)) {
    return { state: "hidden", used: 0, percent: 0 };
  }
  const used = BigInt(spent) + BigInt(held);
  const cap = BigInt(limit);
  return {
    state: used >= cap ? "reached" : used * 5n >= cap * 4n ? "near" : "hidden",
    used: Number(used),
    percent: cap === 0n ? 100 : Number((used * 100n) / cap),
  };
}

function compactTokens(count: number): string {
  if (count < 1000) return String(count);
  const k = count / 1000;
  return `${k >= 100 ? Math.round(k) : Number(k.toFixed(1))}k`;
}

/** Formats input/output token counts as `24.2k→1.1k tok`. */
export function formatTokenPair(inputTokens: number, outputTokens: number): string {
  return `${compactTokens(inputTokens)}→${compactTokens(outputTokens)} tok`;
}

/** Formats response duration in milliseconds as `450ms` or `28.1s`. */
export function formatDurationMs(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)}ms`;
  return `${Number((ms / 1000).toFixed(1))}s`;
}

/**
 * The newest line is the user's and a reply comes on its own: the stub writes
 * an assistant line a moment later, and the brain marks a line it has no reply
 * for as pending, so a reload still shows the wait.
 */
export function awaitingReply(lines: readonly ChatLine[] | undefined, replyFollows: boolean): boolean {
  const last = lines?.at(-1);
  return last?.role === "user" && (replyFollows || last.pending === true);
}

/** A 403 means the chat can be read but not written in. A 409 means a reply is already running. Any other problem is shown as it comes. */
export function sendRefusal(error: unknown): string {
  if (error instanceof BrainError && error.status === 409) return "A reply is already under way in this chat.";
  if (error instanceof BrainError && error.status === 403) return "You can read this chat but not write in it.";
  return error instanceof Error ? error.message : String(error);
}

/** A hold decision the brain refused: a passkey still owed, a hold gone stale, or a send refusal. */
export function holdRefusal(error: unknown): string {
  if (error instanceof BrainError && error.status === 403 && error.error === "sign in again") return "Approval needs your passkey.";
  if (error instanceof BrainError && (error.status === 409 || error.status === 404)) {
    return "This approval was already decided or has expired.";
  }
  return sendRefusal(error);
}
