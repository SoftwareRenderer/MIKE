/**
 * Handlers for the `dialog` capability — the extension's work shown to the person before any of it
 * lands. `showExtensionModal()` owns the save path and the reason it is the only one.
 */
import type { CapabilityDef, HostContext } from '../types';
import { showExtensionModal } from '../modal';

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
    args: { message: string; filename: string; text: string; title?: string; mime?: string },
): Promise<{ saved: boolean; bytes: number }> {
    const text = String(args.text ?? '');
    // Measured on the bytes, before the dialog opens.
    const bytes = new TextEncoder().encode(text).length;
    if (bytes === 0) throw new Error('dialog.save: text is empty');
    if (bytes > MAX_DIALOG_FILE_BYTES) {
        throw new Error(`dialog.save: ${bytes} bytes is over the ${MAX_DIALOG_FILE_BYTES}-byte limit`);
    }
    const filename = safeFilename(args.filename);

    const confirmed = await showExtensionModal({
        title: typeof args.title === 'string' ? args.title : undefined,
        message: String(args.message ?? ''),
        extensionName: ctx.extensionName,
        attachment: {
            filename,
            text,
            mime: typeof args.mime === 'string' ? args.mime : undefined,
        },
    });
    return { saved: confirmed, bytes };
}

export const dialogCapabilities: Record<string, CapabilityDef> = {
    [CAP_DIALOG_SAVE]: {
        kind: 'call',
        // `title` and `mime` stay out of the schema: every key listed there is required
        // (`validateArgs()` in channel.ts).
        argsSchema: { message: 'string', filename: 'string', text: 'string' },
        handler: saveDialog,
    },
};
