<script lang="ts">
    import type { Task } from '$lib/types';
    import Column from './Column.svelte';
    import MultiSelectBar from './MultiSelectBar.svelte';
    import { tick, untrack } from 'svelte';
    import { moveTask, clearDoneTasks, deleteTask, startTask, startSubtask, updateTask } from '$lib/api';
    import { sortByLastMoved } from '$lib/utils/sort-tasks';
    import { appStore, uiStore, dialogStore, updateTaskInBoard, removeTaskFromBoard } from '$lib/stores';
    import { gc, editorRecordRoots } from '$lib/storage';
    import { mergeQueuedUpdate, ancestorInProgress, willConsolidateIntoParent } from '$lib/utils/task-utils';
    import { createStatusLabel } from '$lib/utils/subtask-status';
    import { BOARD_COLUMNS } from '$lib/constants/columns';
    import type { BoardPending } from '$lib/utils/board-pending';
    import { createBulkTaskActions } from '$lib/utils/bulk-task-actions';
    import { columnInViewport, type Span } from '$lib/utils/review-notify';
    import { useMultiSelectActions } from '$lib/composables/use-multi-select-actions.svelte';
    import { useSubtaskHierarchy } from '$lib/composables/use-subtask-hierarchy.svelte';
    import { uiInjector, INJECTION_POINTS } from '$lib/services/ui-injector.svelte';
    import { applyOptimisticLifecycle } from '$lib/services/pause-resume.svelte';
    import { publishColumnTasks, forgetPublishedTasks } from '$lib/extensions/handlers/board';
    import { t } from '$lib/i18n';

    let { tasks, projectId, onAddTask, pending, onDismissPending, onCreateChildTask, onRefreshBoard, onSelectTask, scrollToColumn, boardFocus }: { tasks: Task[]; projectId: string; onAddTask?: () => void; pending?: BoardPending | null; onDismissPending?: () => void; onCreateChildTask?: (parentId: string) => void; onRefreshBoard?: () => void; onSelectTask?: (task: Task) => void; scrollToColumn?: string | null; boardFocus?: { projectId: string; column: string } | null } = $props();

    /** The board renders these in this order; `id` is what {@link getColumnEl} finds a column by. */
    const columns = BOARD_COLUMNS;

    /** labelOf answers the visible label of a status id; the ids themselves are data (see {@link columns}). */
    const statusLabel = createStatusLabel(columns);

    let multiSelectActions = useMultiSelectActions(createBulkTaskActions({
        tasks: () => tasks,
        projectId: () => projectId,
        statusLabel,
        api: {
            deleteTask,
            startTask,
            startSubtask,
            updateTask,
        },
        board: {
            update: (task) => updateTaskInBoard(appStore, task.id, task),
            remove: (taskId) => removeTaskFromBoard(appStore, taskId),
        },
        dialog: dialogStore,
        moveTask: applyMove,
        onRefreshBoard: () => onRefreshBoard?.(),
    }));
    let multiSelect = multiSelectActions.multiSelect;

    $effect(() => {
        untrack(() => multiSelectActions.setup());
    });

    let hierarchy = useSubtaskHierarchy(() => tasks, () => undefined);

    // The stale records a deleted task leaves in IndexedDB are collected here, and nowhere else.
    let gcInitialized = $state(false);
    $effect(() => {
        if (gcInitialized) return;
        if (hierarchy.parentTaskIds.size > 0) {
            gcInitialized = true;
            (async () => {
                const allIds = new Set(tasks.map(t => t.id));
                const roots = editorRecordRoots(appStore.projects, appStore.config?.workspace_dir);
                // An empty project list — the board drawn before the projects landed — declares no record
                // stale, the rule `editorRecordRoots` holds for the buffers beside it.
                const projectIds = new Set(appStore.projects.map(p => p.id));
                await gc(allIds, roots.size ? roots : undefined, projectIds.size ? projectIds : undefined, projectId);
            })().catch(() => {});
        }
    });

    function handleSelectTask(t: Task) {
        onSelectTask?.(t);
        // The URL is written first, so the subscription sees it before the stores change.
        const url = new URL(location.href);
        url.searchParams.set('task', t.id);
        const newUrl = location.pathname + (url.search || '');
        history.pushState(null, '', newUrl);
        // Then the stores are set: the subscription sees the updated URL and skips updateUrl.
        appStore.selectedTask = t;
        uiStore.showCardDetail = true;
    }

    /** Card direction from Settings → Preferences: true = least recently moved on top. */
    const sortOldestFirst = $derived(appStore.config?.sort_oldest_first === true);

    /** columnTasks holds each column's tasks, memoized per column status. */
    const columnTasks = $derived.by(() => {
        const cols: Record<string, Task[]> = { backlog: [], in_progress: [], review: [], done: [] };
        for (const t of tasks) {
            if (hierarchy.consolidatedSubtaskIds.has(t.id)) continue;
            if (!cols[t.status]) cols[t.status] = [];
            cols[t.status].push(t);
        }
        // The newest move is on top unless the preference asks for oldest first; the sort is stable, so
        // unrelated edits never re-rank a card
        for (const status of Object.keys(cols)) {
            cols[status] = sortByLastMoved(cols[status], sortOldestFirst);
        }
        return cols;
    });

    /** getColumnTasks answers the tasks of a column, memoized through columnTasks. */
    function getTasksForColumn(status: string): Task[] {
        return columnTasks[status] || [];
    }

    /** moveTask sends one move and lands the result on the board. It answers false when the server refused. */
    async function applyMove(task: Task, targetStatus: string): Promise<boolean> {
        const optimistic = targetStatus === 'in_progress' && task.execution_state === 'paused'
            ? applyOptimisticLifecycle(projectId, task.id, 'resume', targetStatus)
            : null;
        try {
            const updated = await moveTask(projectId, task.id, targetStatus, optimistic?.scope);
            const willConsolidate = willConsolidateIntoParent(task, tasks, targetStatus);
            if (!willConsolidate) {
                // Merge partial responses into the optimistic row, not the pre-action copy.
                const current = appStore.board?.tasks.find(t => t.id === task.id) ?? task;
                updateTaskInBoard(appStore, task.id, mergeQueuedUpdate(current, updated));
            }
            return true;
        } catch (e) {
            optimistic?.rollback();
            console.error('Failed to move task:', e);
            dialogStore.showToast(t('board.toast.moveFailed', { error: String(e) }), 'error');
            return false;
        }
    }

    async function handleDrop(taskId: string, targetStatus: string) {
        if (!taskId || !targetStatus) return;
        const task = tasks.find(t => t.id === taskId);
        if (!task || task.status === targetStatus) return;
        // Block subtasks from moving to Backlog when an ancestor is In Progress.
        if (targetStatus === 'backlog' && task.parent_task_id && ancestorInProgress(tasks, task.id)) {
            dialogStore.showToast(
                t('board.toast.cannotMoveToStatus', {
                    targetStatus: statusLabel(targetStatus),
                    parentStatus: statusLabel('in_progress'),
                }),
                'error',
            );
            return;
        }
        if (await applyMove(task, targetStatus)) {
            announce(t('board.toast.moved', { status: statusLabel(targetStatus) }));
        }
    }

    async function handleClearDone() {
        const doneTasks = getTasksForColumn('done');
        if (doneTasks.length === 0) return;
        const confirmed = await dialogStore.showConfirm({
            title: t('board.clearDone.title'),
            message: t('board.clearDone.message', { count: doneTasks.length }),
            confirmText: t('board.confirm.delete'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        try {
            await clearDoneTasks(projectId);
            // Board stream WebSocket will push the update
            liveAnnouncement = t('board.clearDone.deleted', { count: doneTasks.length });
        } catch (e) {
            dialogStore.showToast(t('board.clearDone.failed', { error: String(e) }), 'error');
        }
    }

    // The screen-reader live region for board announcements.
    let liveAnnouncement = $state('');
    function announce(message: string) {
        // The text is reset before it is set, so the same announcement is read again.
        liveAnnouncement = '';
        queueMicrotask(() => { liveAnnouncement = message; });
    }

    // Scrolls to a column on mobile, as after a task delete or a close.
    let boardEl: HTMLDivElement | null = null;

    /**
     * The extension frame's home is the anchor — zero-sized, and inside `.board` so a capability can find
     * the board it was mounted in. The frame is mounted into the anchor on attach and torn out when the
     * anchor leaves the DOM. Reading the point version is what re-mounts the frame when the installed set
     * changes; the anchor is what makes the point exist, since `renderSlot` mounts no frame without one.
     */
    function mountBoardFrame() {
        void uiInjector.getPointVersion(INJECTION_POINTS.PROJECT_BOARD);
        return (el: HTMLElement) => {
            uiInjector.refreshSlot(INJECTION_POINTS.PROJECT_BOARD, { component: 'Board', projectId }, el);
            return () => uiInjector.teardownSlot(INJECTION_POINTS.PROJECT_BOARD, el);
        };
    }

    /** A pressed button carries the tasks its column shows, so the frame never reads a board of its own. */
    function publishBoardColumns() {
        return (el: HTMLElement) => {
            const byColumn = columnTasks;
            for (const col of columns) {
                publishColumnTasks(el, col.id, (byColumn[col.id] || []).map(task => ({
                    id: task.id,
                    title: task.title,
                    status: task.status,
                    execution_state: task.execution_state,
                })));
            }
            return () => forgetPublishedTasks(el);
        };
    }

    /** getColumnEl answers the column element of a status id, e.g. 'review' gives the Review column. */
    function getColumnEl(status: string): HTMLElement | null {
        if (!boardEl || !columns.some(c => c.id === status)) return null;
        const el = boardEl.querySelector(`.column[data-column-id="${status}"]`);
        return el instanceof HTMLElement ? el : null;
    }

    /** Whether the Review column of this board is the part of it the person is looking at. */
    function measureReviewColumn() {
        const review = getColumnEl('review');
        if (!boardEl || !review) {
            clearReviewColumnInView();
            return;
        }
        // Both rects are client coordinates, so scrolling moves the column out of the board's box.
        const span = (el: HTMLElement): Span => {
            const box = el.getBoundingClientRect();
            return { start: box.left, end: box.right };
        };
        uiStore.reviewColumnInViewOf = columnInViewport(span(boardEl), span(review)) ? projectId : null;
    }

    function clearReviewColumnInView() {
        if (uiStore.reviewColumnInViewOf === projectId) uiStore.reviewColumnInViewOf = null;
    }

    /**
     * The board's line of sight is measured while the board is on screen: a scroll of the board or a resize
     * of the window moves the Review column, and an unmounted board is nobody's line of sight.
     */
    function watchBoardLineOfSight() {
        return (board: HTMLElement) => {
            measureReviewColumn();
            board.addEventListener('scroll', measureReviewColumn, { passive: true });
            window.addEventListener('resize', measureReviewColumn);
            return () => {
                board.removeEventListener('scroll', measureReviewColumn);
                window.removeEventListener('resize', measureReviewColumn);
                clearReviewColumnInView();
            };
        };
    }

    $effect(() => {
        // A card landing or leaving moves the Review column.
        const _reviewColumn = columnTasks.review;
        measureReviewColumn();
    });

    let hasScrolled = $state(false);
    let lastScrolledTarget = $state<string | null>(null);
    $effect(() => {
        const target = scrollToColumn;
        if (target !== lastScrolledTarget) {
            hasScrolled = false;
            lastScrolledTarget = target ?? null;
        }
        if (!target || !boardEl || hasScrolled) return;
        if (getTasksForColumn(target).length === 0) return;
        hasScrolled = true;
        (async () => {
            await tick();
            const col = getColumnEl(target);
            if (col) {
                col.scrollIntoView({ behavior: 'smooth', inline: 'center', block: 'nearest' });
            }
        })();
    });

    // The board jumps to the landing column after a project switch on mobile. It is used once per project,
    // and skipped when the board is not on screen (a task detail is open).
    let lastFocusedProject: string | null = null;
    $effect(() => {
        const req = boardFocus;
        if (!req || req.projectId !== projectId || req.projectId === lastFocusedProject) return;
        lastFocusedProject = req.projectId;
        (async () => {
            await tick();
            getColumnEl(req.column)?.scrollIntoView({ behavior: 'auto', inline: 'center', block: 'nearest' });
        })();
    });
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<div class="board" bind:this={boardEl} role="region" aria-label={t('board.regionAria')} {@attach watchBoardLineOfSight()} onclick={(e) => { if (e.target === e.currentTarget) multiSelect.clear(); }} onkeydown={(e) => { if (e.key === 'Escape' && multiSelect.hasSelection) multiSelect.clear(); }}>
    <div class="sr-only" aria-live="polite" aria-atomic="true">{liveAnnouncement}</div>
    {#each columns as col (col.id)}
        <Column
            columnId={col.id}
            label={t(col.labelKey)}
            color={col.color}
            tasks={getTasksForColumn(col.id)}
            childrenMap={hierarchy.childrenMap}
            expandedTasks={hierarchy.expandedTasks}
            onToggleExpanded={hierarchy.toggleTaskExpanded}
            onDrop={(taskId: string) => handleDrop(taskId, col.id)}
            canDrop={(taskId: string, colId: string) => {
                const task = tasks.find(t => t.id === taskId);
                if (!task || !task.parent_task_id || colId !== 'backlog') return true;
                return !ancestorInProgress(tasks, task.id);
            }}
            onAddTask={col.id === 'backlog' ? onAddTask : undefined}
            pending={col.id === 'backlog' ? pending : null}
            onDismissPending={onDismissPending}
            onCreateChildTask={onCreateChildTask}
            onClearAll={col.id === 'done' ? async () => { await handleClearDone(); onRefreshBoard?.(); } : undefined}
            onSelect={handleSelectTask}
            {projectId}
            {multiSelect}
            onRefreshBoard={onRefreshBoard}
        />
    {/each}
    <MultiSelectBar
        {multiSelect}
        {tasks}
        onClear={() => multiSelect.clear()}
    />
    <div class="ext-anchor" {@attach mountBoardFrame()} {@attach publishBoardColumns()}></div>
</div>

<style>
    .board {
        display: flex;
        gap: 12px;
        padding: 16px;
        height: 100%;
        overflow-x: auto;
    }

    /* Not a column: out of the flex row and out of the mobile scroll-snap. */
    .ext-anchor {
        position: absolute;
        width: 0;
        height: 0;
        overflow: hidden;
    }



    @media (max-width: 768px) {
        .board {
            overflow-x: auto;
            overflow-y: hidden;
            scroll-snap-type: x mandatory;
            -webkit-overflow-scrolling: touch;
            padding-left: 4vw;
            padding-right: 4vw;
            gap: 8px;
        }
    }
</style>