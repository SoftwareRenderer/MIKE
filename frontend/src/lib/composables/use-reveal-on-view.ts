import type { Action } from 'svelte/action';

/** Margin outside the viewport that still counts as visible, in CSS pixels. */
const PREVIEW_BAND = '240px 0px';

/**
 * revealOnView reports a section entering and leaving view. The viewport is the observer root, so an
 * ancestor's scroll clipping counts and a panel that scrolls inside its own container needs neither a
 * root element nor a scroll listener.
 *
 * It stays an action rather than becoming an attachment because of `update`: the callback is rebuilt on
 * every render of its caller, and an attachment would answer that by tearing the observer down and
 * building it again. It is attached with `fromAction`, which keeps this `update` and this `destroy`.
 */
export const revealOnView: Action<HTMLElement, (visible: boolean) => void> = (el, onVisible) => {
    let report = onVisible;
    if (typeof IntersectionObserver === 'undefined') {
        // No observer (jsdom): report visible, so the caller reads rather than draws an empty body.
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
