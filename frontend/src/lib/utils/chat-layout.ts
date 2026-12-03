/**
 * The interleaved chat-message layout: where a tool call renders relative to the assistant's
 * reasoning and content.
 */

/** Minimal tool-call shape the layout computation needs. */
interface LayoutToolCall {
    toolId: string;
    toolName: string;
    contentIndex?: number;
    reasoningIndex?: number;
}

/** A segment of the reasoning region — either reasoning text or an interleaved tool. */
type ChatSegment<T extends LayoutToolCall = LayoutToolCall> =
    | { type: 'reasoning'; text: string }
    | { type: 'tool'; tc: T };

/** Computed layout: interleaved reasoning segments, trailing content, trailing tools. */
export interface InterleavedLayout<T extends LayoutToolCall = LayoutToolCall> {
    reasoningSegments: ChatSegment<T>[];
    trailingContent: string;
    trailingTools: T[];
}

/**
 * TURN_ENDING_TOOLS names the tools that end a turn and carry user-facing content (a question or a
 * review summary). They render after the assistant's content message, never inside the reasoning
 * region.
 *
 * @knipignore Which tools end a turn is asserted by name; the layout reads the set.
 */
export const TURN_ENDING_TOOLS: ReadonlySet<string> = new Set(['ask_question', 'request_review']);

/**
 * computeInterleavedLayout builds the layout for an assistant message whose tool calls carry
 * contentIndex and reasoningIndex, captured when the event streamed in. A tool call whose
 * reasoningIndex falls inside the reasoning text renders there; the rest trail the content bubble,
 * and turn-ending tools always trail it, so the card sits below the message text. It answers null
 * when there is nothing to interleave.
 */
export function computeInterleavedLayout<T extends LayoutToolCall>(
    tcs: T[] | undefined,
    reasoning: string | undefined,
    txt: string | undefined,
): InterleavedLayout<T> | null {
    if (!tcs || tcs.length === 0) return null;
    const hasPositionData = tcs.some(tc => tc.contentIndex !== undefined && tc.reasoningIndex !== undefined);
    if (!hasPositionData) return null;

    const reasoningText = reasoning || '';
    const contentText = txt || '';
    const positioned = tcs.filter(tc => tc.contentIndex !== undefined && tc.reasoningIndex !== undefined);
    const unpositioned = tcs.filter(tc => tc.contentIndex === undefined || tc.reasoningIndex === undefined);

    const turnEnding = positioned.filter(tc => TURN_ENDING_TOOLS.has(tc.toolName));
    const regular = positioned.filter(tc => !TURN_ENDING_TOOLS.has(tc.toolName));

    const withinReasoning = regular.filter(tc => reasoningText.length > 0 && (tc.reasoningIndex || 0) <= reasoningText.length).sort((a, b) => (a.reasoningIndex || 0) - (b.reasoningIndex || 0));
    const afterReasoning = regular.filter(tc => reasoningText.length === 0 || (tc.reasoningIndex || 0) > reasoningText.length).sort((a, b) => (a.contentIndex || 0) - (b.contentIndex || 0));

    const reasoningSegments: ChatSegment<T>[] = [];
    let lastIdx = 0;
    for (const tc of withinReasoning) {
        const rIdx = tc.reasoningIndex || 0;
        if (rIdx > lastIdx) {
            reasoningSegments.push({ type: 'reasoning', text: reasoningText.slice(lastIdx, rIdx) });
        }
        reasoningSegments.push({ type: 'tool', tc });
        lastIdx = rIdx;
    }
    if (lastIdx < reasoningText.length) {
        reasoningSegments.push({ type: 'reasoning', text: reasoningText.slice(lastIdx) });
    }
    if (withinReasoning.length === 0) return null;

    return { reasoningSegments, trailingContent: contentText, trailingTools: afterReasoning.concat(unpositioned, turnEnding) };
}
