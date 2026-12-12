// =============================================================================
// Shared constants — the numbers and strings a component or a service names once
//
// Nothing here imports `$lib/i18n`, and `./modes` is not re-exported: readers of these
// numbers (the stream, the terminal, the highlighter) must not have to evaluate the catalog
// to get a timeout. Mode copy is `$lib/constants/modes`; the stacking tiers are
// `$lib/constants/z-layers`.
// =============================================================================

// ─── Scroll Thresholds ───

/** Pixels from the bottom of a scroll container that still count as "at bottom" (auto-scroll). */
export const SCROLL_BOTTOM_THRESHOLD = 32;

// ─── Debounce Intervals ───

/** Delay (ms) before saving draft chat text to IndexedDB. */
export const DRAFT_SAVE_DEBOUNCE_MS = 100;

// ─── WebSocket / Stream Timeouts ───

/** Maximum idle time (ms) before a WebSocket connection counts as stale.
 * The server pings at 27s plus a 10s timeout, so 37s, plus buffer. */
export const STALE_THRESHOLD_MS = 60_000;

/** Interval (ms) between stale-connection heartbeat checks. */
export const HEARTBEAT_INTERVAL_MS = 30_000;

/** First reconnect delay (ms); every unanswered attempt doubles from here. */
export const RECONNECT_BASE_DELAY_MS = 1_000;

/** Maximum reconnect backoff delay (ms). It is the pace for a server that is genuinely down while
 * this page's timers are running — see `SUSPENDED_GAP_MS`. */
export const RECONNECT_MAX_DELAY_MS = 30_000;

/** Grace (ms) a dropped app stream gets before the reconnecting banner is painted.
 *  `docs/reconnection.md → The Reconnecting Banner Waits a Grace Period`. */
export const RECONNECT_BANNER_DELAY_MS = 1_000;

/** A gap this long between two of the stream's own timer ticks means the page was not running
 * between them — sleep, hidden-tab throttling, a frozen page. A page that is running wakes within
 * milliseconds of the delay it asked for. */
export const SUSPENDED_GAP_MS = 10_000;

/** First delay (ms) before the offline queue replays again after one of its own sends failed. Each
 * failure doubles it, up to `RECONNECT_MAX_DELAY_MS`. */
export const QUEUE_RETRY_BASE_DELAY_MS = 1_000;

/** RECOVERY_READ_TIMEOUT_MS is how long a reconciliation read may go unanswered before `apiFetchWithin` ends
 * it as no answer. The value prices SQLite's one serialisation point, where a board read queues behind a long
 * write transaction. It does not price a slow server.
 * `docs/reconnection.md → Which reads are bounded, and which are not`. */
export const RECOVERY_READ_TIMEOUT_MS = 15_000;

/** First wait (ms) before a file save that got no answer is written again; each failure doubles it, up to
 * `SAVE_RETRY_MAX_DELAY_MS`. */
export const SAVE_RETRY_BASE_DELAY_MS = 2_000;

/** The longest that wait reaches. It is a pace, not a deadline. */
export const SAVE_RETRY_MAX_DELAY_MS = 15_000;

// ─── UI Defaults ───

/** Default toast auto-dismiss duration (ms). */
export const TOAST_DURATION_MS = 4000;

/**
 * How long a toast that carries an action stays up: an offer has to be read and clicked, and a write whose
 * Undo vanished early is a write the operator cannot take back.
 */
export const TOAST_ACTION_DURATION_MS = 10_000;
