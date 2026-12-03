/**
 * The shared @-file-mention state machine of the three chat-style inputs (ChatForm, EditForm,
 * CreateTaskModal).
 *
 * It owns trigger detection on input, the debounced `/api/fs/search`, the dropdown position and
 * active-row state, and insertion into the bound textarea, so the three forms share one
 * ArrowUp/ArrowDown/Enter/Escape block.
 */
import { detectMentionAtCursor, insertMention, getInputRect, type MentionTrigger } from '$lib/utils/file-mention';
import { searchFsPaths } from '$lib/api';

const MENTION_DEBOUNCE_MS = 150;

export interface FileMentionOptions {
    /** Search is skipped entirely while the project is unknown, for instance during create. */
    getProjectId: () => string | undefined;
    /** Optional task scope for the search (worktree-scoped mentions). */
    getTaskId?: () => string | undefined;
    getValue: () => string;
    setValue: (value: string) => void;
    getTextarea: () => HTMLTextAreaElement | null | undefined;
    /**
     * Element the dropdown aligns to. Defaults to the textarea itself;
     * ChatForm passes the styled input wrapper (the textarea's parent).
     */
    getPositionSource?: () => HTMLElement | null | undefined;
}

class FileMention {
    trigger = $state<MentionTrigger | null>(null);
    results = $state<Array<{ path: string }>>([]);
    position = $state<{ top: number; bottom: number; left: number; width: number } | null>(null);
    activeIndex = $state(0);

    private timer: ReturnType<typeof setTimeout> | null = null;
    private opts: FileMentionOptions;

    constructor(opts: FileMentionOptions) {
        this.opts = opts;
    }

    /** The suggestion list is on screen. It holds focus while a row is tapped, then hands it back. */
    get isOpen(): boolean {
        return this.position !== null && this.results.length > 0;
    }

    /** `<FileMentionDropdown>`'s props, so the three inputs do not each spell the mapping out. */
    get dropdownProps() {
        return {
            results: this.results,
            position: this.position,
            activeIndex: this.activeIndex,
            onSelect: (path: string) => this.select(path),
            onClose: () => this.handleClose(),
        };
    }

    /** handleInput detects a trigger from the textarea's `oninput` and searches; call it from that
     * handler. */
    handleInput() {
        const textarea = this.opts.getTextarea();
        if (!textarea) return;
        const cursorPos = textarea.selectionStart ?? 0;
        const trigger = detectMentionAtCursor(this.opts.getValue(), cursorPos);

        if (trigger) {
            this.trigger = trigger;
            this.activeIndex = 0;
            const container = this.opts.getPositionSource?.() ?? textarea;
            this.position = getInputRect(container);

            if (this.timer) clearTimeout(this.timer);
            this.timer = setTimeout(() => {
                this.search(trigger.query);
            }, MENTION_DEBOUNCE_MS);
        } else {
            this.close();
        }
    }

    /** handleKeydown consumes ArrowUp/ArrowDown/Enter/Escape while the dropdown is open, and says whether
     * it did. */
    handleKeydown(e: KeyboardEvent): boolean {
        if (!this.trigger || this.results.length === 0) return false;
        if (e.key === 'ArrowDown') {
            e.preventDefault();
            this.activeIndex = (this.activeIndex + 1) % this.results.length;
            return true;
        }
        if (e.key === 'ArrowUp') {
            e.preventDefault();
            this.activeIndex = (this.activeIndex - 1 + this.results.length) % this.results.length;
            return true;
        }
        if (e.key === 'Enter' && !e.shiftKey) {
            e.preventDefault();
            if (this.activeIndex >= 0 && this.activeIndex < this.results.length) {
                this.select(this.results[this.activeIndex].path);
            }
            return true;
        }
        if (e.key === 'Escape') {
            e.preventDefault();
            e.stopPropagation();
            this.close();
            return true;
        }
        return false;
    }

    /** select inserts a path picked from the dropdown, by mouse click or by Enter. */
    select(path: string) {
        const textarea = this.opts.getTextarea();
        if (!this.trigger || !textarea) return;
        const { value: newValue, cursorPos } = insertMention(this.opts.getValue(), this.trigger.atIndex, this.trigger.query, path);
        this.opts.setValue(newValue);
        this.close();
        // The caret goes back after the reactive update has painted the new value.
        requestAnimationFrame(() => {
            const el = this.opts.getTextarea();
            if (el) {
                el.focus();
                el.setSelectionRange(cursorPos, cursorPos);
            }
        });
    }

    /** handleClose is the dropdown's own close control: it closes and returns focus to the input. */
    handleClose() {
        this.close();
        this.opts.getTextarea()?.focus();
    }

    close() {
        this.trigger = null;
        this.results = [];
        this.position = null;
        this.activeIndex = 0;
        if (this.timer) {
            clearTimeout(this.timer);
            this.timer = null;
        }
    }

    private async search(query: string) {
        const projectId = this.opts.getProjectId();
        if (!projectId) return;
        try {
            const answer = await searchFsPaths({ query, project: projectId, task: this.opts.getTaskId?.() });
            this.results = answer.results || [];
        } catch {
            this.results = [];
        }
    }
}

export function useFileMention(opts: FileMentionOptions): FileMention {
    return new FileMention(opts);
}
