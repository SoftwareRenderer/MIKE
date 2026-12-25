<script lang="ts">
    import { tick } from 'svelte';
    import type { Thread, ChatEntry, ChatTurn } from '$lib/types';
    import type { TranscriptStream } from '$lib/services/stream-state.svelte';
    import { advisoryLabel, type EntryMeta } from '$lib/utils/chat-entries';
    import { foldRows, busyRunForFooter, nothingButLines, type FoldRow } from '$lib/utils/chat-fold';
    import { computeStickyHeader, turnLabel, type StickyTurn } from '$lib/utils/chat-sticky-header';
    import { modelNamesToDraw } from '$lib/utils/chat-model-name';
    import { scrollToLine } from '$lib/utils/settle-scroll';
    import { isAtBottom, type ChatFollow } from '$lib/composables/use-chat-follow.svelte';
    import { atTopOfList, promptAboveRows, tallEnoughToScroll, type WindowReadNotice } from '$lib/utils/chat-window';
    import { canPrioritize } from '$lib/utils/queue-priority';
    import ChatMessage from './ChatMessage.svelte';
    import CheckpointDivider from './CheckpointDivider.svelte';
    import SubmoduleNotice from './SubmoduleNotice.svelte';
    import QueueIndicator from './QueueIndicator.svelte';
    import Spinner from '$lib/components/Spinner.svelte';
    import EmptyState from '$lib/components/EmptyState.svelte';
    import { appStore } from '$lib/stores';
    import { fullscreenToggleTitle } from '$lib/utils/keyboard';
    import { observeSize } from '$lib/composables/attachments';
    import { t } from '$lib/i18n';
    import Icon from '../Icon.svelte';
    import fsExitIcon from '$lib/assets/icons/fullscreen-exit.svg?raw';
    import fsEnterIcon from '$lib/assets/icons/fullscreen-enter.svg?raw';

    let {
        entries,
        entryMetas,
        lastEntryIdx,
        threads,
        stream,
        isAgentSelected,
        selectedModel = '',
        selectedProviderName = '',
        taskStatus,
        taskExecutionState,
        turnInFlight = false,
        startingTurn = false,
        summarizing = false,
        projectId,
        taskId,
        onDismissError,
        onThreadSwitch,
        isSwitching,
        onMsgDelete,
        onMsgFork,
        onMsgSend,
        onRegenerate,
        onNavigateTask,
        onSummaryEdit,
        onViewChanges,
        onToggleFullscreen,
        isChatFullscreen,
        onJumpToFirst,
        openCheckpointHash = '',
        follow,
        historyLoading = false,
        historyNotice = null,
        onRetryHistory,
        hasEarlier = false,
        loadingEarlier = false,
        gapAboveEntryId = '',
        onLoadEarlier,
        turns = [],
        turnsHasMore = false,
        onJumpToTurn,
        onFetchTurnRows,
    }: {
        entries: ChatEntry[];
        entryMetas: EntryMeta[];
        lastEntryIdx: number;
        threads: Thread[];
        /** stream is this task's stream. The rows read the state they show from it. */
        stream: TranscriptStream;
        isAgentSelected: boolean;
        /** The model the selector holds. */
        selectedModel?: string;
        /** What the selected provider calls itself; an agent row can be called this. */
        selectedProviderName?: string;
        taskStatus: string;
        taskExecutionState: string;
        /** A turn of this task is running, so no row may be edited into it. */
        turnInFlight?: boolean;
        /** The "New Thread" click that asked the last question is still working. */
        startingTurn?: boolean;
        /** True while the executor is rewriting this task's context. */
        summarizing?: boolean;
        projectId: string;
        taskId: string;
        onDismissError: (messageId: string) => Promise<void>;
        onThreadSwitch: (threadId: string) => Promise<void>;
        isSwitching?: boolean;
        onMsgDelete: (entry: ChatEntry) => void;
        onMsgFork: (msgId: string, origContent: string, newContent: string, atts?: Array<{ mimeType: string; data: string }>) => Promise<void>;
        onMsgSend: (msgId: string, origContent: string, newContent: string, atts?: Array<{ mimeType: string; data: string }>) => Promise<void>;
        /** onSummaryEdit rewrites the summarized context. It is offered on one entry only — see
         * editableSummaryId. */
        onSummaryEdit?: (msgId: string, newContent: string) => Promise<void>;
        onRegenerate: (entryId: string) => Promise<void>;
        onNavigateTask: (targetTaskId: string) => void;
        onViewChanges?: (commitHash: string, commitLabel?: string) => void;
        onToggleFullscreen?: () => void;
        isChatFullscreen?: boolean;
        /** The checkpoint the Changes panel is showing, so its band reads as the open one. */
        openCheckpointHash?: string;
        /** The follow-the-bottom tracker, created by TaskChat. */
        follow: ChatFollow;
        historyLoading?: boolean;
        /** Older rows exist beyond the window on screen; scrolling to the top edge asks for them. */
        hasEarlier?: boolean;
        loadingEarlier?: boolean;
        /** Why what is on screen may not be the newest copy of the conversation. `'pending'` is not a fault:
         * the rows are this browser's own and the read that replaces them is still out. */
        historyNotice?: WindowReadNotice;
        /** Ask the server again — what the notice offers beside the fact it reports. */
        onRetryHistory?: () => void;
        /** Fetch the next-older window, called when the reader reaches the top edge. Whether rows
         * arrived is the jump's business; the top edge ignores the answer. */
        onLoadEarlier?: () => Promise<unknown>;
        /** An entry id means rows are missing above that entry and the notice says so; empty is no gap. */
        gapAboveEntryId?: string;
        /** The prompts the header can name, oldest first: what the prompt read answers. */
        turns?: ChatTurn[];
        /** Older prompts exist beyond that list. */
        turnsHasMore?: boolean;
        /** Fetch until the prompt the header names is on screen. True once it is. */
        onJumpToTurn?: (entryId: string) => Promise<boolean>;
        /** Fetch every older window, so the conversation's first message can be landed. */
        onJumpToFirst?: () => Promise<void>;
        /** Fetch the older rows of the prompt the newest-window read opened past. True once that prompt's row is
         * on screen. */
        onFetchTurnRows?: (entryId: string) => Promise<boolean>;
    } = $props();

    // The stream fields the rows read, taken from the stream here rather than passed in one by one.
    const awaitingResponse = $derived(stream.state.awaitingResponse);
    const lockWait = $derived(stream.state.lockWait);
    const queuePosition = $derived(stream.state.queuePosition);
    const queueEstimatedWait = $derived(stream.state.queueEstimatedWait);
    const promptProgress = $derived(stream.state.promptProgress);
    const retryCount = $derived(stream.state.retryCount);
    const retryError = $derived(stream.state.retryError);

    /** Whether the Changes panel is showing this checkpoint, so its band reads as the open one. */
    function changesOpen(commitHash?: string): boolean {
        return !!commitHash && commitHash === openCheckpointHash;
    }

    function isOptimisticId(id: string): boolean {
        return /^[a-z0-9]{8}$/.test(id);
    }

    /** The model name to print under this row, or empty when the selector already names that model. */
    function shownModelName(entry: ChatEntry): string {
        const name = entry.stats?.model_name;
        return name && drawnModelNames.has(name) ? name : '';
    }

    /** What a row may be owed to read at all, from one place: which branch draws an entry is about cards and
     * layout, not about what that row shows, so the three branches must not decide it alone. */
    function reasoningProps(entry: ChatEntry, entryIdx: number) {
        const row = foldViews[entryIdx];
        return {
            reasoningContent: entry.reasoningContent,
            hasReasoning: entry.hasReasoning,
            reasoningRowId: entry.reasoningRowId,
            reasoningPending: entry.reasoningPending,
            collapseReasoning: appStore.config?.collapse_reasoning !== false,
            fold: row && { ...row, expanded: focusExpandedOverrides[row.headId] === true, working: row.working && !speaksBelow(row) },
            onFocusToggle: row ? () => handleFocusToggle(row.headId) : undefined,
        };
    }

    /** runIsOpen says whether the reader has opened the run whose line `headId` draws. */
    function runIsOpen(headId: string): boolean {
        return focusExpandedOverrides[headId] === true;
    }

    /** noFold returns a list with nothing hidden: every row draws its own cards and reasoning. */
    function noFold(list: ChatEntry[]): (FoldRow | null)[] {
        return list.map(() => null);
    }

    // The fold is decided over the whole conversation: consecutive activity rows share one line, so no row
    // can decide alone whether it draws one, or whether another row's line hides it.
    function foldViewsFor(list: ChatEntry[]): (FoldRow | null)[] {
        if (appStore.config?.focus_on_messages === false) return noFold(list);
        // The rows go in as they are; only the reasoning this screen fetched itself is added.
        return foldRows(list, runIsOpen, (entry) => resolvedReasoningOverrides[entry.id] ?? entry.reasoningContent);
    }

    /**
     * foldedRows is the fold as it would draw, whether or not the screen may draw it. `bringMessageUnderTheLine()`
     * reads it, so hiding the line does not cancel the read that removes the hiding.
     */
    const foldedRows = $derived(foldViewsFor(entries));

    const lineIsTheTranscript = $derived(nothingButLines(foldedRows, runIsOpen));

    /** walkSpent is true when the walk ran and did not bring its prompt down, so no message is coming. */
    let walkSpent = $state(false);

    /**
     * foldViews is the fold the screen draws. A line over every row leaves nothing to read and a transcript too
     * short to scroll, so once the walk has failed the rows draw unfolded until a message reaches the screen.
     */
    const foldViews = $derived(lineIsTheTranscript && walkSpent ? noFold(entries) : foldedRows);

    const drawnModelNames = $derived(modelNamesToDraw(entries, selectedModel, selectedProviderName));

    /** Whether another row's line hides this one, so its entry must take no room at all. */
    function entryHidden(entryIdx: number): boolean {
        return foldViews[entryIdx]?.hidden === true;
    }

    // canPrioritize() owns the rule: only the queue a click reorders is a wait this line can speak about.
    const prioritizable = $derived(canPrioritize({ queuePosition, lockWait, taskStatus, taskExecutionState }));

    // The wait line's own gate. Without a lock wait it shows on the provider's request/task slots, which is what
    // awaitingResponse means; a lock wait shows on its own, since nothing of ours is in flight. A starting turn
    // counts too: the row still reads review, but an answer is on its way.
    const waitLine = $derived(
        !!lockWait ||
        (awaitingResponse &&
            (startingTurn || taskExecutionState === 'running' || (taskStatus === 'in_progress' && taskExecutionState === 'idle'))),
    );

    // footerBusy is the run the line under the conversation reports as busy, and the state it names.
    // `busyRunForFooter()` chooses the run, including the two cases that report the row inside their own line.
    // Producing is reported first: while text arrives, the rate is the exact answer.
    const footerBusy = $derived.by(() => {
        const row = busyRunForFooter(foldViews, runIsOpen);
        if (!row) return null;
        return {
            headId: row.headId,
            toolCalls: row.toolCalls,
            reasoningChars: row.reasoningChars,
            content: entries.find(e => e.id === row.headId)?.content ?? '',
            waiting: !row.working && row.waiting,
            waitedSince: row.waitedSince,
        };
    });

    /** bandInPlay is whether the band under the conversation has any work to report, and so whether it takes
     *  any room. Two answers it holds together: a task at rest says nothing here and reserves nothing, and
     *  within a turn the gate does not move — `awaitingResponse` and a folded run's own state come and go per
     *  frame, and a band that resized with them would move the rows a followed reader is on. The first two
     *  terms are what either row can say right now, so the band is never mounted without a fact and never
     *  unmounted while it holds one; the rest hold for a whole turn. */
    const bandInPlay = $derived(
        waitLine || !!footerBusy || turnInFlight || startingTurn || !!lockWait ||
        entries.some(e => e.isStreaming),
    );

    /** speaksBelow answers whether the line under the conversation reports this run as busy, so the run's own
     *  line must not report it again. */
    function speaksBelow(row: FoldRow): boolean {
        return footerBusy?.headId === row.headId;
    }

    /** revealFooterRun opens the run the row under the conversation reports, as the run's own line does. */
    function revealFooterRun() {
        if (footerBusy) handleFocusToggle(footerBusy.headId);
    }

    // Only one summary is worth editing: a rolling summarization appends a row and the model reads the
    // newest one, so anything older is history. An entry with an optimistic id is not a row at all —
    // agent-mode compaction hands the summary straight to the client — so it has nothing to rewrite.
    const editableSummaryId = $derived.by(() => {
        if (!onSummaryEdit) return null;
        for (let i = entries.length - 1; i >= 0; i--) {
            const entry = entries[i];
            if (entry.role !== 'summarization') continue;
            return isOptimisticId(entry.id) ? null : entry.id;
        }
        return null;
    });

    // A missing prop still answers with one resolved promise, as the callback contract requires.
    function editSummary(msgId: string, newContent: string): Promise<void> {
        return onSummaryEdit?.(msgId, newContent) ?? Promise.resolve();
    }

    // chatScrollEl is the real message container, chatContentEl the wrapper whose height is the conversation
    // height. The tracker re-attaches whenever the mounted elements change.
    let chatScrollEl: HTMLElement | null = $state(null);
    let chatContentEl: HTMLElement | null = $state(null);

    const fullscreenTitle = $derived(fullscreenToggleTitle(appStore.config));

    // Component-scoped — a registration with the follow tracker, which watches both nodes for layout
    // changes and outlives any one element of the list.
    $effect(() => {
        follow.attach(chatScrollEl, chatContentEl);
    });

    // Edit diff expand/collapse overrides, keyed by toolId; undefined = the default (auto-expand for
    // trivial diffs). Here so the state survives entry re-renders and content-visibility skips.
    let editDiffOverrides = $state.raw<Record<string, boolean>>({});

    const BUILD_LOG_BOTTOM_PX = 50; // same tolerance as the build log in SandboxConfigModal

    // Build/pull progress boxes: DOM refs + at-bottom tracking, keyed by entry id.
    let buildLogEls = $state<Record<string, HTMLDivElement | undefined>>({});
    let buildLogAtBottom = $state.raw<Record<string, boolean>>({});

    function onBuildLogScroll(entryId: string) {
        const el = buildLogEls[entryId];
        if (!el) return;
        buildLogAtBottom = { ...buildLogAtBottom, [entryId]: isAtBottom(el, { threshold: BUILD_LOG_BOTTOM_PX }) };
    }

    // A build box follows new lines only while the reader is already at the bottom of that box; a manual
    // scroll is not fought.
    $effect(() => {
        const _els = buildLogEls;
        const _atBottom = buildLogAtBottom;
        for (const entry of entries) {
            if (!entry.buildLog) continue;
            const el = _els[entry.id];
            if (!el || entry.buildLog.lines.length === 0) continue;
            if (_atBottom[entry.id] ?? true) el.scrollTop = el.scrollHeight;
        }
    });

    // Which reasoning blocks the reader opened; survives the unmount and remount a scroll causes.
    let reasoningExpandedOverrides = $state.raw<Record<string, boolean>>({});
    // Which folded runs the reader opened, keyed by the row that draws the line, kept for the same reason.
    let focusExpandedOverrides = $state.raw<Record<string, boolean>>({});
    // The full reasoning text once fetched, kept for the same reason.
    let resolvedReasoningOverrides = $state.raw<Record<string, string>>({});

    function handleEditDiffToggle(toolId: string, currentExpanded: boolean) {
        editDiffOverrides = { ...editDiffOverrides, [toolId]: !currentExpanded };
    }

    function handleReasoningToggle(messageId: string, expanded: boolean) {
        reasoningExpandedOverrides = { ...reasoningExpandedOverrides, [messageId]: expanded };
    }

    function handleReasoningResolved(messageId: string, content: string) {
        resolvedReasoningOverrides = { ...resolvedReasoningOverrides, [messageId]: content };
    }

    /** handleFocusToggle opens or closes one run, named by the row that draws its line. */
    function handleFocusToggle(headId: string) {
        focusExpandedOverrides = { ...focusExpandedOverrides, [headId]: focusExpandedOverrides[headId] !== true };
    }

    let computedStickyMessage = $state('');
    let computedShowHeader = $state(false);
    let stickyNeedsRows = $state(false);
    let stickyEntryId = $state('');
    // The named prompt's row is being fetched: the header says so rather than look idle.
    let stickyJumping = $state(false);
    let stickyFirstJumping = $state(false);
    // Both jumps land the same row, so a second one would fight the first.
    let stickyBusy = $derived(stickyJumping || stickyFirstJumping);
    // The overlay hangs over the top of the scroller, so it decides where a message
    // has to land to be readable rather than behind it.
    let stickyHeaderEl: HTMLElement | null = $state(null);
    let tapped: { entryId: string; intent: number } | null = null;

    /** stickyTurns returns the prompts the header can name: the rendered ones, plus the older ones from the
     * prompt read that no rendered row holds.
     */
    function stickyTurns(el: HTMLElement, containerTop: number, scrollTop: number): StickyTurn[] {
        const rendered: StickyTurn[] = [];
        for (const node of Array.from(el.querySelectorAll<HTMLElement>('.sticky-user-message'))) {
            const entryIdx = Number(node.dataset.entryIdx);
            if (!Number.isInteger(entryIdx)) continue;
            const rect = node.getBoundingClientRect();
            // Viewport space becomes content space by subtracting the container top and adding scrollTop.
            rendered.push({
                entryId: node.dataset.entryId ?? '',
                entryIdx,
                firstLine: node.dataset.userMsgFirstLine ?? '',
                top: rect.top - containerTop + scrollTop,
                bottom: rect.bottom - containerTop + scrollTop,
            });
        }
        const onScreen = new Set(rendered.map(turn => turn.entryId));
        const earlier = turns
            .filter(turn => !onScreen.has(turn.id))
            .map(turn => ({ entryId: turn.id, entryIdx: -1, firstLine: turnLabel(turn.text), top: 0, bottom: 0 }));
        // Unrendered prompts are always the older end: the window holds the newest rows of the thread.
        return [...earlier, ...rendered];
    }

    /** stickyLineOffset returns the bottom edge of the overlay, measured into the scroller. */
    function stickyLineOffset(): number | null {
        const scroller = chatScrollEl;
        const header = stickyHeaderEl;
        if (!scroller || !header) return null;
        const containerBox = scroller.getBoundingClientRect();
        if (containerBox.height <= 0) return null;
        const line = header.getBoundingClientRect().bottom - containerBox.top;
        return line > 0 ? line : null;
    }

    function computeStickyFromScroll() {
        const el = chatScrollEl;
        // No measurable line means no choice — a hidden column and an empty chat both arrive here.
        const line = stickyLineOffset();
        if (!el || line === null) {
            computedStickyMessage = '';
            stickyNeedsRows = false;
            stickyEntryId = '';
            computedShowHeader = false;
            return;
        }
        const containerTop = el.getBoundingClientRect().top;
        const scrollTop = el.scrollTop;

        if (tapped && (follow.intent !== tapped.intent || follow.atBottom)) tapped = null;
        // Nothing older than the rows held means nothing older to name, even when the prompt read still
        // promises an older page.
        const olderTurnsBeyond = hasEarlier && (turnsHasMore || turns.length === 0);
        const sticky = computeStickyHeader(
            stickyTurns(el, containerTop, scrollTop), scrollTop, line, tapped?.entryId ?? '', olderTurnsBeyond,
        );
        computedStickyMessage = sticky.firstLine;
        stickyNeedsRows = sticky.needsRows;
        stickyEntryId = sticky.entryId;
        computedShowHeader = sticky.show;
    }

    /** handleStickyClickInternal lands the message the header names on the sticky line, under the overlay. */
    async function handleStickyClickInternal() {
        const scroller = chatScrollEl;
        if (!scroller || stickyEntryId === '' || stickyBusy) return;
        // The takeover is declared before anything moves, otherwise the pin loop of the follow tracker and the
        // settle loop of a landing page both write scrollTop against this jump.
        follow.stopFollowing();
        tapped = { entryId: stickyEntryId, intent: follow.intent };
        if (stickyNeedsRows) {
            // The prompt is older than every row held: fetch until its row is on screen.
            stickyJumping = true;
            try {
                const landed = await (onJumpToTurn?.(stickyEntryId) ?? Promise.resolve(false));
                if (!landed) return;
                await tick();
            } finally {
                stickyJumping = false;
            }
        }
        // The message, not its `.chat-entry`: a checkpoint divider above the message
        // lives in the entry, so the entry starts a divider-height too early.
        const target = scroller.querySelector<HTMLElement>(`.sticky-user-message[data-entry-id="${CSS.escape(stickyEntryId)}"]`);
        if (!target) return;
        const line = stickyLineOffset();
        if (line === null) return;
        scrollToLine(scroller, target, line);
        // A tap that moves nothing produces no scroll event, so the header is updated here too.
        computeStickyFromScroll();
    }

    /** firstRow returns the oldest row on screen: its first prompt, or the first entry with no prompt. */
    function firstRow(scroller: HTMLElement): HTMLElement | null {
        return scroller.querySelector<HTMLElement>('.sticky-user-message')
            ?? scroller.querySelector<HTMLElement>('.chat-entry');
    }

    /** handleJumpFirstInternal fetches every older window, then lands the first message on the sticky line. */
    async function handleJumpFirstInternal() {
        const scroller = chatScrollEl;
        if (!scroller || stickyBusy) return;
        follow.stopFollowing();
        tapped = null;
        stickyFirstJumping = true;
        try {
            await onJumpToFirst?.();
            await tick();
        } finally {
            stickyFirstJumping = false;
        }
        // If a page failed, the oldest row held is as close to the start as the app knows.
        const target = firstRow(scroller);
        const line = stickyLineOffset();
        if (!target || line === null) return;
        scrollToLine(scroller, target, line);
        computeStickyFromScroll();
    }

    /** handleCombinedScroll runs both jobs of the scroll listener. Follow reads the position the event
     * reports, so it runs here. The sticky header measures prompt rows' boxes, and a scroll arrives faster
     * than layout can answer, so its pass is coalesced to one per frame. A move this view wrote itself is
     * still measured synchronously: nothing else reports that position. */
    function handleCombinedScroll() {
        follow.handleScroll();
        scheduleStickyMeasure();
        if (chatScrollEl && hasEarlier && !loadingEarlier && atTopOfList(chatScrollEl.scrollTop, chatScrollEl.clientHeight)) {
            void onLoadEarlier?.();
        }
    }

    let stickyFrame = 0;

    function scheduleStickyMeasure() {
        if (stickyFrame) return;
        stickyFrame = requestAnimationFrame(() => {
            stickyFrame = 0;
            computeStickyFromScroll();
        });
    }

    $effect(() => () => {
        if (stickyFrame) cancelAnimationFrame(stickyFrame);
        stickyFrame = 0;
    });

    // One prompt is asked for once: a walk that answered nothing has nothing to bring back when the list changes
    // again. One walk runs at a time, so a prompt that moves while pages are landing waits for the walk in flight.
    let contextAskedFor = '';
    let contextWalking = false;

    function bringMessageUnderTheLine() {
        if (!onFetchTurnRows || !hasEarlier || contextWalking) return;
        if (!lineIsTheTranscript) return;
        const promptId = promptAboveRows(entries, turns);
        if (promptId === '' || promptId === contextAskedFor) return;
        contextAskedFor = promptId;
        contextWalking = true;
        void onFetchTurnRows(promptId)
            .then(landed => { walkSpent = !landed; })
            .finally(() => { contextWalking = false; });
    }

    /** True while the fold is hiding rows, so the transcript's height is not the conversation's. */
    const folding = $derived(foldViews.some(row => row !== null));

    /** Pages one unscrollable transcript fetches on its own; past this they are the reader's to ask for. */
    const FOLD_FILL_PAGES = 5;
    let olderFillPages = 0;
    /** Guards the count, not the fetch: `loadEarlierMessages()` answers a second call with the read in flight. */
    let olderFillRunning = false;

    /**
     * Ask for the older rows when there is nothing to scroll to them by.
     *
     * Only the top edge asks, and the fold can hide enough of the conversation that the transcript is no
     * taller than its own scroller — then no scroll event ever reaches the edge and no reader can ask.
     * Without this the fold takes the older conversation away with the rows it hides.
     */
    function askForOlderRowsWhenNothingScrolls() {
        const el = chatScrollEl;
        if (!el || !onLoadEarlier || !hasEarlier || loadingEarlier || historyLoading) return;
        if (!folding || olderFillRunning) return;
        if (tallEnoughToScroll(el.scrollHeight, el.clientHeight)) { olderFillPages = 0; return; }
        if (olderFillPages >= FOLD_FILL_PAGES) return;
        olderFillPages++;
        olderFillRunning = true;
        void onLoadEarlier().finally(() => { olderFillRunning = false; });
    }

    // State trigger: a page landing, the fold changing, the flags moving. The ResizeObserver below covers
    // layout, which can make the transcript shorter than its scroller without changing state.
    $effect(() => {
        entries.length;
        void hasEarlier;
        void loadingEarlier;
        askForOlderRowsWhenNothingScrolls();
    });

    // Recompute the sticky header when entries change, and keep the viewport pinned while the reader is being
    // followed (pin() is a no-op once they scroll up).
    $effect(() => {
        entries.length;
        // A prompt read lands labels the rows on screen cannot carry, and nothing else wakes this.
        void turns;
        // A turn arriving or an older page landing changes which message is the previous one.
        tapped = null;
        computeStickyFromScroll();
        follow.pin();
        bringMessageUnderTheLine();
    });

    /**
     * Layout moves what is above the line without a scroll event: the keyboard or auto-maximize resizing the
     * column, a tab switch, entries reaching their real height. It also covers the older-row fill, which no
     * scroll event can trigger once the fold makes the transcript shorter than its scroller. The follow
     * tracker watches these nodes too, but for who owns `scrollTop`.
     *
     * The observer rides the scroller: reading the two other elements in the `{@attach}` expression is what
     * re-observes them when one of them mounts.
     */
    function observeTranscriptLayout() {
        return observeSize(() => {
            computeStickyFromScroll();
            askForOlderRowsWhenNothingScrolls();
        }, chatContentEl, stickyHeaderEl);
    }

    /** handleJumpLatest pins to the bottom: the button is explicit intent, even when state says otherwise. */
    function handleJumpLatest() {
        follow.pin(true);
    }
</script>

<div class={["chat-messages-wrapper", (bandInPlay) && 'band-up']} style={!follow.ready ? 'opacity: 0;' : ''}>
    {#if entries.length > 0}
        <!-- Mounted whenever there are entries and hidden by class: the sticky line is this element's
             measured bottom edge. -->
        <div class={["chat-sticky-header", (!computedShowHeader) && 'hidden-header']} bind:this={stickyHeaderEl} role="status" aria-live="polite" aria-busy={stickyBusy || undefined}>
            <button class="chat-sticky-bubble" onclick={handleStickyClickInternal} title={t('chat.entries.scrollToMessage')} aria-label={t('chat.entries.scrollToMessage')}>
                {#if stickyJumping}<Spinner decorative />{/if}
                <span class="chat-sticky-text">{computedStickyMessage}</span>
            </button>
            {#if onJumpToFirst}
                <button type="button" class="chat-sticky-first" onclick={handleJumpFirstInternal} title={t('chat.entries.scrollToFirst')} aria-label={t('chat.entries.scrollToFirst')}>
                    {#if stickyFirstJumping}
                        <Spinner size={12} decorative />
                    {:else}
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M4 8l4-4 4 4M4 12.5l4-4 4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>
                    {/if}
                </button>
            {/if}
            {#if onToggleFullscreen}
                <button type="button" class="chat-sticky-fullscreen" onclick={onToggleFullscreen} title={fullscreenTitle} aria-label={t('chat.entries.toggleFullscreen')}>
                    {#if isChatFullscreen}
                        <Icon src={fsExitIcon} width={14} height={14} />
                    {:else}
                        <Icon src={fsEnterIcon} width={14} height={14} />
                    {/if}
                </button>
            {/if}
        </div>
    {/if}

    {#if historyNotice === 'cached' || historyNotice === 'failed' || historyNotice === 'owing'}
        <p class="history-notice" role="status">
            {historyNotice === 'cached'
                ? t('chat.entries.historyCached')
                : historyNotice === 'owing'
                    ? t('chat.entries.historyOwing')
                    : t('chat.entries.historyFailed')}
            {#if onRetryHistory}
                <button class="history-notice-retry" onclick={() => onRetryHistory()}>
                    {t('chat.entries.historyRetry')}
                </button>
            {/if}
        </p>
    {/if}

    {#if entries.length === 0}
        <div class="chat-messages" bind:this={chatScrollEl} role="region" aria-label={t('chat.entries.region')} tabindex="-1" {@attach observeTranscriptLayout()}>
            {#if historyLoading}
                <div class="chat-loading">
                    <Spinner size={20} decorative />
                    <p>{t('chat.entries.loading')}</p>
                </div>
            {:else}
                <EmptyState class="parent-height" title={t('chat.entries.empty')} hint={t('chat.entries.emptyHint')} />
            {/if}
        </div>
    {:else}
        <div class="chat-messages" bind:this={chatScrollEl} role="region" aria-label={t('chat.entries.region')} tabindex="-1" {@attach observeTranscriptLayout()}
             aria-busy={loadingEarlier} onscroll={handleCombinedScroll}>
          <div class="chat-content" bind:this={chatContentEl}>
            {#each entries as entry, entryIdx (entry.id)}
                {@const meta = entryMetas[entryIdx] as EntryMeta}
                {#if gapAboveEntryId && entry.id === gapAboveEntryId}
                    <!-- The gap is said in words: a spacer guessing at the height of unread rows would move the reader. -->
                    <p class="history-notice" role="status">{t('chat.entries.loadingEarlierRows')}</p>
                {/if}
                <div class={["chat-entry", (entryHidden(entryIdx)) && 'behind-line']} data-entry-id={entry.id}>
                {#if entry.role === 'user'}
                    {#if meta.cpThread || meta.cpState}
                        <div>
                            <CheckpointDivider
                                timestamp={entry.createdAt}
                                threads={threads}
                                activeThreadId={meta.cpThread?.id || ''}
                                onSwitch={onThreadSwitch}
                                isSwitching={isSwitching}
                                isPending={meta.cpState?.isPending || false}
                                commitLabel={meta.cpState?.commitLabel || undefined}
                                commitHash={meta.cpState?.commitHash || meta.cpThread?.checkpoint_commit_hash || undefined}
                                showChanges={changesOpen(meta.cpState?.commitHash)}
                                onViewChanges={onViewChanges}
                            />
                        </div>
                    {/if}
                {/if}
                {#if entry.role === 'error'}
                    <div class="error-entry">
                        {#if entry.error?.code === 'submodules_uninitialized'}
                            <SubmoduleNotice projectId={projectId} taskId={taskId} message={entry.content} onDismiss={() => onDismissError(entry.id)} />
                        {:else}
                            <div class="error-card">
                                <div class="error-header">
                                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                        <path d="M10.29 3.86L1.82 18a2 2 0 0 0 1.71 3h16.94a2 2 0 0 0 1.71-3L13.71 3.86a2 2 0 0 0-3.42 0z"/>
                                        <line x1="12" y1="9" x2="12" y2="13"/>
                                        <line x1="12" y1="17" x2="12.01" y2="17"/>
                                    </svg>
                                    <span class="error-code">{entry.error?.code || 'error'}</span>
                                    <button class="btn-dismiss" onclick={() => onDismissError(entry.id)} title={t('chat.entries.dismissError')} aria-label={t('chat.entries.dismissError')}>
                                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                            <line x1="18" y1="6" x2="6" y2="18"/>
                                            <line x1="6" y1="6" x2="18" y2="18"/>
                                        </svg>
                                    </button>
                                </div>
                                <div class="error-message">{entry.content}</div>
                            </div>
                        {/if}
                    </div>
                {:else if entry.role === 'summarization'}
                    <div class="summarization-entry">
                        <div class="summarization-divider">
                            <div class="divider-line"></div>
                            <div class="divider-content">
                                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                    <path d="M19 21l-7-5-7 5V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2z"/>
                                </svg>
                                <span class="summarization-label">{t('chat.entries.summarized')}</span>
                            </div>
                            <div class="divider-line"></div>
                        </div>
                        <ChatMessage role="assistant" content={entry.content} {...reasoningProps(entry, entryIdx)} isStreaming={entry.isStreaming || false} isOptimistic={isOptimisticId(entry.id)} timestamp={entry.createdAt} messageId={entry.id} attachments={entry.attachments} modelName={shownModelName(entry)} toolCalls={entry.toolCalls || []} onDelete={() => onMsgDelete(entry)} isLastUserMessage={false} isFirstUserMessage={false} taskStatus={taskStatus} onNavigateTask={onNavigateTask} queued={entry.queued || false} {editDiffOverrides} onToggleEditDiff={handleEditDiffToggle} projectId={projectId} taskId={taskId} reasoningExpandedOverride={reasoningExpandedOverrides[entry.id]} onReasoningToggle={(exp) => handleReasoningToggle(entry.id, exp)} resolvedReasoningOverride={resolvedReasoningOverrides[entry.id]} onReasoningResolved={(content) => handleReasoningResolved(entry.id, content)} onEditSummary={entry.id === editableSummaryId ? (newContent) => editSummary(entry.id, newContent) : undefined} />
                    </div>
                {:else if entry.role === 'advisory'}
                    <div class="advisory-entry">
                        <div class={["advisory-card", (entry.severity === 'error') && 'advisory-error', (entry.kind === 'context_cut') && 'advisory-cut']}>
                            <div class="advisory-header">
                                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                    <polyline points="22 12 18 12 15 21 9 3 6 12 2 12"/>
                                </svg>
                                <span class="advisory-label">{advisoryLabel(entry.kind)}</span>
                            </div>
                            <div class="advisory-text">{entry.content}</div>
                        </div>
                    </div>
                {:else if entry.role === 'merge_resolution'}
                    <div class="merge-resolution-entry">
                        <div class={["merge-resolution-card", (entry.isError) && 'merge-resolution-error']}>
                            <div class="merge-resolution-header">
                                {#if entry.isError}
                                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                        <circle cx="12" cy="12" r="10"/>
                                        <line x1="15" y1="9" x2="9" y2="15"/>
                                        <line x1="9" y1="9" x2="15" y2="15"/>
                                    </svg>
                                {:else}
                                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                        <circle cx="18" cy="18" r="3"/>
                                        <circle cx="6" cy="6" r="3"/>
                                        <path d="M13 6h3a2 2 0 0 1 2 2v7"/>
                                        <line x1="6" y1="9" x2="6" y2="21"/>
                                    </svg>
                                {/if}
                                <span class="merge-resolution-label">{entry.mergeLabel || t('chat.merge.conflictsResolved')}</span>
                            </div>
                            <div class="merge-resolution-content">{entry.content}</div>
                        </div>
                    </div>
                {:else if entry.role === 'user'}
                    <div class="sticky-user-message" data-entry-idx={entryIdx} data-entry-id={entry.id} data-user-msg-first-line={turnLabel(entry.content)}>
                        <ChatMessage role={entry.role} content={entry.content} {...reasoningProps(entry, entryIdx)} isStreaming={entry.isStreaming || false} isOptimistic={isOptimisticId(entry.id)} timestamp={entry.createdAt} messageId={entry.id} attachments={entry.attachments} modelName={shownModelName(entry)} toolCalls={entry.toolCalls || []} onDelete={() => onMsgDelete(entry)} onFork={onMsgFork} onSend={onMsgSend} isLastUserMessage={meta.isLastUserMessage} isFirstUserMessage={meta.isFirstUserMessage} turnInFlight={turnInFlight} taskStatus={taskStatus} onRegenerate={entryIdx === lastEntryIdx ? () => onRegenerate(entry.id) : undefined} onNavigateTask={onNavigateTask} queued={entry.queued || false} {editDiffOverrides} onToggleEditDiff={handleEditDiffToggle} projectId={projectId} taskId={taskId} reasoningExpandedOverride={reasoningExpandedOverrides[entry.id]} onReasoningToggle={(exp) => handleReasoningToggle(entry.id, exp)} resolvedReasoningOverride={resolvedReasoningOverrides[entry.id]} onReasoningResolved={(content) => handleReasoningResolved(entry.id, content)} />
                    </div>
                {:else if entry.buildLog}
                    <div class="build-box">
                        <div class="build-box-header">
                            {#if entry.buildLog.done}
                                <svg class="build-box-icon build-box-ok" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                                    <path d="M22 11.08V12a10 10 0 1 1-5.93-9.14"/>
                                    <polyline points="22 4 12 14.01 9 11.01"/>
                                </svg>
                            {:else}
                                <span class="build-box-icon"><Spinner decorative /></span>
                            {/if}
                            <span class="build-box-title">{entry.buildLog.title}</span>
                            {#if entry.buildLog.done}
                                <span class="build-box-status">{t('chat.entries.buildDone')}</span>
                            {/if}
                        </div>
                        <div
                            class="build-box-log"
                            role="log"
                            aria-label={t('chat.entries.buildOutput')}
                            bind:this={buildLogEls[entry.id]}
                            onscroll={() => onBuildLogScroll(entry.id)}
                        >
                            {#each entry.buildLog.lines as line}
                                <div class="build-box-line">{line}</div>
                            {/each}
                            {#if entry.buildLog.lines.length === 0 && !entry.buildLog.done}
                                <div class="build-box-pending">{t('chat.entries.building')}</div>
                            {/if}
                        </div>
                    </div>
                {:else}
                    <div>
                        <ChatMessage role={entry.role} severity={entry.severity} kind={entry.kind} content={entry.content} {...reasoningProps(entry, entryIdx)} isStreaming={entry.isStreaming || false} isOptimistic={isOptimisticId(entry.id)} timestamp={entry.createdAt} messageId={entry.id} attachments={entry.attachments} modelName={shownModelName(entry)} toolCalls={entry.toolCalls || []} onDelete={entry.role === 'system' ? () => onDismissError(entry.id) : () => onMsgDelete(entry)} onFork={onMsgFork} onSend={onMsgSend} isLastUserMessage={meta.isLastUserMessage} isFirstUserMessage={meta.isFirstUserMessage} turnInFlight={turnInFlight} taskStatus={taskStatus} onRegenerate={entryIdx === lastEntryIdx ? () => onRegenerate(entry.id) : undefined} onNavigateTask={onNavigateTask} queued={entry.queued || false} {editDiffOverrides} onToggleEditDiff={handleEditDiffToggle} projectId={projectId} taskId={taskId} reasoningExpandedOverride={reasoningExpandedOverrides[entry.id]} onReasoningToggle={(exp) => handleReasoningToggle(entry.id, exp)} resolvedReasoningOverride={resolvedReasoningOverrides[entry.id]} onReasoningResolved={(content) => handleReasoningResolved(entry.id, content)} />
                    </div>
                {/if}
                </div>
            {/each}
          </div>
        </div>

        {#snippet latestFloat()}
            <button
                class="chat-jump-latest"
                onclick={handleJumpLatest}
                title={t('chat.entries.scrollToLatest')}
                aria-label={t('chat.entries.scrollToLatest')}
            >
                <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span class="chat-jump-latest-label">{t('chat.entries.latest')}</span>
            </button>
        {/snippet}

        {#snippet pendingFloat()}
            <!-- The rows on screen are this browser's own copy and the read that replaces them is still out.
                 It sits at the opposite corner from the jump button, so a reader who scrolls away while the read
                 is out gets both. -->
            <div class="chat-pending" role="status" aria-label={t('chat.entries.loading')}>
                <Spinner decorative />
            </div>
        {/snippet}

        <!-- Both floats out of the transcript's flow: a row must not move because one appeared or went. With the
             band down they float over the transcript's bottom edge; with it up they join the band's last row,
             where the sentence yields to them instead of running under them. -->
        {#snippet floats()}
            {#if historyNotice === 'pending'}
                {@render pendingFloat()}
            {/if}
            {#if !follow.atBottom && entries.length > 0}
                {@render latestFloat()}
            {/if}
        {/snippet}

        <!-- The status band: why the turn is held, and that it still works, in one row. It is mounted with the
             turn rather than with a state of it, so no frame of a turn resizes the transcript — see
             `bandInPlay` and `--chat-status-row-h`. What the row says is `waitLine` and `footerBusy`. -->
        {#if bandInPlay}
            <QueueIndicator
                showWait={waitLine}
                busy={footerBusy}
                onBusyReveal={revealFooterRun}
                {lockWait}
                {queuePosition}
                {queueEstimatedWait}
                {summarizing}
                {promptProgress}
                {retryCount}
                {retryError}
                {isAgentSelected}
                {projectId}
                {taskId}
                canPrioritize={prioritizable}
            >
                {#snippet trailing()}
                    <div class="band-trailing">{@render floats()}</div>
                {/snippet}
            </QueueIndicator>
        {:else}
            {@render floats()}
        {/if}
    {/if}
</div>

<style>
    .chat-messages-wrapper {
        flex: 1;
        position: relative;
        display: flex;
        flex-direction: column;
        min-height: 0;
        /* The pad the transcript leaves at its bottom edge for the band and the two floats, so neither takes a
           place in the flow: nothing at rest, one line of `--chat-status-row-h` above the floats' inset while a
           turn runs. `QueueIndicator.svelte` floats the band over exactly this height. */
        --chat-status-band-h: 0px;
    }
    .chat-messages-wrapper.band-up {
        --chat-status-band-h: calc(var(--chat-status-row-h) + var(--chat-float-inset));
    }
    .chat-messages {
        flex: 1;
        overflow-y: auto;
        padding: 8px 12px;
        min-height: 0;
    }
    /* The follow tracker observes the height of this wrapper to
       catch growth that fires no scroll event. */
    .chat-content {
        display: block;
        /* Where the band and the two floats live, so a turn's status never takes height from the rows above it.
           It is the turn's to occupy and not a frame's — see `bandInPlay`. */
        padding-bottom: var(--chat-status-band-h);
    }
    /* The inset ring, because the 2px offset of the global ring is clipped here. */
    .chat-messages:focus-visible {
        outline-offset: -2px;
    }
    /* Every entry stays in the DOM; the browser skips painting ones far off-screen. `auto` keeps each
       entry's last size; the estimate below serves a row never realized. A row that realizes above the
       reader moves the content under them, so the estimate is worth measuring: real rows are 98-239px,
       median 220px. Each row estimated short carries the reader ~150px back down. */
    .chat-entry {
        content-visibility: auto;
        contain-intrinsic-size: auto 220px;
    }
    /* A row another row's line hides takes no room: display:none is the only hide that `contain-intrinsic-size`
       above does not turn into reserved blank space. */
    .chat-entry.behind-line {
        display: none;
    }
    .chat-sticky-header {
        position: absolute;
        top: 0;
        left: 0;
        z-index: var(--z-sticky);
        display: flex;
        justify-content: flex-end;
        align-items: center;
        padding: 6px 12px;
        background: var(--color-surface-1);
        border-bottom: 1px solid var(--color-border);
        width: calc(100% - 14px);
        border-bottom-right-radius: var(--radius-bubble);
        /* Only its own controls take a click, so what lies under it stays reachable. */
        pointer-events: none;
    }
    /* Hidden but laid out: the sticky line is this element's measured height. */
    .chat-sticky-header.hidden-header {
        visibility: hidden;
    }
    .chat-sticky-bubble {
        display: inline-flex;
        align-items: center;
        gap: 6px;
        font-size: var(--text-sm);
        pointer-events: auto;
        color: var(--color-text-primary);
        background: color-mix(in srgb, var(--color-accent) 18%, transparent);
        border-radius: var(--radius-bubble);
        padding: 6px 12px;
        max-width: 80%;
        border: none;
        cursor: pointer;
        font: inherit;
        text-align: left;
        transition: background var(--dur-base) ease;
    }
    /* A flex item ellipsizes only with a 0 floor of its own. */
    .chat-sticky-text {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
    }
    .chat-sticky-bubble:hover {
        opacity: 1;
        background: color-mix(in srgb, var(--color-accent) 28%, transparent);
    }
    .chat-sticky-first,
    .chat-sticky-fullscreen {
        display: flex;
        pointer-events: auto;
        align-items: center;
        justify-content: center;
        width: 28px;
        height: 28px;
        padding: 0;
        margin-right: 6px;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
    }
    .chat-sticky-first:hover,
    .chat-sticky-fullscreen:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .chat-loading {
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 12px;
        padding: 48px 16px;
        color: var(--color-text-tertiary);
        text-align: center;
        height: 100%;
    }
    .chat-loading p { font-size: var(--text-base); margin: 0; font-weight: 500; }
    .history-notice {
        margin: 0;
        padding: 6px 12px;
        flex-shrink: 0;
        font-size: var(--text-xs);
        color: var(--color-warning);
        background: color-mix(in srgb, var(--color-warning) 12%, transparent);
    }
    .history-notice-retry {
        margin-left: 8px;
        padding: 0 4px;
        border: none;
        border-radius: var(--radius-sm);
        background: none;
        color: inherit;
        font: inherit;
        font-weight: 600;
        text-decoration: underline;
        cursor: pointer;
    }
    .history-notice-retry:hover {
        opacity: 1;
        background: color-mix(in srgb, var(--color-warning) 18%, transparent);
    }
    @keyframes pulse { 0%, 100% { opacity: 1; } 50% { opacity: 0.3; } }
    .error-entry {
        padding: 6px 0;
    }
    .error-card {
        background: color-mix(in srgb, var(--color-status-red) 6%, transparent);
        border: 1px solid color-mix(in srgb, var(--color-status-red) 30%, transparent);
        border-left: 3px solid var(--color-status-red);
        border-radius: var(--radius-md);
        padding: 10px 14px;
    }
    .error-header {
        display: flex;
        align-items: center;
        gap: 6px;
        margin-bottom: 4px;
        color: var(--color-status-red);
    }
    .error-header svg { flex-shrink: 0; }
    .btn-dismiss {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 18px;
        height: 18px;
        padding: 0;
        margin-left: auto;
        background: none;
        border: none;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        transition: all var(--dur-base) ease;
    }
    .btn-dismiss:hover {
        opacity: 1;
        background: color-mix(in srgb, var(--color-status-red) 15%, transparent);
        color: var(--color-status-red);
    }
    .error-code {
        font-size: var(--text-xs);
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.3px;
    }
    .error-message {
        font-size: var(--text-sm);
        color: var(--color-text-secondary);
        line-height: 1.5;
        white-space: pre-wrap;
        word-break: break-word;
    }
    .summarization-entry {
        padding: 8px 0;
    }
    .summarization-divider {
        display: flex;
        align-items: center;
        gap: 10px;
        padding: 4px 0;
    }
    .summarization-divider .divider-line {
        flex: 1;
        height: 1px;
        background: var(--color-accent);
        opacity: 0.7;
    }
    .summarization-divider .divider-content {
        display: flex;
        align-items: center;
        gap: 6px;
        flex-shrink: 0;
    }
    .summarization-label {
        font-size: var(--text-xs);
        color: var(--color-text-primary);
        opacity: 0.8;
        white-space: nowrap;
    }
    .advisory-entry {
        padding: 4px 0;
    }
    .advisory-card {
        background: color-mix(in srgb, var(--color-accent) 5%, transparent);
        border-radius: var(--radius-md);
        border-left: 3px solid var(--color-accent);
        padding: 8px 10px;
    }
    .advisory-error {
        background: color-mix(in srgb, var(--color-status-red) 6%, transparent);
        border-left-color: var(--color-status-red);
    }
    .advisory-header {
        display: flex;
        align-items: center;
        gap: 6px;
        margin-bottom: 4px;
        color: var(--color-text-muted);
    }
    .advisory-error .advisory-header { color: var(--color-status-red); }
    .advisory-label {
        font-size: var(--text-xs);
        text-transform: uppercase;
        letter-spacing: 0.04em;
    }
    .advisory-text {
        font-size: var(--text-xs);
        line-height: 1.45;
        white-space: pre-wrap;
        word-break: break-word;
        color: var(--color-text-primary);
    }
    /* The cut point of a compacted context is a transcript, so it scrolls inside its card instead of
       pushing the conversation down by its whole length. */
    .advisory-cut .advisory-text {
        max-height: 14rem;
        overflow-y: auto;
    }

    .merge-resolution-entry {
        padding: 8px 0;
    }
    .merge-resolution-card {
        background: color-mix(in srgb, var(--color-status-green) 6%, transparent);
        border-radius: var(--radius-md);
        border-left: 3px solid var(--color-status-green);
        overflow: hidden;
    }
    .merge-resolution-error {
        background: color-mix(in srgb, var(--color-status-red) 6%, transparent);
        border-left-color: var(--color-status-red);
    }
    .merge-resolution-error .merge-resolution-header,
    .merge-resolution-error .merge-resolution-label {
        color: var(--color-status-red);
    }
    .merge-resolution-header {
        display: flex;
        align-items: center;
        gap: 6px;
        padding: 8px 12px 4px;
        color: var(--color-status-green);
    }
    .merge-resolution-label {
        font-size: var(--text-xs);
        font-weight: 600;
        color: var(--color-status-green);
    }
    .merge-resolution-content {
        padding: 4px 12px 10px;
        font-size: var(--text-sm);
        color: var(--color-text-secondary);
        line-height: 1.5;
        white-space: pre-wrap;
    }

    /* Jump to latest button. It and `.chat-pending` share the content rank and own opposite bottom corners,
       so which one wins a tie is never visible. Over the transcript's bottom edge while the band is down;
       `.band-trailing` is where they go while it is up. */
    .chat-jump-latest {
        position: absolute;
        bottom: var(--chat-float-inset);
        right: var(--chat-float-inset);
        z-index: var(--z-content);
        display: flex;
        align-items: center;
        gap: 4px;
        padding: 6px 10px;
        min-width: 32px;
        min-height: 32px;
        border-radius: var(--radius-md);
        background: var(--color-surface-1);
        border: 1px solid var(--color-accent);
        color: var(--color-text-secondary);
        cursor: pointer;
        font-size: var(--text-xs);
        font-weight: 500;
        box-shadow: var(--shadow-raised);
        transition: opacity var(--dur-md) ease, transform var(--dur-md) ease, background var(--dur-base) ease;
        animation: chat-jump-latest-in var(--dur-md) ease-out;
    }
    .chat-jump-latest:hover {
        opacity: 1;
        background: color-mix(in srgb, var(--color-accent) 18%, var(--color-surface-1));
        border-color: var(--color-accent-hover);
        color: var(--color-text-primary);
    }
    .chat-jump-latest-label {
        line-height: 1;
    }
    @keyframes chat-jump-latest-in {
        from { opacity: 0; transform: translateY(8px); }
        to { opacity: 1; transform: translateY(0); }
    }

    /* The wait for a window read, floating over a transcript this browser drew from its own cache.
       Absolute rather than in the flex column: the rows above it keep their offsets while it is on screen.
       Bottom-left, where the jump button never reaches — it owns bottom-right, and it appears only once the
       reader has scrolled away from the bottom this paint pins to. */
    .chat-pending {
        position: absolute;
        bottom: var(--chat-float-inset);
        left: var(--chat-float-inset);
        z-index: var(--z-content);
        display: flex;
        padding: 7px 9px;
        border-radius: var(--radius-md);
        border: 1px solid var(--color-border);
        background: var(--color-surface-1);
        box-shadow: var(--shadow-raised);
        /* Nothing to click here, and it floats over the transcript: a click must reach the entry under it. */
        pointer-events: none;
        animation: chat-pending-in var(--dur-md) ease-out;
    }
    @keyframes chat-pending-in { from { opacity: 0; } to { opacity: 1; } }

    /* The two floats inside the band's row. There they are content the sentence yields to rather than an
       overlay over it, and everything else about them is what they are at their corner — box, shadow, entry
       animation, and `--chat-float-inset` off the edge below them — so the same control never reads as two.
       Only the position is the row's: an absolute float in a row is a float over it. `--chat-status-row-h` is
       the height of the tallest of them, so nothing is resized to fit. */
    .band-trailing {
        margin-left: auto;
        display: flex;
        align-items: center;
        gap: 8px;
        flex-shrink: 0;
        /* The row's own 16px inset would sit the pill 4px further from the edge than the corner does. */
        margin-right: -4px;
    }
    .band-trailing .chat-jump-latest,
    .band-trailing .chat-pending {
        position: static;
    }

    /* Same shape as the build log in the Sandbox config modal. */
    .build-box {
        padding: 8px 0;
        max-width: 100%;
    }
    .build-box-header {
        display: flex;
        align-items: center;
        gap: 6px;
        padding: 6px 10px;
        background: var(--color-bg-elevated);
        border: 1px solid var(--color-border);
        border-bottom: none;
        border-radius: var(--radius-sm) var(--radius-sm) 0 0;
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
    }
    .build-box-icon {
        flex-shrink: 0;
        color: var(--color-status-yellow);
    }
    .build-box-icon.build-box-ok {
        color: var(--color-status-green);
    }
    .build-box-title {
        font-weight: 500;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
    }
    .build-box-status {
        margin-left: auto;
        flex-shrink: 0;
        font-size: var(--text-2xs);
        color: var(--color-status-green);
        text-transform: uppercase;
        letter-spacing: 0.3px;
    }
    .build-box-log {
        max-height: 180px;
        overflow-y: auto;
        padding: 8px 10px;
        background: var(--color-bg-elevated);
        border: 1px solid var(--color-border);
        border-radius: 0 0 var(--radius-sm) var(--radius-sm);
        font-family: var(--font-mono);
        font-size: var(--text-xs);
        line-height: 1.5;
        color: var(--color-text-secondary);
    }
    .build-box-line {
        white-space: pre-wrap;
        word-break: break-all;
    }
    .build-box-pending {
        color: var(--color-text-tertiary);
        font-style: italic;
    }
</style>
