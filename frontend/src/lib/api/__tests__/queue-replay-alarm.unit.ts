/**
 * A queue whose own send failed waits out its pace and tries again, on its own clock. The failed send raises
 * `httpUnreachable`, and only an answered request clears it. A retry that waits for such a request waits on
 * unrelated traffic: an idle tab would retry nothing while the server answered.
 * `docs/reconnection.md → The Offline Queue`.
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { installFakeIndexedDB } from '../../__tests__/fake-indexeddb';
import { QUEUE_RETRY_BASE_DELAY_MS } from '$lib/constants';

const SEND = { projectId: 'p1', taskId: 't1', content: 'the message', modelName: 'm', serverUrl: 'u' };

function wait(ms: number): Promise<void> {
    return new Promise((resolve) => setTimeout(resolve, ms));
}

/** Fails the queued send the first `failures` times it goes out. Every request is recorded, so a test that
 *  claims nothing else happened in the tab measures that instead of assuming it. */
function sendThatFails(sends: string[], failures: number) {
    return vi.fn(async (url: unknown, init?: RequestInit) => {
        const href = String(url);
        sends.push(`${init?.method ?? 'GET'} ${href}`);
        const sendsSoFar = sends.filter((s) => s.endsWith('/send')).length;
        if (href.endsWith('/send') && sendsSoFar <= failures) {
            throw Object.assign(new Error('Failed to fetch'), { name: 'TypeError' });
        }
        return { ok: true, status: 200, headers: new Headers(), json: async () => ({ id: 'm1' }) };
    }) as unknown as typeof fetch;
}

describe('the offline queue retries its own failed send', () => {
    let restoreIndexedDB: (() => void) | undefined;

    beforeEach(async () => {
        vi.resetModules();
        restoreIndexedDB = installFakeIndexedDB();
        const { setCsrfToken } = await import('$lib/api/helpers');
        setCsrfToken('csrf-under-test');
    });

    afterEach(() => restoreIndexedDB?.());

    it('sends it again with no other request in the tab', async () => {
        const { sendTaskMessage } = await import('$lib/api/tasks');
        const { setOfflineStatus, waitForFlush, getQueuedTaskIds, getOfflineStatus } = await import('$lib/api/queue');
        const sends: string[] = [];
        vi.stubGlobal('fetch', sendThatFails(sends, 1));

        setOfflineStatus(true);
        await sendTaskMessage(SEND);
        setOfflineStatus(false);              // the queue goes out, and its own send fails
        await waitForFlush();

        expect(sends).toEqual(['POST /api/projects/p1/tasks/t1/send']);
        expect(getQueuedTaskIds().has('t1')).toBe(true);
        // The failed send is itself a reason to hold. Nothing has answered since to lift it.
        expect(getOfflineStatus()).toBe(true);

        // Nothing else happens in this tab: no read, no click, no socket edge. The pace alone brings the
        // write back.
        await wait(QUEUE_RETRY_BASE_DELAY_MS + 300);
        await waitForFlush();

        expect(sends).toHaveLength(2);
        expect(getQueuedTaskIds().has('t1')).toBe(false);
        // The attempt that landed also answered. An answered request is what clears the HTTP reason.
        expect(getOfflineStatus()).toBe(false);
    });

    it('keeps waiting while the socket itself is down', async () => {
        const { sendTaskMessage } = await import('$lib/api/tasks');
        const { setOfflineStatus, waitForFlush, getQueuedTaskIds } = await import('$lib/api/queue');
        const sends: string[] = [];
        vi.stubGlobal('fetch', sendThatFails(sends, 1));

        setOfflineStatus(true);
        await sendTaskMessage(SEND);
        setOfflineStatus(false);
        await waitForFlush();
        expect(sends).toHaveLength(1);

        setOfflineStatus(true);               // The socket went away while the pace ran.
        await wait(QUEUE_RETRY_BASE_DELAY_MS + 300);

        // The socket's reason is the socket's to release. An attempt would answer nothing.
        expect(sends).toHaveLength(1);
        expect(getQueuedTaskIds().has('t1')).toBe(true);
    });

    it('paces the attempts apart, doubling, and starts at the base again once the queue drains', async () => {
        const { sendTaskMessage } = await import('$lib/api/tasks');
        const { setOfflineStatus, waitForFlush, getQueuedTaskIds } = await import('$lib/api/queue');
        const sends: string[] = [];
        vi.stubGlobal('fetch', sendThatFails(sends, 2));

        setOfflineStatus(true);
        await sendTaskMessage(SEND);
        setOfflineStatus(false);
        await waitForFlush();
        expect(sends).toHaveLength(1);

        // The first pace elapsed and the second attempt failed inside it, so the next is two paces away.
        await wait(QUEUE_RETRY_BASE_DELAY_MS + 300);
        await waitForFlush();
        expect(sends).toHaveLength(2);

        await wait(QUEUE_RETRY_BASE_DELAY_MS + 300);
        await waitForFlush();
        // Still inside the doubled pace. The alarm does not fire twice in one pace.
        expect(sends).toHaveLength(2);

        await wait(QUEUE_RETRY_BASE_DELAY_MS);
        await waitForFlush();
        expect(sends).toHaveLength(3);
        expect(getQueuedTaskIds().has('t1')).toBe(false);
    });
});
