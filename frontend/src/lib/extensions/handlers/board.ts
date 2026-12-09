/**
 * Handlers for the `board` capabilities — an extension's button in a board column header.
 *
 * `board.columnButtonClick` and `board.removeColumnButton` are not grantable on their own: clicking or
 * removing a button is intrinsic to having created it, so `channel.ts` grants them with
 * `board.addColumnButton`. The host builds the button, its accessible name and its place in the row; the
 * frame contributes two strings and never markup.
 */
import type { CapabilityDef, HostContext } from '../types';
import { BOARD_COLUMNS } from '$lib/constants/columns';

export const CAP_BOARD_ADD_COLUMN_BUTTON = 'board.addColumnButton';
export const CAP_BOARD_REMOVE_COLUMN_BUTTON = 'board.removeColumnButton';
export const CAP_BOARD_COLUMN_BUTTON_CLICK = 'board.columnButtonClick';

/** How many buttons one extension may hold in one column.
 *
 * @knipignore The per-extension budget test fills it and adds one more.
 */
export const MAX_COLUMN_BUTTONS_PER_EXTENSION = 8;

/**
 * How many buttons one column header holds across every extension. The column's own count, add and
 * clear controls have to stay reachable.
 *
 * @knipignore The shared-row test fills this budget and adds one more.
 */
export const MAX_COLUMN_BUTTONS_TOTAL = 12;

/** Longest label the header row carries; the column's own controls sit in that row too.
 *
 * @knipignore The label test adds one character past it and reads the bound back.
 */
export const MAX_COLUMN_BUTTON_LABEL = 40;

/** What a press hands the frame: the tasks the column shows, so it has ids to act on without a read. */
export interface ColumnTaskSummary {
    id: string;
    title: string;
    status: string;
    execution_state: string;
}

/** Rows one press may carry. The payload is posted to the frame, so the bound is applied before it is
 *  built.
 *
 * @knipignore The payload test publishes more rows than this and reads the bound back.
 */
export const MAX_COLUMN_TASK_SUMMARIES = 200;
/** Longest title among the rows one press may carry.
 *
 * @knipignore The payload test publishes a longer title than this and reads the bound back.
 */
export const MAX_TASK_TITLE = 120;

// What each board published per column, keyed by the frame's anchor, so a press answers for the column
// it came from and the frame never asks for the board it is standing on.
const publishedTasks = new Map<HTMLElement | null, Map<string, { tasks: ColumnTaskSummary[]; total: number }>>();

/** Called by the board whenever a column's contents change. `total` records the column's real count,
 *  so a payload bounded by the two caps above is not read as the whole column. */
export function publishColumnTasks(anchor: HTMLElement | null, columnId: string, tasks: ColumnTaskSummary[]): void {
    let byColumn = publishedTasks.get(anchor);
    if (!byColumn) {
        byColumn = new Map();
        publishedTasks.set(anchor, byColumn);
    }
    byColumn.set(columnId, {
        total: tasks.length,
        tasks: tasks.slice(0, MAX_COLUMN_TASK_SUMMARIES).map(t => ({
            id: t.id,
            title: (t.title || '').slice(0, MAX_TASK_TITLE),
            status: t.status,
            execution_state: t.execution_state,
        })),
    });
}

/** Called when the board unmounts, so a stale board answers no press. */
export function forgetPublishedTasks(anchor: HTMLElement | null): void {
    publishedTasks.delete(anchor);
}

/**
 * The task ids this board published to the frame mounted at `anchor`. A conversation read is allowed for
 * one of these and no other, so a frame reads the task its own button was pressed over.
 */
export function publishedTaskIds(anchor: HTMLElement | null): Set<string> {
    const ids = new Set<string>();
    for (const entry of publishedTasks.get(anchor)?.values() ?? []) {
        for (const t of entry.tasks) ids.add(t.id);
    }
    return ids;
}

function tasksFor(anchor: HTMLElement | null, columnId: string): { tasks: ColumnTaskSummary[]; total: number } {
    return publishedTasks.get(anchor)?.get(columnId) ?? { tasks: [], total: 0 };
}

// Buttons by `${extensionId}:${columnId}:${buttonId}`, one per anchor: two boards open at once each own
// their copy of the same button.
const columnButtons = new Map<string, Map<HTMLElement | null, HTMLButtonElement>>();

function buttonKey(extensionId: string, columnId: string, id: string): string {
    return `${extensionId}:${columnId}:${id}`;
}

function ownedButtonIds(extensionId: string, columnId: string, anchor: HTMLElement | null): string[] {
    const prefix = `${extensionId}:${columnId}:`;
    const ids: string[] = [];
    for (const [key, anchors] of columnButtons) {
        if (!key.startsWith(prefix) || !anchors.has(anchor)) continue;
        ids.push(key.slice(prefix.length));
    }
    return ids;
}

/** Buttons in `columnId` of this board, however many extensions contributed them. */
function totalButtons(columnId: string, anchor: HTMLElement | null): number {
    let n = 0;
    for (const [key, anchors] of columnButtons) {
        if (key.split(':')[1] === columnId && anchors.has(anchor)) n++;
    }
    return n;
}

/** The element of `columnId` in the board this frame was mounted in. A column the board does not render
 *  is refused, so no id reaches the DOM that `BOARD_COLUMNS` does not name. */
function columnEl(ctx: HostContext, columnId: string): HTMLElement {
    if (!BOARD_COLUMNS.some(c => c.id === columnId)) {
        throw new Error(`board.addColumnButton: ${JSON.stringify(columnId)} is not a board column`);
    }
    const board = ctx.anchor?.closest('.board');
    if (!(board instanceof HTMLElement)) throw new Error('board.addColumnButton: no board mounted');
    // Compared through `dataset`, not a selector: `columnId` came from the frame, and a `"` in a
    // selector string would end the attribute value and drive the selector.
    const el = Array.from(board.querySelectorAll<HTMLElement>('[data-column-id]'))
        .find(c => c.dataset.columnId === columnId);
    if (!el) throw new Error(`board.addColumnButton: column ${JSON.stringify(columnId)} is not on this board`);
    return el;
}

function addColumnButton(ctx: HostContext, args: { id: string; columnId: string; label: string }): void {
    if (!args?.id) throw new Error('board.addColumnButton: id is required');
    const columnId = String(args.columnId);
    const label = String(args.label);
    // The label is checked before the row is touched, so a refused update leaves the button it was
    // replacing in place.
    if (label.length > MAX_COLUMN_BUTTON_LABEL) {
        throw new Error(`board.addColumnButton: label is longer than ${MAX_COLUMN_BUTTON_LABEL} characters`);
    }
    const column = columnEl(ctx, columnId);
    const right = column.querySelector<HTMLElement>('.header-right');
    if (!right) throw new Error('board.addColumnButton: column header not found');

    const anchor = ctx.anchor ?? null;
    // An update re-declares an id this extension already owns in this column; only a new one is counted
    // against the two budgets.
    const owned = ownedButtonIds(ctx.extensionId, columnId, anchor);
    if (!owned.includes(args.id)) {
        if (owned.length >= MAX_COLUMN_BUTTONS_PER_EXTENSION) {
            throw new Error(
                `too many board column buttons (max ${MAX_COLUMN_BUTTONS_PER_EXTENSION} per extension per column)`,
            );
        }
        if (totalButtons(columnId, anchor) >= MAX_COLUMN_BUTTONS_TOTAL) {
            throw new Error(
                `too many board column buttons (max ${MAX_COLUMN_BUTTONS_TOTAL} per column across extensions)`,
            );
        }
    }

    const key = buttonKey(ctx.extensionId, columnId, args.id);
    let anchors = columnButtons.get(key);
    if (!anchors) {
        anchors = new Map();
        columnButtons.set(key, anchors);
    }
    const prev = anchors.get(anchor);
    // An update keeps the button's place: renaming must not re-rank the row.
    const ref = prev?.nextSibling ?? right.querySelector('button.clear-btn');
    prev?.remove();

    const btn = document.createElement('button');
    btn.type = 'button';
    // `.ext-column-btn` is styled by Column.svelte as a `:global()` rule, the way EditorFooter styles
    // `.ext-footer-btn`: a scoped class cannot reach DOM injected outside the component.
    btn.className = 'ext-column-btn';
    btn.dataset.extColumnBtn = args.id;
    btn.dataset.extColumnExt = ctx.extensionId;
    btn.textContent = label;
    // Without the owner in the name, two extensions' buttons in one row are indistinguishable.
    const name = `${label} (${ctx.extensionName})`;
    btn.title = name;
    btn.setAttribute('aria-label', name);
    btn.addEventListener('click', () => {
        // Built at the press, so it carries the column as it stands then.
        ctx.sendEvent(CAP_BOARD_COLUMN_BUTTON_CLICK, { id: args.id, columnId, ...tasksFor(anchor, columnId) });
    });

    // Left of the column's clear icon, or at the end of the row when it is not rendered.
    right.insertBefore(btn, ref ?? null);

    anchors.set(anchor, btn);
}

/** Removing an absent button is a no-op. */
function removeColumnButton(ctx: HostContext, args: { id: string; columnId: string }): void {
    if (!args?.id) return;
    const key = buttonKey(ctx.extensionId, String(args.columnId), args.id);
    const anchors = columnButtons.get(key);
    const anchor = ctx.anchor ?? null;
    anchors?.get(anchor)?.remove();
    anchors?.delete(anchor);
    if (anchors?.size === 0) columnButtons.delete(key);
}

/**
 * Remove every column button an extension registered. The host calls this when the extension's channel
 * is destroyed, so a button never outlives the frame that made it.
 */
export function cleanupColumnButtons(extensionId: string, anchor?: HTMLElement | null): void {
    const prefix = `${extensionId}:`;
    for (const [key, anchors] of columnButtons) {
        if (!key.startsWith(prefix)) continue;
        if (anchor) {
            anchors.get(anchor)?.remove();
            anchors.delete(anchor);
            if (anchors.size === 0) columnButtons.delete(key);
        } else {
            for (const btn of anchors.values()) btn.remove();
            columnButtons.delete(key);
        }
    }
}

export const boardCapabilities: Record<string, CapabilityDef> = {
    [CAP_BOARD_ADD_COLUMN_BUTTON]: {
        kind: 'call',
        argsSchema: { id: 'string', columnId: 'string', label: 'string' },
        handler: addColumnButton,
    },
    [CAP_BOARD_REMOVE_COLUMN_BUTTON]: {
        kind: 'call',
        argsSchema: { id: 'string', columnId: 'string' },
        handler: removeColumnButton,
    },
    [CAP_BOARD_COLUMN_BUTTON_CLICK]: { kind: 'event' },
};
