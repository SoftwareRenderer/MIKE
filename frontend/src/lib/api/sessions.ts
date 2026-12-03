import type { SessionInfo } from '../types';
import { API_BASE, apiFetch, apiError } from './helpers';
import { t } from '$lib/i18n';

/** listSessions answers every live login session, newest first; the caller's own is flagged
 *  `current: true`. The response never carries a session token or a CSRF token. */
export async function listSessions(): Promise<SessionInfo[]> {
    const res = await apiFetch(`${API_BASE}/sessions`);
    if (!res.ok) throw await apiError(res, t('api.fetchSessions'));
    return res.json();
}

/** revokeSession revokes one session by id and answers 204. Revoking the caller's own session is
 *  allowed: the next request 401s, so the caller runs its sign-out path afterwards. */
export async function revokeSession(id: string): Promise<void> {
    const res = await apiFetch(`${API_BASE}/sessions/${encodeURIComponent(id)}`, {
        method: 'DELETE',
    });
    if (!res.ok) throw await apiError(res, t('api.revokeSession'));
}

/** revokeOtherSessions revokes every session except the caller's and answers how many it revoked. */
export async function revokeOtherSessions(): Promise<{ revoked: number }> {
    const res = await apiFetch(`${API_BASE}/sessions/revoke-others`, {
        method: 'POST',
    });
    if (!res.ok) throw await apiError(res, t('api.revokeOtherSessions'));
    return res.json();
}
