export type LineRole = "user" | "assistant";

/** One row of GET /api/chats. */
export interface ChatSummary {
  id: string;
  title: string;
  preview: string;
  /** ISO 8601 instant of the newest line, or of creation for an empty chat. */
  last_activity: string;
}

export interface ChatAttachment {
  /** Set for a stored image only. */
  image_id?: string;
  name: string;
  mime: string;
  size_bytes: number;
  sha256?: string;
}

export interface ChatAttachmentUpload {
  file: File;
}

export interface ChatTurn {
  seq: number;
  role: "tool" | "simulated" | "blocked";
  tool_name: string;
  action: string;
  preview: string;
  output: string;
  output_hidden: boolean;
  offloaded: boolean;
  is_error: boolean;
  reason: string;
  tainted: boolean;
}

export interface ChatCitation {
  id: string;
  source_id: string;
  revision: number;
  seq: number;
  title: string;
}

/** One message of GET /api/chats/{id}. */
export interface ChatLine {
  id: string;
  role: LineRole;
  body: string;
  /** The person who sent a user line. Null for an assistant line. */
  author_id?: string | null;
  author_name?: string | null;
  author_avatar?: string | null;
  /** The model that wrote an assistant line. Null for a user line. */
  model: string | null;
  tokens: number;
  input_tokens?: number | null;
  output_tokens?: number | null;
  cache_read?: number | null;
  cache_write?: number | null;
  /** Part of output_tokens, never added to them. */
  reasoning?: number | null;
  /** What the reply's last model call held, never a sum over its calls. */
  context_tokens?: number | null;
  context_window?: number | null;
  duration_ms?: number | null;
  /** Null means the cost is unknown. It is never stored as 0. */
  cost_usd: number | null;
  /** The exact cost. A brain that sends it sends null for an unknown cost. */
  cost_micro_usd?: number | null;
  price_source?: ChatPriceSource;
  estimated?: boolean;
  /** ISO 8601 instant. */
  at: string;
  /** Absent means done. "pending" is a reply still being written; it lives only in the page. */
  status?: LineStatus;
  /** Set on a user line the brain has stored no reply for yet, so a reload still shows the wait. */
  pending?: boolean;
  /** The user line a reply answers. */
  reply_to?: string | null;
  /** The models a failed reply tried, and the plain reason each failed. */
  attempts?: ChatAttempt[];
  turns?: ChatTurn[];
  citations?: ChatCitation[];
  /** Uploaded files attached to a user line. */
  attachments?: ChatAttachment[];
  /** The last delta applied to a pending reply, so a replayed one is not added twice. */
  seq?: number;
}

/** Where a reply's cost came from. Null for an unknown cost, and for one stored before sources were kept. */
export type ChatPriceSource = "override" | "provider" | "provider_list" | "models_dev" | "estimate" | "not_billed" | null;

export type LineStatus = "done" | "failed" | "stopped" | "pending";

export interface ChatAttempt {
  model: string;
  reason: string;
  /** The spend limit that stopped the reply. Only the person who asked gets it. */
  limit?: ChatLimitKind;
  /** The day the limit resets, YYYY-MM-DD. Set with limit. */
  resets_on?: string;
}

export type ChatLimitKind = "person" | "workspace" | "ceiling";

/** A model that failed before the reply began, and the one tried next. */
export interface ChatNotice {
  line_id: string;
  failed_model: string;
  reason: string;
  next_model: string;
}

export interface Chat {
  id: string;
  lines: ChatLine[];
  tainted?: boolean;
  private_read?: boolean;
  can_edit?: boolean;
  can_delete?: boolean;
  /** The title the owner set on this chat, when one is. */
  title?: string;
  /** Switch notices for replies still pending. Never read from the server. */
  notices?: ChatNotice[];
  /** The reply that waits for this viewer to approve or deny. Absent when none does. */
  hold?: ChatHold;
}

/** One held tool call, as its author sees it. */
export interface ChatHoldCall {
  call_id: string;
  tool_name: string;
  action: string;
  preview: string;
  untrusted_origin: boolean;
}

/** A reply paused until its author approves or denies its tool calls. line_id is the reply's id. */
export interface ChatHold {
  id: string;
  line_id: string;
  action: string;
  can_allow_for_chat: boolean;
  calls: ChatHoldCall[];
}

/** One row of GET /api/chats/{id}/allowances: a tool the viewer let run without a hold in this chat. */
export interface ChatAllowance {
  tool: string;
  /** ISO 8601 instant. */
  created_at: string;
}
