import { describe, it, expect } from 'vitest';
import { offersResume } from '../review-bar';
import type { ChatEntry } from '$lib/types';

function entry(over: Partial<ChatEntry> = {}): ChatEntry {
    return { id: 'e1', role: 'user', content: 'count to ten', ...over };
}

function state(over: Partial<Parameters<typeof offersResume>[0]> = {}) {
    const lastNonErrorEntry = 'lastNonErrorEntry' in over ? over.lastNonErrorEntry : entry();
    return {
        taskStatus: 'review', loading: false, generating: false, summarizing: false,
        awaitingResponse: false, startingTurn: false, lastNonErrorEntry,
        latestStoredEntry: 'latestStoredEntry' in over ? over.latestStoredEntry : lastNonErrorEntry,
        ...over,
    };
}

function llmFailure(code: string): ChatEntry {
    return entry({ id: 'error-1', role: 'error', error: { code, message: 'failed' } });
}

describe('offersResume', () => {
    it('offers Resume for a question the transcript ends on', () => {
        expect(offersResume(state())).toBe(true);
    });

    it('holds the button off while the send is on the wire', () => {
        expect(offersResume(state({ awaitingResponse: true }))).toBe(false);
    });

    it('holds the button off through a fork-and-send handoff', () => {
        expect(offersResume(state({ startingTurn: true }))).toBe(false);
        expect(offersResume(state({ startingTurn: true, awaitingResponse: true }))).toBe(false);
    });

    it('offers Resume again for a send the offline queue is holding', () => {
        expect(offersResume(state({ awaitingResponse: true, lastNonErrorEntry: entry({ queued: true }) }))).toBe(true);
    });

    it('holds the button off while text from the turn is still arriving', () => {
        // A stopped row can be idle while its cancelled call is still sending.
        expect(offersResume(state({ generating: true }))).toBe(false);
        expect(offersResume(state({ generating: true, awaitingResponse: true, lastNonErrorEntry: entry({ queued: true }) }))).toBe(false);
    });

    it('holds it off when the transcript does not end on a question', () => {
        expect(offersResume(state({ lastNonErrorEntry: entry({ role: 'assistant' }) }))).toBe(false);
        expect(offersResume(state({ lastNonErrorEntry: undefined }))).toBe(false);
    });

    it.each(['llm_connection_failed', 'llm_request_rejected', 'llm_stream_silent'])(
        'offers Resume when %s is the newest event after an answer',
        (code) => {
            const lastNonErrorEntry = entry({ id: 'a1', role: 'assistant' });
            expect(offersResume(state({ lastNonErrorEntry, latestStoredEntry: llmFailure(code) }))).toBe(true);
        },
    );

    it('does not offer Resume for a non-LLM error after an answer', () => {
        const lastNonErrorEntry = entry({ id: 'a1', role: 'assistant' });
        const latestStoredEntry = entry({ id: 'e1', role: 'error', error: { code: 'setup_failed', message: 'failed' } });
        expect(offersResume(state({ lastNonErrorEntry, latestStoredEntry }))).toBe(false);
    });

    it('does not offer Resume when a newer row follows an LLM failure', () => {
        const lastNonErrorEntry = entry({ id: 'a2', role: 'assistant' });
        expect(offersResume(state({ lastNonErrorEntry, latestStoredEntry: lastNonErrorEntry }))).toBe(false);
    });

    it('holds Resume off while an LLM failure still has a response awaited', () => {
        expect(offersResume(state({
            awaitingResponse: true,
            lastNonErrorEntry: entry({ role: 'assistant' }),
            latestStoredEntry: llmFailure('llm_connection_failed'),
        }))).toBe(false);
    });

    it('holds it off outside the Review column, while running, and while summarizing', () => {
        expect(offersResume(state({ taskStatus: 'in_progress' }))).toBe(false);
        expect(offersResume(state({ loading: true }))).toBe(false);
        expect(offersResume(state({ summarizing: true }))).toBe(false);
    });
});
