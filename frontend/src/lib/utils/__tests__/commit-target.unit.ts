import { describe, it, expect } from 'vitest';
import type { Project, Task } from '$lib/types';
import { commitTargetFor } from '../commit-target';

// The button has to say what the click will do, and the click's answer is `ResolveMergeTarget` and
// `PushesInsteadOfMerge` in backend/exec. These cases are the same two answers read from a row.

type TaskRow = Pick<Task, 'parent_task_id' | 'base_ref'>;
type BoardRow = Pick<Task, 'id' | 'branch'>;
type ProjectRow = Pick<Project, 'origin_branch' | 'push_instead_of_merge'>;

const task = (over: Partial<TaskRow> = {}): TaskRow => ({ parent_task_id: undefined, base_ref: undefined, ...over });
const project = (over: Partial<ProjectRow> = {}): ProjectRow => ({ origin_branch: 'trunk', ...over });
const parentRow: BoardRow = { id: 'p1', branch: 'feature/parent' };
const rows: BoardRow[] = [parentRow, { id: 't2', branch: 'task/two' }];

describe('commitTargetFor', () => {
    it('names the project branch a task with no base of its own lands on', () => {
        expect(commitTargetFor(task(), rows, project())).toEqual({ branch: 'trunk', publish: false });
    });

    it('names the branch the task started from, not the project branch', () => {
        expect(commitTargetFor(task({ base_ref: 'release/7' }), rows, project())).toEqual({
            branch: 'release/7',
            publish: false,
        });
    });

    it('names main for a project that recorded no branch', () => {
        expect(commitTargetFor(task(), rows, undefined).branch).toBe('main');
        expect(commitTargetFor(task(), rows, { origin_branch: '' }).branch).toBe('main');
    });

    it('reads the parent branch from the board rows', () => {
        expect(commitTargetFor(task({ parent_task_id: 'p1', base_ref: 'trunk' }), rows, project())).toEqual({
            branch: 'feature/parent',
            publish: false,
        });
    });

    it('falls back to the project branch when the parent is not on the board', () => {
        expect(commitTargetFor(task({ parent_task_id: 'gone' }), rows, project()).branch).toBe('trunk');
    });

    // The parent publishes its own branch when its own click runs, so the child's click merges.
    it('keeps a subtask merging while its project publishes branches', () => {
        const target = commitTargetFor(task({ parent_task_id: 'p1' }), rows, project({ push_instead_of_merge: true }));
        expect(target.publish).toBe(false);
        expect(target.branch).toBe('feature/parent');
    });

    it('publishes for a task whose work would land on the project branch', () => {
        expect(commitTargetFor(task(), [], project({ push_instead_of_merge: true }))).toEqual({
            branch: 'trunk',
            publish: true,
        });
    });
});
