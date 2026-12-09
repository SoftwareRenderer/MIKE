import { describe, it, expect, beforeEach, vi } from 'vitest';
import { isLSPAvailable, SharedLSPConnection } from '$lib/utils/lsp-connection-manager';
import { extensionManager } from '$lib/services/extension-manager.svelte';
import type { Extension } from '$lib/types';

/**
 * These tests drive the real routing in `SharedLSPConnection`, which reads no socket, so nothing
 * mocks a WebSocket (jsdom's is unreliable anyway). The backend handler tests cover connection
 * lifecycle.
 */

/** addMockLSPExt puts one mock LSP extension into the manager. */
function addMockLSPExt(name: string, language: string, extensions: string[]) {
    const ext: Extension = {
        id: `${name}-1`,
        name,
        version: '1.0.0',
        type: 'lsp',
        manifest: {
            display_name: name,
            description: '',
            author: 'Test',
            version: '1.0.0',
            capabilities: {
                lsp: {
                    command: name,
                    args: [],
                    // A declared file type per suffix, which is what the backend and the editor
                    // both route on.
                    file_types: extensions.map((e) => ({ extension: e, language_id: language })),
                    language,
                },
            },
        },
        config: {},
        container_config: {},
        sandbox_config: { network_isolation: true, memory_limit: 256 },
        install_source: 'manual',
        enabled: true,
        running: false,
        installed_at: new Date().toISOString(),
        built_at: new Date().toISOString(),
    };
    extensionManager.state.extensions.push(ext);
}

/**
 * The gate that decides whether the editor opens an LSP channel or keeps CodeMirror's completion,
 * read from the same declaration as the grammar and the wire id.
 */
describe('isLSPAvailable', () => {
  beforeEach(() => {
    extensionManager.state.extensions = [];
  });

  it('is false for every file while nothing is installed', () => {
    expect(isLSPAvailable('main.go')).toBe(false);
    expect(isLSPAvailable('config.toml')).toBe(false);
  });

  it('is true only for the suffixes the installed extension declares', () => {
    addMockLSPExt('gopls', 'go', ['go']);
    expect(isLSPAvailable('main.go')).toBe(true);
    expect(isLSPAvailable('config.toml')).toBe(false);
    expect(isLSPAvailable('README.md')).toBe(false);
  });

  it('covers every file type one extension owns, not just its first', () => {
    addMockLSPExt('typescript-language-server', 'typescript', ['ts', 'tsx', 'js', 'jsx', 'mjs', 'cjs']);
    for (const file of ['app.ts', 'App.tsx', 'app.js', 'app.jsx', 'app.mjs', 'app.cjs']) {
      expect(isLSPAvailable(file), file).toBe(true);
    }
  });

  it('is false for a file an extension owns but the user hid from the editor', () => {
    addMockLSPExt('gopls', 'go', ['go']);
    extensionManager.state.extensions[0].manifest.capabilities!.lsp!.editor_enabled = false;
    expect(isLSPAvailable('main.go')).toBe(false);
  });
});

interface Channel {
  id: number;
  workspace: string;
  handler: ((value: string) => void) | null;
  onServerInfo?: (name: string, version: string | null) => void;
  onReady?: () => void;
}

/**
 * dispatchMessage drives the routing in `SharedLSPConnection.dispatchMessage`. The cast is only
 * because those members are labelled private, and a connection built here is enough to reach them.
 * A copy of the routing in this file would pin nothing.
 */
function dispatchMessage(channels: Channel[], data: string): void {
  const mgr = new SharedLSPConnection();
  const internals = mgr as unknown as {
    channels: Map<number, Channel>;
    dispatchMessage(data: unknown): void;
  };
  internals.channels = new Map(channels.map((ch) => [ch.id, ch]));
  internals.dispatchMessage(data);
}

describe('LSP connection manager — message routing', () => {
  let channels: Channel[];
  let received: string[][];

  function setup(channelCount: number, workspace = '/tmp/project') {
    channels = [];
    received = [];
    for (let i = 1; i <= channelCount; i++) {
      channels.push({ id: i, workspace, handler: null });
      received.push([]);
    }
    for (let i = 0; i < channels.length; i++) {
      const idx = i;
      channels[i].handler = (msg) => received[idx].push(msg);
    }
  }

  function setupMultiWorkspace(workspaces: string[]) {
    channels = [];
    received = [];
    for (let i = 0; i < workspaces.length; i++) {
      channels.push({ id: i + 1, workspace: workspaces[i], handler: null });
      received.push([]);
    }
    for (let i = 0; i < channels.length; i++) {
      const idx = i;
      channels[i].handler = (msg) => received[idx].push(msg);
    }
  }

  describe('notifications — single workspace', () => {
    beforeEach(() => setup(3));

    it('delivers diagnostics to all channels in the same workspace', () => {
      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: 'textDocument/publishDiagnostics',
        params: { textDocument: { uri: 'file:///tmp/project/main.go' }, diagnostics: [] },
      }));

      expect(received[0]).toHaveLength(1);
      expect(received[1]).toHaveLength(1);
      expect(received[2]).toHaveLength(1);
    });

    it('broadcasts progress notifications to all channels', () => {
      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: '$/progress',
        params: { token: 'tok1', value: { kind: 'report' } },
      }));

      expect(received[0]).toHaveLength(1);
      expect(received[1]).toHaveLength(1);
      expect(received[2]).toHaveLength(1);
    });

    it('delivers non-JSON data to all channels', () => {
      dispatchMessage(channels, 'not-json');

      expect(received[0]).toHaveLength(1);
      expect(received[0][0]).toBe('not-json');
    });
  });

  describe('notifications — multi-workspace', () => {
    beforeEach(() => setupMultiWorkspace(['/tmp/project-a', '/tmp/project-b', '/tmp/project-a']));

    it.each([
      ['file:///tmp/project-a/main.go', [1, 0, 1]],
      ['file:///tmp/project-b/app.ts', [0, 1, 0]],
    ] as Array<[string, number[]]>)(
      'scopes diagnostics to the channels of the workspace the uri names (%s)',
      (uri, expected) => {
        dispatchMessage(channels, JSON.stringify({
          jsonrpc: '2.0',
          method: 'textDocument/publishDiagnostics',
          params: { textDocument: { uri }, diagnostics: [] },
        }));

        // Channels 1 and 3 are in project-a, channel 2 is in project-b.
        expect(expected.map((_count, i) => received[i].length)).toEqual(expected);
      },
    );

    it('broadcasts global notifications to all channels regardless of workspace', () => {
      // The branch is "no textDocument.uri", so any method without one takes this path —
      // `$/progress` included, which the single-workspace describe pins by name.
      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: 'window/logMessage',
        params: { type: 1, message: 'info' },
      }));

      expect(received[0]).toHaveLength(1);
      expect(received[1]).toHaveLength(1);
      expect(received[2]).toHaveLength(1);
    });
  });

  describe('response routing by _ch hint', () => {
    beforeEach(() => setup(3));

    it.each([
      [1, { items: [] }],
      [2, { items: ['a'] }],
      [3, null],
    ] as Array<[number, unknown]>)(
      'routes a response to the channel its _ch names, and to no other (channel %i)',
      (channel, result) => {
        dispatchMessage(channels, JSON.stringify({
          jsonrpc: '2.0',
          id: 1000 + channel,
          _ch: channel,
          result,
        }));

        for (let i = 0; i < channels.length; i++) {
          if (i + 1 === channel) {
            expect(received[i]).toHaveLength(1);
            const parsed = JSON.parse(received[i][0]);
            expect(parsed.id).toBe(1000 + channel);
            expect(parsed._ch).toBeUndefined(); // stripped
            expect(parsed.result).toEqual(result);
          } else {
            expect(received[i]).toHaveLength(0);
          }
        }
      },
    );

    it('drops a response for an unknown channel, and says so once', () => {
      // A dropped response looks like a server that never answered, so it is reported — once,
      // because a console full of the line hides the next one.
      const warned = vi.spyOn(console, 'warn').mockImplementation(() => {});
      for (const id of [9999, 10000]) {
        dispatchMessage(channels, JSON.stringify({ jsonrpc: '2.0', id, _ch: 99, result: {} }));
      }
      expect(received[0]).toHaveLength(0);
      expect(received[1]).toHaveLength(0);
      expect(received[2]).toHaveLength(0);
      expect(warned).toHaveBeenCalledTimes(1);
      warned.mockRestore();
    });

    it('never guesses a channel from the request id', () => {
      // The backend stamps `_ch` on every response it forwards, and ids a client numbers from 1
      // belong to no channel.
      dispatchMessage(channels, JSON.stringify({ jsonrpc: '2.0', id: 1500, result: {} }));
      expect(received[0]).toHaveLength(0);
      expect(received[1]).toHaveLength(0);
      expect(received[2]).toHaveLength(0);
    });
  });

  describe('channel lifecycle', () => {
    it('handles removed channels', () => {
      setup(3);
      channels[1].handler = null;

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: 'textDocument/publishDiagnostics',
        params: { textDocument: { uri: 'file:///tmp/project/main.go' }, diagnostics: [] },
      }));

      expect(received[0]).toHaveLength(1);
      expect(received[1]).toHaveLength(0); // removed
      expect(received[2]).toHaveLength(1);
    });
  });

  describe('error responses', () => {
    beforeEach(() => setup(2));

    it('routes error response by _ch', () => {
      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        id: 1001,
        _ch: 1,
        error: { code: -32603, message: 'Internal error' },
      }));

      expect(received[0]).toHaveLength(1);
      const parsed = JSON.parse(received[0][0]);
      expect(parsed.error).toEqual({ code: -32603, message: 'Internal error' });
      expect(received[1]).toHaveLength(0);
    });
  });

  describe('$server/lspReady notification', () => {
    beforeEach(() => setup(3));

    it('calls onReady on targeted channel when _ch hint is present', () => {
      let readyCalls: number[] = []; // channel IDs that received onReady
      for (let i = 0; i < channels.length; i++) {
        channels[i].onReady = () => readyCalls.push(channels[i].id);
      }

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: '$/lspReady',
        _ch: 2,
      }));

      expect(readyCalls).toEqual([2]); // only channel 2
    });

    it('broadcasts onReady to all channels when no _ch hint', () => {
      let readyCalls: number[] = [];
      for (let i = 0; i < channels.length; i++) {
        channels[i].onReady = () => readyCalls.push(channels[i].id);
      }

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: '$/lspReady',
      }));

      expect(readyCalls).toEqual([1, 2, 3]); // all channels
    });

    it('does not deliver $server/lspReady to handler (not a normal LSP message)', () => {
      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: '$/lspReady',
        _ch: 1,
      }));

      expect(received[0]).toHaveLength(0);
      expect(received[1]).toHaveLength(0);
      expect(received[2]).toHaveLength(0);
    });

    it('ignores onReady for unknown channel', () => {
      let readyCalls: number[] = [];
      for (let i = 0; i < channels.length; i++) {
        channels[i].onReady = () => readyCalls.push(channels[i].id);
      }

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        method: '$/lspReady',
        _ch: 99, // unknown channel
      }));

      expect(readyCalls).toEqual([]); // no channel matched
    });
  });

  describe('serverInfo extraction', () => {
    it('calls onServerInfo with server name and version from initialize response', () => {
      setup(2);
      let serverInfo: { name: string; version: string | null } | null = null;
      channels[0].onServerInfo = (name, version) => {
        serverInfo = { name, version };
      };

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        id: 1,
        _ch: 1,
        result: {
          capabilities: { completionProvider: {} },
          serverInfo: { name: 'gopls', version: 'v0.15.0' },
        },
      }));

      expect(serverInfo).toEqual({ name: 'gopls', version: 'v0.15.0' });
      expect(received[0]).toHaveLength(1);
      const parsed = JSON.parse(received[0][0]);
      expect(parsed._ch).toBeUndefined(); // _ch stripped
      expect(parsed.result.serverInfo).toEqual({ name: 'gopls', version: 'v0.15.0' });
    });

    it('calls onServerInfo with null version when not provided', () => {
      setup(1);
      let serverInfo: { name: string; version: string | null } | null = null;
      channels[0].onServerInfo = (name, version) => {
        serverInfo = { name, version };
      };

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        id: 1,
        _ch: 1,
        result: {
          capabilities: {},
          serverInfo: { name: 'ts-lsp' },
        },
      }));

      expect(serverInfo).toEqual({ name: 'ts-lsp', version: null });
    });

    it('does not call onServerInfo for non-initialize responses', () => {
      setup(1);
      let called = false;
      channels[0].onServerInfo = () => { called = true; };

      dispatchMessage(channels, JSON.stringify({
        jsonrpc: '2.0',
        id: 2,
        _ch: 1,
        result: { items: [] },
      }));

      expect(called).toBe(false);
    });
  });
});

/**
 * progressFeed drives the recording in one `SharedLSPConnection` and answers for it: the sentence a
 * waiting card would read for a file, and the two events that change it.
 */
function progressFeed(workspaces: string[]) {
  const mgr = new SharedLSPConnection();
  const internals = mgr as unknown as {
    channels: Map<number, Channel>;
    dispatchMessage(data: unknown): void;
  };
  internals.channels = new Map(
    workspaces.map((workspace, i) => [i + 1, { id: i + 1, workspace, handler: null }] as [number, Channel]),
  );
  return {
    report(value: unknown): void {
      internals.dispatchMessage(JSON.stringify({ jsonrpc: '2.0', method: '$/progress', params: { token: 'tok1', value } }));
    },
    /** What a card over this file would be told. */
    sentenceFor: (file: string): string => mgr.busyReport(`file://${file}`),
    /** The socket falling over, which is how a report goes missing without an `end`. */
    dropSocket(): void {
      mgr.close();
    },
    watch: (fn: () => void): (() => void) => mgr.watchBusy(fn),
  };
}

describe('the server report a waiting card reads', () => {
  it('quotes the server while it works', () => {
    const feed = progressFeed(['/tmp/project']);
    feed.report({ kind: 'begin', title: 'Packages', message: 'Loading packages...' });
    expect(feed.sentenceFor('/tmp/project/main.go')).toBe('Loading packages...');
  });

  it('takes the title when the message is blank', () => {
    const feed = progressFeed(['/tmp/project']);
    feed.report({ kind: 'report', title: 'Indexing', message: '   ' });
    expect(feed.sentenceFor('/tmp/project/main.go')).toBe('Indexing');
  });

  it('has nothing to say once the server says it ended', () => {
    const feed = progressFeed(['/tmp/project']);
    feed.report({ kind: 'begin', message: 'Loading packages...' });
    feed.report({ kind: 'end' });
    expect(feed.sentenceFor('/tmp/project/main.go')).toBe('');
  });

  it('has nothing to say after a socket drop, which may have missed the end', () => {
    const feed = progressFeed(['/tmp/project']);
    feed.report({ kind: 'begin', message: 'Loading packages...' });
    feed.dropSocket();
    expect(feed.sentenceFor('/tmp/project/main.go')).toBe('');
  });

  it('has nothing to say about a document no channel of this socket owns', () => {
    const feed = progressFeed(['/tmp/project']);
    feed.report({ kind: 'begin', message: 'Loading packages...' });
    expect(feed.sentenceFor('/tmp/other/main.go')).toBe('');
  });

  it('wakes a watcher only when the sentence changes', () => {
    const feed = progressFeed(['/tmp/project']);
    let wakes = 0;
    const stop = feed.watch(() => wakes++);
    feed.report({ kind: 'begin', message: 'Loading packages...' });
    feed.report({ kind: 'report', message: 'Loading packages...' });
    expect(wakes).toBe(1);
    feed.report({ kind: 'end' });
    expect(wakes).toBe(2);
    stop();
    feed.report({ kind: 'begin', message: 'Loading packages...' });
    expect(wakes).toBe(2);
  });
});
