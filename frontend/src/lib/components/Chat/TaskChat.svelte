<script lang="ts">
    import { onMount, onDestroy, untrack, tick } from 'svelte';
    import type { StreamEvent, StreamEventType, Provider, Thread, ChatEntry, TaskMessage, Task, ChatTurn } from '$lib/types';
    import type { DiffManifest } from '$lib/types/diff';
    import { AGENT_URL_PREFIX, isAgentProvider } from '$lib/types';
    import { sendTaskMessage, getTaskMessages, getTaskMessageHead, readCachedWindow, type MessageWindow, MESSAGE_JUMP_LIMIT, getTaskTurns, deleteTaskMessagesAfter, deleteTaskMessage, updateTaskMessage, stopTask, updateTask, moveTask, getTaskThreads, switchTaskThread, forkTaskThread, checkMessageDelete, commitAndDone, summarizeTask, compactTask, getOfflineStatus, onQueueChanged, onQueueFlushed, getQueuedTaskIds, getQueuedSends, getRefusedSends, getDroppedTaskIds, getTask, isFromCache, type AppStream, type SendResult } from '$lib/api';
    import { PENDING_SEND_ID_PREFIX, pendingSendEntries } from '$lib/utils/pending-sends';
    import { appStore, dialogStore, updateTaskInBoard, updateTaskAndSelection } from '$lib/stores';
    import { streamingTaskStore } from '$lib/stores/streaming-tasks.svelte';
    import { diffStatsStore } from '$lib/stores/diff-stats.svelte';
    import { commitQueueStore } from '$lib/stores/commit-queue.svelte';
    import { StreamState } from '$lib/services/stream-state.svelte';
    import { createStreamHandler } from '$lib/services/stream-handler';
    import { uiInjector, INJECTION_POINTS } from '$lib/services/ui-injector.svelte';
    // The version read is the dependency: deleting it stops the slot re-rendering when extensions change.
    $effect(() => {
        const _v = uiInjector.getPointVersion(INJECTION_POINTS.TASK_CHAT);
        uiInjector.refreshSlot(INJECTION_POINTS.TASK_CHAT, { component: 'TaskChat', taskId, projectId });
    });
    import { DRAFT_SAVE_DEBOUNCE_MS } from '$lib/constants';
    import { draftMayPaint, draftNeedsSave, draftAttachmentsMayPaint, draftAttachmentsNeedSave, rememberedAttachments, type StoredDraft, type StoredDraftAttachments } from '$lib/utils/chat-draft';
    import { mergeQueuedUpdate, taskIsInFlight } from '$lib/utils/task-utils';
    import { effectiveStartTaskKey, matchShortcut } from '$lib/utils/keyboard';
    import { isAnyModalOpen } from '$lib/utils/modal-state';
    import { confirmDiscardUnsavedEdits } from '$lib/services/unsaved-edits';
    import { trustedExecutionState, isTaskPaused } from '$lib/utils/execution-state';
    import { offersResume } from '$lib/utils/review-bar';
    import { reselectProvider, getProviderDisplayName } from '$lib/utils/providers';
    import { buildEntriesFromMessages, mergeLoadedHistory, buildEntryMetas, computeLastUserMessageIds, findLastUserMessageBefore, trimEntriesForRegenerate, pendingToolIds, endsOnReviewResult, takeEchoMatch, removeFailedSend, removeDismissedError, applyMessageEdit } from '$lib/utils/chat-entries';
    import { getAppStreamRef } from '$lib/stream-ref';
    import { useConnectionRestored } from '$lib/composables/use-connection-restored.svelte';
    import { useTaskEvents } from '$lib/composables/use-task-events.svelte';
    import { getDraftText, setDraftText, loadDraftAttachments, saveDraftAttachments, clearDraftAttachments, type DraftAttachment } from '$lib/storage';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import { t } from '$lib/i18n';
    import { createChatFollow } from '$lib/composables/use-chat-follow.svelte';
    import { appliedRevision, applyWindowRead, isStaleHistoryRead, newestWindowUnchanged, prependRows, replayBufferOwed, resolveAnchor, anchorScrollDelta, readerScrolledUp, noticeForWindowRead, windowIsReading, jumpFloor, pageUntilRowLands, type MeasuredEntry, type ScrollAnchor, type WindowRead, type WindowReadNotice } from '$lib/utils/chat-window';
    import { createTabReturn } from '$lib/composables/use-tab-return';
    import { fetchTaskSync } from '$lib/services/task-sync';
    import { heldFromDigest, resyncPlan, type HeldConversation } from '$lib/utils/task-sync';
    import ChatForm from './ChatForm.svelte';
    import ChatEntries from './ChatEntries.svelte';
    import ReviewBar from './ReviewBar.svelte';
    import { extensionManager } from '$lib/services/extension-manager.svelte';
    import { devRowForProject } from '$lib/utils/dev-extension';
    import { useTryExtension } from '$lib/composables/use-try-extension.svelte';
    import ExtensionInstallConfirmModal from '../ConfigModal/ExtensionInstallConfirmModal.svelte';
    import StartPanel from './StartPanel.svelte';

    let { projectId, taskId, taskPrompt = '', taskStatus = 'backlog', taskExecutionState = '', taskSummarizing = false, hasStagedChanges: hasStagedChangesProp, onRefreshDiff, onMoveTask, onViewChanges, onReloadDiff, openCheckpointHash = '', onToggleFullscreen, isChatFullscreen, onChatInputFocus, onChatInputBlur, onMessageSent, onTaskDone }: { projectId: string; taskId: string; taskPrompt?: string; taskStatus?: string; taskExecutionState?: string; taskSummarizing?: boolean; hasStagedChanges?: boolean; onRefreshDiff?: (data: DiffManifest) => void; onMoveTask?: (status: string) => void; /** The chat moved the files under the Changes panel — a thread switch, a rewind that followed a deletion, a fork an edit retired — so reload it, never just clear it. */ onReloadDiff?: () => void; onViewChanges?: (commitHash: string, commitLabel?: string) => void; /** Which checkpoint the Changes panel is showing, so its band reads as the open one. */ openCheckpointHash?: string; onToggleFullscreen?: () => void; isChatFullscreen?: boolean; /** Focus entered / left the chat input — the owner of the maximize decides what that means. */ onChatInputFocus?: () => void; onChatInputBlur?: () => void; /** A message was sent — the auto maximize ends with the send, whatever the request did next. */ onMessageSent?: () => void; /** A Done click in the review bar succeeded — the view that owns navigation decides what happens next. Fires on a commit deferred to a conflict-resolution turn too, where the task stays in progress: the click still meant "I'm finished with it". */ onTaskDone?: () => void } = $props();

    // The composable owns the scroll container, atBottom and pinning. ChatEntries shares it, because it
    // renders both.
    const follow = createChatFollow();
    // The opening read of the conversation is in flight.
    let historyLoading = $state(false);
    /** Set when the transcript may not be current: read from this device's mirror, or not read at all. */
    let historyNotice = $state<WindowReadNotice>(null);
    /** The entry the gap notice sits above; empty when the transcript is contiguous. */
    let gapAboveEntryId = $state('');
    /** The stream this chat holds its task key on, set while the chat is mounted. */
    let heldStream: AppStream | null = null;
    /** Rows every window has delivered, oldest first; the transcript is rebuilt from these. */
    let historyRows: TaskMessage[] = [];
    /** The conversation's opening page, read by the go-to-first control. Its own list rather than
     * `historyRows`: those are the walk's rows, and the walk's cursor names their oldest. */
    let headRows: TaskMessage[] = [];
    /** Where the next-older window starts, and whether there is one. */
    let earlierCursor = $state('');
    let hasEarlier = $state(false);
    /** Strong ETag of the newest window on screen; empty when no live baseline is known. */
    let historyRevision = '';
    /** The conversation this transcript was built from, as the sync digest named it. Only an applied read
     * writes here. */
    let appliedConversation: HeldConversation = { epoch: '', revision: 0, messages: 0, thread: '' };
    /** True when this transcript threw away content no later read can redraw, so the next return must re-read. */
    let transcriptDiverged = false;
    /** Identifies the newest history read; older reads are discarded. */
    let historyReadSeq = 0;
    let loadingEarlier = $state(false);
    /** The window read in flight, so a scroll to the top edge and a jump to a prompt share one page. */
    let earlierInFlight: Promise<boolean> | null = null;
    /** The prompts the header can name, oldest first, and where the next-older page of them starts. A
     * window counted in answers does not hold the prompt that opened a long turn; this read does. */
    let chatTurns = $state<ChatTurn[]>([]);
    let turnsCursor = '';
    let turnsHasMore = $state(false);
    // The composer's draft, text and images; `utils/chat-draft` owns the rule.
    let inputValue = $state('');
    let draftSaveTimer: ReturnType<typeof setTimeout> | null = null;
    let draftAttachments = $state<DraftAttachment[]>([]);

    /** This tab's belief about one draft store: what it holds (`null` until the opening read answers) and
     * how many writes this tab made, so a read can tell whether one overtook it. */
    interface DraftBelief<T> {
        task: string | null;
        stored: T;
        writes: number;
    }

    const textDraft: DraftBelief<StoredDraft> = { task: null, stored: null, writes: 0 };
    const trayDraft: DraftBelief<StoredDraftAttachments> = { task: null, stored: null, writes: 0 };
    let draftReadSeq = 0;
    let attachmentsReadSeq = 0;

    /** Opens a draft read and returns the write count it must still find unchanged to be allowed to paint.
     * The belief survives a re-run and resets only on another task: a board frame re-runs these reads, and a
     * belief forgotten mid-flight turns the next deletion into one nobody sent. */
    function openDraftRead<T>(draft: DraftBelief<T | null>, task: string): number {
        if (task !== draft.task) {
            draft.task = task;
            draft.stored = null;
            draft.writes = 0;
        }
        return draft.writes;
    }

    function cancelDraftSaveTimer() {
        if (draftSaveTimer) {
            clearTimeout(draftSaveTimer);
            draftSaveTimer = null;
        }
    }

    /** The only writer, so the belief stays true. `''` removes the draft. */
    function writeDraftText(text: string) {
        cancelDraftSaveTimer();
        textDraft.stored = text;
        textDraft.writes++;
        setDraftText(taskId, text).catch(() => {});
    }

    $effect(() => {
        const task = taskId;
        const seq = ++draftReadSeq;
        const writesAtReadStart = openDraftRead(textDraft, task);
        const believed = textDraft.stored;
        getDraftText(task).then(saved => {
            if (destroyed || seq !== draftReadSeq) return;
            if (!draftMayPaint(inputValue, believed, textDraft.writes !== writesAtReadStart)) return;
            const stored = saved ?? '';
            inputValue = stored;
            textDraft.stored = stored;
        }).catch(() => {});
    });

    $effect(() => {
        const task = taskId;
        const seq = ++attachmentsReadSeq;
        const writesAtReadStart = openDraftRead(trayDraft, task);
        loadDraftAttachments(task).then(atts => {
            if (destroyed || seq !== attachmentsReadSeq) return;
            const kept = atts.filter(a => a && a.mimeType && a.data);
            if (!draftAttachmentsMayPaint(draftAttachments, trayDraft.writes !== writesAtReadStart)) return;
            draftAttachments = kept;
            trayDraft.stored = rememberedAttachments(kept);
        }).catch(() => {});
    });

    /** The tray as the form binds it, so no write can skip the path that keeps the store in step. */
    const tray = {
        get attachments() { return draftAttachments; },
        set attachments(atts: DraftAttachment[]) { writeDraftAttachments(atts); },
    };

    /** The tray's only writer besides a read's answer. */
    function writeDraftAttachments(atts: DraftAttachment[]) {
        draftAttachments = atts;
        if (!draftAttachmentsNeedSave(trayDraft.stored, atts)) return;
        trayDraft.stored = rememberedAttachments(atts);
        trayDraft.writes++;
        saveDraftAttachments(taskId, atts).catch(() => {});
    }

    /** Empties the tray and deletes its draft whatever the belief says: the send took the images, or the
     * task did. */
    function dropDraftAttachments() {
        draftAttachments = [];
        trayDraft.stored = [];
        trayDraft.writes++;
        clearDraftAttachments(taskId).catch(() => {});
    }

    function flushDraftText() {
        if (draftNeedsSave(textDraft.stored, inputValue)) writeDraftText(inputValue);
    }

    // One write per pause in typing rather than one per keystroke.
    function handleInputSave(val: string) {
        cancelDraftSaveTimer();
        if (!draftNeedsSave(textDraft.stored, val)) return;
        draftSaveTimer = setTimeout(() => {
            draftSaveTimer = null;
            writeDraftText(val);
        }, DRAFT_SAVE_DEBOUNCE_MS);
    }

    // handleClearDraft empties the text and the tray. ChatForm calls it synchronously before the send.
    function handleClearDraft() {
        writeDraftText('');
        dropDraftAttachments();
    }

    let providers: Provider[] = $state([]);
    let selectedModel = $state('');
    let selectedUrl = $state('');
    let selectedReasoningEffort = $state('');
    let operatingMode = $state('act');
    // True while a local update of the task config is in flight, so the board store's $effect cannot
    // overwrite the selection with a stale value from the server.
    let isUpdatingTask = $state(false);
    let isAgentSelected = $derived(() => {
        if (!selectedUrl) return false;
        if (selectedUrl.startsWith(AGENT_URL_PREFIX)) return true;
        const p = providers.find(p => p.url === selectedUrl);
        return p ? isAgentProvider(p) : false;
    });

    /** The name the selected provider gives itself. For an agent that is the `display_name` in its manifest,
     * because the core names no agent. Empty when nothing is selected, so MessageStats answers with its own
     * fallback. */
    let selectedProviderName = $derived.by(() => {
        const p = providers.find(p => p.url === selectedUrl);
        return p ? getProviderDisplayName(p, providers) : '';
    });

    let stream = new StreamState();
    let entries = $derived(stream.state.entries);
    let currentAssistantId = $derived(stream.state.currentAssistantId);
    let pendingCheckpoints = $derived(stream.state.pendingCheckpoints);
    let checkpointLabels = $derived(stream.state.checkpointLabels);
    let checkpointCommitHashes = $derived(stream.state.checkpointCommitHashes);
    let checkpointHashesVersion = $derived(stream.state.checkpointHashesVersion);
    let awaitingResponse = $derived(stream.state.awaitingResponse);
    let lockWait = $derived(stream.state.lockWait);
    let queuePosition = $derived(stream.state.queuePosition);
    let queueEstimatedWait = $derived(stream.state.queueEstimatedWait);
    let promptProgress = $derived(stream.state.promptProgress);
    let retryCount = $derived(stream.state.retryCount);
    let retryError = $derived(stream.state.retryError);

    let lastSentMessage: string | null = $state(null);
    let lastSentEntryId: string | null = $state(null); // temp ID of last optimistic entry
    let isStarting = $state(false);
    let isCommitting = $state(false);

    let threadSwitching = $state(false); // true while a thread switch is in-flight
    /** True from a "New Thread" click until its fork lands and its send goes out: the transcript holds a
     * question that is on its way to being answered. */
    let startingTurn = $state(false);
    // suppressEvents replays the buffer only while the task is in flight, so a stale buffer cannot draw
    // entries that will not arrive. isLoading counts because the board's status lags the turn that frame
    // announces.
    let suppressEvents = $state(true);
    $effect(() => { suppressEvents = taskStatus !== 'in_progress' && !isLoading; });

    // rowExecutionState holds the execution_state of the task row as last read; rowStateBoardCopy is the
    // board's copy at that moment.
    let rowExecutionState = $state<string | null>(null);
    let rowStateBoardCopy = $state('');
    let knownExecutionState = $derived(
        trustedExecutionState(rowExecutionState, rowStateBoardCopy, taskExecutionState),
    );
    /** noteTaskRow records what the task row said, with the board's copy at the time of that read.
     * trustedExecutionState() drops the recorded value once the board's copy moves, because that move is
     * newer. */
    function noteTaskRow(executionState: string | undefined, readAgainst = taskExecutionState) {
        rowExecutionState = executionState || null;
        rowStateBoardCopy = readAgainst;
    }

    let lastExecutionState: string | undefined;
    $effect(() => {
        const was = lastExecutionState;
        lastExecutionState = taskExecutionState;
        // The value at mount is not a stop: a task opened while it runs has live calls.
        if (was === undefined || taskIsInFlight(taskExecutionState) || !taskIsInFlight(was)) return;
        stream.dropUnresolvedToolCalls();
    });

    // The row says a turn is running and the board's copy says it is not, and the row wins: the screen would
    // keep saying "Agent is responding" with nothing left to correct it. So the view asks the server, as a
    // returning tab does (docs/reconnection.md → A row reading the board's copy cannot be ordered against).
    $effect(() => {
        if (!taskIsInFlight(knownExecutionState) || taskIsInFlight(taskExecutionState)) return;
        void reconcileAfterAbsence();
    });
    let queueStatus = $derived(commitQueueStore.statusOf(projectId, taskId));

    // A task of an authoring project loads its own version from here. The row comes from the app-wide list,
    // so a reload elsewhere shows up without this view asking again.
    const devRow = $derived(devRowForProject(extensionManager.state.extensions, projectId));
    // useTryExtension() owns the button's busy flag, the sentence it leaves behind and the host-access
    // question, which the consent tests drive without mounting this view.
    const tryExtension = useTryExtension(() => devRow?.id ?? '', () => taskId);
    const isTryingExtension = $derived(tryExtension.busy);
    const tryExtensionNotice = $derived(tryExtension.notice);

    async function handleTryExtension() {
        await tryExtension.press();
    }

    let threads: Thread[] = $state([]);
    let activeThreadId = $state('');

    let stopping = $state(false);
    let isSummarizing = $derived(taskSummarizing);
    // True while this task holds a streaming call or its row says it runs. After a page refresh
    // streamingTaskStore is empty and knownExecutionState carries the running state.
    let isLoading = $derived(!stopping && (streamingTaskStore.has(taskId) || knownExecutionState === 'running'));

    /** Text from this turn is still arriving on this screen. `isLoading` cannot answer that: a Stop clears it
     * so the input comes back, while the cancelled call is still sending what it had buffered. */
    let generatingContent = $derived(streamingTaskStore.has(taskId) || entries.some(e => e.isStreaming));

    // The index the regenerate button gates on.
    let lastEntryIdx = $derived(entries.length - 1);

    let showStartButton = $derived(taskStatus === 'backlog' && !isLoading);

    // The last entry ignoring the client-side error notices (connection lost, queued). An error entry sits
    // after the message it relates to, so the Resume and Restart conditions must look past it.
    let lastNonErrorEntry = $derived([...entries].reverse().find(e => e.role !== 'error'));

    // A task stopped mid-run stays in the In Progress column, and ReviewBar offers Resume over the input.
    // The answer comes from the task row, not the board's copy.
    let isPaused = $derived(isTaskPaused(knownExecutionState));

    // Hidden while paused, where the Resume bar replaces it, and while summarizing, so the ChatForm spinner
    // stays visible.
    let showRestartButton = $derived(
        taskStatus === 'in_progress' &&
        !isLoading &&
        !awaitingResponse &&
        !isPaused &&
        !isSummarizing &&
        queuePosition === 0 &&
        lastNonErrorEntry !== undefined &&
        lastNonErrorEntry.role === 'user' &&
        entries.some(e => e.role === 'assistant')
    );

    let showResumeButton = $derived(offersResume({
        taskStatus,
        loading: isLoading,
        generating: generatingContent,
        summarizing: isSummarizing,
        awaitingResponse,
        startingTurn,
        lastEntry: lastNonErrorEntry,
    }));

    // The user message ids with no assistant response after them. Safe on a window: the window always ends
    // on the newest row.
    let lastUserMessageIds = $derived(computeLastUserMessageIds(entries));

    let entryMetas = $derived.by(() => {
        // A checkpoint hash lands in a Map, so reading the version is what re-runs this when one arrives.
        void checkpointHashesVersion;
        return buildEntryMetas({
            entries,
            pendingCheckpoints,
            checkpointLabels,
            checkpointCommitHashes,
            threads,
            hasEarlier,
            lastUserMessageIds,
            streaming: isLoading,
        });
    });

    function genId(): string {
        return Math.random().toString(36).slice(2, 10);
    }

    // These handlers keep one identity for the life of the component, so a ChatMessage prop does not change
    // on every render.
    function handleMsgDelete(entry: ChatEntry) {
        const idx = entries.findIndex(e => e.id === entry.id);
        if (idx === 0) return; // first message cannot be deleted
        handleDeleteRequest(entry.id);
    }
    async function handleMsgFork(msgId: string, origContent: string, newContent: string, atts?: Array<{ mimeType: string; data: string }>) {
        await handleEditFork(msgId, origContent, newContent, atts);
    }
    async function handleMsgSend(msgId: string, origContent: string, newContent: string, atts?: Array<{ mimeType: string; data: string }>) {
        await handleEditSend(msgId, origContent, newContent, atts);
    }
    function handleMsgNavigateTask(targetTaskId: string) {
        const task = appStore.board?.tasks.find(t => t.id === targetTaskId);
        if (task) {
            const url = new URL(location.href);
            url.searchParams.set('task', targetTaskId);
            history.pushState(null, '', url);
            appStore.selectedTask = task;
        }
    }

    // Follows a model or provider change made elsewhere (inline edit, settings). The update is skipped while
    // a local updateTask is in flight, so a stale row cannot overwrite the selection.
    $effect(() => {
        const boardTask = appStore.board?.tasks.find(t => t.id === taskId);
        if (boardTask) {
            let changed = false;
            if (!isUpdatingTask && boardTask.llama_server_url && boardTask.llama_server_url !== selectedUrl) {
                selectedUrl = boardTask.llama_server_url;
                changed = true;
            }
            if (!isUpdatingTask && boardTask.model_name && boardTask.model_name !== selectedModel) {
                selectedModel = boardTask.model_name;
                changed = true;
            }
            if (!isUpdatingTask && boardTask.reasoning_effort) selectedReasoningEffort = boardTask.reasoning_effort;
            if (!isUpdatingTask) operatingMode = boardTask.operating_mode ?? 'act';
            if (changed) updateContextLimit();
        }
    });

    function readThreadFromUrl(): string | null {
        return new URLSearchParams(location.search).get('thread');
    }

    function updateThreadUrl(threadId: string) {
        const url = new URL(location.href);
        url.searchParams.set('thread', threadId);
        history.pushState({ task: taskId, thread: threadId }, '', url.toString());
    }

    // resetStreamState drops the stream state, the ETag baseline and the opening page, which all belong to
    // the thread being left.
    function resetStreamState() {
        stream.resetForThreadSwitch();
        historyRevision = '';
        dropHeadRows();
    }

    /** dropHeadRows empties the opening page: a conversation that was replaced must not carry the first
     * rows of another thread in front of it. */
    function dropHeadRows(): void {
        headRows = [];
    }

    function mergeTaskIntoBoard(updated: any) {
        const existing = appStore.board?.tasks.find(t => t.id === taskId);
        const merged = existing ? mergeQueuedUpdate(existing, updated) : updated;
        updateTaskInBoard(appStore, taskId, merged);
    }

    type SendRequest = {
        attachments?: Array<{ mimeType: string; data: string }>;
        /** The thread already holds this text, so the send means "answer what the thread holds". */
        regenerate?: boolean;
        /** The optimistic entry on screen for this send, which the echo renames to the id of the row. */
        entryId?: string;
        /** Take the thread back to this row as the message lands. The server does it, so truncating and
         * running are one step: see handleTaskSend(). */
        replaceMessageId?: string;
    };

    /** sendWithTracking records the send for the echo and returns the message result, or null on failure. */
    async function sendWithTracking(msg: string, request: SendRequest = {}): Promise<SendResult | null> {
        lastSentMessage = msg;
        lastSentEntryId = request.entryId ?? null;
        stream.state.awaitingResponse = true;
        try {
            return await sendTaskMessage({
                projectId,
                taskId,
                content: msg,
                modelName: selectedModel,
                serverUrl: selectedUrl,
                attachments: request.attachments,
                reasoningEffort: selectedReasoningEffort || undefined,
                regenerate: request.regenerate,
                replaceMessageId: request.replaceMessageId,
            });
        } catch {
            stream.state.awaitingResponse = false;
            return null;
        }
    }

    /** The frames an anchor is re-read over while lazily rendered rows find their height; see settleOnRow(). */
    const ANCHOR_SETTLE_FRAMES = 20;

    /** The cards this view stopped drawing. Nothing deletes them server-side, so the dismissal is remembered
     * here, otherwise a re-derive of the queue draws them again. */
    const dismissedNotices = new Set<string>();

    /** appendErrorEntry adds an entry this screen shows and never persists. */
    function appendErrorEntry(code: string, message: string) {
        stream.state.entries = [...stream.state.entries, {
            id: genId(),
            role: 'error',
            content: message,
            isStreaming: false,
            error: { code, message },
            createdAt: new Date().toISOString(),
            local: true,
        }];
    }

    /**
     * A network failure queued the send: mark the optimistic row queued and add a notice that lives only in
     * this UI until the queue flushes. The action id keeps a re-derive of the queue from drawing the message
     * twice.
     */
    function handleQueuedSend(content: string, entryId?: string, actionId?: string) {
        const entry = entryId
            ? stream.state.entries.find(e => e.id === entryId)
            : [...stream.state.entries].reverse().find(e => e.role === 'user' && e.content === content);
        if (entry) {
            entry.queued = true;
            if (actionId) entry.actionId = actionId;
        }
        appendErrorEntry('send_queued', t('chat.task.sendQueued'));
    }

    function markStreaming() {
        streamingTaskStore.add(taskId);
    }

    function markNotStreaming() {
        streamingTaskStore.delete(taskId);
        stream.state.queuePosition = 0;
        stream.state.queueEstimatedWait = 0;
        stream.state.streamTokenCount = 0;
        stream.state.contextState = { ...stream.state.contextState, used: stream.state.lastPromptTokens };
        stream.state.promptProgress = 0;
    }

    const _handleStreamEvent = createStreamHandler(stream, {
        genId,
        scroll,
        markStreaming,
        markNotStreaming,
        onRefreshDiff: (data) => onRefreshDiff?.(data),
        onThreadSwitch: () => onReloadDiff?.(),
        loadHistory,
        updateActiveThread,
        updateThreadUrl,
        runInFlight: () => taskIsInFlight(knownExecutionState) || streamingTaskStore.has(taskId),
        onDiverged: () => { transcriptDiverged = true; },
    });

    /** handleEvent answers the user_message echo itself and delegates every other frame to the stream
     * handler. */
    function handleEvent(event: StreamEvent) {
        if (event.type === 'user_message') {
            const data = event.data as { id?: string; role: string; content: string; thread_id?: string; attachments?: Array<{ mimeType: string; data: string }> };
            if (lastSentMessage === data.content) {
                const entryId = lastSentEntryId;
                // Read the id before clearing it, so a second echo of one send renames nothing twice.
                lastSentMessage = null;
                lastSentEntryId = null;
                const entry = takeEchoMatch(stream.state.entries, { entryId, content: data.content });
                if (entry && data.id) {
                    entry.id = data.id;
                    if (data.thread_id) entry.threadId = data.thread_id;
                    if (data.attachments) entry.attachments = data.attachments;
                }
                // An id that resolves to no row is not this echo's row; the frame goes through and appends.
                if (entry || !data.id) return;
            }
        }
        _handleStreamEvent(event, suppressEvents);
    }

    /** updateProvidersFromStore reads the provider list from the app store after a settings change. */
    function updateProvidersFromStore() {
        const cfg = appStore.config;
        if (cfg && cfg.providers) {
            providers = cfg.providers;
            const next = reselectProvider(cfg, providers, selectedUrl, selectedModel);
            if (next) {
                selectedUrl = next.url;
                selectedModel = next.model;
            }
            updateContextLimit();
        }
    }

    // The provider list can change while this chat stays open: enabling an agent extension makes the server
    // report a new one. untrack() keeps the state this sync reads and writes from making the effect re-run
    // itself.
    $effect(() => {
        const cfg = appStore.config;
        if (cfg) untrack(updateProvidersFromStore);
    });

    function updateContextLimit() {
        let provider = providers.find(p => p.url === selectedUrl);
        // An agent is named by a URL under AGENT_URL_PREFIX, so any agent provider answers for the window.
        if (!provider && selectedUrl.startsWith(AGENT_URL_PREFIX)) {
            provider = providers.find(p => isAgentProvider(p));
        }
        if (!provider) {
            stream.state.contextState = { ...stream.state.contextState, limit: 0 };
            return;
        }
        const model = provider.models.find((m: { name: string }) => m.name === selectedModel);
        stream.state.contextState = { ...stream.state.contextState, limit: (model as { context_window?: number })?.context_window || 0 };
    }

    /** A newest-window read that has gone out and not yet been drawn. Its place in the read order is
     * claimed when it goes out, not when it lands: the newest read issued is the one that may paint, which
     * is what lets the open ask early and apply after a read it started in between. */
    interface WindowReadInFlight {
        seq: number;
        read: Promise<MessageWindow>;
    }

    /** issueWindowRead sends for the newest window without waiting for it. The window route answers for
     * whichever thread is current and names none, so this needs nothing but the task. */
    function issueWindowRead(knownRevision = ''): WindowReadInFlight {
        const seq = ++historyReadSeq;
        const read = getTaskMessages(projectId, taskId, { knownRevision });
        // A read its caller never applies — a thread switch superseded it, or the chat unmounted first —
        // still has to have its failure consumed, or it surfaces as an unhandled rejection.
        read.catch(() => {});
        return { seq, read };
    }

    /** readTaskRow reads the task row and records what it said. execution_state decides whether an
     * unanswered tool call is work or a leftover. A failed read leaves the board's copy in charge. */
    async function readTaskRow(): Promise<Task | null> {
        const readAgainst = taskExecutionState;
        try {
            const row = await getTask(projectId, taskId);
            noteTaskRow(row.execution_state, readAgainst);
            return row;
        } catch {
            return null;
        }
    }

    /** paintHeldWindow draws what this browser holds of the conversation while its read of the newest window
     * is still out: the last Review result it saw, and nothing else. A window ending there holds no work that
     * can still move, so showing it a round trip early loses nothing. The answered read replaces these rows. */
    async function paintHeldWindow(): Promise<void> {
        const held = await readCachedWindow(projectId, taskId);
        if (!held || destroyed || historyRows.length > 0) return;
        if (!endsOnReviewResult(held.messages) || taskIsInFlight(knownExecutionState)) return;
        historyRows = held.messages;
        earlierCursor = held.before;
        hasEarlier = held.hasMore;
        historyNotice = noticeForWindowRead('provisional', readContext(knownExecutionState));
        renderHistory(true, knownExecutionState);
        // What is on screen came from this browser, not from a read, so the replay buffer is still owed.
        declareRows(historyNotice);
    }

    /** executionState decides whether an unanswered tool call is work or a leftover: pass the task row, not
     * the board's copy. The answer says how the read ended, so a caller can tell a mirror copy from the
     * server's own rows. preRead is a window read already in flight, applied here once what the render needs
     * has landed. */
    async function loadHistory(scrollAfter = false, executionState = knownExecutionState, knownRevision = '',
        preRead?: WindowReadInFlight): Promise<WindowRead> {
        let read: WindowRead = 'failed';
        const seq = preRead ? preRead.seq : ++historyReadSeq;
        try {
            const window = await (preRead ? preRead.read : getTaskMessages(projectId, taskId, { knownRevision }));
            if (isStaleHistoryRead(destroyed, seq, historyReadSeq)) return 'failed';
            const unchanged = newestWindowUnchanged(knownRevision, window.revision, window.unchanged);
            read = isFromCache(window) ? 'cached' : 'answered';
            historyNotice = noticeForWindowRead(read, readContext(executionState));
            declareRows(historyNotice);
            const applies = !unchanged && windowIsReading(read, historyRows.length > 0);
            if (applies) {
                const joined = applyWindowRead(historyRows, window.messages);
                if (!joined.keepsEarlier) dropHeadRows();
                historyRows = joined.rows;

                if (!joined.keepsEarlier) {
                    earlierCursor = window.before;
                    hasEarlier = window.hasMore;
                }
                // A window that cannot be joined replaced the conversation rather than extending it, and the
                // row the reader was on is gone with it. Only then does a rebuild move the viewport.
                renderHistory(scrollAfter || !joined.keepsEarlier, executionState, !joined.keepsEarlier);
            }
            // The baseline names what this screen painted, never what it merely downloaded.
            historyRevision = appliedRevision(read, applies, { windowRevision: window.revision, held: historyRevision });
            // The transcript draws first: the prompts the header names arrive a moment later and relabel it.
            await readTurns(true);
        } catch (e) {
            if (isStaleHistoryRead(destroyed, seq, historyReadSeq)) return 'failed';
            // The task may have been deleted, and the draft it holds goes with it.
            if (e instanceof Error && (e.message.includes('Not found') || e.message.includes('404'))) {
                writeDraftText('');
                dropDraftAttachments();
                return 'failed';
            }
            // Anything else: what is on screen may be the last thing read, so say so.
            transcriptDiverged = true;
            historyNotice = noticeForWindowRead('failed', readContext(executionState));
            declareRows(historyNotice);
        }
        if (isStaleHistoryRead(destroyed, seq, historyReadSeq)) return read;
        // A queued send has no row, so no read can bring it; the queue is read either way.
        await renderPendingSends();
        return read;
    }

    function readContext(executionState: string) {
        return { holdsTaskKey: heldStream !== null, taskInFlight: taskIsInFlight(executionState) };
    }

    /** declareRows tells the hub whether this screen has a copy of the conversation the server answered.
     * With none, or with only its own cached copy drawn (`'pending'`), the replay buffer is all it has and
     * must not be trimmed. Re-declaring what the hub already knows sends nothing. */
    function declareRows(notice: WindowReadNotice) {
        heldStream?.subscribeTask(projectId, taskId, replayBufferOwed(notice));
    }

    /**
     * Put back the sends this browser wrote and the server has not answered, derived from
     * `offline-queue` on every rebuild rather than remembered in the mirror.
     */
    async function renderPendingSends(): Promise<void> {
        let additions;
        try {
            const pending = getQueuedSends(projectId, taskId);
            const refused = await getRefusedSends(projectId, taskId);
            const rendered = stream.state.entries
                .filter(e => !e.id.startsWith(PENDING_SEND_ID_PREFIX))
                .map(e => e.actionId)
                .filter((id): id is string => !!id);
            additions = pendingSendEntries({
                pending,
                refused,
                rendered,
                dismissed: dismissedNotices,
                copy: { queued: t('chat.task.sendQueued'), refused: t('chat.task.sendRefused') },
                threadId: activeThreadId,
            });
        } catch {
            return; // an unreadable queue: what is on screen is the best reading available
        }
        const kept = stream.state.entries.filter(e => !e.id.startsWith(PENDING_SEND_ID_PREFIX));
        stream.state.entries = [...kept, ...additions];
    }

    /** renderHistory draws the transcript from the rows loaded so far. Rebuilding it whole keeps a turn the
     * window cut in the middle as one entry. */
    function renderHistory(scrollAfter: boolean, executionState: string, replacedConversation = false) {
        // The opening page joins here and nowhere else: dedup by id drops it once the walk reaches the start.
        const rows = prependRows(historyRows, headRows);
        const { entries: mergedDbEntries, checkpointHashes } = buildEntriesFromMessages(rows);
        stream.state.checkpointCommitHashes = checkpointHashes;
        gapAboveEntryId = headRows.length > 0 ? (historyRows[0]?.id ?? '') : '';

        stream.state.entries = mergeLoadedHistory(mergedDbEntries, rows.map(m => m.id), stream.state.entries,
            taskIsInFlight(executionState), replacedConversation);
        // These are new entry objects, so refs captured while streaming are now
        // detached; re-point them before more events for this turn arrive.
        stream.reconcileActiveToolCalls();
        stream.settleStreamingRef();
        // The context used is the total the last assistant row reported: prompt plus predicted tokens.
        const lastAssistant = [...stream.state.entries].reverse().find(e => e.role === 'assistant' && e.stats);
        if (lastAssistant?.stats) {
            stream.state.lastPromptTokens = (lastAssistant.stats.prompt_tokens || 0) + (lastAssistant.stats.predicted_tokens || 0);
            stream.state.contextState = { ...stream.state.contextState, used: stream.state.lastPromptTokens };
        }
        if (!scrollAfter) return;
        // The DOM re-renders after the entries are replaced, so pin on the next frame.
        void (async () => {
            await tick();
            requestAnimationFrame(() => scroll());
        })();
    }

    /** OlderPage says how one read of the older rows travels. Scroll-to-top paging leaves every field
     * alone. */
    interface OlderPage {
        from?: string;
        limit?: number;
        /** Re-pin the reader while the prepended rows find their heights. A jump owns the scroll and lands
         * once, so it declines the wait. */
        settle?: boolean;
        /** Draw the rows as they land. A jump's fill declines this: the reader is waiting for one row, the
         * one at the start. */
        render?: boolean;
    }

    /** loadEarlierMessages adds the next-older window above the rows held and leaves the reader on their
     * row: the entry under the top edge is found again by id afterwards. True when rows arrived. */
    async function loadEarlierMessages(page: OlderPage = {}): Promise<boolean> {
        const { from = '', limit = 0, settle = true, render = true } = page;
        // The cursor is named for exactly as long as older rows exist, so the flag is the guard.
        if (!hasEarlier) return false;
        // A reader who reaches the top edge while a jump is paging asks for the same page: waiting on the
        // read in flight is the answer, not a second one.
        if (earlierInFlight) return earlierInFlight;
        earlierInFlight = (async () => {
            loadingEarlier = true;
            // A reader who came up here is reading older rows, so growth at the bottom must not pull them back.
            // One still at the bottom did not ask for this page: it only fills the chat.
            const readingAbove = !follow.following;
            if (readingAbove) follow.stopFollowing();
            const held = historyRows.length;
            try {
                const older = await getTaskMessages(projectId, taskId, { before: earlierCursor, from, limit });
                // Where the reader is now, not where the request went out: they may have kept scrolling
                // while it was in flight, and pinning them back to that is a jump. Nothing is read when the
                // rows will not be drawn.
                const el = render ? follow.el : null;
                const anchor = render && readingAbove && settle && el ? resolveAnchor(measuredEntries(el), el.getBoundingClientRect().top) : null;
                historyRows = prependRows(historyRows, older.messages);
                earlierCursor = older.before;
                hasEarlier = older.hasMore;
                if (!render) return historyRows.length > held;
                renderHistory(false, knownExecutionState);
                await tick();
                // A jump declines the settle, so it gets neither an anchor nor a settle.
                if (anchor && el) await settleOnRow(el, anchor);
                else if (!readingAbove) follow.pin(true);
                return historyRows.length > held;
            } catch {
                // Nothing to undo: the rows held and the cursor are untouched.
                return false;
            } finally {
                loadingEarlier = false;
                earlierInFlight = null;
            }
        })();
        return earlierInFlight;
    }

    /**
     * readTurns reads the prompts beside the rows: the sticky header names the prompt a window counted in
     * answers leaves out. A failed read costs the header those labels, not the conversation, so nothing here
     * re-throws.
     */
    async function readTurns(fromTheStart: boolean): Promise<void> {
        try {
            const page = await getTaskTurns(projectId, taskId, fromTheStart ? '' : turnsCursor);

            const joined = fromTheStart
                ? applyWindowRead(chatTurns, page.turns)
                : { rows: prependRows(chatTurns, page.turns), keepsEarlier: false };
            chatTurns = joined.rows;
            if (!joined.keepsEarlier) {
                turnsCursor = page.before;
                turnsHasMore = page.hasMore;
            }
        } catch {
            // What the rows on screen name is what the header has.
        }
    }

    /**
     * jumpToTurn lands the prompt the header named by asking for the rows between the oldest row held and that
     * prompt, walking when no prompt read carried a cursor for it. The caller owns the scroll.
     */
    async function jumpToTurn(entryId: string): Promise<boolean> {
        const landed = await pageUntilRowLands(
            entryId,
            turnRowOnScreen,
            from => loadEarlierMessages({ from, limit: MESSAGE_JUMP_LIMIT, settle: false }),
            jumpFloor(chatTurns, entryId),
        );
        if (!landed) return false;
        await keepTurnsAbove(entryId);
        return true;
    }

    const CONTEXT_PAGES_FOR_LINE = 5;

    /**
     * fetchTurnRows fills in the rows of the prompt a newest-window read opened past, so a chain of tool work reads
     * under its message instead of alone. Each page is the ordinary older page, floored at the prompt. The walk is
     * bounded at CONTEXT_PAGES_FOR_LINE pages — the 25 answers one deliberate jump asks for — because it starts
     * itself, and a thread that never wrote a message would otherwise pull all of it down.
     */
    async function fetchTurnRows(entryId: string): Promise<boolean> {
        return pageUntilRowLands(
            entryId,
            turnRowOnScreen,
            from => loadEarlierMessages({ from }),
            jumpFloor(chatTurns, entryId),
            CONTEXT_PAGES_FOR_LINE,
        );
    }

    /**
     * walkToFirstMessage reads the conversation's opening page and hands it back for the caller to land: one
     * read whether the thread holds fifty rows or five thousand. The rows between here and the window fill
     * behind the landing — awaiting them here would queue the landing behind the whole thread again.
     */
    async function walkToFirstMessage(): Promise<void> {
        if (!hasEarlier || destroyed) return;
        try {
            headRows = await getTaskMessageHead(projectId, taskId);
        } catch {
            // No opening page: the rows held stay contiguous, so there is nothing to fill and no gap to
            // name — the caller lands on the oldest row held.
            return;
        }
        if (destroyed) return;
        renderHistory(false, knownExecutionState);
        await tick();
        void fillBehindTheLanding();
    }

    /**
     * fillBehindTheLanding reads the rows between the opening page and the window and draws them once: the
     * reader is already where they asked to be, and every row these deliver lands below their viewport.
     *
     * A fill that stops early keeps the opening page — the oldest row held is then as close to the start as
     * the app knows.
     */
    async function fillBehindTheLanding(): Promise<void> {
        while (hasEarlier && !destroyed) {
            if (!(await loadEarlierMessages({ limit: MESSAGE_JUMP_LIMIT, settle: false, render: false }))) break;
        }
        if (destroyed) return;
        // The walk reached the start, so the opening page is already among the rows held.
        if (!hasEarlier) dropHeadRows();
        renderHistory(false, knownExecutionState);
        await tick();
    }

    function turnRowOnScreen(entryId: string): boolean {
        const el = follow.el;
        return !!el && !!el.querySelector(`[data-entry-id="${CSS.escape(entryId)}"]`);
    }

    /** keepTurnsAbove asks for the prompts above a jump that landed on the oldest prompt this browser knows,
     * so the next click up has somewhere to go. */
    async function keepTurnsAbove(entryId: string): Promise<void> {
        if (!turnsHasMore || chatTurns[0]?.id !== entryId) return;
        await readTurns(false);
    }

    /** settleOnRow keeps the row the reader is on under the top edge while the prepended rows find their real
     * heights — entries are `content-visibility: auto`, so a page that lands is placeholder-sized at first. A
     * scroll stops it: the reader is driving.
     *
     * The position proves that only while nothing else moves it. Rows landing above push `scrollTop` down
     * while a fling pushes it up, and the two can cancel out, so `follow.intent` decides as well. */
    async function settleOnRow(el: HTMLElement, anchor: ScrollAnchor): Promise<void> {
        let written = el.scrollTop;
        let steady = 0;
        const intentAtStart = follow.intent;
        for (let frame = 0; frame < ANCHOR_SETTLE_FRAMES && steady < 2; frame++) {
            await new Promise(resolve => requestAnimationFrame(resolve));

            if (readerScrolledUp(written, el.scrollTop)) return;
            if (follow.intent !== intentAtStart) return;
            const node = el.querySelector<HTMLElement>(`[data-entry-id="${anchor.id}"]`);
            if (!node) return;
            const delta = anchorScrollDelta(anchor, node.getBoundingClientRect().top - el.getBoundingClientRect().top);
            if (Math.abs(delta) < 1) { steady++; continue; }
            steady = 0;
            el.scrollTop += delta;
            written = el.scrollTop;
        }
    }

    /** measuredEntries returns every entry box in offsets from the top of the scroll container, for
     * resolveAnchor(). */

    function measuredEntries(el: HTMLElement): MeasuredEntry[] {
        const top = el.getBoundingClientRect().top;
        return Array.from(el.querySelectorAll<HTMLElement>('[data-entry-id]')).map(node => {
            const box = node.getBoundingClientRect();
            return { id: node.dataset.entryId as string, top: box.top - top, bottom: box.bottom - top };
        });
    }

    async function loadThreads() {
        try {
            threads = await getTaskThreads(projectId, taskId);
            const active = threads.find(t => t.is_active);
            if (active) {
                activeThreadId = active.id;
            }
        } catch {
            threads = [];
        }
    }

    /** updateActiveThread marks a thread active locally, so the view does not refetch the whole list. */
    function updateActiveThread(threadId: string) {
        if (activeThreadId && threadId !== activeThreadId) resetStreamState();
        activeThreadId = threadId;
        threads = threads.map(t => ({ ...t, is_active: t.id === threadId }));
    }

    async function handleThreadSwitch(threadId: string) {
        if (threadId === activeThreadId) return;
        // One switch runs at a time; a second click is dropped.
        if (threadSwitching) return;
        // The switch replaces the rows on screen, so it removes any open editor with them.
        if (!await confirmDiscardUnsavedEdits()) return;
        threadSwitching = true;
        try {
            const switched = await switchTaskThread(projectId, taskId, threadId);
            threads = await getTaskThreads(projectId, taskId);
            activeThreadId = switched.id;
            resetStreamState();
            // The messages are read here rather than waited for on the socket.
            await loadHistory(true);
            // The files of the new thread are a different comparison.
            onReloadDiff?.();
            updateThreadUrl(threadId);
            // The socket needs no reconnect: the broadcaster is per task, not per thread, and the server
            // sends thread_switch and diff_changed over the existing connection.
        } catch (e) {
            dialogStore.showToast(String(e));
        } finally {
            threadSwitching = false;
        }
    }

    /**
     * scroll moves to the latest content. It is forced only for a user-initiated action, never for a stream
     * event, so a reader who scrolled up keeps their position.
     */
    function scroll(force = false) {
        follow.pin(force);
    }

    async function handleSend(msg: string, attachments?: Array<{ mimeType: string; data: string }>) {
        if (!msg && (!attachments || attachments.length === 0)) return;

        if (isLoading) {
            stream.abandonInterruptedTurn();
            markNotStreaming();
        }
        // A send to a Done task moves it back to In Progress first.
        if (taskStatus === 'done') {
            try {
                const updated = await moveTask(projectId, taskId, 'in_progress');
                mergeTaskIntoBoard(updated);
            } catch (e) {
                dialogStore.showToast(String(e));
                return;
            }
        }
        try {
            // The client-side error notices go with the next user action.
            stream.state.entries = stream.state.entries.filter(e => e.role !== 'error');
            const entryId = genId();
            const isOfflineNow = getOfflineStatus();
            const isQueuedForSummarize = isSummarizing;
            stream.state.entries = [...stream.state.entries, { id: entryId, role: 'user', content: msg, attachments: attachments || undefined, threadId: activeThreadId, isStreaming: false, createdAt: new Date().toISOString(), queued: isOfflineNow || isQueuedForSummarize }];
            scroll(true);
            // A send queued for summarization shows no awaiting spinner: the executor has not started, and it
            // processes this message after the summary lands.
            if (isQueuedForSummarize) {
                stream.state.awaitingResponse = false;
            }
            const result = await sendWithTracking(msg, { attachments, entryId });
            if (result === null) {
                // The send failed for good: the row goes by its id and the draft comes back.
                stream.state.entries = removeFailedSend(stream.state.entries, {
                    entryId,
                    copy: { failed: t('chat.task.sendFailed') },
                });
                chatFormComp?.restoreDraft(msg, attachments);
                // No answer is coming for this send; a later echo must not be read as its.
                lastSentMessage = null;
                lastSentEntryId = null;
                return;
            }
            if (result.queued) {
                // The network failed and the send is queued, not lost. The row stays an outgoing message with
                // a notice this screen never persists.
                handleQueuedSend(msg, entryId, result.actionId);
            }
            scroll(true);
        } finally {
            // The send is the user’s part done: the view that maximized for the input gets the room
            // back, whatever the request did next.
            onMessageSent?.();
        }
    }

    async function handleModelSelect(_providerName: string, modelName: string, providerUrl: string, reasoningEffort?: string) {
        selectedModel = modelName;
        selectedUrl = providerUrl;
        selectedReasoningEffort = reasoningEffort || '';
        updateContextLimit();
        // Recount the context against the window of the new provider.
        const lastAssistant = [...entries].reverse().find(e => e.role === 'assistant' && e.stats);
        if (lastAssistant?.stats) {
            stream.state.lastPromptTokens = (lastAssistant.stats.prompt_tokens || 0) + (lastAssistant.stats.predicted_tokens || 0);
            stream.state.contextState = { ...stream.state.contextState, used: stream.state.lastPromptTokens };
        }
        // An agent provider always uses explore mode, and a switch away resets it to act.
        const isAgent = isAgentSelected();
        const updates: Record<string, string | undefined> = {
            model_name: modelName,
            llama_server_url: providerUrl,
            reasoning_effort: reasoningEffort || undefined,
        };
        if (isAgent) {
            operatingMode = 'explore';
            updates.operating_mode = 'explore';
        } else if (operatingMode === 'explore') {
            operatingMode = 'act';
            updates.operating_mode = 'act';
        }
        isUpdatingTask = true;
        try {
            await updateTask(projectId, taskId, updates);
        } catch (e) {
            console.error('Failed to update task model:', e);
        } finally {
            isUpdatingTask = false;
        }
    }

    async function handleOperatingModeToggle() {
        const modes = ['act', 'plan', 'explore'];
        const prevMode = operatingMode;
        const nextIdx = (modes.indexOf(operatingMode) + 1) % modes.length;
        const newMode = modes[nextIdx];
        operatingMode = newMode;
        isUpdatingTask = true;
        try {
            await updateTask(projectId, taskId, { operating_mode: newMode });
        } catch (e) {
            console.error('Failed to update operating mode:', e);
            operatingMode = prevMode;
        } finally {
            isUpdatingTask = false;
        }
    }

    let summarizeController: AbortController | null = null;

    async function handleSummarize() {
        // The getters stay live, so the donut and the stats of the dialog keep updating while the task
        // streams.
        const confirmed = await dialogStore.showCompressContextDialog({
            used: () => stream.state.contextState.used,
            limit: () => stream.state.contextState.limit,
            sessionCost: () => stream.state.sessionCost,
            confirmText: t('chat.compress.confirm'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        try {
            if (isAgentSelected()) {
                // An agent compacts through its own RPC, which only works while the task runs.
                const result = await compactTask(projectId, taskId);
                stream.state.entries = [...stream.state.entries, {
                    id: genId(),
                    role: 'summarization',
                    content: result.summary || t('chat.stream.summarized'),
                    isStreaming: false,
                    createdAt: new Date().toISOString(),
                    stats: { model_name: selectedModel || selectedProviderName, prompt_tokens: 0, predicted_tokens: 0, prompt_ms: 0, predicted_ms: 0, duration: 0 },
                }];
            } else {
                // A plain model summarizes in the background; the result arrives over the WebSocket.
                summarizeController = new AbortController();
                await summarizeTask(projectId, taskId, summarizeController.signal);
            }
        } catch (e: any) {
            if (e?.name === 'AbortError') return;
            console.error('Failed to compress context:', e);
            dialogStore.showToast(e?.message || t('chat.task.compressFailed'), 'error');
        } finally {
            summarizeController = null;
        }
    }

    // The queued flags clear when task.summarizing goes false.
    let wasSummarizing = $state(false);
    $effect(() => {
        if (wasSummarizing && !isSummarizing) {
            stream.state.entries = stream.state.entries.map(e => e.queued ? { ...e, queued: false } : e);
        }
        wasSummarizing = isSummarizing;
    });

    function handleSummarizeCancel() {
        // The same request again asks the backend to cancel.
        summarizeTask(projectId, taskId).catch(() => {});
    }

    async function handleRegenerate(entryId: string) {
        if (isLoading) return;
        const idx = entries.findIndex(e => e.id === entryId);
        if (idx === -1) return;
        const lastUserIdx = findLastUserMessageBefore(entries, idx);
        if (lastUserIdx === -1) return;
        const lastUser = entries[lastUserIdx];
        // A failed truncate leaves the rows the retry would answer still there, so the turn is not started.
        try {
            await deleteTaskMessagesAfter(projectId, taskId, lastUser.id, true);
        } catch (e) {
            dialogStore.showToast(String(e));
            return;
        }
        stream.state.entries = trimEntriesForRegenerate(stream.state.entries, idx);
        const result = await sendWithTracking(lastUser.content, { regenerate: true });
        if (result === null) {
            dialogStore.showToast(t('chat.task.regenerateFailed'));
            return;
        }
        if (result.queued) {
            // The network failed and the regeneration is queued. The last user message stays visible as an
            // outgoing message, with a notice this screen never persists.
            handleQueuedSend(lastUser.content, undefined, result.actionId);
        }
        scroll(true);
    }

    async function handleStartTask() {
        if (isStarting) return;
        // The model is written to the task row before the task starts, because the turn reads it from there.
        if (selectedModel || selectedUrl) {
            try {
                await updateTask(projectId, taskId, {
                    model_name: selectedModel,
                    llama_server_url: selectedUrl,
                });
            } catch (e) {
                console.error('Failed to update task model before start:', e);
            }
        }
        // When the last real message came from the assistant, moving the column is enough. A client-side
        // notice is not a real message.
        const lastEntry = lastNonErrorEntry;
        if (lastEntry && lastEntry.role === 'assistant') {
            try {
                const updated = await moveTask(projectId, taskId, 'in_progress');
                mergeTaskIntoBoard(updated);
            } catch (e) {
                dialogStore.showToast(String(e), 'error');
            }
            return;
        }
        isStarting = true;
        // The prompt is already on screen, and the first token or tool_call event creates the assistant entry.
        lastSentMessage = taskPrompt;
        stream.state.awaitingResponse = true;
        scroll();
        try {
            const updated = await moveTask(projectId, taskId, 'in_progress');
            mergeTaskIntoBoard(updated);
        } catch (e) {
            dialogStore.showToast(String(e), 'error');
            isStarting = false;
            stream.state.awaitingResponse = false;
            return;
        }
        isStarting = false;
    }

    $effect(() => {
        function handleKeydown(e: KeyboardEvent) {
            if (e.defaultPrevented || e.repeat) return;
            if (!showStartButton) return;
            if (isAnyModalOpen()) return;
            const key = effectiveStartTaskKey(appStore.config);
            if (key && matchShortcut(key, e)) {
                e.preventDefault();
                void handleStartTask();
            }
        }
        window.addEventListener('keydown', handleKeydown);
        return () => window.removeEventListener('keydown', handleKeydown);
    });

    async function handleStop() {
        stopping = true;
        markNotStreaming();
        stream.state.awaitingResponse = false;
        const streamingId = currentAssistantId;
        stream.closeCurrentAssistant();
        // A stop answers every open call now, rather than waiting for the transition the effect above reads.
        stream.dropUnresolvedToolCalls();
        stream.state.entries = stream.state.entries.filter(e => e.id !== streamingId);
        stream.state.processedToolIds = new Set();
        // The row the stop returns is the newest answer, so the rebuild does not wait for the board.
        let stoppedState = 'paused';
        const readAgainst = taskExecutionState;
        try {
            const stopped = await stopTask(projectId, taskId);
            stoppedState = stopped?.execution_state || 'paused';
        } catch (e) {
            console.error('Failed to stop task:', e);
        }
        noteTaskRow(stoppedState, readAgainst);
        // The transcript is re-read so a streaming row that never persisted does not come back as a
        // duplicate.
        await loadHistory(false, stoppedState);
        // The provider keeps talking during the stop request, and the read above keeps what that window
        // opened, so the ended-state teardown runs again here. It is gated on the row, so a stop that never
        // reached the server cannot mute a turn that is still running.
        if (!taskIsInFlight(knownExecutionState)) stream.endOpenTurn();
        stopping = false;
    }

    // The effect clears stopping once the task is out of the streaming set.
    $effect(() => {
        if (!(streamingTaskStore.has(taskId) || knownExecutionState === 'running')) {
            stopping = false;
        }
    });

    let diffStats = $derived(diffStatsStore.get(taskId));
    // The prop from CardDetail, which reads DiffCache, wins; the WebSocket store is the fallback for other
    // callers. A merged commit is not a staged change.
    let hasStagedChanges = $derived(
        hasStagedChangesProp ?? ((diffStats?.staged_paths || []).length > 0 || (!!diffStats?.has_committed_changes && !diffStats?.already_merged))
    );

    async function handleCommitAndDone() {
        if (isCommitting) return;

        const thisProjectId = projectId;
        const thisTaskId = taskId;
        isCommitting = true;
        try {
            // The commit message streams from the backend into the dialog.
            const confirmedMessage = await dialogStore.showCommitDialog({
                streaming: true,
                message: '',
                confirmText: t('chat.review.commitAndDone'),
                cancelText: t('app.cancel'),
                projectId: thisProjectId,
                taskId: thisTaskId,
            });
            if (!confirmedMessage) {
                return; // User cancelled
            }
            const updated = await commitAndDone(thisProjectId, thisTaskId, confirmedMessage);
            mergeTaskIntoBoard(updated);

            if (updated?.status === 'in_progress') {
                stream.state.awaitingResponse = true;
            }
            // The history is re-read to show the system messages merge conflict resolution wrote.
            await loadHistory(false, updated?.execution_state || knownExecutionState);
            if (updated) onTaskDone?.();
        } catch (e) {
            dialogStore.showToast(String(e));
        } finally {
            isCommitting = false;
            // The fallback for a socket that was down when the server's `released` frame went out.
            commitQueueStore.release(thisProjectId, thisTaskId);
        }
    }

    async function handleMoveToDone() {
        if (isCommitting) return;
        isCommitting = true;
        try {
            const updated = await moveTask(projectId, taskId, 'done');
            mergeTaskIntoBoard(updated);
            await loadHistory(false, updated?.execution_state || knownExecutionState);
            if (updated) onTaskDone?.();
        } catch (e) {
            dialogStore.showToast(String(e));
        } finally {
            isCommitting = false;
        }
    }


    /** handleDeleteRequest asks what this deletion takes with it beyond the thread — a fork branch — then
     *  shows the dialog. No row count is claimed: what goes is every row after this one in the thread, which
     *  the loaded window neither counts nor bounds. */
    async function handleDeleteRequest(entryId: string) {
        let willDeleteBranch = false;
        let branchName = '';
        try {
            const info = await checkMessageDelete(projectId, taskId, entryId);
            willDeleteBranch = info.will_delete_branch;
            branchName = info.branch_name || '';
        } catch {
            // A check that did not answer promises nothing extra; the deletion itself still runs.
        }

        // One sentence per consequence the reader cannot undo, joined by a blank line so each stays whole.
        const lines = [t('chat.task.deleteConfirm')];
        if (willDeleteBranch && branchName) lines.push(t('chat.task.deleteAlsoBranch', { branch: branchName }));
        const message = lines.join('\n\n');

        const confirmed = await dialogStore.showConfirm({
            title: t('chat.task.deleteTitle'),
            message,
            confirmText: t('chat.common.delete'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;

        const idx = entries.findIndex(e => e.id === entryId);
        if (idx === -1) return;
        try {
            await deleteTaskMessagesAfter(projectId, taskId, entryId);

            // The deleted rows are dropped from the entries so loadHistory() does not merge them back as
            // non-DB rows.
            stream.state.entries = stream.state.entries.filter((_, i) => i < idx);

            // The transcript is re-read: deleting a summary row brings back the rows it replaced.
            await loadHistory(true);

            threads = await getTaskThreads(projectId, taskId);
            const active = threads.find(t => t.is_active);
            if (active && active.id !== activeThreadId) {
                activeThreadId = active.id;
                updateThreadUrl(active.id);
            }
            // The backend reset the worktree to another commit, so the diff baseline changed. The worktree
            // watcher does not detect a soft reset, where the working tree and index are unchanged, so the
            // staged status in the cache is stale. A full HTTP reload reads it again.
            onReloadDiff?.();
        } catch (e) {
            dialogStore.showToast(String(e));
        }
    }

    /** softEditMessage edits a task that has never run: the row and the prompt of the task are rewritten
     * where they stand, and nothing is started. */
    function softEditMessage(entryId: string, newContent: string, attachments?: Array<{ mimeType: string; data: string }>) {
        stream.state.entries = stream.state.entries.map(e => e.id === entryId ? applyMessageEdit(e, newContent, attachments) : e);
        updateTaskMessage(projectId, taskId, entryId, newContent, attachments).catch(e => dialogStore.showToast(String(e)));
        updateTask(projectId, taskId, { prompt: newContent }).catch(e => dialogStore.showToast(String(e)));
    }

    async function handleEditFork(entryId: string, _originalContent: string, newContent: string, attachments?: Array<{ mimeType: string; data: string }>) {
        const entry = entries.find(e => e.id === entryId);
        if (!entry) return;
        if (taskStatus === 'backlog') {
            softEditMessage(entryId, newContent, attachments);
            return;
        }
        if (isLoading || startingTurn) return;
        startingTurn = true;
        try {
            const fromThreadId = entry.threadId || activeThreadId;
            const forked = await forkTaskThread(projectId, taskId, fromThreadId, entryId, newContent, attachments);
            threads = await getTaskThreads(projectId, taskId);
            activeThreadId = forked.id;
            resetStreamState();
            // The question is stored and its answer has not started, which is what the wait line means.
            stream.state.awaitingResponse = true;
            await loadHistory(true);
            updateThreadUrl(forked.id);
            onReloadDiff?.();
            // The fork already wrote the edited question into the new thread, so this send means "answer what
            // the thread holds", not a second copy of the same message.
            const result = await sendWithTracking(newContent, { attachments, regenerate: true });
            if (result?.queued) handleQueuedSend(newContent, undefined, result.actionId);
        } catch (e) {
            stream.state.awaitingResponse = false;
            dialogStore.showToast(String(e));
        } finally {
            startingTurn = false;
        }
    }

    /** handleEditSend re-runs the turn from an edited message. One send carries the edit and the row it
     * replaces: a delete-then-send leaves a gap whose thread the executor reads as a duplicate submit — no
     * answer. */
    async function handleEditSend(entryId: string, _originalContent: string, newContent: string, attachments?: Array<{ mimeType: string; data: string }>) {
        const idx = entries.findIndex(e => e.id === entryId);
        if (idx === -1) return;
        if (!newContent.trim() && (!attachments || attachments.length === 0)) return;

        if (taskStatus === 'backlog') {
            softEditMessage(entryId, newContent, attachments);
            return;
        }

        if (isLoading) return;
        // The same shape the request produces: the edited row stands for everything after it.
        const optimisticId = genId();
        const edited = applyMessageEdit(entries[idx], newContent, attachments);
        stream.state.entries = [...stream.state.entries.slice(0, idx), {
            id: optimisticId, role: 'user', content: edited.content, attachments: edited.attachments,
            threadId: activeThreadId, isStreaming: false, createdAt: edited.createdAt,
        }];
        stream.closeCurrentAssistant();
        scroll(true);
        const result = await sendWithTracking(newContent, { attachments, entryId: optimisticId, replaceMessageId: entryId });
        if (result === null) {
            // Nothing was truncated, so re-read rather than hold a transcript missing rows the server kept.
            await loadHistory(true);
            return;
        }
        if (result.queued) {
            handleQueuedSend(newContent, optimisticId, result.actionId);
        }
        // The replace can retire the fork this row opened and moves the diff baseline. A failed re-read here
        // is the panel catching up on a send that already landed.
        try {
            threads = await getTaskThreads(projectId, taskId);
            const active = threads.find(t => t.is_active);
            if (active) {
                activeThreadId = active.id;
                updateThreadUrl(active.id);
            }
        } catch { /* the transcript on screen is still the one the send produced */ }
        onReloadDiff?.();
        if (!result.queued && result.id) {
            const entry = stream.state.entries.find(e => e.id === optimisticId);
            if (entry) {
                entry.id = result.id;
                if (result.thread_id) entry.threadId = result.thread_id;
            }
        }
        // An edit-and-send is user-initiated, so this screen jumps to the latest message.
        scroll(true);
    }

    // handleSummaryEdit rewrites the summarized context. The entry shows what the stored row says, so a
    // refusal puts back the text the server still holds rather than leaving prose on screen that no turn will
    // read.
    async function handleSummaryEdit(entryId: string, newContent: string) {
        const entry = entries.find(e => e.id === entryId);
        if (!entry) return;
        const stored = entry.content;
        stream.state.entries = entries.map(e => (e.id === entryId ? { ...e, content: newContent } : e));
        try {
            await updateTaskMessage(projectId, taskId, entryId, newContent);
        } catch (e) {
            stream.state.entries = stream.state.entries.map(en => (en.id === entryId ? { ...en, content: stored } : en));
            dialogStore.showToast(String(e));
        }
    }

    /** handleDismissError drops one notice from this screen; a notice the server holds as a row is deleted
     * there too. */
    async function handleDismissError(messageId: string) {
        const outcome = removeDismissedError(entries, messageId);
        // Whatever the outcome, this view stops drawing it.
        dismissedNotices.add(messageId);
        stream.state.entries = outcome.entries;
        if (outcome.deleteId === null) return;
        try {
            await deleteTaskMessage(projectId, taskId, outcome.deleteId);
            stream.state.entries = stream.state.entries.filter(e => e.id !== messageId);
        } catch (e) {
            console.error('Failed to dismiss error:', e);
        }
    }

    let destroyed = $state(false);

    // On mobile the chat input must not take focus on open, because that pops the keyboard.
    const { isMobile } = useIsMobile();

    // How much the on-screen keyboard covers the window; the input is padded by it.
    let keyboardOffset = $state(0);
    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let chatFormComp: { focus: () => void; restoreDraft: (text: string, images?: Array<{ mimeType: string; data: string }>) => void } | null = null;

    // svelte-ignore non_reactive_update — DOM ref via bind:this
    function setupViewportListener() {
        const vv = window.visualViewport;
        if (!vv) return;
        const vp = vv;
        function onResize() {
            const diff = Math.max(0, window.innerHeight - vp.height);
            keyboardOffset = diff;
        }
        vv.addEventListener('resize', onResize);
        window.addEventListener('orientationchange', onResize);
        return () => {
            vv.removeEventListener('resize', onResize);
            window.removeEventListener('orientationchange', onResize);
        };
    }

    /** syncThreadFromUrl switches to the thread the URL names, which is how popstate and Back arrive. */
    async function syncThreadFromUrl() {
        const urlThread = readThreadFromUrl();
        if (!urlThread) return;
        if (urlThread !== activeThreadId && threads.some(t => t.id === urlThread)) {
            await handleThreadSwitch(urlThread);
        }
    }

    // The frames App.svelte dispatches for the selected or floating task; armed once the history
    // this screen paints has been read.
    const taskEvents = useTaskEvents(() => taskId, (event) => {
        handleEvent({ type: event.type as StreamEventType, data: event.data });
    });

    onMount(() => {
        // The cleanup is returned synchronously; the initialization runs in a promise.
        let unsubViewport: (() => void) | null | undefined = null;
        let unmounted = false;
        const handleUrlChange = () => syncThreadFromUrl();
        window.addEventListener('urlchanged', handleUrlChange);
        // Providers come from the $effect on appStore.config above — it runs at mount too.
        unsubViewport = setupViewportListener();

        (async () => {
            // The open's three reads, asked in the same breath: the thread list, the task's own row, and the
            // newest window — which names no thread, so it waits on neither of the other two. What still
            // orders the *apply* is written where it is applied.
            // Before the reads, not before the apply: until the window returns the transcript is unread,
            // and the empty state says the task has no conversation.
            historyLoading = true;
            const threadsRead = loadThreads();
            const rowRead = readTaskRow();
            let windowRead = issueWindowRead();
            // What this browser holds of the conversation goes on screen as soon as its cache gives it up,
            // which is while those reads are still out. It draws nothing unless it ends on a Review result.
            void paintHeldWindow();

            await threadsRead;
            const urlThread = readThreadFromUrl();
            if (urlThread && threads.some(t => t.id === urlThread)) {
                try {
                    const switched = await switchTaskThread(projectId, taskId, urlThread);
                    updateActiveThread(switched.id);
                    // The read that went out answers for the thread this screen left.
                    windowRead = issueWindowRead();
                } catch (e) {
                    dialogStore.showToast(String(e));
                }
            } else if (!urlThread && !activeThreadId) {
                // With no thread param and no thread marked active, the first open defaults to Main.
                const mainThread = threads.find(t => t.name === 'Main');
                if (mainThread) {
                    try {
                        const switched = await switchTaskThread(projectId, taskId, mainThread.id);
                        updateActiveThread(switched.id);
                        windowRead = issueWindowRead();
                    } catch (e) {
                        dialogStore.showToast(String(e));
                    }
                }
            }
            // The row is applied before the task key is taken: it opens the gate that drops frames for a
            // task this screen does not believe is running, and the replay that key earns arrives while the
            // rows are still loading (`docs/reconnection.md → The row decides, not the board's copy`).
            const taskRow = await rowRead;
            if (unmounted) return;

            // Open the task-event reader. Before this the last published frame is not this
            // screen's to act on: its history is not loaded yet, and a frame handled now would
            // land ahead of the rows it belongs between.
            taskEvents.arm();

            // A leftover id in the streaming store from a visit that ended mid-turn would otherwise keep this
            // chat showing a turn that is not running.
            if (taskStatus === 'review' || taskStatus === 'done' || taskStatus === 'backlog') {
                markNotStreaming();
            }

            // Take this task's key: that frame is what earns the server's replay buffer, which is the only
            // source for a call already in flight. Released when this chat goes.
            heldStream = getAppStreamRef();
            if (heldStream) {
                heldStream.subscribeTask(projectId, taskId);
                // The key is new, so whatever the screen is already under has to be claimed on it: a
                // provisional paint before this line happened while no key was held.
                declareRows(historyNotice);
            }

            // Draw the window the open asked for (merges with buffer entries via ID-based dedup). It waits
            // for the row above because whether an unanswered tool call is work or a leftover is that
            // reading's to say.
            try {
                await loadHistory(false, knownExecutionState, '', windowRead);
            } finally {
                historyLoading = false;
            }

            // Replay is done and the rows are loaded, so live events may apply.
            suppressEvents = false;

            // Focus is skipped on mobile: it pops the virtual keyboard.
            if (!destroyed && !isMobile) chatFormComp?.focus();

            if (taskRow) {
                if (taskRow.llama_server_url) {
                    selectedUrl = taskRow.llama_server_url;
                }
                if (taskRow.model_name) {
                    selectedModel = taskRow.model_name;
                }
                if (taskRow.reasoning_effort) {
                    selectedReasoningEffort = taskRow.reasoning_effort;
                }
                // The badge needs the session cost of a task that is not streaming, and the row carries it.
                stream.state.sessionCost = taskRow.session_cost || 0;
                updateContextLimit();
            }
            // pin() re-pins for a few frames, so the list need not be final yet.
            scroll();
            // A task started elsewhere can be running with no answer yet, and the awaiting line covers that
            // until the first token or tool_call. Only a task the server says is running gets it: a stalled
            // one answers with the Restart bar, and awaitingResponse is what holds that bar off the input.
            if (taskIsInFlight(knownExecutionState)) {
                const lastEntry = entries[entries.length - 1];
                if (lastEntry?.role === 'user') {
                    stream.state.awaitingResponse = true;
                }
            }
        })();

        // A turn missed whole leaves nothing on screen that could report it, so every return asks the server.
        const returnWatcher = createTabReturn({
            revalidateOnReturn: true,
            onReturn: () => { void reconcileAfterAbsence(); },
        });

        return () => {
            window.removeEventListener('urlchanged', handleUrlChange);
            unsubViewport?.();
            returnWatcher.destroy();
            // Release on the stream that was asked to hold it, not on whatever is current now.
            heldStream?.unsubscribeTask(projectId, taskId);
            heldStream = null;
            unmounted = true;
        };
    });

    onDestroy(() => {
        destroyed = true;
        follow.destroy();
        // The global streaming flag clears so the "Running" badge on the card does not stay after the detail
        // closes while the task streams. The card falls back to execution_state === 'running' for the
        // authoritative state.
        markNotStreaming();
        unsubQueue?.();
        unsubFlushed?.();
        window.removeEventListener('beforeunload', handleBeforeUnload);
        flushDraftText();
    });

    /** The unload safety net for the destroy flush: an IndexedDB write started this late is best-effort. */
    function handleBeforeUnload() {
        flushDraftText();
    }
    window.addEventListener('beforeunload', handleBeforeUnload);

    let unsubQueue: (() => void) | null = null;
    let unsubFlushed: (() => void) | null = null;
    onMount(() => {
        unsubQueue = onQueueChanged(() => {
            // Two different reasons for an empty queue: an applied action, or one the server
            // refused. Only the first means the notice can go away.
            if (!getQueuedTaskIds().has(taskId)) {
                const cleared = stream.state.entries.map(e => (e.queued ? { ...e, queued: false } : e));
                stream.state.entries = getDroppedTaskIds().has(taskId)
                    // Its own code: a refusal keeps its notice even after the next flush clears the record.
                    ? cleared.map(e =>
                        e.role === 'error' && e.error?.code === 'send_queued'
                            ? { ...e, content: t('chat.task.sendRefused'), error: { ...e.error, code: 'send_refused', message: t('chat.task.sendRefused') } }
                            : e
                    )
                    : cleared.filter(e => !(e.role === 'error' && e.error?.code === 'send_queued'));
            }
            void renderPendingSends();
        });
        // The read that filled this transcript went out before the flush applied anything, so the end
        // of a flush is the signal that the applied row belongs on screen.
        unsubFlushed = onQueueFlushed(() => {
            void loadHistory(false, knownExecutionState);
        });
    });

    // Turns completed while offline are not replayed, so the transcript comes back from the database when the
    // connection does. A running task replays its in-flight turn, and loadHistory() merges it without
    // overwriting.
    useConnectionRestored(() => {
        historyRevision = '';
        void reconcileAfterAbsence();
    });

    /** reconcileRun is the reconciliation in flight. A tab wake and a reconnect can arrive together, and two
     * runs can apply their results in the wrong order. */
    let reconcileRun: { force: boolean; done: Promise<void> } | null = null;

    /** reconcileAfterAbsence asks the server what this view missed: a window that has not been reading holds
     * nothing that could report a missed turn. No digest, or `force` (the reader clicking Retry), counts as
     * "everything moved", and a forced call starts its own run because the run in flight may report no change. */
    async function reconcileAfterAbsence(force = false): Promise<void> {
        const running = reconcileRun;
        if (running && (running.force || !force)) return running.done;
        const done = reconcileNow(force);
        reconcileRun = { force, done };
        try {
            await done;
        } finally {
            if (reconcileRun?.done === done) reconcileRun = null;
        }
    }

    /** reconcileNow reads the digest, then whatever this view cannot answer for itself. */
    async function reconcileNow(force: boolean): Promise<void> {
        const readAgainst = taskExecutionState;
        const digest = force ? null : await fetchTaskSync(projectId, taskId);
        const verdict = digest
            ? resyncPlan({
                conversation: appliedConversation,
                row: { status: taskStatus, executionState: knownExecutionState, summarizing: taskSummarizing },
            }, digest)
            : { conversation: true, diff: false, row: true };
        if (transcriptDiverged) verdict.conversation = true;
        let executionState = knownExecutionState;
        if (verdict.row) {
            try {
                const row = await getTask(projectId, taskId);
                executionState = row.execution_state;
                noteTaskRow(executionState, readAgainst);
                // Take the whole row: `taskStatus` and `taskSummarizing` are props only the board can set, and
                // `refreshBoard()` skips this task while another refresh is running.
                updateTaskAndSelection(appStore, row);
            } catch {
                // Use the board's copy: a failed read is not retried, so the old value would stay and the screen
                // would keep saying "Agent is responding". A turn this browser is streaming shows as running.
                noteTaskRow(undefined);
                executionState = taskExecutionState;
            }
        }
        if (digest?.thread && digest.thread !== activeThreadId) {
            // The digest names another thread, so this ETag describes rows about to be replaced: clear it and
            // reload the thread list first.
            historyRevision = '';
            await loadThreads();
        }
        if (!taskIsInFlight(executionState)) dropStaleStreamingState();
        // A held ETag can only confirm what this screen already claimed it holds, so doubt reads the rows.
        const read = await loadHistory(follow.following, executionState, verdict.conversation ? '' : historyRevision);
        if (read === 'answered') {
            stream.state.unresolvedToolIds = pendingToolIds(stream.state.entries);
            if (digest) {
                appliedConversation = heldFromDigest(digest);
                transcriptDiverged = false;
            }
        }
    }

    // Streaming entries with temporary ids would duplicate the rows read from the database, and a turn
    // finished while offline is not replayed by the server, so the database is the source of truth.
    function dropStaleStreamingState() {
        stream.state.entries = stream.state.entries.filter(
            e => !e.isStreaming && !(e.toolCalls?.some(tc => tc.isPending))
        );
        // resetStreaming() drops every ref, so nothing needs reconciling here.
        stream.resetStreaming();
        markNotStreaming();
    }
</script>

<div class="task-chat">
    <!-- Only the turn itself is announced; a state that never changes is noise twice per reply. -->
    <div class="sr-only" aria-live="polite" aria-atomic="true">
        {#if isLoading}{t('chat.task.responding')}{/if}
    </div>
    <ChatEntries
        {entries}
        {entryMetas}
        {lastEntryIdx}
        {threads}
        {awaitingResponse}
        {lockWait}
        {queuePosition}
        {queueEstimatedWait}
        {promptProgress}
        {retryCount}
        {retryError}
        {isAgentSelected}
        {taskStatus}
        taskExecutionState={knownExecutionState}
        turnInFlight={isLoading}
        {startingTurn}
        {projectId}
        {taskId}
        {follow}
        onDismissError={handleDismissError}
        onThreadSwitch={handleThreadSwitch}
        isSwitching={threadSwitching}
        onMsgDelete={handleMsgDelete}
        onMsgFork={handleMsgFork}
        onMsgSend={handleMsgSend}
        onRegenerate={handleRegenerate}
        onSummaryEdit={handleSummaryEdit}
        onNavigateTask={handleMsgNavigateTask}
        {onViewChanges}
        {openCheckpointHash}
        {onToggleFullscreen}
        {isChatFullscreen}
        {historyLoading}
        historyNotice={historyNotice}
        onRetryHistory={() => { void reconcileAfterAbsence(true); }}
        hasEarlier={hasEarlier}
        loadingEarlier={loadingEarlier}
        gapAboveEntryId={gapAboveEntryId}
        onLoadEarlier={loadEarlierMessages}
        turns={chatTurns}
        turnsHasMore={turnsHasMore}
        onJumpToTurn={jumpToTurn}
        onJumpToFirst={walkToFirstMessage}
        onFetchTurnRows={fetchTurnRows}
    />
    {#if showStartButton}
        <StartPanel
            {providers}
            {selectedModel}
            {selectedUrl}
            {selectedReasoningEffort}
            {operatingMode}
            {isStarting}
            {isAgentSelected}
            onModelSelect={handleModelSelect}
            onOperatingModeToggle={handleOperatingModeToggle}
            onStartTask={handleStartTask}
        />
    {:else}
        <div class="chat-form-wrapper" style="padding-bottom: {keyboardOffset}px;">
        <ReviewBar
            {taskStatus}
            taskExecutionState={knownExecutionState}
            {showResumeButton}
            generating={generatingContent}
            {startingTurn}
            {showRestartButton}
            {isStarting}
            {isCommitting}
            hasStagedChanges={hasStagedChanges}
            {queueStatus}
            {providers}
            {selectedModel}
            {selectedUrl}
            {selectedReasoningEffort}
            {onMoveTask}
            onStartTask={handleStartTask}
            onCommitAndDone={handleCommitAndDone}
            onMoveToDone={handleMoveToDone}
            onModelSelect={handleModelSelect}
            devExtension={devRow}
            onTryExtension={devRow ? handleTryExtension : undefined}
            {isTryingExtension}
            {tryExtensionNotice}
        />
        {#if !showRestartButton}
        <ChatForm
            bind:this={chatFormComp}
            bind:value={inputValue}
            bind:attachments={tray.attachments}
            isLoading={isLoading}
            placeholder={t('chat.form.taskPlaceholder')}
            providers={providers}
            selectedModel={selectedModel}
            selectedUrl={selectedUrl}
            selectedReasoningEffort={selectedReasoningEffort}
            contextUsed={stream.state.contextState.used}
            contextLimit={stream.state.contextState.limit}
            sessionCost={stream.state.sessionCost}
            operatingMode={operatingMode}
            projectId={projectId}
            taskId={taskId}
            onInput={handleInputSave}
            onInputFocus={onChatInputFocus}
            onInputBlur={onChatInputBlur}
            onClearDraft={handleClearDraft}
            onSubmit={handleSend}
            onStop={handleStop}
            onModelSelect={handleModelSelect}
            onOperatingModeToggle={handleOperatingModeToggle}
            onSummarize={handleSummarize}
            onSummarizeCancel={handleSummarizeCancel}
            isSummarizing={isSummarizing}
        />
        {/if}
        </div>
    {/if}
</div>

{#if tryExtension.consent}
    {@const consent = tryExtension.consent}
    <ExtensionInstallConfirmModal
        entry={{ ...consent.entry, capabilities: consent.entry.capabilities ?? undefined }}
        agentMounts={consent.agent_mounts ?? []}
        title={t('chat.review.tryExtensionConsentTitle', {
            name: consent.entry.display_name || consent.entry.name,
        })}
        confirmLabel={t('chat.review.tryExtensionLoadVersion')}
        onconfirm={(mount: boolean) => void tryExtension.answerConsent(mount)}
        onclose={() => tryExtension.dismiss()}
    />
{/if}

<style>

    .task-chat {
        display: flex;
        flex-direction: column;
        height: 100%;
        min-height: 0;
        overflow: hidden;
    }

    .chat-form-wrapper {
        flex-shrink: 0;
    }
</style>
