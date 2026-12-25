// ─── Toast ───
import { TOAST_ACTION_DURATION_MS, TOAST_DURATION_MS } from '$lib/constants';
import { t } from '$lib/i18n';

/**
 * The one button a toast can carry, for a write the operator can put back. The store dismisses the toast on
 * the click either way: an offer that has been taken is not still on screen.
 */
export interface ToastAction {
    label: string;
    run: () => void;
}

/**
 * How a promise-backed dialog colours its own answer. `destructive` is the thing being undone; `default`
 * is the ordinary yes, in the primary green every dialog's confirm button wears. `showConfirm` answers
 * with `destructive` when a caller names no variant, because most of what gets confirmed here destroys
 * something — a question that asks permission is the exception and says so.
 */
export type DialogVariant = 'default' | 'destructive';

/** The handle a promise-backed dialog settles its caller's promise with. */
interface SlotRequest<Answer> {
    _resolve?: (value: Answer) => void;
}

/**
 * One dialog that answers a promise: the pending request its dialog arms itself from, and the promise
 * its caller waits on. `open` is the only write that puts a request in and `clear` the only one that
 * takes it out, which is what keeps the slot the single source of "is this dialog open" — the rule the
 * dialog half of the pattern, `use-promise-dialog.svelte.ts`, is written against.
 *
 * A request still pending when a newer one opens is answered `declined` rather than dropped, so the
 * older caller resumes as cancelled instead of hanging on a dialog now showing someone else's request.
 *
 * @knipignore modal-state's test empties every slot it finds by `instanceof`.
 */
export class PromiseSlot<Request, Answer> {
    /** pending is the request awaiting an answer, or null. Only open() and clear() write it. */
    public pending = $state.raw<(Request & SlotRequest<Answer>) | null>(null);

    /** This dialog's own no — what a caller gets when its request never reached a button. */
    private readonly declined: Answer;

    constructor(declined: Answer) {
        this.declined = declined;
    }

    /** open puts `request` up as the pending request, and is the promise the dialog settles. */
    public open(request: Request): Promise<Answer> {
        this.pending?._resolve?.(this.declined);
        return new Promise<Answer>((resolve) => {
            this.pending = { ...request, _resolve: resolve };
        });
    }

    /** clear empties the slot; it is the only write a dialog is given. */
    public clear(): void {
        this.pending = null;
    }
}

/** What a caller asks `showConfirm` to put up. */
interface ConfirmationRequest {
    title: string;
    message: string;
    items?: string[];
    confirmText?: string;
    cancelText?: string;
    variant?: DialogVariant;
}

/** The request on screen: a confirmation, or a notice once `showNotice` has given it one button. */
interface PendingConfirmation extends ConfirmationRequest {
    /** okText is set by showNotice(): the dialog gets a single button. */
    okText?: string;
}

/** What the delete-project dialog is asked to put up, all of it read off the row the person clicked. */
interface DeleteProjectRequest {
    /** The project's display name, which may differ from the folder's name. */
    name: string;
    /** The folder's name — the one string that has to be typed to give the folder up. */
    folder: string;
    path: string;
    /** Whether this server wrote that folder, by cloning it or by `git init`. Only then may the dialog
     *  offer to delete it. */
    cloned: boolean;
    initialized: boolean;
}

/** The dialog's answer: `null` when the person walked away; otherwise what to do with the folder. */
export interface ProjectDeletionChoice {
    deleteData: boolean;
    confirmName: string;
}

interface CommitDialogRequest {
    message: string;
    /** Given only when the dialog's own answer — the verb plus the branch below — is not the wording wanted,
     * as with a project-level commit that merges nothing. */
    confirmText?: string;
    cancelText?: string;
    authorName?: string;
    authorEmail?: string;
    /** The branch the click lands the work on: merged into, or published as. The preview stream's metadata
     * frame replaces it, and `publish`, with the server's own answer. */
    mergeTarget?: string;
    /** Whether the project publishes branches instead of merging them, which decides the verb. */
    publish?: boolean;
    streaming?: boolean;
    promptProgress?: number;
    projectId?: string;
    taskId?: string;
}

/**
 * A stat value is either a snapshot number or a getter. A getter lets the dialog's chart follow a
 * reactive source such as the stream state while the dialog is open.
 */
interface CompressContextRequest {
    used?: number | (() => number);
    limit?: number | (() => number);
    sessionCost?: number | (() => number);
    confirmText?: string;
    cancelText?: string;
}

export class DialogStore {
    public toast = $state.raw<{ message: string; type: 'error' | 'success'; action?: ToastAction } | null>(null);

    public readonly confirmationSlot = new PromiseSlot<PendingConfirmation, boolean>(false);
    public readonly deleteProjectSlot = new PromiseSlot<DeleteProjectRequest, ProjectDeletionChoice | null>(null);
    public readonly commitDialogSlot = new PromiseSlot<CommitDialogRequest, string | null>(null);
    public readonly compressContextDialogSlot = new PromiseSlot<CompressContextRequest, boolean>(false);

    /** toastTimer is the pending dismissal — one toast at a time, so one timer at a time. */
    private toastTimer: ReturnType<typeof setTimeout> | null = null;

    /** showToast puts a message up for `duration` ms. An action stays up longer by default: it has to be
     *  clicked, not only read. */
    public showToast(message: string, type: 'error' | 'success' = 'error', duration?: number, action?: ToastAction) {
        // Without this, a toast shown while an older one is still counting down inherits the older
        // timer and disappears on the previous toast's schedule.
        if (this.toastTimer) clearTimeout(this.toastTimer);
        this.toast = action ? { message, type, action } : { message, type };
        this.toastTimer = setTimeout(() => {
            this.toastTimer = null;
            this.toast = null;
        }, duration ?? (action ? TOAST_ACTION_DURATION_MS : TOAST_DURATION_MS));
    }

    /** dismissToast takes a toast down now and spends its timer with it. */
    public dismissToast() {
        if (this.toastTimer) clearTimeout(this.toastTimer);
        this.toastTimer = null;
        this.toast = null;
    }

    /** showConfirm puts up a confirmation and answers true when confirmed, false when cancelled. */
    public showConfirm(options: ConfirmationRequest): Promise<boolean> {
        return this.confirmationSlot.open({
            ...options,
            confirmText: options.confirmText ?? t('app.confirm.confirm'),
            cancelText: options.cancelText ?? t('app.cancel'),
            variant: options.variant ?? 'destructive',
        });
    }

    /** showNotice puts up a message with one button. It replaces any open confirmation, so two never stack. */
    public showNotice(options: {
        title: string;
        message: string;
        items?: string[];
        okText?: string;
    }): Promise<void> {
        // The answer is the notice's own business: the caller waits for the dismissal, not for a yes.
        return this.confirmationSlot.open({
            ...options,
            okText: options.okText ?? t('app.ok'),
            variant: 'default',
        }).then(() => undefined);
    }

    /**
     * showDeleteProject asks whether a project leaves the board, and for a folder this server wrote
     * whether the folder leaves the disk with it. The destructive answer needs the folder's name typed.
     */
    public showDeleteProject(options: DeleteProjectRequest): Promise<ProjectDeletionChoice | null> {
        return this.deleteProjectSlot.open({ ...options });
    }

    /** showCommitDialog puts up the commit confirmation and answers with the edited message, or null when
     * cancelled. Its confirm button words itself from `publish` and `mergeTarget` unless the caller names the
     * verb, so the review bar's button and this dialog's cannot disagree. */
    public showCommitDialog(options: CommitDialogRequest): Promise<string | null> {
        return this.commitDialogSlot.open({
            ...options,
            cancelText: options.cancelText ?? t('app.cancel'),
        });
    }

    /**
     * showCompressContextDialog puts up the Compress Context dialog and answers true when confirmed, false
     * when cancelled. A getter for `used`, `limit` or `sessionCost` keeps those numbers moving while the
     * dialog is open.
     */
    public showCompressContextDialog(options: CompressContextRequest): Promise<boolean> {
        return this.compressContextDialogSlot.open({
            ...options,
            confirmText: options.confirmText ?? t('app.dialog.compress'),
            cancelText: options.cancelText ?? t('app.cancel'),
        });
    }
}
