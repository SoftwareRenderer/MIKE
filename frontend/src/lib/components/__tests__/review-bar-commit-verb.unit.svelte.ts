// @vitest-environment jsdom
// The review bar's commit button is the sentence the person acts on: it names the branch the work lands on,
// or the branch the project publishes instead of merging (docs/commit-and-done.md → The push lane).
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import ReviewBar from '../Chat/ReviewBar.svelte';
import { t } from '$lib/i18n';

function renderBar(props: Record<string, unknown> = {}) {
    const utils = render(ReviewBar, {
        props: {
            taskStatus: 'review',
            taskExecutionState: 'idle',
            showResumeButton: false,
            generating: false,
            showRestartButton: false,
            isStarting: false,
            isCommitting: false,
            hasStagedChanges: true,
            commitTarget: { branch: 'main', publish: false },
            queueStatus: null,
            providers: [],
            selectedModel: '',
            selectedUrl: '',
            selectedReasoningEffort: '',
            onMoveTask: vi.fn(),
            onStartTask: vi.fn().mockResolvedValue(undefined),
            onResumeTask: vi.fn().mockResolvedValue(undefined),
            onCommitAndDone: vi.fn().mockResolvedValue(undefined),
            onMoveToDone: vi.fn().mockResolvedValue(undefined),
            onModelSelect: vi.fn().mockResolvedValue(undefined),
            ...props,
        },
    });
    const commit = () =>
        utils.container.querySelector('.chat-review-bar[data-bar="review"] .btn-commit-and-done') as HTMLButtonElement | null;
    return { ...utils, commit };
}

afterEach(cleanup);

describe('ReviewBar commit button', () => {
    it('names the branch the click merges into', () => {
        const { commit } = renderBar({ commitTarget: { branch: 'trunk', publish: false } });
        expect(commit()?.textContent?.trim()).toBe(t('chat.review.mergeIntoAndDone', { branch: 'trunk' }));
        expect(commit()?.title).toBe(t('chat.review.mergeIntoAndDoneTip', { branch: 'trunk' }));
    });

    it('says it publishes the branch when the project takes changes through a review', () => {
        const { commit } = renderBar({ commitTarget: { branch: 'trunk', publish: true } });
        expect(commit()?.textContent?.trim()).toBe(t('chat.review.pushBranchAndDone'));
        expect(commit()?.title).toBe(t('chat.review.pushBranchAndDoneTip'));
        // A person reading "trunk" would look for it in the merge, and find it untouched.
        expect(commit()?.textContent).not.toContain('trunk');
    });

    it('names the parent branch for a subtask, whose click still merges', () => {
        const { commit } = renderBar({ commitTarget: { branch: 'feature/parent', publish: false } });
        expect(commit()?.textContent?.trim()).toBe(t('chat.review.mergeIntoAndDone', { branch: 'feature/parent' }));
    });
});
