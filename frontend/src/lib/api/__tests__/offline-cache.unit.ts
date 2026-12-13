import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { installFakeIndexedDB } from '../../__tests__/fake-indexeddb';

let restoreIndexedDB: (() => void) | undefined;

beforeEach(() => {
    vi.resetModules();
    restoreIndexedDB = installFakeIndexedDB();
});

afterEach(() => restoreIndexedDB?.());

const messages = [
    { id: 'm1', task_id: 't1', thread_id: '', role: 'user', content: 'hello', created_at: '2026-01-01T00:00:00Z' },
    { id: 'm2', task_id: 't1', thread_id: '', role: 'assistant', content: 'hi there', created_at: '2026-01-01T00:00:01Z' },
];

const diff = { diff: '--- a\n+++ b\n@@ -1 +1 @@\n-old\n+new', untracked: [], short_stat: '1 file changed' };

function mockResolvedFetch(body: any, headers: Record<string, string> = {}) {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue({
        ok: true,
        json: async () => body,
        headers: { get: (name: string) => headers[name.toLowerCase()] ?? null },
    }));
}
function mockRejectedFetch() {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
}

/** The window headers the messages route answers with. */
const windowHeaders = { 'x-messages-more': 'false' };

describe('offline message cache', () => {
    it('returns the cached window (marked from cache) when network fails', async () => {
        const storage = await import('$lib/storage');
        const { isFromCache } = await import('$lib/api/cache');
        mockRejectedFetch();
        const cachedWindow = { messages, hasMore: true, before: 'cursor-1' };
        await storage.setBoardCache(storage.messagesCacheKey('p1', 't1'), cachedWindow);

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1');

        expect(result.messages).toEqual(messages);
        // The cached copy carries what the server said about the window, not just its rows.
        expect(result.before).toBe('cursor-1');
        expect(isFromCache(result)).toBe(true);
    });

    it('leaves the cached window alone when an older one is fetched', async () => {
        const storage = await import('$lib/storage');
        const newest = { messages, hasMore: true, before: 'cursor-1' };
        await storage.setBoardCache(storage.messagesCacheKey('p1', 't1'), newest);
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue({
            ok: true, json: async () => [], headers: { get: () => null },
        }));

        const { getTaskMessages } = await import('$lib/api/tasks');
        await getTaskMessages('p1', 't1', { before: 'cursor-1' });

        // An offline reload opens on this entry, so it must stay the newest window.
        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 't1'))).toEqual(newest);
    });

    it('caches the window the server described', async () => {
        const storage = await import('$lib/storage');
        mockResolvedFetch(messages, { ...windowHeaders, 'x-messages-more': 'true', 'x-messages-before': 'cursor-9' });

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1');

        expect(result).toEqual({ messages, hasMore: true, before: 'cursor-9' });
        // The cache is written beside the read, so the entry appears shortly after the window lands.
        await vi.waitFor(async () => {
            expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 't1'))).toEqual(result);
        });
    });

    it('keeps the rows this browser already saw above a smaller window', async () => {
        const storage = await import('$lib/storage');
        // The window reaches the rows held — they are the rows above it, not an unrelated older stretch.
        const older = Array.from({ length: 8 }, (_, i) => ({
            id: `old-${i}`, task_id: 't1', thread_id: '', role: 'user', content: `older ${i}`,
            created_at: `2026-01-01T00:00:0${i}Z`,
        }));
        const seed = { messages: [...older, messages[0]], hasMore: false, before: '' };
        await storage.setBoardCache(storage.messagesCacheKey('p1', 't1'), seed);
        mockResolvedFetch(messages, windowHeaders);

        const { getTaskMessages } = await import('$lib/api/tasks');
        await getTaskMessages('p1', 't1');

        // An offline reload opens on the bigger of the two reads.
        await vi.waitFor(async () => {
            const cached = await storage.getBoardCache<any>(storage.messagesCacheKey('p1', 't1'));
            expect(cached?.messages.map((m: any) => m.id)).toEqual([...older.map(m => m.id), 'm1', 'm2']);
        });
    });

    it('replaces the mirror when the new window cannot be reached from it', async () => {
        // Keeping a stretch the window leapt past leaves a hole in what a reload paints, and a page is only
        // ever prepended onto it — so the rows fetched for the hole land above the older rows under it.
        const storage = await import('$lib/storage');
        const leapt = Array.from({ length: 8 }, (_, i) => ({
            id: `old-${i}`, task_id: 't1', thread_id: '', role: 'user', content: `older ${i}`,
            created_at: `2026-01-01T00:00:0${i}Z`,
        }));
        await storage.setBoardCache(storage.messagesCacheKey('p1', 't1'), { messages: leapt, hasMore: true, before: 'gone' });
        mockResolvedFetch(messages, windowHeaders);

        const { getTaskMessages } = await import('$lib/api/tasks');
        await getTaskMessages('p1', 't1');

        await vi.waitFor(async () => {
            const cached = await storage.getBoardCache<any>(storage.messagesCacheKey('p1', 't1'));
            expect(cached?.messages.map((m: any) => m.id)).toEqual(['m1', 'm2']);
        });
    });

    // The three query parts a window read may name: where to start, how far back to go, and how many rows
    // to bring. A read that named none of the last two must send neither, or the server answers for a jump
    // nobody asked for.
    it.each([
        ['the cursor alone', { before: 'a/b+c' }, false,
            ['/projects/p1/tasks/t1/messages?before=a%2Fb%2Bc'], ['from=', 'limit=']],
        ['the floor and the page size a jump asks for',
            { before: 'frontier', from: 'floor-1' }, true,
            ['before=frontier', 'from=floor-1'], []],
    ])('sends %s and nothing the other read would be read as', async (_name, named, jump, expected, absent) => {
        const fetchMock = vi.fn().mockResolvedValue({
            ok: true, json: async () => [], headers: { get: () => null },
        });
        vi.stubGlobal('fetch', fetchMock);

        const { getTaskMessages, MESSAGE_JUMP_LIMIT } = await import('$lib/api/tasks');
        await getTaskMessages('p1', 't1', jump ? { ...named, limit: MESSAGE_JUMP_LIMIT } : named);

        // apiFetch resolves the CSRF session first, so the messages request is the call after it.
        const url = fetchMock.mock.calls.map(c => String(c[0])).find(u => u.includes('/messages'));
        for (const part of expected) expect(url).toContain(part);
        if (jump) expect(url).toContain(`limit=${MESSAGE_JUMP_LIMIT}`);
        for (const part of absent) expect(url).not.toContain(part);
    });

    it('rejects when network fails and no cache exists', async () => {
        mockRejectedFetch();
        const { getTaskMessages } = await import('$lib/api/tasks');
        await expect(getTaskMessages('p1', 't1')).rejects.toBeTruthy();
    });

    it('returns and caches the newest window revision', async () => {
        const storage = await import('$lib/storage');
        mockResolvedFetch(messages, { ...windowHeaders, etag: '"window-1"' });

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1');

        expect(result.revision).toBe('"window-1"');
        await vi.waitFor(async () => {
            expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 't1'))).toEqual(result);
        });
    });

    it('revalidates a known newest-window revision', async () => {
        const fetchMock = vi.fn().mockResolvedValue({
            ok: true,
            status: 200,
            json: async () => messages,
            headers: { get: (name: string) => name.toLowerCase() === 'etag' ? '"window-1"' : null },
        });
        vi.stubGlobal('fetch', fetchMock);

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1', { knownRevision: '"window-1"' });

        const messagesCall = fetchMock.mock.calls.find(([url]) => String(url).includes('/messages'));
        expect(messagesCall).toBeTruthy();
        expect(new Headers((messagesCall![1] as RequestInit).headers).get('If-None-Match')).toBe('"window-1"');
        expect(result.unchanged).toBeUndefined();
        expect(result.revision).toBe('"window-1"');
    });

    it('asks about no revision for an older page', async () => {
        const fetchMock = vi.fn().mockResolvedValue({
            ok: true,
            status: 200,
            json: async () => messages,
            headers: { get: (name: string) => name.toLowerCase() === 'etag' ? '"page-2"' : null },
        });
        vi.stubGlobal('fetch', fetchMock);

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1', { before: 'cursor-1', knownRevision: '"window-1"' });

        const messagesCall = fetchMock.mock.calls.find(([url]) => String(url).includes('/messages'));
        expect(new Headers((messagesCall![1] as RequestInit).headers).get('If-None-Match')).toBeNull();
        expect(result.revision).toBeUndefined();
    });

    it('treats a direct 304 as the current window without parsing a body', async () => {
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue({
            ok: false,
            status: 304,
            json: async () => { throw new Error('a 304 has no body'); },
            headers: { get: (name: string) => name.toLowerCase() === 'etag' ? '"window-1"' : null },
        }));

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1', { knownRevision: '"window-1"' });

        expect(result).toMatchObject({ unchanged: true, revision: '"window-1"', messages: [] });
    });

    it('never offers a cached fallback as a live revision', async () => {
        const storage = await import('$lib/storage');
        await storage.setBoardCache(storage.messagesCacheKey('p1', 't1'), {
            messages, hasMore: false, before: '', revision: '"stale"',
        });
        mockRejectedFetch();

        const { getTaskMessages } = await import('$lib/api/tasks');
        const result = await getTaskMessages('p1', 't1');

        expect(result.messages).toEqual(messages);
        expect(result.revision).toBeUndefined();
        expect(result.unchanged).toBeUndefined();
    });
});

describe('offline diff cache', () => {
    it('caches the current diff on success', async () => {
        const storage = await import('$lib/storage');
        mockResolvedFetch(diff);

        const { getTaskDiff } = await import('$lib/api/git');
        const result = await getTaskDiff('p1', 't1');

        expect(result).toEqual(diff);
        const cached = await storage.getBoardCache(storage.diffCacheKey('p1', 't1'));
        expect(cached).toEqual(diff);
    });

    it('does NOT fall back to cache for a ref comparison (a checkpoint diff)', async () => {
        const storage = await import('$lib/storage');
        mockRejectedFetch();
        await storage.setBoardCache(storage.diffCacheKey('p1', 't1'), diff);

        const { getTaskDiff } = await import('$lib/api/git');
        // A snapshot comparison must reject even though a current-diff cache exists: the cached body
        // describes the working tree, which is a different pair of trees.
        await expect(getTaskDiff('p1', 't1', { headRef: 'sha-snap' })).rejects.toBeTruthy();
    });
});

describe('done-task diff cache (immutable head-ref diff)', () => {
    it('serves the cached done diff without any network call', async () => {
        const storage = await import('$lib/storage');
        const { isFromCache } = await import('$lib/api/cache');
        mockRejectedFetch();
        const fetchMock = vi.mocked(fetch);
        await storage.setBoardCache(storage.doneDiffCacheKey('p1', 't1', 'sha-tip'), diff);

        const { getTaskDiff } = await import('$lib/api/git');
        const result = await getTaskDiff('p1', 't1', { headRef: 'sha-tip' });

        expect(result).toMatchObject(diff);
        expect(isFromCache(result)).toBe(true);
        expect(fetchMock).not.toHaveBeenCalled();
    });

    it('persists the done diff after a successful fetch', async () => {
        const storage = await import('$lib/storage');
        mockResolvedFetch(diff);

        const { getTaskDiff } = await import('$lib/api/git');
        const result = await getTaskDiff('p1', 't1', { headRef: 'sha-tip' });

        expect(result).toEqual(diff);
        const cached = await storage.getBoardCache(storage.doneDiffCacheKey('p1', 't1', 'sha-tip'));
        expect(cached).toEqual(diff);
    });

    it('does NOT use the done cache for checkpoint, custom-base, or full requests', async () => {
        const storage = await import('$lib/storage');
        mockRejectedFetch();
        await storage.setBoardCache(storage.doneDiffCacheKey('p1', 't1', 'sha-tip'), diff);

        const { getTaskDiff } = await import('$lib/api/git');
        // Each of these bypasses the done cache, so a network failure rejects
        // even though the done cache exists.
        await expect(getTaskDiff('p1', 't1', { headRef: 'sha-tip', full: true })).rejects.toBeTruthy();
        await expect(getTaskDiff('p1', 't1', { headRef: 'sha-tip', baseRef: 'sha-base' })).rejects.toBeTruthy();
        // A checkpoint's head is not the tip, so the pinned done body does not answer for it.
        await expect(getTaskDiff('p1', 't1', { headRef: 'sha-snap' })).rejects.toBeTruthy();
    });
});

describe('diff panel load through DiffCache (the caller that owns the cache)', () => {
    const parsedDoneDiff = {
        diff: 'diff --git a/a.ts b/a.ts\n+one',
        parsed_files: [{ path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'one' }], added: 1, removed: 0 }],
        untracked: [],
        short_stat: '1 file changed',
    };

    /** A DiffCache wired to the real api function, so the cache gates are the ones under test. */
    async function newPanelCache() {
        const { getTaskDiff } = await import('$lib/api/git');
        const { DiffCache } = await import('$lib/services/diff-cache.svelte');
        return new DiffCache(
            {
                getTaskDiff,
                getDiffFile: async () => ({ rows: [] }),
                stageTaskPaths: async (_p: string, _t: string, paths: string[]) => ({ status: 'ok', action: 'staged', applied: paths, failed: [] }),
                enrichRows: rows => rows as never,
            },
            () => 'p1',
            () => 't1',
        );
    }

    it('persists the done diff loadDiff fetched and serves the next load with no network', async () => {
        const storage = await import('$lib/storage');
        mockResolvedFetch(parsedDoneDiff);
        const fetchMock = vi.mocked(fetch);

        const cache = await newPanelCache();
        await cache.loadDiff(() => {}, { headRef: 'sha-tip' });
        expect(Object.keys(cache.state.files)).toEqual(['a.ts']);
        const cached = await storage.getBoardCache(storage.doneDiffCacheKey('p1', 't1', 'sha-tip'));
        expect(cached).toMatchObject(parsedDoneDiff);

        fetchMock.mockClear();
        const reopened = await newPanelCache();
        await reopened.loadDiff(() => {}, { headRef: 'sha-tip' });
        expect(fetchMock).not.toHaveBeenCalled();
        expect(Object.keys(reopened.state.files)).toEqual(['a.ts']);
    });

    it('does not let a stored body without parsed files answer a parsed request', async () => {
        const storage = await import('$lib/storage');
        // A stored body from before parsed_files: patch text only.
        await storage.setBoardCache(
            storage.doneDiffCacheKey('p1', 't1', 'sha-tip'),
            { diff: parsedDoneDiff.diff, untracked: [], short_stat: '1 file changed' },
        );
        mockResolvedFetch(parsedDoneDiff);

        const cache = await newPanelCache();
        await cache.loadDiff(() => {}, { headRef: 'sha-tip' });
        expect(vi.mocked(fetch)).toHaveBeenCalled();
        expect(Object.keys(cache.state.files)).toEqual(['a.ts']);
    });

    it('caches the current worktree diff even though the panel asks for the parsed view', async () => {
        const storage = await import('$lib/storage');
        const manifest = { files: { 'a.ts': { hash: 'h1', type: 'tracked', added: 1, removed: 0 } }, untracked: [], short_stat: '1 file changed' };
        mockResolvedFetch(manifest);

        const cache = await newPanelCache();
        await cache.loadDiff(() => {});
        const cached = await storage.getBoardCache(storage.diffCacheKey('p1', 't1'));
        expect(cached).toMatchObject(manifest);
    });
});

describe('a diff cache hit is for a disconnected read only', () => {
    function mockAbortedFetch() {
        vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new DOMException('The user aborted a request.', 'AbortError')));
    }

    it('lets an aborted current-diff request fail rather than render the cached worktree diff', async () => {
        const storage = await import('$lib/storage');
        await storage.setBoardCache(storage.diffCacheKey('p1', 't1'), diff);
        mockAbortedFetch();

        const { getTaskDiff } = await import('$lib/api/git');
        await expect(getTaskDiff('p1', 't1', { parsed: true })).rejects.toBeTruthy();
    });

    it('still serves the cached current diff when the server cannot be reached at all', async () => {
        const storage = await import('$lib/storage');
        const { isFromCache } = await import('$lib/api/cache');
        await storage.setBoardCache(storage.diffCacheKey('p1', 't1'), diff);
        mockRejectedFetch();

        // The panel asks for the parsed view on every load, and cacheability is the ref shape, never that
        // flag — a worktree diff the server never answered is still the worktree diff.
        const { getTaskDiff } = await import('$lib/api/git');
        const result = await getTaskDiff('p1', 't1', { parsed: true });
        expect(result).toMatchObject(diff);
        expect(isFromCache(result)).toBe(true);
    });

    it('serves the stored done diff on an abort, because a pinned diff cannot have changed', async () => {
        const storage = await import('$lib/storage');
        const { isFromCache } = await import('$lib/api/cache');
        await storage.setBoardCache(storage.doneDiffCacheKey('p1', 't1', 'sha-tip'), parsedDoneDiffBody);
        mockAbortedFetch();

        const { getTaskDiff } = await import('$lib/api/git');
        const result = await getTaskDiff('p1', 't1', { headRef: 'sha-tip', parsed: true });
        expect(result).toMatchObject(parsedDoneDiffBody);
        expect(isFromCache(result)).toBe(true);
    });
});

const parsedDoneDiffBody = {
    diff: 'diff --git a/a.ts b/a.ts\n+one',
    parsed_files: [{ path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'one' }], added: 1, removed: 0 }],
    untracked: [],
    short_stat: '1 file changed',
};

// The mirror is what an open draws when it has no read, and a read only ever widens it — so a row the
// server deleted has to leave the mirror with the delete.
describe('a deleted row and the conversation mirror', () => {
    const noteRow = {
        id: 'note-1', task_id: 't1', thread_id: '', role: 'system', kind: 'memory_resumed', severity: 'info',
        content: 'Memory freed up, so the task resumed automatically', created_at: '2026-01-01T00:00:00Z',
    };

    async function seedMirror(storage: typeof import('$lib/storage'), rows: Array<{ id: string }>) {
        await storage.setBoardCache(storage.messagesCacheKey('p1', 't1'), { messages: rows, hasMore: false, before: '' });
    }

    async function mirroredIds(storage: typeof import('$lib/storage')) {
        const cached = await storage.getBoardCache<any>(storage.messagesCacheKey('p1', 't1'));
        return (cached?.messages ?? []).map((m: any) => m.id);
    }

    it('takes a dismissed row out of the mirror, so the read that follows has nothing to write back', async () => {
        const storage = await import('$lib/storage');
        await seedMirror(storage, [noteRow, ...messages]);
        mockResolvedFetch({}, windowHeaders);

        const { deleteTaskMessage } = await import('$lib/api/tasks');
        await deleteTaskMessage('p1', 't1', 'note-1');
        expect(await mirroredIds(storage)).toEqual(['m1', 'm2']);

        // The widening merge is what makes a leftover permanent: it prepends every row the fresh window lacks.
        mockResolvedFetch(messages, windowHeaders);
        const { getTaskMessages } = await import('$lib/api/tasks');
        await getTaskMessages('p1', 't1');
        await vi.waitFor(async () => {
            expect(await mirroredIds(storage)).toEqual(['m1', 'm2']);
        });
    });

    it("takes the dismissed row's full copy with the row", async () => {
        const storage = await import('$lib/storage');
        await seedMirror(storage, [noteRow, ...messages]);
        const fullKey = storage.messageFullCacheKey('p1', 't1', 'note-1');
        await storage.setBoardCache(fullKey, { ...noteRow, reasoning_content: 'held back from the window' });

        const { deleteTaskMessage } = await import('$lib/api/tasks');
        await deleteTaskMessage('p1', 't1', 'note-1');

        expect(await storage.getBoardCache(fullKey)).toBeNull();
    });

    it('cuts the mirrored tail when a message and the turns after it go', async () => {
        const storage = await import('$lib/storage');
        await seedMirror(storage, [noteRow, ...messages]);
        mockResolvedFetch({}, windowHeaders);

        const { deleteTaskMessagesAfter } = await import('$lib/api/tasks');
        await deleteTaskMessagesAfter('p1', 't1', 'm1');

        expect(await mirroredIds(storage)).toEqual(['note-1']);
    });

    it('keeps no mirror when it cannot tell which side of the cut its rows sit on', async () => {
        // The named row is absent, so the rows held are either all below the cut or none of them are.
        const storage = await import('$lib/storage');
        await seedMirror(storage, messages);
        mockResolvedFetch({}, windowHeaders);

        const { deleteTaskMessagesAfter } = await import('$lib/api/tasks');
        await deleteTaskMessagesAfter('p1', 't1', 'long-gone');

        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 't1'))).toBeNull();
    });

    it('replays a queued dismissal into the mirror when the server takes it', async () => {
        const storage = await import('$lib/storage');
        await seedMirror(storage, [noteRow, ...messages]);
        const { enqueueAction, flushQueueNow } = await import('$lib/api/queue');
        await enqueueAction({ type: 'deleteTaskMessage', params: { projectId: 'p1', taskId: 't1', messageId: 'note-1' } });
        mockResolvedFetch({}, windowHeaders);

        await flushQueueNow();

        expect(await mirroredIds(storage)).toEqual(['m1', 'm2']);
    });
});
