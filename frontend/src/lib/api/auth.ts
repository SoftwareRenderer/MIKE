import { API_BASE, apiFetch, apiError, isAborted, setCsrfToken, clearCsrfToken } from './helpers';
import { t } from '$lib/i18n';
import { creationOptions, requestOptions, credentialToJSON, passkeySupport } from '$lib/utils/webauthn';
import type { CredentialCreationJSON, CredentialRequestJSON } from '$lib/utils/webauthn';
import type { PairingCode, PasskeyInfo } from '$lib/types';

/**
 * Sign-in and the passkeys that make it.
 *
 * A pairing code buys one registration and nothing else, so the first visit a browser makes is
 * always `register/begin` + `register/finish`, and every later visit is an assertion. A session
 * cookie comes from a finished ceremony — never from the code, and never from this module saying the
 * code looked right. Only MIKE_ALLOW_PAIRING_LOGIN opens a second way in (`signInWithPairingCode`).
 *
 * The session answer and a finished ceremony are the only two places the CSRF token is handed out,
 * so it is stored here: a component that had to remember it would break every later write.
 */

/** SessionAnswer is what `/api/auth/session` answers: this browser's own state, plus whether the install is paired. */
export interface SessionAnswer {
    authenticated: boolean;
    /** `null` when the server could not read it — the form then shows the sign-in branch, and the
     *  ceremony it starts answers for itself. */
    hasPasskey: boolean | null;
    /** Whether `CA_DOWNLOAD` below will answer a certificate. A server that does not sign its own
     *  address has nothing to hand out, and the pairing notice says so by staying quiet. */
    caDownload: boolean;
    /** What this browser's `User-Agent` reads as: the name the pairing form opens with, empty when the
     *  server read nothing. The page never reads `navigator.userAgent`, so form and registration
     *  cannot disagree. */
    deviceName: string;
    /** Whether this server signs a browser in with a pairing code alone (MIKE_ALLOW_PAIRING_LOGIN). */
    pairingLogin: boolean;
}

/**
 * CA_DOWNLOAD is the local CA certificate, for a device that must trust this address before its
 * browser runs a passkey prompt. Settings → About and the login gate both link here; the server
 * names the file on the download.
 */
export const CA_DOWNLOAD = { path: `${API_BASE}/tls/ca`, fileName: 'mike-ca.crt' };

/** PasskeyCancelled is a ceremony the person stopped — they closed the prompt or let it time out. It is not a fault. */
class PasskeyCancelled extends Error {
    constructor(options?: ErrorOptions) {
        super(t('app.login.cancelled'), options);
    }
}

/** isPasskeyCancelled says the failure is that the person said no to the prompt, which the screen shows as a fact, never as an error. */
export function isPasskeyCancelled(err: unknown): boolean {
    return err instanceof PasskeyCancelled || (err as any)?.name === 'PasskeyCancelled';
}

/**
 * requirePasskeys checks that this browser can run a ceremony at all, before anything is asked of the
 * authenticator: a prompt that cannot appear is not a failure the person can act on, and a pairing
 * code spent on one is a code that has to be minted again.
 */
function requirePasskeys(): void {
    const support = passkeySupport();
    if (support === 'insecure-context') throw new Error(t('app.login.insecureContext'));
    if (support !== 'available') throw new Error(t('app.login.notSupported'));
}

/**
 * checkSession answers whether this browser's cookie names a live session, and records the CSRF
 * token the answer carries. The flags in the body are the answer, not the status:
 * `handleAuthSession` answers 200 either way, so an unexpected status is read rather than raised.
 * First paint shows the login form for a signed-out browser and keeps its offline branch for a body
 * that is no answer at all.
 */
export async function checkSession(): Promise<SessionAnswer> {
    const res = await apiFetch(`${API_BASE}/auth/session`);
    const data = await res.json();
    const authenticated = data?.authenticated === true;
    if (authenticated && data.csrf_token) setCsrfToken(data.csrf_token);
    return {
        authenticated,
        hasPasskey: typeof data?.has_passkey === 'boolean' ? data.has_passkey : null,
        caDownload: data?.tls_ca_available === true,
        deviceName: typeof data?.device_name === 'string' ? data.device_name : '',
        pairingLogin: data?.pairing_login === true,
    };
}

/** CeremonyBegin is one ceremony's first half: the browser's options, and the ticket the second half must carry back. */
interface CeremonyBegin {
    ticket: string;
    /** go-webauthn answers with the same envelope `navigator.credentials` takes: the options sit under
     *  `publicKey`, and only the bytes inside it are base64url. */
    options: { publicKey?: unknown };
}

/** publicKeyOf answers the options of one ceremony, or the ceremony's own failure copy — an answer
 *  without them is a server that did not answer the contract, and the person needs a sentence, not a `TypeError`. */
function publicKeyOf(begin: CeremonyBegin, failure: string): unknown {
    const publicKey = begin?.options?.publicKey;
    if (typeof publicKey !== 'object' || publicKey === null) throw new Error(failure);
    return publicKey;
}

async function beginCeremony(path: string, body: unknown): Promise<CeremonyBegin> {
    const res = await apiFetch(`${API_BASE}${path}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body ?? {}),
    });
    if (!res.ok) throw await apiError(res, t('app.login.failed'));
    return res.json();
}

/**
 * finishCeremony posts one ceremony's second half: the browser's credential, verbatim. A finished
 * ceremony is what opens the session, so the CSRF token the response header carries is stored here.
 * A body with no credential is the pairing-code sign-in's own: the ticket alone names the code this
 * browser claimed.
 */
async function finishCeremony(path: string, ticket: string, credential?: PublicKeyCredential, name?: string): Promise<void> {
    const res = await apiFetch(`${API_BASE}${path}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ ticket, name: name ?? '', ...(credential ? { response: credentialToJSON(credential) } : {}) }),
    });
    if (!res.ok) throw await apiError(res, t('app.login.failed'));
    const token = res.headers.get('X-CSRF-Token');
    if (token) setCsrfToken(token);
}

/** beginPairingWithCode posts the first half of a pairing with the code this browser typed. Both ways a code opens start here. */
async function beginPairingWithCode(code: string): Promise<CeremonyBegin> {
    try {
        return await beginCeremony('/auth/passkey/register/begin', { code });
    } catch (e) {
        if (isAborted(e)) throw e;
        throw new Error((e as Error)?.message || t('app.login.codeRejected'), { cause: e });
    }
}

/**
 * registerPasskeyWithCode spends a pairing code on a new passkey and opens the session that
 * registration proves. The code goes to `register/begin` once and never again — the ticket replaces it.
 */
export async function registerPasskeyWithCode(code: string, name = ''): Promise<void> {
    requirePasskeys();
    const begun = await beginPairingWithCode(code);
    const created = await runCeremony(
        navigator.credentials.create({ publicKey: creationOptions(publicKeyOf(begun, t('app.login.registerFailed')) as CredentialCreationJSON) }),
    );
    await finishCeremony('/auth/passkey/register/finish', begun.ticket, created, name);
}

/**
 * signInWithPairingCode signs in with the pairing code alone, for a browser that cannot create a
 * passkey, and only where the operator opened MIKE_ALLOW_PAIRING_LOGIN. The posts are the
 * registration's own two minus the authenticator, so the code is spent by the same path and leaves no
 * credential behind. No `requirePasskeys()` here: this path is for a browser that would fail that check.
 */
export async function signInWithPairingCode(code: string): Promise<void> {
    const begun = await beginPairingWithCode(code);
    await finishCeremony('/auth/passkey/register/finish', begun.ticket);
}

/**
 * signInWithPasskey signs in with a passkey this browser already holds. The server offers only the
 * credentials minted for this host, so a key from another address is never what the prompt asks for.
 */
export async function signInWithPasskey(): Promise<void> {
    requirePasskeys();
    const begun = await beginCeremony('/auth/passkey/assert/begin', {});
    const asserted = await runCeremony(
        navigator.credentials.get({ publicKey: requestOptions(publicKeyOf(begun, t('app.login.signInFailed')) as CredentialRequestJSON) }),
    );
    await finishCeremony('/auth/passkey/assert/finish', begun.ticket, asserted);
}

/**
 * runCeremony hands the browser's options to the authenticator and waits. A prompt the person dismissed is
 * `PasskeyCancelled`, which the caller shows as a sentence, not a fault. Any other refusal is the browser's
 * to explain: the reader gets what to do next, and the browser's own words go to the console.
 */
async function runCeremony(pending: Promise<Credential | null>): Promise<PublicKeyCredential> {
    try {
        const credential = await pending;
        if (!credential) throw new PasskeyCancelled();
        return credential as PublicKeyCredential;
    } catch (e) {
        if (e instanceof PasskeyCancelled || isAborted(e)) throw e;
        if ((e as any)?.name === 'NotAllowedError' || (e as any)?.name === 'AbortError') throw new PasskeyCancelled({ cause: e });
        console.error('[login] the browser refused the passkey prompt:', (e as Error)?.name, e);
        throw new Error(t('app.login.browserRefused'), { cause: e });
    }
}

/**
 * logout closes this browser's session and forgets its CSRF token. A status that is not OK is not
 * raised: Settings → About revokes the current session and then runs this same path, and the caller's
 * teardown of this browser's own stores must not be skipped by the 401 that follows.
 */
export async function logout(): Promise<void> {
    await apiFetch(`${API_BASE}/auth/logout`, { method: 'POST' });
    clearCsrfToken();
}

/** listPasskeys answers every device this install will sign in, oldest first: labels and instants, no credential bytes. */
export async function listPasskeys(): Promise<PasskeyInfo[]> {
    const res = await apiFetch(`${API_BASE}/auth/passkeys`);
    if (!res.ok) throw await apiError(res, t('api.fetchPasskeys'));
    return res.json();
}

/** renamePasskey gives one device a new label. The label is the only thing a person can recognise a row by. */
export async function renamePasskey(id: string, name: string): Promise<void> {
    const res = await apiFetch(`${API_BASE}/auth/passkeys/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name }),
    });
    if (!res.ok) throw await apiError(res, t('api.renamePasskey'));
}

/**
 * revokePasskey revokes one device. The last remaining passkey is refused with 409 and the server's
 * reason — a GUI that could reach zero credentials could lock a running server out of itself.
 */
export async function revokePasskey(id: string): Promise<void> {
    const res = await apiFetch(`${API_BASE}/auth/passkeys/${encodeURIComponent(id)}`, { method: 'DELETE' });
    if (!res.ok) throw await apiError(res, t('api.revokePasskey'));
}

/**
 * mintPairingCode mints a code that lets one more device register. It lives a few minutes, works
 * once, and is answered with everything the second device needs to be shown on screen or scanned off
 * it. `name` says which device is being paired: it travels in the pairing link, never in the code, so
 * a code typed out by hand arrives unnamed.
 */
export async function mintPairingCode(name = ''): Promise<PairingCode> {
    const res = await apiFetch(`${API_BASE}/auth/pairing`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name }),
    });
    if (!res.ok) throw await apiError(res, t('api.mintPairingCode'));
    return res.json();
}

/** revokePairingCodes stops every outstanding code. Registered passkeys stay: this is the "someone else
 *  may be about to use that code" action, not the emergency exit. */
export async function revokePairingCodes(): Promise<void> {
    const res = await apiFetch(`${API_BASE}/auth/pairing`, { method: 'DELETE' });
    if (!res.ok) throw await apiError(res, t('api.revokePairingCodes'));
}
