import type { MessageKey } from '$lib/i18n';

// =============================================================================
// The board's columns — the ids, their order, their copy and their colours
//
// One table, read by the board, the task view's overview sections and the bulk-move menu. `id` is
// data: compared, persisted, sent to the API, and the value `types.ParseStatus` accepts server-side,
// where a column these four do not name is refused so no row lands on a column no screen can show.
// `labelKey` is copy, resolved by the reader. The colours are `app.css` custom properties, named
// here and declared there.
//
// Kept out of `./index` for the reason that file states: it names catalog keys.
// =============================================================================

export interface BoardColumn {
    id: string;
    labelKey: MessageKey;
    color: string;
}

/** The board's columns, in board order. */
export const BOARD_COLUMNS: readonly BoardColumn[] = [
    { id: 'backlog', labelKey: 'board.column.backlog', color: 'var(--color-column-backlog)' },
    { id: 'in_progress', labelKey: 'board.column.inProgress', color: 'var(--color-column-in-progress)' },
    { id: 'review', labelKey: 'board.column.review', color: 'var(--color-column-review)' },
    { id: 'done', labelKey: 'board.column.done', color: 'var(--color-column-done)' },
];
