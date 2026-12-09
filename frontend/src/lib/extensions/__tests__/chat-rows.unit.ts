/**
 * `chat.getRows` — reading a conversation the extension was pointed at.
 *
 * The route answers 25 rows at a time, so the capability is a walk with two ceilings and one rule about
 * whose conversation it is: a frame reads the task its mount names, or a task the host handed it when a
 * button it owns was pressed. Nothing else, and never a transcript in pieces presented as the whole.
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

vi.mock('$lib/api', () => ({ getTaskMessages: vi.fn(), MESSAGE_JUMP_LIMIT: 25 }));

import { getTaskMessages } from '$lib/api';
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

function rows(n: number, content = 'hello'): any[] {
    return Array.from({ length: n }, (_, i) => ({
        id: `m${i}`, task_id: 't1', role: 'user', content, created_at: '2026-01-01T00:00:00Z',
    }));
}

function getRows(ctx: HostContext, taskId: string) {
    const def = SUPPORTED_CAPABILITIES[CAP_CHAT_GET_ROWS];
    if (!def?.handler) throw new Error('chat.getRows left the catalog');
    return def.handler(ctx, { taskId }) as Promise<{ rows: any[] }>;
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
            .mockResolvedValueOnce({ messages: rows(25), hasMore: true, before: 'c1' } as any)
            .mockResolvedValueOnce({ messages: rows(25), hasMore: true, before: 'c2' } as any)
            .mockResolvedValueOnce({ messages: rows(3), hasMore: false, before: '' } as any);
        publishColumnTasks(anchor, 'done', [{ id: 't1', title: 'Ship it', status: 'done', execution_state: 'completed' }]);

        const { rows: out } = await getRows(context(), 't1');

        expect(out).toHaveLength(53);
        expect(getMessages).toHaveBeenCalledTimes(3);
        expect(getMessages.mock.calls.map(([, , q]) => q?.before)).toEqual(['', 'c1', 'c2']);
        // The walk never asks for a window wider than the route answers.
        for (const call of getMessages.mock.calls) {
            expect(call[2]?.limit).toBe(25);
            expect(call[1]).toBe('t1');
        }
    });

    it('reads the task its mount names without being offered it', async () => {
        getMessages.mockResolvedValue({ messages: rows(2), hasMore: false, before: '' } as any);
        const { rows: out } = await getRows(context({ taskId: 't-open' }), 't-open');
        expect(out).toHaveLength(2);
    });

    it('refuses a task nobody handed it, and asks the server nothing', async () => {
        publishColumnTasks(anchor, 'done', [{ id: 't1', title: 'Ship it', status: 'done', execution_state: 'completed' }]);
        await expect(getRows(context(), 't-secret')).rejects.toThrow(/not offered/);
        expect(getMessages).not.toHaveBeenCalled();
    });

    it('refuses a conversation past the row ceiling rather than handing back part of it', async () => {
        getMessages.mockImplementation(async () => ({ messages: rows(25), hasMore: true, before: 'c' }) as any);
        publishColumnTasks(anchor, 'done', [{ id: 't1', title: 'Ship it', status: 'done', execution_state: 'completed' }]);

        await expect(getRows(context(), 't1')).rejects.toThrow(new RegExp(`over ${MAX_CHAT_ROWS} rows`));
        // It stops at the page that crossed the ceiling, having read no further.
        expect(getMessages).toHaveBeenCalledTimes(Math.ceil(MAX_CHAT_ROWS / 25) + 1);
    });

    it('refuses a conversation past the byte ceiling before asking for another window', async () => {
        const heavy = 'x'.repeat(Math.ceil(MAX_CHAT_BYTES / 20));
        getMessages.mockImplementation(async () => ({ messages: rows(25, heavy), hasMore: true, before: 'c' }) as any);
        publishColumnTasks(anchor, 'done', [{ id: 't1', title: 'Ship it', status: 'done', execution_state: 'completed' }]);

        await expect(getRows(context(), 't1')).rejects.toThrow(new RegExp(`over ${MAX_CHAT_BYTES} bytes`));
        // The first window already costs more than the ceiling, so no second one is asked for.
        expect(getMessages).toHaveBeenCalledTimes(1);
    });
});
