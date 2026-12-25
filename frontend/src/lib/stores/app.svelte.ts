import type { Project, Board, Config, Task, Provider } from '$lib/types';
import { loadAppSetting, saveAppSetting } from '$lib/storage';
import { getConfig } from '$lib/api/config';
import { isFromCache } from '$lib/api/cache';
import { DEFAULT_FILE_SIZE_LIMIT_BYTES } from '$lib/utils/file-drop';

// ─── Board Helpers ───
function replaceTaskById(tasks: Task[], taskId: string, task: Task): Task[] | null {
    const idx = tasks.findIndex(t => t.id === taskId);
    if (idx === -1) return null;
    const home = tasks.findIndex(t => t.id === task.id);
    if (home === -1 || home === idx) {
        const next = [...tasks];
        next[idx] = task;
        return next;
    }
    return tasks.filter((_, i) => i !== idx);
}

/** updateTaskInBoard replaces a task in the board list; it does nothing when the id is not in it. */
export function updateTaskInBoard(appStore: AppStore, taskId: string, updated: Task): void {
    const board = appStore.board;
    if (!board) return;
    const tasks = replaceTaskById(board.tasks || [], taskId, updated);
    if (!tasks) return;
    appStore.board = { ...board, tasks };
}

/** updateTaskAndSelection replaces a task in the board list, and in `selectedTask` when the detail view
 * is open on it. The detail reads its props from `selectedTask`, so the board list alone leaves it on
 * the old row. */
export function updateTaskAndSelection(appStore: AppStore, updated: Task): void {
    updateTaskInBoard(appStore, updated.id, updated);
    if (appStore.selectedTask?.id === updated.id) appStore.selectedTask = updated;
}

/** removeTaskFromBoard drops a task row from the board on screen. */
export function removeTaskFromBoard(appStore: AppStore, taskId: string): void {
    const board = appStore.board;
    if (!board) return;
    appStore.board = { ...board, tasks: board.tasks.filter(t => t.id !== taskId) };
}

/** appendTaskToBoard adds a task to the board, and does nothing when no board is on screen: an
 * optimistic card belongs to the board this browser is looking at, and a card with no board under it
 * would be a list nothing owns. A card whose id the board already carries is rewritten in place rather
 * than opened twice. */
export function appendTaskToBoard(appStore: AppStore, task: Task): void {
    const board = appStore.board;
    if (!board) return;
    const tasks = board.tasks || [];
    appStore.board = { ...board, tasks: replaceTaskById(tasks, task.id, task) ?? [...tasks, task] };
}

/**
 * applyResolvedTasksToBoard lands the answers of one queue flush on the board: an optimistic id becomes
 * the task the server created, and a real id takes the newer state a later queued action produced.
 * Tasks the flush did not answer keep what this browser holds.
 */
export function applyResolvedTasksToBoard(appStore: AppStore, resolved: Map<string, Task>): void {
    const board = appStore.board;
    if (!board) return;
    let tasks = board.tasks || [];
    for (const [id, answer] of resolved) {
        const next = replaceTaskById(tasks, id, resolved.get(answer.id) || answer);
        if (next) tasks = next;
    }
    appStore.board = { ...board, tasks };
}

// ─── Domain State ───

export interface EditTaskData {
    taskId: string;
    projectId: string;
    taskTitle: string;
    editProviders: Provider[];
    editModel: string;
    editUrl: string;
    editReasoningEffort: string;
    editOperatingMode: string;
    editAutoMerge: boolean;
    editSubtasksAutoMerge: boolean;
    taskHasParent: boolean;
    targetBranch: string;
    baseRef: string;
}

export class AppStore {
    public projects = $state.raw<Project[]>([]);
    public selectedProject = $state.raw<Project | null>(null);
    public board = $state.raw<Board | null>(null);
    public selectedTask = $state.raw<Task | null>(null);
    public config = $state.raw<Config | null>(null);

    /** projectTerminalPorts are the port mappings the project-level terminal holds open. */
    public projectTerminalPorts = $state.raw<Array<{ host_port: number; container_port: number }>>([]);

    /** tasks is the task list on screen, derived from the board, so the board a panel reads and the list
     * the board draws are the same value; there is no second stored task list. */
    get tasks(): Task[] {
        return this.board?.tasks || [];
    }

    /**
     * The byte ceiling one file moves under on this server — the size its too-large refusal quotes, so the
     * browser never turns away a file the server would have taken. A config naming none means the default,
     * never 0, which would refuse every file.
     */
    get fileSizeLimitBytes(): number {
        const megabytes = this.config?.file_size_limit_mb;
        return megabytes && megabytes > 0 ? megabytes * 1024 * 1024 : DEFAULT_FILE_SIZE_LIMIT_BYTES;
    }

    public sidebarCollapsed = $state(false);

    public showEditTask = $state(false);
    public editTaskData = $state.raw<EditTaskData | null>(null);

    public pwaInstallPrompt = $state.raw<Event | null>(null);
    public pwaInstalled = $state(false);

    // One in-flight config refresh — see refreshConfig(). Not reactive state: nothing
    // renders it, and making it $state would give every reader a dependency on a
    // bookkeeping field.
    private configRefresh: Promise<void> | null = null;

    constructor() {
        loadAppSetting('kanban-sidebar-collapsed', false).then((v: unknown) => {
            this.sidebarCollapsed = v === true || v === 'true';
        }).catch(() => {});
    }

    /** persistSidebarCollapsed writes the sidebar state to IndexedDB; call it from a component $effect. */
    persistSidebarCollapsed(): void {
        saveAppSetting('kanban-sidebar-collapsed', this.sidebarCollapsed).catch(() => {});
    }

    /**
     * refreshConfig re-reads the server config so providers the server derives per request — an agent
     * extension IS a provider (`agent://<name>`) from the moment it is installed and enabled — reach
     * every provider list in the UI without a page reload.
     *
     * Best-effort: a failed fetch leaves the config in hand untouched (the reconnect refresh retries),
     * and a copy served from the offline cache is never applied over a live one — that copy predates
     * the change this call exists to read.
     *
     * Concurrent calls share one request: installing or toggling extensions broadcasts an
     * extension_change per operation, and each would otherwise fetch.
     */
    refreshConfig(): Promise<void> {
        this.configRefresh ??= (async () => {
            try {
                const c = await getConfig();
                if (!isFromCache(c) || !this.config) this.config = c;
            } catch {
                // Offline with nothing cached: the config already in hand keeps showing.
            } finally {
                this.configRefresh = null;
            }
        })();
        return this.configRefresh;
    }
}
