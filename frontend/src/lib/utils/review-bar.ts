import type { ChatEntry } from '../types';

/** Whether Review should offer Resume for an unanswered question, a queued send, or an LLM failure at the end of the transcript. */
export function offersResume(args: {
    taskStatus: string;
    loading: boolean;
    generating: boolean;
    summarizing: boolean;
    awaitingResponse: boolean;
    startingTurn: boolean;
    latestStoredEntry: ChatEntry | undefined;
    lastNonErrorEntry: ChatEntry | undefined;
}): boolean {
    if (args.taskStatus !== 'review' || args.loading || args.generating || args.summarizing) return false;
    if (args.startingTurn) return false;
    const latestIsLLMFailure = args.latestStoredEntry?.role === 'error' &&
        args.latestStoredEntry?.error?.code.startsWith('llm_') === true;
    if (latestIsLLMFailure) return !args.awaitingResponse;
    if (!args.lastNonErrorEntry || args.lastNonErrorEntry.role !== 'user') return false;
    return !args.awaitingResponse || args.lastNonErrorEntry.queued === true;
}
