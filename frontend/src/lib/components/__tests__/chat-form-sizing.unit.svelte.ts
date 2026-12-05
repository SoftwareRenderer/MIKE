// @vitest-environment jsdom
// CHAT FORM — THE COMPOSER'S HEIGHT IS NOT A VALUE THE COMPONENT STORES
// The stylesheet sizes the box, so the component never writes `style.height`. An inline height means the
// one-line box came back. jsdom lays nothing out, so this file proves only that no height is written; the
// height a browser gives the box is held by tests/e2e/chat-draft-persistence.spec.ts.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, cleanup } from '@testing-library/svelte';
import { tick } from 'svelte';

import ChatForm from '$lib/components/Chat/ChatForm.svelte';

const baseProps = {
    projectId: 'proj-1',
    taskId: 'task-1',
    onSubmit: vi.fn(),
};

/** DRAFT is long enough that a one-line box cannot hold it. */
const DRAFT = 'the message the person was still writing when they left the task\n'
    + 'and kept writing\nand kept writing\nand never sent';

beforeEach(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }));
    Element.prototype.scrollIntoView = vi.fn();
});

afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
});

function renderForm(props = {}) {
    const { container, component, rerender } = render(ChatForm, { props: { ...baseProps, ...props } });
    const textarea = container.querySelector<HTMLTextAreaElement>('#chat-message-input')!;
    return { container, textarea, rerender, component: component as unknown as ChatFormExposed };
}

/** ChatFormExposed names the two methods a parent calls through `bind:this`. */
interface ChatFormExposed {
    focus(): void;
    restoreDraft(text: string, images?: Array<{ mimeType: string; data: string }>): void;
}

describe('ChatForm leaves its box to the stylesheet', () => {
    it('writes no height for the empty box it mounts with', () => {
        const { textarea } = renderForm();
        expect(textarea.style.height).toBe('');
    });

    it('writes no height as the person types', () => {
        const { textarea } = renderForm();
        fireEvent.input(textarea, { target: { value: DRAFT } });
        expect(textarea.style.height).toBe('');
    });

    it('writes no height when the draft arrives after the box was mounted', async () => {
        // The drafts store's answer, which arrives after the mount: an empty box the parent fills.
        const { textarea, rerender } = renderForm();
        await rerender({ value: DRAFT });
        expect(textarea.value).toBe(DRAFT);
        expect(textarea.style.height).toBe('');
    });

    it('writes no height for a draft handed back after a send failed for good', () => {
        const { textarea, component } = renderForm();
        component.restoreDraft(DRAFT);
        expect(textarea.style.height).toBe('');
    });

    it('writes no height when a send empties the box', async () => {
        const { container, textarea } = renderForm();
        fireEvent.input(textarea, { target: { value: DRAFT } });
        fireEvent.submit(container.querySelector('form')!);
        await tick();
        expect(textarea.value).toBe('');
        expect(textarea.style.height).toBe('');
    });
});
