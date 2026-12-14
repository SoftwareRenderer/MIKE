// @vitest-environment jsdom
// The commit dialog's confirm button and its meta line say where the branch goes. Both are the project's
// answer, not the caller's wording, so the review bar's button and this dialog's cannot disagree.
import { describe, it, expect, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import { tick } from 'svelte';
import CommitDialog from '$lib/components/Chat/CommitDialog.svelte';
import { dialogStore } from '$lib/stores';
import { t } from '$lib/i18n';

async function open(options: Record<string, unknown> = {}) {
    const utils = render(CommitDialog);
    // A message is supplied so no preview stream starts: the labels come from the hand-off, not the model.
    dialogStore.showCommitDialog({ message: 'the message', ...options });
    // The dialog opens from the slot in an effect, which flushes on the microtask queue.
    await tick();
    const confirm = () =>
        utils.container.querySelector('.modal-footer .btn-primary') as HTMLButtonElement | null;
    const meta = () => {
        const lines = utils.container.querySelectorAll<HTMLElement>('.commit-meta');
        return lines.length ? lines[lines.length - 1] : null;
    };
    return { ...utils, confirm, meta };
}

afterEach(() => {
    cleanup();
    dialogStore.commitDialogSlot.clear();
});

describe('the commit dialog hand-off', () => {
    it('confirms the merge into the branch the work lands on', async () => {
        const { confirm, meta } = await open({ mergeTarget: 'trunk' });
        expect(confirm()?.textContent?.trim()).toBe(t('chat.review.mergeIntoAndDone', { branch: 'trunk' }));
        expect(meta()?.textContent?.trim()).toBe(`${t('chat.commit.mergeInto')} trunk`);
    });

    it('confirms publishing the branch when the project publishes instead of merging', async () => {
        const { confirm, meta } = await open({ mergeTarget: 'task/published', publish: true });
        expect(confirm()?.textContent?.trim()).toBe(t('chat.review.pushBranchAndDone'));
        expect(meta()?.textContent?.trim()).toBe(`${t('chat.commit.pushBranch')} task/published`);
    });

    it('keeps the verb its caller named for a commit that hands off no branch', async () => {
        const { confirm, meta } = await open({ confirmText: t('git.commit') });
        expect(confirm()?.textContent?.trim()).toBe(t('git.commit'));
        expect(meta()).toBeNull();
    });
});
