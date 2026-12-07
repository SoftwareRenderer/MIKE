import { describe, it, expect, afterEach, vi } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import ReasoningBlock from '../Chat/ReasoningBlock.svelte';
import { getTaskMessageFull } from '$lib/api';
import { t } from '$lib/i18n';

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

function renderBlock(over: Record<string, unknown> = {}) {
    const props = {
        reasoningContent: '',
        hasReasoning: false,
        isStreaming: false,
        content: '',
        toolCalls: [],
        ...over,
    };
    const utils = render(ReasoningBlock, { props });
    return {
        pending: () => utils.container.querySelector('.reasoning-pending'),
        pendingText: () => utils.container.querySelector('.reasoning-pending')?.textContent ?? '',
        spinner: () => utils.container.querySelector('.reasoning-pending .spinner'),
        toggle: () => utils.container.querySelector('button.reasoning-toggle'),
        text: () => utils.container.querySelector('.reasoning-content'),
        /** change is the next frame: the same props, with what just arrived added to them. */
        async change(next: Record<string, unknown>) {
            await utils.rerender({ ...props, ...next });
            await tick();
        },
    };
}

describe('a collapsed turn waiting on its reasoning', () => {
    /** counted is what a collapsed call's wire carries: how far the reasoning has reached. */
    const counted = (chars: number) => ({ chars });
    const pending = counted(4000);

    it('says it is processing and at what rate, without a word of the reasoning', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: counted(400) });
        await tick();

        await vi.advanceTimersByTimeAsync(1000);
        await block.change({ reasoningPending: counted(8400) });

        expect(block.pending()).toBeTruthy();
        expect(block.pendingText()).toContain(t('chat.reasoning.processing'));
        expect(block.pendingText()).toMatch(/\d+(\.\d+)? tok\/s/);
        expect(block.text()).toBeNull();
    });

    it('spins a ring and announces the wait once, so a screen reader is not left reading tokens per second', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: pending });

        expect(block.spinner()).toBeTruthy();
        expect(block.pending()?.getAttribute('role')).toBe('status');
        expect(block.spinner()?.getAttribute('aria-hidden')).toBe('true');
    });

    it('announces the state and not the figure it keeps renumbering', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: counted(400) });
        await tick();

        await vi.advanceTimersByTimeAsync(1000);
        await block.change({ reasoningPending: counted(8400) });

        const label = block.pending()?.querySelector('.reasoning-pending-label');

        expect(label?.textContent).toContain(t('chat.reasoning.processing'));
        expect(label?.querySelector('[aria-hidden="true"]')?.textContent).toMatch(/\d+(\.\d+)? tok\/s/);
    });

    // The count arrives before there is a window worth dividing by.
    it('says it is processing and promises no rate the first frame cannot support', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: counted(4000) });

        expect(block.pending()).toBeTruthy();
        expect(block.pendingText().trim()).toBe(t('chat.reasoning.processing'));
    });

    it('re-averages the wait while the provider says nothing new', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: counted(400) });
        await tick();

        await vi.advanceTimersByTimeAsync(2000);
        await block.change({ reasoningPending: counted(4400) });
        expect(block.pendingText()).toContain(t('chat.reasoning.rate', { rate: '500' }));

        // A thousand tokens said, then silence for six more seconds.
        await vi.advanceTimersByTimeAsync(6000);
        await tick();

        expect(block.pendingText()).toContain(t('chat.reasoning.rate', { rate: '125' }));
    });

    // The server sends an edit's whole new file as argument text, never as reasoning: priced on the count
    // alone, the figure fell toward zero over a big file.
    it('keeps the figure at the writing rate while the call streams its arguments', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const body = (bytes: number) => [{ toolId: 'tc-1', toolName: 'edit_file', args: {}, raw_args: 'x'.repeat(bytes), isPending: true }];
        const block = renderBlock({
            hasReasoning: true, isStreaming: true,
            reasoningPending: counted(4000), toolCalls: body(0),
        });
        await tick();

        await block.change({ toolCalls: body(32_000) });
        await vi.advanceTimersByTimeAsync(16_000);
        await tick();

        // Eight thousand estimated tokens over the sixteen seconds the call took to write them.
        expect(block.pendingText()).toContain(t('chat.reasoning.rate', { rate: '500' }));
    });

    it('offers nothing to open while there is nothing stored to open', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: true, reasoningPending: pending });

        expect(block.toggle()).toBeNull();
    });

    // A count no closer closed leaves this screen nothing to ask, so the corner stays empty.
    it('offers nothing to open for a count this screen holds no row for', () => {
        const block = renderBlock({ hasReasoning: true, isStreaming: false, reasoningPending: pending });

        expect(block.pending()).toBeNull();
        expect(block.toggle()).toBeNull();
        expect(block.text()).toBeNull();
    });

    it('hands the corner back to the toggle once the call has stopped streaming', () => {
        const block = renderBlock({
            hasReasoning: true, isStreaming: false, reasoningPending: pending,
            projectId: 'proj-1', taskId: 'task-1', reasoningRowId: 'row-1',
        });

        expect(block.pending()).toBeNull();
        expect(block.toggle()).toBeTruthy();
    });

    it('asks the server for the words only when the reader opens a withheld row', async () => {
        const onReasoningResolved = vi.fn();
        const block = renderBlock({
            hasReasoning: true,
            isStreaming: false,
            projectId: 'proj-1',
            taskId: 'task-1',
            reasoningRowId: 'row-1',
            reasoningPending: pending,
            onReasoningResolved,
        });

        expect(getTaskMessageFull).not.toHaveBeenCalled();
        await fireEvent.click(block.toggle()!);

        await waitFor(() => expect(onReasoningResolved).toHaveBeenCalledWith('What it actually thought'));
        expect(getTaskMessageFull).toHaveBeenCalledWith('proj-1', 'task-1', 'row-1');
    });

    // The read is the last word on what the row holds, so no button stays up over a corner with nothing in it.
    it('offers no toggle once the read has answered that the row holds no reasoning', () => {
        const block = renderBlock({
            hasReasoning: true, isStreaming: false, projectId: 'proj-1', taskId: 'task-1',
            reasoningRowId: 'row-1', resolvedReasoningOverride: '',
        });

        expect(block.toggle()).toBeNull();
        expect(block.text()).toBeNull();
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
        const block = renderBlock({ isStreaming: true, reasoningPending: counted(0) });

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
            reasoningRowId: 'row-1',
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
