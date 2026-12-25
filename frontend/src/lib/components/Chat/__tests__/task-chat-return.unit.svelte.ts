import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';

const h = vi.hoisted(() => ({
    getTaskThreads: vi.fn(),
    getTask: vi.fn(),
    getTaskMessages: vi.fn(),
    readCachedWindow: vi.fn(),
    getTaskTurns: vi.fn(),
    getQueuedSends: vi.fn(),
    getRefusedSends: vi.fn(),
    getQueuedTaskIds: vi.fn(),
    getDroppedTaskIds: vi.fn(),
    onQueueChanged: vi.fn(),
    onQueueFlushed: vi.fn(),
    fetchTaskSync: vi.fn(),
}));

vi.mock('$lib/api', () => ({
    sendTaskMessage: vi.fn(),
    getTaskMessages: h.getTaskMessages,
    getTaskMessageHead: vi.fn(),
    readCachedWindow: h.readCachedWindow,
    MESSAGE_JUMP_LIMIT: 25,
    getTaskTurns: h.getTaskTurns,
    deleteTaskMessagesAfter: vi.fn(),
    deleteTaskMessage: vi.fn(),
    updateTaskMessage: vi.fn(),
    updateTask: vi.fn(),
    moveTask: vi.fn(),
    resumeTask: vi.fn(),
    getTaskThreads: h.getTaskThreads,
    switchTaskThread: vi.fn(),
    forkTaskThread: vi.fn(),
    checkMessageDelete: vi.fn(),
    getOfflineStatus: vi.fn(),
    onQueueChanged: h.onQueueChanged,
    onQueueFlushed: h.onQueueFlushed,
    getQueuedTaskIds: h.getQueuedTaskIds,
    getQueuedSends: h.getQueuedSends,
    getRefusedSends: h.getRefusedSends,
    getDroppedTaskIds: h.getDroppedTaskIds,
    getTask: h.getTask,
    isFromCache: () => false,
}));

vi.mock('$lib/stores', () => ({
    appStore: { board: { tasks: [] }, projects: [], config: { providers: [] }, selectedTask: null },
    dialogStore: { showToast: vi.fn(), showConfirm: vi.fn() },
    updateTaskInBoard: vi.fn(),
    updateTaskAndSelection: vi.fn(),
}));
vi.mock('$lib/stores/streaming-tasks.svelte', () => ({
    streamingTaskStore: { has: () => false, add: vi.fn(), delete: vi.fn() },
}));
vi.mock('$lib/stores/diff-stats.svelte', () => ({ diffStatsStore: { get: () => undefined } }));
vi.mock('$lib/stores/commit-queue.svelte', () => ({ commitQueueStore: { statusOf: () => 0 } }));
vi.mock('$lib/services/stream-handler', () => ({ createStreamHandler: () => vi.fn() }));
vi.mock('$lib/services/ui-injector.svelte', () => ({
    uiInjector: { getPointVersion: () => 0, refreshSlot: vi.fn() },
    INJECTION_POINTS: { TASK_CHAT: 'task-chat' },
}));
vi.mock('$lib/services/task-sync', () => ({ fetchTaskSync: h.fetchTaskSync }));
vi.mock('$lib/services/pause-resume.svelte', () => ({
    applyOptimisticLifecycle: () => ({ scope: {}, rollback: vi.fn() }),
}));
vi.mock('$lib/stream-ref', () => ({ getAppStreamRef: () => null }));
vi.mock('$lib/composables/use-connection-restored.svelte', () => ({ useConnectionRestored: vi.fn() }));
vi.mock('$lib/composables/use-task-events.svelte', () => ({ useTaskEvents: () => ({ arm: vi.fn() }) }));
vi.mock('$lib/composables/use-chat-drafts.svelte', () => ({
    useChatDrafts: () => ({
        text: '',
        tray: { attachments: [] },
        saveOnPause: vi.fn(),
        clear: vi.fn(),
        flush: vi.fn(),
    }),
}));
vi.mock('$lib/composables/use-task-run-actions.svelte', () => ({
    useTaskRunActions: () => ({
        starting: false,
        committing: false,
        stopping: false,
        start: vi.fn(),
        stop: vi.fn(),
        commit: vi.fn(),
        moveToDone: vi.fn(),
        summarize: vi.fn(),
        cancelSummarize: vi.fn(),
    }),
}));
vi.mock('$lib/composables/use-is-mobile.svelte', () => ({ useIsMobile: () => ({ isMobile: true }) }));
vi.mock('$lib/composables/use-chat-follow.svelte', () => ({
    createChatFollow: () => ({
        el: null,
        following: true,
        intent: 0,
        pin: vi.fn(),
        stopFollowing: vi.fn(),
        destroy: vi.fn(),
    }),
}));
vi.mock('$lib/composables/use-try-extension.svelte', () => ({
    useTryExtension: () => ({
        busy: false,
        notice: '',
        consent: null,
        press: vi.fn(),
        answerConsent: vi.fn(),
        dismiss: vi.fn(),
    }),
}));
vi.mock('$lib/services/extension-manager.svelte', () => ({ extensionManager: { state: { extensions: [] } } }));
vi.mock('$lib/utils/modal-state', () => ({ isAnyModalOpen: () => false }));
vi.mock('$lib/services/unsaved-edits', () => ({ confirmDiscardUnsavedEdits: async () => true }));
vi.mock('$lib/i18n', () => ({ t: (key: string) => key }));

vi.mock('$lib/components/Chat/ChatEntries.svelte', () => ({ default: () => '' }));
vi.mock('$lib/components/Chat/ReviewBar.svelte', () => ({ default: () => '' }));
vi.mock('$lib/components/Chat/ChatForm.svelte', () => ({ default: () => '' }));
vi.mock('$lib/components/Chat/StartPanel.svelte', () => ({ default: () => '' }));
vi.mock('$lib/components/ConfigModal/ExtensionInstallConfirmModal.svelte', () => ({ default: () => '' }));

import TaskChat from '$lib/components/Chat/TaskChat.svelte';

beforeEach(() => {
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => false });
    history.replaceState(null, '', '/');
    h.getTaskThreads.mockResolvedValue([]);
    h.getTask.mockResolvedValue({ id: 't1', project_id: 'p1', execution_state: 'idle', status: 'review' });
    h.getTaskMessages.mockResolvedValue({ messages: [], hasMore: false, before: '', revision: '"r1"' });
    h.readCachedWindow.mockResolvedValue(null);
    h.getTaskTurns.mockResolvedValue({ turns: [], before: '', hasMore: false });
    h.getQueuedSends.mockReturnValue([]);
    h.getRefusedSends.mockResolvedValue([]);
    h.getQueuedTaskIds.mockReturnValue(new Set());
    h.getDroppedTaskIds.mockReturnValue(new Set());
    h.onQueueChanged.mockReturnValue(() => {});
    h.onQueueFlushed.mockReturnValue(() => {});
    h.fetchTaskSync.mockResolvedValue(null);
});

afterEach(() => {
    cleanup();
    vi.clearAllMocks();
});

describe('TaskChat return reconciliation', () => {
    it('keeps the transcript return read after the task execution prop changes', async () => {
        const props = { projectId: 'p1', taskId: 't1', taskStatus: 'review', taskExecutionState: 'idle' };
        const view = render(TaskChat, { props });
        await waitFor(() => expect(h.getTaskMessages).toHaveBeenCalledTimes(1));

        await view.rerender({ ...props, taskExecutionState: 'paused' });
        await tick();
        const readsBeforeReturn = h.getTaskMessages.mock.calls.length;

        document.dispatchEvent(new Event('visibilitychange'));

        await waitFor(() => expect(h.fetchTaskSync).toHaveBeenCalled());
        await waitFor(() => expect(h.getTaskMessages.mock.calls.length).toBeGreaterThan(readsBeforeReturn));
    });
});
