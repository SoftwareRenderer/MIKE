
<script lang="ts">
    import { tick, untrack } from 'svelte';
    import { appStore, uiStore, dialogStore, updateTaskInBoard, removeTaskFromBoard, applyResolvedTasksToBoard } from '$lib/stores';
    import { errorText } from '$lib/utils/error-text';
    import { addInProgress } from '$lib/utils/board-pending';
    import { reviewTotal } from '$lib/utils/review-badge';
    import { t } from '$lib/i18n';
    import Spinner from './Spinner.svelte';
    import EmptyState from './EmptyState.svelte';
    import { isAnyModalOpen } from '$lib/utils/modal-state';
    import { connectionStore } from '$lib/stores/connection.svelte';
    import { sandboxStatsStore } from '$lib/stores/sandbox-stats.svelte';
    import { sandboxNetworkStore } from '$lib/stores/sandbox-network.svelte';
    import { diffStatsStore } from '$lib/stores/diff-stats.svelte';
    import { commitQueueStore } from '$lib/stores/commit-queue.svelte';
    import { taskEventStore } from '$lib/stores/task-events.svelte';
    import { getProjects, getCachedProjects, CloneFailure, getCachedConfig, getBoard, getConfig, deleteProject, createProject, createProjectFolder, cloneProject, createAppStream, getProjectCounts, setOfflineStatus, getOfflineStatus, loadQueue, flushQueueNow, adoptQueue, onQueueFlushed, waitForFlush, applyQueuedActionsToBoard, isFromCache, initTask, updateTask, getDroppedActions, enqueueAction } from '$lib/api';
    import { reconnectBanner } from '$lib/services/reconnect-banner.svelte';
    import { sessionBoot } from '$lib/services/session-boot.svelte';
    import { repoNameFromGitUrl } from '$lib/utils/repo-name';
    import { folderName, taskWorktreeRoot } from '$lib/utils/path';
    import { dragCarriesFiles } from '$lib/utils/file-drop';
    import { resolveBoardLandingColumn, resolveClosedTaskColumn, mergeTaskUpdateIntoBoard } from '$lib/utils/task-utils';
    import { resolveLandingProject } from '$lib/utils/project-landing';
    import { explorerPathRoots, fileWithinRoots } from '$lib/utils/app-link';
    import { urlRouter } from '$lib/services/url-router.svelte';
    import { reviewNotifier } from '$lib/services/review-notifications.svelte';
    import { explorerRecords } from '$lib/services/explorer-records';
    import { configureTaskDeletion, cleanupDeletedTask } from '$lib/services/task-deletion';
    import { openExplorerPaths } from '$lib/services/explorer-core.svelte';
    import { confirmDiscardUnsavedEdits } from '$lib/services/unsaved-edits';
    import { getBoardCache, getBoardCacheEntry, boardCacheKey, doneStatsCacheKey, setBoardCache, removeBoardCache, loadAppSetting, saveAppSetting, gc, editorRecordRoots } from '$lib/storage';
    import { flushBoardMirror, mirrorBoard } from '$lib/services/board-mirror';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import { useKeyboardShortcuts } from '$lib/composables/use-keyboard-shortcuts.svelte';
    import { useBoardArrowNav } from '$lib/composables/use-board-arrow-nav';
    import { createTabReturn } from '$lib/composables/use-tab-return';
    import mikeIcon from '$lib/assets/icons/mike.svg';
    import type { Project, Task, StreamEvent, SandboxMemoryStats, SandboxNetworkStats, DiffStatsEntry, CommitQueueStatus, Board as BoardData } from '$lib/types';
    import CardDetail from './CardDetail.svelte';
    import { setAppStreamRef } from '$lib/stream-ref';
    import { extensionManager } from '$lib/services/extension-manager.svelte';
    import { storageStatus } from '$lib/services/storage-usage.svelte';
    import { updateCheck } from '$lib/services/update-check.svelte';
    import { useLazyComponent } from '$lib/composables/use-lazy-component.svelte';
    import UpdateDot from './UpdateDot.svelte';
    const LAST_PROJECT_KEY = 'lastProjectId';

    import CreateTaskModal from './CreateTaskModal.svelte';
    import EditTaskModal from './Card/EditTaskModal.svelte';
    import ConfigModal from './ConfigModal.svelte';
    import StatsModal from './StatsModal.svelte';
    import Board from './Board.svelte';
    import FileBrowser from './FileBrowser.svelte';
    import Toast from './Toast.svelte';
    import ConfirmationDialog from './ConfirmationDialog.svelte';
    import DeleteProjectDialog from './DeleteProjectDialog.svelte';
    import CommitDialog from './Chat/CommitDialog.svelte';
    import CompressContextDialog from './Chat/CompressContextDialog.svelte';
    import LoginModal from './LoginModal.svelte';
    import SandboxConfigModal from './SandboxConfigModal.svelte';
    import ExplorerView from './ExplorerView.svelte';
    import TaskExplorerView from './TaskExplorerView.svelte';
    import Sidebar from './App/Sidebar.svelte';
    import TopBar from './App/TopBar.svelte';
    import LocaleOffer from './LocaleOffer.svelte';

    const terminalPanel = useLazyComponent(() => import('./TerminalPanel.svelte'));

    /**
     * openTerminal opens the project terminal, from the terminal button or the open-terminal shortcut.
     * With the task detail open, the task's worktree is created first when it does not exist.
     */
    async function openTerminal(): Promise<void> {
        terminalPanel.load();
        const task = appStore.selectedTask;
        if (uiStore.showCardDetail && task && !task.worktree_exists && !task.branch) {
            try {
                await initTask(task.project_id, task.id);
            } catch (e) {
                console.error('[terminal] Failed to initialize task:', e);
                return;
            }
        }
        uiStore.showTerminal = true;
    }

    function getProjectAbbr(name: string): string {
        const words = name.split(/[-_\s]+/).filter(Boolean);
        if (words.length >= 2) {
            return (words[0][0] + words[1][0]).toUpperCase();
        }
        return name.slice(0, 2).toUpperCase();
    }

    function computePageTitle(): string {
        const project = appStore.selectedProject;
        if (!project?.name) return t('app.title.default');
        const name = project.name;
        if (urlRouter.terminalOnly) return t('app.title.terminal', { name });
        const reviewCount = projectCounts[project.id]?.review ?? 0;
        if (reviewCount > 0) {
            return t('app.title.review', { name, count: reviewCount });
        }
        for (const [pid, counts] of Object.entries(projectCounts)) {
            if (pid === project.id || !counts.review) continue;
            const other = appStore.projects.find(p => p.id === pid);
            return `${name} | 🟡 ${other?.name || pid}`;
        }
        return name;
    }

    // The screen holds no copy of this: the store is the collapsed state, and a write below goes to it.
    let collapsed = $derived(appStore.sidebarCollapsed);
    let appStream: ReturnType<typeof createAppStream> | null = $state(null);
    let currentBoardSource: 'live' | 'mirror' | null = $state(null);
    let taskDeletionTail: Promise<void> = Promise.resolve();
    let visibilityRetryTimer: ReturnType<typeof setTimeout> | null = null; // retry refresh after network stabilizes

    /**
     * Put a board on screen, if the project it was fetched for is still the one being looked at. Each
     * async board path captures the id before its awaits and hands it here, so a response for a project
     * the person switched away from cannot replace the board on screen.
     *
     * `'live'` is a board the server answered, so it is mirrored and resets the age line. `'mirror'`
     * keeps the age it carries and gets this browser's queued writes replayed onto it.
     */
    function applyBoard(board: BoardData, projectId: string, source: 'live' | 'mirror'): boolean {
        if (!board || appStore.selectedProject?.id !== projectId) return false;
        currentBoardSource = source;
        if (source === 'live') {
            mirrorBoard(projectId, board);
            reconnectBanner.lastSyncedAt = Date.now();
            appStore.board = board;
            return true;
        }
        const withQueue = applyQueuedActionsToBoard(board.tasks || [], projectId);
        appStore.board = { ...board, tasks: withQueue };
        return true;
    }

    /** Sweep project-scoped records from an authoritative, non-empty project list. */
    function sweepDeletedProjects(projects: Project[]): void {
        const workspaceDir = appStore.config?.workspace_dir;
        if (!workspaceDir || projects.length === 0) return;
        const roots = editorRecordRoots(projects, workspaceDir);
        const projectIds = new Set(projects.map(project => project.id));
        void gc(roots.size ? roots : undefined, projectIds.size ? projectIds : undefined).catch(() => {});
    }

    /** A board the fetch answered from the mirror is a mirror landing: same age rule, same replay. */
    function boardSource(board: BoardData): 'live' | 'mirror' {
        return isFromCache(board) ? 'mirror' : 'live';
    }

    /** The counts frame is the arrival signal for projects whose board is not on screen. */
    function applyProjectCounts(counts: Record<string, { backlog: number; in_progress: number; review: number }>) {
        projectCounts = counts;
        reviewNotifier.observeCounts(counts);
    }

    $effect(() => {
        // The board on screen tells the notifier which Review cards the person can already see. Only a
        // live reading may drive the explorer janitor; a mirror can repeat stale statuses.
        const board = appStore.board;
        const projectId = appStore.selectedProject?.id;
        if (!board || !projectId) {
            reviewNotifier.clearBoard();
            return;
        }
        reviewNotifier.observeBoard(projectId, board.tasks || []);
        if (currentBoardSource === 'live') explorerRecords.observeBoard(projectId, board.tasks || []);
    });

    $effect(() => {
        // What the person opens, and which Review column they are looking at, is them having seen it.
        const openTaskId = appStore.selectedTask?.id || uiStore.floatingTask?.taskId || null;
        reviewNotifier.observeAttention(openTaskId, uiStore.reviewColumnInViewOf);
    });

    /**
     * Every Settings opener goes through here. The update dot decides which tab the modal opens on, so
     * the mark on the control leads to the row that explains it rather than to the provider list.
     */
    function openSettings(): void {
        uiStore.openSettings(updateCheck.dot === 'none' ? null : 'about');
    }

    let projectCounts: Record<string, { backlog: number; in_progress: number; review: number }> = $state({});
    // Cached done-task diff stats, keyed "<projectId>:<taskId>". Done-task diffs are immutable (pinned
    // BaseCommit..BranchTip), so entries persist in IndexedDB across sessions: on project subscribe they
    // are declared via known_stats and the server skips re-sending the stats frame.
    let doneStatsCache: Record<string, { updated_at: string; stats: DiffStatsEntry }> = $state({});
    let boardRefreshPending = false; // deduplicate rapid refreshBoard calls
    let showFileBrowserVal = $state(false);
    /** The terminal screen's target: the prepared "<projectId>:<taskId>", and whether creating that task's worktree failed. */
    let terminalScreen = $state<{ key: string; failed: boolean }>({ key: '', failed: false });

    /**
     * The terminal-only screen prepares its own target: the project must be on screen, and a task
     * terminal needs the worktree, which the board's terminal button also creates before it opens.
     */
    $effect(() => {
        if (!urlRouter.terminalOnly) {
            terminalScreen = { key: '', failed: false };
            return;
        }
        const project = appStore.selectedProject;
        if (!project) return;
        const wantsTask = urlRouter.task !== '';
        const task = wantsTask ? appStore.selectedTask : null;
        if (wantsTask && !task) return;
        const key = project.id + ':' + (task?.id ?? '');
        if (terminalScreen.key === key) return;
        void openTerminalScreen(key, project.id, task);
    });

    async function openTerminalScreen(key: string, projectId: string, task: Task | null): Promise<void> {
        terminalPanel.load();
        if (task && !task.worktree_exists && !task.branch) {
            try {
                await initTask(projectId, task.id);
            } catch {
                terminalScreen = { key, failed: true };
                return;
            }
        }
        terminalScreen = { key, failed: false };
    }
    let cardDetailActiveTab = $state<'context' | 'chat' | 'diff' | 'checkpoint'>('chat');
let scrollToColumn = $state<string | null>(null); // column to scroll to on mobile after task delete
    // Mobile: column the board jumps to after switching project, keyed by project id.
    let boardFocus = $state<{ projectId: string; column: string } | null>(null);
    let fsEventQueue = $state<Array<{ op: 'create' | 'delete'; path: string }>>([]);
    let addProjectError = $state('');
    let currentBranch = $state('');
    let mobileMenuOpen = $state(false);

    // Keyboard shortcuts (Settings → Preferences): the create-task shortcut is
    // active only on the visible board; the open-terminal shortcut is active
    // on every page with a terminal button (board, task detail, explorers).
    function boardShortcutsEnabled(): boolean {
        return (
            !!appStore.selectedProject &&
            !urlRouter.terminalOnly &&
            !(uiStore.showCardDetail && appStore.selectedTask) &&
            !urlRouter.explorerOpen &&
            !urlRouter.taskExplorerOpen &&
            !isAnyModalOpen()
        );
    }
    function terminalShortcutEnabled(): boolean {
        return !!appStore.selectedProject && !urlRouter.terminalOnly && !isAnyModalOpen();
    }
    /** What the backlog column's add slot holds: the bar of an add in flight, or nothing. */
    const boardPending = $derived(addInProgress(appStore.projects, appStore.selectedProject?.id));
    useKeyboardShortcuts({
        isEnabled: boardShortcutsEnabled,
        onCreateTask: () => {
            // The button is not offered for a project the server has never seen, and neither is the key.
            if (boardPending) return;
            uiStore.creatingChildOf = null;
            uiStore.showCreateTask = true;
        },
        isTerminalEnabled: terminalShortcutEnabled,
        onOpenTerminal: () => { void openTerminal(); },
    });
    // Arrow-key navigation between board cards (same gate as the shortcuts above).
    useBoardArrowNav({ isEnabled: boardShortcutsEnabled });

    let hasProviders = $derived(!!appStore.config?.providers?.length);
    let pageTitle = $derived(computePageTitle());
    let reviewCount = $derived(reviewTotal(projectCounts));

    const isMobileCtx = useIsMobile();

    // The store's own answer is written through to storage whenever it changes, from anywhere.
    $effect(() => {
        appStore.persistSidebarCollapsed();
    });

    // A task's frames belong to the chat that reads it: `TaskChat` takes and releases the key. `docs/reconnection.md`

    /** The paths the address bar may name as `file` for this project and task. `null` when no project is
     *  known to judge against; an address naming no project means the one on screen. */
    function explorerRootsFor(projectId: string, taskId: string): string[] | null {
        const project = projectId
            ? appStore.projects.find(p => p.id === projectId) ?? (projectId === appStore.selectedProject?.id ? appStore.selectedProject : null)
            : appStore.selectedProject;
        if (!project) return null;
        return explorerPathRoots({
            projectPath: project.path, projectName: project.name,
            sandboxEnabled: !!project.sandbox_enabled, workspaceDir: appStore.config?.workspace_dir,
            projectId: project.id, taskId: taskId || undefined,
        });
    }

    // The router writes the address bar but holds no project list, so the shell hands it the answer.
    urlRouter.declareFileRoots(explorerRootsFor);

    async function handlePopState() {
        // The address the screen is showing. urlRouter.read() overwrites those fields, so they are taken
        // first: a refused traversal writes this address back.
        const shown = {
            project: urlRouter.project, task: urlRouter.task,
            view: urlRouter.view, file: urlRouter.file,
        };
        const url = urlRouter.read();
        // A traversal cannot be cancelled, so it is answered after the fact: a refusal writes the previous
        // address back and keeps the chat, and an acceptance falls through to the restore below, which removes
        // it. A thread change is excluded — TaskChat's handleThreadSwitch asks about those.
        if (uiStore.showCardDetail && appStore.selectedTask
            && (url.project !== shown.project || url.task !== shown.task || url.view !== shown.view)
            && !await confirmDiscardUnsavedEdits()) {
            urlRouter.write(shown, true, true);
            return;
        }
        const projectId = url.project;
        const taskId = url.task;
        urlRouter.acceptFile(url.file, explorerRootsFor(projectId, taskId) ?? []);

        if (!projectId && appStore.selectedProject) {
            const landing = await landingProject();
            if (landing) {
                await selectProject(landing, false);
                window.dispatchEvent(new CustomEvent('urlchanged'));
                return;
            }
            clearProjectScreen();
            window.dispatchEvent(new CustomEvent('urlchanged'));
            return;
        }

        // If URL specifies a different project, switch to it
        if (projectId && appStore.selectedProject && projectId !== appStore.selectedProject.id) {
            const targetProject = appStore.projects.find(p => p.id === projectId);
            if (targetProject) {
                await selectProject(targetProject, false);
                // After board loads, restoreTaskFromUrl will handle the task
                window.dispatchEvent(new CustomEvent('urlchanged'));
                return;
            }
        }

        if (taskId) {
            const task = appStore.tasks.find(t => t.id === taskId);
            if (task) {
                appStore.selectedTask = task;
                uiStore.showCardDetail = true;
            }
        } else {
            // Scroll to the task's column when going back via browser back button
            const prevTask = appStore.selectedTask;
            if (prevTask) scrollToColumn = prevTask.status;
            appStore.selectedTask = null;
            uiStore.showCardDetail = false;
        }
        // Restore explorer view (and Review Changes panel) from URL
        urlRouter.applyView();
        // Notify child components (e.g., TaskChat) that the URL changed
        window.dispatchEvent(new CustomEvent('urlchanged'));
    }

    // Component-scoped — the navigation the browser reports is the app's, not one element's.
    $effect(() => {
        window.addEventListener('popstate', handlePopState);
        return () => window.removeEventListener('popstate', handlePopState);
    });

    /**
     * Put the task's explorer in the shared slot (the task view and both
     * explorers occupy one place) and mirror it in the URL.
     */
    function openTaskExplorer(): void {
        const project = appStore.selectedProject;
        const task = appStore.selectedTask;
        if (!project || !task) return;
        urlRouter.openTaskExplorer(project.id, task.id);
    }

    /**
     * Open one task's explorer from a screen that knows only its id. A write is not a navigation: it marks the
     * address it wrote as already seen, so `restoreTaskFromUrl` has to select the task.
     */
    async function openTaskExplorerForTask(projectId: string, taskId: string): Promise<void> {
        if (!await confirmDiscardUnsavedEdits()) return;
        urlRouter.write({ project: projectId, task: taskId, view: 'task-explorer', file: null }, false, true);
        fsEventQueue = [];
        await restoreTaskFromUrl();
    }

    /** Closing writes the task detail's own address, so the detail has to follow the write.
     *  `docs/link-rows.md → What a close lands on`. */
    function closeTaskExplorer(): void {
        const project = appStore.selectedProject;
        const task = appStore.selectedTask;
        if (!project || !task) return;
        urlRouter.write({ project: project.id, task: task.id, view: null, file: null }, false, true);
        uiStore.showCardDetail = !urlRouter.applyView();
        fsEventQueue = [];
    }

    async function routeDefinitionJump(event: Event): Promise<void> {
        const detail = (event as CustomEvent<{ path: string; line?: number; taskId?: string }>).detail;
        // Project jumps are heard by the project explorer, which owns the only
        // editor that can issue one.
        if (!detail?.taskId) return;
        // Not the selected task — nothing here knows how to open that file.
        if (detail.taskId !== appStore.selectedTask?.id) return;
        // The task explorer is showing: its own listener already has this event.
        if (urlRouter.taskExplorerOpen) return;
        openTaskExplorer();
        await tick();
        window.dispatchEvent(new CustomEvent('open-file', { detail }));
    }

    // Component-scoped — the whole app answers an open-file request, whichever element is on screen.
    $effect(() => {
        const handler = (event: Event) => void routeDefinitionJump(event);
        window.addEventListener('open-file', handler);
        return () => window.removeEventListener('open-file', handler);
    });

    /** One app stream per page: a second one leaves the first open and unreachable to close. */
    function closeAppStream(): void {
        if (!appStream) return;
        appStream.close();
        appStream = null;
    }

    /** Open the one app stream this page holds. `mirror` is the offline screen's own: its task handlers
     *  stay silent, because a mirrored board has no live task to follow. */
    function openAppStream(mode: 'live' | 'mirror'): void {
        if (mode === 'mirror') {
            appStream = createAppStream({
                onProjectCounts: (counts) => { applyProjectCounts(counts); },
                onStorageUsage: (usage) => { storageStatus.update(usage); },
                onTaskSpace: (projectId, figure) => { storageStatus.updateTasks(projectId, figure); },
                onRefresh: () => refreshBoard(),
                onDiffStats: () => {},
                onBranch: (branch) => { currentBranch = branch; },
                onFsEvent: () => {},
                onTaskUpdated: () => {},
                onTaskDeleted: () => {},
                onCommitStatus: () => {},
                onTaskEvent: () => {},
                ...reconnectBanner.handlers,
                onExtensionChange: handleExtensionChange,
            });
            setAppStreamRef(appStream);
            return;
        }
        appStream = createAppStream({
            onProjectCounts: (counts) => {
                applyProjectCounts(counts);
            },
            onStorageUsage: (usage) => {
                storageStatus.update(usage);
            },
            onTaskSpace: (projectId, figure) => {
                storageStatus.updateTasks(projectId, figure);
            },
            onRefresh: () => refreshBoard(),
            onDiffStats: (task_id, hash, files_n, untracked_n, untracked_lines, tracked_add, tracked_del, file_hashes, removed_files, staged_paths, has_committed_changes, already_merged) => {
                const additions = tracked_add + (untracked_lines || 0);
                const deletions = tracked_del;
                const stats: DiffStatsEntry = { hash: hash || '', files: files_n, additions, deletions, untracked_n: untracked_n || 0, file_hashes, removed_files, staged_paths, has_committed_changes, already_merged };
                diffStatsStore.set(task_id, stats);
                // persist dont-task stats
                const t = appStore.tasks.find(x => x.id === task_id);
                const project = appStore.selectedProject;
                if (t && t.status === 'done' && project && t.updated_at) {
                    const key = `${project.id}:${task_id}`;
                    doneStatsCache[key] = { updated_at: t.updated_at, stats };
                    setBoardCache(doneStatsCacheKey(project.id, task_id), doneStatsCache[key]).catch(() => {});
                }
            },
            onBranch: (branch) => {
                currentBranch = branch;
                if (branch && !urlRouter.explorerOpen) urlRouter.restoreProjectExplorer();
            },
            onFsEvent: (op, path) => {
                if (urlRouter.explorerOpen || urlRouter.taskExplorerOpen || (uiStore.showCardDetail && appStore.selectedTask)) {
                    fsEventQueue = [...fsEventQueue, { op, path }];
                }
            },
            onTaskUpdated: (updatedTask: Task) => {
                // Leaving Done invalidates the cached done-diff stats (the task
                // is about to accumulate new work) — whichever project is on screen,
                // since the cache is keyed by project and task.
                if (updatedTask.status !== 'done' && updatedTask.project_id) {
                    const key = `${updatedTask.project_id}:${updatedTask.id}`;
                    if (doneStatsCache[key]) {
                        const next = { ...doneStatsCache };
                        delete next[key];
                        doneStatsCache = next;
                        removeBoardCache(doneStatsCacheKey(updatedTask.project_id, updatedTask.id)).catch(() => {});
                    }
                }
                const board = appStore.board;
                if (!board) return;
                const merged = mergeTaskUpdateIntoBoard(board.tasks || [], updatedTask, appStore.selectedProject?.id ?? '');
                if (!merged) return;
                appStore.board = { ...board, tasks: merged };
                // A frame from this connection is server-answered state, so the mirror and the age line
                // follow it.
                const project = appStore.selectedProject;
                if (project) {
                    mirrorBoard(project.id, { tasks: merged });
                    reconnectBanner.lastSyncedAt = Date.now();
                }
                if (appStore.selectedTask?.id === updatedTask.id) {
                    appStore.selectedTask = updatedTask;
                }
            },
            onTaskDeleted: (task_id: string, project_id?: string) => {
                const selected = appStore.selectedProject;
                const task = appStore.tasks.find(t => t.id === task_id);
                // Do not infer project scope from a matching card in an unscoped frame.
                const cleanupProjectId = project_id || undefined;
                if (cleanupProjectId) {
                    // Serialize cleanup and queue adoption so an older read cannot overwrite a newer queue.
                    taskDeletionTail = taskDeletionTail.then(async () => {
                        await cleanupDeletedTask(cleanupProjectId, task_id);
                        await adoptQueue();
                    }).catch(() => {});
                    sandboxStatsStore.remove(task_id);
                    diffStatsStore.remove(task_id);
                }

                const onCurrentBoard = !!selected && !!cleanupProjectId && !!task && selected.id === cleanupProjectId;
                if (onCurrentBoard) {
                    removeTaskFromBoard(appStore, task_id);
                    mirrorBoard(selected.id, { tasks: appStore.tasks });
                    reconnectBanner.lastSyncedAt = Date.now();
                }
                if (cleanupProjectId) sandboxNetworkStore.remove(task_id);
                if (onCurrentBoard && appStore.selectedTask?.id === task_id) clearTaskDetail();
                if (cleanupProjectId) {
                    const key = `${cleanupProjectId}:${task_id}`;
                    if (doneStatsCache[key]) {
                        const next = { ...doneStatsCache };
                        delete next[key];
                        doneStatsCache = next;
                        removeBoardCache(doneStatsCacheKey(cleanupProjectId, task_id)).catch(() => {});
                    }
                }
            },
            onCommitStatus: (task_id: string, status: CommitQueueStatus) => {
                const project = appStore.selectedProject;
                // The frame names no project, so the board on screen decides whether the task belongs to
                // it — the slot is one per project, and another project's task would occupy it.
                if (project && appStore.tasks.some(t => t.id === task_id)) {
                    commitQueueStore.report(project.id, task_id, status);
                }
            },
            onTaskEvent: (task_id: string, event: StreamEvent) => {
                if (event.type === 'sandbox_stats') {
                    // Sandbox memory stats live in their own store (keyed by
                    // task) — not in the single-slot task event store.
                    sandboxStatsStore.set(task_id, event.data as SandboxMemoryStats);
                    return;
                }
                if (event.type === 'sandbox_network_stats') {
                    sandboxNetworkStore.set(task_id, event.data as SandboxNetworkStats);
                    return;
                }
                const floatingId = uiStore.floatingTask?.taskId;
                if ((appStore.selectedTask && appStore.selectedTask.id === task_id) ||
                    (floatingId && floatingId === task_id)) {
                    taskEventStore.publish({ task_id, ...event });
                }
            },
            ...reconnectBanner.handlers,
            onProjectPorts: (ports) => {
                appStore.projectTerminalPorts = ports;
            },
            onExtensionChange: handleExtensionChange,
        }, {
            // Declares which done-task stats this browser already has, so the server can skip
            // re-sending them on (re)subscribe.
            getKnownStats: (projectId: string) => {
                const prefix = projectId + ':';
                const known: Record<string, string> = {};
                for (const [key, entry] of Object.entries(doneStatsCache)) {
                    if (key.startsWith(prefix)) {
                        known[key.slice(prefix.length)] = entry.updated_at;
                    }
                }
                return known;
            },
        });
        setAppStreamRef(appStream);
    }

    function reportRefusedWrites(): void {
        const dropped = getDroppedActions();
        const finalization = dropped.find(action => action.type === 'finalizeCreateTask');
        if (finalization) {
            dialogStore.showToast(t('app.task.finalizeFilesFailed'), 'error', undefined, {
                label: t('app.task.retryFiles'),
                run: () => {
                    void enqueueAction({ type: 'finalizeCreateTask', params: finalization.params })
                        .then(() => flushQueueNow());
                },
            });
            return;
        }
        if (dropped.length === 0) return;
        dialogStore.showToast(t('api.queueRejected', { count: dropped.length }), 'error');
    }

    /** Replays this browser's queued writes, then reads projects, the board, the config and the counts,
     * and puts them on screen. In `mirror` mode nothing here waits on the network, and the mirror stream's
     * own reconnect is what brings live data back. */
    async function loadAppData(mode: 'live' | 'mirror') {
        const mirrored = mode === 'mirror';
        try {
            await loadQueue();
            // The queue is flushed over HTTP at once, without waiting for the WebSocket to connect.
            flushQueueNow();
            onQueueFlushed((_optimisticIds, resolvedTasks) => {
                // Replace optimistic tasks with their latest real state
                // resolvedTasks has: optimisticId → createTask result, AND realId → latest update (start/move/etc.)
                applyResolvedTasksToBoard(appStore, resolvedTasks);
                sessionBoot.servingFromCache = false;
                reportRefusedWrites();
            });
            // Config answers for the server and counts for every project, so neither queues behind a board
            // it has nothing to do with. Both are *delivered* where they were delivered before, after the
            // board landed: the Review ledger reads counts in the order it is told about them, and the
            // board on screen is what makes a rise on this project explainable
            // (`docs/notifications.md → The ledger`).
            const configRead = (mirrored ? getCachedConfig() : getConfig()).catch(() => null);
            const projsRead = mirrored ? getCachedProjects() : getProjects();
            // Counts have no mirror, so offline there is nothing to read them from.
            const countsRead = mirrored ? Promise.resolve(null) : getProjectCounts().catch(() => null);
            const projs = (await projsRead) ?? [];
            appStore.projects = projs;
            if (appStore.projects.length > 0) {
                const targetProject = (urlRouter.project ? appStore.projects.find(p => p.id === urlRouter.project) : null)
                    ?? await landingProject();
                if (targetProject) {
                    await selectProject(targetProject, false, { cached: mirrored });
                }
                // The landing replayed this project's queued writes already; a second pass opens a
                // second card.
                sessionBoot.servingFromCache = isFromCache(projs);
            }
            // Best-effort each: a server that answers one and not the other still paints what it can.
            const c = await configRead;
            if (c) appStore.config = c;
            if (!mirrored && !isFromCache(projs)) {
                sweepDeletedProjects(projs);
            }
            const counts = await countsRead;
            if (counts) applyProjectCounts(counts);
        } catch (e) {
            console.error('Failed to load:', e);
        }
        // Mark initial load as done. Reconnects now trigger silentRefresh()
        // to pick up changes that occurred while offline.
        reconnectBanner.initialLoadComplete = true;
        // One release pass per boot, from the one place both boot paths land on; `start()` guards
        // itself, so a path that runs twice costs nothing. Its opt-in question cannot interrupt the
        // loading screen, because it is asked only after the status read and the stamp read behind it.
        // Nothing leaves the process until that question is answered yes.
        void updateCheck.start();
    }

    /** What the boot may ask of this page. It runs before the mount effect opens any stream, so the first
     *  session check already finds its hooks in place. */
    sessionBoot.configure({
        closeStream: closeAppStream,
        openStream: openAppStream,
        loadAppData,
    });

    $effect(() => {
        untrack(() => {
            configureTaskDeletion(() => ({
                workspaceDir: appStore.config?.workspace_dir || '',
                heldPaths: openExplorerPaths(),
            }));
            void sessionBoot.boot();
        });
    });

    // What this window missed comes back over HTTP: the per-connection event buffer is gone once the
    // socket drops.
    function reconcileAfterAbsence(): void {
        appStream?.reconnectNow();
        // The notices a sibling window sent while this one slept never arrived, and its pending rows are the
        // shared record's.
        void adoptQueue();
        refreshBoard().catch(() => {
            if (visibilityRetryTimer) return; // already retrying
            visibilityRetryTimer = setTimeout(() => {
                visibilityRetryTimer = null;
                refreshBoard().catch(() => {}); // give up after second attempt
            }, 1000);
        });
    }

    const returnWatcher = createTabReturn({
        mayBeBehind: () => true,
        msSinceFrame: () => appStream?.msSinceFrame() ?? null,
        msSinceUnpainted: () => appStream?.msSinceUnpainted() ?? null,
        onReturn: reconcileAfterAbsence,
    });

    // Browser network signals. 'offline' queues writes at once; 'online' lifts that and skips the
    // reconnect backoff.
    function handleBrowserOffline() {
        setOfflineStatus(true);
    }
    function handleBrowserOnline() {
        setOfflineStatus(false);
        appStream?.reconnectNow();
    }
    window.addEventListener('online', handleBrowserOnline);
    window.addEventListener('offline', handleBrowserOffline);

    // A snapshot still in the coalescing window goes with the page unless it is written here.
    function flushMirrorOnPageHide() {
        void flushBoardMirror();
    }
    window.addEventListener('pagehide', flushMirrorOnPageHide);

    function rejectStrayFileDrop(e: DragEvent) {
        if (!dragCarriesFiles(e.dataTransfer)) return;
        e.preventDefault();
    }
    window.addEventListener('dragover', rejectStrayFileDrop);
    window.addEventListener('drop', rejectStrayFileDrop);

    $effect(() => () => {
        reconnectBanner.destroy();
        if (visibilityRetryTimer) {
            clearTimeout(visibilityRetryTimer);
            visibilityRetryTimer = null;
        }
        returnWatcher.destroy();
        window.removeEventListener('online', handleBrowserOnline);
        window.removeEventListener('offline', handleBrowserOffline);
        window.removeEventListener('pagehide', flushMirrorOnPageHide);
        void flushBoardMirror();
        window.removeEventListener('dragover', rejectStrayFileDrop);
        window.removeEventListener('drop', rejectStrayFileDrop);
        disconnectBoardStream();
        closeAppStream();
        if (urlRafId !== null) cancelAnimationFrame(urlRafId);
    });

    // Detects an external URL change, such as page.goto() in Playwright or direct URL navigation. The
    // check runs on a frame and skips an unchanged URL: 10-60ms latency against 500ms for setInterval.
    let urlRafId: number | null = null;

    function checkUrlChange() {
        if (urlRouter.refresh() && appStore.tasks.length > 0) {
            void restoreTaskFromUrl();
        }
        urlRafId = requestAnimationFrame(checkUrlChange);
    }

    // Component-scoped — the address bar is watched for the app, gated on the session and the project
    // rather than on an element of this screen.
    $effect(() => {
        if (!sessionBoot.isAuthenticated || !appStore.selectedProject) return;
        urlRouter.markSeen();
        urlRafId = requestAnimationFrame(checkUrlChange);
        return () => { if (urlRafId !== null) cancelAnimationFrame(urlRafId); };
    });

    // restoreTaskFromUrl() puts the URL's task on screen after the board loads. When the task is not on
    // the board — the API created it, or the board stream has not pushed it yet — the board is re-read
    // from the server.
    async function restoreTaskFromUrl() {
        const taskId = urlRouter.task;
        if (!taskId || !appStore.selectedProject) return;
        const projectId = appStore.selectedProject.id;
        let task = appStore.tasks.find(t => t.id === taskId);
        if (!task) {
            try {
                // The board is re-read so a task the API created appears.
                const b = await getBoard(projectId);
                if (!applyBoard(b, projectId, boardSource(b))) return;
                task = appStore.tasks.find(t => t.id === taskId);
                if (!task) {
                    // The task belongs to another project, so the detail on screen is not the URL's:
                    // clearing the param alone leaves it rendered under the project the URL names.
                    urlRouter.write({ project: projectId });
                    appStore.selectedTask = null;
                    uiStore.showCardDetail = false;
                    return;
                }
            } catch {
                return;
            }
        }
        appStore.selectedTask = task;
        // Restore view state from URL: a `view` that names a screen of its own keeps the detail closed.
        uiStore.showCardDetail = !urlRouter.applyView();
    }

    function disconnectBoardStream() {
        const project = appStore.selectedProject;
        // A cloning placeholder is never subscribed, so this would name an id the server has never seen.
        if (project && !project.cloning && appStream) {
            appStream.unsubscribeProject(project.id);
        }
    }

    /**
     * Take the current project off the screen: no selection, no board, no frames, no task detail. The
     * stream drops first because `disconnectBoardStream` reads the selection this clears; the URL stays
     * with the caller.
     */
    function clearProjectScreen() {
        disconnectBoardStream();
        appStore.selectedProject = null;
        appStore.board = null;
        appStore.selectedTask = null;
        uiStore.showCardDetail = false;
    }

    /** Hydrate cached done-task stats (IndexedDB) into the in-memory cache and the diff-stats store, so
     * cards render immediately and the next subscribe can declare them via known_stats. A cache miss
     * means the server sends the stats as usual. */
    async function hydrateDoneTaskStats(projectId: string, projectTasks: Task[]) {
        const pending = projectTasks.filter(t => t.status === 'done' && !doneStatsCache[`${projectId}:${t.id}`]);
        if (pending.length === 0) return;
        type Hit = { id: string; entry: { updated_at: string; stats: DiffStatsEntry } };
        const loaded = await Promise.all(pending.map(async t => {
            try {
                const cached = await getBoardCache<{ updated_at: string; stats: DiffStatsEntry }>(doneStatsCacheKey(projectId, t.id));
                return cached ? { id: t.id, entry: cached } as Hit : null;
            } catch {
                return null;
            }
        }));
        const hits = loaded.filter((x): x is Hit => x !== null);
        if (hits.length === 0) return;
        const next = { ...doneStatsCache };
        for (const { id, entry } of hits) {
            next[`${projectId}:${id}`] = entry;
        }
        doneStatsCache = next;
        const toAdd: Record<string, DiffStatsEntry> = {};
        for (const { id, entry } of hits) {
            toAdd[id] = entry.stats;
        }
        diffStatsStore.fillAbsent(toAdd);
    }

    /** The board of the project that was just opened, as IndexedDB last saw it; dropped if that project
     * is no longer on screen, or if a board for it has already landed. `final` marks the offline screen's
     * copy, which no live board follows. */
    async function showCachedBoard(projectId: string, final = false): Promise<void> {
        let entry: { data: unknown; cachedAt: number } | null = null;
        try {
            entry = await getBoardCacheEntry(boardCacheKey(projectId));
        } catch {
            return; // no cache to show — the live board is the first paint
        }
        const cached = entry?.data as BoardData | undefined;
        if (!cached || appStore.board || appStore.selectedProject?.id !== projectId) return;
        if (!applyBoard(cached, projectId, 'mirror')) return;
        reconnectBanner.lastSyncedAt = entry!.cachedAt;
        // The banner claims this is the newest copy there is. That holds when no socket can bring a live
        // board in, and when `final` says nothing live is coming.
        sessionBoot.servingFromCache = final || !connectionStore.connected;
    }

    async function refreshBoard() {
        if (!appStore.selectedProject || boardRefreshPending) return;
        const projectId = appStore.selectedProject.id;
        boardRefreshPending = true;
        try {
            await waitForFlush();
            const b = await getBoard(projectId);
            if (!applyBoard(b, projectId, boardSource(b))) return;
            void hydrateDoneTaskStats(projectId, appStore.tasks);
            // The selection is re-pointed at the board's copy of the task.
            const task = appStore.selectedTask;
            if (task) {
                const fresh = appStore.tasks.find(t => t.id === task.id);
                if (fresh) {
                    appStore.selectedTask = fresh;
                }
            }
            sessionBoot.servingFromCache = isFromCache(b);
        } catch {
            // A board that did not answer leaves the one on screen untouched; the age line counts
            // from whenever data last landed.
        } finally {
            boardRefreshPending = false;
        }
    }

    function handleExtensionChange() {
        extensionManager.loadExtensions().catch(() => {});
        appStore.refreshConfig();
    }

    /** Silently refresh all cached data after reconnection. No flicker, no URL changes. */
    async function silentRefresh() {
        try {
            await waitForFlush();
            // If any read fell back to the mirror, the screen is still showing cached data: a reconnecting
            // socket says nothing about whether the data arrived.
            const projs = await getProjects();
            appStore.projects = projs || [];
            const projectsLive = !isFromCache(projs);
            let fromMirror = isFromCache(projs);
            const project = appStore.selectedProject;
            if (project) {
                const projectId = project.id;
                const b = await getBoard(projectId);
                fromMirror = fromMirror || isFromCache(b);
                if (applyBoard(b, projectId, boardSource(b))) {
                    { const sel = appStore.selectedTask; if (sel) {
                        const fresh = appStore.tasks.find(t => t.id === sel.id);
                        if (fresh) {
                            appStore.selectedTask = fresh;
                        }
                    }}
                }
            }
            const c = await getConfig();
            appStore.config = c;
            if (projectsLive) {
                sweepDeletedProjects(projs);
            }
            fromMirror = fromMirror || isFromCache(c);
            sessionBoot.servingFromCache = fromMirror;
            if (!fromMirror) reconnectBanner.lastSyncedAt = Date.now();
        } catch {
            // Still offline — keep cached data
        }
    }

    /** What the banner may ask of this page: the stream it reconnects, and the re-read a reconnect owes.
     *  It runs before any stream exists — the mount effect opens the first one — and it names this instance's
     *  `appStream` rather than the module ref, which outlives a `closeAppStream()`. */
    reconnectBanner.configure({
        stream: () => appStream,
        refresh: () => {
            void silentRefresh().catch(() => {});
        },
    });

    function clearTaskDetail() {
        // The URL is pushed first, so the subscription sees the updated address.
        urlRouter.write({ project: appStore.selectedProject?.id }, true, true);
        appStore.selectedTask = null;
        uiStore.showCardDetail = false;
    }

    /** Land the edit dialog's answer on the board, then tell the server. The dialog's own record names
     * the task it was opened for; a task the board does not hold is not edited anywhere. */
    async function saveTaskEdit(
        title: string, model: string, url: string, reasoningEffort: string,
        operatingMode: string, autoMerge: boolean, subtasksAutoMerge: boolean, baseRef: string,
    ): Promise<void> {
        const edit = appStore.editTaskData;
        appStore.showEditTask = false;
        appStore.editTaskData = null;
        if (!edit) return;
        const patch: Partial<Task> = {
            title: title.trim(),
            operating_mode: operatingMode,
            auto_commit: autoMerge,
            auto_merge: autoMerge,
            subtasks_auto_merge: subtasksAutoMerge,
        };
        if (baseRef) patch.base_ref = baseRef;
        if (model) patch.model_name = model;
        if (url) patch.llama_server_url = url;
        if (reasoningEffort) patch.reasoning_effort = reasoningEffort;
        const task = appStore.tasks.find(t => t.id === edit.taskId);
        if (!task) return;
        updateTaskInBoard(appStore, edit.taskId, { ...task, ...patch });
        // Awaited and its failure reported: a call left running dies with the page when the person reloads
        // straight after saving, taking the queue entry it was about to write with it. The card has already
        // moved, so a refusal puts it back and says why; a write the queue accepted needs no toast, because the
        // offline banner already names what is unreachable.
        try {
            await updateTask(edit.projectId, edit.taskId, patch);
        } catch (err) {
            updateTaskInBoard(appStore, edit.taskId, task);
            dialogStore.showToast(errorText(err, t('api.updateTask')), 'error');
        }
    }

    async function landingProject(): Promise<Project | null> {
        const last = await loadAppSetting(LAST_PROJECT_KEY, '').catch(() => '');
        return resolveLandingProject(appStore.projects, last);
    }

    /**
     * Make `p` the current project. `push` is false where the URL is not a new navigation — the launch
     * selection, every popstate, and a clone's placeholder taking the real project's id — so no
     * board-less URL is left under the app for the back button to land on. In an installed PWA that entry
     * is the launch entry itself.
     *
     * `board` says this project has never been on screen, so it opens on its own board rather than on the
     * screen the person left.
     *
     * `cached` is the offline screen's: the mirrored board is shown as it stands, and no live read starts.
     */
    async function selectProject(p: Project, push = true, { board = false, cached = false }: { board?: boolean; cached?: boolean } = {}) {
        disconnectBoardStream();
        const previous = appStore.selectedProject;
        const wasProjectSwitch = !!previous;
        const wasDifferentProject = !!previous && previous.id !== p.id;
        currentBranch = '';
        appStore.selectedProject = p;
        // A clone's placeholder has no row on the server: no board, mirror, subscription or setting to
        // ask of it.
        const pending = !!p.cloning;
        // The list on screen belongs to the person the project was switched away from; the new project's
        // own cached copy replaces it, never the old project's cards.
        if (wasDifferentProject) {
            appStore.board = null;
            if (!pending) void showCachedBoard(p.id);
        }
        if (!pending) saveAppSetting(LAST_PROJECT_KEY, p.id).catch(() => {});
        if (board) {
            fsEventQueue = [];
            urlRouter.write({ project: p.id, task: '', view: null, file: null }, true, push);
            urlRouter.applyView();
            restoreExplorerSidebar();
        } else {
            // The screen on screen is the `view` the new project's address bar has to keep naming.
            const viewParam = urlRouter.currentView();
            if (wasProjectSwitch && urlRouter.remountExplorers()) fsEventQueue = [];
            // Preserve task param from URL — restoreTaskFromUrl needs it after the board loads.
            urlRouter.write({ project: p.id, task: appStore.selectedTask?.id || urlRouter.task, view: viewParam, file: urlRouter.file || null }, false, push);
        }
        if (pending) return;
        try {
            if (cached) {
                await showCachedBoard(p.id, true);
                // Nothing mirrored for this project, or the person moved on while it was read. Either way
                // there is no board to restore a task onto or to subscribe with.
                if (!appStore.board || appStore.selectedProject?.id !== p.id) return;
            } else {
                // Boot started the replay without awaiting it, so this read can overtake the rows it changes.
                await waitForFlush();
                const b = await getBoard(p.id);
                if (!applyBoard(b, p.id, boardSource(b))) return;
                sessionBoot.servingFromCache = isFromCache(b);
            }
            const boardTasks = appStore.tasks;
            // Mobile: land the board on the column that has work
            if (wasDifferentProject && isMobileCtx.isMobile) {
                boardFocus = { projectId: p.id, column: resolveBoardLandingColumn(boardTasks) };
            }
            // restoreTaskFromUrl() is awaited so the task detail renders before the return.
            await restoreTaskFromUrl();
            // The cached stats are hydrated before subscribing, so the known_stats handshake is in place
            // when the server builds the initial payload and skips stats this browser already has.
            await hydrateDoneTaskStats(p.id, boardTasks);
            if (appStream) {
                appStream.subscribeProject(p.id);
            }
        } catch (e) {
            console.error('Failed to load board:', e);
            if (appStore.selectedProject?.id !== p.id) return;
            try {
                const cachedBoard = await getBoardCache<BoardData>(boardCacheKey(p.id));
                if (cachedBoard && applyBoard(cachedBoard, p.id, 'mirror')) {
                    sessionBoot.servingFromCache = true;
                    await restoreTaskFromUrl();
                }
            } catch {
                // No cached board available
            }
        }
    }

    function openAddProject() {
        showFileBrowserVal = true;
        addProjectError = '';
    }

    /**
     * The two ways to add a project differ only in who wrote the folder: a selected path is one the person
     * already had, and `initRepo` asks the server to write a new one.
     */
    async function handleAddProject(path: string, sandboxEnabled: boolean, initRepo = false) {
        showFileBrowserVal = false;
        addProjectError = '';
        try {
            const proj = initRepo
                ? await createProjectFolder(path, sandboxEnabled)
                : await createProject(path, sandboxEnabled);
            appStore.projects = [...appStore.projects, proj];
            clearTaskDetail();
            selectProject(proj, true, { board: true });
        } catch (e) {
            addProjectError = String(e);
        }
    }

    /** A created extension lands on its board the way an added project does, then opens its first task
     *  the way a card click does. A start the server refused still opens: the card's Start button is where
     *  the person acts on it. */
    async function handleOpenCreatedExtension(project: Project, task: Task) {
        if (!appStore.projects.some(p => p.id === project.id)) {
            appStore.projects = [...appStore.projects, project];
        }
        uiStore.showConfig = false;
        clearTaskDetail();
        await selectProject(project, true, { board: true });
        // A board read that ended on another project's rows has nothing to open the card into.
        if (appStore.selectedProject?.id !== project.id) return;
        // Two pushes, so Back returns to the board. `view` is cleared because a `view` naming a screen
        // keeps the detail closed.
        urlRouter.write({ project: project.id, task: task.id, view: null, file: null }, true, true);
        await restoreTaskFromUrl();
    }

    async function handleCloneProject(gitUrl: string, targetDir: string, sandboxEnabled: boolean) {
        showFileBrowserVal = false;
        addProjectError = '';
        // Optimistic placeholder so the sidebar shows a clone progress bar in
        // the same tick as the click — the real project only exists on the
        // server after the (potentially long) git clone finishes.
        const placeholderId = `clone-pending-${Date.now()}`;
        const placeholder: Project = {
            id: placeholderId,
            name: repoNameFromGitUrl(gitUrl),
            path: '',
            cloning: true,
            cloneProgress: 0,
            sandbox_enabled: sandboxEnabled,
            created_at: new Date().toISOString(),
            updated_at: new Date().toISOString(),
        };
        appStore.projects = [...appStore.projects, placeholder];
        // Navigate now — the progress belongs to the project being cloned.
        clearTaskDetail();
        void selectProject(placeholder, true, { board: true });
        try {
            const proj = await cloneProject(targetDir, gitUrl, sandboxEnabled, (update) => {
                appStore.projects = appStore.projects.map(x => {
                    if (x.id !== placeholderId) return x;
                    if (update.percent !== undefined || update.receivedBytes !== undefined || update.bytesPerSecond !== undefined) {
                        const next = { ...x };
                        if (update.percent !== undefined) next.cloneProgress = update.percent;
                        if (update.receivedBytes !== undefined) next.cloneReceivedBytes = update.receivedBytes;
                        if (update.bytesPerSecond !== undefined) next.cloneBytesPerSecond = update.bytesPerSecond;
                        const unchanged = next.cloneProgress === x.cloneProgress
                            && next.cloneReceivedBytes === x.cloneReceivedBytes
                            && next.cloneBytesPerSecond === x.cloneBytesPerSecond;
                        return unchanged ? x : next;
                    }
                    const line = update.status;
                    // One line per thing the server said; a repeated line adds nothing to read.
                    if (line === undefined || x.cloneLog?.includes(line)) return x;
                    return { ...x, cloneLog: [...(x.cloneLog ?? []), line] };
                });
            });
            const list = appStore.projects;
            const stillOnScreen = appStore.selectedProject?.id === placeholderId;
            if (list.some(p => p.id === placeholderId)) {
                appStore.projects = list.map(p => (p.id === placeholderId ? proj : p));
            } else {
                // A project-list refresh replaced the array mid-clone — append.
                appStore.projects = [...list, proj];
            }
            // Someone who opened another project while the clone ran stays where they are.
            if (stillOnScreen) {
                await selectProject(proj, false, { board: true });
            }
        } catch (e) {
            // The row keeps the screen and holds what the clone said; nothing here recovers the add.
            appStore.projects = appStore.projects.map(p => p.id === placeholderId
                ? { ...p, cloneFailure: { message: errorText(e, t('api.cloneFailed')), detail: e instanceof CloneFailure ? e.detail : '' } }
                : p);
        }
    }

    /** Drops a row the server never had; the screen it held goes to a survivor or the empty state. */
    function discardPendingProject(p: Project) {
        const wasOnScreen = appStore.selectedProject?.id === p.id;
        appStore.projects = appStore.projects.filter(x => x.id !== p.id);
        if (!wasOnScreen) return;
        const next = appStore.projects[0];
        if (next) {
            void selectProject(next, false, { board: true });
        } else {
            clearProjectScreen();
            urlRouter.write({ project: '', view: null, file: null }, true, false);
        }
    }

    function toggleSidebar() {
        appStore.sidebarCollapsed = !collapsed;
        // Focus moves for real: collapsing focuses the toggle button, expanding focuses the first project
        // row.
        queueMicrotask(() => {
            if (collapsed) {
                (document.querySelector('.desktop-collapse-btn') as HTMLElement | null)?.focus();
            } else {
                (document.querySelector('.project-item') as HTMLElement | null)?.focus();
            }
        });
    }

    // Set when the tablet Explorer collapsed the sidebar, so the close can restore it.
    let sidebarAutoCollapsed = $state(false);

    /** Check if viewport is tablet-sized (>768px and <=1024px). */
    function isTablet(): boolean {
        return !isMobileCtx.isMobile && window.innerWidth <= 1024;
    }

    /** handleExplorerFileChange keeps the address naming what the project explorer has open — the file the
     *  person opened, or the folder its row was clicked in once the last tab closes — and takes the tablet
     *  sidebar along with the editor. */
    function handleExplorerFileChange(path: string | null) {
        const subject = {
            project: appStore.selectedProject?.id,
            view: urlRouter.changesOpen ? 'review' : 'explorer',
        };
        const isFileOpen = path != null && fileWithinRoots(path, explorerRootsFor(appStore.selectedProject?.id ?? '', '') ?? []);
        if (isFileOpen) {
            urlRouter.write({ ...subject, file: path }, false, true);
            // Auto-collapse sidebar on tablet to give editor more space
            if (isTablet() && !collapsed) {
                appStore.sidebarCollapsed = true;
                sidebarAutoCollapsed = true;
            }
        } else {
            urlRouter.closeFile(subject);
            // Restore sidebar when file is closed
            if (sidebarAutoCollapsed) {
                appStore.sidebarCollapsed = false;
                sidebarAutoCollapsed = false;
            }
        }
    }

    /** handleTaskExplorerFileChange is the same rule for the task's explorer, whose address also names the
     *  task. */
    function handleTaskExplorerFileChange(path: string | null) {
        const subject = {
            project: appStore.selectedProject?.id,
            task: appStore.selectedTask?.id,
            view: urlRouter.changesOpen ? 'task-review' : 'task-explorer',
        };
        if (path) urlRouter.write({ ...subject, file: path }, false, true);
        else urlRouter.closeFile(subject);
    }

    /** Restore sidebar if it was auto-collapsed for the Explorer. */
    function restoreExplorerSidebar() {
        if (sidebarAutoCollapsed) {
            appStore.sidebarCollapsed = false;
            sidebarAutoCollapsed = false;
        }
    }

    async function removeProject(p: Project) {
        // A row the server never had holds nothing to delete: it is this browser's own placeholder.
        if (p.cloning) {
            discardPendingProject(p);
            return;
        }
        const choice = await dialogStore.showDeleteProject({
            name: p.name,
            folder: folderName(p.path),
            path: p.path,
            cloned: p.cloned === true,
            initialized: p.initialized === true,
        });
        if (!choice) return;
        try {
            const offline = getOfflineStatus();
            await deleteProject(p.id, choice.deleteData
                ? { delete_data: true, confirm_name: choice.confirmName }
                : undefined);
            const index = appStore.projects.findIndex(x => x.id === p.id);
            appStore.projects = appStore.projects.filter(x => x.id !== p.id);
            const rest = appStore.projects;
            if (!offline) sweepDeletedProjects(rest);
            clearTaskDetail();
            if (rest.length > 0) {
                selectProject(rest[Math.min(Math.max(index, 0), rest.length - 1)]);
            } else {
                clearProjectScreen();
            }
        } catch (e) {
            addProjectError = String(e);
        }
    }

    function openSandboxConfig(_p: Project) {
        uiStore.showSandboxConfig = true;
    }

    async function handleSandboxSaved() {
        uiStore.showSandboxConfig = false;
        try {
            const projs = await getProjects();
            appStore.projects = projs || [];
            const proj = appStore.selectedProject;
            if (proj) {
                const updated = appStore.projects.find(p => p.id === proj.id);
                if (updated) {
                    appStore.selectedProject = updated;
                    // Close terminal so it restarts with updated sandbox mode
                    uiStore.showTerminal = false;
                }
            }
        } catch (e) {
            console.error('Failed to refresh projects:', e);
        }
    }

    // Opening the full task view replaces the floating task view, on the opening only. The board stream
    // replaces `selectedTask` on every frame, so a standing ban destroys the window the Create-Subtask
    // flow opens on purpose above the parent it is talking about.
    let fullViewWasOpen = false;
    $effect(() => {
        const openId = uiStore.showCardDetail ? appStore.selectedTask?.id ?? '' : '';
        if (openId && (!fullViewWasOpen || openId === untrack(() => uiStore.floatingTask?.taskId))) {
            uiStore.floatingTask = null;
        }
        fullViewWasOpen = !!openId;
    });
</script>

{#if sessionBoot.isLoadingAuth}
    <div class="loading-screen">
        <img class="loading-icon" src={mikeIcon} width="96" height="96" alt={t('app.alt.loading')} />
        {#if sessionBoot.bootSlow}<p class="loading-slow">{t('app.bootSlow.title')}</p>{/if}
    </div>
{:else if sessionBoot.hasLocalCache}
    <div class="offline-screen">
        <img class="offline-icon" src={mikeIcon} width="96" height="96" alt={t('app.alt.offline')} />
        <p class="offline-text">{sessionBoot.bootSlow ? t('app.bootSlow.title') : t('app.offline.title')}</p>
        <button class="offline-btn" onclick={() => void sessionBoot.useLocalCache()}>
            <svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor" stroke="none" aria-hidden="true"><polygon points="6,3 20,12 6,21"/></svg>
            {t('app.offline.button')}
        </button>
    </div>
{:else if !sessionBoot.isAuthenticated}
    <LoginModal
        hasPasskey={sessionBoot.hasPasskey}
        caDownload={sessionBoot.caDownload}
        deviceName={sessionBoot.deviceName}
        pairingLogin={sessionBoot.pairingLogin}
        onClose={(passkeyBacked) => sessionBoot.startAfterLogin(passkeyBacked)}
    />
{:else}
<!-- Not a live region: the countdown and the age change every second. The region under it
     announces the transitions. -->
{#if reconnectBanner.visible}
    <div class="reconnecting-banner">
        <Spinner size={12} decorative />
        {reconnectBanner.status}
        {#if reconnectBanner.staleTimeText}<span class="reconnecting-stale">{t('app.reconnect.dataFrom', { time: reconnectBanner.staleTimeText })}</span>{/if}
        <button class="reconnecting-btn" onclick={() => reconnectBanner.reconnectNow()} type="button" aria-label={t('app.reconnect.connectAria')}>{t('app.reconnect.connect')}</button>
    </div>
{/if}
<div class="sr-only" role="status" aria-live="polite">
    {#if reconnectBanner.notice}{reconnectBanner.notice}{/if}
</div>
<!-- The offline mirror banner -->
{#if sessionBoot.servingFromCache}
    <div class="cache-banner" role="status" aria-live="polite">
        <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 15v4a2 2 0 01-2 2H5a2 2 0 01-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/></svg>
        {t('app.cache.banner')}
        {#if connectionStore.connected}
            <button class="reconnecting-btn" onclick={() => reconnectBanner.retryLive()} type="button" aria-label={t('app.reconnect.connectAria')}>{t('app.reconnect.connect')}</button>
        {/if}
    </div>
{/if}
<div class={["app", (collapsed) && 'collapsed', (uiStore.showCardDetail && !!appStore.selectedTask) && 'task-detail', (reconnectBanner.visible) && 'ws-disconnected', (sessionBoot.servingFromCache) && 'cache-visible']}>
    <a href="#main-content" class="skip-link">{t('app.skipToMain')}</a>

    {#if isMobileCtx.isMobile && mobileMenuOpen}
        <button type="button" class="sidebar-backdrop" onclick={() => mobileMenuOpen = false} aria-label={t('app.sidebar.closeMenuAria')} title={t('app.sidebar.closeMenuAria')}></button>
    {/if}

    {#if !urlRouter.terminalOnly}
        <Sidebar
            projects={appStore.projects}
            currentProject={appStore.selectedProject}
            {projectCounts}
            {collapsed}
            isMobile={isMobileCtx.isMobile}
            {mobileMenuOpen}
            {getProjectAbbr}
            onSelectProject={async (p) => { if (!await confirmDiscardUnsavedEdits()) return; clearTaskDetail(); selectProject(p); if (isMobileCtx.isMobile) mobileMenuOpen = false; }}
            onRemoveProject={removeProject}
            onToggleSidebar={toggleSidebar}
            onShowStats={() => { uiStore.showStats = true; if (isMobileCtx.isMobile) mobileMenuOpen = false; }}
            onShowConfig={() => { openSettings(); if (isMobileCtx.isMobile) mobileMenuOpen = false; }}
            onToggleFullScreen={() => {
                if (document.fullscreenElement) {
                    document.exitFullscreen().catch(() => {});
                } else {
                    document.documentElement.requestFullscreen().catch(() => {});
                }
                if (isMobileCtx.isMobile) mobileMenuOpen = false;
            }}
            onAddProject={() => { openAddProject(); if (isMobileCtx.isMobile) mobileMenuOpen = false; }}
        />
    {/if}

    <main id="main-content" class="main" tabindex="-1">
        {#if urlRouter.terminalOnly}
            {#if terminalScreen.key !== '' && !terminalScreen.failed && terminalPanel.component}
                {@const Terminal = terminalPanel.component}
                {#if Terminal}
                    <Terminal standalone />
                {/if}
            {:else if terminalScreen.failed}
                <div class="loading-screen">
                    <p class="loading-slow">{t('api.initializeTask')}</p>
                </div>
            {:else}
                <div class="loading-screen">
                    <img class="loading-icon" src={mikeIcon} width="96" height="96" alt={t('app.alt.loading')} />
                </div>
            {/if}
        {:else if appStore.selectedProject}
            {#if !(uiStore.showCardDetail && appStore.selectedTask) && !urlRouter.explorerOpen && !urlRouter.taskExplorerOpen}
            <TopBar
                currentProject={appStore.selectedProject}
                {currentBranch}
                {reviewCount}
                onOpenMenu={() => mobileMenuOpen = true}
                onOpenSandboxConfig={() => appStore.selectedProject && openSandboxConfig(appStore.selectedProject)}
                onOpenExplorerView={() => urlRouter.openProjectExplorer(appStore.selectedProject?.id ?? '')}
                onOpenTerminal={openTerminal}
                onShowStats={() => uiStore.showStats = true}
                onShowConfig={openSettings}
            />
            {/if}
            <section class="board-container" aria-label={t('app.boardRegionAria')}>
                {#if urlRouter.explorerOpen && appStore.selectedProject}
                    <ExplorerView
                        projectId={appStore.selectedProject.id}
                        projectPath={appStore.selectedProject.path}
                        currentBranch={currentBranch}
                        initialFile={urlRouter.file}
                        sandboxEnabled={appStore.selectedProject.sandbox_enabled ?? false}
                        fsEventQueue={fsEventQueue}
                        onOpenTerminal={openTerminal}
                        onUpdateFile={handleExplorerFileChange}
                        changesOpen={urlRouter.changesOpen}
                        onChangesOpen={(open: boolean) => urlRouter.write({ project: appStore.selectedProject?.id, view: open ? 'review' : 'explorer' }, false, open)}
                        onOpenHeldBranch={(taskId: string) => { void openTaskExplorerForTask(appStore.selectedProject?.id ?? '', taskId); }}
                        onClose={() => { restoreExplorerSidebar(); urlRouter.write({ project: appStore.selectedProject?.id, view: null, file: null }, false, true); urlRouter.applyView(); fsEventQueue = []; }}
                    />
                {:else if urlRouter.taskExplorerOpen && appStore.selectedProject && appStore.selectedTask}
                    <TaskExplorerView
                        projectId={appStore.selectedProject.id}
                        projectName={appStore.selectedProject.name}
                        taskId={appStore.selectedTask.id}
                        taskPath={taskWorktreeRoot(appStore.config?.workspace_dir || '', appStore.selectedProject.id, appStore.selectedTask.id)}
                        taskBranch={appStore.selectedTask.branch || ''}
                        taskStatus={appStore.selectedTask.status || ''}
                        initialFile={urlRouter.file}
                        sandboxEnabled={appStore.selectedProject.sandbox_enabled ?? false}
                        fsEventQueue={fsEventQueue}
                        onOpenTerminal={openTerminal}
                        onUpdateFile={handleTaskExplorerFileChange}
                        changesOpen={urlRouter.changesOpen}
                        onChangesOpen={(open: boolean) => urlRouter.write({ project: appStore.selectedProject?.id, task: appStore.selectedTask?.id, view: open ? 'task-review' : 'task-explorer' }, false, open)}
                        onClose={closeTaskExplorer}
                    />
                {:else if uiStore.showCardDetail && appStore.selectedTask}
                    <CardDetail task={appStore.selectedTask} tasks={appStore.tasks} projectPath={appStore.selectedProject?.path} projectName={appStore.selectedProject?.name} workspaceDir={appStore.config?.workspace_dir} sandboxEnabled={appStore.selectedProject?.sandbox_enabled} fsEventQueue={fsEventQueue} bind:activeTab={cardDetailActiveTab} onClose={(status?: string) => {
                        if (status) scrollToColumn = resolveClosedTaskColumn(status, appStore.tasks, appStore.selectedTask?.id ?? '');
                        uiStore.showCardDetail = false;
                        appStore.selectedTask = null;
                        fsEventQueue = [];
                        urlRouter.write({ project: appStore.selectedProject?.id }, true, true);
                    }} onSelectTask={async (t: Task) => {
                        if (!await confirmDiscardUnsavedEdits()) return;
                        // The URL is pushed first, so the subscription sees the updated address and
                        // skips replaceState.
                        urlRouter.write({ project: appStore.selectedProject?.id, task: t.id }, true, true);
                        if (isMobileCtx.isMobile) cardDetailActiveTab = 'chat';
                        appStore.selectedTask = t;
                    }} onRefreshBoard={() => refreshBoard()} onOpenTerminal={openTerminal} onOpenExplorer={async () => {
                        // The explorer replaces the chat; the terminal panel only covers it.
                        if (!await confirmDiscardUnsavedEdits()) return;
                        openTaskExplorer();
                    }} />
                {:else}
                    <Board
                        tasks={appStore.tasks}
                        projectId={appStore.selectedProject.id}
                        scrollToColumn={scrollToColumn}
                        {boardFocus}
                        pending={boardPending}
                        onDismissPending={() => appStore.selectedProject && discardPendingProject(appStore.selectedProject)}
                        onAddTask={() => { uiStore.creatingChildOf = null; uiStore.showCreateTask = true; }}
                        onCreateChildTask={(parentId: string) => { uiStore.creatingChildOf = parentId; uiStore.showCreateTask = true; }}
                        onRefreshBoard={() => refreshBoard()}
                        onSelectTask={() => { if (isMobileCtx.isMobile) cardDetailActiveTab = 'chat'; }}
                    />
                {/if}
            </section>
        {:else}
            <div class="start-pane">
                <button class="icon-btn" onclick={openSettings} aria-label={t('settings.title')} title={t('settings.title')}>
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <circle cx="12" cy="12" r="3"/>
                        <path d="M19.4 15a1.65 1.65 0 00.33 1.82l.06.06a2 2 0 010 2.83 2 2 0 01-2.83 0l-.06-.06a1.65 1.65 0 00-1.82-.33 1.65 1.65 0 00-1 1.51V21a2 2 0 01-2 2 2 2 0 01-2-2v-.09A1.65 1.65 0 009 19.4a1.65 1.65 0 00-1.82.33l-.06.06a2 2 0 01-2.83 0 2 2 0 010-2.83l.06-.06A1.65 1.65 0 004.68 15a1.65 1.65 0 00-1.51-1H3a2 2 0 01-2-2 2 2 0 012-2h.09A1.65 1.65 0 004.6 9a1.65 1.65 0 00-.33-1.82l-.06-.06a2 2 0 010-2.83 2 2 0 012.83 0l.06.06A1.65 1.65 0 009 4.68a1.65 1.65 0 001-1.51V3a2 2 0 012-2 2 2 0 012 2v.09a1.65 1.65 0 001 1.51 1.65 1.65 0 001.82-.33l.06-.06a2 2 0 012.83 0 2 2 0 010 2.83l-.06.06A1.65 1.65 0 0019.4 9a1.65 1.65 0 001.51 1H21a2 2 0 012 2 2 2 0 01-2 2h-.09a1.65 1.65 0 00-1.51 1z"/>
                    </svg>
                    <UpdateDot />
                </button>
                {#if !hasProviders}
                    <EmptyState title={t('app.empty.welcomeTitle')} hint={t('app.empty.welcomeBody')}>
                        {#snippet action()}
                            <button class="btn btn-primary" onclick={() => uiStore.openSettings()}>{t('app.empty.configureProvider')}</button>
                        {/snippet}
                    </EmptyState>
                {:else}
                    <EmptyState title={t('app.empty.noProjectsTitle')} hint={t('app.empty.noProjectsBody')}>
                        {#snippet action()}
                            <button class="btn btn-primary" onclick={openAddProject}>{t('app.empty.addProject')}</button>
                        {/snippet}
                    </EmptyState>
                {/if}
            </div>
        {/if}
    </main>

    {#if uiStore.floatingTask}
        {@const floatingTaskData = appStore.tasks.find((t) => t.id === uiStore.floatingTask!.taskId) ?? uiStore.floatingTask!.task}
        {#if floatingTaskData}
            <CardDetail
                task={floatingTaskData}
                tasks={appStore.tasks}
                projectPath={appStore.selectedProject?.path}
                projectName={appStore.selectedProject?.name}
                workspaceDir={appStore.config?.workspace_dir}
                sandboxEnabled={appStore.selectedProject?.sandbox_enabled}
                fsEventQueue={fsEventQueue}
                floating
                onClose={async () => { if (!await confirmDiscardUnsavedEdits()) return; uiStore.floatingTask = null; }}
                onSelectTask={async (t: Task) => { if (!await confirmDiscardUnsavedEdits()) return; uiStore.floatingTask = { projectId: appStore.selectedProject?.id as string, taskId: t.id, task: t }; }}
                onRefreshBoard={() => refreshBoard()}
                onOpenTask={async () => {
                    const ft = uiStore.floatingTask;
                    if (!ft) return;
                    if (!await confirmDiscardUnsavedEdits()) return;
                    uiStore.floatingTask = null;
                    const task = appStore.tasks.find((t) => t.id === ft.taskId) ?? ft.task;
                    appStore.selectedTask = task;
                    uiStore.showCardDetail = true;
                    urlRouter.write({ project: ft.projectId, task: ft.taskId, view: null, file: null }, false, true);
                    // `write` leaves the screen flags alone, so an explorer opened from the top bar would keep
                    // the screen: the URL now names the task and the render still asks for the explorer.
                    urlRouter.applyView();
                }}
            />
        {/if}
    {/if}

    {#if uiStore.showCreateTask}
        <CreateTaskModal
            projectId={appStore.selectedProject?.id}
            parentId={uiStore.creatingChildOf ?? undefined}
            currentBranch={currentBranch}
            initialPrompt={uiStore.createTaskLineSelection?.prompt}
            lineTask={!!uiStore.createTaskLineSelection}
            onOpenTask={(task: Task) => {
                uiStore.floatingTask = { projectId: appStore.selectedProject?.id as string, taskId: task.id, task };
            }}
            onClose={() => { uiStore.showCreateTask = false; uiStore.creatingChildOf = null; uiStore.createTaskLineSelection = null; }}
            onTaskCreated={() => { uiStore.creatingChildOf = null; }} // board stream pushes update
        />
    {/if}
    {#if appStore.showEditTask && appStore.editTaskData}
        <EditTaskModal
            edit={appStore.editTaskData}
            onSave={saveTaskEdit}
            onCancel={() => {
                appStore.showEditTask = false;
                appStore.editTaskData = null;
            }}
        />
    {/if}
    {#if uiStore.showConfig}
        <ConfigModal
            config={appStore.config}
            onClose={() => uiStore.showConfig = false}
            onSaved={() => uiStore.showConfig = false}
            onSignOut={() => sessionBoot.signOut()}
            onOpenCreatedExtension={handleOpenCreatedExtension}
        />
    {/if}
    {#if uiStore.showTerminal && terminalPanel.component}
        {#key appStore.selectedProject?.id + '-' + (appStore.selectedProject?.sandbox_enabled ?? '')}
            {@const Terminal = terminalPanel.component}
            {#if Terminal}
                <Terminal />
            {/if}
        {/key}
    {/if}
    {#if uiStore.showStats && appStore.selectedProject}
        <StatsModal
            projectId={appStore.selectedProject.id}
            onClose={() => uiStore.showStats = false}
        />
    {/if}
    {#if showFileBrowserVal}
        <FileBrowser
            onClose={() => showFileBrowserVal = false}
            onAddProject={handleAddProject}
            onClone={handleCloneProject}
        />
    {/if}
    {#if uiStore.showSandboxConfig && appStore.selectedProject}
        <SandboxConfigModal
            project={appStore.selectedProject}
            inProgressCount={projectCounts[appStore.selectedProject.id]?.in_progress ?? 0}
            onClose={() => uiStore.showSandboxConfig = false}
            onSaved={handleSandboxSaved}
        />
    {/if}
    {#if addProjectError}
        <div class="error-toast">{addProjectError}</div>
    {/if}
    <Toast />
    <ConfirmationDialog />
    <DeleteProjectDialog />
    <CommitDialog />
    <CompressContextDialog />
    <LocaleOffer />
</div>
{/if}

<svelte:head>
    <title>{pageTitle}</title>
</svelte:head>

<style>

    .loading-screen {
        position: fixed;
        inset: 0;
        z-index: var(--z-max);
        background: var(--color-surface-0);
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 1rem;
    }

    .loading-slow {
        color: var(--color-text-muted);
        font-size: var(--text-base);
        margin: 0;
    }
    .loading-icon,
    .offline-icon {
        opacity: 0.8;
    }

    .offline-screen {
        position: fixed;
        inset: 0;
        z-index: var(--z-max);
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 1.5rem;
        background: var(--color-surface-0);
    }

    .offline-text {
        color: var(--color-column-backlog);
        font-size: var(--text-base);
        font-family: inherit;
        margin: 0;
    }

    .offline-btn {
        font-family: inherit;
        font-size: var(--text-base);
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.6rem 1.5rem;
        border: 1px solid var(--color-surface-3);
        border-radius: var(--radius-lg);
        background: var(--color-surface-0);
        color: var(--color-text-primary);
        cursor: pointer;
        transition: background var(--dur-base), border-color var(--dur-base);
    }

    .offline-btn svg {
        flex-shrink: 0;
    }

    .offline-btn:hover {
        opacity: 1;
        background: var(--color-surface-2);
        border-color: var(--color-border-bright);
    }

    .reconnecting-banner {
        position: fixed;
        top: 0;
        left: 0;
        right: 0;
        z-index: var(--z-banner);
        background: var(--color-alert-bg);
        color: var(--color-alert-text);
        text-align: center;
        padding: 6px 16px;
        font-size: var(--text-sm);
        font-weight: 600;
        display: flex;
        align-items: center;
        justify-content: center;
        gap: 8px;
        box-shadow: var(--shadow-popover);
        animation: slide-down var(--dur-md) ease-out;
    }
    .reconnecting-stale {
        font-weight: 400;
        opacity: 0.75;
        font-size: var(--text-xs);
    }
    .reconnecting-btn {
        background: rgb(from var(--color-alert-text) r g b / 0.15);
        border: 1px solid rgb(from var(--color-alert-text) r g b / 0.3);
        color: var(--color-alert-text);
        padding: 2px 10px;
        line-height: 1;
        border-radius: var(--radius-sm);
        font-size: var(--text-xs);
        font-weight: 600;
        cursor: pointer;
        transition: background var(--dur-base);
    }
    .reconnecting-btn:hover {
        opacity: 1;
        background: rgb(from var(--color-alert-text) r g b / 0.25);
    }
    @keyframes slide-down {
        from {
            transform: translateY(-100%);
        }
        to {
            transform: translateY(0);
        }
    }
    /* The banner is taken out of the flow, so the app content is moved down beside it. */
    .app.ws-disconnected {
        padding-top: 30px;
    }

    .cache-banner {
        position: fixed;
        top: 0;
        left: 0;
        right: 0;
        z-index: var(--z-banner);
        background: var(--color-alert-bg);
        color: var(--color-alert-text);
        text-align: center;
        padding: 5px 16px;
        font-size: var(--text-xs);
        font-weight: 500;
        display: flex;
        align-items: center;
        justify-content: center;
        gap: 6px;
        box-shadow: var(--shadow-popover);
        animation: slide-down var(--dur-md) ease-out;
    }
    .cache-banner svg {
        opacity: 0.6;
    }
    .app.cache-visible {
        padding-top: 28px;
    }

    .app.ws-disconnected.cache-visible {
        padding-top: 58px;
    }

    @media (max-width: 768px) {
        :global(input),
        :global(textarea),
        :global(select) {
            font-size: var(--text-lg) !important;
        }

        :global(*) {
            -webkit-tap-highlight-color: transparent;
        }

        :global(button),
        :global(a),
        :global([role="button"]) {
            touch-action: manipulation;
        }

        :global(.action-btn),
        :global(.icon-btn),
        :global(.toggle-btn),
        :global(.close-btn),
        :global(.btn-back),
        :global(.btn-send),
        :global(.btn-stop) {
            min-width: 44px;
            min-height: 44px;
        }
    }

    /* Above the board it skips to; it never needs to beat a dialog, because the focus trap keeps
       it out of the tab order while one is open. */
    .skip-link {
        position: absolute;
        top: -100%;
        left: 16px;
        z-index: var(--z-modal);
        padding: 8px 16px;
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
        font-weight: 600;
        border-radius: var(--radius-md);
        text-decoration: none;
        white-space: nowrap;
    }
    .skip-link:focus {
        top: 16px;
    }

    .app {
        display: flex;
        height: 100dvh;
        overflow: hidden;
    }
    /* Fullscreen leaves a top margin for the camera cutout on phones. */
    :global(html:fullscreen) .app {
        padding-top: env(safe-area-inset-top, 0px);
    }
    .app.task-detail :global(aside#sidebar) {
        display: none;
    }

    .main {
        flex: 1;
        display: flex;
        flex-direction: column;
        overflow: hidden;
    }
    .board-container {
        flex: 1;
        overflow: hidden;
    }
    /* The pane a person lands on with no project: it fills the column, and the settings button
       keeps the corner outside the centred column EmptyState draws. */
    .start-pane {
        position: relative;
        height: 100%;
        display: flex;
        align-items: center;
        justify-content: center;
    }
    .start-pane .icon-btn {
        position: absolute;
        top: 12px;
        right: 12px;
    }
    /* Same tier as Toast.svelte: a failed add/clone has to stay readable above the picker dialog
       it came from. */
    .error-toast {
        position: fixed;
        bottom: 24px;
        left: 50%;
        transform: translateX(-50%);
        background: var(--color-status-red-dark);
        color: var(--color-btn-text);
        padding: 10px 20px;
        border-radius: var(--radius-md);
        font-size: var(--text-base);
        z-index: var(--z-toast);
        box-shadow: var(--shadow-popover);
    }
    /* The drawer's scrim: one tier under the drawer so the drawer stays hittable, and under a
       dialog so a dialog is never dimmed by a drawer left open behind it. */
    .sidebar-backdrop {
        display: none;
    }

    @media (max-width: 768px) {
        .sidebar-backdrop {
            display: block;
            position: fixed;
            inset: 0;
            background: var(--color-backdrop);
            z-index: var(--z-overlay);
        }
    }
</style>