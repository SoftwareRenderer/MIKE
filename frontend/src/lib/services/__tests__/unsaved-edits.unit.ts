import { describe, it, expect, vi, afterEach } from 'vitest';

// The question a navigation asks before it removes an open message editor. Two failures matter: a navigation
// with nothing registered must not stop, and one with text registered must not pass without an answer.

const mocks = vi.hoisted(() => ({ showConfirm: vi.fn() }));

vi.mock('$lib/stores', () => ({ dialogStore: { showConfirm: (...args: unknown[]) => mocks.showConfirm(...args) } }));

import { registerUnsavedEdit, confirmDiscardUnsavedEdits } from '$lib/services/unsaved-edits';
import { t } from '$lib/i18n';

// The registrations of the current test. The registry is module state, so a registration left behind would
// ask during the tests that follow.
let releases: (() => void)[] = [];

function hold(isDirty: () => boolean) {
    const release = registerUnsavedEdit(isDirty);
    releases.push(release);
    return release;
}

afterEach(() => {
    releases.forEach(r => r());
    releases = [];
    vi.clearAllMocks();
});

// A beforeunload event. Its cancellation is the only effect observable here.
function unload(): Event {
    const e = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(e);
    return e;
}

describe('confirmDiscardUnsavedEdits', () => {
    it('answers true with no dialog when nothing is registered', async () => {
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });

    it('answers true with no dialog while a registered editor reports no change', async () => {
        hold(() => false);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });

    it('asks once when a registered editor reports a change', async () => {
        hold(() => false);
        hold(() => true);
        mocks.showConfirm.mockResolvedValue(false);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(false);
        expect(mocks.showConfirm).toHaveBeenCalledTimes(1);
        const asked = mocks.showConfirm.mock.calls[0][0] as { confirmText: string; cancelText: string };
        // Discard confirms; keeping the edit is the named cancel.
        expect(asked.confirmText).toBe(t('app.discard'));
        expect(asked.cancelText).toBe(t('app.keepEditing'));
    });

    it('returns the answer the dialog gave', async () => {
        hold(() => true);
        mocks.showConfirm.mockResolvedValue(true);
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
    });

    it('answers true after the reporting editor is removed', async () => {
        const release = hold(() => true);
        release();
        releases = [];
        await expect(confirmDiscardUnsavedEdits()).resolves.toBe(true);
        expect(mocks.showConfirm).not.toHaveBeenCalled();
    });
});

describe('beforeunload', () => {
    it('does not cancel a reload when nothing is registered', () => {
        expect(unload().defaultPrevented).toBe(false);
    });

    it('cancels the reload while an editor reports a change', () => {
        hold(() => false);
        hold(() => true);
        expect(unload().defaultPrevented).toBe(true);
    });

    it('does not cancel the reload after the last editor is removed', () => {
        const release = hold(() => true);
        release();
        releases = [];
        expect(unload().defaultPrevented).toBe(false);
    });
});
