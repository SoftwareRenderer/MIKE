/**
 * Handlers for the `dialog` capability — the extension's work shown to the person before any of it
 * lands. `showExtensionModal()` owns the save path and the reason it is the only one.
 */
import type { CapabilityDef, HostContext } from '../types';
import { showExtensionModal, type AttachmentBody } from '../modal';

export const CAP_DIALOG_SAVE = 'dialog.save';

/**
 * Bytes one dialog may write. The bound is on what the frame posts, applied before any blob exists.
 *
 * @knipignore The size test writes one byte past it.
 */
export const MAX_DIALOG_FILE_BYTES = 256 * 1024 * 1024;

/** Longest name the host will put on a file.
 *
 * @knipignore The filename test names one character longer than this.
 */
export const MAX_DIALOG_FILENAME = 120;

function refuseSize(count: number): void {
    if (count === 0) throw new Error('dialog.save: the attachment is empty');
    if (count > MAX_DIALOG_FILE_BYTES) {
        throw new Error(`dialog.save: ${count} bytes is over the ${MAX_DIALOG_FILE_BYTES}-byte limit`);
    }
}

/**
 * byteBody takes the posted body as bytes. It accepts only a buffer the host owns outright: a plain array
 * would let `256` land as `0`, a `SharedArrayBuffer` would let the frame rewrite the bytes after the bound
 * was measured, and a `Blob` would put an await between the bound and the dialog — the frame converts with
 * `new Uint8Array(await blob.arrayBuffer())`.
 */
function byteBody(value: unknown): Uint8Array<ArrayBuffer> {
    const view =
        value instanceof ArrayBuffer ? new Uint8Array(value)
        : ArrayBuffer.isView(value) && value.buffer instanceof ArrayBuffer
            ? new Uint8Array(value.buffer, value.byteOffset, value.byteLength)
            : null;
    if (!view) {
        throw new Error('dialog.save: bytes must be an ArrayBuffer, a typed array or a DataView');
    }
    refuseSize(view.byteLength);
    return view;
}

/** bodyOf picks the one body a call carries. A call with both is refused, not resolved: the host cannot
 *  tell mangled bytes from intended text. */
function bodyOf(args: { text?: unknown; bytes?: unknown }): {
    body: AttachmentBody;
    count: number;
} {
    const hasBytes = args.bytes !== undefined && args.bytes !== null;
    const hasText = args.text !== undefined && args.text !== null;
    if (hasBytes && hasText) throw new Error('dialog.save: takes either text or bytes, not both');
    if (hasBytes) {
        const bytes = byteBody(args.bytes);
        return { body: { bytes }, count: bytes.byteLength };
    }
    if (!hasText) throw new Error('dialog.save: takes either text or bytes');
    const text = String(args.text);
    const count = new TextEncoder().encode(text).length;
    refuseSize(count);
    return { body: { text }, count };
}

/** A basename or nothing: the person chooses where a download lands, so a name carrying a path is
 *  refused. */
function safeFilename(name: unknown): string {
    const filename = String(name ?? '');
    if (!filename) throw new Error('dialog.save: filename is required');
    if (filename.length > MAX_DIALOG_FILENAME) {
        throw new Error(`dialog.save: filename is longer than ${MAX_DIALOG_FILENAME} characters`);
    }
    if (/[/\\]/.test(filename)) throw new Error('dialog.save: filename must not contain a path');
    if (filename.startsWith('.')) throw new Error('dialog.save: filename must not start with a dot');
    if (/[\u0000-\u001f\u007f]/.test(filename)) throw new Error('dialog.save: filename holds control characters');
    return filename;
}

async function saveDialog(
    ctx: HostContext,
    args: {
        message: string;
        filename: string;
        text?: string;
        bytes?: unknown;
        title?: string;
        mime?: string;
    },
): Promise<{ saved: boolean; bytes: number }> {
    const { body, count } = bodyOf(args);
    const filename = safeFilename(args.filename);

    const confirmed = await showExtensionModal({
        title: typeof args.title === 'string' ? args.title : undefined,
        message: String(args.message ?? ''),
        extensionName: ctx.extensionName,
        attachment: {
            filename,
            ...body,
            mime: typeof args.mime === 'string' ? args.mime : undefined,
        },
    });
    return { saved: confirmed, bytes: count };
}

export const dialogCapabilities: Record<string, CapabilityDef> = {
    [CAP_DIALOG_SAVE]: {
        kind: 'call',
        // `title`, `mime` and the body stay out: every key listed there is required
        // (`validateArgs()` in channel.ts), and no schema type names a byte array.
        argsSchema: { message: 'string', filename: 'string' },
        handler: saveDialog,
    },
};
