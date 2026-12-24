import type { Board, CloneFailureInfo, Project, ProjectCounts, ProjectStats, ProjectUpdates } from '../types';
import { API_BASE, apiFetch, apiFetchWithin, apiError, csrfHeaders, readEventStream } from './helpers';
import { RECOVERY_READ_TIMEOUT_MS } from '$lib/constants';
import {
    getOfflineStatus,
    enqueueAction,
    queueWrite,
} from './queue';
import {
    createProjectRaw,
    updateProjectRaw,
    deleteProjectRaw,
    resetProjectStatsRaw,
    type ProjectDeletion,
} from './raw/projects';
import { setBoardCache, getBoardCache, boardCacheKey } from '../storage';
import { markCached } from './cache';
import { repoNameFromGitUrl } from '../utils/repo-name';
import { gitUrlCarriesCredentials } from '../utils/git-url';
import { t } from '$lib/i18n';

/** getCachedProjects answers the projects list as this browser last saw it, marked as cached data. `null` when nothing is mirrored. */
export async function getCachedProjects(): Promise<Project[] | null> {
    const cached = await getBoardCache<Project[]>('projects');
    return cached ? markCached(cached) : null;
}

/** getProjects reads every project, and falls back to the cached copy when the read fails. It
 *  always tries the network first. */
export async function getProjects(): Promise<Project[]> {
    try {
        const res = await apiFetch(`${API_BASE}/projects`);
        if (!res.ok) throw await apiError(res, t('api.fetchProjects'));
        const data = await res.json();
        // The mirror is written for later; a write that fails costs this read nothing.
        setBoardCache('projects', data).catch(() => {});
        return data;
    } catch (e) {
        const cached = await getCachedProjects();
        if (cached) return cached;
        throw e;
    }
}

export async function getProject(id: string): Promise<Project> {
    const res = await apiFetch(`${API_BASE}/projects/${id}`);
    if (!res.ok) throw await apiError(res, t('api.fetchProject'));
    return res.json();
}

/** getProjectCounts answers each project's task count per column. */
export async function getProjectCounts(): Promise<Record<string, ProjectCounts>> {
    const res = await apiFetch(`${API_BASE}/projects/counts`);
    if (!res.ok) throw await apiError(res, t('api.fetchProjectCounts'));
    return res.json();
}

/** getProjectStats answers one project's token counts and costs. */
export async function getProjectStats(projectId: string): Promise<ProjectStats> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/stats`);
    if (!res.ok) throw await apiError(res, t('api.fetchProjectStats'));
    return res.json();
}

/** resetProjectStats clears one model's usage in one project. Queued when offline. */
export async function resetProjectStats(projectId: string, modelName: string, providerName?: string): Promise<void> {
    if (getOfflineStatus()) {
        await enqueueAction({ type: 'resetProjectStats', params: { projectId, modelName, providerName } });
        return;
    }
    return resetProjectStatsRaw(projectId, modelName, providerName);
}

/** createProject adds a project at a filesystem path, or from a git repository. Queued when offline. */
export async function createProject(path: string, sandboxEnabled = false, gitUrl?: string): Promise<Project> {
    if (getOfflineStatus()) {
        refuseQueuedGitCredentials(gitUrl);
        return await queueWrite('createProject', { path, sandboxEnabled, gitUrl }, {
            id: '', name: path, path, sandbox_enabled: sandboxEnabled,
            created_at: new Date().toISOString(), updated_at: new Date().toISOString(),
        } as Project);
    }
    return createProjectRaw(path, sandboxEnabled, gitUrl);
}

/**
 * createProjectFolder adds a project whose folder the server writes: `git init`, the README and the first
 * commit, in a folder that is absent or empty. The row it answers with carries the grant that lets the
 * Remove dialog delete that folder. Queued when offline.
 */
export async function createProjectFolder(path: string, sandboxEnabled = false): Promise<Project> {
    if (getOfflineStatus()) {
        return await queueWrite('createProject', { path, sandboxEnabled, initRepo: true }, {
            id: '', name: path, path, sandbox_enabled: sandboxEnabled,
            created_at: new Date().toISOString(), updated_at: new Date().toISOString(),
        } as Project);
    }
    return createProjectRaw(path, sandboxEnabled, undefined, true);
}

/**
 * refuseQueuedGitCredentials refuses a clone URL that carries a credential while offline, and
 * never strips it. The queue is persisted, so a queued URL is an access token in IndexedDB after
 * the tab closes — the same reasoning that refuses to queue a provider key (`updateConfig`).
 * Stripping the userinfo instead would queue a URL that clones something else, a public repository
 * of the same name or nothing, which is the quiet failure the key refusal exists to avoid.
 */
function refuseQueuedGitCredentials(gitUrl?: string): void {
    if (gitUrl && gitUrlCarriesCredentials(gitUrl)) {
        throw new Error(t('api.queueGitCredentials'));
    }
}

type CloneEvent =
    | { type: 'status'; message: string }
    | { type: 'progress'; percent: number; received_bytes?: number; bytes_per_second?: number }
    | { type: 'done'; project: Project }
    | { type: 'error'; message: string; detail: string };

type CloneUpdate = { percent?: number; receivedBytes?: number; bytesPerSecond?: number; status?: string };

/** CloneFailure is a clone that stopped: `detail` is git's own output kept as lines, which a flattened sentence loses. */
export class CloneFailure extends Error implements CloneFailureInfo {
    readonly detail: string;

    constructor(message: string, detail: string) {
        super(message);
        this.name = 'CloneFailure';
        this.detail = detail;
    }
}

function optionalCloneMeasurement(value: unknown): number | undefined {
    return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : undefined;
}

// parseCloneEvent parses one clone SSE frame; invalid or unknown frames return null.
function parseCloneEvent(data: string): CloneEvent | null {
    if (!data.startsWith('{')) return null;
    try {
        const obj = JSON.parse(data) as Record<string, unknown>;
        switch (obj.type) {
            case 'status':
                return { type: 'status', message: String(obj.message ?? '') };
            case 'progress':
                return {
                    type: 'progress',
                    percent: Number(obj.percent ?? 0),
                    received_bytes: optionalCloneMeasurement(obj.received_bytes),
                    bytes_per_second: optionalCloneMeasurement(obj.bytes_per_second),
                };
            case 'done':
                return { type: 'done', project: obj.project as Project };
            case 'error':
                return { type: 'error', message: String(obj.message ?? t('api.cloneFailed')), detail: String(obj.detail ?? '') };
            default:
                return null;
        }
    } catch {
        return null;
    }
}

// cloneProject reports stream updates online and queues offline clones for synchronous creation.
export async function cloneProject(
    targetDir: string,
    gitUrl: string,
    sandboxEnabled: boolean,
    onUpdate?: (update: CloneUpdate) => void,
): Promise<Project> {
    if (getOfflineStatus()) {
        refuseQueuedGitCredentials(gitUrl);
        return await queueWrite('createProject', { path: targetDir, sandboxEnabled, gitUrl }, {
            id: '', name: repoNameFromGitUrl(gitUrl), path: targetDir, sandbox_enabled: sandboxEnabled,
            created_at: new Date().toISOString(), updated_at: new Date().toISOString(),
        } as Project);
    }
    return cloneProjectRaw(targetDir, gitUrl, sandboxEnabled, onUpdate);
}

async function cloneProjectRaw(
    targetDir: string,
    gitUrl: string,
    sandboxEnabled: boolean,
    onUpdate?: (update: CloneUpdate) => void,
): Promise<Project> {
    const headers = await csrfHeaders({ 'Content-Type': 'application/json' });

    const body: Record<string, unknown> = {
        path: targetDir,
        git_url: gitUrl,
        sandbox_enabled: sandboxEnabled,
    };
    if (sandboxEnabled) {
        body.sandbox_network_isolation = true;
    }

    const res = await fetch(`${API_BASE}/projects/clone`, {
        method: 'POST',
        credentials: 'include',
        headers,
        body: JSON.stringify(body),
    });
    if (!res.ok) {
        // Early failures (bad body, missing git_url) arrive as plain JSON.
        throw await apiError(res, t('api.cloneProject'));
    }

    let project: Project | null = null;
    let failure: CloneFailure | null = null;

    for await (const frame of readEventStream(res)) {
        const event = parseCloneEvent(frame.data);
        if (!event) continue;
        if (event.type === 'progress') {
            const update: CloneUpdate = { percent: event.percent };
            if (event.received_bytes !== undefined) update.receivedBytes = event.received_bytes;
            if (event.bytes_per_second !== undefined) update.bytesPerSecond = event.bytes_per_second;
            onUpdate?.(update);
        } else if (event.type === 'status') {
            if (event.message) onUpdate?.({ status: event.message });
        } else if (event.type === 'done') {
            project = event.project;
        } else if (event.type === 'error') {
            failure = new CloneFailure(event.message, event.detail);
        }
    }

    if (failure) throw failure;
    if (!project) throw new Error(t('api.cloneCompletedWithoutResult'));
    return project;
}

/** updateProject writes a project's name or sandbox settings. Queued when offline, except a write that
 * carries the project's GitHub token, which a persisted queue may never hold. */
export async function updateProject(id: string, updates: ProjectUpdates): Promise<Project> {
    if (getOfflineStatus()) {
        refuseQueuedSecret(updates);
        return await queueWrite('updateProject', { id, updates }, { id, ...updates } as Project);
    }
    return updateProjectRaw(id, updates);
}

/**
 * refuseQueuedSecret refuses an offline project write that sends a plaintext GitHub token, and sends nothing
 * else instead. The offline queue is persisted, so a queued token is a credential left in this browser's
 * storage after the tab closes — the same reasoning that refuses a clone URL carrying credentials. Dropping
 * the token and queueing the rest would save the two toggles without the credential that makes one of them
 * do something.
 */
function refuseQueuedSecret(updates: ProjectUpdates): void {
    if (updates.github_token) throw new Error(t('api.queueGithubToken'));
}

/**
 * deleteProject deletes a project and all its tasks. Queued when offline with the folder decision attached, so the replay
 * is the request that was made and not a lesser one.
 */
export async function deleteProject(id: string, deletion?: ProjectDeletion): Promise<void> {
    if (getOfflineStatus()) {
        await enqueueAction({ type: 'deleteProject', params: { id, deletion } });
        return;
    }
    return deleteProjectRaw(id, deletion);
}


/** getBoard reads one project's board, and falls back to the cached copy when the read fails. It
 *  always tries the network first. */
export async function getBoard(projectId: string): Promise<Board> {
    try {
        const res = await apiFetchWithin(RECOVERY_READ_TIMEOUT_MS, `${API_BASE}/projects/${projectId}/board`);
        if (!res.ok) throw await apiError(res, t('api.fetchBoard'));
        const data = await res.json();
        // The mirror is written for later; a write that fails costs this read nothing.
        setBoardCache(boardCacheKey(projectId), data).catch(() => {});
        return data;
    } catch (e) {
        const cached = await getBoardCache<Board>(boardCacheKey(projectId));
        if (cached) return markCached(cached);
        throw e;
    }
}
