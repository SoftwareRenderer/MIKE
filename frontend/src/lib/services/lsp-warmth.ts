/**
 * Background warm-up for the language servers a project's own files would need. gopls starts loading a
 * project at `initialize`, so a channel that only subscribes and initializes takes the package load out of
 * the first hover's critical path.
 *
 * Nothing awaits a warm-up and nothing about it reaches the screen. A warm-up that fails leaves the editor's
 * own connect to do the work and report the fault; a warm-up nobody used gives its channel back, so the
 * reference count underneath still decides when the server is left to idle out. The mechanism and its
 * measurements: `docs/lsp-transport.md`.
 */
import { LSPClient } from '@codemirror/lsp-client';
import { listFsDirectory } from '$lib/api/fs';
import { isLSPAvailable, requestLSPChannel, type VirtualTransport } from '$lib/utils/lsp-connection-manager';
import { lspClientConfig } from '$lib/utils/lsp-client-config';
import { sandboxMountFromPath } from '$lib/utils/path';

/** One warm channel per (workspace, language). The second Go file of a project asks for nothing. */
interface WarmChannel {
    holders: number;
    /** Set once the connect has landed. A release before that only marks the record, and the connect gives
     *  the channel back as soon as it arrives. */
    client: LSPClient | null;
    transport: VirtualTransport | null;
    givenUp: boolean;
}

const warm = new Map<string, WarmChannel>();

/** hostPath names a listed file the way its language server knows it: a sandboxed project's listing names
 *  the container's mount, and the server is rooted at the host checkout beside it. */
function hostPath(projectPath: string, listed: string): string {
    const prefix = `${sandboxMountFromPath(projectPath)}/`;
    return listed.startsWith(prefix) ? `${projectPath}/${listed.slice(prefix.length)}` : listed;
}

function giveBack(channel: WarmChannel): void {
    // `disconnect` drops this client's subscription and sends no `shutdown`: the editor that opens a file of
    // this language takes the same server, and asking it to stop would make the next hover start over.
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

/** openChannel connects the client behind `key`. It is never awaited: the `initialize` it sends is the
 *  whole point, and a server that will not answer is the editor's problem to report, not this one's. */
async function openChannel(workspace: string, file: string, key: string): Promise<void> {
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
                // No editor features: a warm channel opens no document and shows nothing.
                extensions: [],
                rootUri: `file://${workspace}`,
                getFile: () => file,
                onMessage: () => {},
            }),
        );
        channel.client = client;
        channel.transport = transport;
        await client.connect(transport).initializing;
    } catch {
        if (warm.get(key) === channel) warm.delete(key);
    }
}

/**
 * warmWorkspace lists the project's root and starts one server per language its own top-level files use.
 * The listing is the point: a server is started for a language this project has, not for every language an
 * installed extension happens to claim.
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
            const firstOfFile = new Map<string, string>();
            for (const entry of listing.entries) {
                if (entry.isDir) continue;
                const file = hostPath(projectPath, entry.path);
                if (!isLSPAvailable(file)) continue;
                const suffix = file.slice(file.lastIndexOf('.') + 1).toLowerCase();
                if (firstOfFile.has(suffix)) continue;
                firstOfFile.set(suffix, file);
                const key = `${projectPath}\u0000${suffix}`;
                let channel = warm.get(key);
                if (!channel) {
                    channel = { holders: 0, client: null, transport: null, givenUp: false };
                    warm.set(key, channel);
                    openChannel(projectPath, file, key);
                }
                channel.holders++;
                const mine = channel;
                held.push(() => releaseChannel(key, mine));
            }
        })
        .catch(() => {
            // The listing is on the warm-up's own account, so it costs a head start and nothing asked for.
        });

    return () => {
        closed = true;
        for (const release of held) release();
        held.length = 0;
    };
}
