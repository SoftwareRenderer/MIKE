/**
 * unsaved-edits tracks the message editors holding text the server has not stored. That text exists only
 * inside the editor, so the editor is the only thing that can report it, and every navigation that removes
 * an editor asks first.
 *
 * An editor registers a predicate rather than a boolean, so typing costs nothing and the answer is read when
 * the navigation happens. The registry is a set because the task view and the floating window can both be
 * open: nothing held means no registered editor reports text.
 */
import { dialogStore } from '$lib/stores';
import { t } from '$lib/i18n';

const editors = new Set<() => boolean>();

function anythingHeld(): boolean {
    for (const isDirty of editors) {
        if (isDirty()) return true;
    }
    return false;
}

/** warnOnUnload handles the navigation the app does not run — a reload or a closed tab — which answers with
 *  the browser's own prompt. It writes no text of its own. */
function warnOnUnload(e: BeforeUnloadEvent) {
    if (!anythingHeld()) return;
    e.preventDefault();
    e.returnValue = '';
}

/** registerUnsavedEdit records one editor's dirtiness predicate and returns the function that removes it. */
export function registerUnsavedEdit(isDirty: () => boolean): () => void {
    editors.add(isDirty);
    if (editors.size === 1) window.addEventListener('beforeunload', warnOnUnload);
    return () => {
        editors.delete(isDirty);
        if (editors.size === 0) window.removeEventListener('beforeunload', warnOnUnload);
    };
}

/** confirmDiscardUnsavedEdits answers whether the caller may navigate away: true when no editor reports text,
 *  otherwise the answer to one dialog. A false answer means leave the screen unchanged. */
export function confirmDiscardUnsavedEdits(): Promise<boolean> {
    if (!anythingHeld()) return Promise.resolve(true);
    return dialogStore.showConfirm({
        title: t('chat.edit.unsavedTitle'),
        message: t('chat.edit.unsavedMessage'),
        confirmText: t('app.discard'),
        cancelText: t('app.keepEditing'),
    });
}
