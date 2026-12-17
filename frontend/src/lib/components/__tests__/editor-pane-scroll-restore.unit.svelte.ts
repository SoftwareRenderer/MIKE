// @vitest-environment jsdom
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
    return {
        ...real,
        readFsFile: (params: { path: string }) => readFsFile(params),
        writeFsFile: () => Promise.resolve(),
    };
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

vi.mock('$lib/utils/lsp-connection-manager', () => ({
    isLSPAvailable: () => false,
    requestLSPChannel: () => ({ release: () => {} }),
}));

import EditorScrollProbe from './EditorScrollProbe.svelte';

const PATH = '/repo/long.txt';
const BODY = Array.from({ length: 400 }, (_, i) => `long line ${i + 1}`).join('\n');

interface Geometry {
    clientHeight: number;
    scrollHeight: number;
    scrollTop: number;
    writes: number;
}

/**
 * The two sizes a pane's scroller can have: a 600px window on an 8000px document, or nothing at all while
 * its tab is the hidden one. `show` moves a pane's geometry with its tab, so no test can hold a hidden
 * pane that measures itself.
 */
const SIZES = {
    shown: { clientHeight: 600, scrollHeight: 8000 },
    hidden: { clientHeight: 0, scrollHeight: 0 },
};

/**
 * The geometry jsdom cannot give a pane. `scrollTop` clamps the way a browser clamps it, so an offset lost
 * for want of height is lost here the way it is lost there.
 */
function giveGeometry(el: HTMLElement, state: Geometry) {
    Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => state.clientHeight });
    Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => state.scrollHeight });
    Object.defineProperty(el, 'scrollTop', {
        configurable: true,
        get: () => state.scrollTop,
        set: (value: number) => {
            state.writes++;
            state.scrollTop = Math.max(0, Math.min(value, state.scrollHeight - state.clientHeight));
        },
    });
}

const measurable = (): Geometry => ({ ...SIZES.shown, scrollTop: 0, writes: 0 });
const unmeasurable = (): Geometry => ({ ...SIZES.hidden, scrollTop: 0, writes: 0 });

function useFrameClock() {
    vi.useFakeTimers({
        toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date',
            'requestAnimationFrame', 'cancelAnimationFrame'],
    });
}

async function settle(ms = 200) {
    await act(async () => {
        await vi.advanceTimersByTimeAsync(ms);
    });
}

interface Pane {
    scroller: HTMLElement;
    /** Hand the pane its saved offset after it was built, as the record read does. */
    savedOffset: (top: number) => Promise<void>;
    /** Show the pane, or hide it, moving its geometry with it. */
    show: (shown: boolean, geom: Geometry) => Promise<void>;
}

async function openPane(shown = true): Promise<Pane> {
    let controls: { top: (value: number) => void; shown: (value: boolean) => void } =
        { top: () => {}, shown: () => {} };
    const { container } = render(EditorScrollProbe, {
        props: {
            projectId: 'p1',
            projectPath: '/repo',
            filePath: PATH,
            initiallyShown: shown,
            register: (c: typeof controls) => { controls = c; },
        },
    });
    await settle();
    const scroller = container.querySelector<HTMLElement>('.cm-scroller');
    expect(scroller, 'the editor view never arrived').toBeTruthy();
    return {
        scroller: scroller!,
        savedOffset: async (top) => { await act(async () => { controls.top(top); }); },
        show: async (value, geom) => {
            await act(async () => {
                Object.assign(geom, value ? SIZES.shown : SIZES.hidden);
                controls.shown(value);
            });
        },
    };
}

beforeEach(() => {
    useFrameClock();
    readFsFile.mockReset().mockImplementation(({ path }: { path: string }) =>
        Promise.resolve({ content: path === PATH ? BODY : '' }));
});

afterEach(() => {
    vi.useRealTimers();
    cleanup();
});

describe('the offset a reopened editor pane lands on', () => {
    it('applies the offset the pane learns about after it was built', async () => {
        const pane = await openPane();
        const geom = measurable();
        giveGeometry(pane.scroller, geom);

        await pane.savedOffset(2000);
        await settle();

        expect(geom.scrollTop).toBe(2000);
    });

    // The tab that was not on screen at the close is `display: none`, so its pane cannot hold an offset.
    // Giving up on it there answers the tab at the top of the file whenever the reader reaches it.
    it('lands the offset on a tab the reader reaches long after the reopen', async () => {
        const pane = await openPane(false);
        const geom = unmeasurable();
        giveGeometry(pane.scroller, geom);

        await pane.savedOffset(2000);
        await settle(700); // far past the frames a pane that can measure itself is given
        expect(geom.writes).toBe(0); // nothing is written into a pane that cannot hold it

        await pane.show(true, geom);
        await settle();

        expect(geom.scrollTop).toBe(2000);
    });

    // The saved offset is spent on one showing, so a reader who moved the pane keeps their own position.
    it('leaves the reader where they moved when the tab is reached again', async () => {
        const pane = await openPane();
        const geom = measurable();
        giveGeometry(pane.scroller, geom);

        await pane.savedOffset(2000);
        await settle(700);
        expect(geom.scrollTop).toBe(2000);

        geom.scrollTop = 320; // the reader moves on their own
        await pane.show(false, geom);
        await pane.show(true, geom);
        await settle();

        expect(geom.scrollTop).toBe(320);
    });
});
