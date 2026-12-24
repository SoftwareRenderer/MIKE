import { appStore } from '$lib/stores';
import { taskIsInFlight } from '$lib/utils/task-utils';
import {
    lifecycleScopeFor,
    projectLifecycle,
    type LifecycleMode,
    type LifecycleScope,
} from '$lib/utils/pause-resume';

export interface OptimisticLifecycle {
    scope: LifecycleScope;
    /** Restore only if no server frame or newer local write replaced the optimistic board. */
    rollback: () => void;
}

/** Apply lifecycle state immediately and return its scope for queued replay. */
export function applyOptimisticLifecycle(projectId: string, taskId: string, mode: LifecycleMode, targetStatus?: string): OptimisticLifecycle {
    const board = appStore.board;
    const selected = appStore.selectedTask;
    const tasks = board?.tasks ?? (selected ? [selected] : []);
    const target = tasks.find(task => task.id === taskId);
    if (!target || (target.project_id && target.project_id !== projectId)) {
        return { scope: {}, rollback: () => {} };
    }
    // Live sends are forwarded to the executor, not treated as lazy resumes.
    if (mode === 'send' && taskIsInFlight(target.execution_state)) {
        return { scope: {}, rollback: () => {} };
    }
    const previousBoard = board;
    const previousSelected = selected;
    // Without a board, leave the scope empty so replay can walk the cached tree.
    const scope = board ? lifecycleScopeFor(tasks, taskId, mode) : {};
    const projected = projectLifecycle(tasks, taskId, mode, scope);
    if (targetStatus) {
        const target = projected.find(task => task.id === taskId);
        if (target) target.status = targetStatus;
    }
    if (board) {
        appStore.board = { ...board, tasks: projected };
    } else if (selected?.id === taskId) {
        appStore.selectedTask = projected.find(task => task.id === taskId) ?? previousSelected;
    }
    // Compare the store's assigned value because $state may proxy the assigned object.
    const optimisticBoardOnStore = board ? appStore.board : null;
    if (board && appStore.selectedTask?.id === taskId) {
        appStore.selectedTask = projected.find(task => task.id === taskId) ?? previousSelected;
    }
    const optimisticSelectedOnStore = appStore.selectedTask;
    return {
        scope,
        rollback: () => {
            if (board) {
                if (appStore.board !== optimisticBoardOnStore) return;
                appStore.board = previousBoard;
            }
            if (appStore.selectedTask === optimisticSelectedOnStore && appStore.selectedTask?.id === taskId) {
                appStore.selectedTask = previousSelected;
            }
        },
    };
}
