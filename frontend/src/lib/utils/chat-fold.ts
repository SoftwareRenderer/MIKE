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
    /** The row shows something of its own besides the line: a message, or a card the person must answer. */
    speaks: boolean;
    /** The calls of this row that keep a card — see TURN_ENDING_TOOLS. */
    shown: ToolCallInfo[];
    count: number;
    /** Every call of the run, the ones with a card of their own included. */
    toolCalls: ToolCallInfo[];
    reasoningChars: number;
    /** The run is producing what the line hides. */
    working: boolean;
    /** True while a folded call of the run still waits for its answer. Its card sits behind the line, so nothing
     *  else reports the turn as running. A call that keeps a card shows its own spinner instead. */
    waiting: boolean;
    /** When the oldest open call began. Null when no open call reports one. */
    waitedSince: number | null;
}

/** OwnFold is one row's fold before runs are formed. */
interface OwnFold {
    count: number;
    shown: ToolCallInfo[];
    working: boolean;
    waiting: boolean;
    waitedSince: number | null;
    /** The row would show nothing but what the line hides. */
    activity: boolean;
}

export type ReasoningFor = (entry: FoldEntry) => string | undefined;

// ownReasoning is the reasoning a row carries itself.
const ownReasoning: ReasoningFor = (entry) => entry.reasoningContent;

/**
 * foldRows returns what each row shows, or null where there is nothing to fold. Consecutive activity rows —
 * tool calls and reasoning with no message of their own — share one line, and the first of them draws it:
 * five calls in a row read `5 tools used` once. The head stays the first row while the run grows, so the
 * line's rate keeps averaging one wait. `runIsOpen` answers whether the reader opened that run, the only
 * reason a row behind the line shows at all. `reasoningFor` answers what reasoning a row holds, because a
 * screen that reads rows it did not load knows the fetched text and the row does not.
 */
export function foldRows(entries: FoldEntry[], runIsOpen: (headId: string) => boolean, reasoningFor: ReasoningFor = ownReasoning): (FoldRow | null)[] {
    const own = entries.map(ownFold);
    const rows: (FoldRow | null)[] = entries.map(() => null);
    let start = -1;
    const closeRun = (end: number) => {
        if (start < 0) return;
        const headId = entries[start].id;
        const hidden = !runIsOpen(headId);
        for (let i = start; i < end; i++) {
            rows[i] = i === start ? runHead(entries, own, start, end, reasoningFor) : behindLine(headId, hidden);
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
            headId: entries[i].id, drawsLine: true, hidden: false, speaks: true, shown: fold.shown, count: fold.count,
            toolCalls: entries[i].toolCalls ?? [], reasoningChars: foldReasoningChars(entries[i], reasoningFor),
            working: fold.working, waiting: fold.waiting, waitedSince: fold.waitedSince,
        };
    }
    closeRun(entries.length);
    return rows;
}

/** runHead builds the row that draws the line for a run: it holds every call and reasoning character behind it. */
function runHead(entries: FoldEntry[], own: (OwnFold | null)[], start: number, end: number, reasoningFor: ReasoningFor): FoldRow {
    const toolCalls: ToolCallInfo[] = [];
    let count = 0;
    let reasoningChars = 0;
    let working = false;
    let waiting = false;
    let waitedSince: number | null = null;
    for (let i = start; i < end; i++) {
        const row = own[i]!;
        toolCalls.push(...(entries[i].toolCalls ?? []));
        count += row.count;
        reasoningChars += foldReasoningChars(entries[i], reasoningFor);
        working = working || row.working;
        waiting = waiting || row.waiting;
        if (row.waitedSince !== null && (waitedSince === null || row.waitedSince < waitedSince)) waitedSince = row.waitedSince;
    }
    return {
        headId: entries[start].id, drawsLine: true, hidden: false, speaks: false, shown: [], count, toolCalls, reasoningChars,
        working, waiting, waitedSince,
    };
}

/**
 * busyRunForFooter returns the run the line under the conversation reports as busy, or null. The row has one
 * place, so it never moves while a turn runs.
 *
 * The run is the newest row that draws its own line, is shut, and has a count. It either produces what the line
 * hides or holds a call with no answer yet. Two cases report the row inside their own line instead: a line with
 * no count holds nothing else, and an open run shows the card of every call it waits on, each with its own
 * spinner.
 *
 * busyRunForFooter does not choose which state the row names. It returns both flags, and the caller that draws
 * the row decides which one to report.
 */
export function busyRunForFooter(rows: (FoldRow | null)[], runIsOpen: (headId: string) => boolean): FoldRow | null {
    for (let i = rows.length - 1; i >= 0; i--) {
        const row = rows[i];
        if (!row?.drawsLine || row.count === 0 || (!row.working && !row.waiting)) continue;
        if (runIsOpen(row.headId)) continue;
        return row;
    }
    return null;
}

/**
 * nothingButLines reports whether the fold leaves the reader nothing of the conversation to read: every row is the
 * counted line or behind one. An empty list answers false, and so does a run the reader opened, because what they
 * opened they can see. A run is asked by id rather than by flags, because a run of one row hides nothing.
 */
export function nothingButLines(rows: (FoldRow | null)[], runIsOpen: (headId: string) => boolean): boolean {
    if (rows.length === 0) return false;
    return rows.every(row => row !== null && !runIsOpen(row.headId)
        && (row.hidden || (row.drawsLine && !row.speaks)));
}

/** behindLine builds a row that another row's line hides. */
function behindLine(headId: string, hidden: boolean): FoldRow {
    return {
        headId, drawsLine: false, hidden, speaks: false, shown: [], count: 0, toolCalls: [], reasoningChars: 0,
        working: false, waiting: false, waitedSince: null,
    };
}

/**
 * ownFold returns one row's fold, or null when there is nothing to fold. A row with a question or a review
 * card is never an activity row: that card is the message.
 */
function ownFold(entry: FoldEntry): OwnFold | null {
    if (entry.role !== 'assistant') return null;
    const all = entry.toolCalls ?? [];
    const shown = all.filter(tc => TURN_ENDING_TOOLS.has(tc.toolName));
    const folded = all.filter(tc => !TURN_ENDING_TOOLS.has(tc.toolName));
    const count = folded.length;
    const working = foldIsWorking(entry, count);
    if (count === 0 && !working) return null;
    const open = openWait(folded);
    return {
        count, shown, working, activity: !(entry.content || '').trim() && shown.length === 0,
        waiting: open.waiting, waitedSince: open.waitedSince,
    };
}

/**
 * openWait reports the folded calls that have no answer yet: whether one is running, and when the oldest of them
 * began.
 *
 * An open call is the only condition the busy row checks. `mergeLoadedHistory()` drops a call no run will answer
 * (`everyPendingCallId()`), so a call that reaches these entries belongs to a turn that is still running.
 */
function openWait(calls: ToolCallInfo[]): { waiting: boolean; waitedSince: number | null } {
    let waiting = false;
    let waitedSince: number | null = null;
    for (const tc of calls) {
        if (!tc.isPending) continue;
        waiting = true;
        if (tc.startedAt !== undefined && (waitedSince === null || tc.startedAt < waitedSince)) waitedSince = tc.startedAt;
    }
    return { waiting, waitedSince };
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
function foldReasoningChars(entry: FoldEntry, reasoningFor: ReasoningFor): number {
    if (entry.reasoningPending) return Math.max(0, entry.reasoningPending.chars);
    const text = reasoningFor(entry) || '';
    return text === '[HIDDEN]' ? 0 : Math.max(0, text.length);
}
