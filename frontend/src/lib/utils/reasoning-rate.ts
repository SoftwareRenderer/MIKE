/**
 * reasoning-rate.ts computes the rate a collapsed turn is shown while its answer is still arriving. The
 * reasoning never crossed the wire, so the chat prices what the server counted for it beside the text the
 * call did send. The token estimate is the one the context donut already prices streamed text with.
 */
import { t } from '$lib/i18n';
import { activeLocale } from '$lib/i18n/runtime.svelte';
import type { ToolCallInfo } from '$lib/types';

const CHARS_PER_TOKEN = 4;

/** MIN_RATE_WINDOW_MS is the shortest measured wait that carries a rate: the first count frame holds what
 *  the server buffered before it, and the render showing it follows the frame by about a millisecond. */
const MIN_RATE_WINDOW_MS = 1000;

/** estimatedTokens estimates the tokens in N characters of streamed text — never a provider's count. */
export function estimatedTokens(chars: number): number {
    return Math.ceil(Math.max(0, chars) / CHARS_PER_TOKEN);
}

/**
 * generatedChars returns what one LLM call has generated, in characters: the reasoning it was counted for,
 * the answer text, and the argument text of every call it asked for. The counted reasoning stops when the
 * model leaves its thinking phase, and an edit's whole new file arrives as argument text.
 *
 * What the model did not write is not counted: a tool's own output, and the `[HIDDEN]` a redacted read
 * puts where reasoning was, are not text the call generated. Each part is read from what the entry holds
 * rather than accumulated, so a replayed or re-broadcast frame cannot inflate the total.
 */
export function generatedChars(parts: {
    reasoningChars: number;
    content?: string;
    toolCalls?: Array<Partial<Pick<ToolCallInfo, 'args' | 'raw_args'>>>;
}): number {
    let chars = Math.max(0, parts.reasoningChars) + (parts.content?.length ?? 0);
    for (const tc of parts.toolCalls ?? []) {
        // A call announced by a stored row has its parsed arguments and no streamed text; the JSON is what
        // the model wrote, so it is priced instead of dropped.
        chars += tc.raw_args !== undefined ? tc.raw_args.length : JSON.stringify(tc.args ?? {}).length;
    }
    return chars;
}

/**
 * formatReasoningRate returns the average tokens per second over the measured wait, so a pause reads as a
 * slower average rather than a stall. One fraction digit below 10, none above. It answers `''` where the wait
 * has nothing to average — too short, or nothing produced — since `0 tok/s` would be a claim about a source
 * that said nothing. The formatter is built per call: one at module scope caches a language.
 */
export function formatReasoningRate(chars: number, elapsedMs: number): string {
    if (chars <= 0 || elapsedMs < MIN_RATE_WINDOW_MS) return '';
    const seconds = elapsedMs / 1000;
    const rate = estimatedTokens(chars) / seconds;
    const digits = rate > 0 && rate < 10 ? 1 : 0;
    const number = new Intl.NumberFormat(activeLocale(), {
        minimumFractionDigits: digits,
        maximumFractionDigits: digits,
    }).format(rate);
    return t('chat.reasoning.rate', { rate: number });
}
