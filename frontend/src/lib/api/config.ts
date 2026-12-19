import type { Config, ProviderInterface } from '../types';
import { API_BASE, apiFetch, apiError, MASKED_SECRET } from './helpers';
import {
    getOfflineStatus,
    queueWrite,
} from './queue';
import { updateConfigRaw } from './raw/config';
import { setBoardCache, getBoardCache } from '../storage';
import { markCached } from './cache';
import { t } from '$lib/i18n';

/** getCachedConfig answers the configuration as this browser last saw it, marked as cached data. `null` when nothing is mirrored. */
export async function getCachedConfig(): Promise<Config | null> {
    const cached = await getBoardCache<Config>('config');
    return cached ? markCached(cached) : null;
}

/** getConfig reads the server configuration and falls back to the cached copy on failure. It always
 *  tries the network first: a read is what releases the queue (queue.ts). */
export async function getConfig(): Promise<Config> {
    try {
        const res = await apiFetch(`${API_BASE}/config`);
        if (!res.ok) throw await apiError(res, t('api.fetchConfig'));
        const data = await res.json();
        setBoardCache('config', data).catch(() => {});
        return data;
    } catch (e) {
        const cached = await getCachedConfig();
        if (cached) return cached;
        throw e;
    }
}

/** carriesPlaintextSecret reports whether this payload carries a provider key or an MCP header as plain text. */
function carriesPlaintextSecret(config: Config): boolean {
    const providers = (config.providers ?? []).some(
        (p) => typeof p.api_key === 'string' && p.api_key.trim() !== '' && p.api_key !== MASKED_SECRET,
    );
    const mcp = (config.mcp_servers ?? []).some((s) =>
        (s.headers ?? []).some((h) => typeof h.value === 'string' && h.value.trim() !== '' && h.value !== MASKED_SECRET),
    );
    return providers || mcp;
}

/** updateConfig sends a partial update — only the changed fields — and queues it when offline. */
export async function updateConfig(config: Config): Promise<Config> {
    if (getOfflineStatus()) {
        // The queue is persisted, so a key queued here outlives the tab and the
        // session. Everything else about the save still queues; stripping the key
        // from the queued body instead would quietly lose what the person typed.
        if (carriesPlaintextSecret(config)) {
            throw new Error(t('api.updateConfigOfflineKey'));
        }
        return await queueWrite('updateConfig', { config }, config);
    }
    return updateConfigRaw(config);
}

/** setUpdateCheckConsent answers the release-check question outside the Settings form (the first-run prompt does). A partial
 *  body: PUT /api/config writes only the fields it names. */
export async function setUpdateCheckConsent(enabled: boolean): Promise<void> {
    await updateConfig({ update_check_enabled: enabled } as Config);
}

/** testConnection sends a minimal completion request to an LLM provider, on the wire its card names. */
export async function testConnection(llamaServerUrl: string, modelName: string, apiKey?: string, iface?: ProviderInterface): Promise<{ success: boolean; message: string }> {
    const res = await apiFetch(`${API_BASE}/config/test-connection`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ llama_server_url: llamaServerUrl, model_name: modelName, api_key: apiKey, interface: iface }),
    });
    if (!res.ok) throw await apiError(res, t('api.testConnection'));
    return res.json();
}

/** fetchModels reads an LLM provider's model list from the endpoint its wire keeps it behind. */
export async function fetchModels(llamaServerUrl: string, apiKey?: string, iface?: ProviderInterface): Promise<{ models: Array<{ name: string; context_window?: number }>; error?: string }> {
    const res = await apiFetch(`${API_BASE}/config/fetch-models`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ llama_server_url: llamaServerUrl, api_key: apiKey, interface: iface }),
    });
    if (!res.ok) throw await apiError(res, t('api.fetchModels'));
    return res.json();
}


