/** Attachments are the element's own lifetime given to a resource: the `{@attach …}` tag puts a function
 * on an element, and the function's returned teardown runs when that element leaves the DOM. What belongs
 * here is the bracket that is meaningless without the element it watches — an observer, a listener, a
 * timer that drives one row. A teardown the component owns (a store subscription, a WebSocket, a service
 * registration) stays a `$effect` in the component, because pinning it to an element would end it on the
 * element's schedule rather than the component's. */

/** observeSize watches the element it is attached to — plus any further element named, which is how an
 * observer shared by a scroll container and its content is written — and hands `onResize` the element on
 * every size change. The callback is coalesced into one animation frame per attachment and the pending
 * frame is cancelled with the element, so a burst of resizes measures once. A host with no
 * ResizeObserver — an SSR render — gets a no-op rather than a throw. */
export function observeSize(
    onResize: (node: Element) => void,
    ...also: Array<Element | null | undefined>
): (node: Element) => void | (() => void) {
    return (node) => {
        if (typeof ResizeObserver === 'undefined') return;
        let frame = 0;
        const observer = new ResizeObserver(() => {
            if (frame) return;
            frame = requestAnimationFrame(() => {
                frame = 0;
                onResize(node);
            });
        });
        observer.observe(node);
        for (const extra of also) if (extra) observer.observe(extra);
        return () => {
            if (frame) cancelAnimationFrame(frame);
            observer.disconnect();
        };
    };
}

/** onEvent puts a listener on the element carrying the tag, for as long as that element is in the DOM. */
export function onEvent(
    type: string,
    handler: EventListener,
    options?: AddEventListenerOptions
): (node: Element) => () => void {
    return (node) => {
        node.addEventListener(type, handler, options);
        return () => node.removeEventListener(type, handler, options);
    };
}

/** onEventOn puts a listener on some other target — usually the document — for as long as the element
 * carrying the tag is in the DOM. The target is named because a dismissal listener belongs to the menu it
 * dismisses: it listens on the document, and the menu's own presence is what bounds it. */
export function onEventOn(
    target: EventTarget,
    type: string,
    handler: EventListener,
    options?: AddEventListenerOptions
): () => () => void {
    return () => {
        target.addEventListener(type, handler, options);
        return () => target.removeEventListener(type, handler, options);
    };
}

/** onInterval drives one element on a fixed period, and stops when that element leaves the DOM — which is
 * what keeps a ticking row from outliving the row it ticks. */
export function onInterval(ms: number, tick: () => void): () => (() => void) {
    return () => {
        const id = setInterval(tick, ms);
        return () => clearInterval(id);
    };
}
