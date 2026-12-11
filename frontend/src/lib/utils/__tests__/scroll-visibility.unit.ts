import { describe, it, expect, afterEach } from 'vitest';
import { isFullyVisibleIn, revealInScrollerX, verticalScrollParent } from '../scroll-visibility';

describe('isFullyVisibleIn', () => {
    const container = { top: 100, bottom: 400 };

    it('is true for a target strictly inside the container', () => {
        expect(isFullyVisibleIn(container, { top: 120, bottom: 200 })).toBe(true);
    });

    it('is true when the target fills the container exactly', () => {
        expect(isFullyVisibleIn(container, { top: 100, bottom: 400 })).toBe(true);
    });

    it('allows sub-pixel overhang (browser zoom / fractional layout)', () => {
        expect(isFullyVisibleIn(container, { top: 99.9, bottom: 400.2 })).toBe(true);
    });

    it('is false when the top edge is clipped', () => {
        expect(isFullyVisibleIn(container, { top: 60, bottom: 200 })).toBe(false);
    });

    it('is false when the bottom edge is clipped', () => {
        // A card below the fold — this is the case the reveal must still scroll to.
        expect(isFullyVisibleIn(container, { top: 380, bottom: 460 })).toBe(false);
    });

    it('is false when the target is entirely outside', () => {
        expect(isFullyVisibleIn(container, { top: 500, bottom: 560 })).toBe(false);
        expect(isFullyVisibleIn(container, { top: 20, bottom: 80 })).toBe(false);
    });

    it('honours a custom slack', () => {
        expect(isFullyVisibleIn(container, { top: 95, bottom: 400 }, 6)).toBe(true);
        expect(isFullyVisibleIn(container, { top: 95, bottom: 400 })).toBe(false);
    });
});

describe('verticalScrollParent', () => {
    afterEach(() => {
        // The stubs below are own properties of HTMLElement.prototype; removing
        // them restores the inherited jsdom getters on Element.prototype.
        delete (HTMLElement.prototype as unknown as { scrollHeight?: number }).scrollHeight;
        delete (HTMLElement.prototype as unknown as { clientHeight?: number }).clientHeight;
    });

    /** A parent that scrolls and has real content beyond its viewport. */
    function buildTree(): { scroller: HTMLDivElement; card: HTMLDivElement } {
        const scroller = document.createElement('div');
        scroller.style.overflowY = 'auto';
        const inner = document.createElement('div');
        const card = document.createElement('div');
        card.className = 'card';
        inner.appendChild(card);
        scroller.appendChild(inner);
        document.body.appendChild(scroller);
        return { scroller, card };
    }

    function stubHeights(scrollHeight: number, clientHeight: number) {
        Object.defineProperty(HTMLElement.prototype, 'scrollHeight', { configurable: true, get: () => scrollHeight });
        Object.defineProperty(HTMLElement.prototype, 'clientHeight', { configurable: true, get: () => clientHeight });
    }

    it('finds the nearest ancestor that scrolls vertically', () => {
        const { scroller, card } = buildTree();
        stubHeights(1000, 300);
        expect(verticalScrollParent(card)).toBe(scroller);
        scroller.remove();
    });

    it('skips non-scrolling ancestors', () => {
        const { scroller, card } = buildTree();
        stubHeights(1000, 300);
        const inner = card.parentElement as HTMLDivElement;
        expect(verticalScrollParent(card)).not.toBe(inner);
        scroller.remove();
    });

    it('returns null when the ancestor has no scroll range', () => {
        const { scroller, card } = buildTree();
        stubHeights(300, 300); // fits: nothing to scroll
        expect(verticalScrollParent(card)).toBeNull();
        scroller.remove();
    });

    it('returns null with no scrollable ancestor at all (jsdom default)', () => {
        const card = document.createElement('div');
        const wrap = document.createElement('div');
        wrap.appendChild(card);
        document.body.appendChild(wrap);
        expect(verticalScrollParent(card)).toBeNull();
        wrap.remove();
    });
});

describe('revealInScrollerX', () => {
    /** One scroller and one target, each answering with the span it was given. `written` is the `scrollLeft`
     *  the reveal wrote, or null when it wrote nothing. */
    function build(
        scrollerSpan: { left: number; right: number },
        targetSpan: { left: number; right: number }
    ): { scroller: HTMLDivElement; target: HTMLDivElement; written: () => number | null } {
        const scroller = document.createElement('div');
        const target = document.createElement('div');
        scroller.appendChild(target);

        let written: number | null = null;
        let current = 0;
        Object.defineProperty(scroller, 'scrollLeft', {
            configurable: true,
            get: () => current,
            set: (value: number) => {
                written = value;
                current = value;
            },
        });
        const span = (s: { left: number; right: number }) => () =>
            ({ left: s.left, right: s.right, width: s.right - s.left }) as DOMRect;
        scroller.getBoundingClientRect = span(scrollerSpan);
        target.getBoundingClientRect = span(targetSpan);
        return { scroller, target, written: () => written };
    }

    it('lands a target hanging past the right edge by that edge', () => {
        const { scroller, target, written } = build({ left: 0, right: 300 }, { left: 250, right: 350 });
        revealInScrollerX(scroller, target);
        expect(written()).toBe(50);
    });

    it('leaves the bar alone when the target is already inside', () => {
        const { scroller, target, written } = build({ left: 0, right: 300 }, { left: 10, right: 80 });
        revealInScrollerX(scroller, target);
        expect(written()).toBeNull();
    });

    it('leaves sub-pixel overhang alone (browser zoom / fractional layout)', () => {
        const { scroller, target, written } = build({ left: 0, right: 300 }, { left: 5, right: 300.4 });
        revealInScrollerX(scroller, target);
        expect(written()).toBeNull();
    });

    it('clears the target of the block pinned over the right edge', () => {
        // The target ends inside the scroller but under the pinned block, so it is still not visible.
        const { scroller, target, written } = build({ left: 0, right: 300 }, { left: 240, right: 296 });
        revealInScrollerX(scroller, target, 30);
        expect(written()).toBe(26);
    });

    it('scrolls a target hanging past the left edge by that edge', () => {
        const { scroller, target, written } = build({ left: 0, right: 300 }, { left: -60, right: -10 });
        revealInScrollerX(scroller, target);
        expect(written()).toBe(-60);
    });

    it('writes nothing where no layout exists to measure (jsdom default)', () => {
        const { scroller, target, written } = build({ left: 0, right: 0 }, { left: 0, right: 0 });
        revealInScrollerX(scroller, target);
        expect(written()).toBeNull();
    });
});
