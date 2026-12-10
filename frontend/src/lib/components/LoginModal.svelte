<script lang="ts">
    /**
     * The login gate: a passkey assertion, or the pairing code that buys the first one.
     *
     * All the branching lives in `$lib/utils/login-flow.ts` — this file only paints the body that stage
     * asks for and forwards the clicks. What it does hold is the two things that are not decisions but
     * presentation: a ceremony in flight makes every control refuse a second click (two prompts on one
     * authenticator are one prompt the person cannot attribute), and a prompt the person dismissed is
     * shown as a sentence rather than in red.
     */
    import { CA_DOWNLOAD, isPasskeyCancelled, registerPasskeyWithCode, signInWithPairingCode, signInWithPasskey } from '$lib/api';
    import { t } from '$lib/i18n';
    import {
        DEVICE_NAME_LIMIT,
        codeBuys,
        initialState,
        next,
        normalizePairingCode,
        pairingCodeInput,
        pairingCodeReady,
        pairingLinkFromHash,
    } from '$lib/utils/login-flow';
    import type { LoginEvent, LoginState, LoginTone } from '$lib/utils/login-flow';
    import { passkeySupport } from '$lib/utils/webauthn';
    import BaseModal from './BaseModal.svelte';

    /** `caDownload` is the server's own answer that it has a certificate authority to hand out, so the
     *  notice below never links at a file that would not be served. `deviceName` is its reading of this
     *  browser, which the device-name field opens with. `pairingLogin` is the server's answer on whether a
     *  code alone signs this browser in. `onClose` is told whether a passkey backed the session. */
    let { hasPasskey = null, caDownload = false, deviceName = '', pairingLogin = false, onClose }: {
        hasPasskey?: boolean | null;
        caDownload?: boolean;
        deviceName?: string;
        pairingLogin?: boolean;
        onClose: (passkeyBacked: boolean) => void | Promise<void>;
    } = $props();

    // A pairing link opens the code field with the code already in it. The link is the only way a second
    // device gets a code it can type without someone reading it out, so it is read before anything is asked
    // of the person — and it is read here, not after the first paint, because which body this form opens on
    // is decided by it.
    const fromLink = pairingLinkFromHash(window.location.hash);
    if (fromLink.code) {
        // The code is a credential until the ceremony spends it. Out of the address bar goes the
        // copy a bookmark, a screenshot or a later reload would keep showing.
        window.history.replaceState(window.history.state, '', window.location.pathname + window.location.search);
    }

    // svelte-ignore state_referenced_locally — the body this form opens on is decided once, when it is
    // created. The boot answer that feeds it is settled before the gate renders, and every later change
    // to it is a different screen.
    let form = $state<LoginState>(initialState(hasPasskey, passkeySupport(), fromLink, deviceName, pairingLogin));
    let codeInput: HTMLInputElement | null = $state(null);

    /** A ceremony runs, so nothing else is clickable. */
    let busy = $derived(form.stage === 'ceremony');
    /** The body on screen. A ceremony keeps the body it started from, so the code field does not vanish
     *  out from under the person while the browser is still talking to the authenticator. */
    let body = $derived(form.stage === 'ceremony' ? form.entry : form.stage);
    /** Back only exists where there is somewhere to go back to: on a fresh install the code field is the
     *  form, and the machine's `back` returns it to itself. */
    let canGoBack = $derived(body === 'code' && form.hasPasskey !== false);
    let canPair = $derived(body === 'signin' && !busy);
    let codeAccepted = $derived(pairingCodeReady(form.code));
    /** What this browser's typed code can buy: a passkey, a session, or nothing. */
    let codeWay = $derived(codeBuys(form.support, form.pairingLogin));
    let offersPasskey = $derived(codeWay === 'passkey');
    /** Whether the code's one job is to sign in. It decides the code body's title and which button is
     *  primary — the code's button borrows the emphasis only when it is the body's only way out. */
    let codeIsSignIn = $derived(codeWay === 'code');

    /**
     * Whether this screen should hand over the certificate. A browser with no passkey API has a fault no
     * certificate touches, and a server that signs nothing has nothing to offer; every other screen can
     * name the prerequisite it told the reader about.
     */
    let offersCertificate = $derived(caDownload && form.support !== 'no-api');

    function send(event: LoginEvent): void {
        form = next(form, event);
    }

    /** One place decides how a failure is coloured, because the rule is the same on both paths. */
    function report(e: unknown): void {
        const message = (e as Error)?.message || t('app.login.failed');
        const tone: LoginTone = isPasskeyCancelled(e) ? 'note' : 'error';
        send({ type: 'error', message, tone });
    }

    async function signIn(): Promise<void> {
        send({ type: 'start' });
        try {
            await signInWithPasskey();
            await onClose(true);
        } catch (e) {
            report(e);
        }
    }

    async function createPasskey(): Promise<void> {
        if (!codeAccepted) return;
        send({ type: 'start' });
        try {
            await registerPasskeyWithCode(normalizePairingCode(form.code), form.name.trim());
            await onClose(true);
        } catch (e) {
            report(e);
        }
    }

    /** The other thing a typed code can buy, where the server allows it: the session, without a passkey.
     *  Only ever a click of its own — a dismissed passkey prompt says nothing about wanting this. */
    async function signInWithCode(): Promise<void> {
        if (!codeAccepted) return;
        send({ type: 'code-signin' });
        try {
            await signInWithPairingCode(normalizePairingCode(form.code));
            await onClose(false);
        } catch (e) {
            report(e);
        }
    }

    /** What Enter submits: the body's primary button. The keyboard must not send a browser that cannot
     *  make a passkey to the authenticator. */
    function submitCodeField(): void {
        if (offersPasskey) void createPasskey();
        else if (codeIsSignIn) void signInWithCode();
    }

    // The code field takes focus whenever a body shows one: on a fresh install that is the first body,
    // and after a pairing link or the "I have a code" click it is the field that step inserted. The
    // microtask leaves it behind BaseModal's own focus-on-open, which chooses for the modal rather than
    // for the field this stage asked for.
    $effect(() => {
        if (codeInput) queueMicrotask(() => codeInput?.focus());
    });
</script>

{#snippet certificateNotice()}
    {#if form.support === 'insecure-context'}
        <p class="login-copy">{t('app.login.insecureContext')}</p>
    {/if}
    {#if offersCertificate}
        <div class="login-notice">
            <p class="login-hint">{t('app.login.caPrerequisite')}</p>
            <!-- A plain link, not apiFetch: a certificate is a file the device's own installer opens, and
                 the browser's download UI is the only thing that can hand it over. -->
            <a class="login-link" href={CA_DOWNLOAD.path} download={CA_DOWNLOAD.fileName}>{t('app.login.caDownload')}</a>
            <!-- The steps end at the https address, so the plain-localhost way out is said only when there
                 is no certificate to install — one instruction on the screen, not two. -->
            <p class="login-hint">{t('app.login.caSteps')}</p>
        </div>
    {:else if form.support === 'insecure-context'}
        <p class="login-hint">{t('app.login.insecureHelp')}</p>
    {/if}
{/snippet}

{#snippet footer()}
    {#if codeWay === ''}
        <span class="login-hint">{t('app.login.unsupportedHint')}</span>
    {:else}
        <div class="login-footer">
            {#if canGoBack}
                <button type="button" class="btn login-secondary" onclick={() => send({ type: 'back' })}
                >{t('app.login.back')}</button>
            {/if}
            {#if body === 'code'}
                {#if form.pairingLogin}
                    <button type="button" class="login-btn btn" class:btn-primary={codeIsSignIn} class:login-secondary={!codeIsSignIn} disabled={busy || !codeAccepted}
                        onclick={signInWithCode}
                    >{busy && form.pending === 'code' ? t('app.login.signingIn') : t('app.login.signInWithCode')}</button>
                {/if}
                {#if offersPasskey}
                    <button type="button" class="login-btn btn btn-primary" disabled={busy || !codeAccepted} onclick={createPasskey}>
                        {busy && form.pending === 'passkey' ? t('app.login.waiting') : t('app.login.createPasskey')}
                    </button>
                {/if}
            {:else}
                <button type="button" class="login-btn btn btn-primary" disabled={busy} onclick={signIn}>
                    {busy ? t('app.login.waiting') : t('app.login.signInPasskey')}
                </button>
            {/if}
        </div>
    {/if}
{/snippet}

<BaseModal width="420px" modalClass="login-modal" overlayClass="login-modal-overlay" footer={footer} dismissible={false} header={header}>
    {#if form.error}
        <div class="login-message" class:login-message-note={form.tone === 'note'} role={form.tone === 'note' ? 'status' : 'alert'}>
            {form.error}
        </div>
    {/if}

    {#if body === 'unsupported'}
        {#if form.support === 'insecure-context'}
            {@render certificateNotice()}
        {:else}
            <p class="login-copy">{t('app.login.notSupported')}</p>
        {/if}
    {:else if body === 'code'}
        <!-- The stem, its three sources and the field are one unit. The body's own gap separates its
             sections, so without this group the list would sit as far from the box it belongs to as from
             the certificate note below it. -->
        <div class="login-field">
            <p class="login-copy">{t('app.login.codeHelp')}</p>
            <ol class="login-list">
                <li>{t('app.login.codeSourceAdmin')}</li>
                <li>{t('app.login.codeSourceBoot')}</li>
                <li>{t('app.login.codeSourceSettings')}</li>
            </ol>
            <input
                id="login-code"
                bind:this={codeInput}
                type="text"
                class="login-code"
                value={form.code}
                maxlength={9}
                spellcheck="false"
                autocomplete="one-time-code"
                autocapitalize="characters"
                placeholder={t('app.login.codePlaceholder')}
                aria-label={t('app.login.codeAria')}
                disabled={busy}
                onkeydown={(e) => { if (e.key === 'Enter') submitCodeField(); }}
                oninput={(e) => {
                    // Written to the field here rather than from the store's copy, so the caret goes back
                    // in the same turn the browser moved it.
                    const el = e.currentTarget;
                    // Svelte types this event as a plain `Event`, and `inputType` is what says which key it was.
                    const backward = (e as Event & { inputType?: string }).inputType === 'deleteContentBackward';
                    const edit = pairingCodeInput(el.value, el.selectionStart ?? el.value.length, backward);
                    if (edit.value !== el.value) el.value = edit.value;
                    el.setSelectionRange(edit.caret, edit.caret);
                    send({ type: 'code', value: edit.value });
                }}
            />
        </div>
        <!-- What this device is called is its own decision, not part of where the code came from, so it
             sits under the code's group rather than inside it. -->
        <div class="login-field">
            <input
                id="login-device-name"
                class="login-device-name"
                type="text"
                value={form.name}
                maxlength={DEVICE_NAME_LIMIT}
                spellcheck="false"
                autocomplete="off"
                placeholder={t('app.login.namePlaceholder')}
                aria-label={t('app.login.nameAria')}
                disabled={busy}
                onkeydown={(e) => { if (e.key === 'Enter') submitCodeField(); }}
                oninput={(e) => send({ type: 'name', value: e.currentTarget.value })}
            />
            <p class="login-hint">{t('app.login.nameHelp')}</p>
        </div>
        <!-- A pairing link lands its reader here, whatever the connection is, and this is the body they
             came to use: the certificate prerequisite has to be on it, not only on the body the form opens
             on when there is nothing in hand. Renders nothing where there is no CA to offer. -->
        {@render certificateNotice()}
    {:else}
        <p class="login-copy">{t('app.login.signInHelp')}</p>
        {#if canPair}
            <button type="button" class="login-link" onclick={() => send({ type: 'pair' })}>{t('app.login.haveCode')}</button>
        {/if}
    {/if}
</BaseModal>

{#snippet header({ title: _title }: { title: string })}
    <div class="login-header">
        <!-- The code body pairs where a passkey can be made, and signs in where it cannot. -->
        <h2>{body === 'code' && !codeIsSignIn ? t('app.login.pairTitle') : t('app.login.signIn')}</h2>
    </div>
{/snippet}

<style>
    :global(.overlay.login-modal-overlay) {
        backdrop-filter: blur(4px);
    }
    :global(.modal.login-modal) {
        padding: 4px;
    }
    :global(.login-modal .modal-body) {
        display: flex;
        flex-direction: column;
        gap: 12px;
    }

    .login-header {
        text-align: center;
    }

    .login-header h2 {
        text-align: center;
    }

    /* The list is the same register as the paragraph above it — same size, same colour — and hangs its
       markers so the text keeps the field's left edge. */
    .login-copy,
    .login-list {
        margin: 0;
        font-size: var(--text-base);
        line-height: 1.5;
        color: var(--color-text-secondary);
    }

    .login-list {
        padding-left: 20px;
    }

    /* The body's own gap separates its sections; these two are sections, so each stacks its own rows
       tighter than that. */
    .login-field,
    .login-notice {
        display: flex;
        flex-direction: column;
        gap: 6px;
    }

    /* The certificate is a prerequisite, not a step of this form: a rule above it keeps it out of the
       path from the field to the button. */
    .login-notice {
        border-top: 1px solid var(--color-border);
    }

    .login-notice .login-link {
        align-self: flex-start;
    }

    .login-hint {
        font-size: var(--text-xs);
        line-height: 1.5;
        color: var(--color-text-tertiary);
    }

    .login-message {
        background: var(--color-status-red-bg);
        color: var(--color-text-primary);
        padding: 8px 12px;
        border-radius: var(--radius-sm);
        font-size: var(--text-base);
        text-align: center;
    }

    /* A dismissed prompt is not a fault, so it borrows no red. */
    .login-message-note {
        background: var(--color-surface-2);
        color: var(--color-text-secondary);
    }

    /* Both fields of the pairing body share one chrome; what makes the code a code comes after. */
    input.login-code,
    input.login-device-name {
        width: 100%;
        padding: 10px 14px;
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        background: var(--color-surface-2);
        color: var(--color-text-primary);
        box-sizing: border-box;
        outline: none;
        transition: border-color var(--dur-base);
    }

    input.login-code:focus,
    input.login-device-name:focus {
        border-color: var(--color-accent);
    }

    input.login-code::placeholder,
    input.login-device-name::placeholder {
        color: var(--color-text-tertiary);
    }

    input.login-code {
        /* The code is two groups of four: proportional glyphs make a 2 look like a 7 and the person
           retypes a code they read off their own screen. */
        font-family: var(--font-mono, 'SF Mono', 'Cascadia Code', 'Fira Code', monospace);
        font-size: var(--text-lg);
        letter-spacing: 0.08em;
        /* Centered, the caret of an empty field lands in the middle of the ghost text and every keystroke
           slides the characters before it: this is a field someone types into. */
        text-align: left;
        text-transform: uppercase;
    }

    input.login-code::placeholder {
        letter-spacing: 0.08em;
    }

    .login-link {
        align-self: center;
        background: none;
        border: none;
        padding: 0;
        color: var(--color-accent);
        font-family: inherit;
        font-size: var(--text-sm);
        text-decoration: underline;
        cursor: pointer;
    }

    .login-footer {
        display: flex;
        align-items: center;
        justify-content: flex-end;
        gap: 8px;
        width: 100%;
    }

    .login-btn {
        /* The footer asks for a full-width submit; the chip itself is `.btn .btn-primary`. */
        flex: 1;
        padding: 10px;
    }

    .login-secondary {
        padding: 10px;
    }
</style>
