import { transcriptStream } from './chat-entries-stream';
import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';

// Which branch draws an entry is layout, not a verdict on what the row can show: the collapsed turn's
// thinking notice arrives through the ordinary entry branch, and a branch that forgets the count leaves the
// reader a "Show reasoning" toggle over a call still thinking. The handler and the block were both tested;
// this is the wiring between them.

window.matchMedia = vi.fn().mockImplementation((query: string) => ({
    matches: false,
    media: query,
    onchange: null,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    dispatchEvent: vi.fn(),
}));

vi.mock('$lib/api', () => ({ getTaskMessageFull: vi.fn(), uploadTaskFile: vi.fn() }));
vi.mock('$lib/constants', () => ({ SCROLL_BOTTOM_THRESHOLD: 100 }));

import ChatEntries from '$lib/components/Chat/ChatEntries.svelte';
import { createChatFollow } from '$lib/composables/use-chat-follow.svelte';
import { StreamState } from '$lib/services/stream-state.svelte';
import { createStreamHandler, type StreamHandlerCallbacks } from '$lib/services/stream-handler';
import { getTaskMessageFull } from '$lib/api';
import { appStore } from '$lib/stores';
import type { Config, StreamEvent } from '$lib/types';
import { t } from '$lib/i18n';

async function flush() {
    for (let i = 0; i < 6; i++) await Promise.resolve();
}

const baseProps = {
    lastEntryIdx: 0,
    threads: [],
    stream: transcriptStream(),
    isAgentSelected: () => false,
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

afterEach(() => {
    cleanup();
    vi.useRealTimers();
    appStore.config = null;
});

/** The shape every test here reads: reasoning withheld, and nothing folded away from the row under test. */
function collapsedChat(over: Partial<Config> = {}): Config {
    return { collapse_reasoning: true, focus_on_messages: false, ...over } as Config;
}

beforeEach(() => {
    appStore.config = collapsedChat();
});

describe('a collapsed call as the ordinary entry branch draws it', () => {
    it('says it is thinking, at this rate, instead of offering the reasoning it cannot show', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const container = await renderFed([count(800), count(8800)], 2000);

        const pending = container.querySelector('.reasoning-pending');
        expect(pending?.textContent).toContain(t('chat.reasoning.processing'));
        expect(pending?.textContent).toContain('tok/s');
        expect(container.querySelector('.reasoning-toggle')).toBeNull();
    });

    it('offers the toggle once the call is over and the reasoning stays in the row', async () => {
        const container = renderAssistant({
            isStreaming: false,
            hasReasoning: true,
            reasoningContent: '[HIDDEN]',
            // The closer named this row, so its read holds the withheld text.
            reasoningRowId: 'assistant-row',
        });
        await flush();

        expect(container.querySelector('.reasoning-pending')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeTruthy();
    });

    // The state while a turn's tool call runs: the entry still streams, its reasoning was never sent, its
    // count is closed. Only a count says thinking is arriving, so neither half alone raises the notice.
    it('says nothing about thinking while the tool call it asked for is running', async () => {
        const container = renderAssistant({
            isStreaming: true,
            hasReasoning: true,
            reasoningContent: '[HIDDEN]',
            reasoningRowId: 'assistant-row',
            toolCalls: [{ toolId: 'tc-1', toolName: 'bash', args: { command: 'ls' }, isPending: true, startedAt: Date.now() }],
        });
        await flush();

        expect(container.querySelector('.reasoning-pending')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeTruthy();
    });
});

// The frames, not the block, decide whether a count still describes a run — and a stop is where they can
// disagree, leaving the ring turning over a task nobody is running.
function streamCallbacks(): StreamHandlerCallbacks {
    return {
        genId: (() => { let n = 0; return () => `id${++n}xxxxx`; })(),
        scroll: vi.fn(),
        markStreaming: vi.fn(),
        markNotStreaming: vi.fn(),
        onRefreshDiff: vi.fn(),
        onThreadSwitch: vi.fn(),
        loadHistory: vi.fn(),
        updateActiveThread: vi.fn(),
        updateThreadUrl: vi.fn(),
        // The frames these drives stream arrive during a run.
        runInFlight: () => true,
    };
}

async function renderFrames(frames: StreamEvent[], atMs = 0) {
    const stream = new StreamState();
    const handleEvent = createStreamHandler(stream, streamCallbacks());
    for (const frame of frames) handleEvent(frame, false);
    if (atMs > 0) vi.advanceTimersByTime(atMs);
    const { container } = render(ChatEntries, {
        ...baseProps,
        entries: stream.state.entries,
        entryMetas: meta.map((m, i) => ({ ...m, isLastUserMessage: i === stream.state.entries.length - 1 })),
        lastEntryIdx: Math.max(0, stream.state.entries.length - 1),
        follow: createChatFollow(),
    });
    await flush();
    return container;
}

const count = (chars: number, message_id?: string): StreamEvent => ({ type: 'reasoning_progress', data: { chars, message_id } });
const status = (state: string, activity?: string): StreamEvent => ({ type: 'status', data: { state, activity } });
const runEnded = (): StreamEvent => ({
    type: 'complete',
    data: { state: 'idle', model_name: 'm', prompt_tokens: 10, predicted_tokens: 20 },
});
const announced = (toolId: string, toolName: string, rawArgs: string): StreamEvent => ({
    type: 'tool_call',
    data: { tool_id: toolId, tool_name: toolName, args: {}, raw_args: rawArgs },
});
const grew = (toolId: string, toolName: string, rawArgsDelta: string): StreamEvent => ({
    type: 'tool_call',
    data: { tool_id: toolId, tool_name: toolName, args: {}, raw_args_delta: rawArgsDelta },
});

/**
 * renderFed draws the conversation first and then streams the frames into it, `everyMs` apart. A figure that
 * prices what the row watched arrive cannot be staged any other way: `renderFrames` delivers every frame
 * before the row exists, leaving it nothing to have watched.
 */
async function renderFed(frames: StreamEvent[], everyMs: number) {
    const stream = new StreamState();
    const handleEvent = createStreamHandler(stream, streamCallbacks());
    // Fresh identities per reading: the handler grows an entry in place, which the live screen sees through the
    // store's proxy and a re-render of a plain array would not.
    const view = () => ({
        entries: stream.state.entries.map((e) => ({ ...e, toolCalls: e.toolCalls?.map((tc) => ({ ...tc })) })),
        entryMetas: stream.state.entries.map((_, i) => ({ ...meta[0], isLastUserMessage: i === stream.state.entries.length - 1 })),
        lastEntryIdx: Math.max(0, stream.state.entries.length - 1),
    });
    const { container, rerender } = render(ChatEntries, { ...baseProps, ...view(), follow: createChatFollow() });
    await flush();
    for (const frame of frames) {
        await vi.advanceTimersByTimeAsync(everyMs);
        handleEvent(frame, false);
        await rerender(view());
        await flush();
    }
    return container;
}

describe('what the frames leave on screen once the run is stopped', () => {
    it('turns nothing after the stop that ended the run', async () => {
        const container = await renderFrames([count(400), count(900), status('paused', 'Task paused by user')]);

        expect(container.querySelector('.reasoning-pending')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeNull();
    });

    it('still says it is thinking while that same run runs', async () => {
        const container = await renderFrames([count(900)]);

        expect(container.querySelector('.reasoning-pending')?.textContent).toContain(t('chat.reasoning.processing'));
    });

    // The cancelled call flushes what it buffered after the transition, and that late count is not a run.
    it('is not repainted by the late count of the run that ended', async () => {
        const container = await renderFrames([status('paused'), count(1200)]);

        expect(container.querySelector('.reasoning-pending')).toBeNull();
    });
});

// The card is where the model spends its time on an edit turn, and the server never sends its argument text
// as reasoning: priced on the count alone, the figure fell toward zero over a big file.
describe('what the frames price into the figure', () => {
    it('prices the arguments a call is still writing', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);

        // Eleven seconds between each frame: the file is written at a pace a provider keeps, not all at once.
        const container = await renderFed([
            count(4000),
            announced('tc-1', 'edit_file', 'x'.repeat(24000)),
            grew('tc-1', 'edit_file', 'x'.repeat(20000)),
        ], 11_000);

        // Eleven thousand estimated tokens over the twenty-two seconds it took. The thought the first count
        // already carried prices nothing: the row was not watching when it arrived.
        expect(container.querySelector('.reasoning-pending')?.textContent).toContain(t('chat.reasoning.rate', { rate: '500' }));
    });

    it('prices only the thought of a call that asked for nothing', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);

        const container = await renderFed([count(400), count(4400)], 8000);

        expect(container.querySelector('.reasoning-pending')?.textContent).toContain(t('chat.reasoning.rate', { rate: '125' }));
    });
});

// The preference is the server's, and the block learns it only through what the entry branch hands over. A
// collapsed turn still sends the reasoning of a row whose reasoning is that row's whole answer, so the screen
// — not the wire — is what keeps it out of the reader's way until they ask.
describe('a whole-answer reasoning under the collapse preference', () => {
    it('opens by itself with the preference off', async () => {
        appStore.config = collapsedChat({ collapse_reasoning: false });
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A short thought' });
        await flush();

        expect(container.querySelector('.reasoning-content')?.textContent).toBe('A short thought');
    });

    it('waits for the reader with the preference on, and needs no read to oblige them', async () => {
        const container = renderAssistant({ hasReasoning: true, reasoningContent: 'A short thought' });
        await flush();

        const toggle = container.querySelector('button.reasoning-toggle');
        expect(toggle).toBeTruthy();
        expect(container.querySelector('.reasoning-content')).toBeNull();

        await fireEvent.click(toggle!);
        await flush();

        expect(container.querySelector('.reasoning-content')?.textContent).toBe('A short thought');
        expect(getTaskMessageFull).not.toHaveBeenCalled();
    });
});

// A count is not an address. Only the closer — the same frame with `message_id` — says which row stores the
// reasoning, so a view that never saw it has nothing to ask.
describe('the count a closer never answered', () => {
    it('offers no toggle over reasoning this screen cannot read back', async () => {
        const container = await renderFrames([count(900), runEnded()]);

        expect(container.querySelector('.reasoning-pending')).toBeNull();
        expect(container.querySelector('.reasoning-toggle')).toBeNull();
    });

    it('offers the toggle over the row the closer named, and reads that row back', async () => {
        vi.mocked(getTaskMessageFull).mockResolvedValue({ reasoning_content: 'What it thought' } as never);
        const container = await renderFrames([count(900), count(900, 'row-9')]);

        const toggle = container.querySelector('button.reasoning-toggle');
        expect(toggle).toBeTruthy();

        await fireEvent.click(toggle!);
        await flush();

        expect(getTaskMessageFull).toHaveBeenCalledWith('test-project', 'test-task', 'row-9');
        expect(container.querySelector('.reasoning-content')?.textContent).toBe('What it thought');
    });
});
