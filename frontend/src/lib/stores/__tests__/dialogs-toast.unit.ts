import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { DialogStore } from '../dialogs.svelte';
import { TOAST_ACTION_DURATION_MS, TOAST_DURATION_MS } from '$lib/constants';

/**
 * The store owns the toast's whole lifetime — Toast.svelte only renders what is in
 * `store.toast`. That is only true because the dismissal timer lives here, so the
 * budget is asserted here: a caller asking for a longer toast must get it.
 */
describe('DialogStore.showToast', () => {
    let store: DialogStore;

    beforeEach(() => {
        vi.useFakeTimers();
        store = new DialogStore();
    });

    afterEach(() => {
        vi.useRealTimers();
    });

    it('publishes the message and type', () => {
        store.showToast('Saved', 'success');
        expect(store.toast).toEqual({ message: 'Saved', type: 'success' });
    });

    it('releases the toast after the default duration', () => {
        store.showToast('Saved');

        vi.advanceTimersByTime(TOAST_DURATION_MS - 1);
        expect(store.toast).not.toBeNull();

        vi.advanceTimersByTime(1);
        expect(store.toast).toBeNull();
    });

    it('honours a caller-supplied duration', () => {
        store.showToast('Long thing', 'error', TOAST_DURATION_MS * 2);

        vi.advanceTimersByTime(TOAST_DURATION_MS);
        expect(store.toast).not.toBeNull();

        vi.advanceTimersByTime(TOAST_DURATION_MS);
        expect(store.toast).toBeNull();
    });

    it('replaces a pending toast without letting the old timer dismiss the new one', () => {
        store.showToast('First', 'error', 1000);
        vi.advanceTimersByTime(500);
        store.showToast('Second', 'success', 5000);

        // The first toast's timer would have fired right about now.
        vi.advanceTimersByTime(600);
        expect(store.toast).toEqual({ message: 'Second', type: 'success' });
    });
});

/**
 * The action is how a toast offers to put a write back. It stays up longer than a message that only has to
 * be read, and pressing it retires the offer — a second click would run the same write twice.
 */
describe('DialogStore.showToast with an action', () => {
    // Neither string is catalog copy: what is asserted here is that the record carries what it was handed,
    // and a copy asserted in a test is copy the catalog stops owning.
    const MESSAGE = 'Rows went back where they came from';
    const LABEL = 'Put them back';
    let store: DialogStore;

    beforeEach(() => {
        vi.useFakeTimers();
        store = new DialogStore();
    });

    afterEach(() => {
        vi.useRealTimers();
    });

    it('publishes the action beside the message, and nothing beside a plain toast', () => {
        const run = vi.fn();
        store.showToast(MESSAGE, 'success', undefined, { label: LABEL, run });

        expect(store.toast?.message).toBe(MESSAGE);
        expect(store.toast?.action?.label).toBe(LABEL);
        expect(store.toast?.action?.run).toBe(run);

        store.showToast('Just a message', 'success');
        expect(store.toast).toEqual({ message: 'Just a message', type: 'success' });
    });

    it('stays up longer than a message that asks for no click, and still goes away', () => {
        store.showToast(MESSAGE, 'success', undefined, { label: LABEL, run: vi.fn() });

        vi.advanceTimersByTime(TOAST_DURATION_MS);
        expect(store.toast).not.toBeNull();

        vi.advanceTimersByTime(TOAST_ACTION_DURATION_MS - TOAST_DURATION_MS);
        expect(store.toast).toBeNull();
    });

    it('honours a caller-supplied duration over the action default', () => {
        store.showToast(MESSAGE, 'success', 1000, { label: LABEL, run: vi.fn() });

        vi.advanceTimersByTime(1000);
        expect(store.toast).toBeNull();
    });

    it('dismissToast takes the offer down now and spends its timer with it', () => {
        store.showToast(MESSAGE, 'success', undefined, { label: LABEL, run: vi.fn() });
        store.dismissToast();

        expect(store.toast).toBeNull();
        // A timer left behind would dismiss the *next* toast on this one's schedule.
        store.showToast('Unrelated', 'error', 1000);
        vi.advanceTimersByTime(2000);
        expect(store.toast).toBeNull();
    });
});
