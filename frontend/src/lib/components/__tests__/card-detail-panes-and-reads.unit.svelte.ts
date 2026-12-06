// The task view owes its panel two things: it renders only the panes its layout shows, and it reads the diff
// once per move of what the panel answers for. These fail when a hidden pane mounts its contents again, when
// a shown one stops mounting them, or when one task switch pays for two reads.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

const h = vi.hoisted(() => ({
    mounts: { chat: 0, board: 0, diffComparison: 0, checkpoint: 0 },
    lazyLoads: 0,
    manifestReads: 0,
    cacheResets: 0,
    tabProps: null as null | { onTabChange: (tab: string) => void },
    getTaskDiff: vi.fn(),
    getTaskCommits: vi.fn(),
}));
h.getTaskDiff.mockResolvedValue({ parsed_files: [], truncated_files: [], original_file_stats: {} });
h.getTaskCommits.mockResolvedValue({ commits: [], base_commit: null });

vi.mock('$lib/api', () => ({
    getTaskDiff: (...a: unknown[]) => h.getTaskDiff(...a),
    getTaskCommits: (...a: unknown[]) => h.getTaskCommits(...a),
    getDiffFile: vi.fn().mockResolvedValue({ rows: [] }),
    stageTaskPaths: vi.fn(),
    toDiffFiles: () => [],
    moveTask: vi.fn(), deleteTask: vi.fn(), clearDoneTasks: vi.fn(), getTask: vi.fn(),
    startTask: vi.fn(), startSubtask: vi.fn(), updateTask: vi.fn(),
}));
vi.mock('$lib/services/task-sync', () => ({ fetchTaskSync: vi.fn().mockResolvedValue(null) }));
vi.mock('$lib/stores', () => ({
    appStore: { board: { tasks: [] }, projects: [], config: {} },
    uiStore: { floatingTask: null, showCreateTask: false, creatingChildOf: null },
    dialogStore: { showToast: vi.fn(), showConfirm: vi.fn() },
    updateTaskInBoard: vi.fn(), updateTaskAndSelection: vi.fn(), removeTaskFromBoard: vi.fn(),
}));
vi.mock('$lib/stores/streaming-tasks.svelte', () => ({ streamingTaskStore: { has: () => false, add: vi.fn(), delete: vi.fn() } }));
vi.mock('$lib/stores/diff-stats.svelte', () => ({ diffStatsStore: { get: () => undefined } }));
vi.mock('$lib/i18n', () => ({ t: (k: string) => k }));
vi.mock('$lib/storage', () => ({
    loadAppSetting: async (_k: string, d: unknown) => d,
    saveAppSetting: vi.fn(),
    loadCollapsedSections: async () => new Set<string>(),
    saveCollapsedSections: vi.fn(),
}));
vi.mock('$lib/services/diff-cache.svelte', () => ({
    DiffCache: class {
        state = { files: { 'a.ts': { path: 'a.ts', rows: [{ variant: 'added', text: '+x' }], added: 1, removed: 0, staged: false } }, untracked: {}, loading: false, baseRef: '', pending: [] };
        tracker = { hash: null, stagedPathsKey: '', untrackedN: 0 };
        async loadDiff() { h.manifestReads++; }
        reset() { h.cacheResets++; } processStats() {} applyStagedPaths() {}
        async refreshManifest() {}
        async stagePaths() { return null; }
        async stageAll() { return null; }
        async unstageAll() { return null; }
        async expandFile() { return false; }
        async ensureRows() { return false; }
        async loadUntrackedFile() { return false; }
        async reconcileDeletion() {}
        updateDiff() {}
    },
}));
vi.mock('$lib/composables/use-lazy-component.svelte', () => ({
    useLazyComponent: () => ({ component: null, loading: false, load: () => { h.lazyLoads++; } }),
}));
vi.mock('$lib/composables/use-memory-alert.svelte', () => ({ useMemoryAlert: () => ({ alert: null, dismiss: vi.fn() }) }));
vi.mock('$lib/utils/memory-stats', () => ({ projectMemoryLimitMB: () => 0, memoryAlertAction: () => null, memoryAlertSentences: () => [] }));
vi.mock('$lib/composables/use-board-dnd.svelte', () => ({
    useBoardDnd: () => ({ sectionDragState: {}, handleSectionDragOver: vi.fn(), handleSectionDragLeave: vi.fn(), handleSectionDrop: vi.fn() }),
}));
vi.mock('$lib/composables/use-subtask-hierarchy.svelte', () => ({
    useSubtaskHierarchy: () => ({ childrenMap: new Map(), consolidatedSubtaskIds: new Set(), expandedTasks: new Set(), toggleTaskExpanded: vi.fn() }),
}));
vi.mock('$lib/composables/use-multi-select-actions.svelte', () => ({
    useMultiSelectActions: () => ({ multiSelect: { hasSelection: false, clear: vi.fn() }, setup: () => () => {} }),
}));
const mobile = vi.hoisted(() => ({ isMobile: false }));
vi.mock('$lib/composables/use-is-mobile.svelte', () => ({ useIsMobile: () => mobile }));
vi.mock('$lib/composables/use-tab-return', () => ({ createTabReturn: () => ({ destroy: () => {} }) }));
vi.mock('$lib/utils/highlight-cache', () => ({ clearHighlightCache: vi.fn() }));
vi.mock('$lib/services/unsaved-edits', () => ({ confirmDiscardUnsavedEdits: async () => true }));
vi.mock('$lib/components/Chat/TaskChat.svelte', () => ({ default: () => { h.mounts.chat++; } }));
vi.mock('$lib/components/CardDetail/BoardOverview.svelte', () => ({ default: () => { h.mounts.board++; } }));
vi.mock('$lib/components/CardDetail/DiffComparison.svelte', () => ({ default: () => { h.mounts.diffComparison++; } }));
vi.mock('$lib/components/CardDetail/CheckpointOverlay.svelte', () => ({ default: () => { h.mounts.checkpoint++; } }));
vi.mock('$lib/components/CardDetail/TaskHeader.svelte', () => ({ default: () => {} }));
// A Svelte 5 client component is called (anchor, props).
vi.mock('$lib/components/CardDetail/MobileTabBar.svelte', () => ({ default: (_anchor: unknown, props: { onTabChange: (tab: string) => void }) => { h.tabProps = props; } }));
vi.mock('$lib/components/DiffViewer.svelte', () => ({ default: () => {} }));
vi.mock('$lib/components/FileEditor.svelte', () => ({ default: () => {} }));
vi.mock('$lib/components/MultiSelectBar.svelte', () => ({ default: () => {} }));
vi.mock('$lib/components/EmptyState.svelte', () => ({ default: () => {} }));
vi.mock('$lib/components/ResizeHandle.svelte', () => ({ default: () => {} }));

import CardDetail from '$lib/components/CardDetail.svelte';
import CardDetailHost from './CardDetailHost.svelte';
import type { Task } from '$lib/types';

function task(id: string): Task {
    return {
        id, project_id: 'p1', title: id, prompt: '', status: 'in_progress', branch: `b-${id}`,
        worktree_exists: true, execution_state: 'idle', created_at: 'x', updated_at: 'x',
    } as unknown as Task;
}

async function settle() {
    for (let i = 0; i < 12; i++) await Promise.resolve();
}

function reset() {
    Object.keys(h.mounts).forEach((k) => { (h.mounts as Record<string, number>)[k] = 0; });
    h.lazyLoads = 0;
    h.manifestReads = 0;
    h.cacheResets = 0;
    h.tabProps = null;
    h.getTaskCommits.mockClear();
}

beforeEach(() => { reset(); mobile.isMobile = false; });
afterEach(() => { cleanup(); mobile.isMobile = false; });

describe('the task view renders only the panes its layout shows', () => {
    it('the floating chat window mounts no board overview, no diff panel and no diff chunk', async () => {
        render(CardDetail, { props: { task: task('float'), onClose: vi.fn(), floating: true } });
        await settle();
        expect(h.mounts.chat).toBe(1);
        expect(h.mounts.board, 'the floating window is chat only').toBe(0);
        expect(h.mounts.diffComparison, 'the floating window is chat only').toBe(0);
        expect(h.lazyLoads, 'the diff chunk follows the column that draws it').toBe(0);
    });

    it('a phone on the Chat tab mounts neither hidden column', async () => {
        mobile.isMobile = true;
        render(CardDetail, { props: { task: task('phone'), onClose: vi.fn() } });
        await settle();
        expect(h.mounts.chat).toBe(1);
        expect(h.mounts.board, 'the Chat tab shows one column').toBe(0);
        expect(h.mounts.diffComparison, 'the Chat tab shows one column').toBe(0);
        expect(h.lazyLoads).toBe(0);
    });

    it('the Changes tab on a phone mounts the diff panel and asks for the chunk then', async () => {
        mobile.isMobile = true;
        render(CardDetail, { props: { task: task('phone'), onClose: vi.fn() } });
        await settle();
        expect(h.mounts.diffComparison).toBe(0);
        h.tabProps?.onTabChange('diff');
        await settle();
        expect(h.mounts.diffComparison, 'the shown Changes column renders its panel').toBe(1);
        expect(h.lazyLoads, 'the diff chunk is asked for when the column is shown').toBeGreaterThan(0);
    });

    it('the desktop layout keeps all three columns mounted', async () => {
        render(CardDetail, { props: { task: task('desk'), onClose: vi.fn() } });
        await settle();
        expect(h.mounts.chat).toBe(1);
        expect(h.mounts.board, 'desktop shows the board overview beside the chat').toBe(1);
        expect(h.mounts.diffComparison, 'desktop shows the Changes panel beside the chat').toBe(1);
    });
});

describe('the task view reads the diff once per comparison it answers for', () => {
    it('one switch between two tasks costs one manifest read and one commit read', async () => {
        let showNext = () => {};
        render(CardDetailHost, {
            props: { taskA: task('first'), taskB: task('second'), register: (fn: () => void) => { showNext = fn; } },
        });
        await settle();
        reset();

        showNext();
        await settle();

        expect(h.manifestReads, 'a task switch that costs two reads re-fetches the diff the panel already discarded').toBe(1);
        expect(h.getTaskCommits.mock.calls.length, 'the commit list moves with the manifest, not twice').toBe(1);
        expect(h.cacheResets, 'the panel starts over for another task instead of carrying the previous rows').toBe(1);
    });

    it('a task whose comparison does not move is not re-read by the layout', async () => {
        let showNext = () => {};
        render(CardDetailHost, {
            props: { taskA: task('same'), taskB: task('same'), register: (fn: () => void) => { showNext = fn; } },
        });
        await settle();
        reset();

        showNext();
        await settle();

        expect(h.manifestReads, 'the same task under another object is the same comparison').toBe(0);
    });
});
