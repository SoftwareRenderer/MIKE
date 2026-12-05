/** The "Focus on messages" fold: which row draws a turn's one line, and what that line counts. */

import { TURN_ENDING_TOOLS } from './chat-layout';
import type { ToolCallInfo } from '$lib/types';

export interface FoldEntry {
    id: string;
    role?: string;
    isStreaming?: boolean;
    content?: string;
    hasReasoning?: boolean;
    reasoningContent?: string;
    reasoningPending?: { chars: number };
    toolCalls?: ToolCallInfo[];
}

/**
 * FoldRow is one row's share of a fold. `headId` keys the open state, so clicking the line opens the whole
 * run. Only the row with `drawsLine` carries the figures; the others exist so a click can show them.
 */
export interface FoldRow {
    headId: string;
    drawsLine: boolean;
    /** Nothing of this row shows: the run's line is shut and another row draws it. */
    hidden: boolean;
    /** The calls of this row that keep a card — see TURN_ENDING_TOOLS. */
    shown: ToolCallInfo[];
    count: number;
    /** Every call of the run, the ones with a card of their own included. */
    toolCalls: ToolCallInfo[];
    reasoningChars: number;
    /** The run is producing what the line hides. */
    working: boolean;
}

/** OwnFold is one row's fold before runs are formed. */
interface OwnFold {
    count: number;
    shown: ToolCallInfo[];
    working: boolean;
    /** The row would show nothing but what the line hides. */
    activity: boolean;
}

/**
 * foldRows returns what each row shows, or null where there is nothing to fold. Consecutive activity rows —
 * tool calls and reasoning with no message of their own — share one line, and the first of them draws it: five
 * calls in a row read `5 tools used` once. The head stays the first row while the run grows, so the line's rate
 * keeps averaging one wait. `runIsOpen` answers whether the reader opened that run, the only reason a row
 * behind the line shows at all.
 */
export function foldRows(entries: FoldEntry[], runIsOpen: (headId: string) => boolean): (FoldRow | null)[] {
    const own = entries.map(ownFold);
    const rows: (FoldRow | null)[] = entries.map(() => null);
    let start = -1;
    const closeRun = (end: number) => {
        if (start < 0) return;
        const headId = entries[start].id;
        const hidden = !runIsOpen(headId);
        for (let i = start; i < end; i++) {
            rows[i] = i === start ? runHead(entries, own, start, end) : behindLine(headId, hidden);
        }
        start = -1;
    };

    for (let i = 0; i < entries.length; i++) {
        const fold = own[i];
        if (!fold) {
            closeRun(i);
            continue;
        }
        if (fold.activity) {
            if (start < 0) start = i;
            continue;
        }
        // A bubble or a question card is content: this row draws its own line.
        closeRun(i);
        rows[i] = {
            headId: entries[i].id, drawsLine: true, hidden: false, shown: fold.shown, count: fold.count,
            toolCalls: entries[i].toolCalls ?? [], reasoningChars: foldReasoningChars(entries[i]), working: fold.working,
        };
    }
    closeRun(entries.length);
    return rows;
}

/** runHead builds the row that draws the line for a run: it holds every call and reasoning character behind it. */
function runHead(entries: FoldEntry[], own: (OwnFold | null)[], start: number, end: number): FoldRow {
    const toolCalls: ToolCallInfo[] = [];
    let count = 0;
    let reasoningChars = 0;
    let working = false;
    for (let i = start; i < end; i++) {
        toolCalls.push(...(entries[i].toolCalls ?? []));
        count += own[i]!.count;
        reasoningChars += foldReasoningChars(entries[i]);
        working = working || own[i]!.working;
    }
    return { headId: entries[start].id, drawsLine: true, hidden: false, shown: [], count, toolCalls, reasoningChars, working };
}

/**
 * workingRunForFooter returns the run whose producing row the line under the conversation shows, or null. One
 * place for that row means it never moves while a turn runs.
 *
 * The run is the newest one that draws its own line, is producing, is shut, and has a count. Two runs keep the
 * row inside their own line, because there the row is the way back: a line with no count holds nothing else, and
 * an open run shows the cards the row belongs beside.
 */
export function workingRunForFooter(rows: (FoldRow | null)[], runIsOpen: (headId: string) => boolean): FoldRow | null {
    for (let i = rows.length - 1; i >= 0; i--) {
        const row = rows[i];
        if (!row?.drawsLine || !row.working || row.count === 0) continue;
        if (runIsOpen(row.headId)) continue;
        return row;
    }
    return null;
}

/** behindLine builds a row that another row's line hides. */
function behindLine(headId: string, hidden: boolean): FoldRow {
    return { headId, drawsLine: false, hidden, shown: [], count: 0, toolCalls: [], reasoningChars: 0, working: false };
}

/**
 * ownFold returns one row's fold, or null when there is nothing to fold. A row with a question or a review
 * card is never an activity row: that card is the message.
 */
function ownFold(entry: FoldEntry): OwnFold | null {
    if (entry.role !== 'assistant') return null;
    const all = entry.toolCalls ?? [];
    const shown = all.filter(tc => TURN_ENDING_TOOLS.has(tc.toolName));
    const count = all.length - shown.length;
    const working = foldIsWorking(entry, count);
    if (count === 0 && !working) return null;
    return { count, shown, working, activity: !(entry.content || '').trim() && shown.length === 0 };
}

/**
 * foldIsWorking reports whether the run is still producing what the line hides. A row with plain text on
 * screen needs no spinner: its bubble and cursor already say the turn is running.
 */
function foldIsWorking(entry: FoldEntry, foldedCount: number): boolean {
    if (!entry.isStreaming) return false;
    if ((entry.content || '').trim() !== '') return false;
    return foldedCount > 0 || !!entry.hasReasoning || !!entry.reasoningContent;
}

/**
 * foldReasoningChars counts the reasoning characters behind the line: the server's count when it withheld the
 * text, otherwise the text itself. A redacted read writes `[HIDDEN]`, which is not generated text.
 */
function foldReasoningChars(entry: FoldEntry): number {
    if (entry.reasoningPending) return Math.max(0, entry.reasoningPending.chars);
    const text = entry.reasoningContent || '';
    return text === '[HIDDEN]' ? 0 : Math.max(0, text.length);
}
