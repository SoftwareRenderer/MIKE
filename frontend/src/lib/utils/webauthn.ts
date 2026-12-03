/**
 * webauthn.ts is the seam between the ceremony options the server hands back and the credential API the
 * browser takes. Every byte field in the server's JSON is a base64url string; `navigator.credentials`
 * takes and returns `ArrayBuffer`s, and refuses anything else. The two directions of that conversion are
 * the part that can be tested without a browser, which is why they are here and not at the call site.
 *
 * What the browser is told to check is the server's decision, not this module's: `userVerification:
 * required` and the resident-key requirement arrive in the options and are passed through, so a change to
 * the ceremony is made in `backend/auth/passkey.go` and not here as well.
 */
import { t } from '$lib/i18n';

/**
 * CredentialCreationJSON is the option object the browser is asked to create from, in the JSON form the
 * `publicKey` of the registration ceremony's `begin` answer carries.
 */
export type CredentialCreationJSON = {
    challenge: string;
    rp?: { id?: string; name?: string };
    user?: { id?: string; name?: string; displayName?: string };
    pubKeyCredParams?: { type: PublicKeyCredentialType; alg: number }[];
    authenticatorSelection?: Record<string, unknown>;
    excludeCredentials?: { type: PublicKeyCredentialType; id: string }[];
    attestation?: string;
    timeout?: number;
};

export type CredentialRequestJSON = {
    challenge: string;
    timeout?: number;
    rpId?: string;
    userVerification?: string;
    allowCredentials?: { type: PublicKeyCredentialType; id: string }[];
};

/**
 * base64UrlToBytes decodes base64url text to bytes. It is lenient about padding because a credential id
 * is opaque bytes and a padded one names the same key; it is strict about the alphabet, because text that
 * is not base64url is a bug to report rather than a ceremony to fail silently.
 *
 * @knipignore the encode/decode pair is one contract, and the unit test pins both directions against each
 * other: a decoder checked against a hand-written expectation can agree with a wrong encoder.
 */
export function base64UrlToBytes(value: string): Uint8Array {
    const normalized = value.replace(/-/g, '+').replace(/_/g, '/').padEnd(value.length + ((4 - (value.length % 4)) % 4), '=');
    const binary = atob(normalized);
    const bytes = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
    return bytes;
}

/** bytesToBase64Url encodes bytes as base64url text, unpadded.
 * @knipignore the round-trip half of the codec the unit test checks `base64UrlToBytes` against. */
export function bytesToBase64Url(bytes: Uint8Array): string {
    let binary = '';
    for (const byte of bytes) binary += String.fromCharCode(byte);
    return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function buffer(value: string): ArrayBuffer {
    const bytes = base64UrlToBytes(value);
    // A Uint8Array over the shared pool is a BufferSource whose length the browser reads from the buffer
    // rather than from the view, so the copy hands the browser exactly these bytes.
    return bytes.slice().buffer as ArrayBuffer;
}

/** creationOptions returns the creation options in the shape `navigator.credentials.create` takes. */
export function creationOptions(json: CredentialCreationJSON): PublicKeyCredentialCreationOptions {
    const user = json.user ?? {};
    return {
        rp: { id: json.rp?.id, name: json.rp?.name ?? '' },
        user: {
            id: buffer(user.id ?? ''),
            name: user.name ?? '',
            displayName: user.displayName ?? '',
        },
        challenge: buffer(json.challenge),
        pubKeyCredParams: json.pubKeyCredParams ?? [],
        timeout: json.timeout,
        excludeCredentials: (json.excludeCredentials ?? []).map((entry) => ({
            id: buffer(entry.id),
            type: entry.type,
        })),
        authenticatorSelection: json.authenticatorSelection as AuthenticatorSelectionCriteria | undefined,
        attestation: (json.attestation ?? 'none') as AttestationConveyancePreference,
    };
}

/** requestOptions returns the request options in the shape `navigator.credentials.get` takes. */
export function requestOptions(json: CredentialRequestJSON): PublicKeyCredentialRequestOptions {
    return {
        challenge: buffer(json.challenge),
        timeout: json.timeout,
        rpId: json.rpId,
        userVerification: json.userVerification as UserVerificationRequirement | undefined,
        allowCredentials: (json.allowCredentials ?? []).map((entry) => ({
            id: buffer(entry.id),
            type: entry.type,
        })),
    };
}

/**
 * credentialToJSON returns what to POST after a ceremony: the browser's own JSON, which is already the
 * wire form the server parses (`id`, `rawId`, and a `response` of base64url strings). The interface type
 * declares no `toJSON`, so this is where that gap is closed, and a browser handing back something else
 * becomes a thrown error rather than a request with an empty body.
 */
export function credentialToJSON(credential: PublicKeyCredential): unknown {
    const toJSON = (credential as unknown as { toJSON?: () => unknown }).toJSON;
    if (typeof toJSON !== 'function') {
        throw new TypeError(t('app.login.unusableCredential'));
    }
    return toJSON.call(credential);
}

/**
 * PasskeySupport is whether this browser, reached over this connection, can run a passkey ceremony at
 * all. Each refusal is a different sentence for the reader, because each has a different fix.
 *
 *  - `insecure-context` — WebAuthn is a secure-context API, so MIKE over plain HTTP on a LAN address has
 *    no passkey prompt to show. The browser exempts loopback, which is why development works and a phone
 *    pointed at `http://192.168.1.10:3000` does not.
 *  - `no-api` — no `navigator.credentials`, or no platform authenticator behind it: an old browser, or a
 *    webview with the API cut.
 */
export type PasskeySupport = 'available' | 'insecure-context' | 'no-api';

export function passkeySupport(): PasskeySupport {
    if (typeof window === 'undefined' || typeof navigator === 'undefined') return 'no-api';
    // The browser's own answer, not a scheme check: loopback over plain HTTP is a secure context, and a
    // `location.protocol` test here would refuse the one address every developer uses.
    if (!window.isSecureContext) return 'insecure-context';
    if (typeof window.PublicKeyCredential !== 'function') return 'no-api';
    if (!navigator.credentials || typeof navigator.credentials.create !== 'function') return 'no-api';
    return 'available';
}
