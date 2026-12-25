/**
 * The live board says when a task moved into Done. Deletion reconciliation is owned by
 * `task-deletion`; this observer never prunes a board subset from IndexedDB.
 */
import { describe, it, expect, vi, beforeEach } from 'vitest';
import type { Task } from '$lib/types';
import { appStore } from '$lib/stores';

const { forgotten, openPaths } = vi.hoisted(() => ({
    forgotten: vi.fn(),
    openPaths: vi.fn((): Set<string> => new Set()),
}));

vi.mock('$lib/storage', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/storage')>()),
    forgetTaskExplorer: (projectId: string, taskId: string, options: unknown) => {
        forgotten(projectId, taskId, options);
        return Promise.resolve();
    },
}));

vi.mock('$lib/services/explorer-core.svelte', () => ({
    openExplorerPaths: () => openPaths(),
}));

import { explorerRecords } from '$lib/services/explorer-records';

const PROJECT = 'p1';

function task(id: string, status: string): Task {
    return { id, project_id: PROJECT, title: id, prompt: '', status } as Task;
}

beforeEach(() => {
    vi.clearAllMocks();
    openPaths.mockReturnValue(new Set());
    explorerRecords.reset();
    appStore.config = { workspace_dir: '/srv/ws' } as never;
});

describe('a task that finished', () => {
    it('forgets its explorer state on the move into Done', () => {
        explorerRecords.observeBoard(PROJECT, [task('t1', 'review')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);

        expect(forgotten).toHaveBeenCalledWith(PROJECT, 't1', {
            workspaceDir: '/srv/ws',
            heldPaths: new Set<string>(),
        });
    });

    it('asks once when the same Done reading arrives again', () => {
        explorerRecords.observeBoard(PROJECT, [task('t1', 'review')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);
        forgotten.mockClear();

        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done'), task('t2', 'backlog')]);
        explorerRecords.observeBoard(PROJECT, [task('t2', 'backlog'), task('t1', 'done')]);

        expect(forgotten).not.toHaveBeenCalled();
    });

    it('does not forget on the first Done reading, but forgets a later move into Done', () => {
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);
        expect(forgotten).not.toHaveBeenCalled();

        explorerRecords.observeBoard(PROJECT, [task('t1', 'in_progress')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);
        expect(forgotten).toHaveBeenCalledTimes(1);
    });

    it('never touches another task of the board', () => {
        explorerRecords.observeBoard(PROJECT, [task('t1', 'review'), task('t2', 'review')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done'), task('t2', 'done')]);
        forgotten.mockClear();

        explorerRecords.observeBoard(PROJECT, [task('t1', 'done'), task('t2', 'done'), task('t3', 'backlog')]);

        expect(forgotten).not.toHaveBeenCalled();
    });

    it('hands the files an open editor is standing in to the wipe', () => {
        openPaths.mockReturnValue(new Set(['/repos/alpha/README.md']));
        explorerRecords.observeBoard(PROJECT, [task('t1', 'review')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);

        expect(forgotten).toHaveBeenCalledWith(PROJECT, 't1', {
            workspaceDir: '/srv/ws',
            heldPaths: new Set(['/repos/alpha/README.md']),
        });
    });

    it('has no workspace to name without the config', () => {
        appStore.config = null as never;
        explorerRecords.observeBoard(PROJECT, [task('t1', 'review')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'done')]);

        expect(forgotten).toHaveBeenCalledWith(PROJECT, 't1', {
            workspaceDir: '',
            heldPaths: new Set<string>(),
        });
    });
});

describe('deletion is not an explorer-prune observation', () => {
    it('does not forget a task when a row disappears', () => {
        explorerRecords.observeBoard(PROJECT, [task('t1', 'backlog'), task('t2', 'backlog')]);
        explorerRecords.observeBoard(PROJECT, [task('t1', 'backlog')]);

        expect(forgotten).not.toHaveBeenCalled();
    });
});
