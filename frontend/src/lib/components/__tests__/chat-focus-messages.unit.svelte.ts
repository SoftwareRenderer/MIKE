import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import { tick } from 'svelte';
import { transcriptStream } from './chat-entries-stream';

// "Focus on messages" changes what the screen shows, not what the server sends: every byte a turn produced is
// on screen or one click away. These tests name which bytes stay visible, what the one line says about the
// rest, and what opening the line gives back — the tool a person must answer included, which no fold hides.

window.matchMedia = vi.fn().mockImplementation((query: string) => ({
    matches: false,
    media: query,
    onchange: vi.fn(),
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    dispatchEvent: vi.fn(),
}));

vi.mock('$lib/api', () => ({ getTaskMessageFull: vi.fn(), uploadTaskFile: vi.fn() }));
vi.mock('$lib/constants', () => ({ SCROLL_BOTTOM_THRESHOLD: 100 }));

import ChatEntries from '$lib/components/Chat/ChatEntries.svelte';
import { createChatFollow } from '$lib/composables/use-chat-follow.svelte';
import { appStore } from '$lib/stores';
import type { Config } from '$lib/types';
import { t } from '$lib/i18n';

async function flush() {
    for (let i = 0; i < 6; i++) await Promise.resolve();
}

/**
 * The status band's rows that have something to say. A laid-out row with nothing to report is an empty box, not
 * a line.
 */
function bandLines(container: HTMLElement): string[] {
    return Array.from(container.querySelectorAll<HTMLElement>('.awaiting-llm'))
        .map(el => (el.textContent ?? '').trim())
        .filter(text => text !== '');
}

const baseProps = {
    lastEntryIdx: 0,
    threads: [],
    stream: transcriptStream(),
    isAgentSelected: false,
    taskStatus: 'in_progress',
    taskExecutionState: '',
    projectId: 'test-project',
    taskId: 'test-task',
    onDismissError: vi.fn(),
    onThreadSwitch: vi.fn(),
    onMsgDelete: vi.fn(),
    onMsgFork: vi.fn(),
    onMsgSend: vi.fn(),
    onRegenerate: vi.fn(),
    onNavigateTask: vi.fn(),
};

const meta = [{ cpState: null, cpThread: null, isLastUserMessage: false, isFirstUserMessage: false }];

/** asEntries fills in what every assistant row carries, so a test states only what decides its case. */
function asEntries(rows: Record<string, unknown>[]) {
    return rows.map((row, i) => ({
        id: `row-${i}`,
        role: 'assistant',
        content: '',
        createdAt: new Date().toISOString(),
        ...row,
    }));
}

function renderAssistant(entry: Record<string, unknown>) {
    return renderRows([entry]);
}

function renderRows(rows: Record<string, unknown>[], props: Record<string, unknown> = {}) {
    return renderLive(rows, props).container;
}

/** renderLive is `renderRows` with the means to grow the rows afterwards — the only way to price what arrives
 *  after a row was shown. */
function renderLive(rows: Record<string, unknown>[], props: Record<string, unknown> = {}) {
    const entries = asEntries(rows);
    const utils = render(ChatEntries, {
        ...baseProps,
        ...props,
        entries,
        entryMetas: entries.map(() => ({ ...meta[0] })),
        lastEntryIdx: entries.length - 1,
        follow: createChatFollow(),
    });
    return { container: utils.container, rerender: utils.rerender };
}

const call = (toolId: string, toolName: string, extra: Record<string, unknown> = {}) => ({
    toolId, toolName, args: {}, isPending: false, ...extra,
});

const REVIEW = call('tc-review', 'request_review', { args: { summary: 'Everything is done.' } });
const QUESTION = call('tc-question', 'ask_question', { args: { question: 'Which one?' } });
const BASHES = ['a', 'b', 'c', 'd', 'e'].map((id, i) => call(`tc-${id}`, 'bash', { args: { command: `cmd-${i}` } }));

/** activity builds one assistant row of nothing but tool work: reasoning and n calls, no message of its own. */
const activity = (n: number, extra: Record<string, unknown> = {}) => ({
    hasReasoning: true,
    reasoningContent: 'thinking',
    toolCalls: Array.from({ length: n }, (_, i) => call(`t${n}-${i}`, 'bash')),
    ...extra,
});

const STATS = { model_name: 'm', prompt_tokens: 10, predicted_tokens: 20 };
const OTHER_STATS = { ...STATS, model_name: 'm-other' };

afterEach(() => {
    cleanup();
    appStore.config = null;
    vi.useRealTimers();
});

describe('a folded turn', () => {
    it('folds the calls and the reasoning into one counted line', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A long thought', toolCalls: [...BASHES, REVIEW] });
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
        // The review card stays; the reasoning is hidden with the five calls.
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
        expect(container.querySelector('.reasoning-content')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeNull();
    });

    it('prices the line under the conversation on what arrives while it is up', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(1_000_000);
        appStore.config = { focus_on_messages: true } as Config;
        const writing = (args: number) => ({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: 'x'.repeat(40_000),
            toolCalls: [call('tc-1', 'edit_file', { raw_args: 'x'.repeat(args) })],
        });

        // A minute of thinking the line never watched: the line cannot appear until the run holds a count.
        await vi.advanceTimersByTimeAsync(60_000);
        const { container, rerender } = renderLive([writing(4000)]);
        await flush();
        await vi.advanceTimersByTimeAsync(2000);
        await tick();

        // The line keeps the count; the wait belongs to the row under the conversation.
        const line = () => bandLines(container)[0] ?? '';
        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 1 }));
        expect(container.querySelector('.awaiting-llm .spinner')).toBeTruthy();
        // Nothing arrived while it watched, so it claims no speed.
        expect(line()).toBe(t('chat.fold.processing'));

        // The file the call writes next is the line's to price: eleven thousand estimated tokens over the
        // twenty-two seconds it took.
        await rerender({ entries: asEntries([writing(48_000)]) });
        await vi.advanceTimersByTimeAsync(20_000);
        await tick();

        expect(line()).toContain(t('chat.reasoning.rate', { rate: '500' }));
    });

    it('keeps the wait on its own row below the count while the reader has the run open', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: 'x'.repeat(4000),
            toolCalls: [call('tc-1', 'bash', { isPending: true, startedAt: 1_000_000 })],
        });
        await flush();
        await fireEvent.click(container.querySelector('.turn-fold-count') as HTMLButtonElement);
        await flush();

        // An open run shows the cards its line hides, so the wait returns beside them.
        const rows = Array.from(container.querySelectorAll('.turn-fold-row'));
        expect(rows).toHaveLength(2);
        expect(rows[0].classList.contains('turn-fold-count')).toBe(true);
        expect(rows[0].textContent?.trim()).toBe(t('chat.fold.hideResults', { count: 1 }));
        expect(rows[1].classList.contains('turn-fold-working')).toBe(true);
        expect(rows[1].textContent).toContain(t('chat.fold.processing'));
        expect(rows[1].querySelector('.spinner')).toBeTruthy();
        expect(bandLines(container)).toEqual([]);
    });

    it('keeps the wait inline when it is the only thing the line has to click', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ isStreaming: true, hasReasoning: true, reasoningPending: { chars: 4000 } });
        await flush();

        // No call sits behind it, so this row is the whole line and the only way back to the reasoning.
        const line = container.querySelector('.turn-fold') as HTMLButtonElement;
        expect(line.textContent).toContain(t('chat.fold.processing'));
        expect(line.querySelector('.spinner')).toBeTruthy();
        expect(bandLines(container)).toEqual([]);
    });

    it('stops spinning once the answer is on screen', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: 'A thought',
            content: 'The answer',
            toolCalls: BASHES,
        });
        await flush();

        const fold = container.querySelector('.turn-fold');
        expect(fold?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
        expect(fold?.querySelector('.spinner')).toBeNull();
        expect(container.querySelectorAll('.turn-fold-row')).toHaveLength(1);
    });

    it('draws the line under the message it stands for', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ content: 'The answer', toolCalls: BASHES });
        await flush();

        const bubble = container.querySelector('.assistant-bubble')!;
        const fold = container.querySelector('.turn-fold')!;
        expect(bubble.compareDocumentPosition(fold) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    });

    it('draws the gear beside the count and adds no text', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ toolCalls: BASHES });
        await flush();

        const count = container.querySelector('.turn-fold-count')!;
        expect(count.querySelector('.icon svg')).toBeTruthy();
        expect(count.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
    });

    it('opens to the whole turn and folds back', async () => {
        // The opened turn is read down to its reasoning text, so the collapse stays off.
        appStore.config = { focus_on_messages: true, collapse_reasoning: false } as Config;
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A long thought', toolCalls: [...BASHES, REVIEW] });
        await flush();

        const fold = () => container.querySelector('.turn-fold-count') as HTMLButtonElement;
        expect(fold().getAttribute('aria-expanded')).toBe('false');
        expect(fold().textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
        await fireEvent.click(fold());
        await flush();

        expect(fold().getAttribute('aria-expanded')).toBe('true');
        // Open, the line names the click that shuts it, and counts only what a card was folded away for.
        expect(fold().textContent?.trim()).toBe(t('chat.fold.hideResults', { count: 5 }));
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(6);
        expect(container.querySelector('.reasoning-content')?.textContent).toBe('A long thought');

        await fireEvent.click(fold());
        await flush();
        expect(fold().textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
    });

    it('names one result in the singular', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ toolCalls: [call('tc-1', 'bash')] });
        await flush();

        const fold = () => container.querySelector('.turn-fold-count') as HTMLButtonElement;
        expect(fold().textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 1 }));

        await fireEvent.click(fold());
        await flush();
        expect(fold().textContent?.trim()).toBe(t('chat.fold.hideResults', { count: 1 }));
    });

    it('keeps the question card out of the fold', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ toolCalls: [...BASHES, QUESTION] });
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
        expect(container.querySelector('.tool-result-question')?.textContent).toContain('Which one?');
    });

    it('draws no line for a turn of only a question', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ isStreaming: true, toolCalls: [QUESTION] });
        await flush();

        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(container.querySelector('.tool-result-question')?.textContent).toContain('Which one?');
    });

    it('draws no line for a message with no tools', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ content: 'Just the answer' });
        await flush();

        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(container.querySelector('.message-text')?.textContent).toContain('Just the answer');
    });
});

describe('a run of activity rows', () => {
    it('draws one line carrying the total', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(1), activity(1), activity(1), activity(1)]);
        await flush();

        const lines = Array.from(container.querySelectorAll('.turn-fold'));
        expect(lines).toHaveLength(1);
        expect(lines[0].textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
    });

    it('hides the rows behind the line without unmounting them', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(2)]);
        await flush();

        // The entry, not the message, carries the hide: `.chat-entry` reserves its last size once the browser
        // skips it, so a row hidden from inside it would leave a block of blank space behind.
        const entries = Array.from(container.querySelectorAll<HTMLElement>('.chat-entry'));
        expect(entries.map(entry => entry.classList.contains('behind-line'))).toEqual([false, true]);
        expect(container.querySelectorAll('.chat-message.behind-line')).toHaveLength(0);
        // Still mounted, so opening the line shows the row without a rebuild.
        expect(entries.map(entry => entry.dataset.entryId)).toEqual(['row-0', 'row-1']);
    });

    it('splits the run where a question card is shown', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([
            activity(2),
            activity(1, { toolCalls: [call('q', 'ask_question', { args: { question: 'Which one?' } }), call('b', 'bash')] }),
            activity(3),
        ]);
        await flush();

        const texts = Array.from(container.querySelectorAll('.turn-fold')).map(el => el.textContent?.trim());
        expect(texts).toEqual([t('chat.fold.toolsUsed', { count: 2 }), t('chat.fold.toolsUsed', { count: 1 }), t('chat.fold.toolsUsed', { count: 3 })]);
        expect(container.querySelector('.tool-result-question')?.textContent).toContain('Which one?');
    });

    it('hides a long chain without leaving blank space', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const chain = Array.from({ length: 30 }, (_, i) => activity(1, { toolCalls: [call(`c${i}`, 'bash')] }));
        const container = renderRows(chain);
        await flush();

        // One line for the chain, and no entry left laid out but empty: that is what a 30-call run reads as.
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelectorAll('.turn-fold-count')?.[0].textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 30 }));
        expect(container.querySelectorAll('.chat-entry:not(.behind-line)')).toHaveLength(1);
    });

    it('breaks the run at a message of its own', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(2), activity(3, { content: 'The answer' })]);
        await flush();

        const texts = Array.from(container.querySelectorAll('.turn-fold')).map(el => el.textContent?.trim());
        expect(texts).toEqual([t('chat.fold.toolsUsed', { count: 2 }), t('chat.fold.toolsUsed', { count: 3 })]);
    });

    it('opens every row of the run from its one line', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(2)]);
        await flush();

        await fireEvent.click(container.querySelector('.turn-fold-count') as HTMLButtonElement);
        await flush();

        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(3);
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.hideResults', { count: 3 }));
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(0);
    });
});

describe('the line under the conversation', () => {
    it('says why the turn is held and that it still works, in the one row', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows(
            [activity(2, { isStreaming: true, toolCalls: [call('c1', 'bash', { isPending: true }), call('c2', 'bash', { isPending: true })] })],
            { stream: transcriptStream({ lockWait: { domain: 'worktree', seconds: 12 } }) },
        );
        await flush();

        // The running tool holds the worktree lock, so a click elsewhere waits on it. The two answers name
        // different things, so neither is dropped, and the row holds both.
        const lines = bandLines(container);
        expect(lines).toHaveLength(1);
        expect(lines[0]).toContain(t('chat.queue.lockWorktree', { seconds: 12 }));
        expect(lines[0]).toContain(t('chat.fold.processing'));
    });

    it('says nothing under the conversation when neither a wait nor a producing run is due', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(2)]);
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 2 }));
        expect(bandLines(container)).toEqual([]);
    });

    // Within a turn the band's boxes never come and go: a box that appeared or went took height from the rows
    // above it. It belongs to the turn's mount, not to the state that fills it.
    it('keeps one row through a turn, and nothing at rest', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const { container, rerender } = renderLive([activity(2)], { turnInFlight: true });
        await flush();

        // Running with nothing to report yet: the row stands, empty, holding nothing to click.
        const before = Array.from(container.querySelectorAll<HTMLElement>('.awaiting-llm'));
        expect(before).toHaveLength(1);
        expect(before[0].textContent?.trim()).toBe('');
        expect(before[0].querySelector('button, .spinner')).toBeNull();

        await rerender({ entries: asEntries([activity(1, { isStreaming: true, toolCalls: [call('c1', 'bash', { isPending: true, startedAt: Date.now() })] })]) });
        await flush();

        const after = Array.from(container.querySelectorAll<HTMLElement>('.awaiting-llm'));
        expect(after).toHaveLength(1);
        // The same node, not a replacement: nothing entered or left the layout between the two states.
        expect(after[0]).toBe(before[0]);
        expect(bandLines(container)).toHaveLength(1);
        expect(bandLines(container)[0]).toContain(t('chat.fold.processing'));
    });

    // The row is the turn's, not the fold's: the preference changes what the transcript shows, never this.
    it('is one row with the fold off too', async () => {
        appStore.config = { focus_on_messages: false } as Config;
        const container = renderRows(
            [activity(1, { isStreaming: true, toolCalls: [call('c1', 'bash', { isPending: true })] })],
            { stream: transcriptStream({ awaitingResponse: true }), taskExecutionState: 'running' },
        );
        await flush();

        expect(container.querySelectorAll('.awaiting-llm')).toHaveLength(1);
        expect(bandLines(container)).toHaveLength(1);
    });

    // Nothing runs and nothing waits, so the band is no part of the screen — the room it would take is the
    // reader's. The class is what the two floats over the transcript read.
    it('takes no room while the task is at rest', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(2)]);
        await flush();

        expect(container.querySelectorAll('.awaiting-llm')).toHaveLength(0);
        expect(container.querySelector('.chat-messages-wrapper')?.classList.contains('band-up')).toBe(false);
    });
});

// A call behind the line is work the reader cannot see, so the line under the conversation names what the turn
// waits on and for how long. These are the readings where nothing else reports the turn as running.
const NOW = 1_000_000;
const OPEN_BASH = call('tc-open', 'bash', { isPending: true, startedAt: NOW - 65_000 });

describe('a folded call still running', () => {
    it('names the open call under a turn that has its own text on screen', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ content: 'I will run the tests', isStreaming: true, toolCalls: [OPEN_BASH] });
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 1 }));
        const lines = bandLines(container);
        expect(lines).toHaveLength(1);
        expect(lines[0]).toContain(t('chat.fold.waitingForTools'));
        expect(lines[0]).toContain('1m 5s');
        expect(container.querySelector('.awaiting-llm .spinner')).toBeTruthy();
    });

    it('names the open call of a row read back mid-turn, with no stream running', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'thinking', toolCalls: [OPEN_BASH] });
        await flush();

        // No streaming cursor anywhere: this line is the only sign the turn runs.
        expect(container.querySelector('.cursor-blink')).toBeNull();
        expect(bandLines(container)[0]).toContain(t('chat.fold.waitingForTools'));
        expect(bandLines(container)[0]).toContain('1m 5s');
    });

    // The first row of a run draws its one line, so the wait must reach it from the row that holds the open call.
    it('counts the whole run and names the open call a later row holds', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(1, { toolCalls: [OPEN_BASH] })]);
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 2 }));
        expect(bandLines(container)[0]).toContain(t('chat.fold.waitingForTools'));
        expect(bandLines(container)[0]).toContain('1m 5s');
    });

    it('keeps the rate on the row while the run produces', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1, { isStreaming: true, toolCalls: [OPEN_BASH] })]);
        await flush();

        // Text is arriving, so the row reports producing and not the tool wait.
        const wait = bandLines(container)[0] ?? '';
        expect(wait).toContain(t('chat.fold.processing'));
        expect(wait).not.toContain(t('chat.fold.waitingForTools'));
    });

    it('moves the wait beside the cards once the reader opens the run', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ content: 'I will run the tests', toolCalls: [OPEN_BASH] });
        await flush();
        expect(bandLines(container)[0]).toContain(t('chat.fold.waitingForTools'));

        await fireEvent.click(container.querySelector('.turn-fold-count') as HTMLButtonElement);
        await flush();

        // The open call shows its own card and spinner, so no line under the conversation is needed.
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
        expect(container.querySelector('.tool-call-entry .spinner')).toBeTruthy();
        expect(bandLines(container)).toEqual([]);
    });

    it('says nothing while the only open call is a question the reader answers', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({
            toolCalls: [call('tc-done', 'bash'), call('tc-q', 'ask_question', { args: { question: 'Which one?' }, isPending: true })],
        });
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 1 }));
        expect(container.querySelector('.tool-result-question')?.textContent).toContain('Which one?');
        expect(bandLines(container)).toEqual([]);
    });
});

// Pressing the wait row is how a reader asks to see the work the fold hides. The opening lives in
// `focusExpandedOverrides`, which is ChatEntries' own state, so a screen that comes back asks for the fold again.
describe('pressing the wait row opens the run', () => {
    it('brings the run out from the wait inside its own line', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true, collapse_reasoning: false } as Config;
        // Two busy runs: the row under the conversation reports the newest, so the older one keeps its wait in
        // its own line.
        const container = renderRows([
            { hasReasoning: true, reasoningContent: 'the older thought', isStreaming: true, toolCalls: [call('old-1', 'bash', { isPending: true, startedAt: NOW }), call('old-2', 'bash', { isPending: true, startedAt: NOW })] },
            { content: 'A note between them' },
            { hasReasoning: true, reasoningContent: 'the newer thought', isStreaming: true, toolCalls: [call('new-1', 'bash', { isPending: true, startedAt: NOW })] },
        ]);
        await flush();

        expect(bandLines(container)).toHaveLength(1);
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(0);
        const waits = Array.from(container.querySelectorAll('.turn-fold-working'));
        expect(waits).toHaveLength(1);
        // The wait row is a button of its own, so its press is not the count's.
        expect(waits[0].tagName).toBe('BUTTON');

        await fireEvent.click(waits[0] as HTMLButtonElement);
        await flush();

        // Only the wait's own run opened: the newer run stays behind its line.
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(2);
        expect(container.querySelector('.reasoning-content')?.textContent).toBe('the older thought');
    });

    it('brings the run out from the wait under the conversation', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        appStore.config = { focus_on_messages: true, collapse_reasoning: false } as Config;
        const container = renderAssistant({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: 'a long thought',
            toolCalls: [call('tc-1', 'bash', { isPending: true, startedAt: NOW })],
        });
        await flush();

        // Shut, the cards and the thought sit behind the line.
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(0);
        expect(container.querySelector('.reasoning-content')).toBeNull();
        const wait = container.querySelector('.awaiting-llm button.busy-reveal') as HTMLButtonElement;
        expect(wait.textContent).toContain(t('chat.fold.processing'));

        await fireEvent.click(wait);
        await flush();

        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
        expect(container.querySelector('.reasoning-content')?.textContent).toBe('a long thought');
        // An open run reports its wait inside its own line, so the row under the conversation goes.
        expect(bandLines(container)).toEqual([]);
    });

    it('folds again when the screen comes back', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const row = { hasReasoning: true, reasoningContent: 'a long thought', toolCalls: BASHES };
        const opened = renderRows([row]);
        await flush();
        await fireEvent.click(opened.querySelector('.turn-fold-count') as HTMLButtonElement);
        await flush();
        expect(opened.querySelectorAll('.tool-call-entry')).toHaveLength(5);

        // Leaving the task and coming back is a new screen, so it asks for the fold again.
        cleanup();
        const back = renderRows([row]);
        await flush();

        expect(back.querySelector('.turn-fold-count')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 5 }));
        expect(back.querySelectorAll('.tool-call-entry')).toHaveLength(0);
    });
});

describe('what a folded row leaves off the screen', () => {
    const DELETE = 'button[aria-label="Delete message and all following messages"]';
    // Only the conversation's last row is offered a regenerate.
    const REGENERATE = 'button[aria-label="Regenerate response"]';

    it('drops the stats, the time and the delete from a row of nothing but activity', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1, { stats: STATS }), activity(1, { stats: STATS })]);
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelectorAll('.message-stats')).toHaveLength(0);
        expect(container.querySelectorAll('.message-timestamp')).toHaveLength(0);
        expect(container.querySelectorAll(DELETE)).toHaveLength(0);
    });

    it('offers no click whose content sits behind the line, and no strip to hold one', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        // Reasoning alone keeps an actions strip mounted on a row with no text, so the strip is a second claim.
        const container = renderRows([activity(1)]);
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelectorAll(REGENERATE)).toHaveLength(0);
        expect(container.querySelectorAll('.message-actions')).toHaveLength(0);
    });

    it('offers none on a row another row’s line hides', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(1)]);
        await flush();

        expect(container.querySelectorAll(REGENERATE)).toHaveLength(0);
        expect(container.querySelectorAll('.message-actions')).toHaveLength(0);
    });

    // The fold hides the row's cards and its text, so an unopenable reasoning toggle would be all that row
    // shows under the counted line.
    it('offers no reasoning toggle over a count no closer answered', async () => {
        appStore.config = { focus_on_messages: true, collapse_reasoning: true } as Config;
        const container = renderRows([
            activity(2),
            { hasReasoning: true, reasoningPending: { chars: 900 } },
        ]);
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 2 }));
        expect(container.querySelectorAll('.reasoning-toggle')).toHaveLength(0);
    });

    it('keeps the toggle on the row the closer named', async () => {
        appStore.config = { focus_on_messages: true, collapse_reasoning: true } as Config;
        const container = renderRows([
            activity(2),
            { hasReasoning: true, reasoningContent: '[HIDDEN]', reasoningRowId: 'row-9' },
        ]);
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe(t('chat.fold.toolsUsed', { count: 2 }));
        expect(container.querySelectorAll('.reasoning-toggle')).toHaveLength(1);
    });

    it('keeps them on a row that has a message of its own', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(2, { content: 'The answer', stats: STATS })]);
        await flush();

        expect(container.querySelector('.message-stats')?.textContent).toContain('m');
        expect(container.querySelectorAll('.message-timestamp')).toHaveLength(1);
        expect(container.querySelectorAll(DELETE)).toHaveLength(1);
    });

    it('brings them back with the run', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1, { stats: STATS }), activity(1, { stats: STATS })]);
        await flush();
        await fireEvent.click(container.querySelector('.turn-fold-count') as HTMLButtonElement);
        await flush();

        expect(container.querySelectorAll('.message-stats')).toHaveLength(2);
        expect(container.querySelectorAll(DELETE)).toHaveLength(2);
        expect(container.querySelectorAll('.message-timestamp')).toHaveLength(2);
        expect(container.querySelectorAll(REGENERATE)).toHaveLength(1);
    });
});

describe('the model name under a row', () => {
    const spoken = (stats: Record<string, unknown>) => activity(1, { content: 'The answer', stats });

    it('prints nothing when every row names the selected model', async () => {
        const container = renderRows([spoken(STATS), spoken(STATS)], { selectedModel: 'm' });
        await flush();

        expect(container.querySelectorAll('.message-stats')).toHaveLength(0);
    });

    it('names every row once one row names another model', async () => {
        const container = renderRows([spoken(STATS), spoken(OTHER_STATS)], { selectedModel: 'm' });
        await flush();

        expect([...container.querySelectorAll('.stats-model-name')].map(el => el.textContent))
            .toEqual(['m', 'm-other']);
    });

    it('counts the selected provider name as the selection', async () => {
        const container = renderRows([spoken(STATS), spoken(STATS)], { selectedModel: 'm', selectedProviderName: 'm' });
        await flush();

        expect(container.querySelectorAll('.message-stats')).toHaveLength(0);
    });
});

describe('the same turn with the preference off', () => {
    it('renders every tool card', async () => {
        appStore.config = { focus_on_messages: false } as Config;
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A long thought', toolCalls: [...BASHES, REVIEW] });
        await flush();

        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(6);
    });

    it('shows no producing line under the conversation', async () => {
        appStore.config = { focus_on_messages: false } as Config;
        const container = renderAssistant({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: 'thinking',
            toolCalls: [call('tc-1', 'bash', { isPending: true })],
        });
        await flush();

        // Nothing is folded, so the tool card is on screen and no row speaks below the conversation.
        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(bandLines(container)).toEqual([]);
    });

    it('shows no waiting line under the conversation either', async () => {
        appStore.config = { focus_on_messages: false } as Config;
        vi.useFakeTimers();
        vi.setSystemTime(NOW);
        const container = renderAssistant({ content: 'I will run the tests', isStreaming: true, toolCalls: [OPEN_BASH] });
        await flush();

        // These are the rows that needed the line when the fold is on. The card itself reports the call as running.
        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(bandLines(container)).toEqual([]);
        expect(container.querySelector('.tool-call-entry .spinner')).toBeTruthy();
    });
});

// A task opened deep in tool work gets the newest answers, and one turn is routinely more answers than that, so
// the prompt that opened the turn is older than every row on screen. Folded, the counted line is then the whole
// transcript, and the screen asks for the rows the read left behind.
describe('a line that is the whole transcript', () => {
    // A prompt the window opened past is older than every row on screen, and the rows are stamped with now.
    const turnAt = (id: string, at = Date.now() - 60_000) => ({
        id, created_at: new Date(at).toISOString(), text: 'Fix the flaky test', cursor: `cur-${id}`,
    });
    const PROMPT = turnAt('prompt-1');

    /** Nothing but tool work, and a prompt read naming a prompt none of these rows carries. */
    function renderChain(props: Record<string, unknown> = {}) {
        return renderRows([activity(1), activity(2)], {
            turns: [PROMPT],
            hasEarlier: true,
            ...props,
        });
    }

    /** growTo redraws the screen with a longer list, the change that would make it ask for the prompt again. */
    async function growTo(
        rerender: (props: Record<string, unknown>) => Promise<unknown>,
        rows: Record<string, unknown>[],
    ) {
        const entries = asEntries(rows);
        await rerender({
            entries,
            entryMetas: entries.map(() => ({ ...meta[0] })),
            lastEntryIdx: entries.length - 1,
        });
    }

    it('asks for the prompt the window opened past', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        renderChain({ onFetchTurnRows });
        await flush();

        expect(onFetchTurnRows).toHaveBeenCalledTimes(1);
        expect(onFetchTurnRows).toHaveBeenCalledWith(PROMPT.id);
    });

    it('asks once, and not again for a prompt it could not land', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(false);
        const { container, rerender } = renderLive([activity(1), activity(2)], {
            turns: [PROMPT], hasEarlier: true, onFetchTurnRows,
        });
        await flush();
        expect(onFetchTurnRows).toHaveBeenCalledTimes(1);

        // A walk that answered nothing is not asked again when the list changes, and the rows it left without a
        // message above them are no longer hidden.
        await growTo(rerender, [activity(1), activity(2), activity(3)]);
        await flush();

        expect(onFetchTurnRows).toHaveBeenCalledTimes(1);
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);
    });

    it('draws the rows themselves when the walk cannot bring the prompt down', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(false);
        const container = renderChain({ onFetchTurnRows });
        await flush();

        // The line would hide every row, and the transcript it leaves is too short to scroll for the older pages.
        // The cards are what the reader has.
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(0);
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(3);
        // Each open card reports its own wait now, so the line under the conversation says nothing.
        expect(bandLines(container)).toEqual([]);
    });

    it('folds again once a message reaches the screen', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(false);
        const { container, rerender } = renderLive([activity(1), activity(2)], {
            turns: [PROMPT], hasEarlier: true, onFetchTurnRows,
        });
        await flush();
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);

        // The message the walk could not fetch arrives by paging, and the fold returns to it.
        await growTo(rerender, [
            { role: 'user', content: 'the prompt above the chain' }, activity(1), activity(2), activity(3),
        ]);
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(2);
    });

    it('asks for nothing while a message of its own is on screen', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        renderRows([activity(1), activity(2), { role: 'user', content: 'the prompt below the chain' }], {
            turns: [PROMPT], hasEarlier: true, onFetchTurnRows,
        });
        await flush();

        expect(onFetchTurnRows).not.toHaveBeenCalled();
    });

    it('asks for nothing while the reader has the run open', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        const container = renderChain({ onFetchTurnRows });
        await flush();
        expect(onFetchTurnRows).toHaveBeenCalledTimes(1);

        // What the reader opened is not a transcript they cannot read.
        await fireEvent.click(container.querySelector('.turn-fold-count') as HTMLButtonElement);
        await flush();
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(0);
        expect(onFetchTurnRows).toHaveBeenCalledTimes(1);
    });

    it('asks for nothing when the prompt read names a prompt newer than the rows', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        renderChain({ turns: [turnAt('prompt-new', Date.now() + 60_000)], onFetchTurnRows });
        await flush();

        // A prompt newer than the rows is a send no read has answered yet, not context to walk back to.
        expect(onFetchTurnRows).not.toHaveBeenCalled();
    });

    it('waits for the opening reads before treating an empty prompt read as final', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        const { container, rerender } = renderLive([activity(1), activity(2)], {
            turns: [], hasEarlier: true, onFetchTurnRows, historyLoading: true,
        });
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);

        await rerender({ historyLoading: false });
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(3);
    });

    it('draws the rows themselves when the prompt read names no older prompt', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        const container = renderChain({ turns: [], onFetchTurnRows });
        await flush();

        expect(onFetchTurnRows).not.toHaveBeenCalled();
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(0);
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(3);
    });

    it('draws the rows themselves when there are no older rows', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        const container = renderChain({ hasEarlier: false, turns: [], onFetchTurnRows });
        await flush();

        expect(onFetchTurnRows).not.toHaveBeenCalled();
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(0);
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(3);
    });

    it('asks for nothing when no older row exists', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        renderChain({ hasEarlier: false, onFetchTurnRows });
        await flush();

        expect(onFetchTurnRows).not.toHaveBeenCalled();
    });

    it('asks for nothing when the prompts the read names are the rows on screen', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        renderChain({ turns: [{ ...PROMPT, id: 'row-0' }, { ...PROMPT, id: 'row-1' }], onFetchTurnRows });
        await flush();

        expect(onFetchTurnRows).not.toHaveBeenCalled();
    });

    it('asks for nothing with the preference off', async () => {
        appStore.config = { focus_on_messages: false } as Config;
        const onFetchTurnRows = vi.fn().mockResolvedValue(true);
        const container = renderChain({ onFetchTurnRows });
        await flush();

        // Unfolded, the chain is already on screen, so there is nothing to go and fetch.
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(0);
        expect(container.querySelectorAll('.chat-entry.behind-line')).toHaveLength(0);
        expect(onFetchTurnRows).not.toHaveBeenCalled();
    });
});
