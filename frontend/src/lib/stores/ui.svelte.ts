import { loadAppSetting, saveAppSetting } from '$lib/storage';

/** IndexedDB app-settings key holding this browser's Review-notification choice. */
const NOTIFY_ON_REVIEW_KEY = 'notify-on-review';
const AUTO_MAXIMIZE_CODE_VIEWER_KEY = 'auto-maximize-code-viewer';
const CREATE_TASK_AUTO_START_KEY = 'create-task-auto-start';

// ─── UI Visibility State ───

export class UiStore {
    public showCreateTask = $state(false);
    public creatingChildOf = $state<string | null>(null);
    /** createTaskLineSelection is the prompt the Create Task modal opens with when an editor gutter
     * line-selection opened it; null means it opened the usual way. */
    public createTaskLineSelection = $state.raw<{ prompt: string } | null>(null);
    /** floatingTask is the floating task view (Chat only) opened after a gutter line-selection task is
     *  created. Session-only — no URL change. The stashed task covers the gap before the board socket
     *  update lands in the task list. */
    public floatingTask = $state.raw<{ projectId: string; taskId: string; task?: any } | null>(null);
    public showConfig = $state(false);
    /** settingsTab is the tab Settings opens on, named by whoever opened it: the update dot names
     *  'about', every other opener leaves it null and Settings opens where it always did. */
    public settingsTab = $state<string | null>(null);
    public showTerminal = $state(false);
    public showStats = $state(false);
    public showCardDetail = $state(false);
    public showSandboxConfig = $state(false);
    /** reviewColumnInViewOf names which project's board is showing its Review column. Written only by
     *  `Board.svelte`. */
    public reviewColumnInViewOf = $state<string | null>(null);
    /** notifyOnReview is whether this browser asks for a notification when a task enters Review. Per
     *  browser because permission and delivery are per browser — the server never sees it
     *  (docs/notifications.md). */
    public notifyOnReview = $state(false);
    /** autoMaximizeCodeViewer says whether a narrow diff column may maximize the code viewer it opens
     *  from a diff line. On until this browser stores a different answer. */
    public autoMaximizeCodeViewer = $state(true);
    /** createTaskAutoStart is the board's last Auto start choice. It starts off, and only a board create
     *  writes it: the editor's line-selection create always opens with auto start on. */
    public createTaskAutoStart = $state(false);

    /** openSettings opens Settings, optionally on a named tab; the update dot names 'about'. */
    public openSettings(tab: string | null = null): void {
        this.settingsTab = tab;
        this.showConfig = true;
    }

    constructor() {
        loadAppSetting(NOTIFY_ON_REVIEW_KEY, false).then((v: unknown) => {
            this.notifyOnReview = v === true;
        }).catch(() => {});
        loadAppSetting(AUTO_MAXIMIZE_CODE_VIEWER_KEY, true).then((v: unknown) => {
            this.autoMaximizeCodeViewer = v !== false;
        }).catch(() => {});
        loadAppSetting(CREATE_TASK_AUTO_START_KEY, false).then((v: unknown) => {
            this.createTaskAutoStart = v === true;
        }).catch(() => {});
    }

    /** persistNotifyOnReview writes this browser's choice back to its own storage. */
    persistNotifyOnReview(): void {
        saveAppSetting(NOTIFY_ON_REVIEW_KEY, this.notifyOnReview).catch(() => {});
    }

    persistAutoMaximizeCodeViewer(): void {
        saveAppSetting(AUTO_MAXIMIZE_CODE_VIEWER_KEY, this.autoMaximizeCodeViewer).catch(() => {});
    }

    persistCreateTaskAutoStart(): void {
        saveAppSetting(CREATE_TASK_AUTO_START_KEY, this.createTaskAutoStart).catch(() => {});
    }
}
