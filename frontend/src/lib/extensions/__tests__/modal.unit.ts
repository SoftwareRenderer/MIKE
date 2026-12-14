/**
 * `ui.modal` budget and chrome — the dialog blocks, so a granted `ui.modal` must not stack dialogs until
 * the app is unusable, and every dialog has to carry the control the person dismisses it with.
 */
import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { showExtensionModal, MAX_OPEN_MODALS } from '../modal';
import { t } from '$lib/i18n';
import closeMark from '$lib/assets/icons/close.svg?raw';

/** The open dialogs, which `showExtensionModal` appends and a dismiss removes. */
function openModals() {
    return document.querySelectorAll('[data-ext-modal]');
}

function dismissTop() {
    const overlays = openModals();
    const top = overlays[overlays.length - 1] as HTMLElement | undefined;
    (top?.querySelector('button') as HTMLButtonElement | null)?.click();
}

/** Path data with its separators dropped: commas and spaces are both optional, so only the geometry is
 *  the contract. */
const pathData = (s: string) => s.replace(/[\s,]/g, '');
const assetPath = () => /\sd="([^"]+)"/.exec(closeMark)![1];

describe('extension dialog budget', () => {
    beforeEach(() => {
        document.body.innerHTML = '';
    });

    afterEach(() => {
        // Close (not merely remove) so the module-level open-dialog bookkeeping
        // is back to zero for the next test.
        let guard = 0;
        while (openModals().length > 0 && guard++ < 20) dismissTop();
    });

    it('hands the person the app\'s own close button, however little the dialog shows', async () => {
        // No title and no declared buttons: dismissal cannot depend on the extension drawing something.
        void showExtensionModal({ message: 'a bare message' });
        const close = document.querySelector('[data-ext-modal] .close-btn') as HTMLButtonElement;
        expect(close).toBeTruthy();
        // One catalog key feeds the accessible name and the tooltip.
        expect(close.getAttribute('aria-label')).toBe(t('app.close'));
        expect(close.getAttribute('title')).toBe(t('app.close'));
        // The mark is `close.svg`'s own; this copy may not drift from it.
        const svg = close.querySelector('svg')!;
        expect(svg.getAttribute('aria-hidden')).toBe('true');
        expect(pathData(svg.querySelector('path')!.getAttribute('d')!)).toBe(pathData(assetPath()));

        close.click();
        expect(openModals()).toHaveLength(0);
    });

    it('renders dialogs up to the cap', async () => {
        for (let i = 0; i < MAX_OPEN_MODALS; i++) void showExtensionModal({ message: `m${i}` });
        expect(openModals()).toHaveLength(MAX_OPEN_MODALS);
    });

    it('rejects beyond the cap without rendering another dialog', async () => {
        for (let i = 0; i < MAX_OPEN_MODALS; i++) void showExtensionModal({ message: `m${i}` });
        await expect(showExtensionModal({ message: 'one too many' }))
            .rejects.toThrow(/too many open extension dialogs/);
        expect(openModals()).toHaveLength(MAX_OPEN_MODALS);
        expect(document.body.textContent).not.toContain('one too many');
    });

    it('frees a slot when a dialog is dismissed', async () => {
        for (let i = 0; i < MAX_OPEN_MODALS; i++) void showExtensionModal({ message: `m${i}` });
        dismissTop();
        expect(openModals()).toHaveLength(MAX_OPEN_MODALS - 1);
        void showExtensionModal({ message: 'fits again' });
        expect(openModals()).toHaveLength(MAX_OPEN_MODALS);
        expect(document.body.textContent).toContain('fits again');
    });

    it('counts a dialog the extension keeps against the same budget', async () => {
        // A kept dialog is open for as long as the run is, so the budget is what stops a loop of
        // long runs locking the UI — and the person still dismisses it the way they dismiss anything.
        void showExtensionModal({
            message: 'reading transcripts',
            extensionId: 'ext-a',
            id: 'export',
            buttons: [{ id: 'halt', label: 'Halt the run' }],
        });
        void showExtensionModal({ message: 'm1' });
        void showExtensionModal({ message: 'm2' });
        expect(openModals()).toHaveLength(MAX_OPEN_MODALS);
        await expect(showExtensionModal({ message: 'one too many' }))
            .rejects.toThrow(/too many open extension dialogs/);

        dismissTop();
        void showExtensionModal({ message: 'fits again' });
        expect(openModals()).toHaveLength(MAX_OPEN_MODALS);
    });
});
