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

afterEach(cleanup);

const PR_URL = 'https://github.com/acme/widgets/pull/1';
const PR_NOTE = `Draft pull request opened: ${PR_URL}`;

describe('system note — the address it announces is the way to it', () => {
    it('renders the draft pull request address as one link to that address', () => {
        const { container } = render(ChatMessage, { role: 'system', severity: 'info', content: PR_NOTE });
        const links = Array.from(container.querySelectorAll('.system-message a')) as HTMLAnchorElement[];
        expect(links.map(a => a.getAttribute('href'))).toEqual([PR_URL]);
    });

    it('opens the note’s link where the review happens, not over the board', () => {
        const { container } = render(ChatMessage, { role: 'system', severity: 'info', content: PR_NOTE });
        const link = container.querySelector('.system-message a') as HTMLAnchorElement;
        expect(link.getAttribute('target')).toBe('_blank');
        const rel = (link.getAttribute('rel') ?? '').split(/\s+/);
        expect(rel).toContain('noopener');
        expect(rel).toContain('noreferrer');
    });

    it('keeps the sentence the link sits in, and its own text', () => {
        const { container } = render(ChatMessage, { role: 'system', severity: 'info', content: PR_NOTE });
        const body = container.querySelector('.system-message') as Element;
        expect(body.textContent).toBe(PR_NOTE);
    });

    it('links nothing in a note that names no address', () => {
        const { container } = render(ChatMessage, {
            role: 'system', content: 'Branch feature/x pushed to origin',
        });
        expect(container.querySelector('.system-message a')).toBeNull();
        expect(container.querySelector('.system-message')?.textContent).toBe('Branch feature/x pushed to origin');
    });

    it('refuses a link to a scheme the browser would follow somewhere else', () => {
        const { container } = render(ChatMessage, {
            role: 'system', content: 'Pushed, but no draft pull request was opened: javascript:alert(1)',
        });
        expect(container.querySelector('.system-message a')).toBeNull();
        expect(container.querySelector('.system-message')?.textContent)
            .toBe('Pushed, but no draft pull request was opened: javascript:alert(1)');
    });
});
