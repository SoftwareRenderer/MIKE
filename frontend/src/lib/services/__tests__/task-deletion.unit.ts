import { describe, it, expect, vi, beforeEach } from 'vitest';

const forgotten = vi.hoisted(() => vi.fn(async () => {}));

vi.mock('$lib/storage', () => ({
    forgetDeletedTask: forgotten,
}));

import { cleanupDeletedTask, configureTaskDeletion } from '$lib/services/task-deletion';

const options = { workspaceDir: '/srv/ws', heldPaths: new Set(['/open']) };

beforeEach(() => {
    vi.clearAllMocks();
    configureTaskDeletion(() => options);
});

describe('task_deleted cleanup', () => {
    it('uses the UI workspace and held editor paths', async () => {
        await cleanupDeletedTask('p1', 't1');

        expect(forgotten).toHaveBeenCalledWith('p1', 't1', options);
    });

    it('keeps the project scope on every call', async () => {
        await cleanupDeletedTask('p1', 'shared-id');
        await cleanupDeletedTask('p2', 'shared-id');

        expect(forgotten).toHaveBeenNthCalledWith(1, 'p1', 'shared-id', options);
        expect(forgotten).toHaveBeenNthCalledWith(2, 'p2', 'shared-id', options);
    });
});
