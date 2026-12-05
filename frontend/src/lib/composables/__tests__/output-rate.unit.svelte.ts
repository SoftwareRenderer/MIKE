// The figure beside a busy turn is a rate, so its numerator and its denominator must cover the same span.
// (.svelte.ts extension: the composable under test registers an $effect.)
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import { tick } from 'svelte';
import Probe from './OutputRateProbe.svelte';

afterEach(() => {
    cleanup();
    vi.useRealTimers();
});

const stage = (over: Record<string, unknown> = {}) => ({ stretch: 'producing', chars: 0, waitedSince: null, ...over });

function figures(container: Element) {
    return {
        waited: Number(container.querySelector('.waited')?.textContent),
        priced: Number(container.querySelector('.priced')?.textContent),
    };
}

describe('useOutputRate', () => {
    it('prices none of what the source held before the row began watching it', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const { container } = render(Probe, { props: stage({ chars: 40_000 }) });
        await tick();
        await vi.advanceTimersByTimeAsync(2000);

        // A minute of reasoning the row never saw is not two seconds of speed.
        expect(figures(container)).toEqual({ waited: 2000, priced: 0 });
    });

    it('prices the text that arrives while it watches', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const { container, rerender } = render(Probe, { props: stage({ chars: 40_000 }) });
        await tick();
        await vi.advanceTimersByTimeAsync(2000);

        await rerender(stage({ chars: 48_000 }));
        await tick();

        expect(figures(container)).toEqual({ waited: 2000, priced: 8000 });
    });

    it('keeps the clock moving on its own while the source says nothing', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const { container } = render(Probe, { props: stage({ chars: 4000 }) });
        await tick();

        // The reading is a tick, not a frame: a provider gone quiet reads as a slower average.
        await vi.advanceTimersByTimeAsync(2500);
        expect(figures(container)).toEqual({ waited: 2500, priced: 0 });
    });

    it('re-samples when a new stretch opens, so the wait for a tool costs the figure nothing', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const { container, rerender } = render(Probe, { props: stage({ chars: 40_000 }) });
        await tick();

        await rerender(stage({ stretch: 'waiting', chars: 48_000 }));
        await tick();
        await vi.advanceTimersByTimeAsync(9000);

        // A tool of the run ran for nine seconds and wrote none of those characters.
        expect(figures(container).priced).toBe(0);

        await rerender(stage({ chars: 48_000 }));
        await tick();

        // The producing stretch that follows averages its own wait, not the run's.
        expect(figures(container)).toEqual({ waited: 0, priced: 0 });
    });

    it('reports the age of the call the run is stuck on rather than the row’s own', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(65_000);
        const { container } = render(Probe, { props: stage({ stretch: 'waiting', waitedSince: 0 }) });
        await tick();

        expect(figures(container).waited).toBe(65_000);
    });

    it('reports nothing while no stretch is open', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const { container, rerender } = render(Probe, { props: stage({ chars: 4000 }) });
        await tick();
        await vi.advanceTimersByTimeAsync(2000);

        await rerender(stage({ chars: 4000, stretch: null }));
        await tick();

        expect(figures(container)).toEqual({ waited: 0, priced: 0 });
    });

    // A stored row replaces a streamed call's argument body with the parsed JSON, and the two are not the
    // same number of bytes.
    it('prices nothing for a source that went backwards', async () => {
        vi.useFakeTimers();
        vi.setSystemTime(0);
        const { container, rerender } = render(Probe, { props: stage({ chars: 4000 }) });
        await tick();

        await rerender(stage({ chars: 1000 }));
        await tick();

        expect(figures(container).priced).toBe(0);
    });
});
