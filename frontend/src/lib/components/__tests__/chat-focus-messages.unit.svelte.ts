import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import { tick } from 'svelte';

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

async function flush() {
    for (let i = 0; i < 6; i++) await Promise.resolve();
}

const baseProps = {
    lastEntryIdx: 0,
    activeThreadId: 'main',
    threads: [],
    awaitingResponse: false,
    connected: true,
    queuePosition: 0,
    queueEstimatedWait: 0,
    promptProgress: 0,
    retryCount: 0,
    retryError: '',
    isAgentSelected: () => false,
    taskStatus: 'in_progress',
    taskExecutionState: '',
    projectId: 'test-project',
    taskId: 'test-task',
    onDismissError: vi.fn(),
    onRetryConnect: vi.fn(),
    onThreadSwitch: vi.fn(),
    onMsgDelete: vi.fn(),
    onMsgFork: vi.fn(),
    onMsgSend: vi.fn(),
    onRegenerate: vi.fn(),
    onNavigateTask: vi.fn(),
};

const meta = [{ cpState: null, cpThread: null, isLastUserMessage: false, isFirstUserMessage: false }];

function renderAssistant(entry: Record<string, unknown>) {
    return renderRows([entry]);
}

function renderRows(rows: Record<string, unknown>[]) {
    const entries = rows.map((row, i) => ({
        id: `row-${i}`,
        role: 'assistant',
        content: '',
        createdAt: new Date().toISOString(),
        ...row,
    }));
    const { container } = render(ChatEntries, {
        ...baseProps,
        entries,
        entryMetas: entries.map(() => ({ ...meta[0] })),
        lastEntryIdx: entries.length - 1,
        follow: createChatFollow(),
    });
    return container;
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

const STATS = { model_name: 'm', prompt_tokens: 10, predicted_tokens: 20, prompt_ms: 100, predicted_ms: 200, duration: 300 };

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

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe('5 tools used');
        // The review card stays; the reasoning is hidden with the five calls.
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
        expect(container.querySelector('.reasoning-content')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeNull();
    });

    it('shows the spinner and the rate while the turn has no text of its own', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(1_000_000);
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: 'x'.repeat(4000),
            toolCalls: [call('tc-1', 'bash', { isPending: true, startedAt: 1_000_000 })],
        });
        await flush();
        vi.advanceTimersByTime(2000);
        await tick();

        const text = container.querySelector('.turn-fold')?.textContent ?? '';
        expect(text).toContain('Processing');
        expect(text).toContain('1 tool used');
        expect(text).toContain('tok/s');
        expect(container.querySelector('.spinner')).toBeTruthy();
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
        expect(fold?.textContent?.trim()).toBe('5 tools used');
        expect(fold?.querySelector('.spinner')).toBeNull();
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
        expect(count.textContent?.trim()).toBe('5 tools used');
    });

    it('opens to the whole turn and folds back', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A long thought', toolCalls: [...BASHES, REVIEW] });
        await flush();

        const fold = () => container.querySelector('.turn-fold') as HTMLButtonElement;
        expect(fold().getAttribute('aria-expanded')).toBe('false');
        await fireEvent.click(fold());
        await flush();

        expect(fold().getAttribute('aria-expanded')).toBe('true');
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(6);
        expect(container.querySelector('.reasoning-content')?.textContent).toBe('A long thought');

        await fireEvent.click(fold());
        await flush();
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
    });

    it('keeps the question card out of the fold', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderAssistant({ toolCalls: [...BASHES, QUESTION] });
        await flush();

        expect(container.querySelector('.turn-fold')?.textContent?.trim()).toBe('5 tools used');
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
        expect(lines[0].textContent?.trim()).toBe('5 tools used');
    });

    it('hides the rows behind the line without unmounting them', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(2)]);
        await flush();

        const rows = Array.from(container.querySelectorAll<HTMLElement>('.chat-message'));
        expect(rows.map(row => row.classList.contains('behind-line'))).toEqual([false, true]);
        // The hidden row stays mounted, so opening the line shows it without a rebuild.
        expect(Array.from(container.querySelectorAll('.chat-entry'))).toHaveLength(2);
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
        expect(texts).toEqual(['2 tools used', '1 tool used', '3 tools used']);
        expect(container.querySelector('.tool-result-question')?.textContent).toContain('Which one?');
    });

    it('breaks the run at a message of its own', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(2), activity(3, { content: 'The answer' })]);
        await flush();

        const texts = Array.from(container.querySelectorAll('.turn-fold')).map(el => el.textContent?.trim());
        expect(texts).toEqual(['2 tools used', '3 tools used']);
    });

    it('opens every row of the run from its one line', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(2)]);
        await flush();

        await fireEvent.click(container.querySelector('.turn-fold') as HTMLButtonElement);
        await flush();

        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(3);
        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelectorAll('.chat-message.behind-line')).toHaveLength(0);
    });
});

describe('what a folded row leaves off the screen', () => {
    const DELETE = 'button[aria-label="Delete message and all following messages"]';

    it('drops the stats, the time and the delete from a row of nothing but activity', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1, { stats: STATS }), activity(1, { stats: STATS })]);
        await flush();

        expect(container.querySelectorAll('.turn-fold')).toHaveLength(1);
        expect(container.querySelectorAll('.message-stats')).toHaveLength(0);
        expect(container.querySelectorAll('.message-timestamp')).toHaveLength(0);
        expect(container.querySelectorAll(DELETE)).toHaveLength(0);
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
        await fireEvent.click(container.querySelector('.turn-fold') as HTMLButtonElement);
        await flush();

        expect(container.querySelectorAll('.message-stats')).toHaveLength(2);
        expect(container.querySelectorAll(DELETE)).toHaveLength(2);
        expect(container.querySelectorAll('.message-timestamp')).toHaveLength(2);
    });

    it('keeps regenerate where it drops delete', async () => {
        appStore.config = { focus_on_messages: true } as Config;
        const container = renderRows([activity(1), activity(1)]);
        await flush();

        // Regenerate acts on the turn, and only the conversation's last row is offered one.
        expect(container.querySelectorAll('button[aria-label="Regenerate response"]')).toHaveLength(1);
        expect(container.querySelectorAll(DELETE)).toHaveLength(0);
    });
});

describe('the same turn with the preference off', () => {
    it('renders every tool card', async () => {
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A long thought', toolCalls: [...BASHES, REVIEW] });
        await flush();

        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(6);
    });
});
