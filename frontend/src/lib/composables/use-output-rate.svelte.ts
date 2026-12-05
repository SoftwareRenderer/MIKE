/** RATE_TICK_MS is how often the clock and the source are re-read. A rate averages its whole window, so the
 *  figure cannot move within half a second of the last reading. */
const RATE_TICK_MS = 500;

interface OutputRate {
    /** How long the open stretch has been going, in ms; `0` while none is. */
    readonly waited: number;
    /** How many characters the source grew while it was open; `0` while none is. */
    readonly priced: number;
}

/**
 * useOutputRate measures the stretch of a source that a row is reporting: how long it has been open, and how
 * much text arrived while it was.
 *
 * A rate divides two figures that must cover the same span, and a row is not present at its source's beginning.
 * The source is therefore sampled when the stretch opens, and only what arrives afterwards is priced. A new
 * stretch begins whenever `stretch` answers differently, so a row that alternates between producing and
 * waiting averages each stretch on its own. `docs/api-contract.md → A folded turn is one line`.
 *
 * Register it from component scope; it owns an `$effect`.
 *
 * @param stretch names the stretch being measured, or returns `null` to close it. Its label comes back to the
 * other two, which is how one row reports two states from one measurement.
 * @param measure reads the source's total generated characters for a stretch; `0` for one that writes nothing.
 * @param beganAt where a stretch's clock reads from. Absent means the moment it opened.
 */
export function useOutputRate(stretch: () => string | null, measure: (stretch: string) => number, beganAt?: (stretch: string) => number | null): OutputRate {
    let waited = $state(0);
    let priced = $state(0);
    // Not state: nothing renders them, and a stretch reopens on its label, not on its figures.
    let open: string | null = null;
    let began = 0;
    let sample = 0;

    $effect(() => {
        const current = stretch();
        if (current === null) {
            open = null;
            waited = 0;
            priced = 0;
            return;
        }
        if (current !== open) {
            open = current;
            began = Date.now();
            sample = measure(current);
        }
        // An anchored stretch — the call the run is stuck on — reports that call's age, not the row's.
        const anchored = beganAt?.(current);
        if (anchored != null) began = anchored;

        const read = () => {
            waited = Date.now() - began;
            priced = Math.max(0, measure(current) - sample);
        };
        // The tick too, not only the source's own writes: a source gone quiet reads as a slower average.
        read();
        const timer = setInterval(read, RATE_TICK_MS);
        return () => clearInterval(timer);
    });

    return {
        get waited() { return waited; },
        get priced() { return priced; },
    };
}
