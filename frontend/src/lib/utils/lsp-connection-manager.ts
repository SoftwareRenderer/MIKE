import type { Transport } from '@codemirror/lsp-client';
import { t } from '$lib/i18n';
import { resolveFile } from './editor-language';

/**
 * createLSPNotificationHandlers forwards LSP messages to a callback instead of the default
 * CodeMirror dialog (cm-lsp-message). Returning true from one stops propagation to that default.
 */
export function createLSPNotificationHandlers(
    onMessage: (message: string) => void,
): Record<string, (client: unknown, params: unknown) => boolean> {
    const handle = (_client: unknown, params: unknown) => {
        onMessage((params as { message?: string }).message || '');
        return true;
    };
    return {
        'window/showMessage': handle,
        'window/logMessage': handle,
    };
}

/** The language the backend routes this file to — the manifest's routing key, not the per-file `didOpen` id. */
function routingLanguage(filePath: string): string {
  return resolveFile(filePath).language;
}

/**
 * isLSPAvailable answers whether an LSP channel may open for this file: an enabled extension owns it,
 * and a person has left that extension's editor features on. The gate stops here — the same manifest
 * also declares the file's grammar, and those colors survive the switch (see `ResolvedFile.editorLSP`).
 */
export function isLSPAvailable(filePath: string): boolean {
  const resolved = resolveFile(filePath);
  return resolved.languageId !== '' && resolved.editorLSP;
}

export interface LSPTransportOptions {
  workspace: string;
  filePath: string;
  onDisconnected?: () => void;
  onServerInfo?: (name: string, version: string | null) => void;
  onReady?: () => void;
  /** The backend said this channel has no language server. Only a new channel brings one back: a workspace
   *  exists after a subscribe and an initialize. */
  onServerGone?: () => void;
}

export interface VirtualTransport extends Transport {
  /** release gives up this channel and its resources. The editor calls it when a tab closes. */
  release: () => void;
}

interface Channel {
  id: number;
  workspace: string;
  file: string;
  lang: string;
  handler: ((value: string) => void) | null;
  onServerInfo?: (name: string, version: string | null) => void;
  onReady?: () => void;
  onServerGone?: () => void;
  onDisconnected?: () => void;
  subscribed: boolean; // workspace/subscribe has been sent for this channel
}

/**
 * LSP_SERVER_GONE_CODE means "no language server behind this channel". Its twin is `serverGoneCode` in
 * `backend/lsp/handler.go`, and tests pin both: `lsp-connection-manager.unit.ts` and
 * `handler_recovery_test.go`.
 *
 * @knipignore The number is the contract; only a test reads it here.
 */
export const LSP_SERVER_GONE_CODE = -32999;

/**
 * lostResponseReported records whether the "dropped a response" line has been said yet: a lost
 * response is this path's own fault to report, and a console full of it hides the next one.
 */
let lostResponseReported = false;

/** reportLostResponse prints the one drop on this path that is never silent. */
function reportLostResponse(id: unknown, channel: unknown): void {
  if (lostResponseReported) return;
  lostResponseReported = true;
  console.warn(
    `[lsp] dropped the response to request ${String(id)}: ` +
      (channel == null ? 'no channel was named' : `channel ${String(channel)} has no listener`),
  );
}

/**
 * A single shared WebSocket for every editor tab, multiplexing workspaces and languages over
 * numbered channels. The backend answers each message with its `_ch`, so the answer reaches the
 * channel that asked.
 *
 * @knipignore The channel routing is driven here, without a socket in front of it.
 */
export class SharedLSPConnection {
  private ws: WebSocket | null = null;
  private channels = new Map<number, Channel>();
  private nextChannelId = 0;
  private connectPromise: Promise<WebSocket> | null = null;
  /** busy holds what each channel's server last said about its own slow work, in its own words. */
  private busy = new Map<number, string>();
  private busyWatchers = new Set<() => void>();

  /** getCurrentWS answers the socket to write to, opening one if needed; concurrent callers share one connect. */
  private getCurrentWS(): Promise<WebSocket> {
    if (this.ws?.readyState === WebSocket.OPEN) {
      return Promise.resolve(this.ws);
    }
    if (this.connectPromise) {
      return this.connectPromise;
    }
    if (this.ws?.readyState === WebSocket.CONNECTING) {
      return new Promise((resolve, reject) => {
        const w = this.ws!;
        const onOpen = () => {
          w.removeEventListener('open', onOpen);
          w.removeEventListener('error', onErr);
          resolve(w);
        };
        const onErr = () => {
          w.removeEventListener('open', onOpen);
          w.removeEventListener('error', onErr);
          reject(new Error(t('lsp.websocketFailed')));
        };
        w.addEventListener('open', onOpen);
        w.addEventListener('error', onErr);
      });
    }
    return this.doConnect();
  }

  private doConnect(): Promise<WebSocket> {
    let settled = false;
    const settle = () => { settled = true; };

    const wsUrl = `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/lsp`;
    const ws = new WebSocket(wsUrl);
    this.ws = ws;

    this.connectPromise = new Promise<WebSocket>((resolve, reject) => {
      ws.addEventListener('open', () => {
        if (settled) return;
        settle();
        ws.onmessage = (e) => this.dispatchMessage(e.data);
        resolve(ws);
        this.flushPendingSubscriptions();
      });

      ws.addEventListener('error', () => {
        if (settled) return;
        settle();
        if (this.ws === ws) {
          this.connectPromise = null;
        }
        reject(new Error(t('lsp.websocketError')));
      });

      ws.addEventListener('close', () => this.handleSocketClosed(ws));
    });

    const p = this.connectPromise!;
    p.catch(() => {});
    p.finally(() => {
      if (!settled) settle();
      if (this.ws === ws || this.connectPromise === p) {
        this.connectPromise = null;
      }
    });
    return p;
  }

  /**
   * handleSocketClosed clears what the backend forgot with the socket. One transport is shared by every
   * editor of a workspace, so this is the only place those editors learn the socket went away.
   */
  private handleSocketClosed(ws: WebSocket): void {
    if (this.ws !== ws) return;
    this.ws = null;
    for (const ch of this.channels.values()) {
      ch.subscribed = false;
      ch.onDisconnected?.();
    }
    this.clearBusy();
  }

  /** flushPendingSubscriptions re-subscribes every channel: the backend's knowledge of a subscription dies with the socket. */
  private flushPendingSubscriptions(): void {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return;
    for (const ch of this.channels.values()) {
      if (!ch.subscribed) {
        this.sendSubscribe(ch);
      }
    }
  }

  private sendSubscribe(ch: Channel): void {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return;
    this.ws.send(JSON.stringify({
      _ch: ch.id,
      method: 'workspace/subscribe',
      params: { workspace: ch.workspace, file: ch.file },
    }));
    ch.subscribed = true;
  }

  /** requestChannel creates a channel and returns the virtual transport for it. */
  requestChannel(options: LSPTransportOptions): VirtualTransport {
    const channelId = ++this.nextChannelId;
    const channel: Channel = {
      id: channelId,
      workspace: options.workspace,
      file: options.filePath,
      lang: routingLanguage(options.filePath),
      handler: null,
      onServerInfo: options.onServerInfo,
      onReady: options.onReady,
      onServerGone: options.onServerGone,
      onDisconnected: options.onDisconnected,
      subscribed: false,
    };
    this.channels.set(channelId, channel);

    const sendSubscribe = () => {
      this.getCurrentWS().then((ws) => {
        if (ws.readyState === WebSocket.OPEN && !channel.subscribed) {
          this.sendSubscribe(channel);
        }
      }).catch(() => {});
    };

    if (this.ws?.readyState === WebSocket.OPEN) {
      sendSubscribe();
    } else if (this.connectPromise) {
      this.connectPromise.then(() => sendSubscribe()).catch(() => {});
    }

    const release = () => {
      this.channels.delete(channelId);
      this.busy.delete(channelId);
      channel.handler = null;
    };

    const transport: VirtualTransport = {
      send: (msg: string) => {
        this.getCurrentWS().then((ws) => {
          if (ws.readyState === WebSocket.OPEN) {
            // The hints are how one socket reaches one language server.
            try {
              const parsed = JSON.parse(msg);
              parsed._ch = channel.id;
              parsed._workspace = channel.workspace;
              parsed._lang = channel.lang;
              parsed._file = channel.file;
              ws.send(JSON.stringify(parsed));
            } catch {
              ws.send(msg);
            }
          }
        }).catch(() => {});
      },

      subscribe: (fn: (value: string) => void) => {
        channel.handler = fn;
      },

      unsubscribe: () => {
        channel.handler = null;
      },

      release,
    };

    return transport;
  }

  /** dispatchMessage routes an incoming socket message to the channel that asked. */
  private dispatchMessage(data: unknown): void {
    const text = typeof data === 'string' ? data : new TextDecoder().decode(data as ArrayBuffer);

    let parsed: any;
    try {
      parsed = JSON.parse(text);
    } catch {
      for (const ch of this.channels.values()) ch.handler?.(text);
      return;
    }

    if (parsed.method === '$/lspReady') {
      if (parsed._ch != null) {
        const target = this.channels.get(parsed._ch);
        target?.onReady?.();
      } else {
        for (const ch of this.channels.values()) ch.onReady?.();
      }
      return;
    }

    // The extension was rebuilt. The editors still hold these transports, so only the subscriptions are
    // forgotten: a channel removed from the map answers nothing.
    if (parsed.method === '$/lspReset') {
      for (const ch of this.channels.values()) {
        ch.subscribed = false;
      }
      this.flushPendingSubscriptions();
      return;
    }

    if (parsed.id == null && parsed.method) {
      this.dispatchNotification(parsed, text);
      return;
    }

    // A response carries the `_ch` of the channel that asked.
    if (parsed.id != null) {
      const target = parsed._ch != null ? this.channels.get(parsed._ch) : undefined;
      if (target?.handler) {
        const si = parsed.result?.serverInfo;
        if (si && target.onServerInfo) {
          target.onServerInfo(si.name || '', si.version || null);
        }
        const clean = { ...parsed };
        delete clean._ch;
        // The answer settles the request first: the editor drops this channel as soon as it is told.
        target.handler(JSON.stringify(clean));
        if (parsed?.error?.code === LSP_SERVER_GONE_CODE) target.onServerGone?.();
        return;
      }
      // Nothing is listening for it. Thrown away in silence, this looks to the editor exactly like
      // a language server that never answered, which is the failure this whole path exists to avoid.
      reportLostResponse(parsed.id, parsed._ch);
      return;
    }

    for (const ch of this.channels.values()) ch.handler?.(text);
  }

  /** dispatchNotification routes a notification to the channels in the same workspace. */
  private dispatchNotification(parsed: any, text: string): void {
    const targets = this.channelsFor(parsed);
    // A progress report names no document, so it reaches every channel; a card reads only its own's.
    if (parsed.method === '$/progress') this.reportProgress(targets, parsed);
    for (const ch of targets) ch.handler?.(text);
  }

  /**
   * reportProgress keeps what one `$/progress` said, for the channels it was delivered to. `begin` and
   * `report` carry the server's own words for what it is doing; `end` says it stopped.
   */
  private reportProgress(targets: Channel[], parsed: any): void {
    const value = parsed?.params?.value as { kind?: unknown; message?: unknown; title?: unknown } | undefined;
    const said = (v: unknown): string => (typeof v === 'string' ? v.trim() : '');
    const next = said(value?.kind) === 'end' ? '' : said(value?.message) || said(value?.title);
    let changed = false;
    for (const ch of targets) {
      if ((this.busy.get(ch.id) ?? '') === next) continue;
      if (next === '') this.busy.delete(ch.id);
      else this.busy.set(ch.id, next);
      changed = true;
    }
    if (!changed) return;
    for (const fn of [...this.busyWatchers]) fn();
  }

  private channelsFor(parsed: any): Channel[] {
    const uri = parsed?.params?.textDocument?.uri;
    if (uri && typeof uri === 'string') {
      // A notification names a document, not a channel, so the workspace path is the only match.
      const uriPath = uri.replace(/^file:\/\//, '');
      return [...this.channels.values()].filter(ch => uriPath.startsWith(ch.workspace));
    }

    // Nothing names a workspace ($/progress, window/logMessage), so every channel may care.
    return [...this.channels.values()];
  }

  /**
   * busyReport answers what the server for the workspace owning this document URI last said it was doing,
   * or '' when it has nothing outstanding.
   */
  busyReport(docUri: string): string {
    const uriPath = docUri.replace(/^file:\/\//, '');
    for (const ch of this.channels.values()) {
      if (uriPath.startsWith(ch.workspace)) return this.busy.get(ch.id) ?? '';
    }
    return '';
  }

  /** watchBusy runs fn whenever a report changes, and hands back the function that stops watching. */
  watchBusy(fn: () => void): () => void {
    this.busyWatchers.add(fn);
    return () => this.busyWatchers.delete(fn);
  }

  /** clearBusy forgets every report: a socket that dropped may have missed the server's `end`. */
  private clearBusy(): void {
    if (this.busy.size === 0) return;
    this.busy.clear();
    for (const fn of [...this.busyWatchers]) fn();
  }

  close(): void {
    if (this.ws) {
      this.ws.onmessage = null;
      this.ws.close();
      this.ws = null;
    }
    this.channels.clear();
    this.clearBusy();
  }
}

/** LSPConnectionManager keeps one shared manager for the page. */
class LSPConnectionManager {
  private static instance: LSPConnectionManager;
  static getInstance(): LSPConnectionManager {
    if (!LSPConnectionManager.instance) {
      LSPConnectionManager.instance = new LSPConnectionManager();
    }
    return LSPConnectionManager.instance;
  }

  private connection = new SharedLSPConnection();

  requestChannel(options: LSPTransportOptions): Promise<VirtualTransport> {
    return Promise.resolve(this.connection.requestChannel(options));
  }

  busyReport(docUri: string): string {
    return this.connection.busyReport(docUri);
  }

  watchBusy(fn: () => void): () => void {
    return this.connection.watchBusy(fn);
  }
}

/**
 * requestLSPChannel asks the shared connection manager for a virtual LSP transport. Every editor
 * shares one socket, and the backend scopes a language server to a workspace and a language, so each
 * tab's messages must be distinguishable. The LSPClient's own `virtual` option is not the answer,
 * because the shared socket outlives any one extension.
 */
export function requestLSPChannel(options: LSPTransportOptions): Promise<VirtualTransport> {
  return LSPConnectionManager.getInstance().requestChannel(options);
}

/**
 * serverBusy answers what the language server of the workspace owning `docUri` last said it was doing,
 * from its own `$/progress` reports. '' means it reported nothing outstanding.
 */
export function serverBusy(docUri: string): string {
  return LSPConnectionManager.getInstance().busyReport(docUri);
}

/** onServerBusyChange runs fn when any server's report changes; it returns the function that stops. */
export function onServerBusyChange(fn: () => void): () => void {
  return LSPConnectionManager.getInstance().watchBusy(fn);
}
