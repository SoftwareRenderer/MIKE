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
