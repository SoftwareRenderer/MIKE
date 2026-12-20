import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import FileBrowserView from '$lib/components/FileBrowserView.svelte';

/**
 * The folder the listing shows belongs to the address bar, so the listing follows it both ways: a folder the
 * address bar moved to — by Back, Forward or a folder link arriving in this tab — arrives as `initialPath`
 * and is listed without a report of its own, and a folder the person reaches is reported exactly once.
 * `docs/link-rows.md → The folder being browsed`.
 */

// The component lists its folder once when it mounts. These cases drive the listing by handing down
// `initialPath`, so a mount that listed first would measure two causes at once: every expectation about
// `listed` below is about the folder the address bar named, not about the one the component arrived
// showing. The vitest lane silenced every component's mount for the whole suite; here it is silenced by
// the one file that depends on it.
vi.mock('svelte', async (importOriginal) => ({
    ...(await importOriginal<typeof import('svelte')>()),
    onMount: () => {},
}));

const ROOT = '/home/sandbox/proj/browser-back';
const SRC = `${ROOT}/src`;
const DEEP = `${SRC}/nested`;

const LISTING: Record<string, { name: string; isDir: boolean; path: string }[]> = {
    [ROOT]: [
        { name: 'src', isDir: true, path: SRC },
        { name: 'README.md', isDir: false, path: `${ROOT}/README.md` },
    ],
    [SRC]: [
        { name: 'nested', isDir: true, path: DEEP },
        { name: 'a.ts', isDir: false, path: `${SRC}/a.ts` },
    ],
    [DEEP]: [
        { name: 'b.ts', isDir: false, path: `${DEEP}/b.ts` },
    ],
};

/** Listing is what these cases ask of a mounted listing: its rows, and the folder it is handed. */
type Listing = { container: HTMLElement; rerender: (props: Record<string, unknown>) => void };

// Every folder the listing said it moved to, in order.
let reported: string[] = [];
// Every directory the server was asked for, so a reload of the current one tells apart from a move.
let listed: string[] = [];
// The mounted listing, so a report can be handed back as its own `initialPath`, as the explorer screens do.
let shown: Listing | null = null;

beforeEach(() => {
    reported = [];
    listed = [];
    shown = null;
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false, media: query, onchange: null,
        addEventListener: () => {}, removeEventListener: () => {},
        addListener: () => {}, removeListener: () => {},
        dispatchEvent: () => false,
    }));
    vi.stubGlobal('fetch', vi.fn(async (input: string) => {
        const url = new URL(String(input), 'http://localhost');
        const json = (body: unknown, status = 200) =>
            new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
        if (url.pathname === '/api/auth/session') return json({ authenticated: true, csrf_token: 'tok' });
        if (url.pathname === '/api/fs') {
            const path = url.searchParams.get('path') || '';
            listed.push(path);
            return json({ path, entries: LISTING[path] || [] });
        }
        return json({ error: 'unexpected request' }, 404);
    }));
});

afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    shown = null;
});

function openBrowser(initialPath = ROOT) {
    const mounted = render(FileBrowserView, {
        props: {
            projectId: 'proj-back',
            rootPath: ROOT,
            initialPath,
            navMode: 'path' as const,
            unsavedFiles: [] as string[],
            pendingFsEvent: null,
            emptyMessage: 'empty',
            pendingMessage: 'pending',
            onFileSelected: () => {},
            onPathChange: (path: string) => {
                reported.push(path);
                // The caller answers a report the way `ExplorerView` does through the address bar.
                shown?.rerender({ initialPath: path });
            },
        },
    });
    shown = mounted;
    return mounted;
}

const rowEl = (container: HTMLElement, path: string) =>
    container.querySelector<HTMLElement>(`.file-browser-item[title="${path}"]`);
const rowNames = (container: HTMLElement) =>
    [...container.querySelectorAll<HTMLElement>('.file-browser-item')]
        .map(el => el.querySelector('.file-name')?.textContent ?? '');
const pathField = (container: HTMLElement) =>
    container.querySelector('.file-browser-path-input') as HTMLInputElement;

/** handFolder moves the listing the way the address bar does: the caller hands down the folder it names. */
async function handFolder(mounted: Listing, folder: string) {
    mounted.rerender({ initialPath: folder });
    // The listing spells its own parent row, and only below the root.
    const expected = [...(folder === ROOT ? [] : ['..']), ...LISTING[folder].map(e => e.name)];
    await waitFor(() => expect(rowNames(mounted.container)).toEqual(expected));
}

/**
 * openAt mounts already showing another folder, then lets the address bar hand this one over. `onMount` is a
 * no-op in this suite, so a folder handed down that the listing is not showing is what pulls a listing.
 */
async function openAt(folder: string): Promise<Listing> {
    const mounted = openBrowser(folder === SRC ? ROOT : SRC);
    await handFolder(mounted, folder);
    return mounted;
}

/** typePath commits an edit of the path field, which is how the person types a folder here. */
async function typePath(container: HTMLElement, typed: string) {
    const input = pathField(container);
    input.value = typed;
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await fireEvent.keyDown(input, { key: 'Enter' });
}

describe('the listing follows the folder the address bar names', () => {
    it('seeds the first listing with it and reports nothing, so opening an explorer writes no history entry', async () => {
        const { container } = openBrowser(SRC);
        await waitFor(() => expect(pathField(container).value).toBe(SRC));
        expect(reported).toEqual([]);
        expect(listed).toEqual([]);
    });

    it('walks back to a folder the address bar returned to, and forward into one it names again', async () => {
        const listing = await openAt(ROOT);
        await fireEvent.click(rowEl(listing.container, SRC)!);
        await waitFor(() => expect(rowNames(listing.container)).toContain('a.ts'));
        expect(reported).toEqual([SRC]);

        await handFolder(listing, ROOT);
        expect(reported).toEqual([SRC]);

        await handFolder(listing, DEEP);
        expect(reported).toEqual([SRC]);
    });

    it('reports a folder the person clicked once, and reports nothing when the folder merely reloads', async () => {
        const listing = await openAt(ROOT);
        await fireEvent.click(rowEl(listing.container, SRC)!);
        await waitFor(() => expect(rowNames(listing.container)).toContain('a.ts'));
        expect(reported).toEqual([SRC]);

        // A watcher event inside the folder listed reloads it; the person moved nowhere.
        listing.rerender({ pendingFsEvent: { op: 'delete', path: 'src/gone.ts' } });
        await waitFor(() => expect(listed.filter(p => p === SRC).length).toBe(2));
        expect(reported).toEqual([SRC]);
    });
});

describe('the path field reaches the folder that was typed', () => {
    it('reports the typed folder only when it is committed, not on every keystroke', async () => {
        const listing = await openAt(ROOT);
        const input = pathField(listing.container);
        input.value = SRC;
        input.dispatchEvent(new Event('input', { bubbles: true }));
        expect(reported).toEqual([]);
        expect(listed).toEqual([ROOT]);

        await fireEvent.keyDown(input, { key: 'Enter' });
        await waitFor(() => expect(rowNames(listing.container)).toContain('a.ts'));
        expect(reported).toEqual([SRC]);
    });

    it('takes the folder spelled under the root as surely as the one spelled out from /', async () => {
        const listing = await openAt(ROOT);
        await typePath(listing.container, 'src');
        await waitFor(() => expect(rowNames(listing.container)).toContain('a.ts'));
        expect(reported).toEqual([SRC]);
    });

    it('keeps `..` from climbing out of the root the typed path started in', async () => {
        const listing = await openAt(SRC);
        await typePath(listing.container, 'src/../../..');
        await waitFor(() => expect(rowNames(listing.container)).toContain('README.md'));
        expect(listed.every(p => p.startsWith(ROOT))).toBe(true);
        expect(reported).toEqual([ROOT]);
    });
});
