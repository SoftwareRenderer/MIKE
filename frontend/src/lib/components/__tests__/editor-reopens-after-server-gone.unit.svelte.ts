// @vitest-environment jsdom
// The recovery an operator would otherwise do by hand: the backend says this channel has no language
// server, and the editor opens its file on another one. A workspace exists only where a subscribe and an
// initialize created it, so a second channel is the only way back — and the shared socket, which stays
// open, can never be the signal. docs/lsp-transport.md
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, act } from '@testing-library/svelte';

vi.mock('svelte', async (importOriginal) => {
    const svelte = await importOriginal<typeof import('svelte')>();
    return {
        ...svelte,
        onMount: (cb: () => void | Promise<void>) => { void Promise.resolve().then(cb); },
    };
});

const readFsFile = vi.fn();

vi.mock('$lib/api', async (importOriginal) => {
    const real = await importOriginal<typeof import('$lib/api')>();
    return { ...real, readFsFile: (params: { path: string }) => readFsFile(params) };
});

vi.mock('$lib/stores', () => ({
    appStore: { config: {} },
    dialogStore: { showToast: () => {} },
}));

vi.mock('$lib/storage', () => ({
    getEditorDraft: () => Promise.resolve(null),
    setEditorDraft: () => Promise.resolve(),
    clearEditorDraft: () => Promise.resolve(),
    loadEditorHistory: () => Promise.resolve(null),
    saveEditorHistory: () => Promise.resolve(),
    loadAppSetting: () => Promise.resolve(false),
    saveAppSetting: () => Promise.resolve(),
}));

/** Every channel the editor asked the shared manager for, with the callbacks it was given. */
const channels: Array<{
    workspace: string;
    file: string;
    onReady?: () => void;
    onServerGone?: () => void;
    onDisconnected?: () => void;
}> = [];

/** What each channel was sent, so a test can answer the initialize it carried. */
const sent: string[][] = [];
/** Which channels the editor handed back. */
const released: number[] = [];
/** Where the manager delivers an answer for a channel. */
const reply: Array<(frame: string) => void> = [];

vi.mock('$lib/utils/lsp-connection-manager', () => ({
    isLSPAvailable: () => true,
    serverBusy: () => '',
    onServerBusyChange: () => () => {},
    createLSPNotificationHandlers: () => ({}),
    requestLSPChannel: (options: {
        workspace: string;
        file: string;
        onReady?: () => void;
        onServerGone?: () => void;
        onDisconnected?: () => void;
    }) => {
        const index = channels.push({ ...options }) - 1;
        sent.push([]);
        const transport = {
            send: (msg: string) => {
                sent[index].push(msg);
                // What the backend does for the first `initialized` of a channel: it answers it with
                // `$/lspReady`, which is what ends the editor's wait for its server.
                if (msg.includes('"initialized"')) options.onReady?.();
            },
            subscribe: (fn: (value: string) => void) => { reply[index] = fn; },
            unsubscribe: () => {},
            release: () => { released.push(index); },
        };
        return Promise.resolve(transport);
    },
}));

import FileEditor from '$lib/components/FileEditor.svelte';

/** The id of the initialize one channel was asked to send. */
function initializeId(channel: number): string {
    const frame = sent[channel].find((m) => m.includes('"initialize"'));
    expect(frame, 'the editor never sent its initialize').toBeDefined();
    return String(JSON.parse(frame!).id);
}

async function openEditor(): Promise<void> {
    readFsFile.mockResolvedValue({ content: 'package main\n' });
    render(FileEditor, {
        props: {
            projectId: 'p1',
            projectPath: '/repo',
            taskId: 't1',
            filePath: '/repo/main.go',
            targetLine: 0,
            onClose: () => {},
        },
    });
    await act(async () => { await vi.advanceTimersByTimeAsync(100); });
}

/** The editor is connected when its initialize is answered, which is what ends `lspConnecting`. */
async function answerInitialize(channel: number): Promise<void> {
    await act(async () => {
        reply[channel](JSON.stringify({ jsonrpc: '2.0', id: initializeId(channel), result: { capabilities: {} } }));
        await vi.advanceTimersByTimeAsync(100);
    });
}

beforeEach(() => {
    vi.useFakeTimers();
    channels.length = 0;
    sent.length = 0;
    reply.length = 0;
    released.length = 0;
    readFsFile.mockReset();
});

afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
});

describe('an editor whose language server went away', () => {
    it('opens its file on another one, which is the only thing that starts a server again', async () => {
        await openEditor();
        expect(channels).toHaveLength(1);
        await answerInitialize(0);

        // The backend's refusal: this channel has no language server behind it.
        await act(async () => {
            channels[0].onServerGone?.();
            await vi.advanceTimersByTimeAsync(100);
        });

        expect(channels.length, 'the editor kept the dead channel').toBe(2);
        // The dead channel is handed back, not left held.
        expect(released).toContain(0);
        // The new channel asks for the same file, so its didOpen gives the new server the buffer.
        expect(channels[1].file).toBe(channels[0].file);
    });

    it('asks again when the next server goes too, and stops chasing after a few', async () => {
        const warned = vi.spyOn(console, 'warn').mockImplementation(() => {});
        await openEditor();
        await answerInitialize(0);

        for (let attempt = 0; attempt < 6; attempt++) {
            await act(async () => {
                channels[channels.length - 1].onServerGone?.();
                await vi.advanceTimersByTimeAsync(100);
            });
            if (channels[channels.length - 1]) await answerInitialize(channels.length - 1);
        }

        // Three recoveries, then the footer says it instead of opening a channel forever.
        expect(channels.length).toBe(1 + 3);
        // The give-up is said where a task's log is read too, so it is not mistaken for a server that is
        // still being waited for.
        expect(warned.mock.calls.flat().join('\n'))
            .toMatch(/stopped recovering the language server/);
    });

    it('leaves the file alone while its server is merely refused, which reconnecting cannot fix', async () => {
        await openEditor();
        await answerInitialize(0);

        // A refusal under another code (an initialization the server refused) opens nothing: only the gone
        // code is a server that stopped existing.
        await act(async () => {
            reply[0](JSON.stringify({ jsonrpc: '2.0', id: 99, error: { code: -32602, message: 'Invalid settings' } }));
            await vi.advanceTimersByTimeAsync(100);
        });

        expect(channels).toHaveLength(1);
    });
});
