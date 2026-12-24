import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { createFakeIndexedDB, installFakeIndexedDB, type FakeIDBFactory } from '../../__tests__/fake-indexeddb';

let restore: (() => void) | undefined;
let fake: FakeIDBFactory;

beforeEach(async () => {
    vi.resetModules();
    fake = createFakeIndexedDB();
    restore = installFakeIndexedDB(fake);
    const { setCsrfToken } = await import('$lib/api/helpers');
    setCsrfToken('csrf-under-test');
});

afterEach(async () => {
    const queue = await import('$lib/api/queue');
    queue.clearQueue();
    queue.setOfflineStatus(false);
    restore?.();
    vi.unstubAllGlobals();
});

function response(body: unknown, status = 200) {
    return {
        ok: status >= 200 && status < 300,
        status,
        headers: new Headers(),
        json: async () => body,
    } as Response;
}

async function seedQueue(
    uploadStatus = 200,
    transientUploadFailures = 0,
    options: { initialFinalization?: boolean; finalizationFromAnotherWindow?: boolean } = {},
) {
    const storage = await import('$lib/storage');
    const queue = await import('$lib/api/queue');
    const file = new File([new Uint8Array([1, 2, 3])], 'bundle.zip', { type: 'application/zip' });
    await storage.savePendingCreateFiles('client-1', [{ id: 'file-1', name: file.name, file }]);
    queue.setOfflineStatus(true);
    await queue.enqueueAction({
        type: 'createTask',
        params: {
            projectId: 'p1',
            taskData: { id: 'client-1', prompt: 'do the work', title: 'do the work' },
            clientToken: 'client-1',
        },
    });
    const finalizationParams = {
        projectId: 'p1',
        taskId: 'client-1',
        clientTaskId: 'client-1',
        finalizationId: 'final-1',
        prompt: 'do the work',
        attachments: [],
        startWhenCreated: true,
    };
    if (options.initialFinalization !== false) {
        await queue.enqueueAction({ type: 'finalizeCreateTask', params: finalizationParams });
    }

    const requests: Array<{ url: string; method: string; body?: any }> = [];
    let transientFailuresLeft = transientUploadFailures;
    vi.stubGlobal('fetch', vi.fn(async (url: unknown, init?: RequestInit) => {
        const href = String(url);
        const method = init?.method ?? 'GET';
        requests.push({ url: href, method, body: init?.body });
        if (href.endsWith('/api/projects/p1/tasks') && method === 'POST') {
            if (options.finalizationFromAnotherWindow) {
                // Simulate another window writing the shared record.
                await storage.updateQueue(held => [...held, {
                    id: 'finalization-from-another-window',
                    type: 'finalizeCreateTask',
                    params: finalizationParams,
                    timestamp: Date.now(),
                }]);
            }
            return response({ id: 'real-1', project_id: 'p1', prompt: 'do the work', status: 'backlog' }, 201);
        }
        if (href.endsWith('/api/projects/p1/tasks/real-1/init')) return response({ id: 'real-1' });
        if (href.endsWith('/api/projects/p1/tasks/real-1/uploads')) {
            if (transientFailuresLeft > 0) {
                transientFailuresLeft--;
                throw Object.assign(new Error('Failed to fetch'), { name: 'TypeError' });
            }
            return uploadStatus === 200
                ? response({ path: '/work/.mike-uploads/hash.zip' }, 201)
                : response({ error: 'refused' }, uploadStatus);
        }
        if (href.includes('/api/projects/p1/tasks/real-1/messages?')) {
            return response([{ id: 'm1', task_id: 'real-1', role: 'user', content: 'do the work' }]);
        }
        if (href.endsWith('/api/projects/p1/tasks/real-1/messages/m1') && method === 'PATCH') {
            return response({ status: 'ok' });
        }
        if (href.endsWith('/api/projects/p1/tasks/real-1/start')) {
            return response({ id: 'real-1', status: 'in_progress' });
        }
        if (href.endsWith('/api/projects/p1/tasks/real-1') && method === 'GET') {
            return response({ id: 'real-1', project_id: 'p1', status: 'backlog', execution_state: 'idle' });
        }
        if (href.endsWith('/api/projects/p1/tasks/real-1') && method === 'PUT') {
            return response({ id: 'real-1', ...JSON.parse(String(init?.body)) });
        }
        throw new Error(`unexpected request: ${method} ${href}`);
    }));
    return { storage, queue, requests };
}

describe('queued create-task file finalization', () => {
    it('replays create → initialize → upload → prompt update → start with the resolved id', async () => {
        const { storage, queue, requests } = await seedQueue();
        queue.setOfflineStatus(false);
        await queue.flushQueueNow();
        await queue.waitForFlush();

        expect(requests.map(r => `${r.method} ${r.url}`)).toEqual([
            'POST /api/projects/p1/tasks',
            'POST /api/projects/p1/tasks/real-1/init',
            'POST /api/projects/p1/tasks/real-1/uploads',
            'GET /api/projects/p1/tasks/real-1/messages?head=1&limit=25',
            'PUT /api/projects/p1/tasks/real-1',
            'PATCH /api/projects/p1/tasks/real-1/messages/m1',
            'GET /api/projects/p1/tasks/real-1',
            'POST /api/projects/p1/tasks/real-1/start',
        ]);
        const upload = requests.find(r => r.url.endsWith('/uploads'));
        expect((upload!.body as FormData).get('upload_id')).toBe('final-1:file-1');
        const patch = requests.find(r => r.method === 'PATCH');
        expect(JSON.parse(String(patch?.body)).content).toBe(
            'do the work\n\nUploaded bundle.zip to /work/.mike-uploads/hash.zip',
        );
        expect(await storage.loadQueue()).toEqual([]);
        expect(await storage.loadPendingCreateFiles('client-1')).toEqual([]);
    });

    it('keeps the real task id when a transient finalization failure is retried', async () => {
        const { storage, queue, requests } = await seedQueue(200, 1);
        queue.setOfflineStatus(false);
        await queue.flushQueueNow();
        await queue.waitForFlush();

        const held = await storage.loadQueue();
        expect(held).toHaveLength(1);
        expect(held[0].params.taskId).toBe('real-1');
        expect((await storage.loadPendingCreateFileBatch('client-1'))?.taskId).toBe('real-1');

        // Simulate a new page after an answered read.
        const { apiFetch } = await import('$lib/api/helpers');
        await apiFetch('/api/projects/p1/tasks/real-1/messages?head=1&limit=25');
        await queue.adoptQueue();
        await queue.flushQueueNow();
        await queue.waitForFlush();

        expect(requests.filter(r => r.url.includes('/client-1'))).toEqual([]);
        expect(await storage.loadQueue()).toEqual([]);
        expect(await storage.loadPendingCreateFiles('client-1')).toEqual([]);
        expect(requests.filter(r => r.url.endsWith('/uploads'))).toHaveLength(2);
    });

    it('does not start when finalization is permanently refused and keeps the files for retry', async () => {
        const { storage, queue, requests } = await seedQueue(400);
        queue.setOfflineStatus(false);
        await queue.flushQueueNow();
        await queue.waitForFlush();

        expect(requests.some(r => r.url.endsWith('/start'))).toBe(false);
        expect(queue.getDroppedActions().map(a => a.type)).toEqual(['finalizeCreateTask']);
        expect(await storage.loadPendingCreateFiles('client-1')).toHaveLength(1);
    });

    it('links a finalization added to the shared record while create is in flight', async () => {
        const { storage, queue, requests } = await seedQueue(200, 0, {
            initialFinalization: false,
            finalizationFromAnotherWindow: true,
        });
        queue.setOfflineStatus(false);
        await queue.flushQueueNow();
        await queue.waitForFlush();

        expect(requests.filter(r => r.url.includes('/client-1'))).toEqual([]);
        expect(requests.some(r => r.url.endsWith('/real-1/start'))).toBe(true);
        expect(await storage.loadQueue()).toEqual([]);
        expect(await storage.loadPendingCreateFiles('client-1')).toEqual([]);
    });
});
