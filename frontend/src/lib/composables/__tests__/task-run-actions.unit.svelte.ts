import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import { tick } from 'svelte';
import { StreamState } from '$lib/services/stream-state.svelte';
import { streamingTaskStore } from '$lib/stores/streaming-tasks.svelte';
import type { ChatEntry } from '$lib/types';
import TaskRunActionsHost from './TaskRunActionsHost.svelte';
import type { TaskRunActionDeps } from '$lib/composables/use-task-run-actions.svelte';

// The review bar's buttons, away from the screen that normally wires them: what each press asks the server,
// which row it merges, which read it triggers, and which flag it holds while its request is out.

const { api, dialog, queue } = vi.hoisted(() => ({
    api: {
        stopTask: vi.fn(),
        commitAndDone: vi.fn(),
        moveTask: vi.fn(),
        updateTask: vi.fn(),
        summarizeTask: vi.fn(),
        compactTask: vi.fn(),
    },
    dialog: {
        showCommitDialog: vi.fn(),
        showCompressContextDialog: vi.fn(),
        showToast: vi.fn(),
    },
    queue: { release: vi.fn() },
}));

vi.mock('$lib/api', () => ({
    stopTask: (...a: unknown[]) => api.stopTask(...a),
    commitAndDone: (...a: unknown[]) => api.commitAndDone(...a),
    moveTask: (...a: unknown[]) => api.moveTask(...a),
    updateTask: (...a: unknown[]) => api.updateTask(...a),
    summarizeTask: (...a: unknown[]) => api.summarizeTask(...a),
    compactTask: (...a: unknown[]) => api.compactTask(...a),
}));

vi.mock('$lib/stores', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/stores')>();
    return { ...actual, dialogStore: dialog };
});

vi.mock('$lib/stores/commit-queue.svelte', () => ({ commitQueueStore: queue }));

beforeEach(() => {
    vi.clearAllMocks();
    dialog.showCommitDialog.mockResolvedValue('a message');
    dialog.showCompressContextDialog.mockResolvedValue(true);
    api.stopTask.mockResolvedValue({ execution_state: 'paused' });
    api.commitAndDone.mockResolvedValue({ status: 'done', execution_state: 'done' });
    api.moveTask.mockResolvedValue({ status: 'in_progress', execution_state: 'running' });
    api.updateTask.mockResolvedValue({});
    api.summarizeTask.mockResolvedValue({});
    api.compactTask.mockResolvedValue({ summary: 'the summary' });
});

afterEach(cleanup);

function entry(id: string, role: string, extra: Partial<ChatEntry> = {}): ChatEntry {
    return { id, role, content: role, createdAt: '2026-01-01T00:00:00.000Z', isStreaming: false, ...extra } as ChatEntry;
}

/** A value the test can move and the composable's effects can see move with it. */
function reactiveBox<T>(initial: T) {
    let value = $state(initial);
    return { get: () => value, set: (next: T) => { value = next; } };
}

function mount(overrides: Partial<TaskRunActionDeps> = {}) {
    const stream = new StreamState();
    const calls: string[] = [];
    const deps: TaskRunActionDeps = {
        projectId: () => 'p1',
        taskId: () => 't1',
        prompt: () => 'the prompt',
        stream,
        executionState: () => 'running',
        running: () => streamingTaskStore.has('t1'),
        readAgainst: () => 'running',
        model: () => 'model-a',
        providerUrl: () => 'https://provider',
        providerName: () => 'Provider',
        isAgent: () => false,
        isSummarizing: () => false,
        markNotStreaming: () => { streamingTaskStore.delete('t1'); calls.push('markNotStreaming'); },
        lastAnswer: () => undefined,
        newEntryId: () => 'gen-1',
        reload: async (executionState) => { calls.push(`reload:${executionState}`); },
        mergeIntoBoard: (updated) => { calls.push(`merge:${updated.status}`); },
        noteRow: (executionState, readAgainst) => { calls.push(`note:${executionState}:${readAgainst}`); },
        claimSent: (prompt) => { calls.push(`claim:${prompt}`); },
        scroll: (force) => { calls.push(`scroll:${force ? 'force' : 'bottom'}`); },
        commitTarget: () => ({ branch: 'main', publish: false }),
        ...overrides,
    };
    const utils = render(TaskRunActionsHost, { props: { deps } });
    const press = async (name: string) => {
        await fireEvent.click(utils.container.querySelector(`[data-action="${name}"]`)!);
        await new Promise(resolve => setTimeout(resolve, 0));
    };
    const flag = (name: string) => utils.container.querySelector(`[data-flag="${name}"]`)?.textContent;
    return { ...utils, stream, calls, press, flag };
}

describe('Stop', () => {
    it('ends the open turn locally, notes the row the server returned, and re-reads believing it', async () => {
        const { stream, calls, press } = mount();
        streamingTaskStore.add('t1');
        stream.state.entries = [entry('u1', 'user'), entry('a1', 'assistant', { isStreaming: true })];
        stream.state.currentAssistantId = 'a1';
        stream.state.awaitingResponse = true;

        await press('stop');

        expect(streamingTaskStore.has('t1')).toBe(false);
        expect(stream.state.entries.map(e => e.id)).toEqual(['u1']);
        expect(stream.state.awaitingResponse).toBe(false);
        expect(api.stopTask).toHaveBeenCalledWith('p1', 't1', {});
        expect(calls).toContain('markNotStreaming');
        expect(calls).toContain('note:paused:running');
        expect(calls).toContain('reload:paused');
    });

    it('ends the open turn once the row says the run is over', async () => {
        const { stream, press } = mount({ executionState: () => 'paused' });
        const ended = vi.spyOn(stream, 'endOpenTurn');
        stream.state.entries = [entry('a1', 'assistant', { isStreaming: true })];
        api.stopTask.mockResolvedValue({ execution_state: 'paused' });

        await press('stop');

        expect(ended).toHaveBeenCalled();
    });
});

describe('Start', () => {
    it('moves the column without a second message when the task is already answered', async () => {
        const { calls, press, stream } = mount({ lastAnswer: () => entry('a1', 'assistant') });

        await press('start');

        expect(api.moveTask).toHaveBeenCalledWith('p1', 't1', 'in_progress');
        expect(calls).toContain('merge:in_progress');
        expect(calls).not.toContain('claim:the prompt');
        expect(stream.state.awaitingResponse).toBe(false);
    });

    it('claims the prompt and awaits the first token for an unanswered task', async () => {
        const { calls, press, stream, flag } = mount();

        await press('start');

        expect(calls).toContain('claim:the prompt');
        expect(calls).toContain('scroll:bottom');
        expect(stream.state.awaitingResponse).toBe(true);
        expect(flag('starting')).toBe('false');
    });

    it('writes the chosen model to the row before moving it', async () => {
        const { press } = mount();

        await press('start');

        expect(api.updateTask).toHaveBeenCalledWith('p1', 't1', {
            model_name: 'model-a',
            llama_server_url: 'https://provider',
        });
    });

    // The toast is this button's only surface for a refused start: the card slides back on its own.
    it('toasts the reason the server gave when the move is refused', async () => {
        api.moveTask.mockRejectedValue(new Error("check out the task's branch failed: fatal: 'task/x' is already checked out at '/worktrees/p/t1'"));
        const { press, stream, flag } = mount();

        await press('start');

        expect(dialog.showToast).toHaveBeenCalledWith(expect.stringContaining('already checked out at'), 'error');
        expect(stream.state.awaitingResponse).toBe(false);
        expect(flag('starting')).toBe('false');
    });

    it('toasts the reason when an answered task is refused its column move', async () => {
        api.moveTask.mockRejectedValue(new Error('the branch is held by another checkout'));
        const { press } = mount({ lastAnswer: () => entry('a1', 'assistant') });

        await press('start');

        expect(dialog.showToast).toHaveBeenCalledWith('Error: the branch is held by another checkout', 'error');
    });
});

describe('Commit and Done', () => {
    it('merges the row the commit returned, re-reads, and releases the queue', async () => {
        const { calls, press, flag } = mount();

        await press('commit');

        expect(api.commitAndDone).toHaveBeenCalledWith('p1', 't1', 'a message');
        expect(calls).toContain('merge:done');
        expect(calls).toContain('reload:done');
        expect(queue.release).toHaveBeenCalledWith('p1', 't1');
        expect(flag('committing')).toBe('false');
    });

    // The dialog's confirm button words itself from these two, so the card, the review bar and the dialog
    // cannot name three different actions for one click (docs/commit-and-done.md → The push lane).
    it('hands the dialog the branch and the publish answer it labels itself with', async () => {
        const { press } = mount({ commitTarget: () => ({ branch: 'published/branch', publish: true }) });

        await press('commit');

        expect(dialog.showCommitDialog).toHaveBeenCalledWith(expect.objectContaining({
            mergeTarget: 'published/branch',
            publish: true,
        }));
    });

    it('holds a second press out while the first commit is still asked about', async () => {
        let resolveDialog: (message: string) => void = () => {};
        dialog.showCommitDialog.mockReturnValue(new Promise<string>(resolve => { resolveDialog = resolve; }));
        const { press, flag } = mount();

        await press('commit');
        await press('commit');
        expect(flag('committing')).toBe('true');
        expect(dialog.showCommitDialog).toHaveBeenCalledTimes(1);

        resolveDialog('a message');
        await new Promise(resolve => setTimeout(resolve, 0));

        expect(api.commitAndDone).toHaveBeenCalledTimes(1);
        expect(flag('committing')).toBe('false');
    });

    it('releases the queue when the commit fails', async () => {
        api.commitAndDone.mockRejectedValue(new Error('merge conflict'));
        const { press, flag } = mount();

        await press('commit');

        expect(queue.release).toHaveBeenCalledWith('p1', 't1');
        expect(flag('committing')).toBe('false');
        expect(dialog.showToast).toHaveBeenCalledWith('Error: merge conflict');
    });

    it('moves to Done without committing, and tells the owner of navigation', async () => {
        const onDone = vi.fn();
        const { calls, press } = mount({ onDone });

        await press('move-to-done');

        expect(api.moveTask).toHaveBeenCalledWith('p1', 't1', 'done');
        expect(calls).toContain('merge:in_progress');
        expect(calls).toContain('reload:running');
        expect(onDone).toHaveBeenCalled();
    });
});

describe('Compress context', () => {
    it('appends the summary an agent compacted itself', async () => {
        const { stream, press } = mount({ isAgent: () => true });
        stream.state.entries = [entry('u1', 'user')];

        await press('summarize');

        expect(api.compactTask).toHaveBeenCalledWith('p1', 't1');
        expect(stream.state.entries.map(e => e.role)).toEqual(['user', 'summarization']);
        expect(stream.state.entries[1].content).toBe('the summary');
    });

    it('asks a plain model to summarize in the background', async () => {
        const { stream, press } = mount();

        await press('summarize');

        expect(api.summarizeTask).toHaveBeenCalledWith('p1', 't1');
        expect(stream.state.entries).toHaveLength(0);
    });

    it('clears the queued notices when the row stops saying summarizing', async () => {
        const summarizing = reactiveBox(true);
        const { stream, press } = mount({ isSummarizing: summarizing.get });
        stream.state.entries = [entry('u1', 'user', { queued: true })];

        await press('summarize');
        expect(stream.state.entries[0].queued).toBe(true);

        summarizing.set(false);
        await tick();

        expect(stream.state.entries[0].queued).toBe(false);
    });
});
