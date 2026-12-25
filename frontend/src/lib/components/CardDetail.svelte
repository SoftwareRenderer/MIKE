<script lang="ts">
    import { untrack } from 'svelte';
    import type { Task, TaskCommit } from '$lib/types';
    import type { DiffFile, DiffImageSource } from '$lib/types/diff';
    import { appStore, uiStore, dialogStore, updateTaskInBoard, updateTaskAndSelection, removeTaskFromBoard } from '$lib/stores';
    import { streamingTaskStore } from '$lib/stores/streaming-tasks.svelte';
    import { diffStatsStore } from '$lib/stores/diff-stats.svelte';
    import { moveTask, deleteTask, getTaskDiff, getTaskCommits, getDiffFile, clearDoneTasks, stageTaskPaths, getTask, startTask, startSubtask, updateTask } from '$lib/api';
    import type { GitBatchResult } from '$lib/api';
    import { fetchTaskSync } from '$lib/services/task-sync';
    import { applyOptimisticLifecycle } from '$lib/services/pause-resume.svelte';
    import { resyncPlan, type HeldRow } from '$lib/utils/task-sync';
    import { changesEmptyTitle, diffBaseMoved, diffHeadRef, hasAnythingToShow, hasCommittedChanges, hasWorkingChanges, shortRef } from '$lib/utils/diff-base';
    import { enrichRowsWithInlineSegments } from '$lib/utils/diff-parser';
    import { shouldAutoFullscreenDiffEditor } from '$lib/utils/diff-editor-layout';
    import { chatBlurState, chatCollapseState, chatFocusState, chatManualToggleState, chatSendState, type ChatAutoMaximizeRules, type ChatMaximizeState } from '$lib/utils/chat-auto-maximize';
    import { mergeQueuedUpdate, willConsolidateIntoParent } from '$lib/utils/task-utils';
    import { createStatusLabel } from '$lib/utils/subtask-status';
    import { BOARD_COLUMNS } from '$lib/constants/columns';
    import { createBulkTaskActions } from '$lib/utils/bulk-task-actions';
    import { sandboxMountPath, taskWorktreeRoot } from '$lib/utils/path';
            import { confirmDiscardUnsavedEdits } from '$lib/services/unsaved-edits';
    import { clearHighlightCache } from '$lib/utils/highlight-cache';
    import { createTabReturn } from '$lib/composables/use-tab-return';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import { loadAppSetting, saveAppSetting, loadCollapsedSections, saveCollapsedSections } from '$lib/storage';
    import { useBoardDnd } from '$lib/composables/use-board-dnd.svelte';
    import { useSubtaskHierarchy } from '$lib/composables/use-subtask-hierarchy.svelte';
    import { attachTaskDetailKeys } from '$lib/composables/use-task-detail-keys';
    import { effectiveToggleFullscreenKey } from '$lib/utils/keyboard';
    import { DiffCache, diffFilesFromManifest } from '$lib/services/diff-cache.svelte';
    import { t } from '$lib/i18n';
    import TaskChat from './Chat/TaskChat.svelte';
    import ResizeHandle from './ResizeHandle.svelte';
    import CheckpointOverlay from './CardDetail/CheckpointOverlay.svelte';
    import DiffComparison from './CardDetail/DiffComparison.svelte';
    import MobileTabBar from './CardDetail/MobileTabBar.svelte';
    import { useMemoryAlert } from '$lib/composables/use-memory-alert.svelte';
    import { useLazyComponent } from '$lib/composables/use-lazy-component.svelte';
    import { memoryAlertAction, memoryAlertSentences, projectMemoryLimitMB } from '$lib/utils/memory-stats';
    import TaskHeader from './CardDetail/TaskHeader.svelte';
    import BoardOverview from './CardDetail/BoardOverview.svelte';
    import MultiSelectBar from './MultiSelectBar.svelte';
    import EmptyState from './EmptyState.svelte';
    import { useMultiSelectActions } from '$lib/composables/use-multi-select-actions.svelte';

    const diffViewer = useLazyComponent(() => import('./DiffViewer.svelte'));
    const diffEditor = useLazyComponent(() => import('./FileEditor.svelte'));

    let { task, tasks, projectPath, projectName, workspaceDir, sandboxEnabled, fsEventQueue, onClose, onSelectTask, onRefreshBoard, onOpenTerminal, onOpenExplorer, onOpenTask, activeTab = $bindable('chat'), floating = false }: { task: Task; tasks?: Task[]; projectPath?: string; projectName?: string; workspaceDir?: string; sandboxEnabled?: boolean; fsEventQueue?: { op: 'create' | 'delete'; path: string }[]; onClose: (status?: string) => void; onSelectTask?: (task: Task) => void; onRefreshBoard?: () => void; onOpenTerminal?: () => void; onOpenExplorer?: () => void; onOpenTask?: () => void; activeTab?: 'context' | 'chat' | 'diff' | 'checkpoint'; /** Floating task view: narrow mobile-style window (Chat only) fixed at
     *  bottom-right over the current view — no navigation, app stays behind. */
    floating?: boolean } = $props();

    let allTasks = $derived(tasks || appStore.board?.tasks || []);

    const memLimitMB = $derived(projectMemoryLimitMB(appStore.projects.find(p => p.id === task.project_id)));
    const memory = useMemoryAlert(() => task, () => memLimitMB);
    const memAlert = $derived(memory.alert);
    const memAlertAction = $derived(memAlert ? memoryAlertAction(memAlert.alert) : null);

    /**
     * The task view's sections are the board's columns; here the label is also the name in each
     * section's `Expand/Collapse …` tooltip.
     */
    const overviewSections = BOARD_COLUMNS;

    /** Replace-only: a load or a toggle assigns a new `Set`, never an in-place edit, so no proxy is needed. */
    let collapsedSections: Set<string> = $state.raw(new Set());

    loadCollapsedSections().then(ids => { collapsedSections = ids; }).catch(() => {});

    function toggleSection(sectionId: string) {
        const next = new Set(collapsedSections);
        if (next.has(sectionId)) {
            next.delete(sectionId);
        } else {
            next.add(sectionId);
        }
        collapsedSections = next;
        saveCollapsedSections(next).catch(() => {});
    }

    let dnd = useBoardDnd(() => allTasks, () => task.project_id);

    async function handleClearDone(count: number) {
        if (!task.project_id) return;
        const confirmed = await dialogStore.showConfirm({
            title: t('board.clearDone.title'),
            message: t('board.clearDone.message', { count }),
            confirmText: t('board.confirm.delete'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        try {
            await clearDoneTasks(task.project_id);
            // Board stream WebSocket will push the update
        } catch (e) {
            dialogStore.showToast(t('board.clearDone.failed', { error: String(e) }), 'error');
        }
    }

    function getSectionColor(id: string): string {
        return BOARD_COLUMNS.find(c => c.id === id)?.color || 'var(--color-border)';
    }

    /** The column's label in the active language. */
    const statusLabel = createStatusLabel(overviewSections);

    /** The section labels as the overview names them. Built once per language, not once per render: a fresh
     * array per render is a new prop identity for every card in the overview. */
    const sectionLabels = $derived(overviewSections.map(section => ({ id: section.id, label: t(section.labelKey) })));

    let diffCache = new DiffCache({
        getTaskDiff,
        getDiffFile,
        stageTaskPaths,
        enrichRows: enrichRowsWithInlineSegments,
    }, () => task.project_id, () => task.id);
    // For a done task every diff file is shown as "Merged": the staging/unstaging concept does not
    // apply.
    let isDoneTask = $derived(task.status === 'done');
    let stagedFiles = $derived(isDoneTask ? [] : Object.values(diffCache.state.files).filter(f => f.staged && !diffCache.state.untracked[f.path] && hasWorkingChanges(f)));
    let unstagedFiles = $derived(isDoneTask ? [] : Object.values(diffCache.state.files).filter(f => !f.staged && !diffCache.state.untracked[f.path] && hasWorkingChanges(f)));
    let committedFiles = $derived(isDoneTask
        ? Object.values(diffCache.state.files).filter(f => !diffCache.state.untracked[f.path] && hasAnythingToShow(f))
        : Object.values(diffCache.state.files).filter(f => hasCommittedChanges(f)));
    // The staged-changes count TaskChat's ReviewBar button reads, so it stays in sync with the
    // diff panel when a file is staged or unstaged. Committed-but-unmerged files count too, except
    // once the commits are merged into the target branch — then only index changes matter.
    let hasStagedChanges = $derived.by(() => {
        const alreadyMerged = diffStatsStore.get(task.id)?.already_merged ?? false;
        return stagedFiles.length > 0 || (!alreadyMerged && committedFiles.length > 0);
    });
    let unstagedUntracked = $derived(isDoneTask ? [] : Object.entries(diffCache.state.untracked).map(([path, meta]) => ({
        path,
        ...meta,
        file: diffCache.state.files[path] || { path, rows: [], added: 0, removed: 0 },
    })));
    // A worktree exists once the task is initialized (the branch is created by init or start).
    let worktreeExists = $derived(task.worktree_exists || !!task.branch);
    // Opening the terminal, by button or shortcut, initializes the task worktree first; that logic lives
    // in App.svelte's openTerminal().

    let commits: TaskCommit[] = $state.raw([]);
    let baseCommit: TaskCommit | null = $state(null);

    let checkpointDiffOpen = $state(false);
    let checkpointDiffHash = $state(''); // which checkpoint hash is currently shown
    let checkpointDiffBaseRef = $state(''); // what that checkpoint was compared against
    let checkpointDiffLabel = $state(''); // the checkpoint's own words, from the chat band that opened it
    let checkpointDiffFiles: DiffFile[] = $state.raw([]);
    let checkpointDiffLoading = $state(false);
    let checkpointDiffError = $state('');
    /** The overlay's header names both sides, so the panel never shows a comparison it cannot identify. */
    let checkpointDiffRefs = $derived(
        `${shortRef(checkpointDiffBaseRef)} → ${shortRef(checkpointDiffHash)}`,
    );
    // Two-dropdown diff: '' means base ref (original branch), 'working' means working tree
    let diffFrom = $state('');
    let diffTo = $state('working');

    let editingFile = $state<{ path: string; lineNumber: number; displayPath: string } | null>(null);
    let editingFilePath = $derived(editingFile?.path ?? '');
    let editingFileLine = $derived(editingFile?.lineNumber ?? 0);
    let editingFileDisplayPath = $derived(editingFile?.displayPath ?? '');
    let editingTaskId = $derived(task?.id ?? '');
    let editingTaskProjectId = $derived(task?.project_id ?? '');
    let editingBaseRef = $derived(diffCache.state.baseRef ?? '');
    let editorFullscreen = $state(false);
    let diffFullscreen = $state(false);

    // What each half of the diff panel is comparing. The panel can name a binary file but not what it
    // changed *from*, and two identical sides in the viewer would be a lie.
    let diffImageSource = $derived<DiffImageSource>({
        project: task.project_id,
        task: task.id,
        working: { old: 'HEAD' },
        committed: isDoneTask
            ? { old: task.base_commit || undefined, new: task.branch_tip || task.branch || undefined }
            : { old: diffFrom || diffCache.state.baseRef || undefined, new: diffTo === 'working' ? 'HEAD' : diffTo },
    });
    // A checkpoint's tree against the baseline it was compared with.
    let checkpointImageSource = $derived<DiffImageSource>({
        project: task.project_id,
        task: task.id,
        working: { old: checkpointDiffBaseRef || 'HEAD', new: checkpointDiffHash || 'HEAD' },
    });
    let chatMaximize = $state<ChatMaximizeState>({ fullscreen: false, autoMaximized: false });

    function toggleEditorFullscreen() {
        editorFullscreen = !editorFullscreen;
    }

    function toggleDiffFullscreen() {
        diffFullscreen = !diffFullscreen;
    }

    function toggleChatFullscreen() {
        chatMaximize = chatManualToggleState(chatMaximize);
    }

    /** The container root this task's tree is listed by — the name the read route and the explorer both
     *  address it by; '' when the task runs on the host. */
    let containerPath = $derived(sandboxEnabled && projectName ? sandboxMountPath(projectName) : '');

    function resolveFilePath(relativePath: string): string | null {
        if (!task.id) return null;
        if (sandboxEnabled) {
            if (!containerPath) return null;
            return `${containerPath}/${relativePath}`;
        }
        const root = taskWorktreeRoot(workspaceDir || '', task.project_id, task.id);
        return root ? `${root}/${relativePath}` : null;
    }

    let pendingFsEvent = $state<{ op: 'create' | 'delete'; path: string } | null>(null);
    let lastFsQueueLen = $state(0);
    $effect(() => {
        const len = (fsEventQueue || []).length;
        if (len === 0) {
            lastFsQueueLen = 0;
            return;
        }
        if (len > lastFsQueueLen) {
            pendingFsEvent = (fsEventQueue || [])[len - 1];
            lastFsQueueLen = len;
        }
    });

    // Read on click: the column's rendered width decides, not the window's.
    let diffColEl: HTMLDivElement | null = $state(null);

    function handleDiffLineClick(relativePath: string, lineNumber: number) {
        const fullPath = resolveFilePath(relativePath);
        if (!fullPath) return;
        diffEditor.load();

        if (shouldAutoFullscreenDiffEditor(diffColEl?.offsetWidth ?? 0, mobile, uiStore.autoMaximizeCodeViewer)) {
            editorFullscreen = true;
        }
        editingFile = { path: fullPath, lineNumber, displayPath: relativePath };
    }

    /** The section whose whole-section action is running, so only that header spins. */
    let busySection = $state<'staged' | 'unstaged' | null>(null);
    let pendingPaths = $derived(new Set(diffCache.state.pending));
    let stageBusyLabel = $derived(diffCache.state.pending.length > 0 || busySection ? t('diff.stagingBusy') : '');

    /** Reports what git refused. A batch that moved some paths is a result, not an exception. */
    async function reportStageBatch(run: () => Promise<GitBatchResult | null>, stage: boolean) {
        try {
            const answer = await run();
            if (answer && answer.failed.length > 0) {
                dialogStore.showToast(t(stage ? 'git.stageFailed' : 'git.unstageFailed', { count: answer.failed.length, error: answer.failed[0].error }), 'error');
            }
        } catch (e) {
            dialogStore.showToast(String(e), 'error');
        }
    }

    /** Stage or unstage a single file. */
    async function handleStageFile(path: string, stage: boolean) {
        if (!task) return;
        await reportStageBatch(() => diffCache.stagePaths([path], stage), stage);
    }

    /** Stage every tracked file the index does not hold. */
    async function handleStageAll() {
        if (!task || busySection) return;
        busySection = 'unstaged';
        try {
            await reportStageBatch(() => diffCache.stageAll(), true);
        } finally {
            busySection = null;
        }
    }

    /** Unstage every tracked file the index holds. */
    async function handleUnstageAll() {
        if (!task || busySection) return;
        busySection = 'staged';
        try {
            await reportStageBatch(() => diffCache.unstageAll(), false);
        } finally {
            busySection = null;
        }
    }

    function closeDiffEditor(_saved: boolean) {
        editorFullscreen = false;
        editingFile = null;
    }

    function onDiffFromChange(value: string) {
        diffFrom = value;
    }

    function onDiffToChange(value: string) {
        diffTo = value;
    }

    /**
     * "View changes" from a checkpoint band: what this thread had changed by that point, measured from the
     * baseline the Changes panel uses. Cumulative by contract — the snapshot is a tree, so it answers the
     * state as of the band and never the work that came after it. Clicking the same band again closes it.
     */
    async function loadCheckpointDiff(commitHash: string, commitLabel: string) {
        checkpointDiffOpen = true;
        checkpointDiffHash = commitHash;
        checkpointDiffLabel = commitLabel;
        checkpointDiffLoading = true;
        checkpointDiffError = '';
        checkpointDiffBaseRef = '';
        checkpointDiffFiles = [];
        try {
            const result = await getTaskDiff(task.project_id, task.id, { headRef: commitHash || undefined, parsed: true });
            checkpointDiffBaseRef = result.base_ref || '';
            checkpointDiffFiles = diffFilesFromManifest(result);
        } catch (e) {
            // A snapshot that will not read is not a checkpoint with no changes: say which of the two this is.
            checkpointDiffError = String(e);
            checkpointDiffFiles = [];
        }
        checkpointDiffLoading = false;
    }

    async function handleViewChanges(commitHash: string, commitLabel?: string) {
        if (mobile) activeTab = 'checkpoint';
        if (checkpointDiffOpen && checkpointDiffHash === commitHash) {
            closeCheckpointDiff();
            return;
        }
        await loadCheckpointDiff(commitHash, commitLabel || '');
    }

    /**
     * Expand one truncated file inside the checkpoint overlay. The answer comes from the two trees that
     * comparison names — `/diff/file` without refs answers the working tree, and writing those rows here
     * would show later work under the checkpoint's own heading.
     */
    async function expandCheckpointFile(path: string) {
        if (!checkpointDiffHash) return;
        try {
            const data = await getDiffFile(task.project_id, task.id, path, {
                full: true,
                headRef: checkpointDiffHash,
                baseRef: checkpointDiffBaseRef || undefined,
            });
            const rows = data.rows?.length ? enrichRowsWithInlineSegments(data.rows) : [];
            checkpointDiffFiles = checkpointDiffFiles.map(f => f.path === path ? {
                ...f,
                rows,
                added: rows.filter(r => r.variant === 'added').length,
                removed: rows.filter(r => r.variant === 'removed').length,
                truncated: !!data.truncated,
                origAdded: data.origAdded ?? f.origAdded,
                origRemoved: data.origRemoved ?? f.origRemoved,
            } : f);
        } catch {
            // The truncated rows stay on screen; they already say they are partial.
        }
    }

    /** Every piece of the checkpoint view's state. The overlay renders only while `checkpointDiffOpen` is
     * set, and a half-cleared view would keep naming the comparison it no longer shows. */
    function resetCheckpointDiff() {
        checkpointDiffOpen = false;
        checkpointDiffHash = '';
        checkpointDiffLabel = '';
        checkpointDiffError = '';
        checkpointDiffBaseRef = '';
        checkpointDiffFiles = [];
    }

    function closeCheckpointDiff() {
        resetCheckpointDiff();
        if (mobile && activeTab === 'checkpoint') activeTab = 'diff';
    }

    // The task view keeps CardDetail mounted across a task switch, so one effect owns every re-read. The
    // diff is read again when what it answers for moves: the task, and the comparison its columns name.
    let lastDiffReadKey = '';
    $effect(() => {
        const key = `${task.id}|${task.status}|${task.branch}|${worktreeExists}`;
        const was = lastDiffReadKey;
        lastDiffReadKey = key;
        // The first read is the mount effect's; a comparison that has not moved needs no second one.
        if (!was || was === key) return;
        // A different task is a different comparison: the panel starts over rather than carrying another
        // task's rows, commits and chosen base into it.
        if (!was.startsWith(`${task.id}|`)) {
            diffCache.reset();
            commits = [];
            baseCommit = null;
            diffFrom = '';
            diffTo = 'working';
            clearHighlightCache();
        }
        void untrack(() => loadDiff());
    });

    let badge = $derived.by(() => {
        const streaming = streamingTaskStore.has(task.id);
        const state = appStore.board?.tasks.find(t => t.id === task.id)?.execution_state ?? task.execution_state;
        if (streaming || state === 'running') return { text: t('board.badge.running'), color: 'var(--color-status-blue)' };
        if (state === 'pulling_image') return { text: t('board.badge.pullingImage'), color: 'var(--color-status-blue)' };
        if (state === 'paused') return { text: t('board.badge.paused'), color: 'var(--color-status-yellow)' };
        if (state === 'idle' && task.status === 'in_progress') return { text: t('board.badge.pending'), color: 'var(--color-status-orange)' };
        if (state === 'failed') return { text: t('board.badge.failed'), color: 'var(--color-status-red)' };
        return { text: t('board.card.idle'), color: 'var(--color-text-tertiary)' };
    });

    const isMobileCtx = useIsMobile();
    // Floating mode reuses the mobile single-column layout.
    const mobile = $derived(floating || isMobileCtx.isMobile);

    /** Whether the layout can show a pane at all. A column hidden with `class:hidden` still renders what it
     * holds, so the panes a screen cannot reach are gated here: the floating window is chat only, and a phone
     * shows one column at a time. The `/diff` read is not gated — the chat's Commit button counts staged
     * files through it. */
    const contextShown = $derived(!floating && (!mobile || activeTab === 'context'));
    const diffShown = $derived(!floating && (!mobile || activeTab === 'diff' || activeTab === 'checkpoint'));

    /** The chunk waits for the column that draws it; the `/diff` fetch does not — it fills the server's
     * per-task diff cache that `/diff/file` reads. */
    $effect(() => {
        if (!diffShown) return;
        if (!task || (task.status === 'backlog' && !worktreeExists)) return;
        diffViewer.load();
    });

    // The floating window floats over the board, so it keeps its own size even though
    // it shares the mobile layout.
    const chatAutoMaximizeRules = $derived<ChatAutoMaximizeRules>({
        enabled: appStore.config?.auto_maximize_chat_mobile !== false,
        isMobile: isMobileCtx.isMobile,
        floating,
    });

    function handleChatInputFocus() {
        chatMaximize = chatFocusState(chatAutoMaximizeRules, chatMaximize);
    }

    function handleChatInputBlur() {
        chatMaximize = chatBlurState(chatMaximize);
    }

    function handleChatMessageSent() {
        chatMaximize = chatSendState(chatMaximize);
    }

    let hierarchy = useSubtaskHierarchy(() => allTasks, () => task.parent_task_id);

    // Only a task with child subtasks may show the committed-files section as "Merged from Subtasks".
    let hasMergedSubtasks = $derived((hierarchy.childrenMap.get(task.id)?.length ?? 0) > 0);

    let multiSelectActions = useMultiSelectActions(createBulkTaskActions({
        tasks: () => allTasks,
        projectId: () => task.project_id,
        statusLabel,
        api: {
            deleteTask,
            startTask,
            startSubtask,
            updateTask,
        },
        board: {
            update: (updated) => updateTaskInBoard(appStore, updated.id, updated),
            remove: (taskId) => removeTaskFromBoard(appStore, taskId),
        },
        dialog: dialogStore,
        moveTask: applyMove,
        onRefreshBoard: () => onRefreshBoard?.(),
    }));

    /** Send one move and land it on the board overview. */
    async function applyMove(selected: Task, targetStatus: string): Promise<boolean> {
        const optimistic = targetStatus === 'in_progress' && selected.execution_state === 'paused'
            ? applyOptimisticLifecycle(task.project_id, selected.id, 'resume', targetStatus)
            : null;
        try {
            const updated = await moveTask(task.project_id, selected.id, targetStatus, optimistic?.scope);
            if (!willConsolidateIntoParent(selected, allTasks, targetStatus)) {
                const current = appStore.board?.tasks.find(t => t.id === selected.id)
                    ?? (appStore.selectedTask?.id === selected.id ? appStore.selectedTask : selected);
                updateTaskAndSelection(appStore, mergeQueuedUpdate(current, updated));
            }
            return true;
        } catch (err) {
            optimistic?.rollback();
            dialogStore.showToast(t('board.toast.moveFailed', { error: String(err) }), 'error');
            return false;
        }
    }

    let multiSelect = multiSelectActions.multiSelect;

    let columnsRef: HTMLDivElement | null = $state(null);
    const DEFAULT_BOARD_RATIO = 0.22;
    const DEFAULT_CHAT_RATIO = 0.55;
    const MIN_BOARD_RATIO = 0.12;
    const MAX_BOARD_RATIO = 0.40;
    const MIN_CHAT_RATIO = 0.15;
    const MAX_CHAT_RATIO = 0.80;

    let boardRatio = $state(DEFAULT_BOARD_RATIO);
    let chatRatio = $state(DEFAULT_CHAT_RATIO);
    let boardDragStartX = 0;
    let boardDragStartRatio = 0;
    let chatDragStartX = 0;
    let chatDragStartRatio = 0;

    let boardWidth = $derived(`${(boardRatio * 100).toFixed(1)}%`);
    let chatWidth = $derived(`${(chatRatio * (1 - boardRatio) * 100).toFixed(1)}%`);
    // Diff takes full remaining space (checkpoint overlays on top)
    let diffWidth = $derived(`${((1 - chatRatio) * (1 - boardRatio) * 100).toFixed(1)}%`);

    function handleBoardDragStart(_ev: MouseEvent | TouchEvent, startX: number) {
        boardDragStartX = startX;
        boardDragStartRatio = boardRatio;
    }
    function handleBoardDragMove(pointerX: number) {
        if (!columnsRef) return;
        const delta = (pointerX - boardDragStartX) / Math.max(columnsRef.offsetWidth, 1);
        boardRatio = Math.max(MIN_BOARD_RATIO, Math.min(MAX_BOARD_RATIO, boardDragStartRatio + delta));
    }
    function handleBoardDragEnd() {
        saveAppSetting('kanban:detail:boardRatio', boardRatio).catch(() => {});
    }

    function handleChatDragStart(_ev: MouseEvent | TouchEvent, startX: number) {
        chatDragStartX = startX;
        chatDragStartRatio = chatRatio;
    }
    function handleChatDragMove(pointerX: number) {
        if (!columnsRef) return;
        const remaining = Math.max(columnsRef.offsetWidth * (1 - boardRatio), 1);
        const delta = (pointerX - chatDragStartX) / remaining;
        chatRatio = Math.max(MIN_CHAT_RATIO, Math.min(MAX_CHAT_RATIO, chatDragStartRatio + delta));
    }
    function handleChatDragEnd() {
        saveAppSetting('kanban:detail:chatRatio', chatRatio).catch(() => {});
    }

    loadAppSetting('kanban:detail:boardRatio', DEFAULT_BOARD_RATIO).then(v => {
        const val = Number.parseFloat(String(v));
        if (!isNaN(val) && val > 0) boardRatio = val;
    }).catch(() => {});
    loadAppSetting('kanban:detail:chatRatio', DEFAULT_CHAT_RATIO).then(v => {
        const val = Number.parseFloat(String(v));
        if (!isNaN(val) && val > 0) chatRatio = val;
    }).catch(() => {});

    let detailEl: HTMLDivElement | null = null;
    let previousFocus: HTMLElement | null = null;
    let unsubsMultiSelect: (() => void) | null = null;
    let detachKeys: (() => void) | null = null;
    let returnWatcher: { destroy: () => void } | null = null;

    $effect(() => {
        untrack(() => {
        // The element focused before CardDetail opened is remembered, so the close can hand focus back.
        previousFocus = document.activeElement as HTMLElement;
        // The detail panel takes focus, for a keyboard or screen-reader user.
        queueMicrotask(() => detailEl?.focus());
        unsubsMultiSelect = multiSelectActions.setup();

        loadDiff();

        // Escape's ladder, the maximize shortcut and the column navigation live with the DOM they walk;
        // the decisions themselves are the pure resolvers they call.
        detachKeys = attachTaskDetailKeys({
            root: () => detailEl,
            isFloating: () => floating,
            backgroundTaskOpen: () => !!uiStore.floatingTask,
            isMobile: () => mobile,
            activeTab: () => activeTab,
            isEditingFile: () => !!editingFile,
            hasComparison: () => worktreeExists || !!task.branch,
            isCheckpointOpen: () => checkpointDiffOpen,
            isDiffFullscreen: () => diffFullscreen,
            isChatFullscreen: () => chatMaximize.fullscreen,
            hasSelection: () => multiSelect.hasSelection,
            toggleFullscreenKey: () => effectiveToggleFullscreenKey(appStore.config) ?? '',
            collapseDiffFullscreen: () => { diffFullscreen = false; },
            collapseChatFullscreen: () => { chatMaximize = chatCollapseState(); },
            closeCheckpoint: () => closeCheckpointDiff(),
            clearSelection: () => multiSelect.clear(),
            requestClose: () => { void requestClose(); },
            toggleChatFullscreen,
            toggleEditorFullscreen,
            toggleDiffFullscreen,
        });

        // `task_diff_stats` mirrors the diff only while this window keeps running and reading, so a return
        // asks the server what moved.
        returnWatcher = createTabReturn({
            revalidateOnReturn: true,
            onReturn: () => { void reconcileDiff(); },
        });

        });
        return () => {
            unsubsMultiSelect?.();
            returnWatcher?.destroy();
            detachKeys?.();
            // Restore focus to the element that was focused before CardDetail opened
            queueMicrotask(() => previousFocus?.focus());
        };
    });

    $effect(() => {
        diffCache.processStats(diffStatsStore.get(task.id) ?? undefined, diffLoading);
    });

    // A file the person deletes outside a turn is a diff change the stream may never announce: the
    // worktree watcher throttles, and a create with its delete inside one window computes as no change
    // against what the watcher last computed, so it broadcasts nothing. The fs_event names the path, and
    // a row this panel holds for it came from a manifest read, so this is where the panel can learn the
    // file is gone.
    $effect(() => {
        const event = pendingFsEvent;
        if (!event) return;
        const headRef = diffHeadRef(task);
        void diffCache.reconcileDeletion(event, headRef ? { headRef } : {});
    });

    async function handleMove(status: string) {
        if (!task) return;
        const optimistic = status === 'in_progress' && task.execution_state === 'paused'
            ? applyOptimisticLifecycle(task.project_id, task.id, 'resume', status)
            : null;
        try {
            const updated = await moveTask(task.project_id, task.id, status, optimistic?.scope);
            const current = appStore.board?.tasks.find(t => t.id === task.id)
                ?? (appStore.selectedTask?.id === task.id ? appStore.selectedTask : task);
            task = mergeQueuedUpdate(current, updated);
            updateTaskAndSelection(appStore, task);
            if (status === 'done') closeOnDone();
        } catch (e) {
            optimistic?.rollback();
            dialogStore.showToast(t('task.toast.moveFailed', { error: String(e) }), 'error');
        }
    }

    /** requestClose closes the task view, which takes the chat with it, so an open editor is asked about
     *  first. A close that follows a finished action (deleted, moved to Done) does not ask: the screen the
     *  click wanted has already moved. */
    async function requestClose(status?: string): Promise<void> {
        if (!await confirmDiscardUnsavedEdits()) return;
        onClose(status);
    }

    function closeOnDone(): void {
        onClose('done');
    }

    async function handleDelete() {
        if (!task) return;
        const confirmed = await dialogStore.showConfirm({
            title: t('board.deleteTask.title'),
            message: t('board.deleteTask.message'),
            confirmText: t('board.confirm.delete'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        const projectId = task.project_id;
        const taskId = task.id;
        try {
            await deleteTask(projectId, taskId);
            // Fallback refresh in case WebSocket is disconnected
            onRefreshBoard?.();
            onClose(task.status);
        } catch (e) {
            dialogStore.showToast(t('board.toast.deleteFailed', { error: String(e) }), 'error');
        }
    }

    let diffLoading = $state(false);
    // Set when loadDiff() is requested while another load is in flight. The current
    // load finishes, then a reload runs so a thread switch during a slow diff load is
    // not dropped (otherwise the panel stays stale until a manual refresh).
    let diffReloadQueued = $state(false);
    /** The base the diff on screen was drawn against, '' for the working tree. Two bases cannot share one
     * view, so a moved base resets the panel. */
    let loadedHeadRef = '';

    /**
     * loadDiff reloads the full diff. It aborts in-flight delta fetches and resets the overlay state, which
     * is what a thread switch or a task change needs. For a done task it uses branch_tip, so the panel
     * shows the diff of committed changes.
     */
    async function loadDiff() {
        // A backlog task has no worktree unless it came back from an active column.
        if (!task || (task.status === 'backlog' && !worktreeExists)) return;
        if (diffLoading) {
            // A load is in progress; a newer thread switch/task change supersedes it.
            diffReloadQueued = true;
            return;
        }
        resetCheckpointDiff();
        editingFile = null;
        diffFrom = '';
        diffTo = 'working';
        clearHighlightCache();
        diffLoading = true;
        diffReloadQueued = false;
        try {
            // For done tasks, fetch the diff of committed changes: branch_tip (captured at commit time) if
            // there is one, else the branch. `diffHeadRef` owns that rule, and the return path compares
            // against the value written here.
            loadedHeadRef = diffHeadRef(task);
            const diffOptions = loadedHeadRef ? { headRef: loadedHeadRef } : {};
            await Promise.all([loadCommits(), diffCache.loadDiff(() => {}, diffOptions)]);
        } finally {
            diffLoading = false;
            // Apply any pending staged_paths from a WebSocket broadcast that
            // arrived during the load (the effect was blocked by diffLoading).
            const stat = diffStatsStore.get(task.id);
            if (stat) {
                diffCache.applyStagedPaths(stat.staged_paths);
            }
            // If a newer request arrived during the load, it runs now, so the panel answers the latest
            // thread or task.
            if (diffReloadQueued) {
                diffReloadQueued = false;
                void loadDiff();
            }
        }
    }

    /**
     * What this window does about having been elsewhere: ask which part of the view moved, then bring back
     * that part. `taskIsInFlight` read at return time answers "no" in exactly the case that matters — a run
     * that started and finished while the window was elsewhere.
     */
    async function reconcileDiff(): Promise<void> {
        const digest = await fetchTaskSync(task.project_id, task.id);
        // No answer says nothing; the project channel still carries the stats frames.
        if (!digest) return;
        const heldRow: HeldRow = {
            status: task.status,
            executionState: task.execution_state,
            updatedAt: task.updated_at,
            branch: task.branch ?? '',
            branchTip: task.branch_tip ?? '',
            summarizing: task.summarizing,
            mergeConflict: task.has_merge_conflict,
        };
        const verdict = resyncPlan({
            row: heldRow,
            diff: {
                hash: diffCache.tracker.hash ?? '',
                staged: diffStatsStore.get(task.id)?.staged_paths?.length ?? 0,
            },
        }, digest);
        if (!verdict.row && !verdict.diff) return;
        let current = task;
        if (verdict.row) {
            try {
                current = await getTask(task.project_id, task.id);
                updateTaskAndSelection(appStore, current);
            } catch {
                // Unreachable: compare against the row this screen already holds.
            }
        }
        if (diffBaseMoved(loadedHeadRef, current)) {
            void loadDiff();
            return;
        }
        if (verdict.diff) {
            const headRef = diffHeadRef(current);
            await diffCache.refreshManifest(headRef ? { headRef } : {});
        }
    }

    async function loadCommits() {
        if (!task || (task.status === 'backlog' && !worktreeExists)) return;
        try {
            const result = await getTaskCommits(task.project_id, task.id);
            commits = result.commits || [];
            baseCommit = result.base_commit || null;
        } catch (e) {
            commits = [];
            baseCommit = null;
        }
    }

    async function handleExpandDiff(path?: string) {
        if (!task || (task.status === 'backlog' && !worktreeExists)) return;
        try {
            if (path) {
                await expandTruncatedFile(path);
                return;
            }
            // A done task's diff is the committed one, never the working tree; `diffHeadRef` owns that rule.
            const headRef = diffHeadRef(task) || (diffTo === 'working' ? undefined : diffTo) || undefined;
            const baseRef = diffFrom || undefined;
            const result = await getTaskDiff(task.project_id, task.id, { headRef, baseRef, full: true });
            diffCache.updateDiff(result);
        } catch (e) {
        }
    }

    /** Fetch full (un-truncated) rows for a single tracked file. */
    async function expandTruncatedFile(path: string) {
        if (!task) return;
        try {
            await diffCache.expandFile(path);
        } catch (e) {
        }
    }
</script>

    <div class={["task-detail-page", (floating) && 'floating', (editorFullscreen || diffFullscreen) && 'fullscreen', (chatMaximize.fullscreen) && 'chat-fullscreen']} bind:this={detailEl} tabindex="-1" aria-label={t('task.detailAria')}>
        <TaskHeader
            {workspaceDir}
            taskId={task.id}
            {sandboxEnabled}
            {badge}
            {task}
            onClose={requestClose}
            onOpenTerminal={onOpenTerminal}
            onOpenExplorer={onOpenExplorer}
            onOpenTask={onOpenTask}
            {floating}
            onDelete={handleDelete}
        />

        <!-- Stated once above every tab, and it stays until the user acknowledges it. -->
        {#if memAlert}
            <div class="memory-alert-bar" role="alert">
                <span class="memory-alert-text">
                    <span class="memory-alert-title">{t('memory.alert.title')}</span>
                    {#each memoryAlertSentences(memAlert.alert) as line}<span class="memory-alert-line">{line}</span>{/each}
                    {#if memAlertAction}<span class="memory-alert-line">{memAlertAction}</span>{/if}
                </span>
                <button class="memory-alert-dismiss" onclick={() => { void memory.dismiss(); }}>
                    {t('memory.alert.dismiss')}
                </button>
            </div>
        {/if}

        <!-- Mobile Tab Bar (visibility controlled by CSS media query; omitted in
             the floating view — it is chat-only, no column switching) -->
        {#if !floating}
        <MobileTabBar activeTab={activeTab} showCheckpointTab={checkpointDiffOpen} onTabChange={(tab: 'context' | 'chat' | 'diff' | 'checkpoint') => { activeTab = tab; }} />
        {/if}

        <div bind:this={columnsRef} class="columns"  role="region" aria-label={t('task.detailPanelsAria')}>
            <div class={["column column-context", (floating || (mobile && activeTab !== 'context')) && 'hidden']} tabindex="-1" style:width={boardWidth}>
                {#if contextShown}
                <BoardOverview
                    sections={sectionLabels}
                    {allTasks}
                    consolidatedSubtaskIds={hierarchy.consolidatedSubtaskIds}
                    sectionDragState={dnd.sectionDragState}
                    {collapsedSections}
                    currentTask={task}
                    childrenMap={hierarchy.childrenMap}
                    expandedTasks={hierarchy.expandedTasks}
                    {onSelectTask}
                    {onRefreshBoard}
                    onToggleSection={toggleSection}
                    onSectionDragOver={dnd.handleSectionDragOver}
                    onSectionDragLeave={dnd.handleSectionDragLeave}
                    onSectionDrop={dnd.handleSectionDrop}
                    onClearDone={handleClearDone}
                    onToggleExpanded={hierarchy.toggleTaskExpanded}
                    onCreateChildTask={(parentId: string) => { uiStore.creatingChildOf = parentId; uiStore.showCreateTask = true; }}
                    onShowCreateTask={() => uiStore.showCreateTask = true}
                    getColumnColor={getSectionColor}
                    {multiSelect}
                />
                {/if}
            </div>

            {#if !mobile}
                <ResizeHandle
                    ariaLabel={t('task.resizeBoardAgentAria')}
                    onDragStart={handleBoardDragStart}
                    onDragMove={handleBoardDragMove}
                    onDragEnd={handleBoardDragEnd}
                />
            {/if}

            <div class={["column column-chat", (mobile && activeTab !== 'chat') && 'hidden']} style:width={chatWidth}>
                <div style="flex:1;min-height:0">
                    {#key task.id}
                        <TaskChat
                            projectId={task.project_id}
                            taskId={task.id}
                            taskPrompt={task.prompt}
                            taskStatus={task.status}
                            taskExecutionState={task.execution_state}
                            taskSummarizing={task.summarizing}
                            hasStagedChanges={hasStagedChanges}
                            onToggleFullscreen={toggleChatFullscreen}
                            isChatFullscreen={chatMaximize.fullscreen}
                            onChatInputFocus={handleChatInputFocus}
                            onChatInputBlur={handleChatInputBlur}
                            onMessageSent={handleChatMessageSent}
                            onRefreshDiff={(data) => {
                                // Skip update while loadDiff() is in progress to prevent
                                // WS diff_changed events from overwriting the cache mid-read.
                                if (!diffLoading) diffCache.updateDiff(data);
                            }}
                            onMoveTask={handleMove}
                            onTaskDone={closeOnDone}
                            onViewChanges={handleViewChanges}
                            openCheckpointHash={checkpointDiffOpen ? checkpointDiffHash : ''}
                            onReloadDiff={() => {
                                // The chat moved the files under this panel: a thread switch is a different
                                // comparison, a deletion rewinds the worktree, an edit-and-send retires a
                                // fork, and a rewind is not what the worktree watcher reports. Reload it — the
                                // rows held describe a state that no comparison answers, and a cleared panel
                                // stays empty until some unrelated frame arrives.
                                diffCache.reset();
                                void loadDiff();
                            }}
                        />
                    {/key}
                </div>
            </div>

            {#if !mobile}
                <ResizeHandle
                    ariaLabel={t('task.resizeAgentChangesAria')}
                    onDragStart={handleChatDragStart}
                    onDragMove={handleChatDragMove}
                    onDragEnd={handleChatDragEnd}
                />
            {/if}

            <div class={["column column-diff", (floating || (mobile && (activeTab !== 'diff' && activeTab !== 'checkpoint'))) && 'hidden']} tabindex="-1" style:width={diffWidth} bind:this={diffColEl}>
                {#if diffShown}
                <div class="diff-content">
                    {#if editingFile}
                        {#if diffEditor.component}
                            {@const FileEditor = diffEditor.component}
                            <FileEditor
                                mode="diff"
                                filePath={editingFilePath}
                                targetLine={editingFileLine}
                                displayPath={editingFileDisplayPath}
                                projectId={editingTaskProjectId}
                                taskId={editingTaskId}
                                projectPath={projectPath}
                                containerPath={containerPath}
                                workspaceDir={workspaceDir}
                                baseRef={editingBaseRef}
                                pendingFsEvent={pendingFsEvent}
                                onClose={closeDiffEditor}
                                onToggleFullscreen={toggleEditorFullscreen}
                                mobileFullscreen={editorFullscreen}
                                isMobile={mobile}
                                closeOnEscape={!mobile}
                            />
                        {:else}
                            <div class="diff-editor-loading">{t('task.loadingEditor')}</div>
                        {/if}
                    {:else}
                        {#if !checkpointDiffOpen}
                            {#if worktreeExists || task.branch}
                                <DiffComparison
                                    commits={commits}
                                    baseCommit={baseCommit}
                                    diffFrom={diffFrom}
                                    diffTo={diffTo}
                                    isDone={task.status === 'done'}
                                    branchTip={task.branch_tip}
                                    branchName={task.branch}
                                    onFromChange={onDiffFromChange}
                                    onToChange={onDiffToChange}
                                    onToggleFullscreen={toggleDiffFullscreen}
                                    isFullscreen={diffFullscreen}
                                />
                                {#if diffViewer.component}
                                    {@const DiffViewer = diffViewer.component}
                                    <DiffViewer committedFiles={committedFiles} stagedFiles={stagedFiles} unstagedFiles={unstagedFiles} unstagedUntracked={unstagedUntracked} loading={diffLoading} pendingPaths={pendingPaths} busySection={busySection} busyLabel={stageBusyLabel} emptyTitle={changesEmptyTitle(diffCache.state.baseRef ?? '', diffTo)} mergedLabel={isDoneTask ? t('task.diff.merged') : hasMergedSubtasks ? t('task.diff.mergedFromSubtasks') : t('task.diff.committedInTask')} onExpandFile={handleExpandDiff} onExpandUntracked={(path) => { void diffCache.loadUntrackedFile(path); }} onEnsureRows={(path, retry) => { void diffCache.ensureRows(path, retry); }} onLineClick={handleDiffLineClick} onStageFile={handleStageFile} onStageAll={handleStageAll} onUnstageAll={handleUnstageAll} imageSource={diffImageSource} />
                                {:else}
                                    <div class="diff-viewer-loading">{t('task.loadingDiffViewer')}</div>
                                {/if}
                            {:else}
                                <EmptyState class="pane-fill" title={t('task.noChanges')} />
                            {/if}
                        {/if}

                        {#if checkpointDiffOpen}
                            <CheckpointOverlay
                                files={checkpointDiffFiles}
                                loading={checkpointDiffLoading}
                                error={checkpointDiffError}
                                label={checkpointDiffLabel}
                                refs={checkpointDiffRefs}
                                imageSource={checkpointImageSource}
                                onClose={closeCheckpointDiff}
                                onExpandFile={expandCheckpointFile}
                                onRetry={() => { void loadCheckpointDiff(checkpointDiffHash, checkpointDiffLabel); }}
                            />
                        {/if}
                    {/if}
                </div>
                {/if}
            </div>
        </div>

        <MultiSelectBar
            {multiSelect}
            tasks={allTasks}
            onClear={() => multiSelect.clear()}
        />
    </div>

<style>
    .task-detail-page {
        flex: 1;
        display: flex;
        flex-direction: column;
        overflow: hidden;
        height: 100%;
    }
    .memory-alert-bar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 12px;
        padding: 8px 14px;
        background: rgb(from var(--color-status-red) r g b / 0.1);
        border-bottom: 1px solid rgb(from var(--color-status-red) r g b / 0.3);
    }
    .memory-alert-text {
        display: flex;
        flex-wrap: wrap;
        gap: 2px 10px;
        min-width: 0;
    }
    .memory-alert-title {
        color: var(--color-status-red);
        font-size: var(--text-sm);
        font-weight: 600;
    }
    .memory-alert-line {
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
    }
    .memory-alert-dismiss {
        flex-shrink: 0;
        padding: 4px 10px;
        font-size: var(--text-xs);
        color: var(--color-text-primary);
        background: var(--color-surface-3);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        cursor: pointer;
    }
    .memory-alert-dismiss:hover {
        border-color: var(--color-text-tertiary);
    }
    /* Floating task view: narrow mobile-style window over the current view.
       bottom: 44px sits above the editor footer (≈28px) + gap. */
    .task-detail-page.floating {
        position: fixed;
        top: auto;
        right: 16px;
        bottom: 44px;
        width: 480px;
        height: 72vh;
        max-width: calc(100vw - 32px);
        z-index: var(--z-overlay);
        flex: none;
        background: var(--color-surface-1);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-lg);
        box-shadow: var(--shadow-float);
    }
    @media (max-width: 768px) {
        .task-detail-page.floating {
            inset: 0;
            width: 100vw;
            max-width: none;
            height: 100dvh;
            border: none;
            border-radius: 0;
            box-shadow: none;
        }
    }
    /* Chat-only: the visible column must fill the window. Its inline width is
       a 3-column share (e.g. 35%) — a flex item with an explicit width does
       not stretch, and the ≤768px media query below doesn't apply on desktop. */
    .task-detail-page.floating .column:not(.hidden) {
        flex: 0 0 100% !important;
        width: 100% !important;
        min-width: 0;
        border-right: none;
    }
    .columns {
        display: flex;
        flex: 1;
        min-height: 0;
        overflow: hidden;
    }
    .column {
        display: flex;
        flex-direction: column;
        min-height: 0;
        overflow: hidden;
    }
    .column-context {
        display: block;
        overflow: auto;
        flex-shrink: 0;
        border-right: 1px solid var(--color-border);
        background: var(--color-surface-0);
    }
    .column-chat {
        min-width: 0;
        border-right: 1px solid var(--color-border);
    }
    .column-diff {
        min-width: 0;
    }
    .diff-content {
        flex: 1;
        display: flex;
        flex-direction: column;
        min-height: 0;
        overflow: hidden;
        position: relative;
    }
    .diff-content :global(.checkpoint-diff-overlay) {
        position: absolute;
        inset: 0;
        z-index: var(--z-content);
    }
    .column.hidden {
        display: none;
    }

    /* Inset focus ring — the global ring's 2px offset is clipped by .columns. */
    .column-context:focus-visible,
    .column-diff:focus-visible {
        outline-offset: -2px;
    }

    :global(.mobile-tab-bar) {
        display: none !important;
    }

    @media (max-width: 768px) {
        :global(.mobile-tab-bar) {
            display: flex !important;
        }
        .column {
            display: none;
        }
        .column:not(.hidden) {
            display: flex;
            flex: 0 0 100% !important;
            min-width: 100% !important;
            width: 100% !important;
        }
        .column-context:not(.hidden) {
            display: block;
            border-right: none;
        }
        .column-chat {
            border-right: none;
        }
    }

    .task-detail-page.fullscreen {
        position: fixed;
        top: 0;
        left: 0;
        right: 0;
        bottom: 0;
        z-index: var(--z-modal);
        margin: 0;
    }
    .task-detail-page.fullscreen :global(.header),
    .task-detail-page.fullscreen :global(.mobile-tab-bar) {
        display: none !important;
    }
    .task-detail-page.fullscreen .columns {
        height: 100%;
    }
    .task-detail-page.fullscreen :global(.resize-handle) {
        display: none !important;
    }
    .task-detail-page.fullscreen .column-context,
    .task-detail-page.fullscreen .column-chat {
        display: none !important;
    }
    .task-detail-page.fullscreen .column-diff {
        width: 100% !important;
        flex: 1 !important;
        min-width: 100% !important;
    }

    .task-detail-page.chat-fullscreen {
        position: fixed;
        top: 0;
        left: 0;
        right: 0;
        bottom: 0;
        z-index: var(--z-modal);
        margin: 0;
    }
    .task-detail-page.chat-fullscreen :global(.header),
    .task-detail-page.chat-fullscreen :global(.mobile-tab-bar) {
        display: none !important;
    }
    .task-detail-page.chat-fullscreen .columns {
        height: 100%;
    }
    .task-detail-page.chat-fullscreen :global(.resize-handle) {
        display: none !important;
    }
    .task-detail-page.chat-fullscreen :global(.chat-review-bar) {
        display: none !important;
    }
    .task-detail-page.chat-fullscreen :global(.model-selector) {
        display: none !important;
    }
    .task-detail-page.chat-fullscreen .column-context,
    .task-detail-page.chat-fullscreen .column-diff {
        display: none !important;
    }
    .task-detail-page.chat-fullscreen .column-chat {
        width: 100% !important;
        flex: 1 !important;
        min-width: 100% !important;
    }
</style>
