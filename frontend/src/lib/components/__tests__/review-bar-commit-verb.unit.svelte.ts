// @vitest-environment jsdom
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import ReviewBar from '../Chat/ReviewBar.svelte';
import { t } from '$lib/i18n';

function renderBar(props: Record<string, unknown> = {}) {
    const onStartTask = vi.fn().mockResolvedValue(undefined);
    const onMoveToDone = vi.fn().mockResolvedValue(undefined);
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
            onStartTask,
            onResumeTask: vi.fn().mockResolvedValue(undefined),
            onCommitAndDone: vi.fn().mockResolvedValue(undefined),
            onMoveToDone,
            onModelSelect: vi.fn().mockResolvedValue(undefined),
            ...props,
        },
    });
    const commit = () =>
        utils.container.querySelector('.chat-review-bar[data-bar="review"] .btn-commit-and-done') as HTMLButtonElement | null;
    const resume = () =>
        utils.container.querySelector('.chat-review-bar[data-bar="review"] .btn-commit-done') as HTMLButtonElement | null;
    const moveButtons = () => Array.from(
        utils.container.querySelectorAll('.chat-review-bar[data-bar="review"] .move-buttons .btn-move'),
    ) as HTMLButtonElement[];
    return { ...utils, commit, resume, moveButtons, onStartTask, onMoveToDone };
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
        expect(commit()?.textContent).not.toContain('trunk');
    });

    it('names the parent branch for a subtask, whose click still merges', () => {
        const { commit } = renderBar({ commitTarget: { branch: 'feature/parent', publish: false } });
        expect(commit()?.textContent?.trim()).toBe(t('chat.review.mergeIntoAndDone', { branch: 'feature/parent' }));
    });

    it('replaces only the primary Done action when Resume is offered', async () => {
        const { resume, commit, moveButtons, onStartTask, onMoveToDone } = renderBar({ showResumeButton: true });
        expect(resume()?.textContent?.trim()).toBe(t('chat.review.resume'));
        expect(commit()).toBeNull();
        expect(moveButtons().map(button => button.textContent?.trim())).toEqual([
            t('chat.review.moveToDone'),
            t('chat.review.moveToBacklog'),
        ]);

        await fireEvent.click(resume()!);
        expect(onStartTask).toHaveBeenCalledOnce();
        expect(onMoveToDone).not.toHaveBeenCalled();
    });
});
