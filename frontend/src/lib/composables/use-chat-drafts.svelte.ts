import { getDraftText, setDraftText, loadDraftAttachments, saveDraftAttachments, clearDraftAttachments, type DraftAttachment } from '$lib/storage';
import { draftMayPaint, draftNeedsSave, draftAttachmentsMayPaint, draftAttachmentsNeedSave, rememberedAttachments, type StoredDraft, type StoredDraftAttachments } from '$lib/utils/chat-draft';
import { DRAFT_SAVE_DEBOUNCE_MS } from '$lib/constants';

/** DraftBelief is this tab's belief about one draft store: what the store holds (`null` until the opening
 * read answers) and how many writes this tab made since. A read paints only while the count it opened with
 * is still the count. */
interface DraftBelief<T> {
    task: string | null;
    stored: T;
    writes: number;
}

export interface ChatDrafts {
    /** text is the composer's text. Assigning it does not write the store; typed text arrives through
     * `saveOnPause`, which does. */
    get text(): string;
    set text(value: string);
    /** tray is the attachment tray as the form binds it. Its setter writes the store. */
    get tray(): { attachments: DraftAttachment[] };
    /** saveOnPause writes the store after a pause in typing rather than on every keystroke. */
    saveOnPause(text: string): void;
    /** clear empties the text and the tray and deletes both drafts. The send calls it, and so does a
     * conversation that no longer exists: its draft goes with it. */
    clear(): void;
    /** flush writes an unsaved draft before it goes away, unless a clear has superseded it. */
    flush(): void;
}

/**
 * useChatDrafts holds the composer's draft — text and images — as this tab believes the store holds them.
 * Two rules keep that belief true: every write goes through this file, and a read paints only while no local
 * write overtook it.
 *
 * The chat composer is its only caller.
 */
export function useChatDrafts(taskId: () => string, alive: () => boolean = () => true): ChatDrafts {
    let text = $state('');
    let attachments = $state<DraftAttachment[]>([]);
    let saveTimer: ReturnType<typeof setTimeout> | null = null;
    // A clear must survive teardown; the next real input or restoration opts back in.
    let flushSuppressed = false;

    const textDraft: DraftBelief<StoredDraft> = { task: null, stored: null, writes: 0 };
    const trayDraft: DraftBelief<StoredDraftAttachments> = { task: null, stored: null, writes: 0 };
    let textReadSeq = 0;
    let attachmentsReadSeq = 0;

    /** openDraftRead returns the write count a read must still find unchanged to paint. The belief resets
     * only on another task: a board frame re-runs these reads mid-flight, and a count forgotten there lets a
     * stale answer overwrite what the person just typed. */
    function openDraftRead<T>(draft: DraftBelief<T | null>, task: string): number {
        if (task !== draft.task) {
            draft.task = task;
            draft.stored = null;
            draft.writes = 0;
        }
        return draft.writes;
    }

    function cancelSaveTimer() {
        if (saveTimer) {
            clearTimeout(saveTimer);
            saveTimer = null;
        }
    }

    function writeText(value: string) {
        cancelSaveTimer();
        textDraft.stored = value;
        textDraft.writes++;
        setDraftText(taskId(), value).catch(() => {});
    }

    function writeAttachments(atts: DraftAttachment[]) {
        attachments = atts;
        if (!draftAttachmentsNeedSave(trayDraft.stored, atts)) return;
        trayDraft.stored = rememberedAttachments(atts);
        trayDraft.writes++;
        saveDraftAttachments(taskId(), atts).catch(() => {});
    }

    /** dropAttachments empties the tray and deletes its draft whatever the belief says: the send took the
     * images, or the task did. */
    function dropAttachments() {
        attachments = [];
        trayDraft.stored = [];
        trayDraft.writes++;
        clearDraftAttachments(taskId()).catch(() => {});
    }

    $effect(() => {
        const task = taskId();
        const seq = ++textReadSeq;
        const writesAtReadStart = openDraftRead(textDraft, task);
        const believed = textDraft.stored;
        getDraftText(task).then(saved => {
            if (!alive() || seq !== textReadSeq) return;
            if (!draftMayPaint(text, believed, textDraft.writes !== writesAtReadStart)) return;
            const stored = saved ?? '';
            text = stored;
            textDraft.stored = stored;
        }).catch(() => {});
    });

    $effect(() => {
        const task = taskId();
        const seq = ++attachmentsReadSeq;
        const writesAtReadStart = openDraftRead(trayDraft, task);
        loadDraftAttachments(task).then(atts => {
            if (!alive() || seq !== attachmentsReadSeq) return;
            const kept = atts.filter(a => a && a.mimeType && a.data);
            if (!draftAttachmentsMayPaint(attachments, trayDraft.writes !== writesAtReadStart)) return;
            attachments = kept;
            trayDraft.stored = rememberedAttachments(kept);
        }).catch(() => {});
    });

    const tray = {
        get attachments() { return attachments; },
        set attachments(atts: DraftAttachment[]) { writeAttachments(atts); },
    };

    return {
        get text() { return text; },
        set text(value: string) { text = value; },
        get tray() { return tray; },
        saveOnPause(val: string) {
            cancelSaveTimer();
            flushSuppressed = false;
            if (!draftNeedsSave(textDraft.stored, val)) return;
            saveTimer = setTimeout(() => {
                saveTimer = null;
                if (!flushSuppressed) writeText(val);
            }, DRAFT_SAVE_DEBOUNCE_MS);
        },
        clear() {
            flushSuppressed = true;
            writeText('');
            dropAttachments();
        },
        flush() {
            if (!flushSuppressed && draftNeedsSave(textDraft.stored, text)) writeText(text);
        },
    };
}
