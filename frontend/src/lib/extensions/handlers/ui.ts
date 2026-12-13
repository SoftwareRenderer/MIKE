/**
 * `ui.*` — host-rendered loading and error indicators, host-rendered dialogs, plus iframe sizing. The
 * iframe is invisible (height 0) by default; an extension uses these to show a status or reveal custom
 * content.
 *
 * A dialog is addressable when the frame gives it an `id`: `ui.modalUpdate` rewrites its text while the
 * extension's own work is still running, `ui.modalClose` takes it away, and `ui.modalButtonClick` is how
 * a press or a dismissal reaches the frame — so a long run never awaits the call that opened the dialog.
 * `channel.ts` grants the three with `ui.modal`, because addressing a dialog you opened is intrinsic to
 * opening it; the frame declares one permission for the whole surface.
 */
import type { CapabilityDef, HostContext } from '../types';
import {
    showExtensionModal,
    updateExtensionModal,
    closeExtensionModal,
    parseButtons,
    type ExtensionModalPatch,
    type ModalButton,
} from '../modal';

export const CAP_UI_STATUS = 'ui.status';
export const CAP_UI_SET_SIZE = 'ui.setSize';
export const CAP_UI_MODAL = 'ui.modal';
export const CAP_UI_MODAL_UPDATE = 'ui.modalUpdate';
export const CAP_UI_MODAL_CLOSE = 'ui.modalClose';
export const CAP_UI_MODAL_BUTTON_CLICK = 'ui.modalButtonClick';

/** The frame's button list, checked by the shell's one grammar and refused before any node is built. */
function buttonsOf(value: unknown): ModalButton[] | undefined {
    return value === undefined || value === null ? undefined : parseButtons(value);
}

export const uiCapabilities: Record<string, CapabilityDef> = {
    [CAP_UI_STATUS]: {
        kind: 'call',
        argsSchema: { state: 'string' },
        handler: (ctx: HostContext, args: { state: string, message?: string }) => {
            switch (args.state) {
                case 'loading': ctx.ui.setLoading(args.message || ''); break;
                case 'error': ctx.ui.setError(args.message || ''); break;
                case 'hidden': ctx.ui.hide(); break;
                default: throw new Error(`unknown ui.status state: ${args.state}`);
            }
        },
    },
    [CAP_UI_MODAL]: {
        kind: 'call',
        argsSchema: { message: 'string' },
        // Resolves when the person dismisses the modal, so `extHost.modal()` is an
        // "await the acknowledgement" primitive. A run that must keep working does not await it: the
        // outcome it needs arrives as `ui.modalButtonClick`.
        handler: (ctx: HostContext, args: {
            message: string,
            title?: string,
            confirmLabel?: string,
            id?: string,
            buttons?: unknown,
        }) => showExtensionModal({
            title: args.title,
            message: args.message,
            confirmLabel: args.confirmLabel,
            extensionName: ctx.extensionName,
            extensionId: ctx.extensionId,
            anchor: ctx.anchor,
            id: typeof args.id === 'string' ? args.id : undefined,
            buttons: buttonsOf(args.buttons),
            onOutcome: (outcome) => ctx.sendEvent(CAP_UI_MODAL_BUTTON_CLICK, { id: args.id, ...outcome }),
        }),
    },
    [CAP_UI_MODAL_UPDATE]: {
        kind: 'call',
        // Only `id` is required: which text to rewrite is the caller's choice, and a patch that names
        // none is a call that could do nothing.
        argsSchema: { id: 'string' },
        handler: (ctx: HostContext, args: {
            id: string,
            title?: string,
            message?: string,
            buttons?: unknown,
        }) => {
            if (args.title === undefined && args.message === undefined && args.buttons === undefined) {
                throw new Error('ui.modalUpdate: nothing to update — pass title, message or buttons');
            }
            const patch: ExtensionModalPatch = {
                ...(args.title !== undefined ? { title: args.title } : {}),
                ...(args.message !== undefined ? { message: args.message } : {}),
                ...(args.buttons !== undefined ? { buttons: args.buttons } : {}),
            };
            updateExtensionModal(ctx.extensionId, ctx.anchor, args.id, patch);
        },
    },
    [CAP_UI_MODAL_CLOSE]: {
        kind: 'call',
        argsSchema: { id: 'string' },
        handler: (ctx: HostContext, args: { id: string }) =>
            closeExtensionModal(ctx.extensionId, ctx.anchor, args.id),
    },
    [CAP_UI_MODAL_BUTTON_CLICK]: { kind: 'event' },
    [CAP_UI_SET_SIZE]: {
        kind: 'call',
        argsSchema: { height: 'number' },
        handler: (ctx: HostContext, args: { height: number }) => ctx.ui.setSize(args.height),
    },
};
