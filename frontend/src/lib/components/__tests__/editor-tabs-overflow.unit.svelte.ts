import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import { tick } from 'svelte';

/**
 * The tab bar scrolls sideways and hides its scrollbar: the ellipsis is the only sign more tabs sit
 * off-screen, and the reveal is the only way back to an active tab that scrolled out. Both are decided from
 * layout, which jsdom does not have, so each case hands the bar its own widths and rects. What jsdom cannot
 * give at all is the pinned block's computed style, so the pin itself is left to a browser.
 */

vi.mock('$lib/components/FileEditor.svelte', () => ({ default: () => {} }));
vi.mock('$lib/stores', () => ({ appStore: { config: {} } }));

import EditorTabs from '$lib/components/EditorTabs.svelte';

const A = { path: '/p/alpha.ts', targetLine: 0, reveal: 0 };
const B = { path: '/p/beta.ts', targetLine: 0, reveal: 0 };

function renderTabs(props: Record<string, unknown> = {}) {
    return render(EditorTabs, {
        props: {
            projectId: 'proj',
            projectPath: '/p',
            openFiles: [A, B],
            activeFilePath: A.path,
            unsavedFiles: new Set<string>(),
            pinnedFiles: new Set<string>(),
            onFocused: () => {},
            onSymbolsUpdate: () => {},
            onHasChanges: () => {},
            onSelectTab: () => {},
            onCloseTab: () => {},
            onPinTab: () => {},
            onSave: () => {},
            scrollTops: {},
            onScrollTop: () => {},
            ...props,
        },
    }) as unknown as {
        container: HTMLElement;
        rerender: (props: Record<string, unknown>) => Promise<void>;
    };
}

const barOf = (c: HTMLElement) => c.querySelector<HTMLElement>('.editor-tab-bar')!;
const actionsOf = (c: HTMLElement) => c.querySelector<HTMLElement>('.editor-tab-actions')!;
const tabsOf = (c: HTMLElement) => Array.from(c.querySelectorAll<HTMLElement>('.editor-tab'));
const ellipsisOf = (c: HTMLElement) => c.querySelector('.editor-tab-more');

/** jsdom keeps `scrollLeft` at zero whatever is written, so the bar's scroll is held here instead. */
function stubBarScroll(bar: HTMLElement, scrollWidth: number, clientWidth: number) {
    let left = 0;
    Object.defineProperty(bar, 'scrollLeft', {
        configurable: true,
        get: () => left,
        set: (value: number) => {
            left = value;
        },
    });
    Object.defineProperty(bar, 'scrollWidth', { configurable: true, get: () => scrollWidth });
    Object.defineProperty(bar, 'clientWidth', { configurable: true, get: () => clientWidth });
}

function stubRect(el: HTMLElement, left: number, right: number) {
    el.getBoundingClientRect = () => ({ left, right, width: right - left }) as DOMRect;
}

function stubOffsetWidth(el: HTMLElement, width: number) {
    Object.defineProperty(el, 'offsetWidth', { configurable: true, get: () => width });
}

/** Move the bar and wait for the measurement its scroll event triggers. */
async function scrollBar(bar: HTMLElement, left = 0) {
    bar.scrollLeft = left;
    await fireEvent.scroll(bar);
    await tick();
}

afterEach(() => cleanup());

describe('the ellipsis and the fade past the right edge', () => {
    it('shows while tabs remain off-screen', async () => {
        const { container } = renderTabs();
        const bar = barOf(container);
        stubBarScroll(bar, 900, 300);

        await scrollBar(bar);

        expect(ellipsisOf(container)).toBeTruthy();
        expect(actionsOf(container).classList.contains('fading')).toBe(true);
    });

    it('is absent where there is nothing to report: every tab fits, and the scroll is spent', async () => {
        const { container } = renderTabs();
        const bar = barOf(container);

        stubBarScroll(bar, 300, 300);
        await scrollBar(bar);
        expect(ellipsisOf(container)).toBeNull();
        expect(actionsOf(container).classList.contains('fading')).toBe(false);

        stubBarScroll(bar, 900, 300);
        await scrollBar(bar);
        expect(ellipsisOf(container)).toBeTruthy();

        await scrollBar(bar, 600);
        expect(ellipsisOf(container)).toBeNull();
        expect(actionsOf(container).classList.contains('fading')).toBe(false);
    });
});

describe('revealing the active tab', () => {
    it('scrolls a tab selected past the right edge clear of the pinned block', async () => {
        const { container, rerender } = renderTabs();
        const bar = barOf(container);
        const [, betaTab] = tabsOf(container);
        stubBarScroll(bar, 900, 300);
        stubRect(bar, 0, 300);
        stubRect(betaTab, 250, 350);
        stubOffsetWidth(actionsOf(container), 60);

        await rerender({ activeFilePath: B.path });

        // 350 - (300 - 60): landed by its right edge at the block's edge, not the bar's.
        expect(bar.scrollLeft).toBe(110);
    });

    it('does not move the bar under an operator when the tab selected is already inside', async () => {
        const { container, rerender } = renderTabs();
        const bar = barOf(container);
        const [, betaTab] = tabsOf(container);
        stubBarScroll(bar, 900, 300);
        stubRect(bar, 0, 300);
        stubRect(betaTab, 120, 200);
        stubOffsetWidth(actionsOf(container), 60);

        await rerender({ activeFilePath: B.path });

        expect(bar.scrollLeft).toBe(0);
    });
});
