/**
 * tab-return.ts decides whether a "the user came back" signal is worth a fetch. It is pure, so a test
 * reaches the thresholds; `use-tab-return` owns the listeners.
 */

/** How long a stream must have said nothing for silence to stand in for "this window went unread". */
export const WAKE_FRAME_GAP_MS = 30_000;

/**
 * The browser fires several signals for one gesture.
 *
 * @knipignore A second signal inside this window is refused.
 */
export const RETURN_DEDUPE_MS = 2_000;

/** `visible` is a tab that was hidden and `resume` a page that was stopped; the others never set
 * `document.hidden`. */
export type ReturnSource = 'visible' | 'focus' | 'pageshow' | 'resume';

/** @knipignore A case names the fields that decide it and inherits the rest of the signal. */
export interface ReturnSignal {
    hidden: boolean;
    source: ReturnSource;
    /** Null when there is no stream to ask. */
    msSinceFrame: number | null;
    msSinceReconcile: number;
    /** Null when no content has arrived while this window was unfocused. */
    msSinceUnpainted: number | null;
    /** True when the screen may be showing something the server has moved past. */
    mayBeBehind: boolean;
    /** True when a return is reason enough to ask the server, whatever this screen can prove. */
    revalidateOnReturn?: boolean;
}

export function needsReturnReconcile(s: ReturnSignal): boolean {
    if (s.hidden) return false;
    if (s.msSinceReconcile < RETURN_DEDUPE_MS) return false;
    if (s.revalidateOnReturn) return true;
    // A stopped page delivers the frames queued during the freeze once focus returns, so the stream closes
    // that gap; a refetch would cost these screens state.
    if (s.source === 'resume') return false;
    if (s.source === 'visible') return s.mayBeBehind;
    return s.mayBeBehind && (contentWentUnread(s) || (s.msSinceFrame !== null && s.msSinceFrame >= WAKE_FRAME_GAP_MS));
}

/** Content arrived while this window was unfocused, after this view last reconciled — see
 * `docs/reconnection.md → The tab that comes back`. */
function contentWentUnread(s: ReturnSignal): boolean {
    return s.msSinceUnpainted !== null && s.msSinceUnpainted < s.msSinceReconcile;
}
