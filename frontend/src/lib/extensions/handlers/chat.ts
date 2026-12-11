/**
 * Handlers for the `chat` capability — reading a conversation an extension was pointed at.
 *
 * The messages route answers 25 of a conversation's answers at a time (`store.MessageWindowMax`), so a
 * conversation is a walk. The two ceilings below bound one call, never the conversation: a call that names
 * no page gets the whole conversation or nothing, because a short answer there would claim to be the whole
 * thing, and a call that names a page gets one bounded page plus `hasMore` and the cursor for the rows
 * below it.
 *
 * The task is never a free argument: it is the task the mount was opened on, or one the host handed this
 * frame when its button was pressed.
 */
import type { CapabilityDef, HostContext } from '../types';
import { getTaskMessages, MESSAGE_JUMP_LIMIT } from '$lib/api';
import { isFromCache } from '$lib/api/cache';
import type { TaskMessage } from '$lib/types';
import { publishedTaskIds } from './board';

export const CAP_CHAT_GET_ROWS = 'chat.getRows';

/**
 * Rows one call may carry, and the JSON bytes they may occupy. The whole-conversation read and a page
 * share the pair: what a caller may ask for at once is what one answer may hold.
 *
 * @knipignore The ceiling tests read one row and one byte past each.
 */
export const MAX_CHAT_ROWS = 1000;
/** @knipignore The byte-ceiling test fills one window past it. */
export const MAX_CHAT_BYTES = 2 * 1024 * 1024;

/**
 * One answer of the read: its rows in conversation order, and how to ask for the rows below them. The
 * window the route answered and the answer a frame gets are both one of these.
 */
interface RowsAnswer {
    rows: TaskMessage[];
    hasMore: boolean;
    /** Where the rows nobody has handed over begin, in the encoding the messages route issued; empty
     *  when there are none. */
    before: string;
}

/**
 * The frame's arguments. `channel.ts` checks only the names listed in `argsSchema`, so these are checked
 * here instead — and before the first read, so a refused argument asks the server nothing.
 */
interface RowsArgs {
    taskId?: unknown;
    before?: unknown;
    maxRows?: unknown;
}

/** What a window costs the frame: the same stringify `channel.ts` pays to post it. */
function price(rows: TaskMessage[]): number {
    return JSON.stringify(rows).length;
}

/** inConversationOrder hands back the windows of one call oldest first. The walk visits them newest-first
 *  and each arrives from the route in conversation order, so the windows reverse and the rows do not. */
function inConversationOrder(chunks: TaskMessage[][]): TaskMessage[] {
    return chunks.slice().reverse().flat();
}

/** One window of the walk: the newest `limit` answers under `cursor`, oldest first. */
async function readWindow(projectId: string, taskId: string, cursor: string, limit: number): Promise<RowsAnswer> {
    const page = await getTaskMessages(projectId, taskId, { limit, before: cursor });
    // A failed fetch answers from the cached newest window whatever the request asked for, and only the
    // newest window is mirrored: a cached read at a cursor would splice stale rows under the live ones.
    if (cursor && isFromCache(page)) {
        throw new Error('chat.getRows: the conversation could not be read while the server was unreachable');
    }
    return { rows: page.messages ?? [], hasMore: page.hasMore, before: page.before };
}

/** readEverything answers the whole conversation, or nothing: a short answer here would claim to be the
 *  whole thing. */
async function readEverything(projectId: string, taskId: string): Promise<RowsAnswer> {
    const chunks: TaskMessage[][] = [];
    let held = 0;
    let bytes = 0;
    let cursor = '';
    for (;;) {
        const chunk = await readWindow(projectId, taskId, cursor, MESSAGE_JUMP_LIMIT);
        chunks.push(chunk.rows);
        held += chunk.rows.length;
        // Priced as it lands, so a conversation that will be refused costs one window beyond the ceiling.
        if (held > MAX_CHAT_ROWS) {
            throw new Error(`chat.getRows: the conversation is over ${MAX_CHAT_ROWS} rows`);
        }
        bytes += price(chunk.rows);
        if (bytes > MAX_CHAT_BYTES) {
            throw new Error(`chat.getRows: the conversation is over ${MAX_CHAT_BYTES} bytes`);
        }
        if (!chunk.hasMore || !chunk.before || !chunk.rows.length) break;
        cursor = chunk.before;
    }
    return { rows: inConversationOrder(chunks), hasMore: false, before: '' };
}

/**
 * readPage answers one bounded page and says where the next begins.
 *
 * Windows are taken whole, so the only cursor this hands over is one the route issued: a row's `rowid`
 * never reaches this side, so nothing here could name a position inside a window. A window is asked for no
 * wider than the rows the page still wants, and read again at the same cursor and half the answers when it
 * comes back heavier than the page has room. One answer heavier than either ceiling is handed over rather
 * than made unreachable, and ends the page.
 */
async function readPage(projectId: string, taskId: string, before: string, maxRows: number): Promise<RowsAnswer> {
    const chunks: TaskMessage[][] = [];
    let held = 0;
    let bytes = 0;
    let cursor = before;
    // 0 until a window came back heavier than the page has room for, which is when the read takes that
    // many answers at the same cursor.
    let narrow = 0;
    const answer = (more: boolean, at = ''): RowsAnswer =>
        ({ rows: inConversationOrder(chunks), hasMore: more, before: at });
    for (;;) {
        const limit = narrow || Math.min(maxRows - held, MESSAGE_JUMP_LIMIT);
        const chunk = await readWindow(projectId, taskId, cursor, limit);
        // No rows below the cursor, whatever the route said about more: a page that answered none and
        // claimed more would spin the caller's loop on the same read.
        if (!chunk.rows.length) return answer(false);
        const cost = price(chunk.rows);
        if (held + chunk.rows.length > maxRows || bytes + cost > MAX_CHAT_BYTES) {
            // Rows have gone out, so the page ends here and the next opens at the cursor this window was
            // to be read at, which names rows that have gone to nobody.
            if (held) return answer(true, cursor);
            if (limit > 1) {
                narrow = Math.floor(limit / 2);
                continue;
            }
            chunks.push(chunk.rows);
            return answer(chunk.hasMore, chunk.before);
        }
        chunks.push(chunk.rows);
        held += chunk.rows.length;
        bytes += cost;
        narrow = 0;
        // Whether rows lie below this window is what the route already answered, so a page that filled its
        // row bound ends there instead of reading a window it cannot hand over.
        if (!chunk.hasMore || !chunk.before) return answer(false);
        if (held >= maxRows) return answer(true, chunk.before);
        cursor = chunk.before;
    }
}

/** pageRequest reads the paging arguments as the walk takes them, or returns null when none was named —
 *  which asks for the whole conversation. A `maxRows` wider than one answer may be is narrowed to the
 *  ceiling, not refused. */
function pageRequest(args: RowsArgs): { before: string; maxRows: number } | null {
    const { before, maxRows } = args;
    if (before !== undefined && typeof before !== 'string') {
        throw new Error('chat.getRows: before must be a string');
    }
    if (maxRows !== undefined && (typeof maxRows !== 'number' || !Number.isInteger(maxRows) || maxRows < 1)) {
        throw new Error('chat.getRows: maxRows must be a positive integer');
    }
    if (maxRows === undefined && !before) return null;
    return {
        before: typeof before === 'string' ? before : '',
        maxRows: Math.min(maxRows ?? MAX_CHAT_ROWS, MAX_CHAT_ROWS),
    };
}

async function getRows(ctx: HostContext, args: RowsArgs): Promise<RowsAnswer> {
    const projectId = String(ctx.context?.projectId ?? '');
    if (!projectId) throw new Error('chat.getRows: this mount names no project');
    const taskId = String(args.taskId ?? '');
    if (!taskId) throw new Error('chat.getRows: taskId is required');

    const own = String(ctx.context?.taskId ?? '');
    if (taskId !== own && !publishedTaskIds(ctx.anchor ?? null).has(taskId)) {
        throw new Error('chat.getRows: that task was not offered to this extension');
    }

    const page = pageRequest(args);
    return page ? readPage(projectId, taskId, page.before, page.maxRows) : readEverything(projectId, taskId);
}

export const chatCapabilities: Record<string, CapabilityDef> = {
    [CAP_CHAT_GET_ROWS]: {
        kind: 'call',
        argsSchema: { taskId: 'string' },
        handler: getRows,
    },
};
