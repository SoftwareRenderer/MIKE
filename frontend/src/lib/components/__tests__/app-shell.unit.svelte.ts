import { describe, it, expect, afterEach, beforeEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

import LoginModal from '$lib/components/LoginModal.svelte';
import { DialogStore } from '$lib/stores/dialogs.svelte';
import { t, resetToEnglish } from '$lib/i18n';

/**
 * The login screen's behaviour: which body a browser gets, which catalog key feeds which control,
 * and which links the server's certificate state decides to offer.
 *
 * No expectation here names the English the catalog owns — `copy-literals.py` fails the build when
 * one does. Naming the *key* says which text feeds a control and survives any rewording; naming the
 * text made this suite a second copy of `en.ts`, so every simplification of a sentence was a test
 * failure with no fault behind it. The same rule covers the negatives: a `not.toContain` written
 * against last week's sentence passes forever once the sentence is gone, so those name keys too.
 *
 * The e2e lane (`login.spec.ts`) is where rendered wording belongs, because a browser is what turns
 * a key into pixels.
 */
describe('app shell', () => {
    beforeEach(() => resetToEnglish());
    afterEach(cleanup);

    describe('LoginModal (renders before config and extensions load)', () => {
        beforeEach(() => {
            // The form's first body is decided by what this browser can do, so the test names that
            // surface rather than inheriting whatever the environment happens to provide.
            Object.defineProperty(window, 'isSecureContext', { value: true, configurable: true });
            Object.defineProperty(window, 'PublicKeyCredential', { value: function () { }, configurable: true });
            Object.defineProperty(navigator, 'credentials', {
                value: { create: async () => null, get: async () => null },
                configurable: true,
            });
        });

        it('offers the ceremony and the way out to a browser that can run one', () => {
            const { container } = render(LoginModal, { onClose: () => { } });
            const button = container.querySelector('.login-btn');
            expect(button?.textContent).toBe(t('app.login.signInPasskey'));
            expect(button?.hasAttribute('disabled')).toBe(false);
            // The way out for a browser with no passkey and a code in hand.
            expect(container.querySelector('.login-link')?.textContent).toBe(t('app.login.haveCode'));
        });

        it('asks a fresh install for the pairing code, never for a passkey it does not have', () => {
            const { container } = render(LoginModal, { hasPasskey: false, onClose: () => { } });
            const button = container.querySelector('.login-btn');
            expect(button?.textContent).toBe(t('app.login.createPasskey'));
            // Nothing to spend a ceremony on yet.
            expect(button?.hasAttribute('disabled')).toBe(true);
        });

        // Where the operator opened MIKE_ALLOW_PAIRING_LOGIN a typed code buys a session as well as a
        // passkey, and the two ways out are two buttons.
        describe('the session a pairing code opens on its own', () => {
            it('offers both ways a typed code can be spent', () => {
                const { container } = render(LoginModal, { hasPasskey: false, pairingLogin: true, onClose: () => { } });

                // A passkey is still the better answer, so it keeps the emphasis and the right-hand place.
                const buttons = [...container.querySelectorAll('.login-btn')].map((b) => b.textContent);
                expect(buttons).toEqual([t('app.login.signInWithCode'), t('app.login.createPasskey')]);
                // Neither is clickable before the eight characters are there.
                for (const button of container.querySelectorAll('.login-btn')) {
                    expect(button.hasAttribute('disabled')).toBe(true);
                }
            });

            it('opens the code field for a browser that cannot make a passkey, as a sign-in', () => {
                Object.defineProperty(window, 'isSecureContext', { value: false, configurable: true });
                const { container } = render(LoginModal, { hasPasskey: true, pairingLogin: true, onClose: () => { } });

                // This body signs in; it does not pair.
                expect(container.querySelector('h2')?.textContent).toBe(t('app.login.signIn'));
                const buttons = [...container.querySelectorAll('.login-btn')].map((b) => b.textContent);
                expect(buttons).toEqual([t('app.login.signInWithCode')]);
                expect(container.textContent).not.toContain(t('app.login.unsupportedHint'));
            });
        });

        it('labels the code field for the reader who cannot see the label', () => {
            const { container } = render(LoginModal, { hasPasskey: false, onClose: () => { } });
            const code = container.querySelector('input[type="text"]');
            expect(code?.getAttribute('aria-label')).toBe(t('app.login.codeAria'));
            expect(code?.getAttribute('placeholder')).toBe(t('app.login.codePlaceholder'));
        });

        it('lists the three places a pairing code comes from', () => {
            const { container } = render(LoginModal, { hasPasskey: false, onClose: () => { } });

            const items = [...container.querySelectorAll('.login-list li')].map((li) => li.textContent);
            expect(items).toEqual([
                t('app.login.codeSourceAdmin'),
                t('app.login.codeSourceBoot'),
                t('app.login.codeSourceSettings'),
            ]);
            // The stem only introduces the list: the routes are said once, in the list, and the list is part
            // of the field's group rather than a paragraph of its own.
            expect(container.querySelector('.login-field .login-copy')?.textContent).toBe(t('app.login.codeHelp'));
        });

        // The browser that has to treat this address as secure is the one being paired, and its rule is a
        // prerequisite of the ceremony rather than something this page can measure, so the certificate is
        // offered wherever there is one — not only where this connection already looks wrong.
        describe('the certificate a pairing needs the device to trust', () => {
            it('is offered on the pairing body over a connection this browser already trusts', () => {
                const { container } = render(LoginModal, { hasPasskey: false, caDownload: true, onClose: () => { } });

                expect(container.textContent).toContain(t('app.login.caPrerequisite'));
                expect(container.textContent).toContain(t('app.login.caSteps'));
                const link = container.querySelector('a[download]');
                expect(link?.getAttribute('href')).toBe('/api/tls/ca');
                expect(link?.getAttribute('download')).toBe('mike-ca.crt');
                // Nothing here says this connection is the problem, because it is not.
                expect(container.textContent).not.toContain(t('app.login.insecureContext'));
                // And the ceremony is still the point of the screen: the offer must not eat the button.
                expect(container.querySelector('.login-btn')?.textContent).toBe(t('app.login.createPasskey'));
            });

            it('is not offered where the server has no certificate to hand out', () => {
                const { container } = render(LoginModal, { hasPasskey: false, caDownload: false, onClose: () => { } });

                expect(container.querySelector('a[download]')).toBeNull();
                expect(container.textContent).not.toContain(t('app.login.caDownload'));
                expect(container.textContent).not.toContain(t('app.login.caSteps'));
            });
        });

        // A phone on the LAN address reaches this body: WebAuthn is a secure-context API, so the form
        // has no prompt to run and the explanation is the whole screen (docs/tls.md).
        describe('a connection the browser will not run a prompt on', () => {
            beforeEach(() => {
                Object.defineProperty(window, 'isSecureContext', { value: false, configurable: true });
            });

            it('names the connection as the problem and hands over the certificate it has', () => {
                const { container } = render(LoginModal, { hasPasskey: false, caDownload: true, onClose: () => { } });

                expect(container.querySelector('.login-copy')?.textContent)
                    .toContain(t('app.login.insecureContext'));
                const link = container.querySelector('a[download]');
                expect(link?.getAttribute('href')).toBe('/api/tls/ca');
                expect(link?.getAttribute('download')).toBe('mike-ca.crt');
                expect(link?.textContent).toBe(t('app.login.caDownload'));
                expect(container.textContent).toContain(t('app.login.caSteps'));
                // The steps stop at "revisit this page", so this body repeats no reload instruction.
                expect(container.textContent).not.toMatch(/reload/);
            });

            it('offers no link to a certificate this server does not have', () => {
                const { container } = render(LoginModal, { hasPasskey: false, caDownload: false, onClose: () => { } });

                expect(container.querySelector('a[download]')).toBeNull();
                expect(container.textContent).not.toContain(t('app.login.caSteps'));
                // The way out that needs no certificate is still on the screen.
                expect(container.textContent).toContain('http://localhost');
            });

            // A pairing link is the only way a second device gets a code nobody read out to it, and it opens
            // the code body whatever the connection turns out to be — so the certificate belongs on that
            // body too, not only on the explanation the first paint shows.
            describe('the code body a pairing link opens', () => {
                // The link is a fragment on this document, and the modal strips it as it reads it.
                beforeEach(() => history.replaceState(null, '', window.location.pathname));
                afterEach(() => history.replaceState(null, '', window.location.pathname));

                it('keeps the code and hands over the certificate', () => {
                    history.replaceState(null, '', '#pair=ABCD2345');
                    const { container } = render(LoginModal, { hasPasskey: true, caDownload: true, onClose: () => { } });

                    // The code field is still the body: spending the code is what they arrived to do.
                    expect(container.querySelector('h2')?.textContent).toBe(t('app.login.pairTitle'));
                    expect(container.querySelector<HTMLInputElement>('input[type="text"]')?.value).toBe('ABCD-2345');
                    expect(container.textContent).toContain(t('app.login.insecureContext'));
                    const link = container.querySelector('a[download]');
                    expect(link?.getAttribute('href')).toBe('/api/tls/ca');
                    expect(link?.getAttribute('download')).toBe('mike-ca.crt');
                    // Same rule as the body above: the certificate's steps print no reload instruction.
                    expect(container.textContent).not.toMatch(/reload/);
                });

                it('names the localhost way out when there is no certificate to hand over', () => {
                    history.replaceState(null, '', '#pair=ABCD2345');
                    const { container } = render(LoginModal, { hasPasskey: true, caDownload: false, onClose: () => { } });

                    expect(container.querySelector('a[download]')).toBeNull();
                    expect(container.querySelector<HTMLInputElement>('input[type="text"]')?.value).toBe('ABCD-2345');
                    expect(container.textContent).toContain('http://localhost');
                });
            });
        });

        // `no-api` is a different fault with a different fix, so the certificate is not on this screen.
        it('offers no certificate to a browser that has no passkey API on a connection it trusts', () => {
            Object.defineProperty(window, 'PublicKeyCredential', { value: undefined, configurable: true });
            const { container } = render(LoginModal, { hasPasskey: true, caDownload: true, onClose: () => { } });

            expect(container.textContent).toContain(t('app.login.notSupported'));
            expect(container.querySelector('a[download]')).toBeNull();
        });
    });

    describe('DialogStore defaults', () => {
        it('confirms on the generic pair when the caller names no buttons', async () => {
            const store = new DialogStore();
            void store.showConfirm({ title: 'T', message: 'M' });
            expect(store.confirmationSlot.pending?.confirmText).toBe(t('app.confirm.confirm'));
            expect(store.confirmationSlot.pending?.cancelText).toBe(t('app.cancel'));
            store.confirmationSlot.pending?._resolve?.(true);
        });

        it('labels the two specialised dialogs with their own verb', () => {
            const store = new DialogStore();
            void store.showCompressContextDialog({});
            expect(store.compressContextDialogSlot.pending?.confirmText).toBe(t('app.dialog.compress'));
            expect(store.compressContextDialogSlot.pending?.cancelText).toBe(t('app.cancel'));
        });

        // The commit dialog words its own confirm button from `publish` and `mergeTarget`, because the review
        // bar's button says the same thing and only one place may decide the wording (docs/commit-and-done.md).
        it('leaves the commit dialog to word its own confirm button', () => {
            const store = new DialogStore();
            void store.showCommitDialog({ message: 'm', mergeTarget: 'main' });
            expect(store.commitDialogSlot.pending?.confirmText).toBeUndefined();
            expect(store.commitDialogSlot.pending?.cancelText).toBe(t('app.cancel'));
        });
    });

    describe('interpolated messages', () => {
        it('counts review tasks through plural rules, not `n === 1`', () => {
            // The arm a count selects, with the count itself smoothed out of the sentence: what is being
            // compared is which form `Intl.PluralRules` reached for, never which words it reached for.
            const arm = (count: number) =>
                t('app.title.review', { name: 'MIKE', count }).replace(String(count), 'N');
            expect(arm(1)).not.toBe(arm(12));
            // Intl.PluralRules gives 0 the `other` arm; a `count === 1` branch would have given it the
            // singular one, which is the whole reason this is asserted rather than eyeballed.
            expect(arm(0)).toBe(arm(12));
        });

        it('replaces the whole reconnect line when a countdown is scheduled', () => {
            const plain = t('app.reconnect.status');
            const countdown = t('app.reconnect.statusCountdown', { seconds: 7 });
            expect(countdown).not.toBe(plain);
            // The countdown is its own line, not the plain sentence with a fragment inserted into it.
            expect(countdown).not.toContain(plain);
        });

        it('spends every placeholder it is handed', () => {
            // An unfilled `{placeholder}` on screen is the failure here, and it is invisible to a test
            // that pins the resolved sentence instead.
            expect(t('app.reconnect.dataFrom', { time: '5 minutes ago' })).toContain('5 minutes ago');
            expect(t('app.title.review', { name: 'MIKE', count: 3 })).toContain('MIKE');
        });

        it('splits the merge sentence so the badge sits between the halves', () => {
            const before = t('app.task.autoMergeInto.before');
            const after = t('app.task.autoMergeInto.after');
            expect(before.length).toBeGreaterThan(0);
            expect(after.length).toBeGreaterThan(0);
            expect(before).not.toBe(after);
        });
    });
});
