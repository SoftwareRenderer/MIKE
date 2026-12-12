// @vitest-environment jsdom
// The toast's button is the only way a reverted change comes back, so it has to be a real button that
// answers to a click — and one click has to be enough. The words are this test's own: which sentence a
// toast wears is the catalog's claim, not this one's.
import { describe, it, expect, afterEach, vi } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import Toast from '$lib/components/Toast.svelte';
import { dialogStore } from '$lib/stores';

const MESSAGE = 'Rows went back where they came from';
const LABEL = 'Put them back';

afterEach(() => {
    cleanup();
    dialogStore.dismissToast();
});

describe('a toast that offers to put a write back', () => {
    it('renders the offer as a button and runs it once, taking the toast with it', async () => {
        const run = vi.fn();
        dialogStore.showToast(MESSAGE, 'success', undefined, { label: LABEL, run });

        const { container } = render(Toast);
        const button = container.querySelector<HTMLButtonElement>('button.toast-action');
        expect(button?.textContent).toBe(LABEL);

        fireEvent.click(button!);
        expect(run).toHaveBeenCalledTimes(1);
        expect(dialogStore.toast).toBeNull();
        await waitFor(() => expect(container.querySelector('button.toast-action')).toBeNull());
        // The node is gone from the toast, so a second press has nothing left to press.
        fireEvent.click(button!);
        expect(run).toHaveBeenCalledTimes(1);
    });

    it('renders no button for a message that asks for no click', () => {
        dialogStore.showToast(MESSAGE, 'success');

        const { container } = render(Toast);
        expect(container.querySelector('button')).toBeNull();
        expect(container.querySelector('.toast')?.textContent?.trim()).toBe(MESSAGE);
    });
});
