/**
 * `ui.modal` — an app-level dialog for sandboxed UI extensions. An extension's own iframe is
 * invisible once it stops overlaying the editor, so anything it must show after handing control back
 * is rendered by the host (plain DOM, because capability handlers run outside any component). Stacked
 * dialogs close inside-out; the promise resolves true if the person pressed a button, false if the
 * dialog closed any other way.
 *
 * A dialog opened with an `id` is addressable: the extension repaints its text while its own work is
 * still running, and every outcome is reported to the frame as it happens, so a long run never awaits
 * the call that opened the dialog. Who is speaking is the host's copy, never the extension's: the
 * attribution line and each button's accessible name are written from the extension's name at open,
 * and an update reaches neither.
 */

import { t } from '$lib/i18n';
import { Z } from '$lib/constants/z-layers';

/** One button the extension declares. The host builds the node, its place in the footer and its
 *  accessible name; the frame contributes two strings and never markup. */
export interface ModalButton {
    id: string;
    label: string;
}

/** What a dialog reports to the frame: the id of the button the person pressed, or null when they
 *  dismissed it — the header's ×, Escape, the backdrop, or the host taking it away. */
interface ModalOutcome {
    buttonId: string | null;
}

export interface ExtensionModalOptions {
    /** Dialog heading. With none the dialog has no title node, so a later update can set no title
     *  either: an update rewrites nodes the dialog already has. */
    title?: string;
    /** Body text (required — enforced by the capability args schema). */
    message: string;
    /** Confirm button label, for a dialog that declares no buttons. Defaults to "OK", or "Save" when
     *  an attachment is present. */
    confirmLabel?: string;
    /** Attributed in the footer ("Shown by <name>") and carried into every button's accessible name. */
    extensionName?: string;
    /**
     * The file the host writes, and only when the person presses the confirm button. An extension frame
     * has `sandbox="allow-scripts"` with no `allow-downloads`, so this is the only way the bytes an
     * extension computed reach the machine.
     */
    attachment?: ExtensionAttachment;
    /** Identity an update addresses the dialog by, owned by `extensionId` at `anchor`. */
    id?: string;
    extensionId?: string;
    anchor?: HTMLElement | null;
    /** The button set, fixed at open. Required of an addressable dialog, so a reported press is always
     *  an id the extension named and a reported dismissal is always `null`. */
    buttons?: ModalButton[];
    /** Called once, with the outcome, for a press or a dismissal — never for a close the extension
     *  asked for itself. */
    onOutcome?: (outcome: ModalOutcome) => void;
}

/** What an update may rewrite: text, and the labels of buttons that already exist. */
export interface ExtensionModalPatch {
    title?: string;
    message?: string;
    buttons?: unknown;
}

/**
 * AttachmentBody is the body of a save: text, written as UTF-8, or bytes, written as posted. A compressed
 * stream does not survive the encoding step that carries text, so the frame picks one and the host never
 * converts one into the other (`docs/ui-extensions.md`).
 */
export type AttachmentBody = { text: string } | { bytes: Uint8Array<ArrayBuffer> };

/** One file to save. `filename` is already a basename and the body already bounded: the caller refuses
 *  what it will not write instead of truncating it. */
type ExtensionAttachment = AttachmentBody & {
    filename: string;
    mime?: string;
};

/**
 * Downloads from the host page. The object URL is revoked one task later: revoking it in the same
 * turn can cancel the save before the browser has the bytes.
 */
function saveAttachment(a: ExtensionAttachment): void {
    const binary = 'bytes' in a;
    const body: BlobPart = binary ? a.bytes : a.text;
    const url = URL.createObjectURL(
        new Blob([body], { type: a.mime || (binary ? 'application/octet-stream' : 'text/plain') }));
    const link = document.createElement('a');
    link.href = url;
    link.download = a.filename;
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 0);
}

/**
 * How many extension dialogs may be open at once. A dialog blocks and a person dismisses it, so an
 * unbounded `ui.modal` loop would lock the UI. An addressable dialog counts against this too: the
 * person still dismisses it.
 *
 * @knipignore The budget test opens dialogs up to this cap and one past it.
 */
export const MAX_OPEN_MODALS = 3;

/** How many addressable dialogs one extension holds at one mount. It is a surface that stays open, so
 *  one per mount is what a run needs — a second readout is a second thing to impersonate the app with.
 *
 * @knipignore The live-dialog test opens one and asks for a second.
 */
export const MAX_LIVE_DIALOGS_PER_EXTENSION = 1;

/** Longest dialog heading. @knipignore The live-dialog test names one character longer. */
export const MAX_MODAL_TITLE = 120;
/** Longest dialog body. The body scrolls, so the bound is on what a frame may put on screen, not on
 *  what fits. @knipignore The live-dialog test names one character longer. */
export const MAX_MODAL_MESSAGE = 4000;
/** Longest button label — the column button's bound, restated at the definition it belongs to.
 * @knipignore The live-dialog test names one character longer. */
export const MAX_MODAL_BUTTON_LABEL = 40;
/** Longest button id and dialog id.
 * @knipignore The live-dialog test names one character longer. */
export const MAX_MODAL_ID = 64;
/** How many buttons one dialog's footer holds. @knipignore The live-dialog test fills it and adds one. */
export const MAX_MODAL_BUTTONS = 3;

/** Open overlays in open order; the last entry is the topmost. */
const openOverlays: HTMLDivElement[] = [];
let zCounter = 0;

interface AddressableDialog {
    titleEl: HTMLHeadingElement | null;
    bodyEl: HTMLDivElement;
    buttons: Map<string, HTMLButtonElement>;
    extensionName: string;
    /** `press` writes the attachment and resolves true; `dismiss` resolves false and reports a null
     *  button; `closed` is the extension's own call, reported to nobody. */
    finish: (kind: 'press' | 'dismiss' | 'closed', buttonId?: string) => void;
}

/** Addressable dialogs by `${extensionId}:${id}`, one entry per mount: two boards open at once each
 *  own their copy of the same dialog, and each is torn down with the mount that opened it. */
const addressable = new Map<string, Map<HTMLElement | null, AddressableDialog>>();

function dialogKey(extensionId: string, id: string): string {
    return `${extensionId}:${id}`;
}

function liveCount(extensionId: string, anchor: HTMLElement | null): number {
    let n = 0;
    for (const [key, byAnchor] of addressable) {
        if (key.startsWith(`${extensionId}:`) && byAnchor.has(anchor)) n++;
    }
    return n;
}

function checkText(value: unknown, max: number, what: string, who: string): string {
    const s = String(value ?? '');
    if (s.length > max) throw new Error(`${who}: ${what} is longer than ${max} characters`);
    return s;
}

/**
 * The button grammar, checked before any node is built. One home for both the open call and an
 * update's patch, so the two cannot drift apart on what a button is.
 */
export function parseButtons(value: unknown, who = 'ui.modal'): ModalButton[] {
    if (!Array.isArray(value)) throw new Error(`${who}: buttons must be an array of { id, label }`);
    if (value.length > MAX_MODAL_BUTTONS) {
        throw new Error(`${who}: a dialog holds at most ${MAX_MODAL_BUTTONS} buttons`);
    }
    const seen = new Set<string>();
    return value.map((raw: unknown) => {
        const b = (raw ?? {}) as Record<string, unknown>;
        const id = checkText(b.id, MAX_MODAL_ID, 'button.id', who);
        if (!id) throw new Error(`${who}: a button needs an id`);
        if (seen.has(id)) throw new Error(`${who}: button ${JSON.stringify(id)} is declared twice`);
        seen.add(id);
        const label = checkText(b.label, MAX_MODAL_BUTTON_LABEL, 'button.label', who);
        if (!label) throw new Error(`${who}: a button needs a label`);
        return { id, label };
    });
}

/** The accessible name the host gives a dialog button, the way a column button carries its owner: two
 *  extensions' buttons are otherwise indistinguishable, and a dialog's button wears the app's chrome. */
function buttonName(label: string, extensionName: string): string {
    return extensionName ? `${label} (${extensionName})` : label;
}

// CLOSE_MARK_PATH is the × that `frontend/src/lib/assets/icons/close.svg` carries. It is drawn on created
// elements rather than parsed from a string; `__tests__/modal.unit.ts` fails when the two stop matching.
const CLOSE_MARK_PATH = 'M4,4l8,8M12,4l-8,8';

/** The header's close button: `.close-btn` wearing the `app.close` name. It is host chrome, so no argument
 *  of `ui.modal` or of a repaint reaches it. */
function closeButton(onPress: () => void): HTMLButtonElement {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'close-btn';
    // The title is optional, so the × carries its own push to the right.
    btn.style.cssText = 'margin-left:auto;';
    const name = t('app.close');
    btn.setAttribute('aria-label', name);
    btn.title = name;

    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('viewBox', '0 0 16 16');
    svg.setAttribute('width', '16');
    svg.setAttribute('height', '16');
    svg.setAttribute('fill', 'none');
    svg.setAttribute('stroke', 'currentColor');
    svg.setAttribute('stroke-width', '1.5');
    svg.setAttribute('stroke-linecap', 'round');
    svg.setAttribute('aria-hidden', 'true');
    const mark = document.createElementNS('http://www.w3.org/2000/svg', 'path');
    mark.setAttribute('d', CLOSE_MARK_PATH);
    svg.appendChild(mark);

    btn.appendChild(svg);
    btn.addEventListener('click', onPress);
    return btn;
}

export function showExtensionModal(opts: ExtensionModalOptions): Promise<boolean> {
    if (openOverlays.length >= MAX_OPEN_MODALS) {
        return Promise.reject(
            new Error(`too many open extension dialogs (max ${MAX_OPEN_MODALS})`)
        );
    }
    const message = checkText(opts.message, MAX_MODAL_MESSAGE, 'message', 'ui.modal');
    const title = checkText(opts.title ?? '', MAX_MODAL_TITLE, 'title', 'ui.modal');
    const extensionName = String(opts.extensionName || '');
    const id = opts.id === undefined ? '' : checkText(opts.id, MAX_MODAL_ID, 'id', 'ui.modal');
    const extensionId = String(opts.extensionId ?? '');
    const anchor = opts.anchor ?? null;
    const confirmLabel = String(
        opts.confirmLabel || (opts.attachment ? t('host.save') : t('host.ok')));

    // A save is one-shot by construction: the bytes are fixed at open, so the button the person presses
    // is the button they agreed to. A dialog that repaints may not carry them — the label a button
    // wears at press time is what was agreed to, and a repaint can change the label.
    if (opts.attachment && (id || opts.buttons)) {
        throw new Error('ui.modal: a save dialog is not addressable');
    }
    if (id && !opts.buttons) {
        throw new Error('ui.modal: an addressable dialog names its own buttons');
    }
    if (id && !extensionId) {
        throw new Error('ui.modal: an addressable dialog needs the extension that owns it');
    }
    if (id) {
        if (addressable.get(dialogKey(extensionId, id))?.has(anchor)) {
            throw new Error(`ui.modal: dialog ${JSON.stringify(id)} is already open`);
        }
        if (liveCount(extensionId, anchor) >= MAX_LIVE_DIALOGS_PER_EXTENSION) {
            throw new Error(`ui.modal: ${extensionId} already holds an open dialog at this mount`);
        }
    }

    // The stacked-dialog tier, plus one per open dialog, so a nested `ui.modal` paints over
    // its parent.
    const z = Z.modalStacked + ++zCounter;
    const prevFocus = document.activeElement as HTMLElement | null;

    // ── overlay ────────────────────────────────────────────────
    const overlay = document.createElement('div');
    overlay.setAttribute('data-ext-modal', '');
    overlay.setAttribute('role', 'presentation');
    overlay.style.cssText =
        `position:fixed;inset:0;z-index:${z};background:rgba(0,0,0,0.6);` +
        'display:flex;align-items:center;justify-content:center;';

    // ── dialog ─────────────────────────────────────────────────
    const titleId = title ? `ext-modal-title-${z}` : undefined;
    const dialog = document.createElement('div');
    dialog.setAttribute('role', 'dialog');
    dialog.setAttribute('aria-modal', 'true');
    if (titleId) dialog.setAttribute('aria-labelledby', titleId);
    dialog.style.cssText =
        'background:var(--color-surface-1);border:1px solid var(--color-border);' +
        'border-radius:var(--radius-lg,8px);width:min(480px,90vw);max-height:90vh;' +
        'display:flex;flex-direction:column;overflow:hidden;';

    // The header is the host's, on every dialog: the title when there is one, and the close button.
    // `titleEl` stays null without a title, so a repaint cannot write into a node that was never built.
    const header = document.createElement('div');
    header.style.cssText =
        'display:flex;align-items:center;' +
        'padding:16px 20px;border-bottom:1px solid var(--color-border);flex-shrink:0;';
    let titleEl: HTMLHeadingElement | null = null;
    if (title) {
        const h2 = document.createElement('h2');
        h2.dataset.extModalTitle = '';
        if (titleId) h2.id = titleId;
        h2.textContent = title;
        h2.style.cssText = 'margin:0;font-size:1rem;font-weight:600;color:var(--color-text-primary);';
        header.appendChild(h2);
        titleEl = h2;
    }
    header.appendChild(closeButton(() => finish('dismiss')));
    dialog.appendChild(header);

    const body = document.createElement('div');
    body.dataset.extModalBody = '';
    body.style.cssText =
        'padding:16px 20px;overflow-y:auto;flex:1;font-size:0.875rem;line-height:1.5;' +
        'color:var(--color-text-primary);white-space:pre-wrap;word-break:break-word;';
    body.textContent = message;
    dialog.appendChild(body);

    // ── footer (attribution + buttons) ─────────────────────────
    const footer = document.createElement('div');
    footer.dataset.extModalFooter = '';
    footer.style.cssText =
        'display:flex;align-items:center;justify-content:space-between;gap:8px;' +
        'padding:12px 20px;border-top:1px solid var(--color-border);flex-shrink:0;';
    if (extensionName) {
        const by = document.createElement('span');
        by.textContent = t('host.shownBy', { name: extensionName });
        by.style.cssText = 'font-size:0.75rem;color:var(--color-text-tertiary);';
        footer.appendChild(by);
    }

    // The declared set, or the one confirm of a dialog that declares none. The last button is the
    // primary, and is the one focus lands on — which for a single confirm is the old behaviour.
    const declared = opts.buttons ?? null;
    const entries = declared
        ? declared.map((b, i) => ({ id: b.id, label: b.label, primary: i === declared.length - 1 }))
        : [{ id: '', label: confirmLabel, primary: true }];
    const buttonEls = new Map<string, HTMLButtonElement>();
    let primary: HTMLButtonElement | null = null;
    for (const entry of entries) {
        const btn = document.createElement('button');
        btn.type = 'button';
        if (entry.id) btn.dataset.extModalBtn = entry.id;
        btn.textContent = entry.label;
        const name = buttonName(entry.label, extensionName);
        btn.setAttribute('aria-label', name);
        btn.title = name;
        btn.style.cssText = entry.primary
            ? 'background:var(--color-accent-dark);color:white;border:none;' +
              'border-radius:var(--radius-md,6px);padding:8px 16px;font-size:0.875rem;' +
              'font-weight:500;font-family:inherit;cursor:pointer;'
            : 'background:var(--color-surface-3);color:var(--color-text-primary);' +
              'border:1px solid var(--color-border);' +
              'border-radius:var(--radius-md,6px);padding:8px 16px;font-size:0.875rem;' +
              'font-family:inherit;cursor:pointer;';
        footer.appendChild(btn);
        if (entry.id) buttonEls.set(entry.id, btn);
        if (entry.primary) primary = btn;
        btn.addEventListener('click', () => finish('press', entry.id || undefined));
    }
    dialog.appendChild(footer);

    overlay.appendChild(dialog);

    // ── lifecycle ──────────────────────────────────────────────
    let resolve: (confirmed: boolean) => void = () => {};
    const promise = new Promise<boolean>((r) => { resolve = r; });
    let closed = false;
    const key = id ? dialogKey(extensionId, id) : '';
    const finish = (kind: 'press' | 'dismiss' | 'closed', buttonId?: string) => {
        if (closed) return;
        closed = true;
        openOverlays.splice(openOverlays.indexOf(overlay), 1);
        if (key) {
            const byAnchor = addressable.get(key);
            byAnchor?.delete(anchor);
            if (byAnchor?.size === 0) addressable.delete(key);
        }
        document.removeEventListener('keydown', onKeydown);
        overlay.remove();
        if (prevFocus && document.contains(prevFocus)) prevFocus.focus();
        if (kind === 'press') {
            // The only write path: Escape and an overlay click close without saving.
            if (opts.attachment) saveAttachment(opts.attachment);
            resolve(true);
        } else {
            resolve(false);
        }
        // A close the extension asked for is not news to it.
        if (id && kind !== 'closed') opts.onOutcome?.({ buttonId: buttonId ?? null });
    };
    const onKeydown = (e: KeyboardEvent) => {
        // Escape acts on the topmost modal only: stacked dialogs close inside-out.
        if (e.key === 'Escape' && openOverlays[openOverlays.length - 1] === overlay) {
            e.stopPropagation();
            finish('dismiss');
        }
    };
    const onOverlayClick = (e: MouseEvent) => {
        if (e.target === overlay && openOverlays[openOverlays.length - 1] === overlay) finish('dismiss');
    };

    overlay.addEventListener('click', onOverlayClick);
    document.addEventListener('keydown', onKeydown);

    document.body.appendChild(overlay);
    openOverlays.push(overlay);
    if (id) {
        const byAnchor = addressable.get(key) ?? new Map();
        byAnchor.set(anchor, { titleEl, bodyEl: body, buttons: buttonEls, extensionName, finish });
        addressable.set(key, byAnchor);
    }
    primary?.focus();

    return promise;
}

/**
 * Repaint a dialog the extension opened. Every write is `textContent` into a node the dialog already
 * has, so the sanitizer is never reached and the person's focus and scroll position survive; the
 * button set is fixed at open, so a patch naming an id the dialog does not have is refused rather than
 * quietly ignored.
 */
export function updateExtensionModal(
    extensionId: string,
    anchor: HTMLElement | null,
    id: string,
    patch: ExtensionModalPatch,
): void {
    if (!id) throw new Error('ui.modalUpdate: id is required');
    const dialog = addressable.get(dialogKey(extensionId, id))?.get(anchor ?? null);
    if (!dialog) throw new Error(`ui.modalUpdate: dialog ${JSON.stringify(id)} is closed`);
    const who = 'ui.modalUpdate';
    if (patch.title !== undefined) {
        if (!dialog.titleEl) {
            throw new Error(`ui.modalUpdate: dialog ${JSON.stringify(id)} has no title to update`);
        }
        dialog.titleEl.textContent = checkText(patch.title, MAX_MODAL_TITLE, 'title', who);
    }
    if (patch.message !== undefined) {
        dialog.bodyEl.textContent = checkText(patch.message, MAX_MODAL_MESSAGE, 'message', who);
    }
    if (patch.buttons !== undefined) {
        for (const b of parseButtons(patch.buttons, who)) {
            const el = dialog.buttons.get(b.id);
            if (!el) {
                throw new Error(
                    `ui.modalUpdate: dialog ${JSON.stringify(id)} has no button ${JSON.stringify(b.id)}`);
            }
            el.textContent = b.label;
            const name = buttonName(b.label, dialog.extensionName);
            el.setAttribute('aria-label', name);
            el.title = name;
        }
    }
}

/** Taking a dialog away. An id that is not open is a no-op, so an extension that lost a race with the
 *  person's Escape can finish its run without checking first. */
export function closeExtensionModal(
    extensionId: string,
    anchor: HTMLElement | null,
    id: string,
): void {
    if (!id) return;
    addressable.get(dialogKey(extensionId, id))?.get(anchor ?? null)?.finish('closed');
}

/**
 * Close every addressable dialog an extension opened. The host calls this when the extension's channel
 * is destroyed, so a dialog never outlives the frame that can answer its buttons — the rule
 * `cleanupColumnButtons` already holds for a button in a column header.
 */
export function closeExtensionModals(extensionId: string, anchor?: HTMLElement | null): void {
    const prefix = `${extensionId}:`;
    for (const [key, byAnchor] of addressable) {
        if (!key.startsWith(prefix)) continue;
        if (anchor) {
            byAnchor.get(anchor)?.finish('closed');
            byAnchor.delete(anchor);
            if (byAnchor.size === 0) addressable.delete(key);
        } else {
            for (const dialog of byAnchor.values()) dialog.finish('closed');
            addressable.delete(key);
        }
    }
}
