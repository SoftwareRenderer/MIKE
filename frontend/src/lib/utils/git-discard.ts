import { t } from '$lib/i18n';
import type { GitBatchResult } from '$lib/api';

/**
 * discardReport gives the words one discard answers with: how many paths landed, or git's first reason when
 * some did not. The two surfaces that discard — the Review Changes panel and the project explorer's context
 * menu — report through here. `docs/git-operations.md → A git write names every path it moved`.
 */
export function discardReport(answer: GitBatchResult): { message: string; type: 'success' | 'error' } {
    const reason = answer.failed[0]?.error ?? '';
    if (answer.applied.length === 0) {
        // A lone refusal reads in git's own words; a batch of them reads as a count.
        return answer.failed.length === 1
            ? { message: reason || t('git.discardFailed'), type: 'error' }
            : { message: t('git.discardFailedCount', { count: answer.failed.length, error: reason }), type: 'error' };
    }
    if (answer.failed.length > 0) {
        return { message: t('git.discardFailedCount', { count: answer.failed.length, error: reason }), type: 'error' };
    }
    return {
        message: t(answer.applied.length === 1 ? 'git.discarded' : 'git.discardedCount', { count: answer.applied.length }),
        type: 'success',
    };
}
