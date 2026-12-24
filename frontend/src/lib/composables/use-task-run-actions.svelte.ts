import type { ChatEntry, Task } from '$lib/types';
import { commitAndDone, compactTask, moveTask, stopTask, summarizeTask, updateTask } from '$lib/api';
import { dialogStore } from '$lib/stores';
import { commitQueueStore } from '$lib/stores/commit-queue.svelte';
import { taskIsInFlight } from '$lib/utils/task-utils';
import type { CommitTarget } from '$lib/utils/commit-target';
import { t } from '$lib/i18n';
import type { StreamState } from '$lib/services/stream-state.svelte';
import { applyOptimisticLifecycle } from '$lib/services/pause-resume.svelte';

export interface TaskRunActions {
    /** committing is true while a Done click's request is out. Both Done buttons stay disabled for its span. */
    readonly committing: boolean;
    /** starting is true while a Start press is out. */
    readonly starting: boolean;
    /** stopping is true while a Stop press is out, which holds the Restart bar off the input. */
    readonly stopping: boolean;
    /** stop ends the turn on screen, asks the server, and re-reads what survived. */
    stop(): Promise<void>;
    /** start writes the chosen model to the row, then moves the task into progress. */
    start(): Promise<void>;
    /** commit asks for the message and commits, including the turn that resolves a merge conflict. */
    commit(): Promise<void>;
    /** moveToDone moves the column and commits nothing. */
    moveToDone(): Promise<void>;
    /** summarize compresses the context: an agent compacts, a plain model summarizes in the background. */
    summarize(): Promise<void>;
    /** cancelSummarize sends the summarize request again, which the backend reads as a cancel. */
    cancelSummarize(): void;
}

/**
 * TaskRunActionDeps is what the screen lends the buttons: the task's identity, the live values a press
 * reads, and the four effects a press has on a screen this file does not own — a row merged, a read asked,
 * the transcript scrolled, a send claimed.
 *
 * @knipignore The run-actions test names the shape; the screen passes an object literal.
 */
export interface TaskRunActionDeps {
    projectId: () => string;
    taskId: () => string;
    /** prompt is the task's own prompt, which a Start with no answer yet sends as the first message. */
    prompt: () => string;
    /** stream is the transcript this screen holds. */
    stream: StreamState;
    /** executionState is what this screen believes about the run; it decides whether a turn is still open. */
    executionState: () => string;
    /** running reports that a turn of this task is still streaming here, by the screen's own reading. */
    running: () => boolean;
    /** readAgainst is the row's execution state as the board last published it, which a response is compared
     * against. */
    readAgainst: () => string;
    model: () => string;
    providerUrl: () => string;
    /** providerName is the name a summarization row credits. */
    providerName: () => string;
    /** isAgent reports an agent task, which compacts instead of summarizing. */
    isAgent: () => boolean;
    /** isSummarizing is the row's own `summarizing`; the queued notices wait for it to go false. */
    isSummarizing: () => boolean;
    /** markNotStreaming drops the task from the streaming set and clears the per-turn counters with it. */
    markNotStreaming: () => void;
    /** lastAnswer is the last entry that is not an error; an answered task only needs its column moved. */
    lastAnswer: () => ChatEntry | undefined;
    /** newEntryId comes from the id space the transcript's own rows use. */
    newEntryId: () => string;
    /** reload re-reads the conversation, believing executionState. */
    reload: (executionState: string) => Promise<unknown>;
    /** mergeIntoBoard merges a task the server answered with into the board's copy. */
    mergeIntoBoard: (updated: Task) => void;
    /** noteRow records what a response said about this task's row. */
    noteRow: (executionState: string, readAgainst: string) => void;
    /** claimSent records the text of the message about to be sent, so the `user_message` frame that echoes
     * it is matched to the row already on screen instead of added again. */
    claimSent: (prompt: string) => void;
    /** scroll follows the transcript to its end. */
    scroll: (force?: boolean) => void;
    /** What this task's Done click does with its branch. The review bar's button and the commit dialog's
     * confirm are both worded from this one answer (docs/commit-and-done.md → The push lane). */
    commitTarget: () => CommitTarget;
    /** onDone reports a Done click that succeeded; the view that owns navigation decides what follows. */
    onDone?: () => void;
}

/**
 * useTaskRunActions holds what the review bar's buttons do: one request, the board row it earns, and the
 * read that makes the answer visible. Each holds the flag that keeps its own button out of a second press
 * while its request is out. The transcript, the queue's notices and the scroll position stay with the
 * screen; the accessors above are how a press here reaches them.
 */
export function useTaskRunActions(deps: TaskRunActionDeps): TaskRunActions {
    let committing = $state(false);
    let starting = $state(false);
    let stopping = $state(false);

    // stopping clears once the screen stops seeing the turn stream.
    $effect(() => {
        if (!deps.running()) {
            stopping = false;
        }
    });

    // The queued flags clear when the row's own `summarizing` goes false.
    let wasSummarizing = false;
    $effect(() => {
        const summarizing = deps.isSummarizing();
        if (wasSummarizing && !summarizing) {
            deps.stream.state.entries = deps.stream.state.entries.map(e => e.queued ? { ...e, queued: false } : e);
        }
        wasSummarizing = summarizing;
    });

    async function stop() {
        stopping = true;
        deps.markNotStreaming();
        deps.stream.state.awaitingResponse = false;
        const streamingId = deps.stream.state.currentAssistantId;
        deps.stream.closeCurrentAssistant();
        // A stop answers every open call now, rather than waiting for the transition the effect above reads.
        deps.stream.dropUnresolvedToolCalls();
        deps.stream.state.entries = deps.stream.state.entries.filter(e => e.id !== streamingId);
        deps.stream.state.processedToolIds = new Set();
        // The row the stop returns is the newest answer, so the rebuild does not wait for the board.
        const readAgainst = deps.readAgainst();
        const optimistic = applyOptimisticLifecycle(deps.projectId(), deps.taskId(), 'pause');
        let stoppedState = deps.executionState();
        try {
            const stopped = await stopTask(deps.projectId(), deps.taskId(), optimistic.scope);
            stoppedState = stopped?.execution_state || 'paused';
        } catch (e) {
            optimistic.rollback();
            stoppedState = deps.executionState();
            console.error('Failed to stop task:', e);
        }
        deps.noteRow(stoppedState, readAgainst);
        // Re-read to drop stale rows; a read failure must not undo a successful pause.
        try {
            await deps.reload(stoppedState);
        } catch (e) {
            console.error('Failed to reload after stop:', e);
        }
        // The provider keeps talking during the stop request, and the read above keeps what that window
        // opened, so the ended-state teardown runs again here. It is gated on the row, so a stop that never
        // reached the server cannot mute a turn that is still running.
        if (!taskIsInFlight(deps.executionState())) deps.stream.endOpenTurn();
        stopping = false;
    }

    async function start() {
        if (starting) return;
        const projectId = deps.projectId();
        const taskId = deps.taskId();
        // The model is written to the task row before the task starts, because the turn reads it from there.
        if (deps.model() || deps.providerUrl()) {
            try {
                await updateTask(projectId, taskId, {
                    model_name: deps.model(),
                    llama_server_url: deps.providerUrl(),
                });
            } catch (e) {
                console.error('Failed to update task model before start:', e);
            }
        }
        // When the last real message came from the assistant, moving the column is enough. A client-side
        // notice is not a real message.
        const lastEntry = deps.lastAnswer();
        if (lastEntry && lastEntry.role === 'assistant') {
            try {
                const updated = await moveTask(projectId, taskId, 'in_progress');
                deps.mergeIntoBoard(updated);
            } catch (e) {
                dialogStore.showToast(String(e), 'error');
            }
            return;
        }
        starting = true;
        // The prompt is already on screen, and the first token or tool_call event creates the assistant entry.
        deps.claimSent(deps.prompt());
        deps.stream.state.awaitingResponse = true;
        deps.scroll();
        try {
            const updated = await moveTask(projectId, taskId, 'in_progress');
            deps.mergeIntoBoard(updated);
        } catch (e) {
            dialogStore.showToast(String(e), 'error');
            starting = false;
            deps.stream.state.awaitingResponse = false;
            return;
        }
        starting = false;
    }

    async function commit() {
        if (committing) return;

        const projectId = deps.projectId();
        const taskId = deps.taskId();
        committing = true;
        try {
            // The commit message streams from the backend into the dialog, which words its own confirm
            // button from the same answer the review bar's button carries.
            const target = deps.commitTarget();
            const confirmedMessage = await dialogStore.showCommitDialog({
                streaming: true,
                message: '',
                mergeTarget: target.branch,
                publish: target.publish,
                cancelText: t('app.cancel'),
                projectId,
                taskId,
            });
            if (!confirmedMessage) {
                return;
            }
            const updated = await commitAndDone(projectId, taskId, confirmedMessage);
            deps.mergeIntoBoard(updated);

            if (updated?.status === 'in_progress') {
                deps.stream.state.awaitingResponse = true;
            }
            // The history is re-read to show the system messages merge conflict resolution wrote.
            await deps.reload(updated?.execution_state || deps.executionState());
            if (updated) deps.onDone?.();
        } catch (e) {
            dialogStore.showToast(String(e));
        } finally {
            committing = false;
            // The fallback for a socket that was down when the server's `released` frame went out.
            commitQueueStore.release(projectId, taskId);
        }
    }

    async function moveToDone() {
        if (committing) return;
        committing = true;
        try {
            const updated = await moveTask(deps.projectId(), deps.taskId(), 'done');
            deps.mergeIntoBoard(updated);
            await deps.reload(updated?.execution_state || deps.executionState());
            if (updated) deps.onDone?.();
        } catch (e) {
            dialogStore.showToast(String(e));
        } finally {
            committing = false;
        }
    }

    async function summarize() {
        const projectId = deps.projectId();
        const taskId = deps.taskId();
        // The getters stay live, so the donut and the stats of the dialog keep updating while the task
        // streams.
        const confirmed = await dialogStore.showCompressContextDialog({
            used: () => deps.stream.state.contextState.used,
            limit: () => deps.stream.state.contextState.limit,
            sessionCost: () => deps.stream.state.sessionCost,
            confirmText: t('chat.compress.confirm'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        try {
            if (deps.isAgent()) {
                // An agent compacts through its own RPC, which only works while the task runs.
                const result = await compactTask(projectId, taskId);
                deps.stream.state.entries = [...deps.stream.state.entries, {
                    id: deps.newEntryId(),
                    role: 'summarization',
                    content: result.summary || t('chat.stream.summarized'),
                    isStreaming: false,
                    // The agent compacts in its own context and writes no row, so this card prints no time.
                    stats: { model_name: deps.providerName(), prompt_tokens: 0, predicted_tokens: 0 },
                }];
            } else {
                // A plain model summarizes in the background; the result arrives over the WebSocket.
                await summarizeTask(projectId, taskId);
            }
        } catch (e: any) {
            console.error('Failed to compress context:', e);
            dialogStore.showToast(e?.message || t('chat.task.compressFailed'), 'error');
        }
    }

    function cancelSummarize() {
        summarizeTask(deps.projectId(), deps.taskId()).catch(() => {});
    }

    return {
        get committing() { return committing; },
        get starting() { return starting; },
        get stopping() { return stopping; },
        stop,
        start,
        commit,
        moveToDone,
        summarize,
        cancelSummarize,
    };
}
