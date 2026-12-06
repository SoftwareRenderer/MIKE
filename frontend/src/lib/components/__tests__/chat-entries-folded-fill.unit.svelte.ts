import { describe, it, expect, vi, beforeEach, afterEach, beforeAll } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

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

// The fold takes rows out of the layout, and a transcript shorter than its own scroller has no top edge to
// reach — the only thing that asks for the older pages. These tests say when the layout has to ask instead.
// The fetch itself is `chat-window-scroll.spec.ts`; which rows the fold hides is
// `chat-focus-messages.unit.svelte.ts`.

async function flush() {
    for (let i = 0; i < 6; i++) await Promise.resolve();
}

// jsdom has no layout, so every element reports the height the test names. The scroller is the only element
// whose height the rule reads.
const layout = { scrollHeight: 300, clientHeight: 300 };
beforeAll(() => {
    for (const prop of ['scrollHeight', 'clientHeight'] as const) {
        Object.defineProperty(HTMLElement.prototype, prop, { configurable: true, get: () => layout[prop] });
    }
});

const baseProps = {
    threads: [],
    awaitingResponse: false,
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
    onThreadSwitch: vi.fn(),
    onMsgDelete: vi.fn(),
    onMsgFork: vi.fn(),
    onMsgSend: vi.fn(),
    onRegenerate: vi.fn(),
    onNavigateTask: vi.fn(),
};

/** An assistant row of nothing but tool work: no message of its own, so the fold hides it. */
function activityRow(id: string) {
    return {
        id,
        role: 'assistant',
        content: '',
        isStreaming: false,
        createdAt: new Date().toISOString(),
        toolCalls: [{ toolId: `${id}-call`, toolName: 'bash', args: { command: 'ls' }, isPending: false }],
    };
}

const metasFor = (entries: ReturnType<typeof activityRow>[]) => entries
    .map(() => ({ cpState: null, cpThread: null, isLastUserMessage: false, isFirstUserMessage: false }));

function mountRows(rows: ReturnType<typeof activityRow>[], props: Record<string, unknown> = {}) {
    const entries = rows;
    return render(ChatEntries, {
        ...baseProps,
        ...props,
        entries,
        entryMetas: metasFor(entries),
        lastEntryIdx: entries.length - 1,
        follow: createChatFollow(),
    });
}

const RUN = ['a', 'b', 'c', 'd'].map(activityRow);

beforeEach(() => {
    layout.scrollHeight = 300;
    layout.clientHeight = 300;
    appStore.config = { focus_on_messages: true } as Config;
});

afterEach(() => {
    cleanup();
    appStore.config = null;
});

describe('a folded transcript the reader cannot scroll', () => {
    it('asks for the older page, because the top edge that asks is unreachable', async () => {
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        mountRows(RUN, { hasEarlier: true, onLoadEarlier });
        await flush();

        expect(onLoadEarlier).toHaveBeenCalledTimes(1);
    });

    it('leaves the older page to the top edge once the list can scroll', async () => {
        layout.scrollHeight = 1200;
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        mountRows(RUN, { hasEarlier: true, onLoadEarlier });
        await flush();

        expect(onLoadEarlier).not.toHaveBeenCalled();
    });

    it('asks nothing with the fold off: hiding is what took the scroll away', async () => {
        appStore.config = { focus_on_messages: false } as Config;
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        mountRows(RUN, { hasEarlier: true, onLoadEarlier });
        await flush();

        expect(onLoadEarlier).not.toHaveBeenCalled();
    });

    it('asks nothing when there is no older page to ask for', async () => {
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        mountRows(RUN, { hasEarlier: false, onLoadEarlier });
        await flush();

        expect(onLoadEarlier).not.toHaveBeenCalled();
    });

    it('asks nothing while a page is already in flight', async () => {
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        mountRows(RUN, { hasEarlier: true, loadingEarlier: true, onLoadEarlier });
        await flush();

        expect(onLoadEarlier).not.toHaveBeenCalled();
    });

    it('stops at five pages while the fold keeps the transcript shorter than its scroller', async () => {
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        const { rerender } = mountRows(RUN, { hasEarlier: true, onLoadEarlier });
        await flush();

        // Every page lands rows, so every one of them wakes the rule again; the bound is what ends it, whether
        // the pages arrive or the read keeps answering nothing.
        for (let page = 1; page <= 12; page++) {
            const grown = [...RUN, ...Array.from({ length: page }, (_, i) => activityRow(`p${page}-${i}`))];
            await rerender({ entries: grown, entryMetas: metasFor(grown), lastEntryIdx: grown.length - 1 });
            await flush();
        }

        expect(onLoadEarlier).toHaveBeenCalledTimes(5);
    });

    it('gives the pages back once the reader can scroll again', async () => {
        const onLoadEarlier = vi.fn().mockResolvedValue(true);
        const { rerender } = mountRows(RUN, { hasEarlier: true, onLoadEarlier });
        await flush();
        expect(onLoadEarlier).toHaveBeenCalledTimes(1);

        // A row the reader opened, or a taller column: the transcript scrolls, so the top edge owns the ask.
        layout.scrollHeight = 1200;
        const taller = [...RUN, activityRow('e')];
        await rerender({ entries: taller, entryMetas: metasFor(taller) });
        await flush();
        expect(onLoadEarlier).toHaveBeenCalledTimes(1);

        // The fold took the height away again — the reader hid the row that filled it — and the ask starts over.
        layout.scrollHeight = 300;
        const closed = [...taller, activityRow('f')];
        await rerender({ entries: closed, entryMetas: metasFor(closed), lastEntryIdx: closed.length - 1 });
        await flush();
        expect(onLoadEarlier).toHaveBeenCalledTimes(2);
    });
});
