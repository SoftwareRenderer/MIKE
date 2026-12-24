import { afterEach, describe, expect, it } from 'vitest';
import { appStore } from '$lib/stores';
import { applyOptimisticLifecycle } from '$lib/services/pause-resume.svelte';
import type { Board, Task } from '$lib/types';

function row(id: string, parentTaskId: string, executionState: string): Task {
    return {
        id,
        project_id: 'p1',
        parent_task_id: parentTaskId || undefined,
        title: id,
        prompt: '',
        status: 'in_progress',
        execution_state: executionState,
    } as Task;
}

function board(...tasks: Task[]): Board {
    return { tasks };
}

afterEach(() => {
    appStore.board = null;
    appStore.selectedTask = null;
});

describe('optimistic lifecycle board updates', () => {
    it('updates the branch and selected row immediately and restores them on rollback', () => {
        appStore.board = board(row('parent', '', 'running'), row('child', 'parent', 'idle'));
        appStore.selectedTask = appStore.board.tasks[0];

        const optimistic = applyOptimisticLifecycle('p1', 'parent', 'pause');

        expect(appStore.board.tasks.map(task => task.execution_state)).toEqual(['paused', 'paused']);
        expect(appStore.selectedTask?.execution_state).toBe('paused');
        expect(optimistic.scope.affectedTaskIds).toEqual(expect.arrayContaining(['parent', 'child']));

        optimistic.rollback();

        expect(appStore.board.tasks.map(task => task.execution_state)).toEqual(['running', 'idle']);
        expect(appStore.selectedTask?.execution_state).toBe('running');
    });

    it('does not roll back a newer board write', () => {
        appStore.board = board(row('parent', '', 'running'));
        const optimistic = applyOptimisticLifecycle('p1', 'parent', 'pause');
        appStore.board = board(row('parent', '', 'running'));

        optimistic.rollback();

        expect(appStore.board.tasks[0]?.execution_state).toBe('running');
    });

    it('does not turn a send to a live executor into a branch resume', () => {
        appStore.board = board(row('parent', '', 'running'), row('child', 'parent', 'paused'));

        const optimistic = applyOptimisticLifecycle('p1', 'parent', 'send');

        expect(appStore.board.tasks.map(task => task.execution_state)).toEqual(['running', 'paused']);
        expect(optimistic.scope).toEqual({});
    });

    it('updates a selected row without a board but leaves replay scope to the cached tree', () => {
        appStore.selectedTask = row('parent', '', 'paused');

        const optimistic = applyOptimisticLifecycle('p1', 'parent', 'resume');

        expect(appStore.selectedTask?.execution_state).toBe('idle');
        expect(optimistic.scope).toEqual({});
        optimistic.rollback();
        expect(appStore.selectedTask?.execution_state).toBe('paused');
    });

    it('applies an explicit move destination without changing rollback', () => {
        const parent = row('parent', '', 'paused');
        parent.status = 'review';
        appStore.board = board(parent, row('child', 'parent', 'paused'));

        const optimistic = applyOptimisticLifecycle('p1', 'parent', 'resume', 'in_progress');

        expect(appStore.board.tasks[0]?.status).toBe('in_progress');
        optimistic.rollback();
        expect(appStore.board.tasks[0]?.status).toBe('review');
    });
});
