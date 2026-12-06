import { asChatScrollKey, canSwitchDetailColumn, chatScrollDelta, resolveDetailColumn, resolveDiffFileTarget, type DetailColumnId } from './use-task-detail-column-nav';
import { resolveOverviewArrowTarget } from './use-board-arrow-nav';
import { isEditableTarget, matchShortcut } from '$lib/utils/keyboard';
import { isAnyModalOpen } from '$lib/utils/modal-state';

/**
 * TaskDetailKeyHost is what the task view's keyboard owes the screen that owns it. Every answer is asked for
 * at the keypress: the fullscreen flags, the tab and the selection all move between presses, and a value
 * captured when the listener was attached would answer for a screen that no longer exists.
 *
 * @knipignore The keyboard ladder's test is the only file that names the type; the screen passes an object
 * literal.
 */
export interface TaskDetailKeyHost {
    /** The panel root the three columns live under; null before it mounts. */
    root: () => HTMLElement | null;
    /** The floating window is chat only: no column to cycle, and its own Escape. */
    isFloating: () => boolean;
    /** A floating window is open over this view, so Escape belongs to it and not here. */
    backgroundTaskOpen: () => boolean;
    isMobile: () => boolean;
    /** The mobile tab. One column is shown at a time, so a page key belongs to the transcript only on Chat. */
    activeTab: () => string;
    isEditingFile: () => boolean;
    /** A branch or a worktree: with neither there is no comparison to maximize. */
    hasComparison: () => boolean;
    isCheckpointOpen: () => boolean;
    isDiffFullscreen: () => boolean;
    isChatFullscreen: () => boolean;
    hasSelection: () => boolean;
    /** The maximize shortcut as Preferences name it; empty means the shortcut is unset. */
    toggleFullscreenKey: () => string;
    collapseDiffFullscreen: () => void;
    collapseChatFullscreen: () => void;
    closeCheckpoint: () => void;
    clearSelection: () => void;
    requestClose: () => void;
    toggleChatFullscreen: () => void;
    toggleEditorFullscreen: () => void;
    toggleDiffFullscreen: () => void;
}

/** Columns resolved once per keypress, not once per question asked of them. */
interface DetailColumns {
    board: HTMLElement | null;
    chat: HTMLElement | null;
    diff: HTMLElement | null;
}

function columnsOf(root: HTMLElement): DetailColumns {
    return {
        board: root.querySelector<HTMLElement>('.column-context'),
        chat: root.querySelector<HTMLElement>('.column-chat'),
        diff: root.querySelector<HTMLElement>('.column-diff'),
    };
}

/** focusRow focuses a row and keeps it in view. */
function focusTarget(target: HTMLElement): void {
    target.focus();
    target.scrollIntoView({ block: 'nearest', inline: 'nearest' });
}

/**
 * attachTaskDetailKeys owns the task view's window keydown: Escape's ladder, the maximize shortcut, and the
 * navigation across the three columns. It attaches nothing until called and returns the detach. The
 * decisions are the pure resolvers in `use-task-detail-column-nav.ts` and `use-board-arrow-nav.ts`; this
 * holds only the DOM.
 */
export function attachTaskDetailKeys(host: TaskDetailKeyHost): () => void {
    function handleKey(e: KeyboardEvent) {
        if (e.key === 'Escape') {
            // The floating task view owns Escape while it is open, so a background full task view does not
            // close at the same time.
            if (!host.isFloating() && host.backgroundTaskOpen()) return;
            // A click in an input or textarea is not a close.
            const tag = (document.activeElement as HTMLElement)?.tagName.toLowerCase();
            if (tag === 'input' || tag === 'textarea' || tag === 'select') return;
            // One thing closes per press, deepest first: a full-screen editor, then the maximized chat,
            // then the checkpoint overlay, then the multi-select, and only then the view itself.
            if (host.isDiffFullscreen()) {
                host.collapseDiffFullscreen();
            } else if (host.isChatFullscreen()) {
                host.collapseChatFullscreen();
            } else if (host.isCheckpointOpen()) {
                host.closeCheckpoint();
            } else if (host.hasSelection()) {
                host.clearSelection();
            } else {
                host.requestClose();
            }
            return;
        }

        // The maximize shortcut (default Ctrl+Up) works on the focused column: chat maximizes the chat,
        // diff opens the editor while a file is being edited and maximizes the diff otherwise. The checkpoint
        // overlay and a task with neither branch nor worktree have no maximize button, so the shortcut does
        // nothing there.
        if (e.key === 'ArrowUp' && !e.repeat && !e.defaultPrevented) {
            const shortcut = host.toggleFullscreenKey();
            if (shortcut && matchShortcut(shortcut, e)) {
                const active = document.activeElement;
                const root = host.root();
                if (active instanceof HTMLElement && root) {
                    const cols = columnsOf(root);
                    if (cols.chat?.contains(active)) {
                        e.preventDefault();
                        host.toggleChatFullscreen();
                        return;
                    }
                    if (cols.diff?.contains(active)) {
                        if (host.isEditingFile()) {
                            e.preventDefault();
                            host.toggleEditorFullscreen();
                        } else if (!host.isCheckpointOpen() && host.hasComparison()) {
                            e.preventDefault();
                            host.toggleDiffFullscreen();
                        }
                    }
                }
                return;
            }
        }

        const scrollKey = asChatScrollKey(e.key);
        if (scrollKey) {
            // Each column answers these keys its own way: Chat scrolls the transcript, and in Diff and
            // Board an arrow steps between the column's own targets. Focus outside all three anchors to the
            // board overview.
            if (e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
            const active = document.activeElement;
            if (active instanceof HTMLElement && isEditableTarget(active)) return;
            if (isAnyModalOpen()) return;
            if (host.isMobile() && host.activeTab() !== 'context') return;
            const root = host.root();
            if (!root) return;
            const cols = columnsOf(root);
            if (active instanceof HTMLElement && cols.chat?.contains(active)) {
                const scroller = cols.chat.querySelector<HTMLElement>('.chat-messages');
                if (!scroller) return;
                e.preventDefault();
                scroller.scrollBy({ top: chatScrollDelta(scrollKey, scroller.clientHeight), behavior: 'smooth' });
                return;
            }
            // The other two columns are a ring of focusable rows: a page is not a step on it.
            if (scrollKey === 'PageDown' || scrollKey === 'PageUp') return;
            if (!host.isEditingFile() && active instanceof HTMLElement && cols.diff?.contains(active)) {
                const sections = Array.from(cols.diff.querySelectorAll<HTMLElement>('.diff-file-section'));
                const headers = sections
                    .map(s => s.querySelector<HTMLElement>('button.diff-file-header'))
                    .filter((h): h is HTMLElement => !!h);
                const target = resolveDiffFileTarget({ sections, headers, activeElement: active, key: scrollKey });
                if (!target) return;
                e.preventDefault();
                focusTarget(target);
                return;
            }
            const cards = Array.from(root.querySelectorAll<HTMLElement>('.task-list .task-wrapper > .card'));
            const target = resolveOverviewArrowTarget({ cards, activeElement: active, key: scrollKey });
            if (!target) return;
            e.preventDefault();
            focusTarget(target);
            return;
        }

        if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
            // Ctrl+Alt+arrows step through Board, Chat and Diff in a ring, from any focus. A plain arrow
            // keeps the browser's own caret movement in editable focus, the chat input included.
            const active = document.activeElement;
            if (!canSwitchDetailColumn({
                ctrlKey: e.ctrlKey,
                altKey: e.altKey,
                metaKey: e.metaKey,
                shiftKey: e.shiftKey,
                defaultPrevented: e.defaultPrevented,
                isMobile: host.isMobile(),
                blocked: isAnyModalOpen(),
                editingFile: host.isEditingFile(),
                diffFullscreen: host.isDiffFullscreen(),
                chatFullscreen: host.isChatFullscreen(),
                isEditable: active instanceof HTMLElement && isEditableTarget(active),
            })) return;
            const root = host.root();
            if (!root) return;
            const cols = columnsOf(root);
            const current: DetailColumnId | null = active instanceof HTMLElement
                ? (cols.board?.contains(active) ? 'board' : cols.chat?.contains(active) ? 'chat' : cols.diff?.contains(active) ? 'diff' : null)
                : null;
            const next = resolveDetailColumn(['board', 'chat', 'diff'], current, e.key);
            if (!next) return;
            let target: HTMLElement | null = null;
            if (next === 'board') {
                target =
                    (active instanceof HTMLElement && cols.board?.contains(active) ? (active.closest('.task-list .task-wrapper > .card') as HTMLElement | null) : null) ||
                    root.querySelector<HTMLElement>('.task-list .task-wrapper > .card') ||
                    cols.board;
            } else if (next === 'chat') {
                target = cols.chat?.querySelector<HTMLElement>('textarea') || cols.chat?.querySelector<HTMLElement>('.chat-messages') || cols.chat;
            } else {
                target = cols.diff?.querySelector<HTMLElement>('button.diff-file-header') || cols.diff;
            }
            if (!target) return;
            e.preventDefault();
            focusTarget(target);
        }
    }

    window.addEventListener('keydown', handleKey);
    return () => window.removeEventListener('keydown', handleKey);
}
