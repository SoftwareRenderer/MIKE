import type { Project, Task } from '$lib/types';

/** What the review click is about to do with a finished task's branch. */
export type CommitTarget = {
    /** The branch the work lands on. */
    branch: string;
    /** Whether the click publishes that branch to the remote instead of merging it into `branch`. */
    publish: boolean;
};

/** The name a project with no answer recorded falls back to, which is the name the settings form shows. */
const DEFAULT_BRANCH = 'main';

/**
 * commitTargetFor names what the review click does with this task's branch: the branch it lands on, and
 * whether the project publishes branches rather than merging them. The parent's branch is looked up among
 * the board's own rows, so a card and its chat ask one question the same way and both follow a broadcast.
 *
 * It mirrors the two answers `backend/exec/merge.go` makes when the click lands — `ResolveMergeTarget` and
 * `PushesInsteadOfMerge` — because the button has to say what that click will do. The server's answer, not
 * this one, decides what happens: a screen that guessed wrong has mislabelled a button, not taken a
 * different action.
 */
export function commitTargetFor(
    task: Pick<Task, 'parent_task_id' | 'base_ref'>,
    tasks: readonly Pick<Task, 'id' | 'branch'>[],
    project: Pick<Project, 'origin_branch' | 'push_instead_of_merge'> | undefined,
): CommitTarget {
    const base = project?.origin_branch || DEFAULT_BRANCH;
    // A child task's work lands on its parent's branch, which the parent publishes when its own click runs.
    if (task.parent_task_id) {
        const parent = tasks.find((t) => t.id === task.parent_task_id);
        return { branch: parent?.branch || base, publish: false };
    }
    return { branch: task.base_ref || base, publish: project?.push_instead_of_merge === true };
}
