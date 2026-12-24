import type { Task } from '$lib/types';
import { t } from '$lib/i18n';
import {
    clearPendingCreateFiles,
    loadPendingCreateFileBatch,
    setPendingCreateTaskId,
    type DraftAttachment,
} from '$lib/storage';
import {
    getTaskMessageHeadRaw,
    getTaskRaw,
    initTaskRaw,
    startTaskRaw,
    updateTaskMessageRaw,
    updateTaskRaw,
} from '$lib/api/raw/tasks';
import { uploadTaskFile } from '$lib/api/task-upload';
import { taskIsInFlight } from '$lib/utils/task-utils';

export interface FinalizeCreateTaskParams {
    projectId: string;
    /** Server task ID, or the optimistic ID resolved by the queue. */
    taskId: string;
    /** IndexedDB key; remains the optimistic ID after creation. */
    clientTaskId: string;
    /** Stable retry identity across live attempts and queue replays. */
    finalizationId: string;
    prompt: string;
    attachments?: DraftAttachment[];
    startWhenCreated?: boolean;
}

/** Upload deferred files and update the opening prompt before the optional start. */
export async function finalizeCreateTask(params: FinalizeCreateTaskParams): Promise<Task> {
    const batch = await loadPendingCreateFileBatch(params.clientTaskId);
    if (!batch || batch.files.length === 0) {
        throw new Error(t('attachments.pendingFilesMissing'));
    }

    await setPendingCreateTaskId(params.clientTaskId, params.taskId);
    await initTaskRaw(params.projectId, params.taskId);

    const uploaded: string[] = [];
    for (const pending of batch.files) {
        const uploadId = `${params.finalizationId}:${pending.id}`;
        const path = await uploadTaskFile(params.projectId, params.taskId, pending.file, undefined, uploadId);
        uploaded.push(t('attachments.uploadedFile', { name: pending.name, path }));
    }

    const content = [params.prompt.trim(), ...uploaded].join('\n\n');
    const opening = await getTaskMessageHeadRaw(params.projectId, params.taskId);
    const initialMessage = opening.find(message => message.role === 'user');
    if (!initialMessage) throw new Error(t('attachments.initialMessageMissing'));

    const updated = await updateTaskRaw(params.projectId, params.taskId, { prompt: content });
    await updateTaskMessageRaw(
        params.projectId,
        params.taskId,
        initialMessage.id,
        content,
        params.attachments,
    );

    // Start last so a failed start leaves the files and prompt retryable.
    // Read first to avoid retrying a start whose response was lost; fetch the task again if start returns a subtask.
    let result = updated;
    if (params.startWhenCreated) {
        const current = await getTaskRaw(params.projectId, params.taskId);
        if (taskIsInFlight(current.execution_state)) {
            result = current;
        } else {
            const started = await startTaskRaw(params.projectId, params.taskId);
            result = started.id === params.taskId ? started : await getTaskRaw(params.projectId, params.taskId);
        }
    }
    await clearPendingCreateFiles(params.clientTaskId);
    return result;
}
