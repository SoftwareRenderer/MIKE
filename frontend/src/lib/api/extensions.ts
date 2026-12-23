import type { Extension, ExtensionConsentRequest, Project, RegistryEntry, ExtensionUpdate, ReloadExtensionResult, Task } from '../types';
import type { ExtensionCreateSandboxOptions } from '$lib/utils/extension-create-draft';
import { API_BASE, apiFetch, apiError, csrfHeaders, readEventStream } from './helpers';
import { t } from '$lib/i18n';

/** listExtensions reads every installed extension with its runtime status. */
export async function listExtensions(): Promise<Extension[]> {
    const res = await apiFetch(`${API_BASE}/extensions`);
    if (!res.ok) throw await apiError(res, t('api.fetchExtensions'));
    return res.json();
}

// testExtensionUrl probes one address an extension's tools may send to. `config` carries the form's
// current values, so an unsaved address and an unsaved token are both tested. Never queued when
// offline: a replayed probe answers a question nobody is still asking.
export async function testExtensionUrl(
    id: string,
    body: { key: string; url: string; config?: Record<string, any> }
): Promise<ExtensionUrlProbe> {
    const res = await apiFetch(`${API_BASE}/extensions/${id}/test-url`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
    });
    if (!res.ok) throw await apiError(res, t('api.testExtensionUrl'));
    return res.json();
}

/** ExtensionUrlProbe is one address an extension's tools send to, as the dialog reports the attempt. */
export interface ExtensionUrlProbe {
    success: boolean;
    message: string;
}

/** updateExtension replaces an installed extension's row. */
export async function updateExtension(id: string, data: {
    version?: string;
    manifest?: Record<string, any>;
    config?: Record<string, any>;
    container_config?: Record<string, any>;
    sandbox_config?: Record<string, any>;
}): Promise<Extension> {
    const res = await apiFetch(`${API_BASE}/extensions/${id}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(data),
    });
    if (!res.ok) throw await apiError(res, t('api.updateExtension'));
    return res.json();
}

/** deleteExtension removes an installed extension's row and destroys its sandbox. */
export async function deleteExtension(id: string): Promise<DeleteExtensionResult> {
    const res = await apiFetch(`${API_BASE}/extensions/${id}`, {
        method: 'DELETE',
    });
    if (!res.ok) throw await apiError(res, t('api.deleteExtension'));
    return (await res.json().catch(() => ({}))) as DeleteExtensionResult;
}

/** DeleteExtensionResult is the deletion's answer. `leftover` is set when the extension row was
 * deleted but its materialized files could not be removed. Those files remain served and offered
 * for install, and no other screen displays them. */
export interface DeleteExtensionResult {
    status?: string;
    leftover?: string;
}

/** setExtensionEnabled enables or disables one extension. */
export async function setExtensionEnabled(id: string, enabled: boolean): Promise<Extension> {
    const res = await apiFetch(`${API_BASE}/extensions/${id}/enabled`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled }),
    });
    if (!res.ok) throw await apiError(res, t('api.updateExtensionEnabledState'));
    return res.json();
}

/**
 * setDependencyCache grants (or revokes, with an empty path) the one host directory an extension's language server
 * reads its resolved dependencies from. An empty string is a real value here — it means revoke —
 * which is why this is its own call rather than a field of the sandbox form.
 */
export async function setDependencyCache(id: string, hostPath: string): Promise<Extension> {
    const res = await apiFetch(`${API_BASE}/extensions/${id}/dependency-cache`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ host_path: hostPath }),
    });
    if (!res.ok) throw await apiError(res, t('api.updateDependencyDirectory'));
    return res.json();
}

/** setAgentMount writes the host folders a person approved for an agent extension; an empty list clears the approval. */
export async function setAgentMount(
    id: string,
    mounts: { host_path: string; container_path: string; mode: string }[],
): Promise<Extension> {
    const res = await apiFetch(`${API_BASE}/extensions/${id}/agent-mount`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ mounts }),
    });
    if (!res.ok) throw await apiError(res, t('api.setAgentMount'));
    return res.json();
}

/** listLocalExtensions reads the extensions sitting in the local extensions directory. */
export async function listLocalExtensions(): Promise<RegistryEntry[]> {
    const res = await apiFetch(`${API_BASE}/extensions/local`);
    if (!res.ok) throw await apiError(res, t('api.fetchLocalExtensions'));
    return res.json();
}

export async function getRegistryIndex(): Promise<RegistryEntry[]> {
    const res = await apiFetch(`${API_BASE}/extensions/registry`);
    if (!res.ok) throw await apiError(res, t('api.fetchRegistry'));
    return res.json();
}

/** installExtension installs one registry extension; the install survives a client disconnect. */
export function installExtension(name: string): AsyncIterable<BuildProgressEvent> {
    return streamOperation('/extensions/install', { name });
}

/** installLocalExtension installs an unpublished extension from the local extensions directory. */
export function installLocalExtension(author: string, name: string): AsyncIterable<BuildProgressEvent> {
    return streamOperation('/extensions/install-local', { author, name });
}

export async function checkUpdates(): Promise<ExtensionUpdate[]> {
    const res = await apiFetch(`${API_BASE}/extensions/check-updates`);
    if (!res.ok) throw await apiError(res, t('api.checkForUpdates'));
    return res.json();
}

/** updateExtensionImage rebuilds one extension's image, detached like an install. Pass true only
 *  after the person accepts a version that can reach a new host; the server refuses that update
 *  without it. */
export function updateExtensionImage(id: string, acknowledgeNewDomains = false): AsyncIterable<BuildProgressEvent> {
    return streamOperation(`/extensions/${id}/update`, { acknowledge_new_domains: acknowledgeNewDomains });
}

/**
 * BuildProgressEvent is one progress event of an operation's SSE stream.
 *
 * @knipignore The locale-offer test builds its faked install stream from these events.
 */
export interface BuildProgressEvent {
    extension: string;
    progress: number;
    message: string;
    done: boolean;
    error?: string;
    /** The extension as it stands after the install or update, on the final `done` event. */
    result?: Extension;
}

/** streamOperation posts to a streaming endpoint and parses its SSE response; HTTP errors are thrown. A plain fetch
 * rather than `apiFetch` for the reason `streamCommitPreview` (`api/tasks.ts`) states. */
function streamOperation(path: string, body: Record<string, any>): AsyncIterable<BuildProgressEvent> {
    const url = `${API_BASE}${path}`;

    const iterator = async function* () {
        const headers = await csrfHeaders({ 'Content-Type': 'application/json' });

        const res = await fetch(url, {
            method: 'POST',
            credentials: 'include',
            headers,
            body: JSON.stringify(body),
        });
        if (!res.ok) throw await apiError(res, t('api.operationFailed'));

        // The server answers SSE; a plain body instead is reported, not parsed as frames.
        const contentType = res.headers?.get('content-type') ?? '';
        // The content type is enforced only when the header is readable; some test mocks omit it.
        if (contentType && !contentType.toLowerCase().includes('text/event-stream')) {
            const text = await res.text();
            throw new Error(
                t('api.unexpectedResponse', { path, contentType, body: text.slice(0, 200) || t('api.emptyBody') })
            );
        }

        let sawDone = false;
        for await (const frame of readEventStream(res)) {
            let event: BuildProgressEvent;
            try {
                event = JSON.parse(frame.data) as BuildProgressEvent;
            } catch {
                continue; // Skip malformed data
            }
            if (event.done) sawDone = true;
            yield event;
        }

        // A healthy SSE stream always ends with a `done` event.
        if (!sawDone) {
            throw new Error(t('api.operationEndedEarly'));
        }
    };

    return { [Symbol.asyncIterator]: iterator };
}

/**
 * scaffoldExtension creates a custom extension: the server lays down the authoring repository, the project beside it and the
 * first task, and answers with all three. A request naming no sandbox answer leaves the project isolated
 * with no capability.
 */
export async function scaffoldExtension(
    name: string,
    description: string,
    sandbox: ExtensionCreateSandboxOptions,
): Promise<{ project: Project; extension: Extension; task: Task; repository: string }> {
    const res = await apiFetch(`${API_BASE}/extensions/scaffold`, {
        method: 'POST',
        headers: await csrfHeaders({ 'Content-Type': 'application/json' }),
        body: JSON.stringify({
            name,
            description,
            sandbox_network_isolation: sandbox.networkIsolation,
            sandbox_capabilities: sandbox.capabilities,
        }),
    });
    if (!res.ok) throw await apiError(res, t('api.createExtension'));
    return res.json();
}

/**
 * reloadExtensionVersion loads one version of a development extension: a task id is that task's own bytes, no task id is the
 * repository. A failure's text is the answer, and the caller shows it verbatim — except the 409, which is
 * a question about access the person has not approved for the version, answered by pressing again with
 * the `ack` the server named.
 */
export async function reloadExtensionVersion(
    id: string,
    taskId?: string,
    ack?: string,
): Promise<ReloadExtensionResult> {
    const res = await apiFetch(`${API_BASE}/extensions/${encodeURIComponent(id)}/reload`, {
        method: 'POST',
        headers: await csrfHeaders({ 'Content-Type': 'application/json' }),
        body: JSON.stringify({
            ...(taskId ? { task_id: taskId } : {}),
            ...(ack ? { ack } : {}),
        }),
    });
    if (res.status === 409) {
        const answer = (await res.json().catch(() => null)) as ExtensionConsentRequest | null;
        if (answer && answer.consent_required === true && answer.fingerprint) {
            return { status: 'consent', consent: answer };
        }
        throw new Error(t('api.reloadExtension'));
    }
    if (!res.ok) throw await apiError(res, t('api.reloadExtension'));
    return { status: 'loaded', extension: await res.json() };
}
