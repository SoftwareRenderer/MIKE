import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import { tick } from 'svelte';

// "Focus on messages" is a display decision, not a wire one: every byte a turn produced is on screen or one
// click away. What is tested here is which of them the screen keeps, what the one line says about the rest,
// and that opening it gives the turn back — including the tool a person has to answer, which no fold hides.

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
    const entries = [{ id: 'assistant-row', role: 'assistant', content: '', createdAt: new Date().toISOString(), ...entry }];
    const { container } = render(ChatEntries, {
        ...baseProps,
        entries,
        entryMetas: meta,
        lastEntryIdx: 0,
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
        // Only the review summary keeps its card; the reasoning stays off screen too.
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(1);
        expect(container.querySelector('.reasoning-content')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeNull();
    });

    it('spins and rates while the turn has no text of its own', async () => {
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

describe('the same turn with the preference off', () => {
    it('renders every tool card', async () => {
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A long thought', toolCalls: [...BASHES, REVIEW] });
        await flush();

        expect(container.querySelector('.turn-fold')).toBeNull();
        expect(container.querySelectorAll('.tool-call-entry')).toHaveLength(6);
    });
});
