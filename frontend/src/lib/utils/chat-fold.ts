/** The "Focus on messages" fold: what one line replaces for a turn. */

import { TURN_ENDING_TOOLS } from './chat-layout';
import type { ToolCallInfo } from '$lib/types';

interface FoldEntry {
    isStreaming?: boolean;
    content?: string;
    hasReasoning?: boolean;
    reasoningContent?: string;
    toolCalls?: ToolCallInfo[];
}

/** One folded turn: `count` is the calls the line replaces, `shown` the calls that keep a card beside it. */
interface TurnFold {
    count: number;
    shown: ToolCallInfo[];
    working: boolean;
}

/**
 * turnFold returns what the line shows, or null when there is nothing to fold. A tool carrying the question
 * or the review summary a person must answer keeps its card: folding it would hide a question behind a
 * count. A turn holding only such a call has no line at all.
 */
export function turnFold(entry: FoldEntry): TurnFold | null {
    const all = entry.toolCalls ?? [];
    const shown = all.filter(tc => TURN_ENDING_TOOLS.has(tc.toolName));
    const count = all.length - shown.length;
    const working = foldIsWorking(entry, count);
    if (count === 0 && !working) return null;
    return { count, shown, working };
}

/** The spinner's rule: the turn is still streaming and has no plain text on screen, so the line is all the
 *  reader would see. Once the answer streams, its bubble and cursor already say that. */
function foldIsWorking(entry: FoldEntry, foldedCount: number): boolean {
    if (!entry.isStreaming) return false;
    if ((entry.content || '').trim() !== '') return false;
    return foldedCount > 0 || !!entry.hasReasoning || !!entry.reasoningContent;
}

/** The reasoning the line prices: the server's count when it withheld the text, otherwise the text itself.
 *  A redacted read's `[HIDDEN]` is not generated text. */
export function foldReasoningChars(entry: {
    reasoningPending?: { chars: number };
    reasoningContent?: string;
}): number {
    if (entry.reasoningPending) return Math.max(0, entry.reasoningPending.chars);
    const text = entry.reasoningContent || '';
    return text === '[HIDDEN]' ? 0 : Math.max(0, text.length);
}
