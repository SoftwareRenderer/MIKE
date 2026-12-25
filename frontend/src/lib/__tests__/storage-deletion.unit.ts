import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { installFakeIndexedDB } from './fake-indexeddb';

let restoreIndexedDB: (() => void) | undefined;

beforeEach(() => {
    vi.resetModules();
    restoreIndexedDB = installFakeIndexedDB();
});

afterEach(() => restoreIndexedDB?.());

describe('confirmed task deletion and project-scoped cleanup', () => {
    it('does not treat another project\'s records as stale', async () => {
        const storage = await import('$lib/storage');
        const actions = [
            { id: 'a1', type: 'sendTaskMessage', params: { projectId: 'p1', taskId: 'current-task', content: 'current' }, timestamp: 1 },
            { id: 'a2', type: 'sendTaskMessage', params: { projectId: 'p2', taskId: 'other-task', content: 'other' }, timestamp: 2 },
            { id: 'a3', type: 'updateTask', params: { projectId: 'p3', taskId: 'pending-project-task', taskData: { title: 'keep' } }, timestamp: 3 },
        ];
        await storage.setDraftText('current-task', 'current draft');
        await storage.setDraftText('other-task', 'other draft');
        await storage.saveDraftAttachments('other-task', [{ mimeType: 'text/plain', data: 'a2VycA==' }]);
        await storage.saveCollapsedTasks(new Set(['current-task', 'other-task']));
        await storage.updateQueue(() => actions);

        await storage.gc(undefined, new Set(['p1', 'p2']));

        expect(await storage.getDraftText('other-task')).toBe('other draft');
        expect(await storage.loadDraftAttachments('other-task')).toHaveLength(1);
        expect(await storage.loadCollapsedTasks()).toEqual(new Set(['current-task', 'other-task']));
        expect(await storage.loadQueue()).toEqual(actions);
    });

    it('leaves queued creates, their dependent writes, and pending files untouched', async () => {
        const storage = await import('$lib/storage');
        const file = new File(['pending'], 'pending.txt', { type: 'text/plain' });
        const actions = [
            {
                id: 'create', type: 'createTask',
                params: { projectId: 'p1', taskData: { id: 'client-1', title: 'pending' }, clientToken: 'client-1' },
                timestamp: 1,
            },
            {
                id: 'finalize', type: 'finalizeCreateTask',
                params: { projectId: 'p1', taskId: 'client-1', clientTaskId: 'client-1' },
                timestamp: 2,
            },
            {
                id: 'update', type: 'updateTask',
                params: { projectId: 'p1', taskId: 'client-1', taskData: { title: 'pending update' } },
                timestamp: 3,
            },
        ];
        await storage.savePendingCreateFiles('client-1', [{ id: 'file-1', name: file.name, file }]);
        await storage.setBoardCache(storage.messagesCacheKey('p1', 'client-1'), []);
        await storage.setBoardCache(storage.refusedSendsCacheKey('p1', 'client-1'), []);
        await storage.updateQueue(() => actions);

        await storage.gc(undefined, new Set(['p1']));

        expect(await storage.loadQueue()).toEqual(actions);
        expect(await storage.loadPendingCreateFiles('client-1')).toHaveLength(1);
        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 'client-1'))).not.toBeNull();
        expect(await storage.getBoardCache(storage.refusedSendsCacheKey('p1', 'client-1'))).not.toBeNull();
    });

    it('forgets a confirmed task without touching another project\'s records', async () => {
        const storage = await import('$lib/storage');
        const file = new File(['pending'], 'pending.txt', { type: 'text/plain' });
        const attachment = [{ mimeType: 'text/plain', data: 'a2VlcA==' }];
        await storage.setDraftText('deleted-task', 'gone');
        await storage.setDraftText('live-task', 'keep');
        await storage.saveDraftAttachments('deleted-task', attachment);
        await storage.saveDraftAttachments('live-task', attachment);
        await storage.saveCollapsedTasks(new Set(['deleted-task', 'live-task']));
        await storage.savePendingCreateFiles('deleted-task', [{ id: 'gone-file', name: file.name, file }]);
        await storage.savePendingCreateFiles('live-task', [{ id: 'live-file', name: file.name, file }]);
        await storage.setBoardCache(storage.messagesCacheKey('p1', 'deleted-task'), []);
        await storage.setBoardCache(storage.messageFullCacheKey('p1', 'deleted-task', 'm1'), {});
        await storage.setBoardCache(storage.diffCacheKey('p1', 'deleted-task'), {});
        await storage.setBoardCache(storage.doneStatsCacheKey('p1', 'deleted-task'), {});
        await storage.setBoardCache(storage.refusedSendsCacheKey('p1', 'deleted-task'), []);
        await storage.setBoardCache(storage.messagesCacheKey('p2', 'deleted-task'), []);
        await storage.setBoardCache(storage.messagesCacheKey('p1', 'live-task'), []);
        const tabs = { openFiles: [], activeFilePath: '', pinnedFiles: [] };
        await storage.saveEditorTabs(storage.explorerRecordKey('p1', 'deleted-task'), tabs);
        await storage.saveEditorTabs(storage.explorerRecordKey('p1', 'live-task'), tabs);
        await storage.saveUnsavedFiles(storage.explorerRecordKey('p1', 'deleted-task'), ['/gone']);
        await storage.saveUnsavedFiles(storage.explorerRecordKey('p1', 'live-task'), ['/live']);
        await storage.updateQueue(() => [
            { id: 'update', type: 'updateTask', params: { projectId: 'p1', taskId: 'deleted-task', taskData: { title: 'gone' } }, timestamp: 1 },
            { id: 'create', type: 'createTask', params: { projectId: 'p1', taskData: { id: 'deleted-task' }, clientToken: 'deleted-task' }, timestamp: 2 },
            { id: 'finalize', type: 'finalizeCreateTask', params: { projectId: 'p1', taskId: 'deleted-task', clientTaskId: 'deleted-task' }, timestamp: 3 },
            { id: 'live', type: 'updateTask', params: { projectId: 'p1', taskId: 'live-task', taskData: { title: 'keep' } }, timestamp: 4 },
            { id: 'other-project', type: 'updateTask', params: { projectId: 'p2', taskId: 'deleted-task', taskData: { title: 'keep' } }, timestamp: 5 },
        ]);

        await storage.forgetDeletedTask('p1', 'deleted-task');

        expect(await storage.getDraftText('deleted-task')).toBeNull();
        expect(await storage.getDraftText('live-task')).toBe('keep');
        expect(await storage.loadDraftAttachments('deleted-task')).toEqual([]);
        expect(await storage.loadDraftAttachments('live-task')).toHaveLength(1);
        expect(await storage.loadCollapsedTasks()).toEqual(new Set(['live-task']));
        expect(await storage.loadPendingCreateFiles('deleted-task')).toEqual([]);
        expect(await storage.loadPendingCreateFiles('live-task')).toHaveLength(1);
        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 'deleted-task'))).toBeNull();
        expect(await storage.getBoardCache(storage.messageFullCacheKey('p1', 'deleted-task', 'm1'))).toBeNull();
        expect(await storage.getBoardCache(storage.diffCacheKey('p1', 'deleted-task'))).toBeNull();
        expect(await storage.getBoardCache(storage.doneStatsCacheKey('p1', 'deleted-task'))).toBeNull();
        expect(await storage.getBoardCache(storage.refusedSendsCacheKey('p1', 'deleted-task'))).toBeNull();
        expect(await storage.getBoardCache(storage.messagesCacheKey('p2', 'deleted-task'))).not.toBeNull();
        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 'live-task'))).not.toBeNull();
        expect(await storage.loadEditorTabs(storage.explorerRecordKey('p1', 'deleted-task'))).toBeNull();
        expect(await storage.loadEditorTabs(storage.explorerRecordKey('p1', 'live-task'))).not.toBeNull();
        expect(await storage.loadUnsavedFiles(storage.explorerRecordKey('p1', 'deleted-task'))).toEqual([]);
        expect(await storage.loadUnsavedFiles(storage.explorerRecordKey('p1', 'live-task'))).toEqual(['/live']);
        expect((await storage.loadQueue()).map(action => action.id)).toEqual(['live', 'other-project']);
    });

    it('cleans a burst of confirmed tasks without losing shared records', async () => {
        const storage = await import('$lib/storage');
        for (const taskId of ['a', 'b', 'keep']) {
            await storage.setDraftText(taskId, taskId);
        }
        await storage.saveCollapsedTasks(new Set(['a', 'b', 'keep']));
        await storage.updateQueue(() => [
            { id: 'a', type: 'updateTask', params: { projectId: 'p1', taskId: 'a' }, timestamp: 1 },
            { id: 'b', type: 'updateTask', params: { projectId: 'p1', taskId: 'b' }, timestamp: 2 },
            { id: 'keep', type: 'updateTask', params: { projectId: 'p1', taskId: 'keep' }, timestamp: 3 },
            { id: 'other', type: 'updateTask', params: { projectId: 'p2', taskId: 'a' }, timestamp: 4 },
        ]);

        await Promise.all([
            storage.forgetDeletedTask('p1', 'a'),
            storage.forgetDeletedTask('p1', 'b'),
        ]);

        expect(await storage.loadCollapsedTasks()).toEqual(new Set(['keep']));
        expect(await storage.getDraftText('a')).toBeNull();
        expect(await storage.getDraftText('b')).toBeNull();
        expect(await storage.getDraftText('keep')).toBe('keep');
        expect((await storage.loadQueue()).map(action => action.id)).toEqual(['keep', 'other']);
    });

    it('applies the same per-task cleanup to a project-deletion burst', async () => {
        const storage = await import('$lib/storage');
        const file = new File(['pending'], 'pending.txt', { type: 'text/plain' });
        const tabs = { openFiles: [], activeFilePath: '', pinnedFiles: [] };
        await storage.setBoardCache(storage.boardCacheKey('p1'), { tasks: [{ id: 'cached-task' }] });
        await storage.setBoardCache(storage.boardCacheKey('p2'), { tasks: [{ id: 'other-task' }] });
        await storage.setBoardCache(storage.messagesCacheKey('p1', 'cached-task'), []);
        await storage.setBoardCache(storage.messagesCacheKey('p1', 'not-in-the-id-set'), []);
        await storage.setBoardCache(storage.messagesCacheKey('p2', 'cached-task'), []);
        for (const taskId of ['cached-task', 'queued-create', 'live-task', 'other-task']) {
            await storage.setDraftText(taskId, taskId);
            await storage.savePendingCreateFiles(taskId, [{ id: `file-${taskId}`, name: file.name, file }]);
        }
        await storage.saveCollapsedTasks(new Set(['cached-task', 'queued-create', 'live-task', 'other-task']));
        await storage.saveEditorTabs('p1', tabs);
        await storage.saveEditorTabs('p2', tabs);
        await storage.saveEditorTabs(storage.explorerRecordKey('p1', 'cached-task'), tabs);
        await storage.saveEditorTabs(storage.explorerRecordKey('p2', 'other-task'), tabs);
        await storage.updateQueue(() => [
            { id: 'cached-update', type: 'updateTask', params: { projectId: 'p1', taskId: 'cached-task' }, timestamp: 1 },
            { id: 'queued-create', type: 'createTask', params: { projectId: 'p1', taskData: { id: 'queued-create' }, clientToken: 'queued-create' }, timestamp: 2 },
            { id: 'queued-finalize', type: 'finalizeCreateTask', params: { projectId: 'p1', taskId: 'queued-create', clientTaskId: 'queued-create' }, timestamp: 3 },
            { id: 'other-update', type: 'updateTask', params: { projectId: 'p2', taskId: 'other-task' }, timestamp: 4 },
            { id: 'other-project-update', type: 'updateProject', params: { id: 'p2', updates: {} }, timestamp: 5 },
        ]);

        for (const taskId of ['cached-task', 'queued-create', 'live-task']) {
            await storage.forgetDeletedTask('p1', taskId);
        }
        await storage.gc(undefined, new Set(['p2']));

        for (const taskId of ['cached-task', 'queued-create', 'live-task']) {
            expect(await storage.getDraftText(taskId)).toBeNull();
            expect(await storage.loadPendingCreateFiles(taskId)).toEqual([]);
        }
        expect(await storage.getDraftText('other-task')).toBe('other-task');
        expect(await storage.loadPendingCreateFiles('other-task')).toHaveLength(1);
        expect(await storage.loadCollapsedTasks()).toEqual(new Set(['other-task']));
        expect(await storage.getBoardCache(storage.boardCacheKey('p1'))).toBeNull();
        expect(await storage.getBoardCache(storage.boardCacheKey('p2'))).not.toBeNull();
        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 'cached-task'))).toBeNull();
        expect(await storage.getBoardCache(storage.messagesCacheKey('p1', 'not-in-the-id-set'))).toBeNull();
        expect(await storage.getBoardCache(storage.messagesCacheKey('p2', 'cached-task'))).not.toBeNull();
        expect(await storage.loadEditorTabs('p1')).toBeNull();
        expect(await storage.loadEditorTabs('p2')).not.toBeNull();
        expect(await storage.loadEditorTabs(storage.explorerRecordKey('p1', 'cached-task'))).toBeNull();
        expect(await storage.loadEditorTabs(storage.explorerRecordKey('p2', 'other-task'))).not.toBeNull();
        expect((await storage.loadQueue()).map(action => action.id)).toEqual(['other-update', 'other-project-update']);
    });
});
