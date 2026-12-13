import { describe, it, expect, vi } from 'vitest';
import {
    appliedRevision,
    applyWindowRead,
    isStaleHistoryRead,
    newestWindowUnchanged,
    prependRows,
    resolveAnchor,
    anchorScrollDelta,
    readerScrolledUp,
    atTopOfList,
    tallEnoughToScroll,
    mergeCachedRows,
    removeCachedRow,
    cutCachedRowsFrom,
    noticeForWindowRead,
    replayBufferOwed,
    windowIsReading,
    jumpFloor,
    pageUntilRowLands,
    promptAboveRows,
    CACHED_ROWS_FLOOR,
    type MeasuredEntry,
} from '../chat-window';

// The decisions that keep a conversation invisible while it grows at the top.

const rows = (...ids: string[]) => ids.map(id => ({ id }));
const numbers = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => from + i);
const run = (from: number, to: number) => rows(...numbers(from, to).map(String));

describe('prependRows', () => {
    it('puts a page of older rows below the rows held', () => {
        expect(prependRows(rows('c', 'd'), rows('a', 'b')).map(r => r.id)).toEqual(['a', 'b', 'c', 'd']);
    });

    it('drops the rows a page repeats, wherever it repeats them', () => {
        // A cursor is a position the caller already has, so the row it names arrives twice.
        expect(prependRows(rows('c', 'd'), rows('a', 'b', 'c')).map(r => r.id)).toEqual(['a', 'b', 'c', 'd']);
        expect(prependRows(rows('c', 'd'), rows('c', 'd')).map(r => r.id)).toEqual(['c', 'd']);
    });

    it('keeps the held array when the page adds nothing', () => {
        const held = rows('a', 'b');
        expect(prependRows(held, [])).toBe(held);
        expect(prependRows(held, rows('a'))).toBe(held);
    });

    it('walks a whole conversation exactly once', () => {
        // Pages arrive newest-first, chronological within themselves.
        const pages = [rows('j', 'k', 'l'), rows('g', 'h', 'i'), rows('d', 'e', 'f'), rows('a', 'b', 'c')];
        let held = pages[0];
        for (const page of pages.slice(1)) held = prependRows(held, page);
        expect(held.map(r => r.id)).toEqual(['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l']);
    });
});

describe('applyWindowRead', () => {
    // A newest-window read answers the newest answers only. What the reader paged into above it is not in
    // the read, and the transcript draws the read first and the entries the read does not name after it —
    // so a read that answers alone puts the newest content above the older pages and takes it off the
    // bottom of the screen.
    it('keeps the older pages held in front of the newest window', () => {
        const held = rows('a', 'b', 'c', 'd', 'e', 'f');
        const read = applyWindowRead(held, rows('e', 'f'));
        expect(read.rows.map(r => r.id)).toEqual(['a', 'b', 'c', 'd', 'e', 'f']);
        // The oldest row on screen is still the one the paging cursor names.
        expect(read.keepsEarlier).toBe(true);
    });

    it('draws a row once when the window repeats one the reader holds', () => {
        const read = applyWindowRead(rows('a', 'b', 'c'), rows('c', 'd'));
        expect(read.rows.map(r => r.id)).toEqual(['a', 'b', 'c', 'd']);
    });

    it('answers with the window alone when nothing older is held', () => {
        // A fresh open, and a reader whose oldest row is the one the window opens on.
        expect(applyWindowRead([], rows('c', 'd')).rows.map(r => r.id)).toEqual(['c', 'd']);
        expect(applyWindowRead(rows('c'), rows('c', 'd')).rows.map(r => r.id)).toEqual(['c', 'd']);
        expect(applyWindowRead(rows('c'), rows('c', 'd')).keepsEarlier).toBe(false);
    });

    it('answers with the window alone when it cannot be joined to the rows held', () => {
        // Another thread's window, or a truncation that cut the overlap away: nothing proves these rows
        // are older, so joining them would invent a conversation.
        const read = applyWindowRead(rows('a', 'b'), rows('x', 'y'));
        expect(read.rows.map(r => r.id)).toEqual(['x', 'y']);
        expect(read.keepsEarlier).toBe(false);
    });

    it('empties the transcript when the read holds no rows at all', () => {
        const read = applyWindowRead(rows('a', 'b'), rows());
        expect(read.rows).toEqual([]);
        expect(read.keepsEarlier).toBe(false);
    });

    it('walks a conversation exactly once across a page-up and a read', () => {
        // The reader pages up, then the window comes back over the rows they left behind.
        let held = rows('j', 'k', 'l');
        held = prependRows(held, rows('g', 'h', 'i'));
        held = prependRows(held, rows('d', 'e', 'f'));
        const read = applyWindowRead(held, rows('j', 'k', 'l', 'm'));
        expect(read.rows.map(r => r.id)).toEqual(['d', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm']);
        expect(read.keepsEarlier).toBe(true);
    });
});

/** Entry boxes at the offsets a scroller reports, given a scrollTop and a row height. */
function measured(ids: string[], scrollTop: number, rowHeight = 100, viewportTop = 0): MeasuredEntry[] {
    return ids.map((id, i) => ({
        id,
        top: i * rowHeight - scrollTop - viewportTop,
        bottom: (i + 1) * rowHeight - scrollTop - viewportTop,
    }));
}

describe('resolveAnchor', () => {
    it('takes the first entry with pixels below the top edge', () => {
        const entries = measured(['a', 'b', 'c', 'd'], 250);
        const anchor = resolveAnchor(entries);
        // 'a' and 'b' are scrolled past; 'c' is the row the reader is on.
        expect(anchor).toEqual({ id: 'c', top: -50 });
    });

    it('takes the topmost entry when nothing is scrolled past', () => {
        expect(resolveAnchor(measured(['a', 'b'], 0))?.id).toBe('a');
    });

    it('answers null when the list is scrolled entirely past', () => {
        expect(resolveAnchor(measured(['a', 'b'], 500))).toBeNull();
    });

    it('skips a zero-height entry above the viewport', () => {
        const entries: MeasuredEntry[] = [
            { id: 'divider', top: -20, bottom: 0 },
            { id: 'a', top: 0, bottom: 90 },
        ];
        expect(resolveAnchor(entries, 0)?.id).toBe('a');
    });
});

describe('anchorScrollDelta', () => {
    it('moves down by the height of the page that appeared above', () => {
        const anchor = { id: 'c', top: -50 };
        // After the prepend the same entry sits 300px lower.
        expect(anchorScrollDelta(anchor, 250)).toBe(300);
    });

    it('moves nothing when the anchor did not move', () => {
        expect(anchorScrollDelta({ id: 'c', top: 12 }, 12)).toBe(0);
    });
});

describe('readerScrolledUp', () => {
    it('reads an upward move the loop did not write as the reader taking over', () => {
        // A kinetic scroll fires no wheel, touchstart or keydown after the finger lifts: the position is
        // the only signal, so the takeover cannot be left to a gesture listener.
        expect(readerScrolledUp(1000, 954)).toBe(true);
    });

    it('is not moved by the position it wrote, nor by the clamp at the bottom of the list', () => {
        expect(readerScrolledUp(1000, 1000)).toBe(false);
        // Read back after the write: a clamped write is this loop's own doing.
        expect(readerScrolledUp(1000, 1002)).toBe(false);
    });

    it('is not moved by scroll anchoring, which raises scrollTop to hold a row when rows land above', () => {
        expect(readerScrolledUp(1000, 2210)).toBe(false);
    });

    it('absorbs the fractional layout a zoomed or scaled page leaves behind', () => {
        expect(readerScrolledUp(1000, 999)).toBe(false);
        expect(readerScrolledUp(1000, 998)).toBe(false);
        expect(readerScrolledUp(1000, 997)).toBe(true);
    });
});

describe('atTopOfList', () => {
    it('is true within a viewport and a half of the top edge and false below it', () => {
        expect(atTopOfList(0, 600)).toBe(true);
        // The boundaries are literals, so a rule that fetches at another distance fails here.
        expect(atTopOfList(900, 600)).toBe(true);
        expect(atTopOfList(901, 600)).toBe(false);
    });

    it('scales with the viewport, so a short screen prefetches a short distance', () => {
        expect(atTopOfList(600, 400)).toBe(true);
        expect(atTopOfList(601, 400)).toBe(false);
        expect(atTopOfList(1350, 900)).toBe(true);
        expect(atTopOfList(1351, 900)).toBe(false);
    });
});

describe('tallEnoughToScroll', () => {
    it('is false while the content sits inside its own viewport', () => {
        // Nothing to travel to: the top edge is where the reader already is, and no scroll event arrives.
        expect(tallEnoughToScroll(300, 300)).toBe(false);
        expect(tallEnoughToScroll(200, 300)).toBe(false);
        // Fractional layout leaves a pixel or two; that is not content to scroll to.
        expect(tallEnoughToScroll(303, 300)).toBe(false);
    });

    it('is true once the content is a reader\'s worth taller than the viewport', () => {
        expect(tallEnoughToScroll(305, 300)).toBe(true);
        expect(tallEnoughToScroll(3000, 300)).toBe(true);
    });
});

describe('mergeCachedRows', () => {
    it('keeps the rows the mirror already held above the window just read', () => {
        // An offline reload must not open on less than this browser has already shown.
        const held = rows('a', 'b', 'c', 'd', 'e');
        const fresh = rows('d', 'e', 'f');
        expect(mergeCachedRows(fresh, held).map(r => r.id)).toEqual(['a', 'b', 'c', 'd', 'e', 'f']);
    });

    it('takes the newest of the rows above, bounded by the floor', () => {
        const held = Array.from({ length: 200 }, (_, i) => ({ id: `h${i}` }));
        // The window has to reach the rows held, so its oldest is one of them.
        const fresh = [{ id: 'h199' }, { id: 'f1' }, { id: 'f2' }];
        const merged = mergeCachedRows(fresh, held);
        expect(merged).toHaveLength(CACHED_ROWS_FLOOR);
        expect(merged[0].id).toBe(`h${199 - (CACHED_ROWS_FLOOR - 3)}`);
        expect(merged[merged.length - 1].id).toBe('f2');
    });

    it('leaves a window bigger than the floor alone', () => {
        const fresh = Array.from({ length: CACHED_ROWS_FLOOR + 5 }, (_, i) => ({ id: `f${i}` }));
        const held = rows('a', 'b');
        expect(mergeCachedRows(fresh, held)).toBe(fresh);
    });

    it('is the window itself when the mirror holds nothing new', () => {
        const fresh = rows('d', 'e');
        expect(mergeCachedRows(fresh, [])).toBe(fresh);
        expect(mergeCachedRows(fresh, rows('d', 'e'))).toBe(fresh);
    });

    it('drops the rows a window leapt past, rather than mirroring a hole', () => {
        // Two reads of the newest window with a long run between them share no row at all.
        expect(mergeCachedRows(rows('x', 'y', 'z'), rows('a', 'b', 'c'))).toEqual(rows('x', 'y', 'z'));
    });

    it('keeps the mirror pageable, which is what the page-up merge needs', () => {
        // `prependRows` puts a fetched page in front of everything held, so a mirrored hole would land the
        // rows fetched for it above the older rows sitting under that hole.
        const mirror = mergeCachedRows(run(41, 50), run(1, 10));
        expect(mirror.map(r => r.id)).toEqual(run(41, 50).map(r => r.id));
        expect(prependRows(mirror, run(11, 40)).map(r => Number(r.id))).toEqual([...numbers(11, 40), ...numbers(41, 50)]);
    });
});

// A read only widens the mirror, so a delete has to subtract from it.
describe('removeCachedRow', () => {
    it('leaves the mirror holding the other rows, in order', () => {
        expect(removeCachedRow(rows('a', 'note', 'b', 'c'), 'note').map(r => r.id))
            .toEqual(['a', 'b', 'c']);
    });

    it('leaves the rows held alone when the deleted row was never mirrored', () => {
        expect(removeCachedRow(rows('a', 'b'), 'gone').map(r => r.id)).toEqual(['a', 'b']);
    });
});

describe('cutCachedRowsFrom', () => {
    it('keeps the rows above the row the cut started at', () => {
        expect(cutCachedRowsFrom(rows('a', 'b', 'cut', 'd', 'e'), 'cut')?.map(r => r.id)).toEqual(['a', 'b']);
    });

    it('keeps nothing when the cut starts at the mirror’s oldest row', () => {
        expect(cutCachedRowsFrom(rows('cut', 'd', 'e'), 'cut')).toEqual([]);
    });

    it('keeps no mirror when it cannot tell which side of the cut its rows sit on', () => {
        // The named row is absent, so the rows held are either all below the cut or none of them are.
        expect(cutCachedRowsFrom(rows('a', 'b'), 'gone')).toBeNull();
    });
});

describe('noticeForWindowRead', () => {
    const holding = { holdsTaskKey: true, taskInFlight: true };

    it('says nothing when a read answered', () => {
        expect(noticeForWindowRead('answered', holding)).toBeNull();
    });

    it('names the mirror when the read came from it', () => {
        // The mirror holds what this browser received, so the transcript is stale, not owed.
        expect(noticeForWindowRead('cached', holding)).toBe('cached');
    });

    it('says the server owes the transcript when a read failed on a running task', () => {
        expect(noticeForWindowRead('failed', holding)).toBe('owing');
    });

    it('says so plainly when nothing can arrive', () => {
        // No key held means no stream to wait on; an idle task means no turn left to arrive.
        expect(noticeForWindowRead('failed', { holdsTaskKey: false, taskInFlight: true })).toBe('failed');
        expect(noticeForWindowRead('failed', { holdsTaskKey: true, taskInFlight: false })).toBe('failed');
    });

    it('calls a provisional paint a wait, not a fault', () => {
        // Whatever else this screen holds or waits on, the read is still out: nothing has gone wrong.
        expect(noticeForWindowRead('provisional', holding)).toBe('pending');
        expect(noticeForWindowRead('provisional', { holdsTaskKey: false, taskInFlight: false })).toBe('pending');
    });

    it('gives the band back when the read a provisional paint waited on does not answer', () => {
        const seen = { holdsTaskKey: true, taskInFlight: false };
        expect(noticeForWindowRead('provisional', seen)).toBe('pending');
        expect(noticeForWindowRead('failed', seen)).toBe('failed');
    });
});

describe('replayBufferOwed', () => {
    it('keeps the claim while the screen holds only what its own cache gave it', () => {
        expect(replayBufferOwed('pending')).toBe(true);
    });

    it('keeps the claim when a read failed on a task this browser holds a key for', () => {
        expect(replayBufferOwed('owing')).toBe(true);
    });

    it('drops the claim once a read has answered', () => {
        expect(replayBufferOwed(null)).toBe(false);
    });

    it('drops the claim for a mirror copy, which the server answered to somebody earlier', () => {
        expect(replayBufferOwed('cached')).toBe(false);
        expect(replayBufferOwed('failed')).toBe(false);
    });
});

describe('windowIsReading', () => {
    it('redraws the transcript from a read that answered', () => {
        expect(windowIsReading('answered', false)).toBe(true);
        expect(windowIsReading('answered', true)).toBe(true);
    });

    it('paints a mirror copy onto a transcript that holds no rows', () => {
        expect(windowIsReading('cached', false)).toBe(true);
    });

    it('never lets a mirror copy replace rows the screen holds', () => {
        expect(windowIsReading('cached', true)).toBe(false);
    });

    it('gives a read that did not answer nothing to redraw', () => {
        expect(windowIsReading('failed', false)).toBe(false);
        expect(windowIsReading('failed', true)).toBe(false);
    });

    it('paints a provisional copy onto a transcript that holds no rows', () => {
        expect(windowIsReading('provisional', false)).toBe(true);
    });

    it('never lets a provisional copy replace rows the screen holds', () => {
        // Those rows came from a read; this one came from the cache behind it.
        expect(windowIsReading('provisional', true)).toBe(false);
    });
});

describe('newestWindowUnchanged', () => {
    it('recognizes both a direct 304 and a matching ETag', () => {
        expect(newestWindowUnchanged('"a"', undefined, true)).toBe(true);
        expect(newestWindowUnchanged('"a"', '"a"')).toBe(true);
    });

    it('treats a different or missing revision as changed', () => {
        expect(newestWindowUnchanged('"a"', '"b"')).toBe(false);
        expect(newestWindowUnchanged('"a"')).toBe(false);
        expect(newestWindowUnchanged('', '"a"')).toBe(false);
    });
});

describe('appliedRevision', () => {
    it('moves the baseline only with a read this screen applied', () => {
        expect(appliedRevision('answered', true, { windowRevision: '"b"', held: '"a"' })).toBe('"b"');
    });

    it('keeps the baseline a read that did not apply cannot answer for', () => {
        // The read threw, or its window was refused: the screen holds the older transcript, so it keeps the
        // older baseline.
        expect(appliedRevision('answered', false, { windowRevision: '"b"', held: '"a"' })).toBe('"a"');
        expect(appliedRevision('failed', false, { windowRevision: undefined, held: '"a"' })).toBe('"a"');
    });

    it('keeps the baseline a 304 confirmed', () => {
        // A 304 is an answered read that applies nothing; the held baseline is what earned it.
        expect(appliedRevision('answered', false, { windowRevision: '"a"', held: '"a"' })).toBe('"a"');
    });

    it('claims nothing for a window that carries no ETag', () => {
        expect(appliedRevision('answered', true, { windowRevision: undefined, held: '"a"' })).toBe('');
    });

    it('claims nothing for a mirror copy, which never read the server', () => {
        expect(appliedRevision('cached', true, { windowRevision: '"b"', held: '"a"' })).toBe('"a"');
        expect(appliedRevision('cached', true, { windowRevision: undefined, held: '' })).toBe('');
    });
});

describe('isStaleHistoryRead', () => {
    it('accepts only the newest read while the screen is alive', () => {
        expect(isStaleHistoryRead(false, 2, 2)).toBe(false);
    });

    it('discards superseded reads and reads returning to a destroyed screen', () => {
        expect(isStaleHistoryRead(false, 2, 3)).toBe(true);
        expect(isStaleHistoryRead(true, 3, 3)).toBe(true);
    });
});

describe('jumpFloor', () => {
    it('names the floor the prompt read gave that prompt', () => {
        expect(jumpFloor([{ id: 'u-1', cursor: 'cur-1' }, { id: 'u-2', cursor: 'cur-2' }], 'u-2')).toBe('cur-2');
    });

    it('names nothing for a row no prompt read carried, which leaves the walk', () => {
        expect(jumpFloor([{ id: 'u-1', cursor: 'cur-1' }], 'u-9')).toBe('');
        expect(jumpFloor([{ id: 'u-1' }], 'u-1')).toBe('');
        expect(jumpFloor([], 'u-1')).toBe('');
    });
});

describe('pageUntilRowLands', () => {
    it('lands without reading when the row is already on screen', async () => {
        const loadPage = vi.fn(async () => true);
        const landed = await pageUntilRowLands('u-1', () => true, loadPage, 'cur-1');
        expect(landed).toBe(true);
        expect(loadPage).not.toHaveBeenCalled();
    });

    it('stops at the page that landed the row, floor and all', async () => {
        let pages = 0;
        const floors: string[] = [];
        const loadPage = vi.fn(async (floor: string) => { pages++; floors.push(floor); return true; });
        const landed = await pageUntilRowLands('u-1', () => pages >= 1, loadPage, 'cur-1');
        expect(landed).toBe(true);
        expect(floors).toEqual(['cur-1']);
    });

    it('keeps the same floor across a span one page cannot cover', async () => {
        let pages = 0;
        const floors: string[] = [];
        const loadPage = vi.fn(async (floor: string) => { pages++; floors.push(floor); return true; });
        const landed = await pageUntilRowLands('u-1', () => pages >= 3, loadPage, 'cur-1');
        expect(landed).toBe(true);
        expect(floors).toEqual(['cur-1', 'cur-1', 'cur-1']);
    });

    it('says the row did not land once a page brings nothing, rather than landing near it', async () => {
        const landed = await pageUntilRowLands('u-1', () => false, async () => false, '');
        expect(landed).toBe(false);
    });

    it('asks for no more pages than it was given, and says the row did not land', async () => {
        let pages = 0;
        const loadPage = vi.fn(async () => { pages++; return true; });
        const landed = await pageUntilRowLands('u-1', () => false, loadPage, 'cur-1', 5);
        expect(landed).toBe(false);
        expect(pages).toBe(5);
    });

    it('counts the page that landed the row inside the bound', async () => {
        let pages = 0;
        const landed = await pageUntilRowLands('u-1', () => pages >= 5, async () => { pages++; return true; }, 'cur-1', 5);
        expect(landed).toBe(true);
        expect(pages).toBe(5);
    });
});

// The prompt a folded transcript walks back to, chosen by instant as well as by id.
const T0 = Date.parse('2026-12-05T09:00:00Z');
const at = (minutes: number) => new Date(T0 + minutes * 60_000).toISOString();
const stampedRows = (...ids: string[]) => ids.map((id, i) => ({ id, createdAt: at(10 + i) }));
const stampedTurns = (...spec: Array<[string, number]>) => spec.map(([id, minutes]) => ({ id, created_at: at(minutes) }));

describe('promptAboveRows', () => {
    it('names the newest prompt older than every row held', () => {
        const held = stampedRows('tool-1', 'tool-2');
        const turns = stampedTurns(['p-old', 1], ['p-mid', 5], ['p-new', 8]);
        expect(promptAboveRows(held, turns)).toBe('p-new');
    });

    it('passes a prompt newer than the rows by: it is a send no read has answered, not context', () => {
        const held = stampedRows('tool-1');
        expect(promptAboveRows(held, stampedTurns(['p-old', 1], ['p-after', 99]))).toBe('p-old');
        expect(promptAboveRows(held, stampedTurns(['p-after', 99]))).toBe('');
    });

    it('names nothing while the screen holds the newest prompt', () => {
        const held = [{ id: 'p-held', createdAt: at(1) }, ...stampedRows('tool-1')];
        expect(promptAboveRows(held, stampedTurns(['p-older', 0], ['p-held', 1]))).toBe('');
    });

    it('names nothing with no row on screen to be older than', () => {
        expect(promptAboveRows([], stampedTurns(['p-old', 1]))).toBe('');
        expect(promptAboveRows([{ id: 'tool-1' }], stampedTurns(['p-old', 1]))).toBe('');
    });
});
