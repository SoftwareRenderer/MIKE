import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';

// The editor reports its own unsaved text, so the registration is tested from the component: a field matching
// its row registers nothing, a changed field registers, and Cancel or Save registers nothing again.

window.matchMedia = vi.fn().mockImplementation((query: string) => ({
    matches: false,
    media: query,
    onchange: null,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    dispatchEvent: vi.fn(),
}));

const mocks = vi.hoisted(() => ({ showConfirm: vi.fn() }));

vi.mock('$lib/api', () => ({ getTaskMessageFull: vi.fn(), uploadTaskFile: vi.fn() }));
vi.mock('$lib/stores', () => ({ dialogStore: { showConfirm: (...args: unknown[]) => mocks.showConfirm(...args) } }));

import ChatMessage from '$lib/components/Chat/ChatMessage.svelte';
import { confirmDiscardUnsavedEdits } from '$lib/services/unsaved-edits';

afterEach(() => {
    cleanup();
    vi.clearAllMocks();
});

const FORK_TITLE = 'Edit / new thread';
const ORIGINAL = 'the original question';
const CHANGED = 'reworded, unfinished';

function renderUser(props: Record<string, unknown> = {}) {
    return render(ChatMessage, {
        props: { role: 'user', content: ORIGINAL, messageId: 'm1', taskStatus: 'in_progress', onFork: vi.fn(async () => { }), ...props },
    });
}

async function openEditor(container: HTMLElement) {
    await fireEvent.click(container.querySelector(`button[title="${FORK_TITLE}"]`)!);
    await tick();
    return container.querySelector('.edit-form textarea') as HTMLTextAreaElement;
}

async function type(container: HTMLElement, text: string) {
    const textarea = container.querySelector('.edit-form textarea') as HTMLTextAreaElement;
    textarea.value = text;
    await fireEvent.input(textarea);
    await tick();
}

describe('the guard an open editor registers', () => {
    it('does not ask while the field matches its row', async () => {
        const { container } = renderUser();
        await openEditor(container);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });

    it('asks while the field holds other text', async () => {
        const { container } = renderUser();
        await openEditor(container);
        await type(container, CHANGED);
        mocks.showConfirm.mockResolvedValue(false);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(false);
        expect(mocks.showConfirm).toHaveBeenCalledTimes(1);
    });

    it('asks when an image is removed and the text is unchanged', async () => {
        const { container } = renderUser({
            attachments: [{ mimeType: 'image/png', data: 'aGVsbG8=' }],
        });
        await openEditor(container);
        await fireEvent.click(container.querySelector('.edit-attachment-chip .remove-attachment')!);
        await tick();
        mocks.showConfirm.mockResolvedValue(true);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).toHaveBeenCalledTimes(1);
    });

    it('stops asking when the field matches its row again', async () => {
        const { container } = renderUser();
        await openEditor(container);
        await type(container, CHANGED);
        await type(container, ORIGINAL);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });

    it('does not ask after Cancel', async () => {
        const { container } = renderUser();
        await openEditor(container);
        await type(container, CHANGED);
        await fireEvent.click(container.querySelector('.btn-edit-cancel')!);
        await waitFor(() => expect(container.querySelector('.edit-form')).toBeNull());
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });

    it('does not ask after a save', async () => {
        const { container } = renderUser({
            isFirstUserMessage: false, isLastUserMessage: true, onSend: vi.fn(async () => { }),
        });
        await openEditor(container);
        await type(container, CHANGED);
        await fireEvent.click(container.querySelector('.btn-edit-submit')!);
        await waitFor(() => expect(container.querySelector('.edit-form')).toBeNull());
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });
});
