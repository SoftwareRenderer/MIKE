import type { Task } from '$lib/types';
import { appStore, dialogStore, updateTaskInBoard } from '$lib/stores';
import { moveTask } from '$lib/api';
import { ancestorInProgress, mergeQueuedUpdate, willConsolidateIntoParent } from '$lib/utils/task-utils';
import { t } from '$lib/i18n';
import { applyOptimisticLifecycle } from '$lib/services/pause-resume.svelte';

/** SectionDragState is what a board section draws while a drag is over it. */
export interface SectionDragState {
    isOver: boolean;
    isRejected: boolean;
}

/**
 * useBoardDnd handles drag over, leave and drop on a board's status sections, and validates each drop
 * before the move. Props arrive as getters, so $derived and $effect see the live value.
 */
export function useBoardDnd(getAllTasks: () => Task[], getProjectId: () => string) {
    let sectionDragState = $state<Map<string, SectionDragState>>(new Map());

    function canDrop(taskId: string, targetStatus: string): boolean {
        const task = getAllTasks().find(t => t.id === taskId);
        if (!task) return false;
        if (targetStatus === 'backlog' && task.parent_task_id && ancestorInProgress(getAllTasks(), task.id)) return false;
        return true;
    }

    function handleSectionDragOver(e: DragEvent, sectionId: string) {
        e.preventDefault();
        if (!e.dataTransfer) return;
        const taskIds = e.dataTransfer.getData('text/plain').split(',');
        // One task that cannot land rejects the whole drag.
        let rejected = false;
        for (const taskId of taskIds) {
            if (taskId && !canDrop(taskId, sectionId)) {
                rejected = true;
                break;
            }
        }
        if (rejected) {
            e.dataTransfer.dropEffect = 'none';
            sectionDragState = new Map(sectionDragState).set(sectionId, { isRejected: true, isOver: false });
        } else {
            sectionDragState = new Map(sectionDragState).set(sectionId, { isRejected: false, isOver: true });
        }
    }

    function handleSectionDragLeave(sectionId: string) {
        sectionDragState = new Map(sectionDragState).set(sectionId, { isOver: false, isRejected: false });
    }

    async function handleSectionDrop(e: DragEvent, targetStatus: string) {
        const sectionId = targetStatus;
        sectionDragState = new Map(sectionDragState).set(sectionId, { isOver: false, isRejected: false });
        const taskIds = (e.dataTransfer?.getData('text/plain') || '').split(',');
        for (const taskId of taskIds) {
            if (!taskId) continue;
            const task = getAllTasks().find(t => t.id === taskId);
            if (!task || task.status === targetStatus) continue;
            if (!canDrop(taskId, targetStatus)) {
                dialogStore.showToast(t('boardDnd.cannotMoveToBacklog'), 'error');
                continue;
            }
            const optimistic = targetStatus === 'in_progress' && task.execution_state === 'paused'
                ? applyOptimisticLifecycle(getProjectId(), taskId, 'resume', targetStatus)
                : null;
            try {
                const updated = await moveTask(getProjectId(), taskId, targetStatus, optimistic?.scope);
                if (!willConsolidateIntoParent(task, getAllTasks(), targetStatus)) {
                    const current = getAllTasks().find(t => t.id === taskId)
                        ?? (appStore.selectedTask?.id === taskId ? appStore.selectedTask : task);
                    updateTaskInBoard(appStore, taskId, mergeQueuedUpdate(current, updated));
                }
            } catch (err) {
                optimistic?.rollback();
                console.error('Failed to move task:', err);
                dialogStore.showToast(t('boardDnd.moveFailed', { error: String(err) }), 'error');
            }
        }
    }

    return {
        get sectionDragState() { return sectionDragState; },
        handleSectionDragOver,
        handleSectionDragLeave,
        handleSectionDrop,
    };
}
