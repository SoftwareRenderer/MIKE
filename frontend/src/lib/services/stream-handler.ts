import type { StreamEvent } from '$lib/types';
import type { DiffManifest } from '$lib/types/diff';
import type { ChatEntry, ToolCallInfo } from '$lib/types';
import { StreamState } from './stream-state.svelte';
import { resolveLiveToolCall, type LiveToolCall } from '$lib/utils/tool-call-lookup';
import { errorFromEvent, isRepeatError, type ErrorEventData } from '$lib/utils/chat-entries';
import { estimatedTokens } from '$lib/utils/reasoning-rate';
import { t } from '$lib/i18n';

/** updateContextUsed sets the used-context figure from the last prompt count plus the tokens streamed since. */
function updateContextUsed(s: typeof StreamState.prototype.state) {
    s.contextState = { ...s.contextState, used: s.lastPromptTokens + s.streamTokenCount };
}

/**
 * pointToolCallRef re-points the `activeToolCalls` ref at a resolved live tool call. It returns
 * when the ref already names that entry, so the map components derive from is replaced only when
 * its content moves.
 */
function pointToolCallRef(s: typeof StreamState.prototype.state, toolId: string, live: LiveToolCall) {
    const ref = s.activeToolCalls.get(toolId);
    if (ref && ref.entryId === live.entry.id) return;
    const next = new Map(s.activeToolCalls);
    next.set(toolId, { entryId: live.entry.id, toolCall: live.tc });
    s.activeToolCalls = next;
}

/** moveCheckpointKey re-keys a captured commit hash from a streaming entry's id to the id of the row it
 * streamed. A frame names the assistant row before the entry carries it, so a mid-turn capture is keyed
 * under the entry. */
function moveCheckpointKey(s: typeof StreamState.prototype.state, from: string, to: string | null) {
    const hash = s.checkpointCommitHashes.get(from);
    if (hash === undefined) return;
    const hashes = new Map(s.checkpointCommitHashes);
    hashes.delete(from);
    // A hash the row already carries came from its own capture, which is the newer one.
    if (to && !hashes.has(to)) hashes.set(to, hash);
    s.checkpointCommitHashes = hashes;
    s.checkpointHashesVersion++;
}

/**
 * adoptRowId gives a streaming entry the id of the row it streamed, and that row's instant. `complete`
 * names the run's last row; the count frame that closes a collapsed call names that call's, which is what
 * makes every earlier call of a multi-call run openable. A duplicate the read already drew is redundant,
 * so it goes, and its checkpoint key goes with it.
 */
function adoptRowId(s: typeof StreamState.prototype.state, entry: ChatEntry, rowId: string, createdAt?: string) {
    if (createdAt) entry.createdAt = createdAt;
    const from = entry.id;
    if (from === rowId) return;
    if (s.entries.some(e => e.id === rowId)) {
        s.entries = s.entries.filter(e => e.id !== from);
        moveCheckpointKey(s, from, null);
    } else {
        entry.id = rowId;
        // The frame naming a row is written where the row was written, so this call is over and the next
        // one opens its own entry.
        entry.isStreaming = false;
        if (s.currentAssistantId === from) s.currentAssistantId = null;
        moveCheckpointKey(s, from, rowId);
    }
}

/** unnamedStreamingEntry returns the entry a frame naming this run's assistant row belongs to: the
 * streaming one, or the one closed a moment ago. */
function unnamedStreamingEntry(s: typeof StreamState.prototype.state): ChatEntry | undefined {
    const id = [s.currentAssistantId, s.lastClosedAssistantId].find(Boolean);
    return id ? s.entries.find(e => e.id === id) : undefined;
}

/** rejectsRunFrame says whether a frame carrying a run's output may be drawn at all; `StreamState.turnEnded`
 * owns that rule. */
function rejectsRunFrame(s: typeof StreamState.prototype.state, suppressEvents: boolean): boolean {
    return suppressEvents || s.turnEnded;
}

/** Insert a stored hint by its row instant, before an unaccepted send. Equal instants keep arrival order. */
function insertHintEntry(s: typeof StreamState.prototype.state, entry: ChatEntry): void {
    const firstQueued = s.entries.findIndex(e => e.queued);
    const created = entry.createdAt ? Date.parse(entry.createdAt) : NaN;
    let insertAt = firstQueued >= 0 ? firstQueued : s.entries.length;

    if (Number.isFinite(created)) {
        const later = s.entries.findIndex((e, index) => {
            if (firstQueued >= 0 && index >= firstQueued) return false;
            return !!e.createdAt && Date.parse(e.createdAt) > created;
        });
        if (later >= 0) insertAt = later;
    }

    s.entries = [...s.entries.slice(0, insertAt), entry, ...s.entries.slice(insertAt)];
}

/** endedRunStates holds the `status` states that end a run: the client's copy of `terminalTurnStates`
 * (backend/stream/app_stream.go), which the two must keep agreeing. `cancelled` is absent — a run
 * replaced by a message keeps its own entries for the frames that answer them. */
const endedRunStates = ['stopped', 'failed', 'idle', 'completed', 'paused'];

/**
 * StreamHandlerCallbacks are the answers the component supplies: the handler never reads a task row,
 * a thread list or the screen's scroll position for itself.
 *
 * @knipignore The stream tests build the whole callbacks object.
 */
export interface StreamHandlerCallbacks {
    genId: () => string;
    scroll: (force?: boolean) => void;
    markStreaming: () => void;
    markNotStreaming: () => void;
    onRefreshDiff: (data: DiffManifest) => void;
    onThreadSwitch: () => void;
    loadHistory: (scrollAfter: boolean) => void;
    updateActiveThread: (threadId: string) => void;
    updateThreadUrl: (threadId: string) => void;
    /** runInFlight says whether a run is live for this task, as the screen reads it: the answer is the
     * task's own row, or a turn this screen is streaming. */
    runInFlight: () => boolean;
    /** onNewError reports a failure the client has not shown yet — never called for a replayed frame. */
    onNewError?: () => void;
    /** onDiverged reports that this screen threw away content no later read can redraw, so its transcript
     * is behind. */
    onDiverged?: () => void;
}

/**
 * createStreamHandler returns the handler that draws one task's stream frames. The file holds no
 * Svelte runes, so vitest imports it directly.
 */
export function createStreamHandler(stream: StreamState, cb: StreamHandlerCallbacks) {
    const { genId, scroll, markStreaming, markNotStreaming, onRefreshDiff, onThreadSwitch, loadHistory, updateActiveThread, updateThreadUrl, runInFlight, onNewError, onDiverged } = cb;
    const s = stream.state;

    // One pending scroll per frame, whatever number of token frames arrive in between.
    let scrollRaf: number | null = null;
    function scheduleScroll() {
        // requestAnimationFrame does not run in a hidden tab, so a latch set there produces one stale
        // scroll on return; the follow tracker re-pins then.
        if (scrollRaf || document.hidden) return;
        scrollRaf = requestAnimationFrame(() => {
            scrollRaf = null;
            scroll();
        });
    }

    function ensureAssistantEntry(): ChatEntry {
        const entry = stream.ensureAssistantEntry(genId);
        // Read back through the array's proxy: a new entry is handed out raw, and a write to the raw
        // object changes an entry no component renders.
        return s.entries.find((e) => e.id === entry.id) ?? entry;
    }

    // MAX_BUILD_LOG_LINES caps the lines a build/pull progress box keeps, which bounds what a long
    // build can hold in memory.
    const MAX_BUILD_LOG_LINES = 200;

    /**
     * ensureBuildLogEntry returns the in-progress build/pull progress box, creating one when none is
     * open. A completed box (done === true) is never reused — a later build opens a fresh box.
     */
    function ensureBuildLogEntry(title: string): ChatEntry {
        const active = [...s.entries].reverse().find(e => e.buildLog && !e.buildLog.done);
        if (active) return active;
        const entry: ChatEntry = {
            id: genId(), role: 'system', content: title, isStreaming: false,
            // The box has no row, so it prints no time; `openedAt` only places it among the stored rows.
            openedAt: Date.now(),
            buildLog: { title, lines: [] },
        };
        s.entries = [...s.entries, entry];
        // The last element is re-read through the reactive proxy: the raw object is not proxied, so a
        // later in-place write to it (a line pushed, the done flag) would notify no subscriber. The box
        // grows line by line on its own, so only its appearance scrolls the chat.
        scheduleScroll();
        return s.entries[s.entries.length - 1]!;
    }

    return function handleEvent(event: StreamEvent, suppressEvents: boolean) {
        switch (event.type) {
            case 'token': {
                if (rejectsRunFrame(s, suppressEvents)) break;
                stream.clearAwaiting();
                markStreaming();
                if (!s.currentAssistantId) s.streamTokenCount = 0;
                const data = event.data as { text: string };
                s.streamTokenCount += estimatedTokens(data.text.length);
                updateContextUsed(s);
                const entry = ensureAssistantEntry();
                if (!s.currentAssistantId) s.currentAssistantId = entry.id;
                entry.content += data.text;
                scheduleScroll();
                break;
            }
            case 'reasoning': {
                if (rejectsRunFrame(s, suppressEvents)) break;
                stream.clearAwaiting();
                markStreaming();
                if (!s.currentAssistantId) s.streamTokenCount = 0;
                const data = event.data as { text: string };
                s.streamTokenCount += estimatedTokens(data.text.length);
                updateContextUsed(s);
                const entry = ensureAssistantEntry();
                entry.reasoningContent = (entry.reasoningContent || '') + data.text;
                entry.hasReasoning = true;
                scheduleScroll();
                break;
            }
            case 'reasoning_progress': {
                // A collapsed turn's reasoning: the server counted it and never sent it. `chars` is
                // cumulative for the call being answered, and a replayed state frame announces the newest
                // total, never a smaller one.
                if (rejectsRunFrame(s, suppressEvents)) break;
                stream.clearAwaiting();
                markStreaming();
                if (!s.currentAssistantId) s.streamTokenCount = 0;
                const data = event.data as { chars?: number; message_id?: string; created_at?: string };
                const chars = Math.max(0, data.chars || 0);
                const entry = ensureAssistantEntry();
                const prev = entry.reasoningPending?.chars ?? 0;
                const total = Math.max(prev, chars);
                entry.hasReasoning = true;
                if (total > prev) {
                    // The estimate prices what the text would have cost the window.
                    s.streamTokenCount += Math.max(0, estimatedTokens(total) - estimatedTokens(prev));
                    updateContextUsed(s);
                }
                if (data.message_id) {
                    // The call is over and its reasoning stored: nothing is left arriving to average into a
                    // rate. The row is the reasoning's address, kept apart from the entry id, which a later
                    // `complete` renames to the run's last row.
                    entry.reasoningPending = undefined;
                    entry.reasoningRowId = data.message_id;
                    adoptRowId(s, entry, data.message_id, data.created_at);
                } else {
                    entry.reasoningPending = { chars: total };
                }
                scheduleScroll();
                break;
            }
            case 'tool_call': {
                if (rejectsRunFrame(s, suppressEvents)) break;
                stream.clearAwaiting();
                const data = event.data as { tool_id: string; tool_name: string; tool_display_name?: string; args: Record<string, unknown>; raw_args?: string; raw_args_delta?: string; sandbox?: boolean; path?: string; lines_added?: number; lines_removed?: number };
                if (!data.tool_id || data.tool_id === '') break;

                // A replay after a history reload, or an auto-answer re-broadcast, can name a tool call
                // that is not in the current assistant entry; it is updated in place, not duplicated.
                const existing = resolveLiveToolCall(s.entries, s.activeToolCalls, data.tool_id);
                if (existing) {
                    if (!existing.tc.isPending && existing.tc.result !== undefined) break;
                    // Mutate the live (proxied) tool call so subscribers are notified.
                    existing.tc.toolName = data.tool_name;
                    existing.tc.displayName = data.tool_display_name;
                    existing.tc.args = data.args || {};
                    // A frame carrying neither the argument body nor a piece of it says nothing about it;
                    // a re-broadcast of a stored tool_call row is that frame.
                    if (data.raw_args_delta) {
                        existing.tc.raw_args = (existing.tc.raw_args || '') + data.raw_args_delta;
                    } else if (data.raw_args) {
                        existing.tc.raw_args = data.raw_args;
                    }
                    existing.tc.sandbox = data.sandbox;
                    // A frame that names no file says nothing about which file this is — the known one
                    // came from the arguments as they streamed.
                    if (data.path) existing.tc.path = data.path;
                    if (data.lines_added !== undefined) existing.tc.linesAdded = data.lines_added;
                    if (data.lines_removed !== undefined) existing.tc.linesRemoved = data.lines_removed;
                    pointToolCallRef(s, data.tool_id, existing);
                    scheduleScroll();
                    break;
                }
                if (s.processedToolIds.has(data.tool_id)) break;

                // An announcement is all a card has to say the tool is running, and one can reach this screen
                // long after the run that sent it: the replay buffer keeps an unanswered call, and the
                // component's gate lifts as soon as its rows land. Refuse to start a counter no run can stop.
                if (!s.runAnnounced && !runInFlight()) break;

                let entry = s.currentAssistantId ? s.entries.find(e => e.id === s.currentAssistantId) || null : null;
                if (!entry) entry = ensureAssistantEntry();

                if (entry.content.trim() === data.tool_name && !entry.reasoningContent) entry.content = '';
                if (!entry.toolCalls) entry.toolCalls = [];

                s.processedToolIds = new Set([...s.processedToolIds, data.tool_id]);
                s.unresolvedToolIds = new Set([...s.unresolvedToolIds, data.tool_id]);
                const ci = entry.content.length;
                // A collapsed call has only the announced total to count into, and that is how much text
                // eventually arrives, so a card keeps the offset it was emitted at.
                const ri = Math.max((entry.reasoningContent || '').length, entry.reasoningPending?.chars ?? 0);
                const newTc = {
                    toolId: data.tool_id, toolName: data.tool_name, displayName: data.tool_display_name,
                    args: data.args || {}, raw_args: data.raw_args, sandbox: data.sandbox, path: data.path,
                    linesAdded: data.lines_added, linesRemoved: data.lines_removed,
                    isPending: true, startedAt: Date.now(), contentIndex: ci, reasoningIndex: ri,
                };
                entry.toolCalls = [...(entry.toolCalls || []), newTc];
                entry.isStreaming = true;
                const newActive = new Map(s.activeToolCalls);
                newActive.set(data.tool_id, { entryId: entry.id, toolCall: newTc });
                s.activeToolCalls = newActive;
                scheduleScroll();
                break;
            }
            case 'tool_result': {
                const data = event.data as { tool_id: string; success: boolean; interrupted?: boolean; output: string; duration: number; args?: Record<string, unknown>; raw_args?: string; sandbox?: boolean; path?: string; result_truncated?: boolean; original_lines?: number; original_bytes?: number; bytes_written?: number; streamed?: boolean; message_id?: string };
                const found = resolveLiveToolCall(s.entries, s.activeToolCalls, data.tool_id);
                const ref = s.activeToolCalls.get(data.tool_id);
                // Streaming can write output into a copy that a later history reload detached from
                // `entries`; those bytes are longer than the frame's preview, so they win.
                if (found && ref && ref.toolCall.result && !found.tc.result) {
                    found.tc.result = ref.toolCall.result;
                }
                const newActive = new Map(s.activeToolCalls);
                newActive.delete(data.tool_id);
                s.activeToolCalls = newActive;
                const tc: ToolCallInfo | undefined = found?.tc;
                if (tc) {
                    if (!(data.streamed && tc.result)) {
                        tc.result = data.output;
                    }
                    tc.success = data.success;
                    tc.interrupted = data.interrupted === true;
                    tc.duration = data.duration;
                    tc.isPending = false;
                    if (data.args) tc.args = data.args;
                    if (data.raw_args) tc.raw_args = data.raw_args;
                    if (data.sandbox !== undefined) tc.sandbox = data.sandbox;
                    if (data.path !== undefined) tc.path = data.path;
                    if (data.result_truncated !== undefined) tc.resultTruncated = data.result_truncated;
                    if (data.original_lines !== undefined) tc.originalLines = data.original_lines;
                    if (data.original_bytes !== undefined) tc.originalBytes = data.original_bytes;
                    if (data.bytes_written !== undefined) {
                        tc.bytesWritten = data.bytes_written;
                    } else if (tc.toolName === 'write_file') {
                        // A legacy result has no confirmed count; drop any old progress value so the
                        // card can use its saved content instead of an unconfirmed argument length.
                        delete tc.bytesWritten;
                    }
                    if (data.message_id) tc.messageId = data.message_id;
                }
                // An answer with no card to land on means the announcement went with it, and only a
                // rebuild from the stored rows can put the card back.
                const owed = !found;
                if (s.unresolvedToolIds.has(data.tool_id) !== owed) {
                    const nextOwed = new Set(s.unresolvedToolIds);
                    if (owed) nextOwed.add(data.tool_id);
                    else nextOwed.delete(data.tool_id);
                    s.unresolvedToolIds = nextOwed;
                }
                if (s.activeToolCalls.size === 0) {
                    stream.closeCurrentAssistant();
                    s.awaitingResponse = true;
                }
                scheduleScroll();
                break;
            }
            case 'tool_progress': {
                const data = event.data as { tool_id?: string; lines_added?: number; lines_removed?: number; path?: string; message_id?: string };
                const applyProgress = (toolId: string, fallback: ToolCallInfo | undefined): ToolCallInfo | undefined => {
                    const tc = resolveLiveToolCall(s.entries, s.activeToolCalls, toolId)?.tc ?? fallback;
                    if (!tc) return undefined;
                    // Write counts arrive only in tool_result, after the writer confirms the write.
                    if (data.lines_added !== undefined) tc.linesAdded = data.lines_added;
                    if (data.lines_removed !== undefined) tc.linesRemoved = data.lines_removed;
                    if (data.path) tc.path = data.path;
                    return tc;
                };
                if (data.tool_id) {
                    const tc = applyProgress(data.tool_id, s.activeToolCalls.get(data.tool_id)?.toolCall);
                    if (tc && data.message_id) tc.messageId = data.message_id;
                } else {
                    for (const [toolId, ref] of s.activeToolCalls) applyProgress(toolId, ref.toolCall);
                }
                break;
            }
            case 'tool_output': {
                const data = event.data as { tool_id: string; text: string };
                const found = resolveLiveToolCall(s.entries, s.activeToolCalls, data.tool_id);
                if (found) {
                    found.tc.result = (found.tc.result || '') + data.text;
                    pointToolCallRef(s, data.tool_id, found);
                }
                scheduleScroll();
                break;
            }
            case 'user_message': {
                const data = event.data as { id?: string; role: string; content: string; thread_id?: string; severity?: string; created_at?: string; attachments?: Array<{ mimeType: string; data: string }> };
                // Echo handling lives in the component's lastSentMessage check.
                if (data.id && s.entries.some(e => e.id === data.id)) break;
                stream.closeCurrentAssistant();
                // A new prompt starts the conversation afresh: no earlier turn's entry may be the one
                // this run's `complete` names.
                s.lastClosedAssistantId = null;
                s.entries = [...s.entries, { id: data.id || genId(), role: data.role, severity: data.severity, content: data.content, threadId: data.thread_id, isStreaming: false, createdAt: data.created_at }];
                break;
            }
            case 'complete': {
                markNotStreaming();
                s.awaitingResponse = false;
                stream.clearRetry();
                const data = event.data as { state: string; model_name: string; prompt_tokens: number; predicted_tokens: number; assistant_message_id?: string; created_at?: string };
                if (data.assistant_message_id) {
                    const entry = unnamedStreamingEntry(s);
                    if (entry) adoptRowId(s, entry, data.assistant_message_id, data.created_at);
                }
                stream.closeCurrentAssistant();
                for (const e of s.entries) {
                    if (e.role === 'assistant' && e.isStreaming) e.isStreaming = false;
                }
                if (data.prompt_tokens !== undefined) {
                    s.lastPromptTokens = data.prompt_tokens + (data.predicted_tokens || 0);
                    s.contextState = { ...s.contextState, used: s.lastPromptTokens };
                }
                const lastAssistant = [...s.entries].reverse().find(e => e.role === 'assistant' && !e.toolCalls);
                if (lastAssistant && data.predicted_tokens !== undefined) {
                    lastAssistant.stats = { model_name: data.model_name, prompt_tokens: data.prompt_tokens, predicted_tokens: data.predicted_tokens };
                }
                // The scroll is not forced: it pins to the bottom only while the reader is already
                // there, so a reader who scrolled up keeps their position.
                scroll();
                break;
            }
            case 'error': {
                const data = event.data as ErrorEventData;
                // The server stores the error before sending it and names that row in the frame, so a
                // frame already drawn must not be drawn a second time.
                if (isRepeatError(s.entries, data)) break;
                onNewError?.();
                stream.clearAwaiting();
                markNotStreaming();
                stream.closeCurrentAssistant();
                const { code, message } = errorFromEvent(data);
                // A sandbox setup failure (a Dockerfile build, for example) leaves the progress box
                // open; marking it done stops the spinner and leaves the error card standing out.
                if (code === 'setup_failed') {
                    const buildEntry = s.entries.find(e => e.buildLog && !e.buildLog.done);
                    if (buildEntry && buildEntry.buildLog) buildEntry.buildLog.done = true;
                }
                const entry: ChatEntry = { id: data.message_id || genId(), role: 'error', content: message, isStreaming: false, error: { code, message }, createdAt: data.created_at };
                s.entries = [...s.entries, entry];
                break;
            }
            case 'status': {
                const data = event.data as { state: string; activity?: string };
                if (data.state === 'pulling_image') {
                    // `activity` is the server's own status line: the 'Pulling ' prefix stripped from it
                    // is a protocol string, not copy, and stays English.
                    const imgName = data.activity?.replace('Pulling ', '') || t('chat.stream.sandboxImage');
                    ensureBuildLogEntry(t('chat.stream.pullingImage', { name: imgName }));
                } else if (data.state === 'building_image') {
                    ensureBuildLogEntry(t('chat.stream.buildingImage'));
                } else if (data.state === 'starting_container') {
                    s.entries = [...s.entries, { id: genId(), role: 'system', content: t('chat.stream.startingContainer'), isStreaming: false }];
                } else if (data.state === 'running') {
                    stream.announceRun();
                    const wasInFlight = s.currentAssistantId !== null || s.activeToolCalls.size > 0;
                    // The container has started, so any build/pull box is finished.
                    const buildEntry = s.entries.find(e => e.buildLog && !e.buildLog.done);
                    if (buildEntry && buildEntry.buildLog) buildEntry.buildLog.done = true;
                    if (s.currentAssistantId) {
                        const entry = s.entries.find(e => e.id === s.currentAssistantId);
                        if (!entry || (!entry.content && !entry.reasoningContent)) stream.closeCurrentAssistant();
                    }
                    s.activeToolCalls = new Map();
                    s.lastClosedAssistantId = null;
                    // An entry that is only an unanswered call belongs to the run this frame ends, so it
                    // goes — and its ids leave `processedToolIds` with it, or that set drops the call's
                    // next announcement. `docs/reconnection.md`.
                    const discarded: string[] = [];
                    const kept = s.entries.filter(e => {
                        const pending = e.toolCalls?.filter((tc: ToolCallInfo) => tc.isPending) ?? [];
                        if (pending.length === 0 || e.content || e.reasoningContent || pending.some(tc => !!tc.messageId)) return true;
                        discarded.push(...pending.map(tc => tc.toolId));
                        return false;
                    });
                    s.entries = kept;
                    if (discarded.length > 0) {
                        const gone = new Set(discarded);
                        s.processedToolIds = new Set([...s.processedToolIds].filter(id => !gone.has(id)));
                        // A card this screen threw away may never be answered by a row, so nothing
                        // else redraws it.
                        onDiverged?.();
                    }
                    s.queuePosition = 0;
                    s.queueEstimatedWait = 0;
                    markStreaming();
                    if (!wasInFlight) {
                        s.awaitingResponse = true;
                    }
                } else if (data.state === 'cancelled') {
                    stream.abandonInterruptedTurn();
                    markNotStreaming();
                    s.awaitingResponse = false;
                    stream.clearRetry();
                } else if (endedRunStates.includes(data.state)) {
                    stream.endOpenTurn();
                    markNotStreaming();
                }
                break;
            }
            case 'build_progress': {
                const data = event.data as { line: string };
                if (data.line) {
                    const entry = ensureBuildLogEntry(t('chat.stream.buildingImage'));
                    const log = entry.buildLog!;
                    log.lines.push(data.line);
                    if (log.lines.length > MAX_BUILD_LOG_LINES) {
                        log.lines.splice(0, log.lines.length - MAX_BUILD_LOG_LINES);
                    }
                }
                break;
            }
            case 'hint': {
                const data = event.data as { id?: string; role: string; content: string; kind?: string; severity?: string; error?: string; created_at?: string };
                if (data.content) {
                    if (data.id && s.entries.some(e => e.id === data.id)) break;
                    if (data.kind === 'retry') {
                        // The dead call is retried with the same messages, so what it streamed has no
                        // row behind it and the retry streams the answer over it.
                        stream.announceRun();
                        stream.dropAbandonedTurn();
                        s.retryCount = 1;
                        s.retryError = data.error || '';
                        s.promptProgress = 0;
                        s.awaitingResponse = true;
                    } else {
                        stream.closeCurrentAssistant();
                    }
                    // The backend row id is kept so loadHistory() dedupes against the stored row. Without
                    // `severity` and `kind` a live note is drawn differently from the reloaded row.
                    const entry: ChatEntry = { id: data.id || genId(), role: data.role, content: data.content, kind: data.kind, severity: data.severity, isStreaming: false, createdAt: data.created_at };
                    insertHintEntry(s, entry);
                }
                break;
            }
            case 'stats': {
                const data = event.data as { model_name: string; prompt_tokens: number; predicted_tokens: number; context_used?: number; context_limit?: number; context_percent?: number; cost?: number };
                if (data.prompt_tokens !== undefined && data.prompt_tokens > 0) s.lastPromptTokens = data.prompt_tokens;
                if (data.cost !== undefined && !isNaN(data.cost)) s.sessionCost = data.cost;
                if (data.predicted_tokens !== s.streamTokenCount) {
                    s.streamTokenCount = data.predicted_tokens;
                }
                // An agent adapter reports the context figure directly, which outranks the client's
                // running estimate.
                if (data.context_used !== undefined) {
                    s.contextState = { ...s.contextState, used: data.context_used };
                    if (data.context_limit !== undefined) {
                        s.contextState = { ...s.contextState, limit: data.context_limit };
                    }
                } else {
                    updateContextUsed(s);
                }
                if (s.currentAssistantId) {
                    const entry = s.entries.find(e => e.id === s.currentAssistantId);
                    if (entry) {
                        entry.stats = { model_name: data.model_name, prompt_tokens: data.prompt_tokens ?? entry.stats?.prompt_tokens ?? 0, predicted_tokens: data.predicted_tokens };
                    }
                }
                break;
            }
            case 'diff_changed': {
                onRefreshDiff(event.data as DiffManifest);
                break;
            }
            case 'thread_switch': {
                const data = event.data as { thread_id: string; task_id: string };
                updateActiveThread(data.thread_id);
                updateThreadUrl(data.thread_id);
                onThreadSwitch();
                stream.resetStreaming();
                s.entries = [];
                s.streamTokenCount = 0;
                loadHistory(true);
                break;
            }
            case 'queue': {
                const data = event.data as { position: number; estimated_wait_seconds: number };
                s.queuePosition = data.position || 0;
                s.queueEstimatedWait = data.estimated_wait_seconds || 0;
                if (s.queuePosition > 0) s.awaitingResponse = true;
                break;
            }
            case 'lock_wait': {
                // Repeated while the wait lasts, and once at the end. Either ending — the lock taken, or
                // the caller calling it off — clears the line; a lost one costs a repeat, not a spinner.
                const data = event.data as { domain?: string; waited_seconds?: number; acquired?: boolean; withdrawn?: boolean; phase?: string };
                s.lockWait = data.acquired || data.withdrawn
                    ? null
                    : { domain: data.domain || 'other', seconds: data.waited_seconds || 0, phase: data.phase };
                break;
            }
            case 'prompt_progress': {
                const data = event.data as { total: number; cache: number; processed: number; time_ms: number };
                if (data.total > 0) s.promptProgress = Math.round((data.processed / data.total) * 100);
                break;
            }
            case 'advisory': {
                // An environment note (LSP diagnostics, merge-conflict instructions): the model had to
                // see it and the person never typed it. It is drawn as a note, never as a user bubble.
                // `kind` titles the card; `severity` only decides the warning color.
                const data = event.data as { id?: string; kind?: string; severity?: string; text?: string; created_at?: string };
                if (data.id && s.entries.some(e => e.id === data.id)) break;
                stream.closeCurrentAssistant();
                const entry: ChatEntry = {
                    id: data.id || genId(),
                    role: 'advisory',
                    kind: data.kind || '',
                    content: data.text || '',
                    severity: data.severity || '',
                    isStreaming: false,
                    createdAt: data.created_at,
                };
                // Inserted before a queued message, because the server writes that row after the note's
                // row and the queued send must stay last. A summarization lands by the same rule. A cut
                // note is the exception: the stored read gives it the divider's own instant, so it belongs
                // directly after that divider even when something arrived between the frames.
                const dividerIdx = data.kind === 'context_cut' ? s.entries.findLastIndex(e => e.role === 'summarization') : -1;
                const firstQueuedIdx = s.entries.findIndex(e => e.queued);
                const insertAt = dividerIdx >= 0 ? dividerIdx + 1 : firstQueuedIdx >= 0 ? firstQueuedIdx : s.entries.length;
                s.entries = [...s.entries.slice(0, insertAt), entry, ...s.entries.slice(insertAt)];
                break;
            }
            case 'summarization': {
                const data = event.data as { id?: string; summary: string; created_at?: string; prompt_tokens?: number; predicted_tokens?: number; model_name?: string; context_used?: number };
                // The same id twice is an edit of the summary, not a second one: the row keeps its place
                // in the conversation and only its text moves.
                if (data.id && s.entries.some(e => e.id === data.id)) {
                    s.entries = s.entries.map(e => (e.id === data.id ? { ...e, content: data.summary || e.content } : e));
                    break;
                }
                const summaryEntry = {
                    id: data.id || genId(), role: 'summarization' as const, content: data.summary || t('chat.stream.summarized'),
                    isStreaming: false, createdAt: data.created_at,
                    stats: data.model_name ? { model_name: data.model_name, prompt_tokens: data.prompt_tokens ?? 0, predicted_tokens: data.predicted_tokens ?? 0 } : undefined,
                };
                // A send made during the summarization is queued; the divider goes above it.
                const firstQueuedIdx = s.entries.findIndex(e => e.queued);
                if (firstQueuedIdx >= 0) {
                    s.entries = [...s.entries.slice(0, firstQueuedIdx), summaryEntry, ...s.entries.slice(firstQueuedIdx)];
                } else {
                    s.entries = [...s.entries, summaryEntry];
                }
                // Every later `used` is rebuilt from `lastPromptTokens`, not from `contextState`, so a
                // compressed window has to move that number too.
                if (typeof data.context_used === 'number' && data.context_used > 0) {
                    s.lastPromptTokens = data.context_used;
                    s.contextState = { ...s.contextState, used: data.context_used };
                }
                break;
            }
            case 'merge_resolution': {
                const data = event.data as { id: string; conflicted_files?: string[]; summary?: string; content: string; created_at?: string; label?: string; is_error?: boolean };
                // The history read a merge triggers can answer after this frame, so the row may already
                // be drawn. A second entry with the row's id is a duplicate `each` key, not a second
                // resolution.
                if (data.id && s.entries.some(e => e.id === data.id)) break;
                const content = data.content || t('chat.merge.merged');
                // `includes('conflict')` reads the server's row text, so it stays English.
                const label = data.label || (content.includes('conflict') ? t('chat.merge.conflictsResolved') : t('chat.merge.merged'));
                s.entries = [...s.entries, { id: data.id || genId(), role: 'merge_resolution', content, mergeLabel: label, isError: data.is_error || false, isStreaming: false, createdAt: data.created_at }];
                break;
            }
            case 'git_checkpoint_pending': {
                const data = event.data as { message_id: string };
                const pending = new Set(s.pendingCheckpoints);
                pending.add(data.message_id);
                s.pendingCheckpoints = pending;
                break;
            }
            case 'git_checkpoint_complete': {
                const data = event.data as { message_id: string; commit_hash: string; label: string };
                const pending = new Set(s.pendingCheckpoints);
                pending.delete(data.message_id);
                s.pendingCheckpoints = pending;
                if (data.label) {
                    const labels = new Map(s.checkpointLabels);
                    labels.set(data.message_id, data.label);
                    s.checkpointLabels = labels;
                }
                if (data.commit_hash) {
                    const hashes = new Map(s.checkpointCommitHashes);
                    hashes.set(data.message_id, data.commit_hash);
                    let entryId = s.currentAssistantId;
                    if (!entryId) {
                        for (let i = s.entries.length - 1; i >= 0; i--) {
                            const entry = s.entries[i];
                            if (entry && entry.role === 'assistant' && entry.toolCalls && entry.toolCalls.length > 0) { entryId = entry.id; break; }
                        }
                    }
                    if (entryId) hashes.set(entryId, data.commit_hash);
                    s.checkpointCommitHashes = hashes;
                    s.checkpointHashesVersion++;
                }
                break;
            }
        }
    };
}
