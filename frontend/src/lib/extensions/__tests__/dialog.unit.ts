/**
 * `dialog.save` — the only path by which bytes an extension computed reach this machine.
 *
 * Two things are contracted: a request is refused before anything is built, and nothing is written
 * until the person presses the dialog's button. The body is text or bytes, never both.
 */
import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { SUPPORTED_CAPABILITIES, CAP_DIALOG_SAVE } from '../capabilities';
import { MAX_OPEN_MODALS } from '../modal';
import { MAX_DIALOG_FILE_BYTES, MAX_DIALOG_FILENAME } from '../handlers/dialog';
import type { HostContext } from '../types';
import { t } from '$lib/i18n';

const ctx = {
    extensionId: 'ext-1',
    extensionName: 'ChatExport',
    point: 'projectBoard',
    config: {},
    context: { component: 'Board', projectId: 'p1' },
    anchor: null,
    sendEvent: () => {},
    ui: {},
} as unknown as HostContext;

function save(args: Record<string, unknown>): Promise<{ saved: boolean; bytes: number }> {
    const def = SUPPORTED_CAPABILITIES[CAP_DIALOG_SAVE];
    if (!def?.handler) throw new Error('dialog.save left the catalog');
    return def.handler(ctx, args as any) as Promise<{ saved: boolean; bytes: number }>;
}

const dialogs = () => Array.from(document.querySelectorAll('[data-ext-modal]'));
// The footer holds the extension's buttons; the header's × is the host's.
const answerButton = () =>
    document.querySelector('[data-ext-modal-footer] button') as HTMLButtonElement | null;
const flush = () => new Promise((r) => setTimeout(r, 0));

let blobs: Blob[];
let savedNames: (string | null)[];
const createObjectURL = URL.createObjectURL;
const revokeObjectURL = URL.revokeObjectURL;

beforeEach(() => {
    document.body.innerHTML = '';
    blobs = [];
    savedNames = [];
    URL.createObjectURL = (b: Blob) => { blobs.push(b); return 'blob:fake'; };
    URL.revokeObjectURL = () => {};
    HTMLAnchorElement.prototype.click = function (this: HTMLAnchorElement) {
        savedNames.push(this.getAttribute('download'));
    };
});

afterEach(async () => {
    // Close through the overlay, so the cleanup itself never saves a file.
    for (const overlay of dialogs()) (overlay as HTMLElement).click();
    await flush();
    URL.createObjectURL = createObjectURL;
    URL.revokeObjectURL = revokeObjectURL;
});

const good = { title: 'Export', message: '12 tasks', filename: 'chat.md', text: '# Chat\n' };

/** Gzip's opening bytes plus a byte above `0x80` and a NUL: what a UTF-8 round trip rewrites. */
const GZIP_HEAD = new Uint8Array([0x1f, 0x8b, 0x08, 0x00, 0x03, 0xff, 0x80, 0x7f]);

/** The same offer with an archive for a body. */
const archive = { title: 'Export', message: '12 tasks', filename: 'chat.tar.gz' };

/** The bytes of the blob the host built, read back. */
async function savedBytes(index = 0): Promise<number[]> {
    return Array.from(new Uint8Array(await blobs[index].arrayBuffer()));
}

describe('dialog.save', () => {
    it('writes nothing until the person presses Save', async () => {
        const opened = save(good);
        await flush();
        expect(dialogs()).toHaveLength(1);
        expect(blobs).toHaveLength(0);
        expect(savedNames).toEqual([]);
        // The dialog says who is asking, and its button says what it does.
        expect(document.body.textContent).toContain('ChatExport');
        expect(answerButton()!.textContent).toBe(t('host.save'));

        answerButton()!.click();
        await expect(opened).resolves.toEqual({ saved: true, bytes: 7 });
        expect(blobs).toHaveLength(1);
        expect(savedNames).toEqual(['chat.md']);
        expect(blobs[0].type).toBe('text/plain');
    });

    it('writes nothing when the person closes the dialog instead', async () => {
        const opened = save(good);
        await flush();
        (dialogs()[0] as HTMLElement).click();
        await expect(opened).resolves.toEqual({ saved: false, bytes: 7 });
        expect(blobs).toHaveLength(0);
        expect(savedNames).toEqual([]);
    });

    it('writes nothing when the person presses the close button instead', async () => {
        const opened = save(good);
        await flush();
        (dialogs()[0].querySelector('.close-btn') as HTMLButtonElement).click();
        await expect(opened).resolves.toEqual({ saved: false, bytes: 7 });
        expect(blobs).toHaveLength(0);
        expect(savedNames).toEqual([]);
    });

    it('refuses a name carrying a path, and opens no dialog', async () => {
        await expect(save({ ...good, filename: '../../etc/passwd' })).rejects.toThrow(/must not contain a path/);
        await expect(save({ ...good, filename: 'notes\\chat.md' })).rejects.toThrow(/must not contain a path/);
        expect(dialogs()).toHaveLength(0);
    });

    it('refuses a hidden name and an over-long one', async () => {
        await expect(save({ ...good, filename: '.chat.md' })).rejects.toThrow(/must not start with a dot/);
        await expect(save({ ...good, filename: `${'x'.repeat(MAX_DIALOG_FILENAME + 1)}.md` }))
            .rejects.toThrow(/longer than/);
        expect(dialogs()).toHaveLength(0);
    });

    it('refuses a name with control characters in it', async () => {
        await expect(save({ ...good, filename: 'chat\n.md' })).rejects.toThrow(/control characters/);
        await expect(save({ ...good, filename: 'chat\t.md' })).rejects.toThrow(/control characters/);
        expect(dialogs()).toHaveLength(0);
    });

    it('refuses an empty body and an over-large one before building either', async () => {
        await expect(save({ ...good, text: '' })).rejects.toThrow(/the attachment is empty/);
        await expect(save({ ...good, text: 'x'.repeat(MAX_DIALOG_FILE_BYTES + 1) }))
            .rejects.toThrow(/over the/);
        expect(blobs).toHaveLength(0);
        expect(dialogs()).toHaveLength(0);
    });

    it('writes the bytes it was given, unchanged', async () => {
        const opened = save({ ...archive, bytes: GZIP_HEAD });
        await flush();
        answerButton()!.click();
        await expect(opened).resolves.toEqual({ saved: true, bytes: GZIP_HEAD.length });
        expect(savedNames).toEqual(['chat.tar.gz']);
        expect(await savedBytes()).toEqual(Array.from(GZIP_HEAD));
        expect(blobs[0].type).toBe('application/octet-stream');
    });

    it('uses the mime the extension named for its archive', async () => {
        const opened = save({ ...archive, bytes: GZIP_HEAD, mime: 'application/gzip' });
        await flush();
        answerButton()!.click();
        await expect(opened).resolves.toEqual({ saved: true, bytes: GZIP_HEAD.length });
        expect(blobs[0].type).toBe('application/gzip');
    });

    it('takes an ArrayBuffer and a view into one, and writes only the view', async () => {
        const buffer = GZIP_HEAD.buffer;
        const opened = [
            save({ ...archive, filename: 'a.gz', bytes: buffer.slice(0) }),
            save({ ...archive, filename: 'b.gz', bytes: new Uint8Array(buffer, 2, 3) }),
        ];
        await flush();
        for (const btn of document.querySelectorAll<HTMLButtonElement>('[data-ext-modal-footer] button')) {
            btn.click();
        }
        await Promise.all(opened);
        expect(await savedBytes(0)).toEqual(Array.from(GZIP_HEAD));
        expect(await savedBytes(1)).toEqual(Array.from(GZIP_HEAD.subarray(2, 5)));
    });

    it('refuses bytes the host does not own outright, and opens no dialog', async () => {
        // A plain array lets `256` land as `0`, a `Blob` needs an await to read, and a shared buffer lets
        // the frame rewrite the bytes after the bound was measured.
        const refused: unknown[] = [
            [0x1f, 0x8b, 256],
            new Blob([GZIP_HEAD]),
            new Uint8Array(new SharedArrayBuffer(8)),
        ];
        for (const bytes of refused) {
            await expect(save({ ...archive, bytes }))
                .rejects.toThrow(/ArrayBuffer, a typed array or a DataView/);
        }
        expect(dialogs()).toHaveLength(0);
        expect(blobs).toHaveLength(0);
    });

    it('refuses a call that names two bodies or names none', async () => {
        await expect(save({ ...good, bytes: GZIP_HEAD })).rejects.toThrow(/not both/);
        await expect(save({ ...good, text: undefined, bytes: undefined }))
            .rejects.toThrow(/takes either text or bytes/);
        expect(dialogs()).toHaveLength(0);
        expect(blobs).toHaveLength(0);
    });

    it('refuses empty bytes and bytes past the cap before building either', async () => {
        await expect(save({ ...archive, bytes: new Uint8Array(0) })).rejects.toThrow(/the attachment is empty/);
        await expect(save({ ...archive, bytes: new Uint8Array(MAX_DIALOG_FILE_BYTES + 1) }))
            .rejects.toThrow(/over the/);
        expect(blobs).toHaveLength(0);
        expect(dialogs()).toHaveLength(0);
    });

    it('counts a save dialog against the budget that keeps the app usable', async () => {
        Array.from({ length: MAX_OPEN_MODALS }, (_, i) => save({ ...good, message: `m${i}` }));
        await flush();
        expect(dialogs()).toHaveLength(MAX_OPEN_MODALS);
        await expect(save({ ...good, message: 'one too many' })).rejects.toThrow(/too many open extension dialogs/);
        expect(dialogs()).toHaveLength(MAX_OPEN_MODALS);
    });
});
