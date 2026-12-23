/**
 * Paging a conversation that arrives a window at a time. The client's list grows at the top, so a row
 * that arrives on two pages must be drawn once, and the reader must stay on the row they were reading.
 */

/** The one field paging needs from a stored row. */
export interface PagedRow {
    id: string;
}

/** Prepend older rows to the rows already held. Pages overlap only at their edges, so dropping IDs
 * already carried by the held rows is sufficient deduplication. */
export function prependRows<T extends PagedRow>(held: T[], older: T[]): T[] {
    if (older.length === 0) return held;
    const seen = new Set(held.map(r => r.id));
    const fresh = older.filter(r => !seen.has(r.id));
    if (fresh.length === 0) return held;
    return [...fresh, ...held];
}

/** What a newest-window read leaves on screen, and which paging edge describes it. */
export interface WindowReadRows<T> {
    rows: T[];
    /** True when the older pages the reader paged into still stand in front of the window, which means the
     * cursor naming the oldest row held still names the oldest row of `rows`. */
    keepsEarlier: boolean;
}

/**
 * Join a newest-window read to the rows on screen.
 *
 * The window is the newest answers of the conversation, so every row it does not name is older than every
 * row it does: the pages the reader paged into stay in front of it, and the window replaces the rows it
 * overlaps. Drawing the window alone would strand those pages behind it — `mergeLoadedHistory` appends the
 * entries the read does not name, so the newest answers would land above the older ones and the bottom of
 * the transcript would stop being the newest content.
 *
 * A window that opens nowhere inside the rows held cannot be joined: a thread switch reads a different
 * conversation, and a truncation can cut the overlap away. The window then stands alone.
 */
export function applyWindowRead<T extends PagedRow>(held: T[], fresh: T[]): WindowReadRows<T> {
    const oldest = fresh[0];
    const joinsAt = oldest ? held.findIndex(r => r.id === oldest.id) : -1;
    if (joinsAt > 0) return { rows: [...held.slice(0, joinsAt), ...fresh], keepsEarlier: true };
    return { rows: fresh, keepsEarlier: false };
}

/** How a window read ended, as far as the transcript on screen is concerned. `'provisional'` is not a read's
 * ending at all: it names what this browser already held, painted while its read is still out. */
export type WindowRead = 'answered' | 'cached' | 'failed' | 'provisional';

/** Why what is on screen may not be the whole conversation, and whether anything can still arrive. */
export type WindowReadNotice = 'cached' | 'failed' | 'owing' | 'pending' | null;

/**
 * What to tell the reader about the transcript on screen. `'owing'` means a read failed on a running task
 * this browser holds a key for: the turn still arriving on the stream is all that will come. `'pending'`
 * means a read is still out and what is drawn is this browser's own copy — a wait, not a fault, so it gets
 * no band and no Retry.
 */
export function noticeForWindowRead(read: WindowRead, seen: { holdsTaskKey: boolean; taskInFlight: boolean }): WindowReadNotice {
    if (read === 'answered') return null;
    if (read === 'provisional') return 'pending';
    if (read === 'cached') return 'cached';
    return seen.holdsTaskKey && seen.taskInFlight ? 'owing' : 'failed';
}

/** Whether a window read may redraw the transcript. A mirror copy is this browser's last answered read, and a
 * provisional paint is what it holds right now: both are older than what the screen has been sent, so either
 * paints only a screen holding no rows. */
export function windowIsReading(read: WindowRead, hasRows: boolean): boolean {
    if (read === 'answered') return true;
    return (read === 'cached' || read === 'provisional') && !hasRows;
}

/**
 * Whether the server must keep this screen's replay buffer. A screen holding no answered rows, or holding
 * only the rows its own cache gave it, has no other source for a turn that has already been written.
 */
export function replayBufferOwed(notice: WindowReadNotice): boolean {
    return notice === 'owing' || notice === 'pending';
}

/** The fewest rows one task keeps in the cache. A window is five answers, which can be fewer rows than an
 * earlier open read, so an offline reload does not open on less than what was already shown.
 *
 * @knipignore The cache is measured at the floor and one page past it.
 */
export const CACHED_ROWS_FLOOR = 60;

/** The rows to leave in the cache after a read: the window that read answered, with the rows the cache
 * held directly above it, up to the floor.
 *
 * The cache drops the rows a window leapt past. A page is only ever prepended, so a mirror with a
 * hole in it either skips that hole when the reader pages up or lands the fetched run above older rows.
 */
export function mergeCachedRows<T extends PagedRow>(fresh: T[], held: T[]): T[] {
    if (held.length === 0) return fresh;
    const seen = new Set(fresh.map(r => r.id));
    if (!held.some(r => seen.has(r.id))) return fresh;
    const room = Math.max(CACHED_ROWS_FLOOR, fresh.length) - fresh.length;
    if (room <= 0) return fresh;
    const above = held.filter(r => !seen.has(r.id));
    if (above.length === 0) return fresh;
    return [...above.slice(-room), ...fresh];
}

/** The mirrored rows without the one named. */
export function removeCachedRow<T extends PagedRow>(held: T[], id: string): T[] {
    return held.filter(r => r.id !== id);
}

/** The mirrored rows above `fromId`, which a cut took along with everything after it. `null` when the mirror
 * holds no such row: it cannot then tell which side of the cut its rows sit on, so it keeps nothing. */
export function cutCachedRowsFrom<T extends PagedRow>(held: T[], fromId: string): T[] | null {
    const at = held.findIndex(r => r.id === fromId);
    return at === -1 ? null : held.slice(0, at);
}

/** Where the reader is looking. */
export interface ScrollAnchor {
    id: string;
    /** The entry's top, measured from the top edge of the scroll viewport. */
    top: number;
}

/** One entry's box, in offsets from the top edge of the scroll viewport. */
export interface MeasuredEntry {
    id: string;
    top: number;
    bottom: number;
}

/** The entry to keep under the eye when a page lands above it: the first one with pixels below the top edge. */
export function resolveAnchor(entries: MeasuredEntry[], viewportTop = 0): ScrollAnchor | null {
    for (const e of entries) {
        if (e.bottom > viewportTop) return { id: e.id, top: e.top };
    }
    return null;
}

/** How far to move the viewport so the anchor sits where it did. Positive is down. */
export function anchorScrollDelta(anchor: ScrollAnchor, anchorTopNow: number): number {
    return anchorTopNow - anchor.top;
}

/**
 * Whether the reader moved the viewport up since the anchoring loop wrote it.
 *
 * A kinetic scroll emits no `wheel`, `touchstart` or `keydown` once the finger leaves the screen, so
 * the position is the only evidence that the reader is driving. A move the other way is not a
 * takeover: scroll anchoring raises `scrollTop` to hold a row in place when rows land above it, which
 * is the direction this loop writes in.
 */
export function readerScrolledUp(writtenTop: number, topNow: number, slack = 2): boolean {
    return writtenTop - topNow > slack;
}

/** True when a newest-window response matches the revision already on screen. */
export function newestWindowUnchanged(revision: string, windowRevision?: string, unchanged?: boolean): boolean {
    return unchanged === true || (!!revision && !!windowRevision && windowRevision === revision);
}

/**
 * The revision this screen may call its baseline once a read has finished. A read that was not applied must
 * leave it alone, or every later `304` confirms a transcript nobody drew.
 */
export function appliedRevision(read: WindowRead, applied: boolean, seen: { windowRevision?: string; held: string }): string {
    if (!applied || read !== 'answered') return seen.held;
    return seen.windowRevision ?? '';
}

/** True when a read belongs to an older request or to a destroyed screen. */
export function isStaleHistoryRead(destroyed: boolean, seq: number, currentSeq: number): boolean {
    return destroyed || seq !== currentSeq;
}

/** How far above the top edge older rows are fetched, as a multiple of the viewport, so a page lands while
 * the reader is still heading toward the top. */
const EARLIER_EDGE_VIEWPORTS = 1.5;

/** Whether the reader is inside the distance where older rows are wanted. */
export function atTopOfList(scrollTop: number, viewportHeight: number): boolean {
    return scrollTop <= Math.round(EARLIER_EDGE_VIEWPORTS * viewportHeight);
}

/** Fractional layout: a scaled row can leave the content a pixel or two short of the viewport. */
const SCROLLABLE_SLOP = 4;

/**
 * Whether the list has anything to scroll at all. The top edge is the only thing that asks for older rows,
 * and a list no taller than its viewport has no edge to reach: `scrollTop` is already 0 and the wheel moves
 * nothing. Taking rows out of the layout — the "Focus on messages" fold — can leave a reader there.
 */
export function tallEnoughToScroll(scrollHeight: number, clientHeight: number): boolean {
    return scrollHeight > clientHeight + SCROLLABLE_SLOP;
}

/** A prompt's position, as the prompt read answered it. */
export interface TurnCursor {
    id: string;
    cursor?: string;
}

/** A row, with the instant the read answered it. */
export interface RowStamp {
    id: string;
    createdAt?: string;
}

/** A prompt, with the instant its row carries — the wire names it `created_at`. */
export interface PromptStamp {
    id: string;
    created_at?: string;
}

/**
 * promptAboveRows returns the newest prompt the prompt read names that is older than every row on screen: the
 * prompt a newest-window read opened past, which is the row a walk has to reach to put a message above the rows.
 * `turns` is oldest first, as the read answers it. '' means there is nothing to fetch, because the screen holds a
 * prompt of its own or the read names none older than the rows.
 *
 * A prompt newer than the rows is not the answer. It is a send that no read has answered. Starting
 * the walk at it asks for rows that cannot both remain on screen and be reached.
 */
export function promptAboveRows(held: RowStamp[], turns: PromptStamp[]): string {
    if (held.length === 0) return '';
    const heldIds = new Set(held.map(row => row.id));
    let oldest = NaN;
    for (const row of held) {
        const at = row.createdAt ? new Date(row.createdAt).getTime() : NaN;
        if (!Number.isNaN(at) && (Number.isNaN(oldest) || at < oldest)) oldest = at;
    }
    if (Number.isNaN(oldest)) return '';
    for (let i = turns.length - 1; i >= 0; i--) {
        const turn = turns[i];
        if (heldIds.has(turn.id)) return '';
        const at = turn.created_at ? new Date(turn.created_at).getTime() : NaN;
        if (!Number.isNaN(at) && at < oldest) return turn.id;
    }
    return '';
}

/** The floor a jump to one prompt names, or '' when no prompt read carried it. Then the caller walks, the
 * only way to fetch the rows in between. */
export function jumpFloor(turns: TurnCursor[], entryId: string): string {
    return turns.find(turn => turn.id === entryId)?.cursor ?? '';
}

/**
 * Pages older until the row a jump named is on screen. The floor rides every page, and a page that answers
 * nothing ends the walk — a nearby row is not the row the caller named.
 *
 * `maxPages` bounds a walk the caller started itself; a reader who clicked to reach the row waits as long as it
 * takes.
 */
export async function pageUntilRowLands(
    entryId: string,
    rowOnScreen: (id: string) => boolean,
    loadPage: (floor: string) => Promise<boolean>,
    floor: string,
    maxPages = Infinity,
): Promise<boolean> {
    for (let pages = 0; pages < maxPages; pages++) {
        if (rowOnScreen(entryId)) return true;
        if (!(await loadPage(floor))) return false;
    }
    return rowOnScreen(entryId);
}
