// One press closes one thing, deepest first, and the maximize shortcut belongs to the column holding focus.
// These fail when the ladder reorders (a press that closes the whole view while the editor is full-screen),
// when a background floating window loses its Escape, or when the shortcut fires for the wrong column.
import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { attachTaskDetailKeys, type TaskDetailKeyHost } from '$lib/composables/use-task-detail-keys';

const TOGGLE_KEY = 'control+arrowup'; // the shape Preferences stores, as keyboard.ts normalizes it

// jsdom has no layout: the navigation scrolls what it focused, and that call is what would throw.
beforeAll(() => { Element.prototype.scrollIntoView = vi.fn(); });

function press(init: Partial<KeyboardEventInit> & { key: string }) {
    const event = new KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...init });
    window.dispatchEvent(event);
    return event;
}

let detach: (() => void) | null = null;

function mountColumns(): HTMLElement {
    document.body.innerHTML = `
        <div id="root">
            <div class="column column-context"><div class="task-list"><div class="task-wrapper"><div class="card" tabindex="-1"></div></div></div></div>
            <div class="column column-chat"><div class="chat-messages" tabindex="-1"></div><textarea></textarea></div>
            <div class="column column-diff"><div class="diff-file-section"><button class="diff-file-header"></button></div></div>
        </div>`;
    return document.getElementById('root')!;
}

function makeHost(root: HTMLElement, overrides: Partial<TaskDetailKeyHost> = {}): TaskDetailKeyHost {
    return {
        root: () => root,
        isFloating: () => false,
        backgroundTaskOpen: () => false,
        isMobile: () => false,
        activeTab: () => 'chat',
        isEditingFile: () => false,
        hasComparison: () => true,
        isCheckpointOpen: () => false,
        isDiffFullscreen: () => false,
        isChatFullscreen: () => false,
        hasSelection: () => false,
        toggleFullscreenKey: () => TOGGLE_KEY,
        collapseDiffFullscreen: vi.fn(),
        collapseChatFullscreen: vi.fn(),
        closeCheckpoint: vi.fn(),
        clearSelection: vi.fn(),
        requestClose: vi.fn(),
        toggleChatFullscreen: vi.fn(),
        toggleEditorFullscreen: vi.fn(),
        toggleDiffFullscreen: vi.fn(),
        ...overrides,
    };
}

function attach(host: TaskDetailKeyHost) {
    detach = attachTaskDetailKeys(host);
    return host;
}

afterEach(() => {
    detach?.();
    detach = null;
    document.body.innerHTML = '';
    (document.activeElement as HTMLElement | null)?.blur?.();
});

describe('Escape closes one thing per press, deepest first', () => {
    it('a full-screen diff editor collapses and the view stays open', () => {
        const host = attach(makeHost(mountColumns(), { isDiffFullscreen: () => true }));
        press({ key: 'Escape' });
        expect(host.collapseDiffFullscreen).toHaveBeenCalledTimes(1);
        expect(host.requestClose).not.toHaveBeenCalled();
    });

    it('a maximized chat collapses before the checkpoint overlay closes', () => {
        const host = attach(makeHost(mountColumns(), { isChatFullscreen: () => true, isCheckpointOpen: () => true }));
        press({ key: 'Escape' });
        expect(host.collapseChatFullscreen).toHaveBeenCalledTimes(1);
        expect(host.closeCheckpoint).not.toHaveBeenCalled();
    });

    it('an open checkpoint overlay closes before the selection clears', () => {
        const host = attach(makeHost(mountColumns(), { isCheckpointOpen: () => true, hasSelection: () => true }));
        press({ key: 'Escape' });
        expect(host.closeCheckpoint).toHaveBeenCalledTimes(1);
        expect(host.clearSelection).not.toHaveBeenCalled();
    });

    it('a selection clears before the view closes', () => {
        const host = attach(makeHost(mountColumns(), { hasSelection: () => true }));
        press({ key: 'Escape' });
        expect(host.clearSelection).toHaveBeenCalledTimes(1);
        expect(host.requestClose).not.toHaveBeenCalled();
    });

    it('with nothing open the view itself closes', () => {
        const host = attach(makeHost(mountColumns()));
        press({ key: 'Escape' });
        expect(host.requestClose).toHaveBeenCalledTimes(1);
    });

    it('a floating window open in the background keeps its Escape', () => {
        const host = attach(makeHost(mountColumns(), { backgroundTaskOpen: () => true }));
        press({ key: 'Escape' });
        expect(host.requestClose).not.toHaveBeenCalled();
    });

    it('a press inside a field is not a close', () => {
        const root = mountColumns();
        const input = document.createElement('input');
        root.appendChild(input);
        input.focus();
        const host = attach(makeHost(root));
        press({ key: 'Escape' });
        expect(host.requestClose).not.toHaveBeenCalled();
    });
});

describe('the maximize shortcut belongs to the focused column', () => {
    it('focus in the chat maximizes the chat', () => {
        const root = mountColumns();
        root.querySelector<HTMLElement>('.column-chat .chat-messages')!.focus();
        const host = attach(makeHost(root));
        const event = press({ key: 'ArrowUp', ctrlKey: true });
        expect(host.toggleChatFullscreen).toHaveBeenCalledTimes(1);
        expect(host.toggleDiffFullscreen).not.toHaveBeenCalled();
        expect(event.defaultPrevented).toBe(true);
    });

    it('focus in the diff with a file being edited maximizes the editor, not the panel', () => {
        const root = mountColumns();
        root.querySelector<HTMLElement>('.column-diff button.diff-file-header')!.focus();
        const host = attach(makeHost(root, { isEditingFile: () => true }));
        press({ key: 'ArrowUp', ctrlKey: true });
        expect(host.toggleEditorFullscreen).toHaveBeenCalledTimes(1);
        expect(host.toggleDiffFullscreen).not.toHaveBeenCalled();
    });

    it('a diff with nothing to compare has no maximize to give', () => {
        const root = mountColumns();
        root.querySelector<HTMLElement>('.column-diff button.diff-file-header')!.focus();
        const host = attach(makeHost(root, { hasComparison: () => false }));
        const event = press({ key: 'ArrowUp', ctrlKey: true });
        expect(host.toggleDiffFullscreen).not.toHaveBeenCalled();
        expect(event.defaultPrevented).toBe(false);
    });
});

describe('the arrows move real focus between the columns', () => {
    it('Right from the board lands on the chat input', () => {
        const root = mountColumns();
        root.querySelector<HTMLElement>('.column-context .card')!.focus();
        attach(makeHost(root));
        press({ key: 'ArrowRight' });
        expect(document.activeElement).toBe(root.querySelector('textarea'));
    });

    it('Right from the chat lands on the first diff file header', () => {
        const root = mountColumns();
        root.querySelector<HTMLElement>('.column-chat .chat-messages')!.focus();
        attach(makeHost(root));
        press({ key: 'ArrowRight' });
        expect(document.activeElement).toBe(root.querySelector('.column-diff button.diff-file-header'));
    });

    it('an arrow in an editable field keeps the caret', () => {
        const root = mountColumns();
        const field = root.querySelector('textarea')!;
        field.focus();
        attach(makeHost(root));
        const event = press({ key: 'ArrowRight' });
        expect(event.defaultPrevented).toBe(false);
        expect(document.activeElement).toBe(field);
    });
});
