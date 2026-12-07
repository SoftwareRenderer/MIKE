import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, fireEvent, act } from '@testing-library/svelte';
import type { PairingCode, PasskeyInfo, SessionInfo } from '$lib/types';
import { t } from '$lib/i18n';

/**
 * The About tab's pairing watch, on both lists.
 *
 * A minted code is spent two ways and the screen settles on either: the panel offering the link leaves, and
 * the sessions list — the sibling section's own, reached through the parent's `reloadSessions` — re-reads.
 * The browser lane stages only the registration half. The sign-in half needs `MIKE_ALLOW_PAIRING_LOGIN`,
 * read once at startup (`docs/configuration.md`), so global setup does not open it.
 */

const api = vi.hoisted(() => ({
    listPasskeys: vi.fn(),
    listSessions: vi.fn(),
    mintPairingCode: vi.fn(),
    renamePasskey: vi.fn(),
    revokePasskey: vi.fn(),
    revokePairingCodes: vi.fn(),
}));

vi.mock('$lib/api', () => ({
    listPasskeys: () => api.listPasskeys(),
    listSessions: () => api.listSessions(),
    mintPairingCode: (name: string) => api.mintPairingCode(name),
    renamePasskey: (id: string, name: string) => api.renamePasskey(id, name),
    revokePasskey: (id: string) => api.revokePasskey(id),
    revokePairingCodes: () => api.revokePairingCodes(),
}));

const { default: PasskeysSection } = await import('$lib/components/ConfigModal/PasskeysSection.svelte');
const { dialogStore } = await import('$lib/stores');

const START = Date.parse('2026-08-14T09:00:00Z');
const CODE: PairingCode = {
    code: 'ABCD-2345',
    url: 'https://localhost:3000/#pair=ABCD2345',
    qr_png: 'data:image/png;base64,',
    expires_at: '2026-08-14T09:05:00Z',
};
/** Past one poll tick, and under the toast's own lifetime, so the claim is made while it is still up. */
const TICK_MS = 2100;

function passkey(id: string, name: string, created_at = '2026-08-14T08:00:00Z'): PasskeyInfo {
    return { id, name, created_at, last_used: '' };
}

function session(id: string, user_agent: string, current = false): SessionInfo {
    return { id, created_at: '2026-08-14T08:00:00Z', last_seen: '', expires_at: '', ip: '', user_agent, current };
}

/** What this screen holds when the wait begins: one device, and this browser's own session row. */
function held() {
    return {
        passkeys: [passkey('a', 'Chrome on Linux')],
        sessions: [session('s1', 'Chrome on Linux', true)],
    };
}

async function advance(ms: number) {
    await act(async () => { await vi.advanceTimersByTimeAsync(ms); });
}

/** Open the section and let its mount read land. */
async function open(reloadSessions = vi.fn()) {
    const utils = render(PasskeysSection, { props: { reloadSessions } });
    await advance(0);
    return { ...utils, reloadSessions };
}

async function mint(container: HTMLElement) {
    const button = [...container.querySelectorAll('button')]
        .find(b => b.textContent?.trim() === 'Pair a new device');
    if (!button) throw new Error('the section drew no "Pair a new device" button');
    await fireEvent.click(button);
    await advance(0);
}

const panel = (container: HTMLElement) => container.querySelector('.passkeys-pairing');

/** Let the watch tick until the claim holds, asserting on the tick that raised it. */
async function settled(assert: () => void, ticks = 3) {
    for (let left = ticks; ; left--) {
        await advance(TICK_MS);
        try {
            assert();
            return;
        } catch (e) {
            if (left <= 1) throw e;
        }
    }
}

beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(START);
    vi.clearAllMocks();
    api.listPasskeys.mockResolvedValue([]);
    api.listSessions.mockResolvedValue([]);
    api.mintPairingCode.mockResolvedValue(CODE);
    dialogStore.toast = null;
});

afterEach(() => {
    cleanup();
    vi.useRealTimers();
});

describe('the pairing panel while a code waits to be spent', () => {
    it('leaves when a device registers, names it, and sends the sessions list a re-read', async () => {
        const rows = held();
        api.listPasskeys.mockResolvedValue(rows.passkeys);
        api.listSessions.mockResolvedValue(rows.sessions);
        const { container, reloadSessions } = await open();

        await mint(container);
        expect(panel(container)).not.toBeNull();

        // The registration writes a row into each list; the passkey is the one the announcement makes.
        const joined = passkey('c', 'Safari on iPhone', '2026-08-14T09:00:02Z');
        api.listPasskeys.mockResolvedValue([...rows.passkeys, joined]);
        api.listSessions.mockResolvedValue([...rows.sessions, session('s2', 'Safari on iPhone')]);

        await settled(() => {
            expect(panel(container)).toBeNull();
            expect(dialogStore.toast?.message).toBe(t('settings.passkeys.pairedToast', { name: 'Safari on iPhone' }));
            expect(reloadSessions).toHaveBeenCalledTimes(1);
        });
    });

    it('leaves when the code bought a sign-in and no credential, and the sessions list re-reads', async () => {
        const rows = held();
        api.listPasskeys.mockResolvedValue(rows.passkeys);
        api.listSessions.mockResolvedValue(rows.sessions);
        const { container, reloadSessions } = await open();

        await mint(container);
        // The session row's only name is the User-Agent the device reported.
        api.listSessions.mockResolvedValue([...rows.sessions, session('s2', 'Safari on iPhone')]);

        await settled(() => {
            expect(panel(container)).toBeNull();
            expect(dialogStore.toast?.message).toBe(t('settings.sessions.signedInToast', { name: 'Safari on iPhone' }));
            expect(reloadSessions).toHaveBeenCalledTimes(1);
        });
    });

    it('keeps offering the link while nothing has spent the code', async () => {
        const rows = held();
        api.listPasskeys.mockResolvedValue(rows.passkeys);
        api.listSessions.mockResolvedValue(rows.sessions);
        const { container, reloadSessions } = await open();

        await mint(container);
        await advance(TICK_MS * 3);

        expect(panel(container)).not.toBeNull();
        expect(dialogStore.toast).toBeNull();
        expect(reloadSessions).not.toHaveBeenCalled();
    });

    it('is not the device that joined between opening the tab and minting the code', async () => {
        // The mount read sees nothing, and a device pairs before the mint. The wait begins at the mint, so
        // that device is not this code's spend.
        const { container, reloadSessions } = await open();
        api.listPasskeys.mockResolvedValue([passkey('b', 'Firefox on Android', '2026-08-14T08:59:00Z')]);

        await mint(container);
        await advance(TICK_MS * 3);

        expect(panel(container)).not.toBeNull();
        expect(dialogStore.toast).toBeNull();
        expect(reloadSessions).not.toHaveBeenCalled();
    });

    it('judges a second code against the world it was minted into, not the first code\'s', async () => {
        const rows = held();
        api.listPasskeys.mockResolvedValue(rows.passkeys);
        api.listSessions.mockResolvedValue(rows.sessions);
        const { container, reloadSessions } = await open();

        await mint(container);
        // The first code runs out with nobody watching, then a device pairs for other reasons.
        await advance(5 * 60 * 1000 + 1000);
        api.listPasskeys.mockResolvedValue([...rows.passkeys, passkey('c', 'Firefox on Android', '2026-08-14T09:06:00Z')]);

        vi.setSystemTime(Date.parse('2026-08-14T09:10:00Z'));
        api.mintPairingCode.mockResolvedValue({ ...CODE, expires_at: '2026-08-14T09:15:00Z' });
        await mint(container);
        await advance(TICK_MS * 3);

        expect(panel(container)).not.toBeNull();
        expect(dialogStore.toast).toBeNull();
        expect(reloadSessions).not.toHaveBeenCalled();
    });
});
