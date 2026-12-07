import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

// jsdom has no matchMedia and ChatMessage reads the viewport through useIsMobile.
window.matchMedia = vi.fn().mockImplementation((query: string) => ({
    matches: false,
    media: query,
    onchange: null,
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    dispatchEvent: vi.fn(),
}));

// The API layer (and through it IndexedDB) is reached transitively; nothing here makes a request.
vi.mock('$lib/api', () => ({ getTaskMessageFull: vi.fn(), uploadTaskFile: vi.fn() }));

import ChatMessage from '$lib/components/Chat/ChatMessage.svelte';
import { t } from '$lib/i18n';

afterEach(cleanup);

// Read from the catalog, never copied out of it: the claim is that a known kind is worded by the
// catalog and not by the row, and a copied sentence makes every rewording a test failure.
const PAUSE_SENTENCE = t('chat.system.memoryPaused');

describe('system note — a memory pause is drawn as a warning, not an error', () => {
    it('draws a severity="warning" system row in the warning style', () => {
        const { container } = render(ChatMessage, {
            role: 'system', severity: 'warning', kind: 'memory_pressure',
            content: 'Task has been temporarily paused due to memory pressure, and will automatically resume',
        });
        const card = container.querySelector('.system-card') as Element;
        expect(card.classList.contains('system-warning')).toBe(true);
        expect(card.classList.contains('system-info')).toBe(false);
    });

    it('words the pause from the catalog, ignoring the text stored on the row', () => {
        const { container } = render(ChatMessage, {
            role: 'system', severity: 'warning', kind: 'memory_pressure',
            content: 'Row text written by a server this catalog does not match',
        });
        const body = container.querySelector('.system-message') as Element;
        expect(body.textContent).toBe(PAUSE_SENTENCE);
    });

    it('keeps the auto-resume note in the quiet style and words it from the catalog', () => {
        const { container } = render(ChatMessage, {
            role: 'system', severity: 'info', kind: 'memory_resumed', content: 'resumed',
        });
        const card = container.querySelector('.system-card') as Element;
        expect(card.classList.contains('system-info')).toBe(true);
        expect(card.classList.contains('system-warning')).toBe(false);
        expect(container.querySelector('.system-message')?.textContent)
            .toBe(t('chat.system.memoryResumed'));
    });

    it('leaves an unlabelled system row in the default style with its own text', () => {
        const { container } = render(ChatMessage, {
            role: 'system', content: 'Merge conflict detected during commit — resolving with agent',
        });
        const card = container.querySelector('.system-card') as Element;
        expect(card.classList.contains('system-warning')).toBe(false);
        expect(card.classList.contains('system-info')).toBe(false);
        expect(container.querySelector('.system-message')?.textContent).toContain('Merge conflict detected');
    });

    // The retry note the executor writes when a streaming call dies mid-flight. Its row says `system`, and a
    // row that says `system` must never reach the reader as something they themselves sent.
    it('keeps a retry note a system row — labelled, never the reader’s own bubble', () => {
        const { container } = render(ChatMessage, {
            role: 'system', kind: 'retry', content: 'Connection interrupted, retrying the request.',
        });
        const row = container.querySelector('.chat-message') as Element;
        expect(row.classList.contains('user')).toBe(false);
        expect(row.classList.contains('system')).toBe(true);
        const card = container.querySelector('.system-card') as Element;
        expect(card.querySelector('.system-code')?.textContent).toBe(t('chat.message.system'));
        expect(card.querySelector('.system-message')?.textContent)
            .toBe('Connection interrupted, retrying the request.');
    });

    it('dismisses a system note through the row’s own control', () => {
        const onDismiss = vi.fn();
        const { container } = render(ChatMessage, {
            role: 'system', content: 'Connection interrupted, retrying the request.', onDelete: onDismiss,
        });
        const card = container.querySelector('.system-card') as Element;
        const dismiss = card.querySelector('button[aria-label="Dismiss message"]') as HTMLButtonElement;
        expect(dismiss).toBeTruthy();
        dismiss.click();
        expect(onDismiss).toHaveBeenCalledTimes(1);
    });

    it('offers no dismissal to a note nothing can dismiss', () => {
        const { container } = render(ChatMessage, { role: 'system', content: 'Retry notice' });
        expect(container.querySelector('.system-card button[aria-label="Dismiss message"]')).toBeNull();
    });

});
