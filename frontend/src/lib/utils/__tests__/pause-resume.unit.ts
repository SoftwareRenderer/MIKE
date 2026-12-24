import { describe, expect, it } from 'vitest';
import type { Task } from '$lib/types';
import { lifecycleScopeFor, projectLifecycle } from '$lib/utils/pause-resume';

function row(id: string, parentTaskId: string, status: string, executionState: string): Task {
    return {
        id,
        project_id: 'p1',
        parent_task_id: parentTaskId || undefined,
        title: id,
        prompt: '',
        status,
        execution_state: executionState,
    } as Task;
}

function byId(tasks: Task[], id: string): Task {
    const task = tasks.find(t => t.id === id);
    if (!task) throw new Error(`missing task ${id}`);
    return task;
}

describe('pause/resume board projection', () => {
    it('pauses every eligible row in a nested branch without moving other columns', () => {
        const tasks = [
            row('parent', '', 'in_progress', 'running'),
            row('child', 'parent', 'in_progress', 'idle'),
            row('grandchild', 'child', 'in_progress', 'pulling_image'),
            row('backlog', 'parent', 'backlog', 'idle'),
            row('review', 'parent', 'review', 'running'),
            row('done', 'parent', 'done', 'running'),
        ];
        const scope = lifecycleScopeFor(tasks, 'parent', 'pause');
        const projected = projectLifecycle(tasks, 'parent', 'pause', scope);

        expect(byId(projected, 'parent').execution_state).toBe('paused');
        expect(byId(projected, 'child').execution_state).toBe('paused');
        expect(byId(projected, 'grandchild').execution_state).toBe('paused');
        expect(byId(projected, 'backlog').execution_state).toBe('idle');
        expect(byId(projected, 'review').execution_state).toBe('idle');
        expect(byId(projected, 'done').execution_state).toBe('completed');
        expect(byId(tasks, 'parent').execution_state).toBe('running');
        expect(scope.affectedTaskIds).toEqual(expect.arrayContaining(['parent', 'child', 'grandchild', 'backlog', 'review', 'done']));
    });

    it('resumes a parent branch but leaves a paused sibling alone', () => {
        const tasks = [
            row('parent', '', 'in_progress', 'paused'),
            row('child', 'parent', 'in_progress', 'paused'),
            row('grandchild', 'child', 'in_progress', 'paused'),
            row('backlog', 'parent', 'backlog', 'paused'),
            row('sibling', '', 'in_progress', 'paused'),
        ];
        const scope = lifecycleScopeFor(tasks, 'parent', 'resume');
        const projected = projectLifecycle(tasks, 'parent', 'resume', scope);

        for (const id of ['parent', 'child', 'grandchild']) {
            expect(byId(projected, id).execution_state).toBe('idle');
        }
        expect(byId(projected, 'backlog').execution_state).toBe('idle');
        expect(byId(projected, 'backlog').status).toBe('backlog');
        expect(byId(projected, 'sibling').execution_state).toBe('paused');
    });

    it('resumes a child and only the paused in-progress ancestors', () => {
        const tasks = [
            row('grandparent', '', 'review', 'paused'),
            row('parent', 'grandparent', 'in_progress', 'paused'),
            row('child', 'parent', 'in_progress', 'paused'),
            row('sibling', 'parent', 'in_progress', 'paused'),
        ];
        const scope = lifecycleScopeFor(tasks, 'child', 'resume');
        const projected = projectLifecycle(tasks, 'child', 'resume', scope);

        expect(byId(projected, 'child').execution_state).toBe('idle');
        expect(byId(projected, 'child').status).toBe('in_progress');
        expect(byId(projected, 'parent').execution_state).toBe('idle');
        expect(byId(projected, 'grandparent').execution_state).toBe('paused');
        expect(byId(projected, 'sibling').execution_state).toBe('paused');
        expect(scope.ancestorTaskIds).toEqual(['parent', 'grandparent']);
    });

    it('projects a send as a resume without claiming a running child', () => {
        const tasks = [
            row('parent', '', 'in_progress', 'paused'),
            row('child', 'parent', 'in_progress', 'paused'),
        ];
        const scope = lifecycleScopeFor(tasks, 'parent', 'send');
        const projected = projectLifecycle(tasks, 'parent', 'send', scope);

        expect(byId(projected, 'parent').execution_state).toBe('idle');
        expect(byId(projected, 'child').execution_state).toBe('idle');
        expect(projected.some(task => task.execution_state === 'running')).toBe(false);
    });

    it('does not project a send to a live executor as a branch resume', () => {
        const tasks = [
            row('parent', '', 'in_progress', 'running'),
            row('child', 'parent', 'in_progress', 'paused'),
        ];
        const projected = projectLifecycle(tasks, 'parent', 'send', lifecycleScopeFor(tasks, 'parent', 'send'));

        expect(byId(projected, 'parent').execution_state).toBe('running');
        expect(byId(projected, 'child').execution_state).toBe('paused');
    });

    it('preserves the column of a parent that must wait for unfinished children', () => {
        const reviewTasks = [
            row('parent', '', 'review', 'paused'),
            row('child', 'parent', 'in_progress', 'paused'),
        ];
        const resumed = projectLifecycle(reviewTasks, 'parent', 'resume', lifecycleScopeFor(reviewTasks, 'parent', 'resume'));
        expect(byId(resumed, 'parent').status).toBe('review');
        expect(byId(resumed, 'parent').execution_state).toBe('idle');

        const backlogTasks = [
            row('parent', '', 'backlog', 'paused'),
            row('child', 'parent', 'in_progress', 'paused'),
        ];
        const sent = projectLifecycle(backlogTasks, 'parent', 'send', lifecycleScopeFor(backlogTasks, 'parent', 'send'));
        expect(byId(sent, 'parent').status).toBe('backlog');

        const sentReview = projectLifecycle(reviewTasks, 'parent', 'send', lifecycleScopeFor(reviewTasks, 'parent', 'send'));
        expect(byId(sentReview, 'parent').status).toBe('in_progress');
    });
});
