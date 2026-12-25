import type { Task } from '$lib/types';
import { appStore } from '$lib/stores';
import { expandedTasksStore } from '$lib/stores/expanded-tasks.svelte';
import { sortByLastMoved } from '$lib/utils/sort-tasks';
import { ancestorsOf, descendantIdsOf } from '$lib/utils/task-utils';

/**
 * useSubtaskHierarchy holds the expanded and collapsed state of parent cards, the consolidation of
 * subtasks under a same-column ancestor, and the auto-expansion of parents. Props arrive as getters, so
 * $derived and $effect see the live value.
 */
export function useSubtaskHierarchy(getAllTasks: () => Task[], getCurrentParentId: () => string | undefined) {
    const childrenMap = $derived.by(() => {
        const tasks = getAllTasks();
        const map = new Map<string, Task[]>();
        for (const t of tasks) {
            if (t.parent_task_id) {
                if (!map.has(t.parent_task_id)) {
                    map.set(t.parent_task_id, []);
                }
                map.get(t.parent_task_id)!.push(t);
            }
        }
        // Same direction as the columns (Settings → Preferences); returns a new array.
        const sortOldestFirst = appStore.config?.sort_oldest_first === true;
        for (const [id, children] of map) {
            map.set(id, sortByLastMoved(children, sortOldestFirst));
        }
        return map;
    });
    // consolidatedSubtaskIds are the subtasks hidden because an ancestor sits in the same column.
    const consolidatedSubtaskIds = $derived.by(() => {
        const tasks = getAllTasks();
        const consolidated = new Set<string>();
        const taskMap = new Map<string, Task>();
        for (const t of tasks) taskMap.set(t.id, t);

        for (const t of tasks) {
            if (!t.parent_task_id) continue;
            if (ancestorsOf(t, id => taskMap.get(id)).some(a => a.status === t.status)) {
                consolidated.add(t.id);
            }
        }
        return consolidated;
    });

    const parentTaskIds = $derived(new Set(getAllTasks().filter(t => childrenMap.has(t.id)).map(t => t.id)));

    // The expanded set comes from IndexedDB once: a task with no stored entry starts expanded.
    let expandedInitialized = $state(false);
    $effect(() => {
        if (expandedInitialized) return;
        if (parentTaskIds.size > 0) {
            expandedInitialized = true;
            const allIds = new Set(getAllTasks().map(t => t.id));
            expandedTasksStore.load(parentTaskIds, allIds).catch(() => {});
        }
    });

    // A parent is expanded when the selection first arrives at it, not on every update to that task.
    let lastAutoExpandedParent: string | null = $state(null);
    function autoExpandParent(parentId: string | undefined) {
        if (parentId && parentId !== lastAutoExpandedParent) {
            lastAutoExpandedParent = parentId;
            expandedTasksStore.add(parentId);
        }
    }

    $effect(() => {
        autoExpandParent(getCurrentParentId());
    });

    // A parent card opens when its first subtask appears.
    let lastExpandedParents: Set<string> = $state.raw(new Set());
    $effect(() => {
        const currentParents = new Set(childrenMap.keys());
        for (const parentId of currentParents) {
            if (!lastExpandedParents.has(parentId)) {
                expandedTasksStore.add(parentId);
                lastExpandedParents = new Set([...lastExpandedParents, parentId]);
            }
        }
    });

    /**
     * toggleTaskExpanded folds or unfolds a card's whole branch: the card's own state decides the
     * direction, and every descendant with children follows it. A descendant's own card in another
     * column reads the same set, so a branch folds in both places at once.
     */
    function toggleTaskExpanded(taskId: string) {
        const willExpand = !expandedTasksStore.has(taskId);
        const branch = [taskId, ...descendantIdsOf(taskId, childrenMap).filter(id => childrenMap.has(id))];
        expandedTasksStore.setExpanded(branch, willExpand);
        const allIds = new Set(getAllTasks().map(t => t.id));
        expandedTasksStore.persist(parentTaskIds, allIds).catch(() => {});
    }

    return {
        get childrenMap() { return childrenMap; },
        get consolidatedSubtaskIds() { return consolidatedSubtaskIds; },
        get parentTaskIds() { return parentTaskIds; },
        get expandedTasks() { return expandedTasksStore.all; },
        toggleTaskExpanded,
    };
}
