/**
 * `init_repo` is the only field that asks this server to write a project's folder, and the only way a row
 * comes to carry the grant that lets the Remove dialog delete it. A body that lost the field would add the
 * project from a folder that does not exist. The server side is
 * `backend/api/project_init_folder_test.go`.
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

/** What `$lib/storage` would have written to IndexedDB. */
const persisted = vi.hoisted(() => ({ queue: null as unknown[] | null }));

vi.mock('$lib/storage', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/storage')>();
    return {
        ...actual,
        loadQueue: async () => persisted.queue ?? [],
        updateQueue: async (change: (held: unknown[]) => unknown[]) => {
            persisted.queue = change(persisted.queue ?? []);
            return persisted.queue as unknown[];
        },
    };
});

import { createProject, createProjectFolder } from '$lib/api/projects';
import { setOfflineStatus, clearQueue } from '$lib/api/queue';

const ROW = { id: 'new-repo', name: 'new-repo', path: '/home/operator/new-repo', initialized: true };

function stubFetch() {
    const calls: any[][] = [];
    (globalThis as any).fetch = vi.fn(async (url: any, init?: any) => {
        if (typeof url === 'string' && url.includes('/api/auth/session')) {
            return { ok: true, status: 200, json: async () => ({ authenticated: true, csrf_token: 'tok' }) };
        }
        calls.push([url, init]);
        return { ok: true, status: 201, json: async () => ROW };
    });
    return calls;
}

function held(): Array<{ type: string; params: any }> {
    return (persisted.queue ?? []) as Array<{ type: string; params: any }>;
}

beforeEach(() => {
    setOfflineStatus(false);
    persisted.queue = null;
    clearQueue();
});

afterEach(() => {
    setOfflineStatus(false);
    vi.unstubAllGlobals();
});

describe('createProjectFolder', () => {
    it('asks the server to write the folder, and answers with the row it wrote', async () => {
        const calls = stubFetch();

        const created = await createProjectFolder('/home/operator/new-repo', true);

        expect(created).toEqual(ROW);
        expect(calls).toHaveLength(1);
        const [url, init] = calls[0];
        expect(url).toBe('/api/projects');
        expect(init.method).toBe('POST');
        expect(JSON.parse(init.body)).toEqual({
            path: '/home/operator/new-repo',
            sandbox_enabled: true,
            sandbox_network_isolation: true,
            init_repo: true,
        });
    });

    it('keeps the ask when the write waits for the connection to return', async () => {
        stubFetch();
        setOfflineStatus(true);

        await createProjectFolder('/home/operator/new-repo', false);

        const actions = held();
        expect(actions).toHaveLength(1);
        expect(actions[0].type).toBe('createProject');
        expect(actions[0].params.initRepo).toBe(true);
    });
});

describe('createProject', () => {
    it('asks for no folder it did not write', async () => {
        const calls = stubFetch();

        await createProject('/srv/checkout', false);

        const [url, init] = calls[0];
        expect(url).toBe('/api/projects');
        expect(JSON.parse(init.body)).toEqual({ path: '/srv/checkout', sandbox_enabled: false });
    });
});
