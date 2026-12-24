import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { createFakeIndexedDB, installFakeIndexedDB, type FakeIDBFactory } from '../../__tests__/fake-indexeddb';

const mocks = vi.hoisted(() => ({
    init: vi.fn(),
    upload: vi.fn(),
    head: vi.fn(),
    updateTask: vi.fn(),
    updateMessage: vi.fn(),
    start: vi.fn(),
    getTask: vi.fn(),
}));

vi.mock('$lib/api/raw/tasks', () => ({
    initTaskRaw: mocks.init,
    getTaskMessageHeadRaw: mocks.head,
    updateTaskRaw: mocks.updateTask,
    updateTaskMessageRaw: mocks.updateMessage,
    startTaskRaw: mocks.start,
    getTaskRaw: mocks.getTask,
}));
vi.mock('$lib/api/task-upload', () => ({ uploadTaskFile: mocks.upload }));

let restore: (() => void) | undefined;
let fake: FakeIDBFactory;

beforeEach(() => {
    vi.resetModules();
    fake = createFakeIndexedDB();
    restore = installFakeIndexedDB(fake);
    mocks.getTask.mockResolvedValue(answerTask());
});

afterEach(() => {
    restore?.();
    vi.clearAllMocks();
});

function params(overrides: Record<string, unknown> = {}) {
    return {
        projectId: 'p1',
        taskId: 'real-1',
        clientTaskId: 'client-1',
        finalizationId: 'final-1',
        prompt: 'do the work',
        attachments: [{ mimeType: 'image/png', data: 'aGVsbG8=' }],
        startWhenCreated: true,
        ...overrides,
    };
}

async function seed() {
    const storage = await import('$lib/storage');
    const file = new File([new Uint8Array([1, 2, 3])], 'bundle.zip', { type: 'application/zip' });
    await storage.savePendingCreateFiles('client-1', [{ id: 'file-1', name: file.name, file }]);
    return storage;
}

function answerTask(id = 'real-1') {
    return { id, project_id: 'p1', prompt: 'do the work', status: 'backlog' };
}

describe('finalizeCreateTask', () => {
    it('initializes, uploads with a stable id, updates both prompts, then starts', async () => {
        const storage = await seed();
        mocks.init.mockResolvedValue(answerTask());
        mocks.upload.mockResolvedValue('/work/.mike-uploads/hash.zip');
        mocks.head.mockResolvedValue([{ id: 'm1', role: 'user', content: 'do the work' }]);
        mocks.updateTask.mockImplementation(async (_p: string, _t: string, task: any) => ({ ...answerTask(), ...task }));
        mocks.updateMessage.mockResolvedValue(undefined);
        mocks.start.mockResolvedValue({ ...answerTask(), status: 'in_progress' });
        const { finalizeCreateTask } = await import('../create-task-files');

        const result = await finalizeCreateTask(params() as any);

        expect(mocks.init).toHaveBeenCalledWith('p1', 'real-1');
        expect(mocks.upload).toHaveBeenCalledWith('p1', 'real-1', expect.any(File), undefined, 'final-1:file-1');
        const content = 'do the work\n\nUploaded bundle.zip to /work/.mike-uploads/hash.zip';
        expect(mocks.updateTask).toHaveBeenCalledWith('p1', 'real-1', { prompt: content });
        expect(mocks.updateMessage).toHaveBeenCalledWith('p1', 'real-1', 'm1', content, params().attachments);
        expect(mocks.start).toHaveBeenCalledWith('p1', 'real-1');
        expect(result.status).toBe('in_progress');
        expect(await storage.loadPendingCreateFiles('client-1')).toEqual([]);
    });

    it('retains the files and does not start after a failed upload; retry reuses the identity', async () => {
        const storage = await seed();
        mocks.init.mockResolvedValue(answerTask());
        mocks.upload.mockRejectedValueOnce(Object.assign(new Error('offline'), { name: 'TypeError' }));
        mocks.head.mockResolvedValue([{ id: 'm1', role: 'user', content: 'do the work' }]);
        mocks.updateTask.mockImplementation(async (_p: string, _t: string, task: any) => ({ ...answerTask(), ...task }));
        mocks.updateMessage.mockResolvedValue(undefined);
        mocks.start.mockResolvedValue({ ...answerTask(), status: 'in_progress' });
        const { finalizeCreateTask } = await import('../create-task-files');

        await expect(finalizeCreateTask(params() as any)).rejects.toThrow('offline');
        expect(mocks.start).not.toHaveBeenCalled();
        expect(await storage.loadPendingCreateFiles('client-1')).toHaveLength(1);

        mocks.upload.mockResolvedValue('/work/.mike-uploads/hash.zip');
        await finalizeCreateTask(params() as any);
        expect(mocks.upload.mock.calls[0][4]).toBe('final-1:file-1');
        expect(mocks.upload.mock.calls[1][4]).toBe('final-1:file-1');
        const content = mocks.updateTask.mock.calls[0][2].prompt;
        expect(content.match(/Uploaded bundle\.zip/g)).toHaveLength(1);
    });

    it('treats an already running task as a completed start', async () => {
        const storage = await seed();
        mocks.init.mockResolvedValue(answerTask());
        mocks.upload.mockResolvedValue('/work/.mike-uploads/hash.zip');
        mocks.head.mockResolvedValue([{ id: 'm1', role: 'user', content: 'do the work' }]);
        mocks.updateTask.mockImplementation(async (_p: string, _t: string, task: any) => ({ ...answerTask(), ...task }));
        mocks.updateMessage.mockResolvedValue(undefined);
        mocks.getTask.mockResolvedValue({ ...answerTask(), status: 'in_progress', execution_state: 'running' });
        const { finalizeCreateTask } = await import('../create-task-files');

        const result = await finalizeCreateTask(params() as any);

        expect(mocks.start).not.toHaveBeenCalled();
        expect(result.execution_state).toBe('running');
        expect(await storage.loadPendingCreateFiles('client-1')).toEqual([]);
    });
});
