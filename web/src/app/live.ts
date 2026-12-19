/** How long fetched data counts as fresh: a page mounted or focused later reads it again. */
export const DEFAULT_STALE_MS = 30_000;

/** How often a live query (tasks, approvals, the bell) is read again while the tab is visible. */
export const LIVE_POLL_MS = 15_000;
