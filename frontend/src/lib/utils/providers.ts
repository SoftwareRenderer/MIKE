import type { Config, Provider } from '$lib/types';
import { isAgentProvider, AGENT_URL_PREFIX } from '$lib/types';
import { t } from '$lib/i18n';

/** ResolvedPair is a resolved provider/model pair: the provider, the selected model name, and its URL. */
export interface ResolvedPair {
    provider: Provider | null;
    modelName: string;
    url: string;
}

export function getModelName(m: string | { name: string; reasoning_effort?: string }): string {
    return typeof m === 'string' ? m : m.name;
}

/** displayModelName drops the leading "orgname/" from a namespaced model name, for the compact
 * labels of the task view selector. */
export function displayModelName(name: string): string {
    if (!name) return name;
    const slash = name.indexOf('/');
    return slash > 0 ? name.slice(slash + 1) : name;
}

/**
 * providerRef returns the string that names a provider: an agent's name, a saved provider's ID, or the
 * uid of a provider the server has not created yet. A draft carries the browser's own uid, so the server
 * is never handed a reference it cannot resolve.
 */
export function providerRef(p: { id?: number; name?: string; kind?: string; url?: string; uid?: string }): string {
    if (p.kind === 'agent' || (p.url || '').startsWith(AGENT_URL_PREFIX)) return p.name || '';
    return p.id ? String(p.id) : (p.uid || '');
}

/**
 * resolvePair resolves one configured provider/model pair from the config. The reference is the
 * provider's stable integer ID as a string for an LLM provider, and the provider name for an agent
 * provider, whose model is its own name and always valid.
 *
 * @knipignore A pair is resolved per config shape; `resolveWorker` reads only the worker fields of one.
 */
export function resolvePair(cfg: Config | null, ref: string, modelName: string): ResolvedPair {
    if (!cfg || !ref) {
        return { provider: null, modelName: '', url: '' };
    }
    const provider = cfg.providers.find(p => {
        if (isAgentProvider(p)) return p.name === ref;
        return String(p.id) === ref || (!!ref && p.name === ref);
    }) || null;
    if (!provider) {
        return { provider: null, modelName: '', url: '' };
    }
    // An agent provider has no model list; its model is its name.
    if (isAgentProvider(provider)) {
        return { provider, modelName: provider.name || '', url: provider.url };
    }
    if (!modelName) {
        return { provider: null, modelName: '', url: '' };
    }
    return { provider, modelName, url: provider.url };
}

/**
 * reselectProvider returns what a provider selector should hold once the provider **list** has changed —
 * the case an open task chat hits when an agent extension is installed or removed while it is looking at
 * the config (`agent://<name>` rows appear and disappear with the enabled extensions).
 *
 * The current selection wins whenever its provider is still offered; a task's own model and a choice the
 * user just made are not the caller's to override. Otherwise the configured worker pair wins, then the
 * first provider that has a model at all. `null` means "leave the selection exactly as it is".
 */
export function reselectProvider(
    cfg: Config | null,
    providers: Provider[],
    currentUrl: string,
    currentModel: string,
): { url: string; model: string } | null {
    if (!cfg || providers.length === 0) return null;
    if (currentModel && currentUrl && providers.some(p => p.url === currentUrl)) return null;
    const worker = resolveWorker(cfg);
    if (worker.provider && worker.modelName) return { url: worker.url, model: worker.modelName };
    const first = providers.find(p => (p.models?.length ?? 0) > 0);
    return first ? { url: first.url, model: getModelName(first.models[0]) } : null;
}

export function resolveWorker(cfg: Config | null): ResolvedPair {
    if (!cfg) return { provider: null, modelName: '', url: '' };
    return resolvePair(cfg, cfg.worker_provider, cfg.worker_model);
}

/**
 * effectiveModel returns the provider URL and model one task runs on: its own when set, otherwise
 * the worker default. A subtask inherits from the worker configuration and never from the task above it,
 * so a comparison between a subtask and its parent resolves both sides rather than diffing two fields.
 */
export function effectiveModel(
    task: { llama_server_url?: string; model_name?: string } | undefined,
    cfg: Config | null,
): { url: string; model: string } {
    const worker = resolveWorker(cfg);
    return { url: task?.llama_server_url || worker.url, model: task?.model_name || worker.modelName };
}

/** DisplayableProvider is the subset of provider fields a display name is derived from. */
export interface DisplayableProvider {
    name?: string;
    url: string;
    kind?: string;
    display_name?: string;
}

/**
 * extractDomain returns the registrable domain of a hostname, without its subdomain
 * (api.example.com → example.com).
 *
 * @knipignore The rule is asserted per host, including the hosts with no subdomain to drop.
 */
export function extractDomain(host: string): string {
    // An IPv6 host carries ':', and IPv4, localhost and bare hosts have no subdomain to drop.
    if (host === 'localhost' || host.includes(':') || /^\d{1,3}(\.\d{1,3}){3}$/.test(host)) return host;
    const parts = host.split('.');
    if (parts.length <= 2) return host;
    return parts.slice(-2).join('.');
}

/**
 * getProviderDisplayName derives a provider's display name on every call; a display name is never
 * cached. An agent provider shows its manifest name. An LLM provider shows its hostname, unchanged in
 * case, and keeps the subdomain only where several providers share one registrable domain, which is what
 * tells them apart.
 */
export function getProviderDisplayName(provider: DisplayableProvider, allProviders: DisplayableProvider[]): string {
    if (isAgentProvider(provider)) {
        return provider.display_name || provider.name || t('settings.provider.agentFallback');
    }
    const url = (provider.url || '').trim();
    if (!url) return provider.name || t('settings.provider.providerFallback');
    try {
        const u = new URL(url);
        const host = u.hostname;
        const defaultPort = u.protocol === 'https:' ? '443' : '80';
        const port = u.port || defaultPort;
        const domain = extractDomain(host);
        const sameDomainCount = allProviders.filter(other => {
            try { return extractDomain(new URL(other.url).hostname) === domain; }
            catch { return false; }
        }).length;
        const displayHost = sameDomainCount > 1 ? host : domain;
        // The default port is left out of the heading.
        return port === defaultPort ? displayHost : `${displayHost}:${port}`;
    } catch {
        return provider.name || t('settings.provider.providerFallback');
    }
}
