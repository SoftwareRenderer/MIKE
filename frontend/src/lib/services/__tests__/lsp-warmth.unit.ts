import { beforeEach, describe, expect, it, vi } from 'vitest';

// The contract warmth owes gopls: the load rides the `didOpen`, and the warm copy is closed on the way
// out. Everything the service touches is a double here.

const didOpen = vi.fn();
const didClose = vi.fn();
const disconnect = vi.fn();
const release = vi.fn();
const order: string[] = [];

vi.mock('@codemirror/lsp-client', () => ({
    LSPClient: class {
        initializing = Promise.resolve(null);
        connect() {
            return { initializing: this.initializing };
        }
        disconnect() {
            order.push('disconnect');
            disconnect();
        }
        notification(method: string, params: unknown) {
            if (method === 'textDocument/didOpen') {
                order.push('didOpen');
                didOpen(params);
            } else {
                order.push('didClose');
                didClose(params);
            }
        }
    },
}));

const listing = vi.fn();
const read = vi.fn();
vi.mock('$lib/api/fs', () => ({
    listFsDirectory: (p: unknown) => listing(p),
    readFsFile: (p: unknown) => read(p),
}));

vi.mock('$lib/utils/lsp-connection-manager', () => ({
    isLSPAvailable: (file: string) => file.endsWith('.go'),
    requestLSPChannel: async () => ({
        release() {
            order.push('release');
            release();
        },
    }),
}));

vi.mock('$lib/utils/lsp-client-config', () => ({
    lspClientConfig: (options: unknown) => options,
}));

vi.mock('$lib/utils/editor-language', () => ({
    resolveFile: () => ({ languageId: 'go' }),
}));

vi.mock('$lib/utils/path', () => ({
    sandboxMountFromPath: () => '/mnt/never-used',
}));

describe('warmWorkspace', () => {
    beforeEach(() => {
        didOpen.mockClear();
        didClose.mockClear();
        disconnect.mockClear();
        release.mockClear();
        listing.mockClear();
        read.mockClear();
        order.length = 0;
    });

    it('opens one representative document so the server starts its load', async () => {
        vi.resetModules();
        listing.mockResolvedValue({ entries: [{ path: '/repo/main.go', isDir: false }, { path: '/repo/README.md', isDir: false }] });
        read.mockResolvedValue({ content: 'package main\n' });
        const { warmWorkspace } = await import('../lsp-warmth.ts');

        const releaseBoard = warmWorkspace({ projectId: 'p1', projectPath: '/repo' });
        await vi.waitFor(() => expect(didOpen).toHaveBeenCalled());

        expect(read).toHaveBeenCalledWith({ path: '/repo/main.go', project: 'p1', task: undefined });
        expect(didOpen).toHaveBeenCalledWith({
            textDocument: { uri: 'file:///repo/main.go', languageId: 'go', version: 1, text: 'package main\n' },
        });

        // The way out closes the warm copy before the channel goes.
        order.length = 0;
        didClose.mockClear();
        disconnect.mockClear();
        release.mockClear();
        releaseBoard();
        expect(order).toEqual(['didClose', 'disconnect', 'release']);
        expect(didClose).toHaveBeenCalledWith({ textDocument: { uri: 'file:///repo/main.go' } });
    });

    it('keeps the booted server when the representative cannot be read', async () => {
        vi.resetModules();
        listing.mockResolvedValue({ entries: [{ path: '/big/svc.go', isDir: false }] });
        read.mockRejectedValue(Object.assign(new Error('too large'), { status: 413 }));
        const { warmWorkspace } = await import('../lsp-warmth.ts');

        const releaseBoard = warmWorkspace({ projectId: 'p2', projectPath: '/big' });
        await vi.waitFor(() => expect(listing).toHaveBeenCalled());
        await vi.waitFor(() => expect(read).toHaveBeenCalled());
        releaseBoard();
        await vi.waitFor(() => expect(disconnect).toHaveBeenCalled());

        expect(didOpen).not.toHaveBeenCalled();
        expect(didClose).not.toHaveBeenCalled();
        expect(release).toHaveBeenCalled();
    });
});
