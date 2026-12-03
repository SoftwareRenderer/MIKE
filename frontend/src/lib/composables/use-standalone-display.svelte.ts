/**
 * useStandaloneDisplay says whether the app runs in its own installed window.
 *
 * The media query is the whole signal: it answers false for a browser tab (and for a tab the person
 * put into fullscreen, which reports `display-mode: fullscreen`), and current iOS Safari answers it
 * too, so `navigator.standalone` is not needed.
 */
export function useStandaloneDisplay(): { standalone: boolean } {
    let standalone = $state(false);

    if (typeof window !== 'undefined' && window.matchMedia) {
        const mq = window.matchMedia('(display-mode: standalone)');
        standalone = mq.matches;

        const check = () => {
            standalone = mq.matches;
        };

        mq.addEventListener('change', check);

        $effect(() => {
            return () => mq.removeEventListener('change', check);
        });
    }

    return { get standalone() { return standalone; } };
}
