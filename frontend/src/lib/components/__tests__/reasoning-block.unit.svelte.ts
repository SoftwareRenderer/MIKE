import { describe, it, expect, afterEach, vi } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import ReasoningBlock from '../Chat/ReasoningBlock.svelte';
import { getTaskMessageFull } from '$lib/api';

// The one way a withheld row's words arrive is this read, so the click that opens it is when the bandwidth
// saved is paid back.
vi.mock('$lib/api', () => ({
    getTaskMessageFull: vi.fn(async () => ({ reasoning_content: 'What it actually thought' })),
}));

afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
});

function renderBlock(props: Record<string, unknown> = {}) {
    const utils = render(ReasoningBlock, {
        props: {
            reasoningContent: '',
            hasReasoning: false,
            isStreaming: false,
            content: '',
            toolCalls: [],
            ...props,
        },
    });
    return {
        container: utils.container,
        pending: () => utils.container.querySelector('.reasoning-pending'),
        pendingText: () => utils.container.querySelector('.reasoning-pending')?.textContent ?? '',
        spinner: () => utils.container.querySelector('.reasoning-pending .spinner'),
        toggle: () => utils.container.querySelector('button.reasoning-toggle'),
        text: () => utils.container.querySelector('.reasoning-content'),
    };
}

describe('a collapsed turn waiting on its reasoning', () => {
    const pending = { chars: 4000, startedAt: Date.now() - 2000 };

    it('says it is processing and at what rate, without a word of the reasoning', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: pending });

        expect(block.pending()).toBeTruthy();
        expect(block.pendingText()).toContain('Processing');
        // The figure is `formatReasoningRate`'s business; this corner owes a rate being there at all.
        expect(block.pendingText()).toMatch(/\d+(\.\d+)? tok\/s/);
        expect(block.text()).toBeNull();
    });

    it('spins a ring and announces the wait once, so a screen reader is not left reading tokens per second', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: pending });

        expect(block.spinner()).toBeTruthy();
        expect(block.pending()?.getAttribute('role')).toBe('status');
        expect(block.spinner()?.getAttribute('aria-hidden')).toBe('true');
    });

    it('announces the state and not the figure it keeps renumbering', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: pending });
        const label = block.pending()?.querySelector('.reasoning-pending-label');

        expect(label?.textContent).toContain('Processing');
        expect(label?.querySelector('[aria-hidden="true"]')?.textContent).toMatch(/\d+(\.\d+)? tok\/s/);
    });

    // The count arrives before there is a window worth dividing by.
    it('says it is processing and promises no rate the first frame cannot support', () => {
        const block = renderBlock({
            hasReasoning: true, isStreaming: true,
            reasoningPending: { chars: 4000, startedAt: Date.now() },
        });

        expect(block.pending()).toBeTruthy();
        expect(block.pendingText().trim()).toBe('Processing');
    });

    it('re-averages the wait while the provider says nothing new', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const block = renderBlock({
            hasReasoning: true, isStreaming: true,
            reasoningPending: { chars: 4000, startedAt: 0 },
        });

        expect(block.pendingText()).not.toMatch(/tok\/s/);

        await vi.advanceTimersByTimeAsync(8000);
        await tick();

        // 4000 counted characters is a thousand estimated tokens over the eight seconds waited.
        expect(block.pendingText()).toContain('125 tok/s');
    });

    // The model is generating at full speed and its reasoning count has stopped moving: an edit's whole new
    // file arrives as the call's argument text, which the server never sends as reasoning.
    it('keeps the figure at the writing rate while the call streams its arguments', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const block = renderBlock({
            hasReasoning: true, isStreaming: true,
            reasoningPending: { chars: 4000, startedAt: 0 },
            toolCalls: [{ toolId: 'tc-1', toolName: 'edit_file', args: {}, raw_args: 'x'.repeat(44000), isPending: true }],
        });

        await vi.advanceTimersByTimeAsync(2000);
        await tick();

        // A thousand tokens of thought plus eleven thousand of file over the two seconds waited.
        expect(block.pendingText()).toContain('6,000 tok/s');
    });

    it('offers nothing to open while there is nothing stored to open', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: pending });

        expect(block.toggle()).toBeNull();
    });

    it('hands the corner back to the toggle once the call has stopped streaming', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: false, reasoningPending: pending });

        expect(block.pending()).toBeNull();
        expect(block.toggle()).toBeTruthy();
    });

    it('asks the server for the words only when the reader opens a withheld row', async () => {
        const onReasoningResolved = vi.fn();
        const block = renderBlock({
            hasReasoning: true,
            isStreaming: false,
            messageId: 'row-1',
            projectId: 'proj-1',
            taskId: 'task-1',
            reasoningPending: pending,
            onReasoningResolved,
        });

        expect(getTaskMessageFull).not.toHaveBeenCalled();
        await fireEvent.click(block.toggle()!);

        await waitFor(() => expect(onReasoningResolved).toHaveBeenCalledWith('What it actually thought'));
        expect(getTaskMessageFull).toHaveBeenCalledWith('proj-1', 'task-1', 'row-1');
    });

    it('shows the text the server did send instead of a rate', () => {
        const block = renderBlock({
            hasReasoning: true,
            isStreaming: true,
            reasoningContent: 'A short thought',
            reasoningPending: pending,
        });

        expect(block.pending()).toBeNull();
        expect(block.text()?.textContent).toBe('A short thought');
    });

    it('says nothing at all about a turn that reasoned about nothing', () => {
        const block = renderBlock({ isStreaming: true, reasoningPending: { chars: 0, startedAt: Date.now() } });

        expect(block.pending()).toBeNull();
        expect(block.toggle()).toBeNull();
    });
});

// `collapse_reasoning` also decides when the words are worth their own space on screen: a row whose reasoning
// the collapsed turn did send stays shut until the reader opens it. These are the shapes an uncollapsed run
// opens by itself — `types.ShouldHideReasoning` names which rows those are.
describe('a row the preference keeps shut', () => {
    /** A row whose reasoning is its whole answer: no message text beside it. */
    const wholeAnswer = {
        hasReasoning: true,
        reasoningContent: 'A short thought',
        content: '',
        toolCalls: [],
        isStreaming: false,
        collapseReasoning: true,
    };

    it('keeps a whole-answer reasoning off the screen until it is asked for', () => {
        const block = renderBlock(wholeAnswer);

        expect(block.toggle()).toBeTruthy();
        expect(block.text()).toBeNull();
    });

    it('keeps the thinking beside a tool call off the screen too', () => {
        const block = renderBlock({ ...wholeAnswer, toolCalls: [{ toolId: 'tc-1', toolName: 'bash', args: { command: 'ls' } }] });

        expect(block.text()).toBeNull();
    });

    it('keeps the thinking of a call still streaming off the screen too', () => {
        const block = renderBlock({ ...wholeAnswer, isStreaming: true });

        expect(block.text()).toBeNull();
    });

    it('opens a short whole-answer reasoning by itself with the preference off', () => {
        const block = renderBlock({ ...wholeAnswer, collapseReasoning: false });

        expect(block.text()?.textContent).toBe('A short thought');
    });

    it('asks for the screen, and for nothing else, when the reader clicks', async () => {
        const onReasoningToggle = vi.fn();
        const block = renderBlock({
            ...wholeAnswer,
            messageId: 'row-1',
            projectId: 'proj-1',
            taskId: 'task-1',
            onReasoningToggle,
        });
        vi.mocked(getTaskMessageFull).mockClear();

        await fireEvent.click(block.toggle()!);

        expect(onReasoningToggle).toHaveBeenCalledWith(true);
        // This row's reasoning arrived as its answer, so the full read would fetch nothing new.
        expect(getTaskMessageFull).not.toHaveBeenCalled();
    });

    it('draws the text it holds once the screen is given to it', async () => {
        const utils = render(ReasoningBlock, { props: wholeAnswer });
        await utils.rerender({ reasoningExpandedOverride: true });

        expect(utils.container.querySelector('.reasoning-content')?.textContent).toBe('A short thought');
    });
});
