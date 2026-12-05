/**
 * `services/task-sync.ts` keeps one digest request per task in flight, so every view that comes back shares
 * it. The entry is dropped only after the answer lands, so a digest that never answered would be handed to
 * every later view of that task for the life of the page.
 * `docs/reconnection.md → Which reads are bounded, and which are not`.
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { RECOVERY_READ_TIMEOUT_MS } from '$lib/constants';

const digest = {
    status: 'in_progress',
    execution_state: 'running',
    summarizing: false,
    has_merge_conflict: false,
    updated_at: '2026-01-01T00:00:00Z',
    conversation: { epoch: 'e1', revision: 3, messages: 3 },
    diff: { known: false },
};

describe('fetchTaskSync', () => {
    beforeEach(() => {
        vi.resetModules();
        vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    });

    afterEach(() => {
        vi.useRealTimers();
        vi.unstubAllGlobals();
    });

    it('asks the server once while a digest for that task is in flight', async () => {
        const fetchMock = vi.fn(async () => ({
            ok: true, status: 200, headers: new Headers(), json: async () => digest,
        })) as unknown as typeof fetch;
        vi.stubGlobal('fetch', fetchMock);
        const { fetchTaskSync } = await import('$lib/services/task-sync');

        const both = await Promise.all([fetchTaskSync('p1', 't1'), fetchTaskSync('p1', 't1')]);

        expect(fetchMock).toHaveBeenCalledTimes(1);
        expect(both[0]).toEqual(digest);
        expect(both[1]).toEqual(digest);
    });

    it('asks again after a digest never answered, so a hung read is not this task\'s answer forever', async () => {
        let asks = 0;
        vi.stubGlobal('fetch', vi.fn(async (_url: any, init: any) => {
            asks++;
            if (asks === 1) {
                // A browser settles a request only through its signal. Without the bound, this promise and
                // the entry holding it are forever.
                return new Promise<Response>((_resolve, reject) => {
                    init?.signal?.addEventListener('abort', () => {
                        reject(Object.assign(new Error('The user aborted a request.'), { name: 'AbortError' }));
                    });
                });
            }
            return { ok: true, status: 200, headers: new Headers(), json: async () => digest };
        }) as unknown as typeof fetch);
        const { fetchTaskSync } = await import('$lib/services/task-sync');

        const first = fetchTaskSync('p1', 't1');
        await vi.advanceTimersByTimeAsync(RECOVERY_READ_TIMEOUT_MS);
        // "Could not ask" is the answer for a digest that did not come. Nothing else asked for it.
        expect(await first).toBeNull();

        // A screen that arrives afterwards is not handed the hung promise.
        expect(await fetchTaskSync('p1', 't1')).toEqual(digest);
    });

    it('answers null when the digest is refused, so a screen falls back rather than guessing', async () => {
        vi.stubGlobal('fetch', vi.fn(async () => ({
            ok: false, status: 404, headers: new Headers(), json: async () => ({ error: 'no such task' }),
        })) as unknown as typeof fetch);
        const { fetchTaskSync } = await import('$lib/services/task-sync');

        expect(await fetchTaskSync('p1', 'gone')).toBeNull();
    });
});
