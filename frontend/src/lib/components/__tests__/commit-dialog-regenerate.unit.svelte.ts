// @vitest-environment jsdom
// The commit dialog asks the model for its message again, the way a chat row regenerates an answer.
// The stream is the API layer's (`streamCommitPreview`), so these script its frames and pin what the
// dialog does to the field and to the request.
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import CommitDialog from '$lib/components/Chat/CommitDialog.svelte';
import type { CommitPreviewFrame } from '$lib/api/tasks';
import { dialogStore } from '$lib/stores';
import { t } from '$lib/i18n';

vi.mock('$lib/api/tasks', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/api/tasks')>()),
    streamCommitPreview: (...args: unknown[]) => api.streamCommitPreview(...args),
}));

const api = vi.hoisted(() => ({ streamCommitPreview: vi.fn() }));

const REGENERATE = 'button[aria-label="Regenerate commit message"]';

// Svelte 5 effects flush on the microtask queue.
async function flush() {
    for (let i = 0; i < 6; i++) await Promise.resolve();
}

const META: CommitPreviewFrame = { event: 'metadata', authorName: 'Dev', authorEmail: 'dev@example.com', mergeTarget: 'main', publish: false };
const PUBLISHING_META: CommitPreviewFrame = { event: 'metadata', authorName: 'Dev', authorEmail: 'dev@example.com', mergeTarget: 'task/published', publish: true };
const token = (content: string): CommitPreviewFrame => ({ event: 'token', content });
const done = (content: string): CommitPreviewFrame => ({ event: 'done', content });

/**
 * Yields the scripted frames in order. A promise in the list is awaited first, which holds a
 * generation open at the moment a test reads.
 */
async function* frameStream(...frames: Array<CommitPreviewFrame | Promise<void>>) {
    for (const frame of frames) {
        if (frame instanceof Promise) await frame;
        else yield frame;
    }
}

function commitTextarea(container: HTMLElement): HTMLTextAreaElement {
    const textarea = container.querySelector<HTMLTextAreaElement>('.commit-textarea');
    if (!textarea) throw new Error('the commit dialog renders no message field');
    return textarea;
}

function progressRow(container: HTMLElement): HTMLElement | null {
    return container.querySelector('.commit-progress');
}

function regenerateButton(container: HTMLElement): HTMLElement | null {
    return container.querySelector<HTMLElement>(REGENERATE);
}

function confirmButton(container: HTMLElement): HTMLButtonElement | null {
    return container.querySelector<HTMLButtonElement>('.modal-footer .btn-primary');
}

afterEach(() => {
    cleanup();
    vi.clearAllMocks();
    dialogStore.commitDialogSlot.clear();
});

describe('the commit dialog regenerate control', () => {
    it('waits for the generation to finish, then replaces the message with a second one', async () => {
        let releaseFirst: () => void = () => {};
        const firstHold = new Promise<void>((resolve) => { releaseFirst = resolve; });
        let releaseSecond: () => void = () => {};
        const secondHold = new Promise<void>((resolve) => { releaseSecond = resolve; });
        api.streamCommitPreview.mockImplementationOnce(() =>
            frameStream(META, token('Fix '), token('the gate'), firstHold, done('Fix the gate')));
        api.streamCommitPreview.mockImplementationOnce(() =>
            frameStream(META, secondHold, token('Ship '), token('the gate'), done('Ship the gate')));

        const { container } = render(CommitDialog);
        dialogStore.showCommitDialog({ message: '', projectId: 'p1', taskId: 't1' });

        // Mid-generation the line carries the spinner and no way to start another call.
        await waitFor(() => expect(commitTextarea(container).value).toBe('Fix the gate'));
        expect(progressRow(container)).not.toBeNull();
        expect(regenerateButton(container)).toBeNull();

        releaseFirst();
        await waitFor(() => expect(progressRow(container)).toBeNull());
        const button = await waitFor(() => {
            const b = regenerateButton(container);
            if (!b) throw new Error('a finished generation offers no way to ask again');
            return b;
        });

        await fireEvent.click(button);

        expect(api.streamCommitPreview).toHaveBeenCalledTimes(2);
        expect(api.streamCommitPreview.mock.calls[1].slice(0, 2)).toEqual(['p1', 't1']);
        await waitFor(() => expect(progressRow(container)).not.toBeNull());
        expect(commitTextarea(container).value).toBe('');
        expect(regenerateButton(container)).toBeNull();

        releaseSecond();
        await waitFor(() => expect(commitTextarea(container).value).toBe('Ship the gate'));
        expect(regenerateButton(container)).not.toBeNull();
    });

    it('discards what the person typed over the generated message', async () => {
        api.streamCommitPreview.mockImplementationOnce(() => frameStream(META, token('Fix the gate'), done('Fix the gate')));
        api.streamCommitPreview.mockImplementationOnce(() => frameStream(META, token('Rewritten'), done('Rewritten')));

        const { container } = render(CommitDialog);
        dialogStore.showCommitDialog({ message: '', projectId: 'p1', taskId: 't1' });
        await waitFor(() => expect(commitTextarea(container).value).toBe('Fix the gate'));

        const textarea = commitTextarea(container);
        textarea.value = 'typed over the message';
        await fireEvent.input(textarea);
        expect(textarea.value).toBe('typed over the message');

        await fireEvent.click(regenerateButton(container) as HTMLElement);

        await waitFor(() => expect(commitTextarea(container).value).toBe('Rewritten'));
        expect(textarea.value).toBe('Rewritten');
    });

    it('is not offered for a commit with no task', async () => {
        const { container } = render(CommitDialog);
        dialogStore.showCommitDialog({ message: 'A draft written elsewhere' });
        await flush();

        expect(commitTextarea(container).value).toBe('A draft written elsewhere');
        expect(regenerateButton(container)).toBeNull();
        expect(api.streamCommitPreview).not.toHaveBeenCalled();
    });

    // The screen's guess is only the opening label: the server's own answer about this task's branch is what
    // the button ends up saying.
    it('re-words its confirm button when the stream says the project publishes branches', async () => {
        api.streamCommitPreview.mockImplementationOnce(() =>
            frameStream(PUBLISHING_META, token('Ship the gate'), done('Ship the gate')));

        const { container } = render(CommitDialog);
        dialogStore.showCommitDialog({
            message: '',
            projectId: 'p1',
            taskId: 't1',
            mergeTarget: 'main',
            publish: false,
        });

        await waitFor(() => expect(commitTextarea(container).value).toBe('Ship the gate'));
        expect(confirmButton(container)?.textContent?.trim()).toBe(t('chat.review.pushBranchAndDone'));
    });
});
