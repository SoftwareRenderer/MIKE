/**
 * A WebSocket frame that is not JSON is dropped, not thrown.
 *
 * A throw inside `onmessage` disappears into the browser's event loop: the frame is lost, the socket
 * stays open, and the app believes it is current. These cases hold the three things that matter — the
 * frame is discarded, the connection survives it, and the next frame still works.
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { parseStreamFrame } from '../helpers';
import { createTerminal } from '../terminal';
import { createAppStream } from '../stream';

/** The minimum `WebSocket` the two clients touch, recorded so a test can talk back. */
class FakeSocket {
    static instances: FakeSocket[] = [];
    static OPEN = 1;
    readyState = 1;
    onopen: (() => void) | null = null;
    onmessage: ((e: { data: string }) => void) | null = null;
    onclose: (() => void) | null = null;
    onerror: ((e: unknown) => void) | null = null;
    sent: string[] = [];
    closed = false;

    constructor(public url: string) { FakeSocket.instances.push(this); }
    send(data: string) { this.sent.push(data); }
    close() { this.closed = true; this.readyState = 3; this.onclose?.(); }
    receive(data: string) { this.onmessage?.({ data }); }
}

function fakeTerminal() {
    return {
        cols: 80,
        rows: 24,
        written: [] as string[],
        write(s: string) { this.written.push(s); },
        onData() { return { dispose() {} }; },
        onResize() { return { dispose() {} }; },
    };
}

let realWS: any;
beforeEach(() => {
    FakeSocket.instances = [];
    // The dropped-frame warning is the subject of its own case; keep it out of the
    // output of every other one.
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    realWS = (globalThis as any).WebSocket;
    (globalThis as any).WebSocket = FakeSocket;
});
afterEach(() => {
    (globalThis as any).WebSocket = realWS;
    vi.restoreAllMocks();
});

describe('parseStreamFrame', () => {
    it('returns the parsed message', () => {
        expect(parseStreamFrame('{"type":"ping"}', 'test')).toEqual({ type: 'ping' });
    });

    it.each([
        ['truncated JSON', '{"type":"task_ev'],
        ['plain text', 'pong'],
        ['empty', ''],
        ['JSON null', 'null'],
        ['a bare number', '42'],
        ['a bare string', '"ready"'],
        ['undefined', undefined],
    ])('drops %s', (_name, data) => {
        expect(parseStreamFrame(data, 'test')).toBeNull();
    });

    it('reports a bad frame once per socket name, not on every frame', () => {
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
        // The latch is keyed by socket name and never re-arms, so each case reports on a name no
        // earlier case used.
        parseStreamFrame('nonsense', 'socket-a');
        parseStreamFrame('more nonsense', 'socket-a');
        expect(warn).toHaveBeenCalledTimes(1);
        expect(warn.mock.calls[0][0]).toContain('[socket-a]');
    });

    it('never echoes the payload into the log', () => {
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
        parseStreamFrame('{"secret":"hunter2"', 'socket-b');
        expect(warn).toHaveBeenCalledTimes(1);
        expect(warn.mock.calls.map(c => String(c[0])).join(' ')).not.toContain('hunter2');
    });
});

describe('terminal socket', () => {
    it('drops a bad frame, keeps the shell, and honours the next one', () => {
        vi.spyOn(console, 'warn').mockImplementation(() => {});
        const term = fakeTerminal();
        createTerminal('p1', 't1', term as any);
        const ws = FakeSocket.instances[0];

        expect(() => ws.receive('not json at all')).not.toThrow();
        expect(ws.closed).toBe(false);

        ws.receive(JSON.stringify({ type: 'output', data: 'hello from the shell' }));
        expect(term.written.join('')).toContain('hello from the shell');
    });

    it('ignores a well-formed frame with no recognised type without throwing', () => {
        vi.spyOn(console, 'warn').mockImplementation(() => {});
        const term = fakeTerminal();
        createTerminal('p1', 't1', term as any);
        const ws = FakeSocket.instances[0];
        expect(() => ws.receive(JSON.stringify({ type: 'unknown' }))).not.toThrow();
        expect(ws.closed).toBe(false);
    });
});

describe('app stream socket', () => {
    it('drops a bad frame, keeps the stream, and dispatches the next event', () => {
        vi.spyOn(console, 'warn').mockImplementation(() => {});
        const events: Array<[string, unknown]> = [];
        const stream = createAppStream({
            onTaskEvent: (taskId, event) => events.push([taskId, event]),
        });
        const ws = FakeSocket.instances[0];

        expect(() => ws.receive('{"type":')).not.toThrow();
        expect(ws.closed).toBe(false);

        ws.receive(JSON.stringify({ type: 'task_event', task_id: 'frost-amber', event: 'complete', data: {} }));
        expect(events).toEqual([['frost-amber', { type: 'complete', data: {} }]]);
        stream.close();
    });

    it('scopes task_deleted to the sole project subscription', () => {
        const deleted: Array<[string, string | undefined]> = [];
        const stream = createAppStream({
            onTaskDeleted: (taskId, projectId) => deleted.push([taskId, projectId]),
        });
        const ws = FakeSocket.instances[0];
        stream.subscribeProject('p1');

        ws.receive(JSON.stringify({ type: 'task_deleted', task_id: 't1' }));

        expect(deleted).toEqual([['t1', 'p1']]);
        stream.close();
    });

    it('does not guess a project when several subscriptions could own the frame', () => {
        const deleted: Array<[string, string | undefined]> = [];
        const stream = createAppStream({
            onTaskDeleted: (taskId, projectId) => deleted.push([taskId, projectId]),
        });
        const ws = FakeSocket.instances[0];
        stream.subscribeProject('p1');
        stream.subscribeProject('p2');

        ws.receive(JSON.stringify({ type: 'task_deleted', task_id: 't1' }));

        expect(deleted).toEqual([['t1', undefined]]);
        stream.close();
    });

    it('uses the project named by the frame when subscriptions overlap', () => {
        const deleted: Array<[string, string | undefined]> = [];
        const stream = createAppStream({
            onTaskDeleted: (taskId, projectId) => deleted.push([taskId, projectId]),
        });
        const ws = FakeSocket.instances[0];
        stream.subscribeProject('p1');
        stream.subscribeProject('p2');

        ws.receive(JSON.stringify({ type: 'task_deleted', task_id: 't1', project_id: 'p2' }));

        expect(deleted).toEqual([['t1', 'p2']]);
        stream.close();
    });
});
