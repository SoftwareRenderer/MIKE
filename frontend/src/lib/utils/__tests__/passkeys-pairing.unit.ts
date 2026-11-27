import { describe, it, expect } from 'vitest';

/**
 * Which pair of reads says a pairing code was spent, and on what. A wrong answer here is a wrong
 * announcement: a rename reported as a new device, a device that paired during the wait never named, or one
 * registration announced twice.
 */
import { pairingArrival } from '$lib/utils/passkeys';
import type { PasskeyInfo, SessionInfo } from '$lib/types';

function passkey(id: string, created_at: string, name = id): PasskeyInfo {
    return { id, name, created_at, last_used: '' };
}

function session(id: string, created_at: string, user_agent = id, current = false): SessionInfo {
    return { id, created_at, last_seen: '', expires_at: '', ip: '', user_agent, current };
}

const held = {
    passkeys: [passkey('a', '2026-08-14T09:00:00Z'), passkey('b', '2026-08-14T09:05:00Z')],
    sessions: [session('s1', '2026-08-14T09:00:00Z', 'Chrome on Linux', true)],
};

const nothing = { passkeys: [], sessions: [] };

describe('the arrival a pairing poll is waiting for', () => {
    it('is nothing when neither list changed', () => {
        expect(pairingArrival(held, { passkeys: [...held.passkeys], sessions: [...held.sessions] })).toBeNull();
    });

    it('is nothing when a passkey only changed its label', () => {
        const after = [passkey('a', '2026-08-14T09:00:00Z', 'My laptop'), held.passkeys[1]];
        expect(pairingArrival(held, { ...nothing, passkeys: after })).toBeNull();
    });

    it('is nothing when rows only left — a revoke is not a pairing', () => {
        expect(pairingArrival(held, { passkeys: [held.passkeys[0]], sessions: [] })).toBeNull();
    });

    it('is nothing when there was nothing to read and still is not', () => {
        expect(pairingArrival(nothing, nothing)).toBeNull();
    });

    it('is the passkey that joined, and carries its row to name it', () => {
        const joined = passkey('c', '2026-08-14T09:30:00Z', 'Firefox on Android');
        const arrival = pairingArrival(held, { ...nothing, passkeys: [...held.passkeys, joined] });
        expect(arrival?.kind).toBe('passkey');
        expect(arrival?.kind === 'passkey' && arrival.row.name).toBe('Firefox on Android');
    });

    it('is the newest passkey when two devices joined between two reads', () => {
        const older = passkey('c', '2026-08-14T09:30:00Z');
        const newer = passkey('d', '2026-08-14T09:31:00Z');
        // The server orders by created_at, but the answer is not allowed to depend on that.
        const arrival = pairingArrival(held, { ...nothing, passkeys: [...held.passkeys, newer, older] });
        expect(arrival?.kind === 'passkey' && arrival.row.id).toBe('d');
    });

    it('is the passkey when the registration also opened a session', () => {
        const joined = passkey('c', '2026-08-14T09:30:00Z');
        const opened = session('s2', '2026-08-14T09:30:00Z', 'Firefox on Android');
        const arrival = pairingArrival(held, {
            passkeys: [...held.passkeys, joined],
            sessions: [...held.sessions, opened],
        });
        expect(arrival?.kind).toBe('passkey');
    });

    it('is the session when the code bought a sign-in and no credential', () => {
        const opened = session('s2', '2026-08-14T09:30:00Z', 'Safari on iPhone');
        const arrival = pairingArrival(held, { ...held, sessions: [...held.sessions, opened] });
        expect(arrival?.kind).toBe('session');
        expect(arrival?.kind === 'session' && arrival.row.user_agent).toBe('Safari on iPhone');
    });

    it('is the newest session when two devices signed in between two reads', () => {
        const older = session('s2', '2026-08-14T09:30:00Z');
        const newer = session('s3', '2026-08-14T09:31:00Z');
        const arrival = pairingArrival(held, { ...held, sessions: [...held.sessions, newer, older] });
        expect(arrival?.kind === 'session' && arrival.row.id).toBe('s3');
    });

    it('is nothing when the only new session row is this browser’s own', () => {
        // A second sign-in by this browser is still its own row, not the pairing.
        const own = session('s2', '2026-08-14T09:30:00Z', 'Chrome on Linux', true);
        expect(pairingArrival(held, { ...held, sessions: [...held.sessions, own] })).toBeNull();
    });

    it('is the session even when another device was revoked in the same window', () => {
        const opened = session('s2', '2026-08-14T09:40:00Z');
        expect(pairingArrival(held, {
            passkeys: [held.passkeys[0]],
            sessions: [held.sessions[0], opened],
        })?.kind).toBe('session');
    });
});
