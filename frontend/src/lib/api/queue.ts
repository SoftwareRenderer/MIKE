import { generateId, isAborted, registerSetHttpReachable } from './helpers';
import { QUEUE_RETRY_BASE_DELAY_MS, RECONNECT_MAX_DELAY_MS } from '$lib/constants';
import { loadQueue as loadQueueFromStorage, updateQueue as updateQueueRecord, seizeQueue, claimQueue, releaseQueue, type QueuedAction as StoredQueuedAction } from '../storage';
import { shouldReplay } from '$lib/utils/queue-ownership';
import { getBoardCache, refusedSendsCacheKey, removeBoardCache, setBoardCache, dropCachedMessage, cutCachedMessagesFrom, clearPendingCreateFilesForTask, setPendingCreateTaskId } from '../storage';
import type { PendingSend } from '../utils/pending-sends';
import type { Task } from '../types';
import { projectLifecycle, type LifecycleScope } from '$lib/utils/pause-resume';
// The endpoint calls a queued action replays live under ./raw/, and that layer never imports this one:
// the dependency between the two runs in one direction.
import { createProjectRaw, deleteProjectRaw, resetProjectStatsRaw, updateProjectRaw } from './raw/projects';
import {
    clearDoneTasksRaw,
    commitAndDoneRaw,
    createTaskRaw,
    deleteTaskMessageRaw,
    deleteTaskMessagesAfterRaw,
    deleteTaskRaw,
    dismissMemoryAlertRaw,
    moveTaskRaw,
    resumeTaskRaw,
    sendTaskMessageRaw,
    startSubtaskRaw,
    startTaskRaw,
    stopTaskRaw,
    updateTaskMessageRaw,
    updateTaskRaw,
    type SendTaskMessagePayload,
} from './raw/tasks';
import { updateConfigRaw } from './raw/config';
import { forkTaskThreadRaw, switchTaskThreadRaw } from './raw/threads';
import { finalizeCreateTask } from '../services/create-task-files';

// The stored record's type is the definition; this is the name the rest of the API layer uses.
export type { StoredQueuedAction as QueuedAction };

registerSetHttpReachable((reachable: boolean) => setHttpReachable(reachable));

// The offline queue holds write operations while the app cannot reach the server, as
// `getOfflineStatus` decides. It persists to IndexedDB, so actions survive a page refresh.

type QueuedAction = StoredQueuedAction;

type ActionType =
    | 'createTask' | 'finalizeCreateTask' | 'updateTask' | 'deleteTask' | 'moveTask'
    | 'commitAndDone' | 'clearDoneTasks' | 'dismissMemoryAlert'
    | 'startTask' | 'startSubtask' | 'stopTask' | 'resumeTask'
    | 'sendTaskMessage' | 'deleteTaskMessagesAfter'
    | 'deleteTaskMessage' | 'updateTaskMessage'
    | 'switchTaskThread' | 'forkTaskThread'
    | 'createProject' | 'updateProject' | 'deleteProject'
    | 'updateConfig' | 'resetProjectStats'


// declaredOffline records two reasons a write waits: the socket state and this app's own requests.
// Each clears only on its own evidence. An answered request says nothing about the socket, and an
// active socket says nothing about HTTP.
let declaredOffline = false;
let httpUnreachable = false;
/** replaying says a replay is in flight: writes go out with it instead of queueing behind it, and a reason raised now wins. */
let replaying = false;
// replayRetryDelayMs is the pace between two attempts of a queue whose own send failed. Each failure doubles
// it, up to `RECONNECT_MAX_DELAY_MS`, and a replay that applied everything starts at the base again.
// replayWake is that pace's alarm. An idle tab answers no request, so nothing else would end the hold.
let replayRetryDelayMs = 0;
let replayHeldUntil = 0;
let replayWake: ReturnType<typeof setTimeout> | null = null;
let actionQueue: QueuedAction[] = [];
let flushPromise: Promise<void> | null = null;

// windowId names this window. The record is per browser profile, so one window replays it and the
// others only read it. Two senders would send each write twice. utils/queue-ownership.ts holds the
// rule; storage.ts holds the record.
const windowId = generateId();
let ownsReplay = false;

/** QueueNotice is the notice windows exchange so a reader follows without polling. */
type QueueNotice = 'changed' | 'claimed' | 'released';
const queueChannel: BroadcastChannel | null = typeof BroadcastChannel === 'function'
    ? new BroadcastChannel('mike-queue')
    : null;

function announce(notice: QueueNotice): void {
    queueChannel?.postMessage({ notice, windowId });
}

/** takeReplay takes the replay from whoever holds it. The newest window sends. Two windows taking it at once
 * both write, so the read back decides, and until the other notices, one action can go out twice. */
async function takeReplay(): Promise<void> {
    ownsReplay = await seizeQueue({ windowId, takenAt: Date.now() });
    announce('claimed');
}

/** checkReplay asks the record whether this window still sends: its own name, or nobody's. Taking a record an owner let go is
 * worth announcing, or readers never learn who took it. */
async function checkReplay(): Promise<boolean> {
    const heldBefore = ownsReplay;
    ownsReplay = await claimQueue({ windowId, takenAt: Date.now() });
    if (ownsReplay && !heldBefore) announce('claimed');
    return ownsReplay;
}

/** adoptQueue re-reads the record, so a reader's pending rows and badges describe the shared queue. A window the browser
 * froze missed the notices, so the tab-return watcher asks for this on its way back. */
export async function adoptQueue(): Promise<void> {
    actionQueue = await loadQueueFromStorage();
    notifyQueueChanged();
}

/** A `claimed` ends this window's sending. Every notice is worth a re-read, and an empty record left behind by a
 * closed owner is this window's to pick up. */
queueChannel?.addEventListener('message', (event: MessageEvent) => {
    const data = event.data as { notice?: QueueNotice; windowId?: string };
    if (!data || data.windowId === windowId) return;
    if (data.notice === 'claimed') ownsReplay = false;
    void rereadAfterNotice();
});

/**
 * rereading coalesces a burst of notices into one re-read instead of re-reading once per notice.
 * A replay that applies N actions emits N notices. A notice arriving mid-read sets a second pass,
 * so the last read starts after that notice.
 */
let rereading: Promise<void> | null = null;
let rereadAgain = false;
function rereadAfterNotice(): Promise<void> {
    if (rereading) {
        rereadAgain = true;
        return rereading;
    }
    const pass = (async () => {
        do {
            rereadAgain = false;
            await adoptQueue();
            sendQueueIfReachable();
        } while (rereadAgain);
    })();
    rereading = pass;
    const done = () => { if (rereading === pass) rereading = null; };
    pass.then(done, done);
    return pass;
}

// An owner that vanished would leave the queue unsent, so it hands the record back on the way out. A page
// frozen into the back-forward cache counts as gone: it sends nothing, and nothing times a claim out.
// `docs/reconnection.md → One window replays the queue, and one record holds it`.
if (typeof window !== 'undefined') {
    window.addEventListener('pagehide', () => {
        if (!ownsReplay) return;
        ownsReplay = false;
        void releaseQueue(windowId).then(() => announce('released'));
    });
    window.addEventListener('pageshow', (event: PageTransitionEvent) => {
        // Only a restore is a return. A plain `pageshow` follows a load, and a load boots this window.
        if (!event.persisted) return;
        void returnFromCache();
    });
}

/** returnFromCache re-reads the record, then takes the replay back as the newest window. The re-read is needed:
 *  a replay sends what this window holds in memory, and other windows wrote into the record while it was
 *  frozen. */
async function returnFromCache(): Promise<void> {
    await adoptQueue();
    await takeReplay();
    sendQueueIfReachable();
}
// droppedActions are the actions the server refused outright (404, 403, …) during the most recent flush. They are out of
// the queue, so "is this task still queued?" answers no for them exactly as for an applied action.
let droppedActions: QueuedAction[] = [];

/** waitForFlush waits for any in-flight flush to complete. Resolves immediately if none. */
export async function waitForFlush(): Promise<void> {
    if (flushPromise) await flushPromise;
}

function queueLength(): number {
    return Array.isArray(actionQueue) ? actionQueue.length : 0;
}
let queueChangeCallbacks: Array<() => void> = [];
let queueFlushedCallbacks: Array<(optimisticTaskIds: string[], resolvedTasks: Map<string, any>) => void> = [];

/** getOfflineStatus says whether a write is queued instead of sent. */
export function getOfflineStatus(): boolean {
    return !replaying && (declaredOffline || httpUnreachable);
}

/** setOfflineStatus is the socket reason: the socket drops, the browser reports offline, or the boot probe gets no answer. */
export function setOfflineStatus(offline: boolean) {
    declaredOffline = offline;
    if (offline) replaying = false;
    sendQueueIfReachable();
}

/** setHttpReachable records the HTTP reason: no answer is unreachable, and any answer of any status is not. `apiFetch` is its
 * only writer, through the seam above, so a read is what releases the queue. */
function setHttpReachable(reachable: boolean) {
    httpUnreachable = !reachable;
    if (!reachable) replaying = false;
    sendQueueIfReachable();
}

/** sendQueueIfReachable sends the queue when no reason holds it and its pace is spent. The cheap checks come
 * first because a window that only reads still answers this on every reachability flip. */
function sendQueueIfReachable(probe = false) {
    if (!shouldReplay({
        hasWork: queueLength() > 0,
        held: heldForReplay(probe),
        heldUntil: replayHeldUntil,
        now: Date.now(),
    })) return;
    void startReplay(probe);
}

/** heldForReplay says whether a reason holds the queue. `probe` is the attempt the alarm makes. A probe
 *  ignores the HTTP reason: the failed send itself raised that reason, and only another send shows whether it
 *  still holds. The socket's reason holds, because only the socket releases it. */
function heldForReplay(probe: boolean): boolean {
    return probe ? declaredOffline : getOfflineStatus();
}

/** startReplay runs the one replay this window may run. The handle and the in-flight flag are taken before the record is read, so
 * a caller waiting for the queue to settle waits for that read too. */
function startReplay(probe = false): Promise<void> {
    if (!flushPromise) {
        replaying = true;
        flushPromise = replayIfOwned(probe).finally(() => {
            replaying = false;
            flushPromise = null;
        });
    }
    return flushPromise;
}

/** replayIfOwned takes the replay if the record allows it; a reader waits for the owner. */
async function replayIfOwned(probe: boolean): Promise<void> {
    try {
        if (!(await checkReplay())) return;
        if (heldForReplay(probe) || queueLength() === 0) return;
        const resolvedTasks = await doFlush(stopAtFirstTransientError);
        notifyQueueFlushed([], resolvedTasks);
    } finally {
        noteReplayDrained();
    }
}

/** onQueueChanged registers a listener for an enqueue, a drop or a flush. */
export function onQueueChanged(callback: () => void) {
    queueChangeCallbacks.push(callback);
    return () => {
        queueChangeCallbacks = queueChangeCallbacks.filter(cb => cb !== callback);
    };
}

function notifyQueueChanged() {
    for (const cb of queueChangeCallbacks) {
        try { cb(); } catch { /* ignore */ }
    }
}

/** onQueueFlushed registers a listener for the end of a flush, which gets the optimistic ids and the tasks they resolved to. */
export function onQueueFlushed(callback: (optimisticTaskIds: string[], resolvedTasks: Map<string, any>) => void): () => void {
    queueFlushedCallbacks.push(callback);
    return () => {
        queueFlushedCallbacks = queueFlushedCallbacks.filter(cb => cb !== callback);
    };
}

function notifyQueueFlushed(optimisticTaskIds: string[], resolvedTasks: Map<string, any>) {
    for (const cb of queueFlushedCallbacks) {
        try { cb(optimisticTaskIds, resolvedTasks); } catch { /* ignore */ }
    }
}

/**
 * loadQueue reads the record, then takes the replay: this window is the newest, so it sends and an older one goes quiet.
 */
export async function loadQueue(): Promise<QueuedAction[]> {
    const loaded = await loadQueueFromStorage();
    actionQueue = Array.isArray(loaded) ? loaded : [];
    await takeReplay();
    return actionQueue;
}

/** changeQueue applies a change to the shared record and keep what it now holds as this window's copy. A change is stated
 * against the record because every window shares it. */
async function changeQueue(change: (held: QueuedAction[]) => QueuedAction[]): Promise<void> {
    actionQueue = await updateQueueRecord(change, actionQueue);
    announce('changed');
    notifyQueueChanged();
}

/**
 * clearQueue drops the in-memory queue and leaves storage alone. Sign-out pairs it with
 * clearAll(): a leftover array would be written back into the emptied database by the next
 * enqueue.
 */
export function clearQueue(): void {
    actionQueue = [];
    droppedActions = [];
    notifyQueueChanged();
}

/** enqueueAction appends an action to the shared record. */
export async function enqueueAction(action: { type: ActionType; params: Record<string, any> }): Promise<QueuedAction> {
    const item: QueuedAction = {
        ...action,
        id: generateId(),
        timestamp: Date.now(),
    };
    // A fresh write about a task supersedes the last flush's verdict on it.
    if (action.params.taskId) {
        droppedActions = droppedActions.filter(a => a.params.taskId !== action.params.taskId);
    }
    // Otherwise a refused row outlives the retry that replaced it.
    if (SEND_ACTIONS.has(action.type) && action.params.projectId && action.params.taskId) {
        void clearRefusedSends(action.params.projectId, action.params.taskId);
    }
    await changeQueue(held => [...held, item]);
    return item;
}

/** getDroppedTaskIds answers the task ids whose queued write the server refused in the most recent flush. A UI that clears a
 * "queued" marker on "no longer queued" has to ask this first. */
export function getDroppedTaskIds(): Set<string> {
    const ids = new Set<string>();
    for (const action of droppedActions) {
        if (action.params.taskId) ids.add(action.params.taskId);
    }
    return ids;
}

/** getDroppedActions answers every write the server refused — the count a report needs. */
export function getDroppedActions(): QueuedAction[] {
    return [...droppedActions];
}

/** getQueuedTaskIds returns every task id a queued action names. */
export function getQueuedTaskIds(): Set<string> {
    const ids = new Set<string>();
    for (const action of actionQueue) {
        if (action.params.taskId) ids.add(action.params.taskId);
        if (action.type === 'createTask' && action.params.taskData?.id) {
            ids.add(action.params.taskData.id);
        }
        if (action.type === 'finalizeCreateTask' && action.params.clientTaskId) {
            ids.add(action.params.clientTaskId);
        }
    }
    return ids;
}

/** getQueuedDeleteTaskIds returns the task ids a queued delete names. */
export function getQueuedDeleteTaskIds(): Set<string> {
    const ids = new Set<string>();
    for (const action of actionQueue) {
        if (action.type === 'deleteTask' && action.params.taskId) {
            ids.add(action.params.taskId);
        }
    }
    return ids;
}

// The sends the queue still owes, or the server refused. `pendingSendEntries` owns how they read.

const SEND_ACTIONS: Set<string> = new Set(['sendTaskMessage']);

function isSendAction(action: QueuedAction): boolean {
    return SEND_ACTIONS.has(action.type) && !!action.params?.projectId && !!action.params?.taskId;
}

function toPendingSend(action: QueuedAction): PendingSend {
    return {
        actionId: action.id,
        content: String(action.params?.content ?? ''),
        attachments: action.params?.attachments,
        timestamp: action.timestamp,
    };
}

/** getQueuedSends answers the sends still waiting to be applied for one task, in the order they were written. */
export function getQueuedSends(projectId: string, taskId: string): PendingSend[] {
    return actionQueue
        .filter(a => isSendAction(a) && a.params.projectId === projectId && a.params.taskId === taskId)
        .map(toPendingSend);
}

/** getRefusedSends answers the sends the server refused for one task; they have left the queue, so the verdict is stored. */
export async function getRefusedSends(projectId: string, taskId: string): Promise<PendingSend[]> {
    const stored = await getBoardCache<PendingSend[]>(refusedSendsCacheKey(projectId, taskId));
    return Array.isArray(stored) ? stored : [];
}

async function recordRefusedSend(action: QueuedAction): Promise<void> {
    const key = refusedSendsCacheKey(action.params.projectId, action.params.taskId);
    const stored = await getBoardCache<PendingSend[]>(key);
    const known = Array.isArray(stored) ? stored : [];
    if (known.some(s => s.actionId === action.id)) return;
    await setBoardCache(key, [...known, toPendingSend(action)]);
}

async function clearRefusedSends(projectId: string, taskId: string): Promise<void> {
    await removeBoardCache(refusedSendsCacheKey(projectId, taskId));
}



/** isTransientError says whether a flushed action waits for a later replay. */
export function isTransientError(e: unknown): boolean {
    // A cancellation is not a transient failure. The reader stopped this request; queueing it replays
    // something they asked to stop — later, from IndexedDB, possibly after the tab is closed.
    if (isAborted(e)) return false;
    return (e as any)?.name === 'TypeError';
}

/**
 * trackResult records what one flushed action settled: a created task's real id, and the newest state of a task the
 * action returned.
 */
function trackResult(action: QueuedAction, result: any, idMap: Map<string, string>, resolvedTasks: Map<string, any>) {
    if (action.type === 'createTask' && result && action.params.taskData?.id) {
        const optId = action.params.taskData.id;
        idMap.set(optId, result.id);
        resolvedTasks.set(optId, result);
    }
    if (action.type === 'finalizeCreateTask' && result && result.id) {
        const optId = action.params.clientTaskId || action.params.taskId;
        if (optId) {
            idMap.set(optId, result.id);
            resolvedTasks.set(optId, result);
        }
        resolvedTasks.set(result.id, result);
    }
    if (result && result.id && (action.type === 'startTask' || action.type === 'moveTask' ||
        action.type === 'stopTask' || action.type === 'resumeTask' ||
        action.type === 'commitAndDone' || action.type === 'updateTask')) {
        resolvedTasks.set(result.id, result);
    }
}

/** doFlush flushes every queued action, in order.
 * @param onTransientError  Called on a retryable error; return true to stop flushing.
 */
async function doFlush(onTransientError?: (e: unknown) => boolean): Promise<Map<string, any>> {
    const idMap = new Map<string, string>();
    const resolvedTasks = new Map<string, any>();
    droppedActions = [];

    while (queueLength() > 0) {
        // A newer window took the claim: the rest of the record is its to replay.
        if (!ownsReplay) break;
        const action = actionQueue[0];
        try {
            const result = await executeQueuedAction(action, idMap);
            trackResult(action, result, idMap, resolvedTasks);
            const clientTaskId = action.type === 'createTask' ? action.params.taskData?.id : undefined;
            const realTaskId = action.type === 'createTask' && result?.id ? result.id as string : undefined;
            // Preserve the real ID for pending files and finalizations added while create was in flight.
            if (clientTaskId && realTaskId) await setPendingCreateTaskId(clientTaskId, realTaskId);
            // Remove by action ID because another window may have appended to the shared record.
            await changeQueue(held => {
                const next = held.filter(a => a.id !== action.id);
                if (!clientTaskId || !realTaskId) return next;
                return next.map(a => a.type === 'finalizeCreateTask' &&
                    (a.params.clientTaskId === clientTaskId || a.params.taskId === clientTaskId)
                    ? { ...a, params: { ...a.params, taskId: realTaskId } }
                    : a);
            });
        } catch (e: any) {
            console.error('[Queue] Failed to flush action:', action.type, e);
            if (isTransientError(e)) {
                if (onTransientError?.(e) !== false) {
                    break; // stop flushing on transient error
                }
            } else {
                // A permanent error (404, 403, …) drops this action and blocks nothing else.
                // Recorded before it leaves the queue, so the UI can say "refused" rather than
                // reading its absence as "applied".
                droppedActions.push(action);
                if (isSendAction(action)) {
                    // The verdict has to outlive the queue entry it came from.
                    await recordRefusedSend(action).catch(() => {});
                }
                await changeQueue(held => held.filter(a => a.id !== action.id));
            }
        }
    }

    return resolvedTasks;
}

/** flushQueueNow is boot's own attempt: the record goes out without waiting for the socket, through the same door as any replay. */
export async function flushQueueNow(): Promise<void> {
    if (queueLength() === 0) return;
    return startReplay();
}

/** stopAtFirstTransientError stops the replay at the first retryable error, and hold the queue before trying again; a refused action
 * is dropped by `doFlush` itself. */
function stopAtFirstTransientError() {
    replayRetryDelayMs = replayRetryDelayMs === 0
        ? QUEUE_RETRY_BASE_DELAY_MS
        : Math.min(replayRetryDelayMs * 2, RECONNECT_MAX_DELAY_MS);
    replayHeldUntil = Date.now() + replayRetryDelayMs;
    armReplayWake(replayHeldUntil);
    return true;
}

/** armReplayWake sets the one timer that ends a pace hold. A hold that only the next answered request happens
 *  to lift leaves the queue waiting on unrelated traffic. */
function armReplayWake(at: number): void {
    if (replayWake) clearTimeout(replayWake);
    replayWake = setTimeout(wakeReplay, Math.max(0, at - Date.now()));
}

/** wakeReplay is the alarm's end. The pace is spent, so the queue is attempted again under the reasons that
 *  still hold. */
function wakeReplay(): void {
    replayWake = null;
    // The timer can fire early. Clearing the hold stops an early fire from declining the attempt and leaving
    // no alarm behind.
    replayHeldUntil = 0;
    sendQueueIfReachable(true);
}

/** noteReplayDrained puts a replay that applied everything back at the base pace. */
function noteReplayDrained() {
    if (queueLength() > 0) return;
    replayRetryDelayMs = 0;
    replayHeldUntil = 0;
    if (replayWake) {
        clearTimeout(replayWake);
        replayWake = null;
    }
}

// The board cache mirrors server state, so the replay below lays the pending actions over it
// and leaves the record alone: it returns a new task array for the screen rather than writing
// the cache.

/**
 * applyQueuedActionsToBoard replays queued actions onto a copy of the cached board data.
 *
 * @param forProject  The project the list belongs to. Every board-shaped action names its own project, and
 *                    one from another project belongs to that project's board — replaying it here would add a
 *                    card that is not this project's.
 */
export function applyQueuedActionsToBoard(
    tasks: Task[],
    forProject?: string,
): Task[] {
    const optIdMap = new Map<string, string>();
    let result = tasks.map(t => ({ ...t }));
    const scopeFor = (p: Record<string, any>): LifecycleScope => ({
        affectedTaskIds: Array.isArray(p.affectedTaskIds) ? p.affectedTaskIds : undefined,
        ancestorTaskIds: Array.isArray(p.ancestorTaskIds) ? p.ancestorTaskIds : undefined,
    });

    for (const action of actionQueue) {
        const p = action.params;
        const taskId = p.taskId;
        const projectId = p.projectId;
        if (forProject && projectId && projectId !== forProject) continue;

        switch (action.type) {
            case 'createTask': {
                const taskData = p.taskData || {};
                const now = new Date().toISOString();
                const task: Task = {
                    id: taskData.id || generateId(),
                    project_id: projectId,
                    title: taskData.title || '',
                    prompt: taskData.prompt || '',
                    status: taskData.status || 'backlog',
                    execution_state: taskData.execution_state || 'idle',
                    model_name: taskData.model_name || '',
                    llama_server_url: taskData.llama_server_url || '',
                    reasoning_effort: taskData.reasoning_effort || '',
                    max_consecutive_failed_turns: taskData.max_consecutive_failed_turns ?? 5,
                    auto_commit: taskData.auto_commit ?? false,
                    auto_merge: taskData.auto_merge ?? false,
                    subtasks_auto_merge: taskData.subtasks_auto_merge ?? false,
                    operating_mode: taskData.operating_mode ?? 'act',
                    parent_task_id: taskData.parent_task_id || undefined,
                    title_generating: taskData.title_generating ?? false,
                    summarizing: taskData.summarizing ?? false,
                    current_thread_id: taskData.current_thread_id || undefined,
                    has_merge_conflict: false,
                    created_at: now,
                    updated_at: now,
                    // Never moved yet, so the new task starts at the top of its column.
                    moved_at: now,
                };

                if (!result.some(t => t.id === task.id)) result.push(task);
                optIdMap.set(task.id, task.id);
                break;
            }

            case 'finalizeCreateTask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                const task = result.find(t => t.id === resolvedId);
                if (task && p.startWhenCreated) {
                    task.status = 'in_progress';
                    task.execution_state = 'running';
                }
                break;
            }

            case 'deleteTask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                const idx = result.findIndex(t => t.id === resolvedId);
                if (idx !== -1) result.splice(idx, 1);
                break;
            }

            case 'moveTask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                const task = result.find(t => t.id === resolvedId);
                if (task?.execution_state === 'paused' && p.status === 'in_progress') {
                    result = projectLifecycle(result, resolvedId, 'resume', scopeFor(p));
                }
                const moved = result.find(t => t.id === resolvedId);
                if (moved) {
                    moved.status = p.status;
                    if (moved.execution_state === 'paused' && p.status !== 'in_progress') {
                        moved.execution_state = p.status === 'done' ? 'completed' : 'idle';
                    }
                    moved.moved_at = new Date().toISOString();
                }
                break;
            }

            case 'dismissMemoryAlert': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                const task = result.find(t => t.id === resolvedId);
                if (task) task.memory_alert_ack = p.ack;
                break;
            }

            case 'startTask':
            case 'startSubtask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                const task = result.find(t => t.id === resolvedId);
                if (task) {
                    task.status = 'in_progress';
                    task.execution_state = 'running';
                }
                break;
            }

            case 'resumeTask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                result = projectLifecycle(result, resolvedId, 'resume', scopeFor(p));
                break;
            }

            case 'stopTask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                result = projectLifecycle(result, resolvedId, 'pause', scopeFor(p));
                break;
            }

            case 'sendTaskMessage': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                result = projectLifecycle(result, resolvedId, 'send', scopeFor(p));
                break;
            }

            case 'commitAndDone': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                const task = result.find(t => t.id === resolvedId);
                if (task) task.status = 'done';
                break;
            }

            case 'clearDoneTasks': {
                for (let i = result.length - 1; i >= 0; i--) {
                    if (result[i].status === 'done') result.splice(i, 1);
                }
                break;
            }

            case 'updateTask': {
                const resolvedId = optIdMap.get(taskId) || taskId;
                if (p.taskData) {
                    const task = result.find(t => t.id === resolvedId);
                    if (task) Object.assign(task, p.taskData);
                }
                break;
            }

            // Message, project and config actions change no board row.
        }
    }

    return result;
}

/** executeQueuedAction sends one queued action, resolving optimistic task ids through idMap. */
async function executeQueuedAction(action: QueuedAction, idMap: Map<string, string>): Promise<any> {
    const p = action.params;
    const resolveId = (taskId: string) => idMap.get(taskId) || taskId;
    const taskId = resolveId(p.taskId);
    switch (action.type) {
        case 'sendTaskMessage':
            await sendTaskMessageRaw({ ...p, taskId } as SendTaskMessagePayload);
            break;
        case 'deleteTaskMessagesAfter':
            await deleteTaskMessagesAfterRaw(p.projectId, taskId, p.messageId, p.regenerate);
            await cutCachedMessagesFrom(p.projectId, taskId, p.messageId);
            break;
        case 'deleteTaskMessage':
            await deleteTaskMessageRaw(p.projectId, taskId, p.messageId);
            await dropCachedMessage(p.projectId, taskId, p.messageId);
            break;
        case 'updateTaskMessage':
            await updateTaskMessageRaw(p.projectId, taskId, p.messageId, p.content, p.attachments);
            break;
        case 'createTask':
            return createTaskRaw(p.projectId, p.taskData, p.clientToken);
        case 'finalizeCreateTask':
            return finalizeCreateTask({
                projectId: p.projectId,
                taskId,
                clientTaskId: p.clientTaskId || p.taskId,
                finalizationId: p.finalizationId,
                prompt: p.prompt,
                attachments: p.attachments,
                startWhenCreated: p.startWhenCreated === true,
            });
        case 'updateTask':
            await updateTaskRaw(p.projectId, taskId, p.taskData);
            break;
        case 'deleteTask':
            await deleteTaskRaw(p.projectId, taskId);
            await clearPendingCreateFilesForTask(p.taskId);
            await clearPendingCreateFilesForTask(taskId);
            break;
        case 'moveTask':
            await moveTaskRaw(p.projectId, taskId, p.status);
            break;
        case 'dismissMemoryAlert':
            await dismissMemoryAlertRaw(p.projectId, taskId, p.ack);
            break;
        case 'commitAndDone':
            await commitAndDoneRaw(p.projectId, taskId);
            break;
        case 'clearDoneTasks':
            await clearDoneTasksRaw(p.projectId);
            break;
        case 'startTask':
            await startTaskRaw(p.projectId, taskId);
            break;
        case 'startSubtask':
            await startSubtaskRaw(p.projectId, taskId);
            break;
        case 'stopTask':
            await stopTaskRaw(p.projectId, taskId);
            break;
        case 'resumeTask':
            await resumeTaskRaw(p.projectId, taskId);
            break;
        case 'createProject':
            await createProjectRaw(p.path, p.sandboxEnabled, p.gitUrl, p.initRepo);
            break;
        case 'updateProject':
            await updateProjectRaw(p.id, p.updates);
            break;
        case 'deleteProject':
            await deleteProjectRaw(p.id, p.deletion);
            break;
        case 'switchTaskThread':
            await switchTaskThreadRaw(p.projectId, taskId, p.threadId);
            break;
        case 'forkTaskThread':
            await forkTaskThreadRaw(p.projectId, taskId, p.fromThreadId, p.fromMessageId, p.newContent, p.attachments, p.clientToken);
            break;
        case 'updateConfig':
            await updateConfigRaw(p.config);
            break;
        case 'resetProjectStats':
            await resetProjectStatsRaw(p.projectId, p.modelName, p.providerName);
            break;
        default: {
            // _exhaustive exists because the queue is persisted: a type deleted from ActionType in a later build can still be
            // read from disk. It leaves the queue unexecuted rather than blocking the flush.
            const _exhaustive: never = action.type as never;
            console.warn('[Queue] Unknown action type:', _exhaustive);
        }
    }
}

/**
 * queueWrite enqueues an action and returns the optimistic result, tagged with the queued action's id.
 * `params` carries the write's `clientToken`, which the replay sends again — see `writeOrQueue`.
 */
export async function queueWrite<T>(type: ActionType, params: Record<string, any>, optimistic: T): Promise<T> {
    const queued = await enqueueAction({ type, params });
    return { ...optimistic, queued: true, actionId: queued.id } as T;
}

/**
 * writeOrQueue keeps the offline promise for one write: a request the server answered is answered by the server, and a request
 * nobody answered is kept and sent when the connection returns. A refusal of any status *is* an answer and goes
 * back to the caller, because a write the server refused must not come back out of IndexedDB behind the
 * person's back; a cancellation is not a failure, which is what `isTransientError` separates. Queuing from the
 * catch is safe because `apiFetch` has already opened the queue by the time the request fails.
 */
export async function writeOrQueue<T>(
    action: { type: ActionType; params: Record<string, any> },
    live: (clientToken: string) => Promise<T>,
    optimistic?: () => T,
): Promise<T> {
    // clientToken is minted before the write sets out, so the live attempt and the replay of it are one write to the server.
    // Only a send, a create and a fork are guarded by it; the rest carry it unused.
    const clientToken = generateId();
    const params = { ...action.params, clientToken };
    const keep = async (): Promise<T> =>
        optimistic === undefined
            ? await enqueueAction({ type: action.type, params }).then(() => undefined as T)
            : await queueWrite(action.type, params, optimistic());
    if (getOfflineStatus()) return keep();
    try {
        return await live(clientToken);
    } catch (e) {
        if (!isTransientError(e)) throw e;
        return keep();
    }
}
