/**
 * `chat.getRows` — reading a conversation the extension was pointed at.
 *
 * The whole-conversation read, the bounded page that composes into one, and the one rule about whose
 * conversation either is: a frame reads the task its mount names, or a task the host handed it when a
 * button it owns was pressed. Nothing else, and never a transcript in pieces presented as the whole.
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

vi.mock('$lib/api', () => ({ getTaskMessages: vi.fn(), MESSAGE_JUMP_LIMIT: 25 }));

import { getTaskMessages } from '$lib/api';
import { markCached } from '$lib/api/cache';
import { SUPPORTED_CAPABILITIES, CAP_CHAT_GET_ROWS } from '../capabilities';
import { MAX_CHAT_ROWS, MAX_CHAT_BYTES } from '../handlers/chat';
import { publishColumnTasks, forgetPublishedTasks } from '../handlers/board';
import type { HostContext } from '../types';

const getMessages = vi.mocked(getTaskMessages);

const anchor = document.createElement('div');

function context(overrides: Record<string, unknown> = {}) {
    return {
        extensionId: 'ext-1',
        extensionName: 'ChatExport',
        point: 'projectBoard',
        config: {},
        context: { component: 'Board', projectId: 'p1', ...overrides },
        anchor,
        sendEvent: () => {},
        ui: {},
    } as unknown as HostContext;
}

/** One row of a conversation. Nothing here reads `created_at`; it is bytes, like every other field. */
function row(id: string, role: string, content: string): any {
    return { id, task_id: 't1', role, content, created_at: '2026-01-01T00:00:00.000000000Z' };
}

/** A conversation of `n` rows, oldest first, each row an answer of its own. */
function conversation(n: number, content = 'hello'): any[] {
    return Array.from({ length: n }, (_, i) => row(`m${i}`, 'user', content));
}

/** A conversation of `answers` answers, each one row that opens it plus `toolRows` tool_call rows. */
function answerConversation(answers: number, toolRows: number): any[] {
    const all: any[] = [];
    for (let a = 0; a < answers; a++) {
        all.push(row(`m${all.length}`, 'assistant', 'hello'));
        for (let t = 0; t < toolRows; t++) all.push(row(`m${all.length}`, 'tool_call', 'hello'));
    }
    return all;
}

/**
 * The route's own walk over a fixed conversation: a window is the newest `limit` answers under the cursor
 * (`store.newestUnits`), oldest first, and its cursor names the oldest row it holds, so the window below
 * it reads strictly older rows. `cachedAt` answers the read at that position from the offline cache, which
 * is what a failed fetch does to a read at any cursor.
 */
function serve(all: any[], cachedAt?: number) {
    getMessages.mockImplementation(async (_p, _t, q: any = {}) => {
        const limit = q?.limit ?? 25;
        const upper = q?.before ? Number(String(q.before).slice(1)) : all.length;
        let lo = upper;
        let units = 0;
        while (lo > 0) {
            if (all[lo - 1].role !== 'tool_call') units++;
            lo--;
            if (units >= limit) break;
        }
        const hasMore = lo > 0;
        const page = { messages: all.slice(lo, upper), hasMore, before: hasMore ? `c${lo}` : '' };
        return cachedAt !== undefined && upper === cachedAt ? markCached(page) : page;
    });
}

function getRows(ctx: HostContext, args: Record<string, unknown>) {
    const def = SUPPORTED_CAPABILITIES[CAP_CHAT_GET_ROWS];
    if (!def?.handler) throw new Error('chat.getRows left the catalog');
    return def.handler(ctx, args) as Promise<{ rows: any[]; hasMore: boolean; before: string }>;
}

/** The capability called with one argument, as an extension written before paging was offered. */
function getRowsAll(ctx: HostContext, taskId: string) {
    return getRows(ctx, { taskId });
}

/** The conversation the way an export reads it: pages until the answer says it is everything. */
async function walkPages(taskId: string, maxRows: number) {
    const pages: any[][] = [];
    let before = '';
    for (;;) {
        const page = await getRows(context(), { taskId, maxRows, ...(before ? { before } : {}) });
        pages.push(page.rows);
        if (!page.hasMore) {
            expect(page.before).toBe('');
            return { pages, last: page };
        }
        expect(page.before).toBeTruthy();
        before = page.before;
        if (pages.length > 100) throw new Error('the walk never ended');
    }
}

function offerT1() {
    publishColumnTasks(anchor, 'done', [{ id: 't1', title: 'Ship it', status: 'done', execution_state: 'completed' }]);
}

/**
 * That the pages, read in the order the capability documents — reverse order of arrival — are this
 * conversation, every row once. Compared by position, because a 5 000-row diff costs more to print than
 * the walk it reports on.
 */
function expectConversationOrder(pages: any[][], all: any[]) {
    const ids = pages.slice().reverse().flat().map(r => r.id);
    expect(ids.length).toBe(all.length);
    expect(ids.findIndex((id, i) => id !== all[i].id)).toBe(-1);
}

beforeEach(() => {
    getMessages.mockReset();
    forgetPublishedTasks(anchor);
});

afterEach(() => {
    forgetPublishedTasks(anchor);
});

describe('chat.getRows', () => {
    it('walks back through every window before it answers', async () => {
        getMessages
            .mockResolvedValueOnce({ messages: conversation(25), hasMore: true, before: 'c1' } as any)
            .mockResolvedValueOnce({ messages: conversation(25), hasMore: true, before: 'c2' } as any)
            .mockResolvedValueOnce({ messages: conversation(3), hasMore: false, before: '' } as any);
        offerT1();

        const answer = await getRowsAll(context(), 't1');

        expect(answer.rows).toHaveLength(53);
        expect(answer.hasMore).toBe(false);
        expect(answer.before).toBe('');
        expect(getMessages).toHaveBeenCalledTimes(3);
        expect(getMessages.mock.calls.map(([, , q]) => q?.before)).toEqual(['', 'c1', 'c2']);
        // The walk never asks for a window wider than the route answers.
        for (const call of getMessages.mock.calls) {
            expect(call[2]?.limit).toBe(25);
            expect(call[1]).toBe('t1');
        }
    });

    it('reads the task its mount names without being offered it', async () => {
        getMessages.mockResolvedValue({ messages: conversation(2), hasMore: false, before: '' } as any);
        const answer = await getRowsAll(context({ taskId: 't-open' }), 't-open');
        expect(answer.rows).toHaveLength(2);
        expect(answer.hasMore).toBe(false);
    });

    it('refuses a task nobody handed it, and asks the server nothing', async () => {
        offerT1();
        await expect(getRowsAll(context(), 't-secret')).rejects.toThrow(/not offered/);
        expect(getMessages).not.toHaveBeenCalled();
    });

    it('refuses a conversation past the row ceiling rather than handing back part of it', async () => {
        getMessages.mockImplementation(async () => ({ messages: conversation(25), hasMore: true, before: 'c' }) as any);
        offerT1();

        await expect(getRowsAll(context(), 't1')).rejects.toThrow(new RegExp(`over ${MAX_CHAT_ROWS} rows`));
        // It stops at the window that crossed the ceiling, having read no further.
        expect(getMessages).toHaveBeenCalledTimes(Math.ceil(MAX_CHAT_ROWS / 25) + 1);
    });

    it('refuses a conversation past the byte ceiling before asking for another window', async () => {
        const heavy = 'x'.repeat(Math.ceil(MAX_CHAT_BYTES / 20));
        getMessages.mockImplementation(async () => ({ messages: conversation(25, heavy), hasMore: true, before: 'c' }) as any);
        offerT1();

        await expect(getRowsAll(context(), 't1')).rejects.toThrow(new RegExp(`over ${MAX_CHAT_BYTES} bytes`));
        // The first window already costs more than the ceiling, so no second one is asked for.
        expect(getMessages).toHaveBeenCalledTimes(1);
    });
});

describe('chat.getRows paging', () => {
    it('hands a page no wider than the caller asked and names where the older rows begin', async () => {
        const all = conversation(60);
        serve(all);
        offerT1();

        const first = await getRows(context(), { taskId: 't1', maxRows: 25 });

        expect(first.rows.map(r => r.id)).toEqual(all.slice(35, 60).map(r => r.id));
        expect(first.hasMore).toBe(true);
        // The next page opens at the window this one stopped before, so no row is skipped or re-handed.
        expect(first.before).toBe('c35');
        // The page filled its row bound, so no window beyond it is read to find that out.
        expect(getMessages).toHaveBeenCalledTimes(1);

        const second = await getRows(context(), { taskId: 't1', maxRows: 25, before: first.before });
        expect(second.rows.map(r => r.id)).toEqual(all.slice(10, 35).map(r => r.id));
        expect(second.hasMore).toBe(true);
        expect(second.before).toBe('c10');
    });

    it('hands every row of a 5 000-row conversation exactly once, and says so on the last page', async () => {
        const all = conversation(5000);
        serve(all);
        offerT1();

        const { pages, last } = await walkPages('t1', MAX_CHAT_ROWS);

        // The reading-order recipe the capability documents.
        expectConversationOrder(pages, all);
        expect(last.hasMore).toBe(false);
        expect(last.before).toBe('');
        // No page crossed the ceiling on one answer.
        for (const page of pages) expect(page.length).toBeLessThanOrEqual(MAX_CHAT_ROWS);
    });

    it('stops a page at the byte ceiling on a window boundary and asks for no further window', async () => {
        // One window costs about 1.5 MiB, so the second one crosses the ceiling.
        const all = conversation(60, 'x'.repeat(60_000));
        serve(all);
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: MAX_CHAT_ROWS });

        expect(page.rows.map(r => r.id)).toEqual(all.slice(35, 60).map(r => r.id));
        expect(page.hasMore).toBe(true);
        expect(page.before).toBe('c35');
        // The window that crossed the ceiling is the last read, and the page holds none of its rows.
        expect(getMessages).toHaveBeenCalledTimes(2);
    });

    it('reads a window again at fewer answers when it is heavier than one answer may be', async () => {
        // 25 of these rows cost over the ceiling; 12 of them fit under it.
        const all = conversation(30, 'x'.repeat(150_000));
        serve(all);
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: MAX_CHAT_ROWS });

        expect(page.rows).toHaveLength(12);
        expect(JSON.stringify(page.rows).length).toBeLessThanOrEqual(MAX_CHAT_BYTES);
        expect(page.hasMore).toBe(true);
        expect(page.before).toBe('c18');
        // Widest, then half, then the window below it — which is the one that ended the page.
        expect(getMessages.mock.calls.map(([, , q]) => q?.limit)).toEqual([25, 12, 25]);
    });

    it('hands an answer heavier than the byte ceiling rather than leaving it unreachable', async () => {
        const all = conversation(3);
        all[1].content = 'x'.repeat(MAX_CHAT_BYTES);
        serve(all);
        offerT1();

        const { pages } = await walkPages('t1', 10);

        const seen = pages.flat();
        expect(seen.map(r => r.id)).toEqual(['m2', 'm1', 'm0']);
        expect(seen.find(r => r.id === 'm1')!.content).toHaveLength(MAX_CHAT_BYTES);
    });

    it('narrows the window when one answer holds more rows than the page has room for', async () => {
        // Eight answers of five rows each, and a page cannot be cut inside an answer.
        const all = answerConversation(8, 4);
        serve(all);
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: 12 });

        expect(page.rows).toHaveLength(5);
        expect(page.hasMore).toBe(true);
        expect(page.before).toBe('c35');
    });

    it('hands every row of a conversation of multi-row answers exactly once', async () => {
        const all = answerConversation(40, 4);
        serve(all);
        offerT1();

        const { pages, last } = await walkPages('t1', 47);

        expectConversationOrder(pages, all);
        expect(last.hasMore).toBe(false);
        for (const page of pages) expect(page.length).toBeLessThanOrEqual(47);
    });

    it('clamps a maxRows wider than one answer may be instead of refusing it', async () => {
        serve(conversation(5000));
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: MAX_CHAT_ROWS + 500 });

        expect(page.rows).toHaveLength(MAX_CHAT_ROWS);
        expect(page.hasMore).toBe(true);
    });

    it('refuses a maxRows that is not a positive integer and asks the server nothing', async () => {
        offerT1();
        for (const maxRows of [0, -1, 1.5, '25', NaN, Infinity, null]) {
            await expect(getRows(context(), { taskId: 't1', maxRows })).rejects.toThrow(/maxRows must be a positive integer/);
        }
        expect(getMessages).not.toHaveBeenCalled();
    });

    it('refuses a before that is not a string and asks the server nothing', async () => {
        offerT1();
        await expect(getRows(context(), { taskId: 't1', before: 7 })).rejects.toThrow(/before must be a string/);
        expect(getMessages).not.toHaveBeenCalled();
    });

    it('refuses a page that answered from the offline cache rather than splicing it into the walk', async () => {
        // The newest window is live; the read below it is the cached copy a failed fetch falls back to.
        serve(conversation(60), 35);
        offerT1();

        await expect(getRows(context(), { taskId: 't1', maxRows: 40 })).rejects.toThrow(/could not be read/);
    });

    it('answers the newest page from the offline cache, the only window the cache mirrors', async () => {
        serve(conversation(20), 20);
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: 40 });
        expect(page.rows).toHaveLength(20);
        expect(page.hasMore).toBe(false);
    });

    it('refuses a page for a task nobody handed it, before it looks at the paging arguments', async () => {
        offerT1();
        await expect(getRows(context(), { taskId: 't-secret', maxRows: 0 })).rejects.toThrow(/not offered/);
        expect(getMessages).not.toHaveBeenCalled();
    });

    it('ends the page at an empty window, whatever the route claimed about more rows', async () => {
        getMessages.mockResolvedValue({ messages: [], hasMore: true, before: 'c0' } as any);
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: 25 });
        expect(page.rows).toEqual([]);
        // A caller that looped on hasMore would ask for the same empty window forever.
        expect(page.hasMore).toBe(false);
        expect(page.before).toBe('');
        expect(getMessages).toHaveBeenCalledTimes(1);
    });

    it('ends a page when the route claims more rows without a cursor to reach them', async () => {
        getMessages.mockResolvedValue({ messages: conversation(3), hasMore: true, before: '' } as any);
        offerT1();

        const page = await getRows(context(), { taskId: 't1', maxRows: 25 });

        expect(page.rows).toHaveLength(3);
        // With no cursor the walk has nowhere older to go, and asking again reads the same window back.
        expect(page.hasMore).toBe(false);
        expect(page.before).toBe('');
        expect(getMessages).toHaveBeenCalledTimes(1);
    });
});
