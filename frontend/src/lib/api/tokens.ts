import type { APITokenInfo, CreatedAPIToken } from '../types';
import { API_BASE, apiFetch, apiError } from './helpers';
import { t } from '$lib/i18n';

/**
 * API tokens (Settings → About) are credentials a headless client presents as
 * `Authorization: Bearer <token>` on the task and project routes they cover.
 *
 * None of these calls queues while offline. The create response carries the only copy of the
 * secret, so a replay would issue a different token and a queue would drop the copy the person was
 * meant to copy out — and revoking later than asked is the one outcome this screen must not
 * produce quietly.
 */

/** listAPITokens answers every API token, newest first. The rows carry labels and timestamps, never a credential. */
export async function listAPITokens(): Promise<APITokenInfo[]> {
    const res = await apiFetch(`${API_BASE}/tokens`);
    if (!res.ok) throw await apiError(res, t('api.fetchAPITokens'));
    return res.json();
}

/** createAPIToken issues a token. The returned `token` is the only time this secret exists anywhere but
 *  in the server's hash — the caller must show it and must not keep it past this screen. */
export async function createAPIToken(label: string): Promise<CreatedAPIToken> {
    const res = await apiFetch(`${API_BASE}/tokens`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ label }),
    });
    if (!res.ok) throw await apiError(res, t('api.createAPIToken'));
    return res.json();
}

/** revokeAPIToken revokes a token by id and answers 204. The next request presenting it authenticates as nothing. */
export async function revokeAPIToken(id: string): Promise<void> {
    const res = await apiFetch(`${API_BASE}/tokens/${encodeURIComponent(id)}`, {
        method: 'DELETE',
    });
    if (!res.ok) throw await apiError(res, t('api.revokeAPIToken'));
}
