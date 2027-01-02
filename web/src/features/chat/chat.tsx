import { Anchor, Card, Popover, Progress, Stack, Text, ThemeIcon, Title, Tooltip, useMantineTheme } from "@mantine/core";
import { useMediaQuery } from "@mantine/hooks";
import { IconCheck, IconGitBranch, IconInfoCircle, IconLayoutSidebar, IconPencil, IconPlus, IconRefresh, IconSearch, IconServer, IconShare, IconTrash } from "@tabler/icons-react";
import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Fragment, useCallback, useEffect, useLayoutEffect, useRef, useState, type ChangeEvent } from "react";
import { Button, ChatMessage, ChatThread, Composer, CopyButton, IconButton, Input, StatusAlert, Wordmark } from "@upmo-ai/components";
import type { ComposerOption } from "@upmo-ai/components";

import {
  agentsQueryKey,
  BrainError,
  chatAllowancesQueryKey,
  chatQueryKey,
  chatShareQueryKey,
  chatsQueryKey,
  gatewayRoutesQueryKey,
  meQueryKey,
  providerPricingQueryKey,
  providersQueryKey,
  sessionQueryKey,
  usageLimitsQueryKey,
  useApi,
  useWrite,
  type Chat,
  type ChatLine,
  type ChatPicks,
  type ChatSummary,
} from "../../app/api";
import { adminRolesQuery, membersQuery, signedInRow } from "../../app/shell";
import { choicesFor } from "../identity/members";
import { canAccessAdminPath, sampleAdminPermissions } from "../identity/rules";
import { ShareDialog } from "../identity/share-dialog";
import { MarkdownView } from "../artifacts/markdown-view";
import { ShellIcon } from "../../ui/icons";
import { formatMicroUsd, formatTokens } from "../usage/format";
import {
  awaitingReply,
  contextMeter,
  costState,
  formatCost,
  formatDurationMs,
  formatExactMicroUsd,
  formatTokenPair,
  groupByDay,
  holdRefusal,
  latestContextReply,
  replyCost,
  sendRefusal,
  spendMeter,
  type CostState,
} from "./format";
import { HoldAnnouncer, HoldCard } from "./hold-card";
import { ToolRows } from "./tool-rows";
import {
  AUTO,
  chatPicks,
  chatRoutes,
  loadPicks,
  modelChoices,
  modelDescription,
  modelLabel,
  pickableAgents,
  ROUTE_PREFIX,
  savePicks,
  validPicks,
  type Picks,
} from "./picks";
import { attemptsText, keepPending, limitText, noticeText, resetText, stoppedAtLimit, useChatStream } from "./stream";
import type { ChatAttempt, ChatPriceSource } from "./types";

import "./chat.css";

// How often the open chat is read again while a reply is awaited.
const REPLY_POLL_MS = 300;
const MAX_ATTACHMENTS = 10;
const MAX_ATTACHMENT_BYTES = 20 * 1024 * 1024;
const MAX_IMAGE_BYTES = 5 * 1024 * 1024;
const ATTACHMENT_ACCEPT = ".txt,.md,.pdf,.docx,.html,.htm,.png,.jpg,.jpeg,.webp,.gif";

function isImageFile(file: File): boolean {
  return /\.(png|jpe?g|webp|gif)$/i.test(file.name);
}

function attachmentLimitError(files: readonly File[]): string | undefined {
  if (files.length > MAX_ATTACHMENTS) {
    return `You can attach at most ${MAX_ATTACHMENTS} files per message.`;
  }
  if (files.some((file) => isImageFile(file) && file.size > MAX_IMAGE_BYTES)) {
    return "Each image must be 5 MB or smaller.";
  }
  const totalBytes = files.reduce((sum, file) => sum + file.size, 0);
  if (totalBytes > MAX_ATTACHMENT_BYTES) {
    return "Attachments must total 20 MB or less.";
  }
  return undefined;
}

const noLines: ChatLine[] = [];
const noChats: ChatSummary[] = [];

// The composer labels only consecutive options of one group, so a provider's models sit together, in the order its first account was listed.
function byProvider<T extends { provider: string }>(items: readonly T[]): T[] {
  const order = [...new Set(items.map((item) => item.provider))];
  return [...items].sort((a, b) => order.indexOf(a.provider) - order.indexOf(b.provider));
}

/**
 * Why a reply stopped at a spend limit, who can raise it and when it resets.
 * Permissions are read as the shell reads them, from the same cached queries,
 * and give no link until they are known.
 */
function LimitStop({ limit }: { limit: Required<ChatAttempt> }) {
  const api = useApi();
  const session = useQuery({ queryKey: sessionQueryKey(), queryFn: () => api.session.get() });
  const members = useQuery(membersQuery(api));
  const roles = useQuery({ ...adminRolesQuery(), enabled: api.live });
  const row = members.isError ? null : signedInRow(members.data, session.data?.memberId);
  const held = !api.live
    ? session.data
      ? sampleAdminPermissions(session.data.view)
      : []
    : roles.isError || row === null
      ? []
      : choicesFor(row.roleId, roles.data ?? []);
  const canRaise = canAccessAdminPath(held, "/admin/workspace");
  return (
    <Text className="chat-limit">
      {limitText(limit.limit)}{" "}
      {limit.limit === "ceiling" ? null : canRaise ? (
        <>
          You can raise it in{" "}
          <Anchor component={Link} to="/admin/workspace">
            workspace settings
          </Anchor>
          .{" "}
        </>
      ) : (
        "Someone who manages workspace settings can raise it. "
      )}
      {resetText(limit.resets_on)}
    </Text>
  );
}

const costStateNames: Record<CostState, string> = {
  not_billed: "Not billed",
  unknown: "Unknown",
  estimated: "Estimated",
  exact: "Exact",
};

const priceSourceNames: Record<NonNullable<ChatPriceSource>, string> = {
  override: "Override",
  provider: "Provider",
  provider_list: "Provider list",
  models_dev: "Models.dev",
  estimate: "Estimate",
  not_billed: "Not billed",
};

/** Everything stored about a reply's tokens and cost, a line each. A count that is not known is never a 0. */
function detailRows(line: ChatLine): string[] {
  const { input_tokens: input, output_tokens: output, cache_read: read, cache_write: write, reasoning, context_tokens: context } = line;
  const count = (label: string, value: number | null | undefined) =>
    `${label}: ${value == null ? "Unavailable" : formatTokens(value)}`;
  const rows = [input, output, read, write, reasoning, context].every((value) => value == null)
    ? ["Token breakdown unavailable"]
    : [
        count("Input tokens", input),
        count("Output tokens", output),
        count("Reasoning tokens", reasoning),
        ...(reasoning == null ? [] : ["Reasoning is part of output"]),
        count("Cache read", read),
        count("Cache write", write),
        ...(input == null || output == null || read == null || write == null
          ? []
          : [count("Total tokens", input + output + read + write)]),
        count("Context tokens", context),
      ];
  const state = costState(line);
  const cost =
    state === "not_billed"
      ? formatCost(0)
      : line.cost_micro_usd != null
        ? formatExactMicroUsd(line.cost_micro_usd)
        : formatCost(line.cost_usd);
  rows.push(`Cost: ${cost}`, `State: ${costStateNames[state]}`);
  if (state !== "unknown") {
    const source = state === "estimated" ? "estimate" : line.price_source;
    rows.push(`Price source: ${source ? priceSourceNames[source] : "Legacy price"}`);
  }
  return rows;
}

/** A stored reply's model, tokens, time and cost in short, and the button that opens the rest. */
function ReplyMeta({ line }: { line: ChatLine }) {
  const [opened, setOpened] = useState(false);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const wasOpen = useRef(false);
  const focusDetail = useCallback((el: HTMLUListElement | null) => {
    el?.focus();
  }, []);
  useEffect(() => {
    if (opened) {
      wasOpen.current = true;
    } else if (wasOpen.current) {
      wasOpen.current = false;
      buttonRef.current?.focus();
    }
  }, [opened]);
  const tokenLabel =
    line.input_tokens != null && line.output_tokens != null
      ? formatTokenPair(line.input_tokens, line.output_tokens)
      : line.tokens != null
        ? `${line.tokens} tokens`
        : null;
  const durationLabel = line.duration_ms != null ? formatDurationMs(line.duration_ms) : null;
  const costLabel = costState(line) === "not_billed" ? formatCost(0) : replyCost(line);
  return (
    <>
      <span>{[line.model ?? "Upmo", tokenLabel, durationLabel, costLabel].filter(Boolean).join(" · ")}</span>
      <Popover
        opened={opened}
        onChange={setOpened}
        position="bottom-start"
        trapFocus
        hideDetached={false}
        transitionProps={{ duration: 0 }}
      >
        <Popover.Target>
          <IconButton
            aria-label="Reply details"
            variant="subtle"
            size={24}
            className="chat-line-action-btn"
            onClick={(e) => {
              buttonRef.current = e.currentTarget;
              setOpened((v) => !v);
            }}
          >
            <IconInfoCircle size={15} stroke={1.75} aria-hidden="true" />
          </IconButton>
        </Popover.Target>
        <Popover.Dropdown>
          <ul
            ref={focusDetail}
            className="chat-reply-detail"
            tabIndex={-1}
            onKeyDown={(e) => {
              if (e.key === "Escape") {
                e.stopPropagation();
                setOpened(false);
              }
            }}
          >
            {detailRows(line).map((row) => (
              <li key={row}>{row}</li>
            ))}
          </ul>
        </Popover.Dropdown>
      </Popover>
    </>
  );
}

// Keep the per-chat seen-reply baseline on the QueryClient so navigating away
// from Chat while a reply is pending and returning after it lands still sees
// the new reply and refreshes limits and the chat list.
const seenRepliesByClient = new WeakMap<QueryClient, Map<string, ReadonlySet<string>>>();

function seenRepliesFor(queryClient: QueryClient): Map<string, ReadonlySet<string>> {
  let map = seenRepliesByClient.get(queryClient);
  if (!map) {
    map = new Map();
    seenRepliesByClient.set(queryClient, map);
  }
  return map;
}

const heldNote = (held: number) => (held > 0 ? <span>{`${formatMicroUsd(held)} is held for calls in progress`}</span> : null);

/**
 * How full the context is and how near the monthly limits are, under the
 * chat's title. A pinned model is measured by its own window alone, so the
 * reply's window never stands in for one still loading or not known. A person
 * without usage:view is sent the workspace's cap but no spend, and sees words only.
 */
function ChatHeaderMeters({ lines, pin, pinUnread }: { lines: readonly ChatLine[]; pin: ChatPicks["pin"]; pinUnread: boolean }) {
  const api = useApi();
  const me = useQuery({ queryKey: meQueryKey(), queryFn: () => api.me.current() });
  const limits = useQuery({
    queryKey: [...usageLimitsQueryKey(), me.data?.memberId ?? "", me.data?.view ?? ""],
    queryFn: () => api.usageLimits(),
    enabled: me.isSuccess,
  });
  const pricing = useQuery({
    queryKey: providerPricingQueryKey(pin?.account_id ?? "", pin?.model ?? ""),
    queryFn: () => api.providers.pricing(pin?.account_id ?? "", pin?.model ?? ""),
    enabled: pin !== undefined,
  });

  const reply = pinUnread ? undefined : latestContextReply(lines, pin !== undefined);
  const pinWindow = pricing.isSuccess ? pricing.data.context_window : undefined;
  const context = reply?.context_tokens == null ? null : contextMeter(reply.context_tokens, pin ? pinWindow : reply.context_window);

  const own = limits.isSuccess ? limits.data.own : undefined;
  const mine = own && spendMeter(own.spent_micro_usd, own.held_micro_usd, own.limit_micro_usd);
  const { workspace_spent_micro_usd: spent, workspace_held_micro_usd: held, workspace_limit_micro_usd: cap } = own ?? {};
  const shared = spent != null && held != null && cap != null ? { ...spendMeter(spent, held, cap), held, cap } : undefined;
  const reached = own?.workspace_band === "reached" || shared?.state === "reached";
  const near = own?.workspace_band === "80%" || shared?.state === "near";

  const showMine = mine !== undefined && mine.state !== "hidden";
  if (!context && !showMine && !reached && !near && !limits.isError) return null;
  return (
    <div className="chat-header-meters">
      {context ? (
        <div className="chat-meter">
          <span>{context.text}</span>
          <Progress className="chat-context-bar" size="sm" value={context.percent} aria-label="Context used" />
        </div>
      ) : null}
      {own && showMine ? (
        <div className="chat-meter" role="group" aria-label="Your monthly limit" data-state={mine.state}>
          <span>{mine.state === "reached" ? "Monthly limit reached" : `${mine.percent}% of your monthly limit used`}</span>
          {mine.state === "near" ? heldNote(own.held_micro_usd) : null}
        </div>
      ) : null}
      {reached || near ? (
        <div className="chat-meter chat-workspace-meter" role="group" aria-label="Workspace monthly limit" data-state={reached ? "reached" : "near"}>
          {reached ? <span>Workspace monthly limit reached</span> : shared ? null : <span>Workspace monthly limit warning</span>}
          {shared ? (
            <span>{`Workspace: ${formatMicroUsd(shared.used)} / ${formatMicroUsd(shared.cap)} (${shared.percent}%)`}</span>
          ) : null}
          {shared && !reached ? heldNote(shared.held) : null}
        </div>
      ) : null}
      {limits.isError ? <StatusAlert tone="attention">Monthly limit status is unavailable.</StatusAlert> : null}
    </div>
  );
}

// The guide a chat shows when nothing in the workspace can answer: a
// provider first, then a route or an agent if one is still needed. The same
// pieces as the providers page's empty state.
function RetryButton({ onClick }: { onClick: () => void }) {
  return (
    <Button type="button" size="xs" variant="default" onClick={onClick}>
      Retry
    </Button>
  );
}

function SetupGuide() {
  return (
    <div data-testid="chat-setup-guide">
    <Card withBorder radius="lg" padding="xl" style={{ borderStyle: "dashed" }}>
      <Stack align="center" gap="sm" py={48}>
        <ThemeIcon variant="light" size={48} radius="lg" color="teal">
          <IconServer size={24} aria-hidden="true" />
        </ThemeIcon>
        <Title order={3}>Connect a provider</Title>
        <Text c="dimmed" size="sm" maw={360} ta="center">
          Nothing here can answer yet. Connect a provider with a working model first.
        </Text>
        <Button mt="xs" component={Link} to="/settings/providers/new" leftSection={<IconPlus size={16} aria-hidden="true" />}>
          Add provider
        </Button>
        <Text size="sm" c="dimmed" ta="center">
          Then create a <Anchor component={Link} to="/settings/models">route</Anchor> or an{" "}
          <Anchor component={Link} to="/agents">agent</Anchor> if you need one.
        </Text>
      </Stack>
    </Card>
    </div>
  );
}

function ChatAuthorAvatar({ avatarUrl, name }: { avatarUrl?: string | null; name: string }) {
  const [failedUrl, setFailedUrl] = useState<string | null>(null);
  const showImage = Boolean(avatarUrl) && failedUrl !== avatarUrl;
  return (
    <span className="chat-user-avatar">
      {showImage ? (
        <img
          className="chat-user-avatar-img"
          src={avatarUrl!}
          alt={name}
          onError={() => setFailedUrl(avatarUrl ?? null)}
        />
      ) : (
        <Wordmark compact height={14} label={name} />
      )}
    </span>
  );
}

const replyMarker = /(\[(?:unsourced|[a-fA-F0-9-]{36}:\d+:\d+)\])/g;

function citationNumbers(line: ChatLine) {
  return new Map(line.citations?.map(({ id }, index) => [`[${id}]`, index + 1]));
}

function ReplyBody({ line }: { line: ChatLine }) {
  const numbers = citationNumbers(line);
  const sourceId = (n: number) => `chat-source-${line.id}-${n}`;
  const renderText = (text: string) => text.split(replyMarker).map((part, i) => {
    if (i % 2 === 0) return part;
    if (part === "[unsourced]") return <span key={i} className="chat-unsourced">{part}</span>;
    const n = numbers.get(part.toLowerCase());
    return n ? <a key={i} className="chat-citation" href={`#${sourceId(n)}`}>[{n}]</a> : part;
  });
  return (
    <>
      <ToolRows turns={line.turns} />
      {line.status === "failed" ? (
        <StatusAlert tone="critical">{renderText(line.body)}</StatusAlert>
      ) : line.status === "stopped" && !line.body ? (
        <span>Reply stopped.</span>
      ) : (
        <MarkdownView source={line.body} renderText={renderText} />
      )}
      {line.citations?.length ? (
        <div className="chat-sources">
          <h3>Sources</h3>
          <ol>
            {line.citations.map((citation, index) => (
              <li key={citation.id} id={sourceId(index + 1)} tabIndex={-1}>
                {citation.title} · Revision {citation.revision} · Chunk {citation.seq}
              </li>
            ))}
          </ol>
        </div>
      ) : null}
    </>
  );
}

export function ChatPage() {
  const api = useApi();
  const queryClient = useQueryClient();
  const page = useRef<HTMLElement>(null);
  // The chat list is a drawer below the md breakpoint (62em, as in chat.css).
  const theme = useMantineTheme();
  const wide = useMediaQuery(`(min-width: ${theme.breakpoints.md})`, true, {
    getInitialValueInEffect: false,
  });
  const phone = !wide;
  // The drawer starts shut on a phone, so the thread is the first thing seen.
  const [sidebarOpen, setSidebarOpen] = useState(() => !phone);
  // The drawer follows the screen across the breakpoint: shut at phone width,
  // open again on a wide one.
  const [wasPhone, setWasPhone] = useState(phone);
  if (wasPhone !== phone) {
    setWasPhone(phone);
    setSidebarOpen(!phone);
  }
  // Where focus goes once the list has opened or shut.
  const focusAfter = useRef<"list" | "toggle">(undefined);
  const [selectedId, setSelectedId] = useState<string>();
  const [sharingId, setSharingId] = useState<string | null>(null);
  const [query, setQuery] = useState("");
  // The rename and delete forms each hold the chat they were opened on, so a
  // write never lands on whichever chat is open by the time it is sent.
  const [renaming, setRenaming] = useState<{ id: string; text: string; error?: string }>();
  const [deleting, setDeleting] = useState<{ id: string; title: string; error?: string }>();
  const [draft, setDraft] = useState("");
  const [attachments, setAttachments] = useState<File[]>([]);
  // What the composer holds right now, for a send that waits on the chat being made.
  const draftRef = useRef("");
  const attachmentsRef = useRef<File[]>([]);
  useEffect(() => {
    draftRef.current = draft;
    attachmentsRef.current = attachments;
  }, [draft, attachments]);
  const fileInputRef = useRef<HTMLInputElement>(null);
  // What this browser remembered; a pick that names something gone is Auto again once the lists are read.
  const [remembered, setRemembered] = useState<Picks>(loadPicks);
  const [sendError, setSendError] = useState<string>();
  // Chats a reply was asked for in this session (a send or a retry went through).
  // A reply the page asked for in this session is a wait even before the brain marks the
  // line pending, which tells it from a chat whose last line is simply the person's.
  const [asked, setAsked] = useState<Record<string, boolean>>({});
  // Replies being asked for again, whatever they ended as: each is hidden and
  // the chat waits until a newer reply to its user line is stored, the retry is
  // refused, or another chat is opened.
  const [retrying, setRetrying] = useState<ReadonlySet<string>>(new Set());
  // Lines sent in each chat, so that chat's thread returns to its newest
  // message and no other thread is moved.
  const [sentCounts, setSentCounts] = useState<Record<string, number>>({});
  // The finished reply, for the thread to read out. It is reset when the next
  // draft starts, so an identical reply is read again.
  const [announcement, setAnnouncement] = useState<string>();
  // The chats a reply is awaited in, each with the newest line it had when the
  // line was sent. Only a reply that comes after that line is read out, in the
  // chat it belongs to.
  const awaited = useRef(new Map<string, string | undefined>());

  const collapse = useCallback(() => {
    focusAfter.current = "toggle";
    setSidebarOpen(false);
  }, []);
  // Picking a chat or starting one leaves the drawer on a phone; the wide
  // sidebar stays where the reader put it.
  const dismissDrawer = () => {
    if (phone) collapse();
  };
  const reveal = () => {
    focusAfter.current = "list";
    setSidebarOpen(true);
  };

  // The control that opened the list is mounted all the time, only hidden while
  // the list is open, so focus can be moved off a control before it goes. Shutting
  // the list hands focus to that control, opening it hands focus to the search
  // box. A list shut by a resize does the same if focus was inside it.
  useLayoutEffect(() => {
    const target = focusAfter.current;
    focusAfter.current = undefined;
    const root = page.current;
    if (!root) return;
    if (sidebarOpen) {
      if (target === "list") {
        root.querySelector<HTMLElement>(".chat-search input")?.focus({ preventScroll: true });
      }
      return;
    }
    const inList = root.querySelector("#chat-list")?.contains(document.activeElement) ?? false;
    if (target === "toggle" || inList) {
      root.querySelector<HTMLElement>(".chat-show button")?.focus({ preventScroll: true });
    }
  }, [sidebarOpen]);

  // Escape shuts the drawer.
  useEffect(() => {
    if (!phone || !sidebarOpen) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented) return;
      collapse();
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [phone, sidebarOpen, collapse]);

  // Grouped as the data is read, so the days follow the clock whenever the list does.
  // The query key carries the search text, so a new query fetches a new list.
  const chats = useQuery({
    queryKey: chatsQueryKey(query),
    queryFn: () => api.chats.list(query),
    select: (items) => ({ items, days: groupByDay(items, new Date()) }),
  });
  const list = chats.data?.items ?? noChats;
  // The open chat is pinned by id: the list changes order as chats are used,
  // and the thread must not change with it. The first chat loaded is pinned
  // until another is picked or created.
  const pinned = list.find((chat) => chat.id === selectedId);
  const activeChat = pinned ?? list[0];
  const activeId = activeChat?.id;
  if (!pinned && activeChat) setSelectedId(activeChat.id);
  // Another chat is open, by a click or a search: shut the forms opened on the last one.
  if (renaming && renaming.id !== activeId) setRenaming(undefined);
  if (deleting && deleting.id !== activeId) setDeleting(undefined);
  const sharing = sharingId !== null && sharingId === activeId;

  // The stub brain has no stream and jsdom has no EventSource: the page polls as before.
  const streams = api.chatStream && typeof EventSource !== "undefined";
  const streamState = useChatStream(activeId);
  const repliesExpected = api.chats.repliesLater || (streams && asked[activeId ?? ""] === true);
  const waiting = (data: Chat | undefined, retried: ReadonlySet<string>) => {
    const last = data?.lines.at(-1);
    return (
      last?.status === "pending" ||
      (last !== undefined && retried.has(last.id)) ||
      awaitingReply(data?.lines, repliesExpected)
    );
  };

  const thread = useQuery({
    queryKey: chatQueryKey(activeId ?? ""),
    queryFn: async () =>
      keepPending(
        await api.chats.get(activeId ?? ""),
        queryClient.getQueryData<Chat>(chatQueryKey(activeId ?? "")),
      ),
    enabled: activeId !== undefined,
    // A reply that streams in needs no polling; one that cannot stream is polled for.
    refetchInterval: (current) =>
      waiting(current.state.data, retrying) && !(streams && streamState === "streaming") ? REPLY_POLL_MS : false,
  });
  const lines = thread.data?.lines ?? noLines;
  // A retry is over once its reply left the thread (a done reply replaced it,
  // or another chat is open) or a newer stored reply answers the same user line.
  const settled = [...retrying].filter((id) => {
    const at = lines.findIndex((line) => line.id === id);
    return (
      at === -1 ||
      lines
        .slice(at + 1)
        .some((later) => later.role === "assistant" && later.status !== "pending" && !!later.reply_to && later.reply_to === lines[at].reply_to)
    );
  });
  if (settled.length > 0) setRetrying((ids) => new Set([...ids].filter((id) => !settled.includes(id))));
  const thinking = waiting(thread.data, retrying);
  const pending = lines.at(-1)?.status === "pending";
  const hold = thread.data?.hold;
  const notices = (thread.data?.notices ?? []).filter(
    (notice) => !lines.some((line) => line.id === notice.line_id && line.status !== "pending"),
  );
  const gatewayRoutes = useQuery({ queryKey: gatewayRoutesQueryKey(), queryFn: () => api.gateway.routes() });
  const agentList = useQuery({ queryKey: agentsQueryKey(), queryFn: () => api.agents.list() });
  const accountList = useQuery({ queryKey: providersQueryKey(), queryFn: () => api.providers.list() });
  const agents = pickableAgents(agentList.data ?? []);
  const routes = chatRoutes(gatewayRoutes.data ?? []);
  const models = modelChoices(accountList.data ?? []);
  const picks = validPicks(remembered, agents, routes, models);
  // Only a list that loaded can say a pick is gone; for one that did not, the remembered pick stays in storage.
  const agentsKnown = agentList.isSuccess;
  const routesKnown = gatewayRoutes.isSuccess;
  const modelsKnown = accountList.isSuccess;
  // A remembered model cannot be told from one that is gone until the providers are read.
  const pinUnread = accountList.data === undefined && remembered.target !== AUTO && !remembered.target.startsWith(ROUTE_PREFIX);
  // Nothing usable anywhere: no model and no route can answer, so the thread
  // guides the person to a provider first. Only lists that loaded may say
  // so, or a slow brain would flash the guide.
  const nothingUsable = modelsKnown && routesKnown && models.length === 0 && routes.length === 0;
  // Send waits for the open thread, or with no chat open, for the list that says there is none.
  const threadLoaded = activeId !== undefined ? thread.isSuccess : chats.isSuccess;
  // A new chat has no thread yet and is always the person's own.
  const viewOnly = activeChat !== undefined && thread.data?.can_edit === false;
  const threadEmpty =
    activeId !== undefined && thread.isError ? (
      <StatusAlert tone="critical" actions={<RetryButton onClick={() => void thread.refetch()} />}>
        This chat could not be loaded.
      </StatusAlert>
    ) : activeId === undefined && chats.isError ? (
      <StatusAlert tone="critical" actions={<RetryButton onClick={() => void chats.refetch()} />}>
        Chat is not available right now.
      </StatusAlert>
    ) : !threadLoaded ? (
      <Text className="chat-thread-empty">Loading chat</Text>
    ) : nothingUsable ? (
      <SetupGuide />
    ) : (
      <Text className="chat-thread-empty">Write a message to start this chat.</Text>
    );
  useEffect(() => {
    savePicks({
      agent: agentsKnown ? picks.agent : remembered.agent,
      // A target is a model or a route, so only both lists loaded can say it is gone.
      target: routesKnown && modelsKnown ? picks.target : remembered.target,
    });
  }, [agentsKnown, routesKnown, modelsKnown, picks.agent, picks.target, remembered.agent, remembered.target]);
  const agent = agents.find((item) => item.id === picks.agent);
  const pick = (axis: keyof Picks) => (value: string) => setRemembered({ ...remembered, [axis]: value });
  const agentOptions: ComposerOption[] = [
    { value: AUTO, label: "Auto", description: "No agent", pinned: true },
    ...agents.map((item) => ({ value: item.id, label: item.name, description: item.description })),
  ];
  // Auto names what it uses: the agent's model, else the agent's route, else the saved default or the automatic order.
  const agentModel = agent?.model_provider && agent.model_id ? modelLabel(agent.model_provider, agent.model_id) : "";
  const autoTarget: ComposerOption = agentModel
    ? { value: AUTO, pinned: true, label: `Auto (${agentModel})`, description: "The agent's model" }
    : agent?.route
      ? { value: AUTO, pinned: true, label: `Auto (${agent.route})`, description: "The agent's route" }
      : { value: AUTO, pinned: true, label: "Auto", description: "Your saved default, else the automatic order" };
  const targetOptions: ComposerOption[] = [
    autoTarget,
    ...byProvider(models).map((item) => ({
      value: item.value,
      label: item.model,
      group: item.provider,
      description: `${modelDescription(item)}${item.inputs.length > 1 ? ` · ${item.inputs.join(", ")}` : ""}${item.reasoning ? " · reasoning" : ""}`,
    })),
    ...routes.map((item) => ({
      value: ROUTE_PREFIX + item.name,
      label: item.name,
      group: "Routes",
      description: item.capability,
    })),
  ];
  // Taken when the button is pressed, so a retry asks on the picks made now.
  const currentPicks = (): ChatPicks => chatPicks(picks, models);

  const send = useWrite(
    (input: { id: string; body: string; picks: ChatPicks }) => api.chats.send(input.id, input.body, input.picks),
    [chatsQueryKey(), chatQueryKey(activeId ?? "")],
    {
      // The composer words a failure itself, so the shell banner does not.
      shown: true,
      onSuccess: (_, input) => {
        // The chat the line went to may no longer be the open one.
        void queryClient.invalidateQueries({ queryKey: chatQueryKey(input.id) });
        setSentCounts((counts) => ({ ...counts, [input.id]: (counts[input.id] ?? 0) + 1 }));
        setAsked((before) => ({ ...before, [input.id]: true }));
        void queryClient.invalidateQueries({ queryKey: usageLimitsQueryKey() });
      },
      onError: (error, input) => {
        awaited.current.delete(input.id);
        setSendError(sendRefusal(error));
        // Give the words back unless something new is already being typed.
        setDraft((current) => (current === "" ? input.body : current));
        if (input.picks.files && input.picks.files.length > 0) {
          setAttachments((current) => (current.length === 0 ? input.picks.files ?? [] : current));
        }
      },
    },
  );

  // Asks again with the picks made now, not the ones the failed reply used.
  const retry = useWrite(
    (input: { id: string; lineId: string; picks: ChatPicks }) => api.chats.retry(input.id, input.lineId, input.picks),
    [chatQueryKey(activeId ?? "")],
    {
      shown: true,
      onSuccess: (_, input) => {
        setAsked((before) => ({ ...before, [input.id]: true }));
        void queryClient.invalidateQueries({ queryKey: usageLimitsQueryKey() });
      },
      onError: (error, input) => {
        setRetrying((ids) => new Set([...ids].filter((id) => id !== input.lineId)));
        setSendError(sendRefusal(error));
      },
    },
  );

  const stop = useWrite(
    (id: string) => api.chats.stop(id),
    [chatQueryKey(activeId ?? "")],
    { shown: true, onError: (error) => setSendError(sendRefusal(error)) },
  );

  // A decision clears only the hold it was made on, in the chat it was made
  // in, then reads that chat. No keys: useWrite would read before the clear.
  const decided = (input: { chatId: string; holdId: string }) => {
    queryClient.setQueryData<Chat>(chatQueryKey(input.chatId), (c) =>
      c?.hold?.id === input.holdId ? { ...c, hold: undefined } : c,
    );
    void queryClient.invalidateQueries({ queryKey: chatQueryKey(input.chatId) });
  };
  const refused = (error: Error, input: { chatId: string }) => {
    setSendError(holdRefusal(error));
    if (error instanceof BrainError && (error.status === 409 || error.status === 404)) {
      void queryClient.invalidateQueries({ queryKey: chatQueryKey(input.chatId) });
    }
  };
  const approve = useWrite(
    (input: { chatId: string; holdId: string; allowForChat: boolean }) =>
      api.chats.approveHold(input.chatId, input.holdId, input.allowForChat),
    [],
    {
      shown: true,
      done: "Tool call approved.",
      onSuccess: (_, input) => {
        decided(input);
        if (input.allowForChat) void queryClient.invalidateQueries({ queryKey: chatAllowancesQueryKey(input.chatId) });
      },
      onError: refused,
    },
  );
  const deny = useWrite(
    (input: { chatId: string; holdId: string }) => api.chats.denyHold(input.chatId, input.holdId),
    [],
    { shown: true, done: "Tool call denied.", onSuccess: (_, input) => decided(input), onError: refused },
  );
  const holdBusy =
    hold !== undefined &&
    ((approve.isPending && approve.variables?.holdId === hold.id) ||
      (deny.isPending && deny.variables?.holdId === hold.id));

  // The tools the viewer let run without a hold in the open chat. A failed
  // revoke keeps the row and the shell banner words the failure.
  const allowances = useQuery({
    queryKey: chatAllowancesQueryKey(activeId ?? ""),
    queryFn: () => api.chats.listAllowances(activeId ?? ""),
    enabled: activeId !== undefined,
  });
  const allowed = allowances.data ?? [];
  const revoke = useWrite(
    (input: { chatId: string; tool: string }) => api.chats.revokeAllowance(input.chatId, input.tool),
    [],
    {
      done: "Tool permission removed.",
      onSuccess: (_, input) => void queryClient.invalidateQueries({ queryKey: chatAllowancesQueryKey(input.chatId) }),
    },
  );

  const branch = useWrite(
    (input: { id: string; lineId: string; retry: boolean; picks: ChatPicks }) =>
      api.chats.branch(input.id, input.lineId, { retry: input.retry, picks: input.picks }),
    [chatsQueryKey()],
    {
      shown: true,
      onSuccess: (created) => {
        seenRepliesFor(queryClient).set(created.id, new Set());
        setSelectedId(created.id);
        dismissDrawer();
      },
      onError: (error) => setSendError(sendRefusal(error)),
    },
  );

  const create = useWrite(() => api.chats.create(), [chatsQueryKey()], {
    shown: true,
    onSuccess: (created) => {
      seenRepliesFor(queryClient).set(created.id, new Set());
      setSelectedId(created.id);
      dismissDrawer();
    },
    onError: (error) => setSendError(sendRefusal(error)),
  });

  const rename = useWrite(
    (input: { id: string; title: string }) => api.chats.rename(input.id, input.title),
    [chatsQueryKey(), chatQueryKey(activeId ?? "")],
    {
      // The open form words a failure; once it is closed, the shell does.
      shown: renaming !== undefined,
      done: "Chat renamed.",
      onSuccess: (_, { id }) => setRenaming((form) => (form?.id === id ? undefined : form)),
      onError: (error, { id }) =>
        setRenaming((form) => (form?.id === id ? { ...form, error: sendRefusal(error) } : form)),
    },
  );

  const remove = useWrite(
    (id: string) => api.chats.remove(id),
    [chatsQueryKey()],
    {
      shown: deleting !== undefined,
      done: "Chat deleted.",
      onSuccess: (_, id) => {
        setDeleting((form) => (form?.id === id ? undefined : form));
        setSelectedId((current) => (current === id ? undefined : current));
      },
      onError: (error, id) =>
        setDeleting((form) => (form?.id === id ? { ...form, error: sendRefusal(error) } : form)),
    },
  );

  // The reply has landed in the chat it was awaited in: read it out.
  useEffect(() => {
    const last = lines.at(-1);
    if (activeId === undefined || !awaited.current.has(activeId)) return;
    if (last?.role !== "assistant" || last.status === "pending" || last.id === awaited.current.get(activeId)) return;
    awaited.current.delete(activeId);
    const numbers = citationNumbers(last);
    setAnnouncement(last.body.replace(replyMarker, (marker) => {
      const n = numbers.get(marker.toLowerCase());
      return n ? `[${n}]` : marker;
    }));
  }, [lines, activeId]);

  // A reply that is new to the open chat, however it got here (the stream, a
  // poll or a reload), moved the month's spend; once stored it also moved the
  // list's preview and time. Its first words count once and its stored line once.
  const threadRead = thread.data !== undefined;
  useEffect(() => {
    if (activeId === undefined || !threadRead) return;
    const replies = lines
      .filter((line) => line.role === "assistant")
      .map((line) => ({ key: line.status === "pending" ? `pending:${line.id}` : line.id, stored: line.status !== "pending" }));
    const seenReplies = seenRepliesFor(queryClient);
    const seen = seenReplies.get(activeId);
    seenReplies.set(activeId, new Set([...(seen ?? []), ...replies.map((reply) => reply.key)]));
    if (!seen) return;
    const fresh = replies.filter((reply) => !seen.has(reply.key));
    if (fresh.length > 0) void queryClient.invalidateQueries({ queryKey: usageLimitsQueryKey() });
    if (fresh.some((reply) => reply.stored)) void queryClient.invalidateQueries({ queryKey: chatsQueryKey() });
  }, [lines, threadRead, activeId, queryClient]);

  // The server answers the search: no client-side filtering of the list.
  const needle = query.trim().toLocaleLowerCase("en-GB");
  const days = chats.data?.days ?? [];

  const handleFileChange = (event: ChangeEvent<HTMLInputElement>) => {
    const picked = Array.from(event.currentTarget.files ?? []);
    event.currentTarget.value = "";
    if (picked.length === 0) return;
    const next = [...attachments, ...picked];
    setAttachments(next);
    setSendError(attachmentLimitError(next));
  };

  const handleRemoveAttachment = (index: number) => {
    const next = attachments.filter((_, itemIndex) => itemIndex !== index);
    setAttachments(next);
    setSendError(attachmentLimitError(next));
  };

  const handleSendMessage = async () => {
    if (viewOnly || !draftRef.current.trim() || thinking || send.isPending || create.isPending) return;
    const limitErr = attachmentLimitError(attachmentsRef.current);
    if (limitErr) {
      setSendError(limitErr);
      return;
    }
    setSendError(undefined);
    let id = activeId;
    let made = false;
    if (id === undefined) {
      // No chat yet: the first line starts one. The draft stays until it exists.
      try {
        id = (await create.mutateAsync()).id;
        made = true;
      } catch {
        return; // the create write has put the reason in the composer
      }
    }
    // The person may have typed or attached more while the chat was made: send what the composer holds now.
    const text = draftRef.current.trim();
    const filesToSend = attachmentsRef.current;
    const limitAfter = attachmentLimitError(filesToSend);
    if (!text || limitAfter) {
      setSendError(limitAfter);
      return;
    }
    setDraft("");
    setAttachments([]);
    awaited.current.set(id, made ? undefined : lines.at(-1)?.id);
    const picksToSend: ChatPicks = filesToSend.length > 0 ? { ...currentPicks(), files: filesToSend } : currentPicks();
    send.mutate({ id, body: text, picks: picksToSend });
    // A search hides the chat this send made, so clear it. After the send, so no click fits between
    // create and send; the fresh list is read first so the new chat stays open.
    if (made && query !== "") {
      await queryClient.fetchQuery({ queryKey: chatsQueryKey(""), queryFn: () => api.chats.list("") }).catch(() => undefined);
      setQuery("");
    }
  };

  const handleRetry = (lineId: string) => {
    if (!activeId || thinking || retry.isPending) return;
    setSendError(undefined);
    setRetrying((ids) => new Set(ids).add(lineId));
    retry.mutate({ id: activeId, lineId, picks: currentPicks() });
  };

  const handleStop = () => {
    if (!activeId || stop.isPending) return;
    setSendError(undefined);
    stop.mutate(activeId);
  };

  const handleBranch = (lineId: string, again: boolean) => {
    if (!activeId || thinking || branch.isPending) return;
    setSendError(undefined);
    branch.mutate({ id: activeId, lineId, retry: again, picks: currentPicks() });
  };

  const latestReplyId = [...lines].reverse().find((line) => line.role === "assistant" && line.status !== "pending")?.id;
  const lineActionButtons = (line: ChatLine) => {
    const latest = line.id === latestReplyId;
    return (
      <>
        <Tooltip label="Retry" position="bottom" openDelay={400} withinPortal>
          <IconButton
            aria-label="Retry"
            variant="subtle"
            size={24}
            className="chat-line-action-btn"
            onClick={() => (latest ? handleRetry(line.id) : handleBranch(line.id, true))}
            disabled={thinking}
          >
            <IconRefresh size={15} stroke={1.75} aria-hidden="true" />
          </IconButton>
        </Tooltip>
        {latest ? null : (
          <Tooltip label="Branch from here" position="bottom" openDelay={400} withinPortal>
            <IconButton
              aria-label="Branch from here"
              variant="subtle"
              size={24}
              className="chat-line-action-btn"
              onClick={() => handleBranch(line.id, false)}
              disabled={thinking}
            >
              <IconGitBranch size={15} stroke={1.75} aria-hidden="true" />
            </IconButton>
          </Tooltip>
        )}
      </>
    );
  };
  const lineActions = (line: ChatLine) => (
    <div className="chat-line-actions">
      <ReplyMeta line={line} />
      {lineActionButtons(line)}
    </div>
  );

  const handleDraftChange = (value: string) => {
    setDraft(value);
    setAnnouncement(undefined);
  };

  const handleNewChat = () => {
    // An empty chat is already a blank page.
    if (thread.data && thread.data.lines.length === 0) {
      dismissDrawer();
      return;
    }
    if (create.isPending) return;
    create.mutate();
  };

  const openRename = () => {
    if (activeChat) setRenaming({ id: activeChat.id, text: activeChat.title });
  };

  const submitRename = () => {
    if (!renaming || !renaming.text.trim() || rename.isPending) return;
    rename.mutate({ id: renaming.id, title: renaming.text.trim() });
  };

  const openDelete = () => {
    if (activeChat) setDeleting({ id: activeChat.id, title: activeChat.title });
  };

  const confirmDelete = () => {
    if (!deleting || remove.isPending) return;
    remove.mutate(deleting.id);
  };

  return (
    <section className="chat-page" ref={page}>
      <header className="chat-page-header">
        <Title order={1} className="chat-sr-title">Chat</Title>
      </header>

      <div className="chat-workspace" data-collapsed={!sidebarOpen}>
        {phone && sidebarOpen ? (
          <div className="chat-backdrop" aria-hidden="true" onClick={collapse} />
        ) : null}
        <nav
          id="chat-list"
          className="chat-list"
          aria-label="Chat list"
          data-open={sidebarOpen}
          inert={!sidebarOpen}
        >
          <div className="chat-list-head">
            <Input
              size="xs"
              className="chat-search"
              aria-label="Search chats"
              placeholder="Search chats"
              leftSection={<IconSearch size={14} stroke={1.75} aria-hidden />}
              value={query}
              onChange={(event) => setQuery(event.currentTarget.value)}
            />
            <IconButton
              aria-label="New chat"
              variant="filled"
              size={28}
              className="chat-head-btn"
              onClick={handleNewChat}
            >
              <ShellIcon concept="action.add" size={16} />
            </IconButton>
            <IconButton
              aria-label="Collapse sidebar"
              variant="subtle"
              size={28}
              className="chat-head-btn chat-sidebar-collapse-btn"
              onClick={collapse}
            >
              <IconLayoutSidebar size={16} stroke={1.75} aria-hidden="true" />
            </IconButton>
          </div>

          <div className="chat-list-scroll">
            {chats.isError ? (
              <StatusAlert tone="critical">Chats could not be loaded.</StatusAlert>
            ) : null}
            {chats.isSuccess && days.length === 0 ? (
              <Text className="chat-list-empty">
                {needle ? "No chats match." : "No chats yet."}
              </Text>
            ) : null}
            {days.map(({ day, chats: dayChats }) => (
              <section className="chat-day" aria-labelledby={`chat-day-${day}`} key={day}>
                <Text id={`chat-day-${day}`} className="chat-day-label">
                  {day}
                </Text>
                <ul>
                  {dayChats.map((chat) => (
                    <li key={chat.id}>
                      <button
                        className="chat-list-item"
                        type="button"
                        aria-current={chat.id === activeId ? "page" : undefined}
                        title={chat.preview || undefined}
                        onClick={() => {
                          setSelectedId(chat.id);
                          setSendError(undefined);
                          setAttachments([]);
                          dismissDrawer();
                        }}
                      >
                        <span className="chat-list-item-icon">
                          <ShellIcon concept="nav.chats" size={16} />
                        </span>
                        <span className="chat-list-item-title">{chat.title}</span>
                        <span className="chat-list-item-time">{chat.time}</span>
                      </button>
                    </li>
                  ))}
                </ul>
              </section>
            ))}
          </div>
        </nav>

        <article
          className="chat-thread"
          aria-labelledby="current-chat-title"
          inert={phone && sidebarOpen}
        >
          <div className="chat-thread-header">
            <div className="chat-thread-header-left">
              <span className="chat-show" hidden={sidebarOpen}>
                <IconButton aria-label="Show chats" variant="subtle" size={28} onClick={reveal}>
                  <IconLayoutSidebar size={16} stroke={1.75} aria-hidden="true" />
                </IconButton>
              </span>
              {renaming && thread.data?.can_edit ? (
                <form
                  className="chat-rename"
                  onSubmit={(event) => {
                    event.preventDefault();
                    submitRename();
                  }}
                >
                  <Input
                    size="xs"
                    aria-label="New chat title"
                    value={renaming.text}
                    onChange={(event) => setRenaming({ ...renaming, text: event.currentTarget.value })}
                    rightSection={
                      <Tooltip label="Save" position="bottom" openDelay={400} withinPortal events={{ hover: true, focus: true, touch: false }}>
                        <IconButton
                          type="submit"
                          aria-label="Save"
                          tooltip={null}
                          variant="subtle"
                          size={28}
                          className="chat-head-btn"
                          disabled={!renaming.text.trim() || rename.isPending}
                        >
                          <IconCheck size={16} stroke={1.75} aria-hidden="true" />
                        </IconButton>
                      </Tooltip>
                    }
                  />
                  {renaming.error ? <Text c="red" size="xs">{renaming.error}</Text> : null}
                </form>
              ) : (
                <>
                  <Title order={2} id="current-chat-title" className="chat-thread-title">
                    {activeChat?.title ?? "Chat"}
                  </Title>
                  {thread.data?.can_edit ? (
                    <Tooltip label="Rename" position="bottom" openDelay={400} withinPortal events={{ hover: true, focus: true, touch: false }}>
                      <IconButton aria-label="Rename chat" tooltip={null} variant="subtle" size={28} className="chat-head-btn chat-rename-btn" onClick={openRename}>
                        <IconPencil size={16} stroke={1.75} aria-hidden="true" />
                      </IconButton>
                    </Tooltip>
                  ) : null}
                </>
              )}
            </div>
            {activeChat ? (
              <Button
                variant="default"
                size="xs"
                className="chat-share-btn"
                leftSection={<IconShare size={14} stroke={1.75} aria-hidden="true" />}
                onClick={() => setSharingId(activeChat.id)}
              >
                Share
              </Button>
            ) : null}
            {thread.data?.can_delete ? deleting ? (
              <div className="chat-delete">
                {deleting.error ? <Text c="red" size="xs">{deleting.error}</Text> : null}
                <Text c="red" size="xs">
                  Delete "{deleting.title}"?
                </Text>
                <Button size="xs" variant="default" aria-label="Confirm delete chat" onClick={confirmDelete}>
                  Delete
                </Button>
                <Button size="xs" variant="subtle" aria-label="Cancel delete chat" onClick={() => setDeleting(undefined)}>
                  Cancel
                </Button>
              </div>
            ) : (
              <IconButton aria-label="Delete chat" variant="subtle" size={28} className="chat-head-btn chat-delete-btn" onClick={openDelete}>
                <IconTrash size={16} stroke={1.75} aria-hidden="true" />
              </IconButton>
            ) : null}
            <ChatHeaderMeters lines={thread.isError ? noLines : lines} pin={currentPicks().pin} pinUnread={pinUnread} />
          </div>

          <HoldAnnouncer hold={hold} />
          <ChatThread
            className="chat-messages"
            scrollKey={`${activeId ?? ""}:${sentCounts[activeId ?? ""] ?? 0}`}
            announcement={announcement}
            busy={thinking}
            empty={threadEmpty}
          >
            {(thread.isError ? noLines : lines).map((line) => {
              if (retrying.has(line.id)) return null;
              if (line.status === "pending") {
                return (
                  <ChatMessage key={line.id} role="assistant" content={line.body} streaming copyable={false}>
                    {line.body ? <MarkdownView source={line.body} /> : null}
                  </ChatMessage>
                );
              }
              if (line.role === "assistant" && line.status === "stopped") {
                return (
                  <Fragment key={line.id}>
                    <ChatMessage role="assistant" content={line.body} copyable={false}>
                      <ReplyBody line={line} />
                    </ChatMessage>
                    {lineActions(line)}
                  </Fragment>
                );
              }
              if (line.role === "assistant" && line.status === "failed") {
                const limit = stoppedAtLimit(line.attempts);
                // The limit says itself; the models tried before it keep the tried line.
                const tried = limit ? line.attempts?.slice(0, -1) : line.attempts;
                return (
                  <ChatMessage key={line.id} role="assistant" copyable={false}>
                    <div className="chat-failed">
                      <ReplyBody line={line} />
                      {tried?.length ? <Text className="chat-attempts">{attemptsText(tried)}</Text> : null}
                      {limit ? <LimitStop limit={limit} /> : null}
                      {lineActions(line)}
                    </div>
                  </ChatMessage>
                );
              }
              if (line.role === "user" && (line.author_name || (line.attachments && line.attachments.length > 0))) {
                return (
                  <div key={line.id} className="chat-user-turn">
                    <ChatMessage role="user">
                      <div className="chat-user-with-attachments">
                        {line.author_name ? (
                          <div className="chat-user-author">
                            <ChatAuthorAvatar avatarUrl={line.author_avatar} name={line.author_name} />
                            <span className="chat-user-author-name">{line.author_name}</span>
                          </div>
                        ) : null}
                        <div className="chat-user-body">{line.body}</div>
                        {line.attachments && line.attachments.length > 0 ? (
                          <div className="chat-line-attachments" aria-label="Attachments">
                            {line.attachments.map((att, index) => (
                              att.image_id && activeId ? (
                                <a className="chat-image-link" href={`/api/chats/${encodeURIComponent(activeId)}/images/${encodeURIComponent(att.image_id)}`} key={`${att.name}-${index}`} target="_blank" rel="noreferrer">
                                  <img className="chat-image-preview" src={`/api/chats/${encodeURIComponent(activeId)}/images/${encodeURIComponent(att.image_id)}`} loading="lazy" alt={att.name} />
                                </a>
                              ) : (
                                <span className="chat-attachment-badge" key={`${att.name}-${index}`}>
                                  {att.name}
                                </span>
                              )
                            ))}
                          </div>
                        ) : null}
                      </div>
                    </ChatMessage>
                    {line.body ? (
                      <div className="chat-user-actions">
                        <CopyButton value={line.body} label="Copy message" copiedLabel="Copied" size={15} />
                      </div>
                    ) : null}
                  </div>
                );
              }
              // A user line has no model run behind it: no tokens, cost or Retry.
              const reply = line.role !== "user";
              if (!reply) {
                return (
                  <div key={line.id} className="chat-user-turn">
                    <ChatMessage role={line.role} content={line.body} />
                    {line.body ? (
                      <div className="chat-user-actions">
                        <CopyButton value={line.body} label="Copy message" copiedLabel="Copied" size={15} />
                      </div>
                    ) : null}
                  </div>
                );
              }
              return (
                <ChatMessage
                  key={line.id}
                  role="assistant"
                  content={line.body}
                  copyable={false}
                  className="chat-reply-message"
                >
                  <ReplyBody line={line} />
                  <div className="upmo-chat-msg__meta chat-reply-meta">
                    <ReplyMeta line={line} />
                    {line.body ? <CopyButton value={line.body} label="Copy reply" copiedLabel="Copied" size={15} /> : null}
                    {lineActionButtons(line)}
                  </div>
                </ChatMessage>
              );
            })}
            {hold ? (
              <HoldCard
                key={hold.id}
                hold={hold}
                busy={holdBusy}
                onApprove={(allowForChat) => {
                  if (!activeId) return;
                  setSendError(undefined);
                  approve.mutate({ chatId: activeId, holdId: hold.id, allowForChat });
                }}
                onDeny={() => {
                  if (!activeId) return;
                  setSendError(undefined);
                  deny.mutate({ chatId: activeId, holdId: hold.id });
                }}
              />
            ) : thinking && !pending ? (
              <ChatMessage key="thinking" role="assistant" streaming copyable={false}>
                <span className="chat-thinking">Thinking</span>
              </ChatMessage>
            ) : null}
            {notices.length > 0 ? (
              <div className="chat-notices" role="status">
                {notices.map((notice) => (
                  <Text key={`${notice.line_id}:${notice.failed_model}:${notice.next_model}`} className="chat-notice">
                    {noticeText(notice)}
                  </Text>
                ))}
              </div>
            ) : null}
          </ChatThread>

          <div className="chat-composer-wrap">
            {allowed.length > 0 ? (
              <section className="chat-allowances" aria-labelledby="chat-allowances-title">
                <Text id="chat-allowances-title" className="chat-allowances-title">
                  Allowed in this chat
                </Text>
                <ul className="chat-allowances-list">
                  {allowed.map((item, index) => (
                    <li className="chat-allowance" key={item.tool}>
                      <span id={`chat-allowance-${index}`} className="chat-allowance-tool">
                        {item.tool}
                      </span>
                      {thread.data?.can_edit === true ? (
                        <Button
                          size="xs"
                          variant="subtle"
                          aria-describedby={`chat-allowance-${index}`}
                          disabled={revoke.isPending}
                          onClick={() => {
                            if (activeId) revoke.mutate({ chatId: activeId, tool: item.tool });
                          }}
                        >
                          Revoke
                        </Button>
                      ) : null}
                    </li>
                  ))}
                </ul>
              </section>
            ) : null}
            {sendError ? (
              <div className="chat-send-error">
                <StatusAlert tone="critical">{sendError}</StatusAlert>
              </div>
            ) : null}
            <input
              ref={fileInputRef}
              type="file"
              multiple
              accept={ATTACHMENT_ACCEPT}
              aria-label="Attach files"
              className="chat-file-input"
              hidden
              onChange={handleFileChange}
            />
            {attachments.length > 0 ? (
              <>
                <div className="chat-attachments-pending" role="list" aria-label="Selected attachments">
                  {attachments.map((file, index) => (
                    <span className="chat-attachment-chip" role="listitem" key={`${file.name}-${file.size}-${index}`}>
                      <span className="chat-attachment-chip-name">{file.name}</span>
                      <button
                        type="button"
                        className="chat-attachment-chip-remove"
                        aria-label={`Remove ${file.name}`}
                        onClick={() => handleRemoveAttachment(index)}
                      >
                        ×
                      </button>
                    </span>
                  ))}
                </div>
                {attachments.some((file) => file.name.toLowerCase().endsWith(".gif")) ? <Text className="chat-gif-note">The model may only see the first frame of an animated GIF.</Text> : null}
              </>
            ) : null}
            {thinking || hold !== undefined ? (
              <Button size="xs" variant="default" onClick={handleStop} disabled={stop.isPending}>
                Stop
              </Button>
            ) : null}
            <Composer
              value={draft}
              onChange={handleDraftChange}
              onSend={() => void handleSendMessage()}
              disabled={!threadLoaded || create.isPending || viewOnly}
              streaming={thinking || send.isPending || hold !== undefined}
              hint={viewOnly ? "You have view-only access to this chat." : hold ? "Approve or deny first" : undefined}
              config={{
                label: "Agent, route and model",
                groups: [
                  { label: "Agent", value: picks.agent, options: agentOptions, onChange: pick("agent"), searchable: true },
                  {
                    label: "Model or route",
                    value: picks.target,
                    options: targetOptions,
                    onChange: pick("target"),
                    searchable: true,
                  },
                ],
              }}
              onAttach={() => fileInputRef.current?.click()}
              onDictate={() => {}}
            />
          </div>
        </article>
      </div>
      {activeChat ? (
        <ShareDialog
          opened={sharing}
          objectId={activeChat.id}
          objectLabel="chat"
          onClose={() => setSharingId(null)}
          queryKey={chatShareQueryKey(activeChat.id)}
          loadShare={(id) => api.chats.getShare(id)}
          saveShare={(id, update) => api.chats.putShare(id, update)}
        />
      ) : null}
    </section>
  );
}
