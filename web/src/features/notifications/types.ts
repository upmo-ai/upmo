export type NotificationKind =
  | "approval"
  | "proposal"
  | "question"
  | "finished"
  | "failed"
  | "limit_near"
  | "limit_reached"
  | "paused";

/** The kinds the brain sends as notifications. An approval is never one: it waits on its own list. */
export const noticeKinds = ["proposal", "question", "finished", "failed", "limit_near", "limit_reached", "paused"] as const;

export interface AppNotification {
  id: string;
  kind: NotificationKind;
  title: string;
  /** The task the notification is about, when there is one. */
  taskId?: string;
}

/** How many notifications the bell lists. Approvals are listed on top of these. */
export const NOTIFICATION_LIMIT = 50;

export type ApprovalState = "pending" | "approved" | "denied";

export interface Approval {
  id: string;
  taskId: string;
  title: string;
  action: string;
  reason: string;
  state: ApprovalState;
  /** The full question for reason question; empty for other reasons. */
  preview: string;
  /** True when the approval came from content the task read. */
  untrustedOrigin: boolean;
  /** The held tool calls that run once it is approved; [] for a question. */
  calls: ApprovalCall[];
}

/** One held tool call as its owner sees it: the brain never sends the raw arguments. */
export interface ApprovalCall {
  callId: string;
  toolName: string;
  op: string;
  action: string;
  preview: string;
  untrustedOrigin: boolean;
}
