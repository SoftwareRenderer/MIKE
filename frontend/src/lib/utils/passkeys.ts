/**
 * passkeys.ts reads the two credential lists for the waiting pairing code.
 *
 * Settings → About re-reads both lists while a pairing code is live and asks whether the code was spent.
 * The answer comes from ids, not from lengths: a rename changes a row without changing the count, and the
 * row that leaves is a revoke. A pairing code authorises one registration, and the pairing-login path
 * spends it on a session instead, so only one of the two ways writes a passkey row: one pairing announces once.
 */
import type { PasskeyInfo, SessionInfo } from '$lib/types';

/** CredentialRows holds both credential lists as one reading. */
export interface CredentialRows {
    passkeys: readonly PasskeyInfo[];
    sessions: readonly SessionInfo[];
}

/** PairingArrival is what the waiting code was spent on, carrying the row that says so. The section
 * words its announcement from what that row shows, so no label is decided here. */
export type PairingArrival =
    | { kind: 'passkey'; row: PasskeyInfo }
    | { kind: 'session'; row: SessionInfo };

/**
 * pairingArrival returns what the code was spent on between two reads, or `null` when nothing arrived.
 *
 * `before` is the read taken when the code was minted, so a row missing from it was written during the
 * wait: no browser clock has to agree with the server's.
 */
export function pairingArrival(before: CredentialRows, after: CredentialRows): PairingArrival | null {
    const paired = newestArrival(before.passkeys, after.passkeys);
    if (paired) return { kind: 'passkey', row: paired };
    // This browser's own row is not the device that just paired.
    const signedIn = newestArrival(before.sessions, after.sessions.filter(row => !row.current));
    return signedIn ? { kind: 'session', row: signedIn } : null;
}

/** newestArrival returns the row `before` lacks with the newest `created_at`, or null when nothing
 *  arrived. Both lists store `created_at` as fixed-width UTC text (`formatAuthTime`,
 *  `backend/server/handler_sessions.go`), so comparing the text compares the instants. */
function newestArrival<T extends { id: string; created_at: string }>(
    before: readonly T[],
    after: readonly T[],
): T | null {
    const known = new Set(before.map(row => row.id));
    let newest: T | null = null;
    for (const row of after) {
        if (known.has(row.id)) continue;
        if (!newest || row.created_at >= newest.created_at) newest = row;
    }
    return newest;
}
