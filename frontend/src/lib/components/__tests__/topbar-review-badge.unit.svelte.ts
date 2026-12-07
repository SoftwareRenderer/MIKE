import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

vi.mock('$lib/assets/icons/shield.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/shield-off.svg?raw', () => ({ default: '' }));
vi.mock('$lib/components/Icon.svelte', () => ({ default: () => '' }));
vi.mock('$lib/stores', () => ({ appStore: { config: null } }));

import TopBar from '$lib/components/App/TopBar.svelte';
import type { Project } from '$lib/types';
import { t } from '$lib/i18n';

/**
 * THE REVIEW BADGE ON THE MENU BUTTON.
 *
 * The badge shows the Review count of every project together; the summing itself is `review-badge.unit.ts`.
 * This file checks what the badge draws and what it names, including a count too large for the circle.
 */

beforeEach(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: true,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }));
});

afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
});

function renderBar(reviewCount: number) {
    return render(TopBar, {
        props: {
            currentProject: {
                id: 'proj-1',
                name: 'MIKE',
                path: '/home/tester/repos/mike',
            } as Project,
            currentBranch: 'main',
            reviewCount,
            onOpenMenu: vi.fn(),
            onOpenSandboxConfig: vi.fn(),
            onOpenExplorerView: vi.fn(),
            onOpenTerminal: vi.fn(),
            onShowStats: vi.fn(),
            onShowConfig: vi.fn(),
        },
    });
}

function badge(container: HTMLElement): HTMLElement | null {
    return container.querySelector('.review-badge');
}

describe('the menu button’s Review badge', () => {
    it('shows nothing while no task waits in Review', () => {
        const { container } = renderBar(0);
        expect(badge(container)).toBeNull();
    });

    it('shows the count and names it: one task', () => {
        const { container } = renderBar(1);
        const el = badge(container);
        expect(el?.textContent?.trim()).toBe('1');
        expect(el?.getAttribute('aria-label')).toBe(t('notify.review.many', { count: 1 }));
        expect(el?.getAttribute('title')).toBe(t('notify.review.many', { count: 1 }));
    });

    it('shows the count and names it: several tasks', () => {
        const { container } = renderBar(7);
        expect(badge(container)?.textContent?.trim()).toBe('7');
        expect(badge(container)?.getAttribute('aria-label')).toBe(t('notify.review.many', { count: 7 }));
    });

    it('draws 99+ and names the true total', () => {
        const { container } = renderBar(127);
        const el = badge(container);
        expect(el?.textContent?.trim()).toBe('99+');
        expect(el?.getAttribute('aria-label')).toBe(t('notify.review.many', { count: 127 }));
    });

    it('sits beside the button, so the button’s own label does not hide it', () => {
        const { container } = renderBar(3);
        const el = badge(container);
        expect(el).not.toBeNull();
        expect(el?.closest('button')).toBeNull();
        expect(container.querySelector('button')?.getAttribute('aria-label')).toBe(t('app.sidebar.openMenuAria'));
    });
});
