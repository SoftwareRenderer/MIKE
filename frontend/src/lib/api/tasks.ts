import type { ChatTurn, MemoryAlertAckPayload, Task, TaskMessage, TaskSyncDigest } from '../types';
import { API_BASE, apiFetch, apiFetchWithin, apiError, generateId, readEventStream } from './helpers';
import { RECOVERY_READ_TIMEOUT_MS } from '$lib/constants';
import { setBoardCache, getBoardCache, messagesCacheKey, messageFullCacheKey, dropCachedMessage, cutCachedMessagesFrom } from '../storage';
import { mergeCachedRows } from '../utils/chat-window';
import { markCached } from './cache';
import { REVIEW_STATUS } from '../utils/review-notify';
import { reviewNotifier } from '../services/review-notifications.svelte';
import { getOfflineStatus, queueWrite, writeOrQueue } from './queue';
import {
    createTaskRaw,
    updateTaskRaw,
    deleteTaskRaw,
    moveTaskRaw,
    dismissMemoryAlertRaw,
    commitAndDoneRaw,
    clearDoneTasksRaw,
    initTaskRaw,
    startTaskRaw,
    startSubtaskRaw,
    stopTaskRaw,
    resumeTaskRaw,
    sendTaskMessageRaw,
    type SendResult,
    type SendTaskMessagePayload,
    deleteTaskMessagesAfterRaw,
    deleteTaskMessageRaw,
    updateTaskMessageRaw,
} from './raw/tasks';
import { t } from '$lib/i18n';
import type { LifecycleScope } from '$lib/utils/pause-resume';

function lifecycleParams(scope?: LifecycleScope): Record<string, any> {
    if (!scope) return {};
    const params: Record<string, any> = {};
    if (scope.affectedTaskIds !== undefined) params.affectedTaskIds = scope.affectedTaskIds;
    if (scope.ancestorTaskIds !== undefined) params.ancestorTaskIds = scope.ancestorTaskIds;
    return params;
}


// A write that got no answer is queued and replayed: that is `writeOrQueue` ($lib/api/queue.ts), and a function
// below that calls it does not say so again.

/**
 * createTask makes a task in a project, queued when offline. It does not go through
 * `writeOrQueue`, and the reason is the id: a create fixes its id before it sets out, so the card
 * drawn on the board and the action held in the queue are the same task — a decision
 * `CreateTaskModal` owns (docs/reconnection.md). That id is also the write's identity on the wire,
 * so a create whose answer was lost is not a second task when it is tried again.
 */
export async function createTask(projectId: string, task: Partial<Task>, clientToken = generateId()): Promise<Task> {
    if (getOfflineStatus()) {
        return await queueWrite('createTask', { projectId, taskData: task, clientToken }, { ...task, id: clientToken, status: task.status ?? 'backlog', created_at: new Date().toISOString() } as Task);
    }
    return createTaskRaw(projectId, task, clientToken);
}

export async function getTask(projectId: string, taskId: string): Promise<Task> {
    const res = await apiFetchWithin(RECOVERY_READ_TIMEOUT_MS, `${API_BASE}/projects/${projectId}/tasks/${taskId}`);
    if (!res.ok) throw await apiError(res, t('api.taskNotFound'));
    return res.json();
}

/**
 * getTaskSync asks for the digest a window reads when it comes back. It is never read from the
 * offline mirror: a stored digest would turn "could not ask" into "nothing moved".
 */
export async function getTaskSync(projectId: string, taskId: string): Promise<TaskSyncDigest> {
    const res = await apiFetchWithin(RECOVERY_READ_TIMEOUT_MS, `${API_BASE}/projects/${projectId}/tasks/${taskId}/sync`);
    if (!res.ok) throw await apiError(res, t('api.fetchTaskSync'));
    return res.json();
}

/** updateTask writes the fields a `Partial<Task>` names — title, model, settings. */
export async function updateTask(projectId: string, taskId: string, task: Partial<Task>): Promise<Task> {
    return writeOrQueue(
        { type: 'updateTask', params: { projectId, taskId, taskData: task } },
        () => updateTaskRaw(projectId, taskId, task),
        () => ({ id: taskId, ...task } as Task),
    );
}

/** deleteTask deletes a task and its worktree. */
export async function deleteTask(projectId: string, taskId: string): Promise<void> {
    await writeOrQueue({ type: 'deleteTask', params: { projectId, taskId } }, () => deleteTaskRaw(projectId, taskId));
}

/** moveTask puts a task in another column. */
export async function moveTask(projectId: string, taskId: string, status: string, scope?: LifecycleScope): Promise<Task> {
    // Every client-side move comes through here, so this is where a self-inflicted arrival is marked.
    if (status === REVIEW_STATUS) reviewNotifier.noteSelfMove(taskId);
    // moved_at is carried so a queued move still lands on top of its column offline
    return writeOrQueue(
        { type: 'moveTask', params: { projectId, taskId, status, ...lifecycleParams(scope) } },
        () => moveTaskRaw(projectId, taskId, status),
        () => ({ id: taskId, status, moved_at: new Date().toISOString() } as Task),
    );
}

/** commitAndDone commits the task's changes and moves it to Done. */
export async function commitAndDone(projectId: string, taskId: string, commitMessage?: string): Promise<Task> {
    return writeOrQueue(
        { type: 'commitAndDone', params: { projectId, taskId } },
        () => commitAndDoneRaw(projectId, taskId, commitMessage),
        () => ({ id: taskId, status: 'done', moved_at: new Date().toISOString() } as Task),
    );
}

/**
 * CommitPreviewFrame is one frame of the commit-message preview stream, with the fields that event carries.
 *
 * @knipignore The commit-dialog tests script the frames a generation sends.
 */
export type CommitPreviewFrame =
    | { event: 'metadata'; authorName: string; authorEmail: string; mergeTarget: string; publish: boolean }
    | { event: 'token'; content: string }
    | { event: 'prompt_progress'; percent: number }
    | { event: 'done'; content: string }
    | { event: 'error'; error: string };

/**
 * streamCommitPreview streams the commit message this task's changes deserve, frame by frame,
 * until the server sends its `done` or `error` frame. `signal` is the only bound on the wait:
 * generating the message is a model call, and a slow one is still the answer the dialog waits for.
 *
 * The wire events and their payloads are `writeSSE`'s in `backend/exec/merge.go`, plus the
 * `metadata` frame `HandleCommitPreviewStream` sends first. An event this function does not know
 * is skipped rather than fatal, and so is a frame whose data is not a JSON object. This stays a
 * plain `fetch` rather than `apiFetch`: a preview that never arrived costs the dialog a log line,
 * not the app's offline flag.
 */
export async function* streamCommitPreview(
    projectId: string,
    taskId: string,
    signal?: AbortSignal,
): AsyncGenerator<CommitPreviewFrame> {
    const res = await fetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/commit-preview/stream`, {
        method: 'GET',
        credentials: 'include',
        signal,
    });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);

    for await (const frame of readEventStream(res)) {
        let payload: unknown;
        try {
            payload = JSON.parse(frame.data);
        } catch {
            continue;
        }
        if (payload === null || typeof payload !== 'object') continue;
        const fields = payload as Record<string, unknown>;

        switch (frame.event) {
            case 'metadata':
                yield {
                    event: 'metadata',
                    authorName: String(fields.author_name ?? ''),
                    authorEmail: String(fields.author_email ?? ''),
                    mergeTarget: String(fields.merge_target ?? ''),
                    publish: fields.publish === true,
                };
                break;
            case 'token':
                yield { event: 'token', content: String(fields.content ?? '') };
                break;
            case 'prompt_progress':
                yield { event: 'prompt_progress', percent: Number(fields.percent ?? 0) };
                break;
            case 'done':
                yield { event: 'done', content: String(fields.content ?? '') };
                break;
            case 'error':
                yield { event: 'error', error: String(fields.error ?? '') };
                break;
        }
    }
}

/** dismissMemoryAlert dismisses this task's memory alert with the numbers it showed. */
export async function dismissMemoryAlert(projectId: string, taskId: string, ack: MemoryAlertAckPayload): Promise<Task> {
    return writeOrQueue(
        { type: 'dismissMemoryAlert', params: { projectId, taskId, ack } },
        () => dismissMemoryAlertRaw(projectId, taskId, ack),
        () => ({ id: taskId, memory_alert_ack: ack } as Task),
    );
}

/** clearDoneTasks deletes every Done task in a project. */
export async function clearDoneTasks(projectId: string): Promise<{ deleted: number }> {
    return writeOrQueue({ type: 'clearDoneTasks', params: { projectId } }, () => clearDoneTasksRaw(projectId), () => ({ deleted: 0 }));
}


/** initTask makes the task's worktree and branch without starting a turn, which opens the
 *  terminal and the file explorer before a start. The call is idempotent. */
export async function initTask(projectId: string, taskId: string): Promise<Task> {
    return initTaskRaw(projectId, taskId);
}

/** startTask creates the worktree and begins the task's first turn. */
export async function startTask(projectId: string, taskId: string): Promise<Task> {
    return writeOrQueue(
        { type: 'startTask', params: { projectId, taskId } },
        () => startTaskRaw(projectId, taskId),
        () => ({ id: taskId, status: 'in_progress' } as Task),
    );
}

/** startSubtask starts one child task. */
export async function startSubtask(projectId: string, taskId: string): Promise<Task> {
    return writeOrQueue(
        { type: 'startSubtask', params: { projectId, taskId } },
        () => startSubtaskRaw(projectId, taskId),
        () => ({ id: taskId, status: 'in_progress' } as Task),
    );
}

/** stopTask pauses a running task. */
export async function stopTask(projectId: string, taskId: string, scope?: LifecycleScope): Promise<Task> {
    return writeOrQueue(
        { type: 'stopTask', params: { projectId, taskId, ...lifecycleParams(scope) } },
        () => stopTaskRaw(projectId, taskId),
        () => ({ id: taskId, execution_state: 'paused' } as Task),
    );
}

/** resumeTask resumes a paused task. */
export async function resumeTask(projectId: string, taskId: string, scope?: LifecycleScope): Promise<Task> {
    return writeOrQueue(
        { type: 'resumeTask', params: { projectId, taskId, ...lifecycleParams(scope) } },
        () => resumeTaskRaw(projectId, taskId),
        () => ({ id: taskId, status: 'in_progress' } as Task),
    );
}


/** sendTaskMessage sends a user message and answers with its row. Lifecycle scope is queue-only metadata. */
export async function sendTaskMessage(payload: SendTaskMessagePayload, scope?: LifecycleScope): Promise<SendResult> {
    return writeOrQueue(
        { type: 'sendTaskMessage', params: { ...payload, ...lifecycleParams(scope) } },
        (clientToken) => sendTaskMessageRaw({ ...payload, clientToken }),
        () => ({ id: generateId(), role: 'user', content: payload.content }),
    );
}

/** MessageWindow is one window of a task's conversation, plus how to ask for the older rows. */
export interface MessageWindow {
    messages: TaskMessage[];
    hasMore: boolean;
    /** Cursor for the next-older window; empty when this window reaches the first row. */
    before: string;
    /** Strong ETag of the newest window; absent on older pages and cached fallbacks. */
    revision?: string;
    /** A direct `304`: the caller keeps the window it already has. */
    unchanged?: boolean;
}

/** MessageWindowQuery says how far back one read of the conversation travels, and where it stops. */
export interface MessageWindowQuery {
    before?: string;
    /** The strong ETag of the newest window, sent only while reading the newest window. */
    knownRevision?: string;
    /** The oldest row this page may answer; the rows below it are later, never skipped. */
    from?: string;
    limit?: number;
}

/** MESSAGE_JUMP_LIMIT is the widest window the messages route answers, mirroring `store.MessageWindowMax` in
 * `backend/store/messages.go`: wider is a 400. */
export const MESSAGE_JUMP_LIMIT = 25;

/** getTaskMessages reads the newest window of a task's conversation, or an older one by cursor.
 *  It always tries the network first. */
export async function getTaskMessages(
    projectId: string,
    taskId: string,
    query: MessageWindowQuery = {},
): Promise<MessageWindow> {
    const { before = '', knownRevision = '', from = '', limit = 0 } = query;
    const params = new URLSearchParams();
    if (before) params.set('before', before);
    if (from) params.set('from', from);
    if (limit) params.set('limit', String(limit));
    const suffix = params.size > 0 ? `?${params.toString()}` : '';
    // An older page is a slice of the thread: its bytes say nothing about the rows above it.
    const ifNoneMatch = before ? '' : knownRevision;
    try {
        const res = await apiFetchWithin(
            RECOVERY_READ_TIMEOUT_MS,
            `${API_BASE}/projects/${projectId}/tasks/${taskId}/messages${suffix}`,
            ifNoneMatch ? { headers: { 'If-None-Match': ifNoneMatch } } : undefined,
        );
        const revision = res.headers.get('ETag') ?? undefined;
        if (res.status === 304) {
            return { messages: [], hasMore: false, before: '', revision: revision ?? ifNoneMatch, unchanged: true };
        }
        if (!res.ok) throw await apiError(res, t('api.fetchMessages'));
        const window: MessageWindow = {
            messages: await res.json(),
            hasMore: res.headers.get('X-Messages-More') === 'true',
            before: res.headers.get('X-Messages-Before') ?? '',
            ...(revision && !before ? { revision } : {}),
        };
        // Only the newest window is cached; an older page cached on its own is what a reload would open on.
        if (!before) widenCache(projectId, taskId, window).catch(() => {});
        return window;
    } catch (e) {
        const cached = await getBoardCache<MessageWindow>(messagesCacheKey(projectId, taskId));
        if (cached) {
            return markCached({ messages: cached.messages, hasMore: cached.hasMore, before: cached.before });
        }
        throw e;
    }
}

/** getTaskMessageHead answers the conversation's opening page: its oldest answers, oldest first. The other direction from a window, so
 * it carries none of the window's contract — no `If-None-Match`, no `X-Messages-*`, no cache write and no
 * cached fallback: a page that is not the newest window is never mirrored, which is what keeps a transcript
 * with a hole in the middle out of IndexedDB. */
export async function getTaskMessageHead(
    projectId: string,
    taskId: string,
    limit = MESSAGE_JUMP_LIMIT,
): Promise<TaskMessage[]> {
    const params = new URLSearchParams({ head: '1', limit: String(limit) });
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/messages?${params}`);
    if (!res.ok) throw await apiError(res, t('api.fetchMessages'));
    return res.json();
}

/** widenCache caches a fresh window together with the rows the cache already held directly above it, so an offline
 * reload opens on the larger of the two reads. */
async function widenCache(projectId: string, taskId: string, window: MessageWindow): Promise<void> {
    const key = messagesCacheKey(projectId, taskId);
    let merged = window;
    try {
        const held = await getBoardCache<MessageWindow>(key);
        // An entry written by an older build may hold no rows array at all.
        if (Array.isArray(held?.messages)) {
            merged = { ...window, messages: mergeCachedRows(window.messages, held.messages) };
        }
    } catch {
        // A cache this browser cannot read is no reason to lose the window it read.
    }
    await setBoardCache(key, merged);
}

/** readCachedWindow answers what this browser holds of a conversation, read out of its own cache with no network attempt and no
 * failure to catch: the open path asks for it beside its read, to draw while that read is still out. It
 * carries no revision — the baseline names what a read answered, and this answered nothing. */
export async function readCachedWindow(projectId: string, taskId: string): Promise<MessageWindow | null> {
    const held = await getBoardCache<MessageWindow>(messagesCacheKey(projectId, taskId)).catch(() => null);
    if (!held || !Array.isArray(held.messages)) return null;
    return markCached({ messages: held.messages, hasMore: held.hasMore, before: held.before });
}

/** TurnPage is one page of a task's prompts, oldest first, plus how to ask for the older ones. */
export interface TurnPage {
    turns: ChatTurn[];
    hasMore: boolean;
    /** Cursor for the next-older prompts; empty when this page reaches the first prompt. */
    before: string;
}

/**
 * getTaskTurns fetches the newest prompts of a task's conversation, or older ones by cursor: a window counted in answers
 * does not hold the prompt that opened a long turn.
 *
 * Never cached - an old copy would name a message this browser has since deleted, and a caller that cannot
 * read it loses those labels, not the conversation.
 */
export async function getTaskTurns(projectId: string, taskId: string, before = ''): Promise<TurnPage> {
    const query = before ? `?before=${encodeURIComponent(before)}` : '';
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/turns${query}`);
    if (!res.ok) throw await apiError(res, t('api.fetchMessages'));
    return {
        turns: await res.json(),
        hasMore: res.headers.get('X-Turns-More') === 'true',
        before: res.headers.get('X-Turns-Before') ?? '',
    };
}

/** getTaskMessageFull reads one message with its withheld content — the reasoning text and the
 *  tool calls — through `?full=1`, and falls back to the cached copy when the read fails. */
export async function getTaskMessageFull(projectId: string, taskId: string, messageId: string): Promise<TaskMessage> {
    try {
        const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/messages/${messageId}?full=1`);
        if (!res.ok) throw await apiError(res, t('api.fetchMessage'));
        const data = await res.json();
        // The read already holds its answer; a cache write that fails costs a later reload only.
        setBoardCache(messageFullCacheKey(projectId, taskId, messageId), data).catch(() => {});
        return data;
    } catch (e) {
        const cached = await getBoardCache<TaskMessage>(messageFullCacheKey(projectId, taskId, messageId));
        if (cached) return markCached(cached);
        throw e;
    }
}

/** deleteTaskMessagesAfter deletes one message and every row after it. `regenerate` starts the model again. */
export async function deleteTaskMessagesAfter(projectId: string, taskId: string, messageId: string, regenerate = false): Promise<void> {
    await writeOrQueue(
        { type: 'deleteTaskMessagesAfter', params: { projectId, taskId, messageId, regenerate } },
        async () => {
            await deleteTaskMessagesAfterRaw(projectId, taskId, messageId, regenerate);
            await cutCachedMessagesFrom(projectId, taskId, messageId);
        },
    );
}

/** deleteTaskMessage deletes one message and leaves the rows after it in place. */
export async function deleteTaskMessage(projectId: string, taskId: string, messageId: string): Promise<void> {
    await writeOrQueue(
        { type: 'deleteTaskMessage', params: { projectId, taskId, messageId } },
        async () => {
            await deleteTaskMessageRaw(projectId, taskId, messageId);
            await dropCachedMessage(projectId, taskId, messageId);
        },
    );
}

/** checkMessageDelete answers what a deletion takes with it: a fork branch, and the files the deleted turns produced (the worktree is
 * rewound to the state the remaining conversation describes). */
export async function checkMessageDelete(projectId: string, taskId: string, messageId: string): Promise<{ will_delete_branch: boolean; branch_name: string; resets_files: boolean }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/messages/${messageId}`);
    if (!res.ok) throw await apiError(res, t('api.checkMessageDelete'));
    return res.json();
}

/** updateTaskMessage edits one message. `attachments` is the tray the editor holds: given,
 *  it replaces the row's pictures — an empty one clears them; omitted, the row keeps its own. */
export async function updateTaskMessage(projectId: string, taskId: string, messageId: string, content: string, attachments?: Array<{ mimeType: string; data: string }>): Promise<void> {
    await writeOrQueue(
        { type: 'updateTaskMessage', params: { projectId, taskId, messageId, content, attachments } },
        () => updateTaskMessageRaw(projectId, taskId, messageId, content, attachments),
    );
}

/** summarizeTask asks the server to summarize this task's conversation now. `signal` cancels the wait. */
export async function summarizeTask(projectId: string, taskId: string, signal?: AbortSignal): Promise<{ summary: string; old_count: number; new_count: number }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/summarize`, { method: 'POST', signal });
    if (!res.ok) throw await apiError(res, t('api.summarizeTask'));
    return res.json();
}

/** compactTask asks a Pi agent to compact its own context. Only a Pi task answers. */
export async function compactTask(projectId: string, taskId: string): Promise<{ status: string; summary: string }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/compact`, { method: 'POST' });
    if (!res.ok) throw await apiError(res, t('api.compactTask'));
    return res.json();
}

/**
 * prioritizeTask puts this task first in the provider queue it waits in for a running-task slot.
 * False means it is not waiting there — it holds its slot already, or waits on a queue no click
 * reorders. The write is not queued for replay: a reorder of a queue this server keeps in memory
 * is worth nothing after a restart.
 */
export async function prioritizeTask(projectId: string, taskId: string): Promise<boolean> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/prioritize`, { method: 'POST' });
    if (!res.ok) throw await apiError(res, t('api.prioritizeTask'));
    const body = (await res.json()) as { promoted?: boolean };
    return body.promoted === true;
}
