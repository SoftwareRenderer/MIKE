/**
 * `dialog.save` — the only path by which bytes an extension computed reach this machine.
 *
 * Two things are contracted: a request is refused before anything is built, and nothing is written
 * until the person presses the dialog's button.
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

describe('dialog.save', () => {
    it('writes nothing until the person presses Save', async () => {
        const opened = save(good);
        await flush();
        expect(dialogs()).toHaveLength(1);
        expect(blobs).toHaveLength(0);
        expect(savedNames).toEqual([]);
        // The dialog says who is asking, and its button says what it does.
        expect(document.body.textContent).toContain('ChatExport');
        expect(document.querySelector('[data-ext-modal] button')?.textContent).toBe(t('host.save'));

        (document.querySelector('[data-ext-modal] button') as HTMLButtonElement).click();
        await expect(opened).resolves.toEqual({ saved: true, bytes: 7 });
        expect(blobs).toHaveLength(1);
        expect(savedNames).toEqual(['chat.md']);
    });

    it('writes nothing when the person closes the dialog instead', async () => {
        const opened = save(good);
        await flush();
        (dialogs()[0] as HTMLElement).click();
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
        await expect(save({ ...good, text: '' })).rejects.toThrow(/text is empty/);
        await expect(save({ ...good, text: 'x'.repeat(MAX_DIALOG_FILE_BYTES + 1) }))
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
