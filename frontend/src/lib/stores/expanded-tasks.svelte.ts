import { pruneCollapsedTasks, saveCollapsedTasks } from '$lib/storage';
import { IdSet } from './id-set.svelte';

/**
 * ExpandedTasksStore holds which task cards show their subtasks, shared by the board and the task view
 * so collapsing one collapses the other. Membership here means expanded; IndexedDB (`storage.ts`) holds
 * the opposite — what this browser collapsed — so a task with no stored entry starts expanded.
 *
 * Only a deliberate collapse is written — an auto-expand (the selected task's parent, a parent that just
 * gained a subtask) stays in memory.
 *
 * @knipignore The tests build their own instance.
 */
export class ExpandedTasksStore extends IdSet {
    /** replace makes the set exactly `next`. */
    replace(next: Set<string>): void {
        this.ids.clear();
        for (const id of next) this.ids.add(id);
    }

    /** setExpanded makes every id in `ids` expanded, or collapsed when `expanded` is false. */
    setExpanded(ids: Iterable<string>, expanded: boolean): void {
        for (const id of ids) {
            if (expanded) {
                this.ids.add(id);
            } else {
                this.ids.delete(id);
            }
        }
    }

    /** load starts from what this browser left: drop the stored entries whose task is gone
     * (`allTaskIds`), then expand every parent that is not collapsed. */
    async load(parentTaskIds: Set<string>, allTaskIds: Set<string>): Promise<void> {
        await pruneCollapsedTasks(allTaskIds);
        const collapsed = await pruneCollapsedTasks(parentTaskIds);
        const expanded = new Set<string>();
        for (const id of parentTaskIds) {
            if (!collapsed.has(id)) expanded.add(id);
        }
        this.replace(expanded);
    }

    /** persist records which parents are collapsed, and forgets the stored ones whose task no longer
     * exists. Neither outcome is fatal to the board on screen. */
    async persist(parentTaskIds: Set<string>, allTaskIds: Set<string>): Promise<void> {
        const collapsed = new Set<string>();
        for (const id of parentTaskIds) {
            if (!this.has(id)) collapsed.add(id);
        }
        await Promise.all([saveCollapsedTasks(collapsed), pruneCollapsedTasks(allTaskIds)]);
    }
}

export const expandedTasksStore = new ExpandedTasksStore();
