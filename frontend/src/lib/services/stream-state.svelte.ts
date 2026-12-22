import type { ChatEntry, LockWait, ToolCallInfo } from '$lib/types';
import { findToolCall } from '$lib/utils/tool-call-lookup';

/**
 * TranscriptStreamState is what the transcript reads from the stream: the wait line, the queue and the retry
 * notice. A shape rather than the class, because the transcript reads these and nothing else — forwarding each
 * field as its own prop is a list someone has to keep in step with the row that wants it.
 *
 * @knipignore The transcript's test helper builds one; the screen names only `TranscriptStream`.
 */
export interface TranscriptStreamState {
    readonly awaitingResponse: boolean;
    readonly lockWait: LockWait | null;
    readonly queuePosition: number;
    readonly queueEstimatedWait: number;
    readonly promptProgress: number;
    readonly retryCount: number;
    readonly retryError: string;
}

/** TranscriptStream is the stream as the transcript holds it: one object carrying that state. */
export interface TranscriptStream {
    readonly state: TranscriptStreamState;
}

/** StreamState holds every piece of stream-processing state, read directly as `stream.state` in templates. */
export class StreamState {
    state = $state({
        entries: [] as ChatEntry[],
        currentAssistantId: null as string | null,
        activeToolCalls: new Map<string, { entryId: string; toolCall: ToolCallInfo }>(),
        processedToolIds: new Set<string>(),
        /**
         * A tool call this screen saw but holds no answered card for. A `tool_call` is broadcast once, so such
         * a card is gone until the transcript is read from the database again.
         */
        unresolvedToolIds: new Set<string>(),
        awaitingResponse: false,
        /**
         * True once a `status` frame ended the run. That run can still be talking — a cancelled call flushes
         * what it buffered — and its late frames must not re-open an entry over a task the server just said
         * was idle. Cleared by any frame meaning *a run is calling the provider again*.
         */
        turnEnded: false,
        /**
         * True while this screen has heard a run begin and no frame has ended it — `turnEnded`'s other half. A
         * screen that has just mounted has heard neither, which is what a replayed announcement reads as live.
         */
        runAnnounced: false,
        /**
         * The last assistant entry the stream closed. A run can close its entry before the `complete` that
         * names its row lands.
         */
        lastClosedAssistantId: null as string | null,
        queuePosition: 0,
        queueEstimatedWait: 0,
        lockWait: null as LockWait | null,
        promptProgress: 0,
        retryCount: 0,
        retryError: '',
        contextState: { used: 0, limit: 0 },
        streamTokenCount: 0,
        lastPromptTokens: 0,
        sessionCost: 0,
        pendingCheckpoints: new Set<string>(),
        checkpointLabels: new Map<string, string>(),
        checkpointCommitHashes: new Map<string, string>(),
        checkpointHashesVersion: 0,
    });

    /** ensureAssistantEntry returns the entry the run streams into, opening one when none is open. */
    ensureAssistantEntry(genId: () => string): ChatEntry {
        if (this.state.currentAssistantId) {
            const entry = this.state.entries.find(e => e.id === this.state.currentAssistantId);
            if (entry) return entry;
        }
        const id = genId();
        this.state.currentAssistantId = id;
        // The run's row name belongs to its last call, so an entry closed before this one began is no
        // longer that entry.
        this.state.lastClosedAssistantId = null;
        // No instant of its own: a frame names the row it streamed, and that row's is the only one printed.
        const entry: ChatEntry = { id, role: 'assistant', content: '', isStreaming: true };
        this.state.entries = [...this.state.entries, entry];
        return entry;
    }

    /** closeCurrentAssistant stops the entry streaming and records it as the one the stream last closed. */
    closeCurrentAssistant() {
        if (this.state.currentAssistantId) {
            const entry = this.state.entries.find(e => e.id === this.state.currentAssistantId);
            if (entry) {
                entry.isStreaming = false;
                this.state.lastClosedAssistantId = entry.id;
            }
            this.state.currentAssistantId = null;
        }
    }

    /** clearAwaiting drops the wait line, the prompt progress, the queue position and the retry notice. */
    clearAwaiting() {
        if (this.state.awaitingResponse) this.state.awaitingResponse = false;
        this.state.promptProgress = 0;
        this.state.queuePosition = 0;
        this.state.queueEstimatedWait = 0;
        this.state.lockWait = null;
        this.clearRetry();
    }

    /**
     * reconcileActiveToolCalls re-points `activeToolCalls` at the tool calls currently in `entries`. Call
     * it after anything that replaces the entry list: the new entries carry new ids, so refs captured
     * while streaming would keep writing into a copy nobody renders.
     */
    reconcileActiveToolCalls() {
        if (this.state.activeToolCalls.size === 0) return;
        const next = new Map<string, { entryId: string; toolCall: ToolCallInfo }>();
        for (const toolId of this.state.activeToolCalls.keys()) {
            const live = findToolCall(this.state.entries, toolId);
            if (live) next.set(toolId, { entryId: live.entry.id, toolCall: live.tc });
        }
        this.state.activeToolCalls = next;
    }

    /**
     * dropUnresolvedToolCalls drops the entries holding a tool call the server never answered. Correct
     * only once the task is out of flight (`taskIsInFlight`): the turn that abandoned the call was
     * cancelled before `finalizeTurn`, so a rebuild from the database shows neither its text nor its card.
     */
    dropUnresolvedToolCalls() {
        if (!this.state.entries.some(e => e.toolCalls?.some(tc => tc.isPending))) return;
        this.state.entries = this.state.entries.filter(e => !e.toolCalls?.some(tc => tc.isPending));
        this.reconcileActiveToolCalls();
    }

    /**
     * endOpenTurn ends what a finished run may still show as arriving: the wait line, the retry notice and
     * the count of a collapsed turn go, and so does text no row will ever hold (`abandonInterruptedTurn`,
     * the rule the Stop button uses too — a stop looks the same whoever asked for it). Called by the
     * `status` frame's ended states, the set `terminalTurnStates` (backend/stream/app_stream.go) counts.
     */
    endOpenTurn() {
        this.clearAwaiting();
        this.abandonInterruptedTurn();
        for (const e of this.state.entries) {
            if (!e.reasoningPending) continue;
            e.reasoningPending = undefined;
            // The count was this screen's only evidence the row holds reasoning to open; the next read of the
            // row restores the claim.
            if (!e.reasoningContent) e.hasReasoning = false;
        }
        this.state.turnEnded = true;
        this.state.runAnnounced = false;
    }

    /**
     * dropAbandonedTurn drops the turn the provider abandoned: the entry still streaming, and the tool
     * calls it announced but never ran. Filter on isStreaming before closing anything — closing first
     * clears the flag that identifies the entry.
     */
    dropAbandonedTurn() {
        this.state.entries = this.state.entries.filter(e => !e.isStreaming);
        this.state.currentAssistantId = null;
        this.state.lastClosedAssistantId = null;
        this.state.activeToolCalls = new Map();
        this.state.processedToolIds = new Set();
    }

    /**
     * abandonInterruptedTurn answers a user message that interrupted the turn in flight: the entries no
     * row answers go, the rest stay so the frames answering an interrupted call still have a card to land
     * on. A `messageId` means a row exists — `finalizeTurn` (backend/exec/loop.go) writes the assistant
     * row and one `tool_call` row per call before running any of them, and names each row in a
     * `tool_progress` frame.
     *
     * Filter before closing: closing clears the `isStreaming` flag this filter reads.
     */
    abandonInterruptedTurn() {
        const discarded: string[] = [];
        this.state.entries = this.state.entries.filter(e => {
            if (!e.isStreaming) return true;
            if (!e.toolCalls?.some(tc => !!tc.messageId)) {
                discarded.push(...(e.toolCalls ?? []).map(tc => tc.toolId));
                return false;
            }
            e.isStreaming = false; // its row exists, so the text is finished
            return true;
        });
        this.state.currentAssistantId = null;
        this.state.lastClosedAssistantId = null;
        this.reconcileActiveToolCalls();
        if (discarded.length > 0) {
            // An id still held after its card goes blocks the announcement that would redraw it.
            const gone = new Set(discarded);
            this.state.processedToolIds = new Set([...this.state.processedToolIds].filter(id => !gone.has(id)));
        }
    }

    /**
     * resetForThreadSwitch is resetStreaming plus the rows it does not own. Old rows hold the tool calls
     * `mayBeBehind` reads, so leaving them keeps the tab-return gate open for a turn that no longer
     * exists here.
     */
    resetForThreadSwitch() {
        this.resetStreaming();
        this.forgetTurnBoundary();
        this.state.entries = [];
        this.state.currentAssistantId = null;
    }

    /**
     * forgetTurnBoundary ends the mute `endOpenTurn()` put on a finished run's frames: a thread switch and
     * a full reset. `resetStreaming` deliberately does not call it, or the reconcile after a stop would
     * let through the frames that stop is still waiting for. A frame saying a run began unmutes through
     * `announceRun()`.
     */
    forgetTurnBoundary() {
        this.state.turnEnded = false;
    }

    /**
     * announceRun is forgetTurnBoundary plus the claim that a run began. The unmute alone is not that
     * claim: a thread switch unmutes without one, and a tool call announced from the replay buffer is not
     * a running tool.
     */
    announceRun() {
        this.forgetTurnBoundary();
        this.state.runAnnounced = true;
    }

    /**
     * settleStreamingRef forgets the streaming ref unless an entry on screen is still streaming under it,
     * so the next `token` cannot write into an entry a rebuild dropped.
     */
    settleStreamingRef() {
        if (!this.state.currentAssistantId) return;
        if (this.state.entries.some(e => e.id === this.state.currentAssistantId && e.isStreaming)) return;
        this.state.currentAssistantId = null;
    }

    /** resetStreaming clears the streaming state for a thread switch; `turnEnded` is left alone — see
     * forgetTurnBoundary(). */
    resetStreaming() {
        this.closeCurrentAssistant();
        this.state.lastClosedAssistantId = null;
        this.state.activeToolCalls = new Map();
        this.state.processedToolIds = new Set();
        this.state.unresolvedToolIds = new Set();
        this.state.streamTokenCount = 0;
        this.state.awaitingResponse = false;
        this.state.runAnnounced = false;
        // sessionCost stays: it is the task's accumulated cost, restored from the stored task on load.
    }

    clearRetry() {
        this.state.retryCount = 0;
        this.state.retryError = '';
    }

    reset() {
        this.state.entries = [];
        this.resetStreaming();
        this.forgetTurnBoundary();
        this.state.queuePosition = 0;
        this.state.queueEstimatedWait = 0;
        this.state.lockWait = null;
        this.state.promptProgress = 0;
        this.clearRetry();
        this.state.contextState = { used: 0, limit: 0 };
        this.state.lastPromptTokens = 0;
        this.state.sessionCost = 0;
        this.state.pendingCheckpoints = new Set();
        this.state.checkpointLabels = new Map();
        this.state.checkpointCommitHashes = new Map();
        this.state.checkpointHashesVersion = 0;
    }
}
