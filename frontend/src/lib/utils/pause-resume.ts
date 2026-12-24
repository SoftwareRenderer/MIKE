import type { Task } from '$lib/types';
import { ancestorsOf, descendantIdsOf, taskIsInFlight } from './task-utils';

/** Optional lifecycle IDs; older queued actions use the cached tree. */
export interface LifecycleScope {
    /** Target and descendants; an empty array is a known leaf. */
    affectedTaskIds?: string[];
    /** Ancestors considered by resume/send; an empty array is a known chain. */
    ancestorTaskIds?: string[];
}

export type LifecycleMode = 'pause' | 'resume' | 'send';

function childrenMap(tasks: Task[]): Map<string, Task[]> {
    const map = new Map<string, Task[]>();
    for (const task of tasks) {
        if (!task.parent_task_id) continue;
        const siblings = map.get(task.parent_task_id) ?? [];
        siblings.push(task);
        map.set(task.parent_task_id, siblings);
    }
    return map;
}

// Capture branch and ancestor IDs before the optimistic write.
export function lifecycleScopeFor(tasks: Task[], taskId: string, mode: LifecycleMode): LifecycleScope {
    const byId = new Map(tasks.map(task => [task.id, task]));
    const target = byId.get(taskId);
    if (!target) return {};
    const children = childrenMap(tasks);
    const scope: LifecycleScope = { affectedTaskIds: [taskId, ...descendantIdsOf(taskId, children)] };
    if (mode !== 'pause') {
        scope.ancestorTaskIds = ancestorsOf(target, id => byId.get(id)).map(task => task.id);
    }
    return scope;
}

function branchIds(tasks: Task[], taskId: string, scope: LifecycleScope): string[] {
    const ids = new Set<string>([taskId]);
    if (scope.affectedTaskIds) {
        for (const id of scope.affectedTaskIds) ids.add(id);
        return [...ids];
    }
    const byId = new Map(tasks.map(task => [task.id, task]));
    const target = byId.get(taskId);
    if (target) {
        for (const id of descendantIdsOf(taskId, childrenMap(tasks))) ids.add(id);
    }
    return [...ids];
}

function ancestorIds(tasks: Task[], taskId: string, scope: LifecycleScope): string[] {
    if (scope.ancestorTaskIds) return scope.ancestorTaskIds.filter(id => id !== taskId);
    const byId = new Map(tasks.map(task => [task.id, task]));
    const target = byId.get(taskId);
    return target ? ancestorsOf(target, id => byId.get(id)).map(task => task.id) : [];
}

function pauseRow(task: Task): void {
    if (task.status === 'in_progress') {
        if (task.execution_state === 'idle' || task.execution_state === 'paused' || taskIsInFlight(task.execution_state)) {
            task.execution_state = 'paused';
        }
        return;
    }
    if (taskIsInFlight(task.execution_state)) {
        task.execution_state = task.status === 'done' ? 'completed' : 'idle';
    }
}

function resumeRow(task: Task): void {
    if (task.execution_state === 'paused') task.execution_state = 'idle';
}

// projectLifecycle applies known lifecycle state without choosing the scheduler's next run.
// Resume/send settle paused rows to idle; a live send leaves rows unchanged. Input tasks are not mutated.
export function projectLifecycle(
    tasks: Task[],
    taskId: string,
    mode: LifecycleMode,
    scope: LifecycleScope = {},
): Task[] {
    const result = tasks.map(task => ({ ...task }));
    const byId = new Map(result.map(task => [task.id, task]));
    if (mode === 'pause') {
        for (const id of branchIds(result, taskId, scope)) {
            const task = byId.get(id);
            if (task) pauseRow(task);
        }
        return result;
    }

    const target = byId.get(taskId);
    if (mode === 'send' && target && taskIsInFlight(target.execution_state)) return result;
    const waitsForChildren = result.some(task => task.parent_task_id === taskId && task.status !== 'done');
    const sendMovesReviewOrDone = mode === 'send' && (target?.status === 'review' || target?.status === 'done');
    for (const id of branchIds(result, taskId, scope)) {
        const task = byId.get(id);
        if (!task) continue;
        resumeRow(task);
        if (id === taskId && task.execution_state !== 'running' && task.execution_state !== 'pulling_image') {
            task.execution_state = 'idle';
            // A parent waiting for children keeps its column; send may move Review/Done to In Progress.
            if (!waitsForChildren || sendMovesReviewOrDone) task.status = 'in_progress';
        }
    }
    for (const id of ancestorIds(result, taskId, scope)) {
        const task = byId.get(id);
        if (task?.execution_state === 'paused' && task.status === 'in_progress') {
            task.execution_state = 'idle';
        }
    }
    return result;
}
