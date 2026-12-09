/**
 * Handlers for the `chat` capability — reading a conversation an extension was pointed at.
 *
 * The messages route answers 25 rows at a time (`store.MessageWindowMax`), so a conversation is a walk.
 * The walk is bounded twice: past the row ceiling or the byte ceiling the read is refused outright,
 * because a partial transcript handed over as the whole thing is the worse answer.
 *
 * The task is never a free argument: it is the task the mount was opened on, or one the host handed this
 * frame when its button was pressed.
 */
import type { CapabilityDef, HostContext } from '../types';
import { getTaskMessages, MESSAGE_JUMP_LIMIT } from '$lib/api';
import type { TaskMessage } from '$lib/types';
import { publishedTaskIds } from './board';

export const CAP_CHAT_GET_ROWS = 'chat.getRows';

/**
 * Rows one read may return, and the JSON bytes they may occupy.
 *
 * @knipignore The ceiling tests read one row and one byte past each.
 */
export const MAX_CHAT_ROWS = 1000;
/** @knipignore The byte-ceiling test fills one window past it. */
export const MAX_CHAT_BYTES = 2 * 1024 * 1024;

async function getRows(
    ctx: HostContext,
    args: { taskId: string },
): Promise<{ rows: TaskMessage[] }> {
    const projectId = String(ctx.context?.projectId ?? '');
    if (!projectId) throw new Error('chat.getRows: this mount names no project');
    const taskId = String(args?.taskId ?? '');
    if (!taskId) throw new Error('chat.getRows: taskId is required');

    const own = ctx.context?.taskId ? String(ctx.context.taskId) : '';
    if (taskId !== own && !publishedTaskIds(ctx.anchor ?? null).has(taskId)) {
        throw new Error('chat.getRows: that task was not offered to this extension');
    }

    const rows: TaskMessage[] = [];
    let before = '';
    let bytes = 0;
    for (;;) {
        const page = await getTaskMessages(projectId, taskId, { limit: MESSAGE_JUMP_LIMIT, before });
        const pageRows = page.messages ?? [];
        rows.push(...pageRows);
        // Each page is priced as it lands: an answer never exceeds either ceiling, and a crossed one
        // stops the walk.
        if (rows.length > MAX_CHAT_ROWS) {
            throw new Error(`chat.getRows: the conversation is over ${MAX_CHAT_ROWS} rows`);
        }
        bytes += JSON.stringify(pageRows).length;
        if (bytes > MAX_CHAT_BYTES) {
            throw new Error(`chat.getRows: the conversation is over ${MAX_CHAT_BYTES} bytes`);
        }
        if (!page.hasMore || !page.before || !pageRows.length) break;
        before = page.before;
    }
    return { rows };
}

export const chatCapabilities: Record<string, CapabilityDef> = {
    [CAP_CHAT_GET_ROWS]: {
        kind: 'call',
        argsSchema: { taskId: 'string' },
        handler: getRows,
    },
};
