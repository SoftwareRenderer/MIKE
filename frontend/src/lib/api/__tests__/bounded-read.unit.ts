/**
 * `apiFetchWithin` bounds the reads a screen reconciles with. A refresh guard, a digest cache and a
 * reconciliation are each cleared after the `await`, so a read that neither answers nor fails leaves them set
 * and the page never asks again. `fetch-failure.unit.ts → does not abort a request on its own clock` keeps
 * `apiFetch` itself open-ended.
 *
 * The helpers are imported dynamically after `resetModules`, so the module under test is the one the
 * reachability seam was registered on and the one whose error classes are compared.
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { isTransientError } from '../queue';
import { installFakeIndexedDB } from '../../__tests__/fake-indexeddb';
import { RECOVERY_READ_TIMEOUT_MS } from '$lib/constants';

/** Only `setTimeout` is faked: the bound is one timer, and the IndexedDB double schedules on microtasks. */
function fakeTheBound() {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
}

describe('apiFetchWithin', () => {
    let reachabilityReports: boolean[];
    let restoreIndexedDB: (() => void) | undefined;

    beforeEach(() => {
        vi.resetModules();
        reachabilityReports = [];
        fakeTheBound();
    });

    afterEach(() => {
        vi.useRealTimers();
        vi.unstubAllGlobals();
        restoreIndexedDB?.();
    });

    /** The helpers module, with this test's recorder wired to its reachability seam. */
    async function helpersInPlay() {
        const helpers = await import('../helpers');
        helpers.registerSetHttpReachable((reachable: boolean) => reachabilityReports.push(reachable));
        return helpers;
    }

    /** A fetch whose answer never comes. A browser ends such a request through its signal, and nothing else
     *  settles it. */
    function neverAnsweringFetch() {
        const signals: (AbortSignal | undefined)[] = [];
        vi.stubGlobal('fetch', vi.fn((_url: any, init: any) => {
            signals.push(init?.signal);
            return new Promise<Response>((_resolve, reject) => {
                init?.signal?.addEventListener('abort', () => {
                    reject(Object.assign(new Error('The user aborted a request.'), { name: 'AbortError' }));
                });
            });
        }));
        return signals;
    }

    it('ends a read that never answers, and calls it no answer rather than a cancellation', async () => {
        const helpers = await helpersInPlay();
        const signals = neverAnsweringFetch();

        // The handlers are attached before the bound fires. A rejection with nothing attached to it yet is
        // reported as this test's own unhandled error.
        const read = helpers.apiFetchWithin(1000, '/api/projects/p1/board').then(() => null).catch((e) => e);
        await vi.advanceTimersByTimeAsync(1000);
        const err = await read;

        expect(err).toBeInstanceOf(helpers.ConnectionFailure);
        expect(helpers.isAborted(err)).toBe(false);
        // The classification the offline queue reads: a read that did not answer is a reason to hold writes.
        expect(isTransientError(err)).toBe(true);
        expect(reachabilityReports).toEqual([false]);
        // The request was ended, not abandoned: nothing is left waiting on the socket.
        expect(signals[0]?.aborted).toBe(true);
    });

    it('keeps a caller that cancels a cancellation, and reports no outage', async () => {
        const helpers = await helpersInPlay();
        neverAnsweringFetch();
        const controller = new AbortController();

        const read = helpers.apiFetchWithin(60_000, '/api/projects/p1/tasks/t1', { signal: controller.signal })
            .then(() => null).catch((e) => e);
        await Promise.resolve();
        controller.abort();
        const err = await read;

        expect(err).toBeInstanceOf(helpers.RequestAborted);
        expect(helpers.isAborted(err)).toBe(true);
        expect(reachabilityReports).toEqual([]);
    });

    it('leaves a read that answered alone when its bound expires', async () => {
        const helpers = await helpersInPlay();
        vi.stubGlobal('fetch', vi.fn(async () => ({
            ok: true, status: 200, headers: new Headers(), json: async () => ({ ok: true }),
        })));

        const res = await helpers.apiFetchWithin(1000, '/api/config');
        expect(res.status).toBe(200);
        expect(reachabilityReports).toEqual([true]);

        // The expired timer answers nothing. The read finished long before it, and nothing rejects after.
        await vi.advanceTimersByTimeAsync(60_000);
        expect(reachabilityReports).toEqual([true]);
    });

    it('reads a timed-out board as the failed read it is, so the mirror paints', async () => {
        restoreIndexedDB = installFakeIndexedDB();
        const storage = await import('$lib/storage');
        const { isFromCache } = await import('$lib/api/cache');
        await storage.setBoardCache(storage.boardCacheKey('p1'), { tasks: [{ id: 't1', title: 'mirrored' }] });
        neverAnsweringFetch();

        const { getBoard } = await import('$lib/api/projects');
        const { getOfflineStatus } = await import('$lib/api/queue');
        const read = getBoard('p1');
        await vi.advanceTimersByTimeAsync(RECOVERY_READ_TIMEOUT_MS);
        const board = await read;

        expect(isFromCache(board)).toBe(true);
        expect((board as { tasks: { title: string }[] }).tasks[0].title).toBe('mirrored');
        // A board that cannot be had ends rather than hangs. The queue learns to hold writes, which is what
        // a read that never answered means.
        expect(getOfflineStatus()).toBe(true);
    });
});
