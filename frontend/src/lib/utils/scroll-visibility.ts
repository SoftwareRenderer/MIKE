/** VerticalSpan is a vertical span in viewport coordinates — a DOMRect, or any {top, bottom}. */
export interface VerticalSpan {
    top: number;
    bottom: number;
}

/**
 * VISIBILITY_SLACK covers fractional layout (browser zoom, scaled rows), where a box visually flush with
 * the container's edge reports an edge slightly past it. Without slack that reads as clipped and scrolls
 * the card when nothing needs moving.
 */
const VISIBILITY_SLACK = 0.5;

/**
 * isFullyVisibleIn says whether `target` sits entirely within `container`. Both must be in the same
 * coordinate space — pass two `getBoundingClientRect()` results.
 */
export function isFullyVisibleIn(container: VerticalSpan, target: VerticalSpan, slack = VISIBILITY_SLACK): boolean {
    return target.top >= container.top - slack && target.bottom <= container.bottom + slack;
}

/**
 * verticalScrollParent is the nearest ancestor that scrolls vertically — what a `scrollIntoView()` on
 * `el` would move.
 *
 * It returns null when nothing scrolls the element or when heights cannot be measured (no layout, for
 * example jsdom). A caller reads null as "unknown" and scrolls anyway.
 */
export function verticalScrollParent(el: HTMLElement): HTMLElement | null {
    for (let node = el.parentElement; node; node = node.parentElement) {
        const { overflowY } = getComputedStyle(node);
        if (overflowY !== 'auto' && overflowY !== 'scroll') continue;
        if (node.scrollHeight > node.clientHeight) return node;
    }
    return null;
}

/**
 * revealInScrollerX scrolls `scroller` sideways until `target` sits inside it, clear of the `reservedRight`
 * pixels of chrome painted over the scroller's right edge.
 *
 * A target already inside, and one too small to measure, are left where they are: the bar must not move
 * under an operator who scrolled it by hand. Only `scroller` is written — `scrollIntoView` moves ancestor
 * scrollers too, the rule `scrollToLine` records. A target hanging past one edge is landed by that edge.
 */
export function revealInScrollerX(scroller: HTMLElement, target: HTMLElement, reservedRight = 0): void {
    const outer = scroller.getBoundingClientRect();
    const inner = target.getBoundingClientRect();
    if (outer.width === 0 || inner.width === 0) return;
    const edge = outer.right - reservedRight;
    if (inner.left >= outer.left - VISIBILITY_SLACK && inner.right <= edge + VISIBILITY_SLACK) return;
    const pastRight = inner.right - edge;
    scroller.scrollLeft += pastRight > 0 ? pastRight : inner.left - outer.left;
}
