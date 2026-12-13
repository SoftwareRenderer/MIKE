import type { Task } from '$lib/types';
import type { DiffFile } from '$lib/types/diff';
import { t } from '$lib/i18n';

/**
 * Which comparison a file changed in: the working tree against HEAD, or HEAD against the base. A text file
 * says so with its rows; the flags say it for a file with none.
 */
export function hasWorkingChanges(file: DiffFile): boolean {
    return (file.rows?.length ?? 0) > 0 || !!file.hasWorking;
}

export function hasCommittedChanges(file: DiffFile): boolean {
    return (file.committedRows?.length ?? 0) > 0 || !!file.hasCommitted;
}

/**
 * A file the panel can draw something from. A mode-only change has nothing and would render as empty;
 * a hunkless move has no rows and no size either, and its two names are the change.
 */
export function hasAnythingToShow(file: DiffFile): boolean {
    return (file.rows?.length ?? 0) > 0 || file.fileSize !== undefined || !!file.isDeleted
        || !!file.isNewFile || !!file.origPath;
}

/** A ref as the panel names it: the words the reader can compare, not a 40-character object id. */
export function shortRef(ref: string): string {
    if (!ref) return t('task.diff.originalBranch');
    return ref.length > 12 ? ref.slice(0, 12) : ref;
}

/**
 * The empty Changes panel's sentence for the comparison the manifest answered. A parent can hold its subtasks'
 * merges and still show nothing of its own, so the sentence names the commit it measured from: "no changes"
 * alone does not separate that from a comparison run against the wrong commit. A ref comparison names both of
 * its sides in the dropdowns, so it keeps the viewer's own wording.
 */
export function changesEmptyTitle(baseRef: string, diffTo: string): string | undefined {
    if (!baseRef || diffTo !== 'working') return undefined;
    return t('task.diff.noChangesAgainst', { ref: shortRef(baseRef) });
}

/**
 * The ref a task's diff is computed against on its far side, '' when the diff is the working tree. A
 * done task shows what was committed, because its worktree does not hold the change.
 */
export function diffHeadRef(task: Task): string {
    if (task.status !== 'done') return '';
    return task.branch_tip || task.branch || '';
}

/** Whether the diff on screen was drawn against a different base than the task now has. Two bases cannot be
 * merged into one view. */
export function diffBaseMoved(loadedHeadRef: string, task: Task): boolean {
    return loadedHeadRef !== diffHeadRef(task);
}
