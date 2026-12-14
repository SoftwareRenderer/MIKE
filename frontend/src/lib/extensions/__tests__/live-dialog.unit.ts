/**
 * A dialog the extension keeps.
 *
 * The frame contributes strings; the host owns the dialog, its buttons and its attribution. What is
 * asserted here is what no other lane can see: the repaint lands in the nodes the dialog already has, a
 * press from the person reaches the frame while the run is still going, the name the person reads as the
 * speaker is the host's copy and no update reaches it, and a dialog never outlives the frame that can
 * answer its buttons.
 */
import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { ExtensionHostChannel } from '../channel';
import {
    CAP_UI_MODAL,
    CAP_UI_MODAL_UPDATE,
    CAP_UI_MODAL_CLOSE,
    CAP_UI_MODAL_BUTTON_CLICK,
} from '../capabilities';
import {
    showExtensionModal,
    closeExtensionModals,
    MAX_MODAL_MESSAGE,
    MAX_MODAL_TITLE,
    MAX_MODAL_BUTTON_LABEL,
    MAX_MODAL_ID,
    MAX_MODAL_BUTTONS,
    MAX_LIVE_DIALOGS_PER_EXTENSION,
} from '../modal';
import type { HostRequest } from '../types';
import { t } from '$lib/i18n';

const TEST_TOKEN = 'test-channel-token-0123456789abcdef';

/** The run the export extension would drive: a readout the host paints and a control that answers back. */
const EXPORT = {
    id: 'export',
    title: 'Done transcripts',
    message: '0 of 200 transcripts read',
    buttons: [{ id: 'halt', label: 'Halt the run' }],
};

let counter = 0;

const overlays = () => Array.from(document.querySelectorAll('[data-ext-modal]'));
const bodyEl = () => document.querySelector('[data-ext-modal-body]');
const titleEl = () => document.querySelector('[data-ext-modal-title]');
/** Host chrome: no argument of `ui.modal` or of a repaint reaches it. */
const closeBtn = () => document.querySelector('[data-ext-modal] .close-btn') as HTMLButtonElement | null;
const button = (id: string) =>
    document.querySelector(`[data-ext-modal-btn="${id}"]`) as HTMLButtonElement | null;

function send(contentWindow: any, msg: HostRequest) {
    window.dispatchEvent(new MessageEvent('message', {
        data: msg, source: contentWindow as any, origin: 'null',
    }));
}

function makeChannel(
    extensionName = 'ChatExport',
    granted: string[] = [CAP_UI_MODAL],
    extensionId = 'ext-a',
) {
    const messages: any[] = [];
    const contentWindow = { postMessage: (msg: any) => { messages.push(msg); } };
    const iframe: any = { contentWindow, style: {}, remove: () => {} };
    const anchor = document.createElement('div');
    document.body.appendChild(anchor);
    const channel = new ExtensionHostChannel({
        extensionId,
        extensionName,
        point: 'projectBoard' as any,
        granted,
        config: {},
        context: { component: 'Board', projectId: 'p1' },
        anchor,
        iframe,
        channelToken: TEST_TOKEN,
    });
    channel.notifyFrameLoad();
    send(contentWindow, { type: 'exthello', token: TEST_TOKEN } as any);
    messages.length = 0;
    return { channel, contentWindow, messages, anchor };
}

function call(contentWindow: any, cap: string, args: Record<string, unknown>): string {
    const id = `req-${counter++}`;
    send(contentWindow, { type: 'call', id, cap, args } as HostRequest);
    return id;
}

const flush = () => new Promise((r) => setTimeout(r, 0));
const responseOf = (messages: any[], id: string) =>
    messages.find((m) => m.type === 'response' && m.id === id);
const pressesOf = (messages: any[]) =>
    messages.filter((m) => m.type === 'event' && m.cap === CAP_UI_MODAL_BUTTON_CLICK).map((m) => m.data);

describe('a dialog the extension keeps', () => {
    beforeEach(() => {
        document.body.innerHTML = '';
    });

    afterEach(() => {
        // Close, not merely remove: the module-level bookkeeping has to be back to zero, or the
        // next test meets a dialog that is no longer on screen and no longer openable room.
        closeExtensionModals('ext-a');
        closeExtensionModals('ext-b');
        let guard = 0;
        while (overlays().length > 0 && guard++ < 20) {
            const top = overlays()[overlays().length - 1];
            const btn = top.querySelector('button') as HTMLButtonElement | null;
            if (btn) btn.click();
            else document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
        }
        document.body.innerHTML = '';
    });

    it('repaints the readout into the nodes the dialog already has', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const openId = call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        expect(overlays()).toHaveLength(1);
        expect(bodyEl()!.textContent).toContain('0 of 200 transcripts read');
        // The run is in flight: the call that opened the dialog has not been answered, and the
        // extension is not waiting on it.
        expect(responseOf(messages, openId)).toBeUndefined();

        const body = bodyEl();
        const heading = titleEl();
        const updId = call(contentWindow, CAP_UI_MODAL_UPDATE,
            { id: 'export', message: '94 of 200 transcripts read' });
        await flush();

        expect(responseOf(messages, updId)!.ok).toBe(true);
        expect(overlays()).toHaveLength(1);
        expect(bodyEl()).toBe(body);
        expect(bodyEl()!.textContent).toContain('94 of 200 transcripts read');
        expect(titleEl()).toBe(heading);
        expect(responseOf(messages, openId)).toBeUndefined();
        channel.destroy();
    });

    it('keeps the person\'s focus where it was across a repaint', async () => {
        const { channel, contentWindow } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        const halt = button('halt')!;
        expect(document.activeElement).toBe(halt);

        call(contentWindow, CAP_UI_MODAL_UPDATE, { id: 'export', message: 'building the archive' });
        await flush();
        expect(document.activeElement).toBe(halt);
        channel.destroy();
    });

    it('carries the press to the frame while the run is still going', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const openId = call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        button('halt')!.click();
        await flush();

        expect(pressesOf(messages)).toEqual([{ id: 'export', buttonId: 'halt' }]);
        expect(responseOf(messages, openId)).toMatchObject({ ok: true, data: true });
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('reports Escape and a backdrop click as a dismissal, with no button', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const openId = call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
        await flush();
        expect(pressesOf(messages)).toEqual([{ id: 'export', buttonId: null }]);
        expect(responseOf(messages, openId)).toMatchObject({ ok: true, data: false });
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('reports a backdrop click as a dismissal too', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        overlays()[0].dispatchEvent(new MouseEvent('click'));
        await flush();
        expect(pressesOf(messages)).toEqual([{ id: 'export', buttonId: null }]);
        channel.destroy();
    });

    it('keeps saying who is speaking, whatever the dialog is repainted to', async () => {
        const { channel, contentWindow } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        const attribution = t('host.shownBy', { name: 'ChatExport' });
        expect(overlays()[0].textContent).toContain(attribution);
        expect(button('halt')!.getAttribute('aria-label')).toBe('Halt the run (ChatExport)');

        // `extensionName` is not an argument of an update: the speaker is decided when the dialog opens.
        call(contentWindow, CAP_UI_MODAL_UPDATE, {
            id: 'export', message: 'part 2 of 3', extensionName: 'NotMe',
            buttons: [{ id: 'halt', label: 'Keep going' }],
        });
        await flush();

        expect(bodyEl()!.textContent).toContain('part 2 of 3');
        expect(button('halt')!.textContent).toBe('Keep going');
        expect(button('halt')!.getAttribute('aria-label')).toBe('Keep going (ChatExport)');
        expect(overlays()[0].textContent).toContain(attribution);
        expect(overlays()[0].textContent).not.toContain('NotMe');
        channel.destroy();
    });

    it('reports the header close button as a dismissal, the way Escape reports it', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const openId = call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        closeBtn()!.click();
        await flush();
        expect(pressesOf(messages)).toEqual([{ id: 'export', buttonId: null }]);
        expect(responseOf(messages, openId)).toMatchObject({ ok: true, data: false });
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('keeps the header close button the app\'s own, whatever the dialog is repainted to', async () => {
        const { channel, contentWindow } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        call(contentWindow, CAP_UI_MODAL_UPDATE, {
            id: 'export', title: 'Part 2 of 3', message: 'building the archive',
            buttons: [{ id: 'halt', label: 'Keep going' }],
        });
        await flush();

        expect(titleEl()!.textContent).toBe('Part 2 of 3');
        expect(button('halt')!.textContent).toBe('Keep going');
        expect(closeBtn()!.getAttribute('aria-label')).toBe(t('app.close'));
        expect(closeBtn()!.getAttribute('title')).toBe(t('app.close'));
        expect(closeBtn()!.getAttribute('data-ext-modal-btn')).toBeNull();
        expect(closeBtn()!.textContent).not.toContain('ChatExport');
        channel.destroy();
    });

    it('refuses to paint a dialog the person dismissed, and names it in the refusal', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
        await flush();

        const updId = call(contentWindow, CAP_UI_MODAL_UPDATE, { id: 'export', message: 'still going' });
        await flush();
        const resp = responseOf(messages, updId);
        expect(resp!.ok).toBe(false);
        expect(resp!.error).toContain('export');
        expect(resp!.error).toContain('closed');
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('takes the dialog away on request and tells the frame nothing it already knows', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const openId = call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        const closeId = call(contentWindow, CAP_UI_MODAL_CLOSE, { id: 'export' });
        await flush();
        expect(responseOf(messages, closeId)!.ok).toBe(true);
        expect(overlays()).toHaveLength(0);
        expect(pressesOf(messages)).toEqual([]);
        expect(responseOf(messages, openId)).toMatchObject({ ok: true, data: false });
        channel.destroy();
    });

    it('closes nothing when the id is not open', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const closeId = call(contentWindow, CAP_UI_MODAL_CLOSE, { id: 'never-opened' });
        await flush();
        expect(responseOf(messages, closeId)!.ok).toBe(true);
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('refuses a dialog that has an id but no buttons of its own', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const id = call(contentWindow, CAP_UI_MODAL, { id: 'export', message: 'working' });
        await flush();
        expect(responseOf(messages, id)!.ok).toBe(false);
        expect(responseOf(messages, id)!.error).toContain('names its own buttons');
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('holds one open dialog per extension at a mount, however many ids it names', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const opened: string[] = [];
        for (const name of ['one', 'two', 'three', 'four']) {
            const id = call(contentWindow, CAP_UI_MODAL,
                { ...EXPORT, id: name, message: name });
            await flush();
            // A dialog that opened is a call still waiting for the person; a refused one is answered.
            opened.push(responseOf(messages, id) === undefined ? name : '');
        }
        expect(opened.filter(Boolean)).toHaveLength(MAX_LIVE_DIALOGS_PER_EXTENSION);
        expect(overlays()).toHaveLength(MAX_LIVE_DIALOGS_PER_EXTENSION);
        channel.destroy();
    });

    it('refuses the same id opened twice at the same mount', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        const again = call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        expect(responseOf(messages, again)!.ok).toBe(false);
        expect(responseOf(messages, again)!.error).toContain('already open');
        expect(overlays()).toHaveLength(1);
        channel.destroy();
    });

    it('paints a message as text and leaves no element behind', async () => {
        const { channel, contentWindow } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, { ...EXPORT, message: '<img src=x onerror="alert(1)">' });
        await flush();
        expect(bodyEl()!.querySelector('img')).toBeNull();
        expect(bodyEl()!.innerHTML).toBe('&lt;img src=x onerror="alert(1)"&gt;');
        channel.destroy();
    });

    it('refuses every string over its bound, rather than carrying half of it', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const overs: Array<[string, Record<string, unknown>, string]> = [
            ['message', { ...EXPORT, message: 'x'.repeat(MAX_MODAL_MESSAGE + 1) }, `${MAX_MODAL_MESSAGE}`],
            ['title', { ...EXPORT, title: 'x'.repeat(MAX_MODAL_TITLE + 1) }, `${MAX_MODAL_TITLE}`],
            ['id', { ...EXPORT, id: 'x'.repeat(MAX_MODAL_ID + 1) }, `${MAX_MODAL_ID}`],
            ['label', { ...EXPORT, buttons: [{ id: 'halt', label: 'x'.repeat(MAX_MODAL_BUTTON_LABEL + 1) }] },
                `${MAX_MODAL_BUTTON_LABEL}`],
            ['buttons', { ...EXPORT, buttons: [
                { id: 'a', label: 'A' }, { id: 'b', label: 'B' },
                { id: 'c', label: 'C' }, { id: 'd', label: 'D' },
            ] }, `${MAX_MODAL_BUTTONS}`],
        ];
        for (const [what, args, bound] of overs) {
            const id = call(contentWindow, CAP_UI_MODAL, args);
            await flush();
            const resp = responseOf(messages, id);
            expect(resp!.ok, what).toBe(false);
            expect(resp!.error, what).toContain(bound);
        }
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('keeps the button set the dialog opened with', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        const id = call(contentWindow, CAP_UI_MODAL_UPDATE,
            { id: 'export', buttons: [{ id: 'retry', label: 'Try again' }] });
        await flush();
        expect(responseOf(messages, id)!.ok).toBe(false);
        expect(responseOf(messages, id)!.error).toContain('retry');
        expect(button('retry')).toBeNull();
        channel.destroy();
    });

    it('refuses an update that would change nothing', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();

        const id = call(contentWindow, CAP_UI_MODAL_UPDATE, { id: 'export' });
        await flush();
        expect(responseOf(messages, id)!.ok).toBe(false);
        expect(responseOf(messages, id)!.error).toContain('nothing to update');
        channel.destroy();
    });

    it('is inert when the frame declares the update without the dialog', async () => {
        const { channel, contentWindow, messages } = makeChannel('ChatExport', [CAP_UI_MODAL_UPDATE]);
        const id = call(contentWindow, CAP_UI_MODAL_UPDATE, { id: 'export', message: 'x' });
        await flush();
        expect(responseOf(messages, id)!.ok).toBe(false);
        expect(responseOf(messages, id)!.error).toContain('closed');
        expect(overlays()).toHaveLength(0);
        channel.destroy();
    });

    it('closes the dialog with the frame that opened it', async () => {
        const { channel, contentWindow } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        expect(overlays()).toHaveLength(1);

        channel.destroy();
        expect(overlays()).toHaveLength(0);
    });

    it('leaves each board its own copy of the same dialog', async () => {
        const a = makeChannel('ChatExport', [CAP_UI_MODAL], 'ext-a');
        const b = makeChannel('ChatExport', [CAP_UI_MODAL], 'ext-a');
        call(a.contentWindow, CAP_UI_MODAL, EXPORT);
        call(b.contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        expect(overlays()).toHaveLength(2);

        a.channel.destroy();
        expect(overlays()).toHaveLength(1);
        expect(bodyEl()!.textContent).toContain('0 of 200 transcripts read');
        b.channel.destroy();
    });

    it('keeps the old contract for a dialog that asks once', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        const openId = call(contentWindow, CAP_UI_MODAL,
            { message: 'The page navigated away.', confirmLabel: 'Got it' });
        await flush();

        const btn = document.querySelector('[data-ext-modal-footer] button') as HTMLButtonElement;
        expect(btn.textContent).toBe('Got it');
        expect(btn.getAttribute('aria-label')).toBe('Got it (ChatExport)');
        btn.click();
        await flush();

        expect(responseOf(messages, openId)).toMatchObject({ ok: true, data: true });
        // Nothing to report to: a dialog with no identity has no id to report it under.
        expect(pressesOf(messages)).toEqual([]);
        channel.destroy();
    });

    it('closes the topmost dialog first, and reports only that one', async () => {
        const { channel, contentWindow, messages } = makeChannel();
        call(contentWindow, CAP_UI_MODAL, EXPORT);
        await flush();
        call(contentWindow, CAP_UI_MODAL, { message: 'one more thing' });
        await flush();
        expect(overlays()).toHaveLength(2);

        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
        await flush();
        expect(overlays()).toHaveLength(1);
        expect(pressesOf(messages)).toEqual([]);
        expect(bodyEl()!.textContent).toContain('0 of 200 transcripts read');

        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
        await flush();
        expect(pressesOf(messages)).toEqual([{ id: 'export', buttonId: null }]);
        channel.destroy();
    });
});

describe('a save dialog is not addressable', () => {
    beforeEach(() => {
        document.body.innerHTML = '';
    });

    afterEach(() => {
        closeExtensionModals('ext-a');
        document.body.innerHTML = '';
    });

    // The bytes are fixed at open so the button the person presses is the button they agreed to; a
    // dialog that repaints could change the label under that press.
    it('refuses an attachment carried by an id', () => {
        expect(() => showExtensionModal({
            message: 'export',
            extensionId: 'ext-a',
            id: 'export',
            buttons: [{ id: 'halt', label: 'Halt the run' }],
            attachment: { filename: 'transcripts.txt', text: 'a' },
        })).toThrow(/not addressable/);
    });

    it('refuses an attachment carried by declared buttons', () => {
        expect(() => showExtensionModal({
            message: 'export',
            extensionId: 'ext-a',
            buttons: [{ id: 'halt', label: 'Halt the run' }],
            attachment: { filename: 'transcripts.txt', text: 'a' },
        })).toThrow(/not addressable/);
    });
});
