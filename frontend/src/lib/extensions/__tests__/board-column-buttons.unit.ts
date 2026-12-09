/**
 * An extension's button in a board column header.
 *
 * The frame contributes two strings; the host owns the button, its place in the row and its accessible
 * name. What is asserted here is what no component test can see: the column the extension names has to
 * be a column the board renders, the row is shared with the column's own controls and with other
 * extensions, and a press answers for the column it came from.
 */
import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { ExtensionHostChannel } from '../channel';
import {
    CAP_BOARD_ADD_COLUMN_BUTTON,
    CAP_BOARD_COLUMN_BUTTON_CLICK,
} from '../capabilities';
import {
    cleanupColumnButtons,
    publishColumnTasks,
    forgetPublishedTasks,
    MAX_COLUMN_BUTTONS_PER_EXTENSION,
    MAX_COLUMN_BUTTONS_TOTAL,
    MAX_COLUMN_BUTTON_LABEL,
    MAX_COLUMN_TASK_SUMMARIES,
    MAX_TASK_TITLE,
} from '../handlers/board';
import type { HostRequest } from '../types';

const TEST_TOKEN = 'test-channel-token-0123456789abcdef';

function buildBoardDom(columns: string[] = ['backlog', 'in_progress', 'review', 'done']) {
    document.body.innerHTML = '';
    const board = document.createElement('div');
    board.className = 'board';
    for (const id of columns) {
        const col = document.createElement('div');
        col.className = 'column';
        col.dataset.columnId = id;
        const header = document.createElement('div');
        header.className = 'column-header';
        const right = document.createElement('div');
        right.className = 'header-right';
        const count = document.createElement('span');
        count.className = 'count';
        count.textContent = '2';
        right.appendChild(count);
        if (id === 'done') {
            const clear = document.createElement('button');
            clear.className = 'clear-btn';
            right.appendChild(clear);
        }
        header.appendChild(right);
        col.appendChild(header);
        board.appendChild(col);
    }
    const anchor = document.createElement('div');
    anchor.className = 'ext-anchor';
    board.appendChild(anchor);
    document.body.appendChild(board);
    return { board, anchor };
}

function columnOf(board: HTMLElement, id: string): HTMLElement {
    return board.querySelector(`[data-column-id="${id}"]`) as HTMLElement;
}

function makeChannel(extensionId: string, extensionName: string, anchor: HTMLElement | null) {
    const messages: any[] = [];
    const contentWindow = { postMessage: (msg: any) => messages.push(msg) };
    const iframe: any = { contentWindow, style: {}, remove: () => {} };
    const channel = new ExtensionHostChannel({
        extensionId,
        extensionName,
        point: 'projectBoard' as any,
        granted: [CAP_BOARD_ADD_COLUMN_BUTTON],
        config: {},
        context: { component: 'Board', projectId: 'p1' },
        anchor,
        iframe,
        channelToken: TEST_TOKEN,
    });
    channel.notifyFrameLoad();
    window.dispatchEvent(new MessageEvent('message', {
        data: { type: 'exthello', token: TEST_TOKEN }, source: contentWindow as any, origin: 'null',
    }));
    messages.length = 0;
    return { channel, contentWindow, messages };
}

function send(contentWindow: any, msg: HostRequest) {
    window.dispatchEvent(new MessageEvent('message', { data: msg, source: contentWindow as any, origin: 'null' }));
}

const flush = () => new Promise((r) => setTimeout(r, 0));

let counter = 0;
function add(contentWindow: any, args: Record<string, unknown>) {
    const id = `req-${counter++}`;
    send(contentWindow, { type: 'call', id, cap: CAP_BOARD_ADD_COLUMN_BUTTON, args } as HostRequest);
    return id;
}

function responseOf(messages: any[], id: string) {
    return messages.find((m) => m.id === id);
}

describe('board.addColumnButton', () => {
    let board: HTMLElement, anchor: HTMLElement;

    beforeEach(() => {
        ({ board, anchor } = buildBoardDom());
    });

    afterEach(() => {
        cleanupColumnButtons('ext-a');
        cleanupColumnButtons('ext-b');
        forgetPublishedTasks(anchor);
        document.body.innerHTML = '';
    });

    it('refuses a column the board does not have', async () => {
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', anchor);
        const id = add(contentWindow, { id: 'export', columnId: 'parking_lot', label: 'Export' });
        await flush();
        expect(responseOf(messages, id).ok).toBe(false);
        expect(responseOf(messages, id).error).toContain('parking_lot');
        channel.destroy();
    });

    it('refuses a column of another board', async () => {
        const { board: small } = buildBoardDom(['backlog']);
        const other = small.querySelector('.ext-anchor') as HTMLElement;
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', other);
        const id = add(contentWindow, { id: 'export', columnId: 'done', label: 'Export' });
        await flush();
        expect(responseOf(messages, id).ok).toBe(false);
        expect(responseOf(messages, id).error).toContain('board.addColumnButton');
        channel.destroy();
    });

    it('refuses a frame that is mounted outside any board', async () => {
        const stray = document.createElement('div');
        document.body.appendChild(stray);
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', stray);
        const id = add(contentWindow, { id: 'export', columnId: 'done', label: 'Export' });
        await flush();
        expect(responseOf(messages, id).ok).toBe(false);
        expect(responseOf(messages, id).error).toContain('board.addColumnButton');
        channel.destroy();
    });

    it('renders left of the column clear icon and names the extension that owns it', async () => {
        const { channel, contentWindow } = makeChannel('ext-a', 'ChatExport', anchor);
        add(contentWindow, { id: 'export', columnId: 'done', label: 'Export chat' });
        await flush();

        const right = columnOf(board, 'done').querySelector('.header-right') as HTMLElement;
        const btn = right.querySelector('button.ext-column-btn') as HTMLButtonElement;
        const clear = right.querySelector('button.clear-btn') as HTMLElement;
        expect(btn.textContent).toBe('Export chat');
        expect(btn.nextElementSibling).toBe(clear);
        expect(btn.getAttribute('aria-label')).toBe('Export chat (ChatExport)');
        expect(btn.title).toBe('Export chat (ChatExport)');
        channel.destroy();
    });

    it('lets two extensions hold buttons in one column, each against its own budget', async () => {
        const a = makeChannel('ext-a', 'A', anchor);
        const b = makeChannel('ext-b', 'B', anchor);
        for (let i = 0; i < MAX_COLUMN_BUTTONS_PER_EXTENSION; i++) {
            add(a.contentWindow, { id: `a${i}`, columnId: 'done', label: `A${i}` });
            await flush();
        }
        const id = add(b.contentWindow, { id: 'b0', columnId: 'done', label: 'B0' });
        await flush();
        expect(responseOf(b.messages, id).ok).toBe(true);

        const over = add(a.contentWindow, { id: 'a-over', columnId: 'done', label: 'A over' });
        await flush();
        expect(responseOf(a.messages, over).ok).toBe(false);
        // Refused outright: the row still holds exactly the budget this extension owns.
        expect(columnOf(board, 'done').querySelectorAll('button.ext-column-btn')).toHaveLength(MAX_COLUMN_BUTTONS_PER_EXTENSION + 1);
        a.channel.destroy(); b.channel.destroy();
    });

    it('caps the shared row across every extension', async () => {
        const a = makeChannel('ext-a', 'A', anchor);
        const b = makeChannel('ext-b', 'B', anchor);
        const share = MAX_COLUMN_BUTTONS_TOTAL - MAX_COLUMN_BUTTONS_PER_EXTENSION;
        for (let i = 0; i < MAX_COLUMN_BUTTONS_PER_EXTENSION; i++) {
            add(a.contentWindow, { id: `a${i}`, columnId: 'done', label: `A${i}` });
            await flush();
        }
        for (let i = 0; i < share; i++) {
            add(b.contentWindow, { id: `b${i}`, columnId: 'done', label: `B${i}` });
            await flush();
        }
        const over = add(b.contentWindow, { id: 'b-over', columnId: 'done', label: 'B over' });
        await flush();
        expect(responseOf(b.messages, over).ok).toBe(false);
        expect(responseOf(b.messages, over).error).toContain('across extensions');

        const row = columnOf(board, 'done').querySelectorAll('button.ext-column-btn');
        expect(row).toHaveLength(MAX_COLUMN_BUTTONS_TOTAL);
        a.channel.destroy(); b.channel.destroy();
    });

    it('keeps a button in its place when the extension renames it', async () => {
        const { channel, contentWindow } = makeChannel('ext-a', 'ChatExport', anchor);
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'One' });
        await flush();
        add(contentWindow, { id: 'r2', columnId: 'done', label: 'Two' });
        await flush();
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'One renamed' });
        await flush();

        const labels = Array.from(columnOf(board, 'done').querySelectorAll('button.ext-column-btn'))
            .map(b => b.textContent);
        expect(labels).toEqual(['One renamed', 'Two']);
        channel.destroy();
    });

    it('refuses an over-long label without losing the button it was replacing', async () => {
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', anchor);
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'Transcript' });
        await flush();
        const id = add(contentWindow, { id: 'r1', columnId: 'done', label: 'x'.repeat(MAX_COLUMN_BUTTON_LABEL + 1) });
        await flush();
        expect(responseOf(messages, id).ok).toBe(false);
        const btn = columnOf(board, 'done').querySelector('button.ext-column-btn');
        expect(btn?.textContent).toBe('Transcript');
        channel.destroy();
    });

    it('removes the button with the frame that made it', async () => {
        const { channel, contentWindow } = makeChannel('ext-a', 'ChatExport', anchor);
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'Export' });
        await flush();
        expect(columnOf(board, 'done').querySelector('button.ext-column-btn')).toBeTruthy();
        channel.destroy();
        expect(columnOf(board, 'done').querySelector('button.ext-column-btn')).toBeNull();
    });
});

describe('board.columnButtonClick payload', () => {
    let board: HTMLElement, anchor: HTMLElement;

    beforeEach(() => {
        ({ board, anchor } = buildBoardDom());
    });

    afterEach(() => {
        cleanupColumnButtons('ext-a');
        forgetPublishedTasks(anchor);
        document.body.innerHTML = '';
    });

    it('carries the tasks of the column that was pressed', async () => {
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', anchor);
        publishColumnTasks(anchor, 'done', [
            { id: 't1', title: 'Fix the parser', status: 'done', execution_state: 'completed' },
            { id: 't2', title: 'Ship it', status: 'done', execution_state: 'completed' },
        ]);
        publishColumnTasks(anchor, 'review', [
            { id: 't9', title: 'Waiting', status: 'review', execution_state: 'idle' },
        ]);
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'Export' });
        await flush();

        (columnOf(board, 'done').querySelector('button.ext-column-btn') as HTMLElement).click();
        const ev = messages.filter((m) => m.type === 'event').pop();
        expect(ev.cap).toBe(CAP_BOARD_COLUMN_BUTTON_CLICK);
        expect(ev.data.id).toBe('r1');
        expect(ev.data.columnId).toBe('done');
        expect(ev.data.tasks.map((t: any) => t.id)).toEqual(['t1', 't2']);
        expect(ev.data.total).toBe(2);
        channel.destroy();
    });

    it('bounds the rows it posts and says how many the column really holds', async () => {
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', anchor);
        const many = Array.from({ length: MAX_COLUMN_TASK_SUMMARIES + 5 }, (_, i) => ({
            id: `t${i}`,
            title: 'x'.repeat(MAX_TASK_TITLE + 40),
            status: 'done',
            execution_state: 'completed',
        }));
        publishColumnTasks(anchor, 'done', many);
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'Export' });
        await flush();

        (columnOf(board, 'done').querySelector('button.ext-column-btn') as HTMLElement).click();
        const ev = messages.filter((m) => m.type === 'event').pop();
        expect(ev.data.tasks).toHaveLength(MAX_COLUMN_TASK_SUMMARIES);
        expect(ev.data.total).toBe(many.length);
        expect(ev.data.tasks[0].title).toHaveLength(MAX_TASK_TITLE);
        channel.destroy();
    });

    it('carries nothing once the board is gone', async () => {
        const { channel, contentWindow, messages } = makeChannel('ext-a', 'ChatExport', anchor);
        publishColumnTasks(anchor, 'done', [
            { id: 't1', title: 'Fix the parser', status: 'done', execution_state: 'completed' },
        ]);
        add(contentWindow, { id: 'r1', columnId: 'done', label: 'Export' });
        await flush();
        forgetPublishedTasks(anchor);

        (columnOf(board, 'done').querySelector('button.ext-column-btn') as HTMLElement).click();
        const ev = messages.filter((m) => m.type === 'event').pop();
        expect(ev.data.tasks).toEqual([]);
        expect(ev.data.total).toBe(0);
        channel.destroy();
    });
});
