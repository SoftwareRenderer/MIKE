/**
 * restoresSavedOffset decides whether a saved offset may move this pane. A line jump owns the scroll of
 * the pane it names, because the jump writes an offset of its own. Only explorer panes have a saved
 * offset. The inactive tab is `display: none`, so its pane cannot hold an offset and must not spend the
 * one attempt a reopen gets.
 */
export function restoresSavedOffset(ask: {
    top: number; targetLine: number; mode: string; active: boolean;
}): boolean {
    return ask.active && ask.top > 0 && ask.targetLine < 1 && ask.mode === 'explorer';
}

interface ScrollTarget {
    scrollTop: number;
    scrollHeight: number;
    clientHeight: number;
}

const SETTLE_FRAMES = 30;
const APPEAR_FRAMES = 600;

/**
 * restoreScrollTop brings a reopened editor back to the offset it had when it was last closed. One write
 * is not enough: the pane may have no height yet, and an offset clamped against a height of zero is the
 * top of the file, so such a pane is waited out. CodeMirror then rewrites the offset from its own line
 * estimates for a few frames, so this holds the offset and stops. The caller owns the pane and answers
 * null once it is gone. Out of frames, or as soon as another writer moves the view, the reader has the
 * scroll back.
 */
export function restoreScrollTop(readScroller: () => ScrollTarget | null, top: number): void {
    if (top <= 0) return;
    let settleLeft = SETTLE_FRAMES;
    let appearLeft = APPEAR_FRAMES;
    let wrote = false;

    const step = () => {
        const scroller = readScroller();
        if (!scroller || scroller.clientHeight <= 0) {
            // A pane with no layout has not arrived yet; only a measured pane can refuse the offset.
            if (--appearLeft <= 0) return;
        } else {
            if (!wrote && scroller.scrollTop > 0) return;
            const want = Math.min(top, scroller.scrollHeight - scroller.clientHeight);
            if (want > 0 && scroller.scrollTop !== want) scroller.scrollTop = want;
            if (scroller.scrollTop > 0) wrote = true;
            if (--settleLeft <= 0) return;
        }
        requestAnimationFrame(step);
    };
    step();
}
