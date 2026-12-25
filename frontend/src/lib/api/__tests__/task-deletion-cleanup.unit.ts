import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { installFakeIndexedDB } from '../../__tests__/fake-indexeddb';

let restoreIndexedDB: (() => void) | undefined;

beforeEach(async () => {
    vi.resetModules();
    restoreIndexedDB = installFakeIndexedDB();
    const { setCsrfToken } = await import('$lib/api/helpers');
    setCsrfToken('csrf-under-test');
    const queue = await import('$lib/api/queue');
    queue.clearQueue();
    queue.setOfflineStatus(false);
});

afterEach(async () => {
    const queue = await import('$lib/api/queue');
    queue.clearQueue();
    queue.setOfflineStatus(false);
    restoreIndexedDB?.();
    vi.unstubAllGlobals();
});

function response(status = 200) {
    return {
        ok: status >= 200 && status < 300,
        status,
        headers: new Headers(),
        json: async () => status >= 200 && status < 300 ? {} : { error: 'refused' },
    } as Response;
}

describe('task_deleted owns persisted deletion cleanup', () => {
    it('leaves cleanup to the deletion service after an HTTP confirmation', async () => {
        const storage = await import('$lib/storage');
        const { deleteTask } = await import('$lib/api/tasks');
        const { cleanupDeletedTask } = await import('$lib/services/task-deletion');
        await storage.setDraftText('t1', 'draft');
        vi.stubGlobal('fetch', vi.fn(async () => response()));

        await deleteTask('p1', 't1');

        expect(await storage.getDraftText('t1')).toBe('draft');

        await cleanupDeletedTask('p1', 't1');

        expect(await storage.getDraftText('t1')).toBeNull();
    });

    it('does not treat a queued replay confirmation as a second cleanup path', async () => {
        const storage = await import('$lib/storage');
        const queue = await import('$lib/api/queue');
        const { deleteTask } = await import('$lib/api/tasks');
        const { cleanupDeletedTask } = await import('$lib/services/task-deletion');
        await storage.setDraftText('t1', 'draft');
        queue.setOfflineStatus(true);

        await deleteTask('p1', 't1');

        expect(await storage.getDraftText('t1')).toBe('draft');
        expect(await storage.loadQueue()).toHaveLength(1);

        vi.stubGlobal('fetch', vi.fn(async () => response()));
        queue.setOfflineStatus(false);
        await queue.flushQueueNow();
        await queue.waitForFlush();

        expect(await storage.getDraftText('t1')).toBe('draft');
        expect(await storage.loadQueue()).toEqual([]);

        await cleanupDeletedTask('p1', 't1');

        expect(await storage.getDraftText('t1')).toBeNull();
    });

    it('keeps the draft when the server refuses the delete', async () => {
        const storage = await import('$lib/storage');
        const { deleteTask } = await import('$lib/api/tasks');
        await storage.setDraftText('t1', 'draft');
        vi.stubGlobal('fetch', vi.fn(async () => response(400)));

        await expect(deleteTask('p1', 't1')).rejects.toThrow('refused');

        expect(await storage.getDraftText('t1')).toBe('draft');
        expect(await storage.loadQueue()).toEqual([]);
    });
});
