import type { Action } from 'svelte/action';

/** The band beyond a viewport edge that counts as "about to be looked at", in CSS pixels. */
const PREVIEW_BAND = '240px 0px';

/**
 * revealOnView reports each crossing of the element into and out of view, so content a panel holds
 * metadata for but has not read yet arrives while the reader is still walking toward it. The viewport is
 * the root — an ancestor's scroll clipping is applied to the intersection, so a panel scrolling inside its
 * own container needs neither a root element nor a scroll listener. What a caller does with a crossing is
 * its own business.
 */
export const revealOnView: Action<HTMLElement, (visible: boolean) => void> = (el, onVisible) => {
    let report = onVisible;
    if (typeof IntersectionObserver === 'undefined') {
        // Nowhere to observe from, so nothing counts as hidden: the caller reads every file it was asked
        // about rather than drawing empty bodies.
        report(true);
        return {};
    }
    const observer = new IntersectionObserver(entries => {
        for (const entry of entries) report(entry.isIntersecting);
    }, { rootMargin: PREVIEW_BAND });
    observer.observe(el);
    return {
        update(next: (visible: boolean) => void) {
            report = next;
        },
        destroy() {
            observer.disconnect();
        },
    };
};
