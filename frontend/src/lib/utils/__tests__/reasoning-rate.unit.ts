import { describe, it, expect, vi, afterEach } from 'vitest';
import { estimatedTokens, formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
import { activeLocale } from '$lib/i18n/runtime.svelte';
import type { ToolCallInfo } from '$lib/types';
import { t } from '$lib/i18n';

vi.mock('$lib/i18n/runtime.svelte', async (importOriginal) => {
    const real = await importOriginal<typeof import('$lib/i18n/runtime.svelte')>();
    return { ...real, activeLocale: vi.fn(() => 'en') };
});

afterEach(() => vi.mocked(activeLocale).mockReturnValue('en'));

// The rate is an average over the wait, priced by the same estimate the context donut uses.
describe('the rate of a collapsed turn', () => {
    it('counts tokens the way the stream does', () => {
        expect(estimatedTokens(0)).toBe(0);
        expect(estimatedTokens(1)).toBe(1);
        expect(estimatedTokens(4000)).toBe(1000);
        expect(estimatedTokens(-10)).toBe(0);
    });

    it('averages over the whole wait', () => {
        expect(formatReasoningRate(4000, 2000)).toBe(t('chat.reasoning.rate', { rate: '500' }));
        expect(formatReasoningRate(400, 2000)).toBe(t('chat.reasoning.rate', { rate: '50' }));
    });

    it('keeps the fraction while the rate is a trickle, so a warming-up model is not zero', () => {
        expect(formatReasoningRate(40, 20000)).toBe(t('chat.reasoning.rate', { rate: '0.5' }));
    });

    // The row already says it is processing; `0 tok/s` would be a claim about a source that said nothing.
    it('prices a wait over which the source produced nothing', () => {
        expect(formatReasoningRate(0, 2000)).toBe('');
        expect(formatReasoningRate(-40, 20_000)).toBe('');
    });

    it('says nothing about speed until the window is long enough to average', () => {
        expect(formatReasoningRate(4000, 0)).toBe('');
        expect(formatReasoningRate(4000, 999)).toBe('');
        expect(formatReasoningRate(4000, 1000)).toBe(t('chat.reasoning.rate', { rate: '1,000' }));
    });

    it('renders the number in the active locale and the unit in nobody\'s', () => {
        vi.mocked(activeLocale).mockReturnValue('de');
        expect(formatReasoningRate(40, 20000)).toBe(t('chat.reasoning.rate', { rate: '0,5' }));
    });
});

const toolCall = (over: Partial<ToolCallInfo>): ToolCallInfo => ({ toolId: 'tc-1', toolName: 'edit_file', args: {}, ...over });

// A rate that says tokens per second prices every token the model wrote, and only those.
describe('what the rate prices', () => {
    it('counts the counted reasoning, the answer text and the arguments the call asked to be written', () => {
        expect(generatedChars({
            reasoningChars: 4000,
            content: 'hello',
            toolCalls: [toolCall({ raw_args: '{"a":1}' })],
        })).toBe(4012);
    });

    // An agent adapter announces a call with its arguments parsed and no streamed body at all.
    it('prices the arguments of a call that arrived with them parsed', () => {
        expect(generatedChars({ reasoningChars: 0, toolCalls: [toolCall({ args: { a: 1 } })] })).toBe(7);
    });

    // Whose text it is decides, which tool asked for it does not.
    it('prices a command as readily as a file body', () => {
        expect(generatedChars({
            reasoningChars: 0,
            toolCalls: [toolCall({ toolName: 'bash', raw_args: '{"command":"make check"}' })],
        })).toBe(24);
    });

    it('counts one argument body once, streamed text or parsed object', () => {
        expect(generatedChars({ reasoningChars: 0, toolCalls: [toolCall({ args: { a: 1 }, raw_args: '{"a":1}' })] })).toBe(7);
    });

    it('prices nothing the model did not write', () => {
        expect(generatedChars({
            reasoningChars: 0,
            toolCalls: [toolCall({ raw_args: '', result: 'the whole file the tool printed' })],
        })).toBe(0);
    });

    it('says nothing about a call that generated nothing', () => {
        expect(generatedChars({ reasoningChars: 0 })).toBe(0);
        expect(generatedChars({ reasoningChars: -10 })).toBe(0);
    });

    // The corner this exists for: the thought stopped arriving at t=0 and the edit is still being written
    // eight seconds later, with the reasoning count frozen behind it.
    it('keeps the figure at the writing rate while a tool call streams its body', () => {
        expect(formatReasoningRate(generatedChars({
            reasoningChars: 4000,
            toolCalls: [toolCall({ raw_args: 'x'.repeat(32000) })],
        }), 8000)).toBe(t('chat.reasoning.rate', { rate: '1,125' }));

        // The same thought with no body to price is the thinking rate alone.
        expect(formatReasoningRate(generatedChars({ reasoningChars: 4000 }), 8000)).toBe(t('chat.reasoning.rate', { rate: '125' }));
    });
});
