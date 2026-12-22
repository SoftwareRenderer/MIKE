// pending-sends.ts derives its rows from the queue. A queued message has no row on the server, so
// `offline-queue` is its only record and these rows are not remembered in the mirror. A row is named for
// the queue action, so a rebuild draws the same row instead of a second one.

import type { ChatEntry } from '$lib/types';

/** PendingSend is a send waiting in the queue, or refused by the server, reduced to what a row shows. */
export interface PendingSend {
    actionId: string;
    content: string;
    attachments?: Array<{ mimeType: string; data: string }>;
    timestamp: number;
}

/** PendingSendCopy is the notice's two sentences, passed in so this module stays free of the catalog. */
export interface PendingSendCopy {
    queued: string;
    refused: string;
}

/** PENDING_SEND_ID_PREFIX marks a row as derived from the queue, which is what a re-derive removes. */
export const PENDING_SEND_ID_PREFIX = 'queued:';

function pendingSendEntryId(actionId: string): string {
    return `${PENDING_SEND_ID_PREFIX}${actionId}`;
}

/** pendingSendEntries returns one row per send still owed a row, plus the notice that explains them. */
export function pendingSendEntries(args: {
    /** Still waiting to be applied, in the order they were written. */
    pending: PendingSend[];
    /** Dropped by the server — refused, not pending, not applied. */
    refused: PendingSend[];
    /** Action ids already on screen as an optimistic entry from this session. */
    rendered?: Iterable<string>;
    /** Row and notice ids the user dismissed here. Nothing can delete them server-side, so without this the
     * next re-derive paints the card that was just dismissed. */
    dismissed?: Iterable<string>;
    copy: PendingSendCopy;
    threadId?: string;
}): ChatEntry[] {
    const rendered = new Set(args.rendered ?? []);
    const dismissed = new Set(args.dismissed ?? []);
    const row = (send: PendingSend, waiting: boolean): ChatEntry => ({
        id: pendingSendEntryId(send.actionId),
        role: 'user',
        content: send.content,
        attachments: send.attachments,
        threadId: args.threadId,
        isStreaming: false,
        queued: waiting,
        local: true,
    });

    // A waiting send and a refused one interleave by the queue's timestamp, not by kind.
    const owed = (sends: PendingSend[], waiting: boolean) =>
        sends.filter(s => !rendered.has(s.actionId)).map(s => ({ at: s.timestamp, entry: row(s, waiting) }));
    const rows = [...owed(args.pending, true), ...owed(args.refused, false)]
        .sort((a, b) => a.at - b.at)
        .map(o => o.entry);

    const notices: ChatEntry[] = [];
    const notice = (code: 'send_queued' | 'send_refused', message: string): ChatEntry => ({
        id: `${PENDING_SEND_ID_PREFIX}notice:${code}`,
        role: 'error',
        content: message,
        isStreaming: false,
        error: { code, message },
        local: true,
    });
    if (args.pending.some(s => !rendered.has(s.actionId))) {
        notices.push(notice('send_queued', args.copy.queued));
    }
    if (args.refused.some(s => !rendered.has(s.actionId))) {
        notices.push(notice('send_refused', args.copy.refused));
    }
    return [...rows, ...notices].filter(e => !dismissed.has(e.id));
}
