/**
 * Background warm-up for the language servers a project's own files would need. The workspace setup
 * load starts at the first `didOpen`, not at `initialize`, so a warm channel opens one representative
 * file and takes that load out of the first hover's critical path. The mechanism and its
 * measurements: `docs/lsp-transport.md`.
 *
 * The opened document is a warm-up, not a viewer: `FileEditor` didCloses the URI before its plugin
 * opens the current buffer, so a warm copy never outlives the disk it came from. Nothing awaits a
 * warm-up and nothing about it reaches the screen. A warm-up that fails leaves the work and the
 * report to the editor's own connect; one nobody used gives its channel back, so the reference count
 * underneath still decides when the server idles out.
 */
import { LSPClient } from '@codemirror/lsp-client';
import { listFsDirectory, readFsFile } from '$lib/api/fs';
import { isLSPAvailable, requestLSPChannel, type VirtualTransport } from '$lib/utils/lsp-connection-manager';
import { lspClientConfig } from '$lib/utils/lsp-client-config';
import { resolveFile } from '$lib/utils/editor-language';
import { sandboxMountFromPath } from '$lib/utils/path';

interface WarmChannel {
    holders: number;
    /** Set once the connect has landed. A release before that only marks the record, and the connect gives
     *  the channel back as soon as it arrives. */
    client: LSPClient | null;
    transport: VirtualTransport | null;
    givenUp: boolean;
    /** The representative document this warm-up opened; '' when it never read one. */
    openedUri: string;
}

/** One channel per (workspace, language): the second Go file of a project asks for nothing. */
const warm = new Map<string, WarmChannel>();

/** hostPath names a listed file the way its language server knows it: a sandboxed project's listing names
 *  the container's mount, and the server is rooted at the host checkout beside it. */
function hostPath(projectPath: string, listed: string): string {
    const prefix = `${sandboxMountFromPath(projectPath)}/`;
    return listed.startsWith(prefix) ? `${projectPath}/${listed.slice(prefix.length)}` : listed;
}

function giveBack(channel: WarmChannel): void {
    // didClose rides the same socket ahead of the release, and the backend's per-workspace writer keeps
    // that order. `disconnect` sends no `shutdown`: the next editor takes the same server, and a
    // stopped one would repay the boot and the load.
    if (channel.openedUri && channel.client) {
        try {
            channel.client.notification('textDocument/didClose', { textDocument: { uri: channel.openedUri } });
        } catch {
            /* the transport may already be gone; FileEditor closes URIs it did not open */
        }
    }
    channel.openedUri = '';
    channel.client?.disconnect();
    channel.transport?.release();
    channel.client = null;
    channel.transport = null;
}

function releaseChannel(key: string, channel: WarmChannel): void {
    if (channel.holders === 0) return;
    channel.holders--;
    if (channel.holders > 0) return;
    if (warm.get(key) === channel) warm.delete(key);
    channel.givenUp = true;
    giveBack(channel);
}

async function openWarmDocument(client: LSPClient, channel: WarmChannel, readPath: string, file: string, scope: { projectId: string; taskId?: string }): Promise<void> {
    const { content } = await readFsFile({ path: readPath, project: scope.projectId, task: scope.taskId });
    if (channel.givenUp) return;
    const uri = `file://${file}`;
    client.notification('textDocument/didOpen', {
        textDocument: { uri, languageId: resolveFile(file).languageId, version: 1, text: content },
    });
    channel.openedUri = uri;
}

/**
 * openChannel connects the client behind `key` and opens one representative file, so the server starts
 * its workspace load while the person is still looking at the board. It is never awaited; a server
 * that will not answer is the editor's problem to report, not this one's.
 */
async function openChannel(workspace: string, file: string, readPath: string, key: string, scope: { projectId: string; taskId?: string }): Promise<void> {
    const channel = warm.get(key);
    if (!channel || channel.givenUp) return;
    try {
        const transport = await requestLSPChannel({ workspace, filePath: file });
        if (channel.givenUp) {
            transport.release();
            return;
        }
        const client = new LSPClient(
            lspClientConfig({
                // No editor features: a warm channel opens no editor and shows nothing.
                extensions: [],
                rootUri: `file://${workspace}`,
                getFile: () => file,
                onMessage: () => {},
            }),
        );
        channel.client = client;
        channel.transport = transport;
        await client.connect(transport).initializing;
        try {
            await openWarmDocument(client, channel, readPath, file, scope);
        } catch {
            // A representative that cannot be read costs the load's head start and nothing else: the
            // container is booted, the server spawned and the handshake done.
        }
    } catch {
        if (warm.get(key) === channel) warm.delete(key);
    }
}

/**
 * warmWorkspace lists the project's root and starts one server per language its own top-level files
 * use — a language this project has, not one an installed extension merely claims. One file per
 * language is read and opened as the load's trigger.
 *
 * @returns the function that gives the channels back. Call it when the screen that asked goes away.
 */
export function warmWorkspace(scope: {
    projectId: string;
    taskId?: string;
    projectPath: string;
    /** The container root a sandboxed project is listed by. */
    containerPath?: string;
}): () => void {
    const { projectId, taskId, projectPath, containerPath } = scope;
    const root = containerPath || projectPath;
    if (!projectId || !projectPath || !root) return () => {};

    const held: (() => void)[] = [];
    let closed = false;

    listFsDirectory({ path: root, files: true, project: projectId, task: taskId })
        .then(listing => {
            if (closed) return;
            const seenSuffix = new Set<string>();
            for (const entry of listing.entries) {
                if (entry.isDir) continue;
                const file = hostPath(projectPath, entry.path);
                if (!isLSPAvailable(file)) continue;
                const suffix = file.slice(file.lastIndexOf('.') + 1).toLowerCase();
                if (seenSuffix.has(suffix)) continue;
                seenSuffix.add(suffix);
                const key = `${projectPath}\u0000${suffix}`;
                let channel = warm.get(key);
                if (!channel) {
                    channel = { holders: 0, client: null, transport: null, givenUp: false, openedUri: '' };
                    warm.set(key, channel);
                    openChannel(projectPath, file, entry.path, key, { projectId, taskId });
                }
                channel.holders++;
                const mine = channel;
                held.push(() => releaseChannel(key, mine));
            }
        })
        .catch(() => {
            // A listing that fails costs the head start; nothing was waiting on it.
        });

    return () => {
        closed = true;
        for (const release of held) release();
        held.length = 0;
    };
}
