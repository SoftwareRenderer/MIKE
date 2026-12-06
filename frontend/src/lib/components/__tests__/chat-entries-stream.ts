import type { TranscriptStream, TranscriptStreamState } from '$lib/services/stream-state.svelte';

/**
 * transcriptStream builds the stream a transcript test hands the screen. A test names only the field its
 * rows answer for; the rest sit at rest, the state of a stream with no turn running.
 *
 * @knipignore The ChatEntries tests are its only callers, and each names the one state it is checking.
 */
export function transcriptStream(overrides: Partial<TranscriptStreamState> = {}): TranscriptStream {
    return {
        state: {
            awaitingResponse: false,
            lockWait: null,
            queuePosition: 0,
            queueEstimatedWait: 0,
            promptProgress: 0,
            retryCount: 0,
            retryError: '',
            ...overrides,
        },
    };
}
