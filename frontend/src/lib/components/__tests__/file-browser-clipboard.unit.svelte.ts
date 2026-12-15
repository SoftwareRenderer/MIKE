import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import FileBrowserView from '$lib/components/FileBrowserView.svelte';
import { dialogStore } from '$lib/stores';
import { t } from '$lib/i18n';

const ROOT = '/srv/proj';
const PROJECT = 'proj-7';

type ListedEntry = { name: string; isDir: boolean; path: string };

let LISTING: Record<string, ListedEntry[]> = {
    [ROOT]: [
        { name: 'a.txt', isDir: false, path: `${ROOT}/a.txt` },
        { name: 'b.txt', isDir: false, path: `${ROOT}/b.txt` },
    ],
};

/** A listing with a folder whose own listing is empty, so navigating into it removes the focused row. */
const NAV_LISTING: Record<string, ListedEntry[]> = {
    [ROOT]: [
        { name: 'docs', isDir: true, path: `${ROOT}/docs` },
        { name: 'empty', isDir: true, path: `${ROOT}/empty` },
        { name: 'a.txt', isDir: false, path: `${ROOT}/a.txt` },
        { name: 'b.txt', isDir: false, path: `${ROOT}/b.txt` },
    ],
    [`${ROOT}/docs`]: [{ name: 'c.md', isDir: false, path: `${ROOT}/docs/c.md` }],
    [`${ROOT}/empty`]: [],
};

let posts: { pathname: string; body: any }[] = [];
let responders: Record<string, (body: any) => { status: number; body: unknown }> = {};
let deleted: string[][] = [];

beforeEach(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false, media: query, onchange: null,
        addEventListener: () => {}, removeEventListener: () => {},
        addListener: () => {}, removeListener: () => {},
        dispatchEvent: () => false,
    }));
    vi.stubGlobal('fetch', vi.fn(async (input: string, init?: RequestInit) => {
        const url = new URL(String(input), 'http://localhost');
        const json = (body: unknown, status = 200) =>
            new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
        if (url.pathname === '/api/auth/session') return json({ authenticated: true, csrf_token: 'tok' });
        if (url.pathname === '/api/fs') {
            return json({ path: url.searchParams.get('path'), entries: LISTING[url.searchParams.get('path') || ''] || [] });
        }
        if (init?.method === 'POST') {
            const body = JSON.parse(String(init.body));
            posts.push({ pathname: url.pathname, body });
            const answer = responders[url.pathname]?.(body) ?? {
                status: 200,
                body: { done: (body.paths || []).map((p: string) => ({ from: p })), failed: [] },
            };
            return json(answer.body, answer.status);
        }
        return json({ error: 'unexpected request' }, 404);
    }));
    posts = [];
    responders = {};
    deleted = [];
    dialogStore.confirmationSlot.clear();
    dialogStore.toast = null;
});

afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    dialogStore.confirmationSlot.clear();
    dialogStore.toast = null;
});

function openBrowser(overrides: Record<string, unknown> = {}) {
    return render(FileBrowserView, {
        props: {
            projectId: PROJECT,
            rootPath: ROOT,
            navMode: 'path',
            unsavedFiles: [] as string[],
            pendingFsEvent: null,
            emptyMessage: 'empty',
            pendingMessage: 'pending',
            onFileSelected: () => {},
            onPathChange: () => {},
            onDeleted: (paths: string[]) => { deleted.push(paths); },
            ...overrides,
        },
    });
}

/** Load the root listing. onMount is stubbed in the vitest setup, so the root is typed into the path field and committed. */
async function loadRoot(container: HTMLElement) {
    const rows = LISTING[ROOT].length;
    const input = container.querySelector('.file-browser-path-input') as HTMLInputElement;
    input.value = ROOT;
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await fireEvent.keyDown(input, { key: 'Enter' });
    await waitFor(() => expect(container.querySelectorAll('.file-browser-item').length).toBe(rows));
}

const rowEl = (container: HTMLElement, path: string) =>
    container.querySelector<HTMLElement>(`.file-browser-item[title="${path}"]`);
const listEl = (container: HTMLElement) => container.querySelector<HTMLElement>('.file-browser-list')!;
const postedTo = (route: string) => posts.filter(p => p.pathname === route).map(p => p.body);

describe('the file list clipboard and rename', () => {
    it('lists every file a paste had to rename', async () => {
        responders = {
            '/api/fs/copy': (body) => ({
                status: 200,
                body: {
                    done: [
                        { from: body.paths[0], to: `${ROOT}/a copy.txt`, renamed: true },
                        { from: body.paths[1], to: `${ROOT}/b.txt` },
                    ],
                    failed: [],
                },
            }),
        };
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.click(rowEl(container, `${ROOT}/b.txt`)!, { ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'c', ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });

        await waitFor(() => expect(dialogStore.confirmationSlot.pending?.title).toBe(t('explorer.shared.pasteRenamedTitle')));
        expect(dialogStore.confirmationSlot.pending?.message).toBe(t('explorer.shared.pasteRenamedMessage'));
        expect(dialogStore.confirmationSlot.pending?.items).toEqual(['a.txt → a copy.txt']);
        // Nothing was destroyed, so the dialog offers one button.
        expect(dialogStore.confirmationSlot.pending?.okText).toBe('OK');
    });

    it('marks the cut rows, moves them on paste, and forgets them', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key: 'x', ctrlKey: true });
        expect(rowEl(container, `${ROOT}/a.txt`)?.className).toContain('is-cut');

        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await waitFor(() => expect(postedTo('/api/fs/move').length).toBe(1));
        expect(postedTo('/api/fs/move')[0]).toEqual({ paths: [`${ROOT}/a.txt`], dest: ROOT });
        await waitFor(() => expect(deleted).toEqual([[`${ROOT}/a.txt`]]));
        await waitFor(() => expect(dialogStore.toast?.message).toBe(t('explorer.shared.pastedCount', { count: 1 })));

        // A second paste must not move the file again. The listing is still reloading, so this
        // paste is refused only after the first one finishes.
        await new Promise(r => setTimeout(r, 100));
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await new Promise(r => setTimeout(r, 30));
        expect(postedTo('/api/fs/move').length).toBe(1);
    });

    it('keeps a copy available for another paste', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key: 'c', ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await waitFor(() => expect(postedTo('/api/fs/copy').length).toBe(1));
        await new Promise(r => setTimeout(r, 100)); // the listing's reload ends the mutation
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await waitFor(() => expect(postedTo('/api/fs/copy').length).toBe(2));
        expect(rowEl(container, `${ROOT}/a.txt`)?.className).not.toContain('is-cut');
    });

    it('renames in the row and hands the old name to whoever holds the editor', async () => {
        responders = {
            '/api/fs/rename': (body) => ({ status: 200, body: { path: `${ROOT}/${body.name}` } }),
        };
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key: 'F2' });

        const input = container.querySelector<HTMLInputElement>('.file-rename-input')!;
        expect(input.value).toBe('a.txt');
        input.value = 'notes.md';
        input.dispatchEvent(new Event('input', { bubbles: true }));
        await fireEvent.keyDown(input, { key: 'Enter' });

        await waitFor(() => expect(postedTo('/api/fs/rename').length).toBe(1));
        expect(postedTo('/api/fs/rename')[0]).toEqual({ path: `${ROOT}/a.txt`, name: 'notes.md' });
        await waitFor(() => expect(deleted).toEqual([[`${ROOT}/a.txt`]]));
        await waitFor(() => expect(dialogStore.toast?.message).toBe(t('explorer.shared.renamedTo', { name: 'notes.md' })));
    });

    it('writes nothing when the rename is cancelled', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key: 'F2' });
        const input = container.querySelector<HTMLInputElement>('.file-rename-input')!;
        input.value = 'notes.md';
        input.dispatchEvent(new Event('input', { bubbles: true }));
        await fireEvent.keyDown(input, { key: 'Escape' });

        await waitFor(() => expect(container.querySelector('.file-rename-input')).toBeNull());
        expect(rowEl(container, `${ROOT}/a.txt`)?.querySelector('.file-name')?.textContent).toBe('a.txt');
        expect(posts).toEqual([]);
    });

    it('says which item did not move when the rest of the paste landed', async () => {
        responders = {
            '/api/fs/copy': (body) => ({
                status: 200,
                body: {
                    done: [{ from: body.paths[0], to: `${ROOT}/a copy.txt`, renamed: true }],
                    failed: [{ from: body.paths[1], reason: 'the server could not do it' }],
                },
            }),
        };
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.click(rowEl(container, `${ROOT}/b.txt`)!, { ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'c', ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });

        await waitFor(() => expect(dialogStore.toast?.type).toBe('error'));
        expect(dialogStore.toast?.message).toBe(t('explorer.shared.opsFailed', { count: 1, error: 'the server could not do it' }));
        // The renamed notice still shows behind the failure.
        await waitFor(() => expect(dialogStore.confirmationSlot.pending?.items).toEqual(['a.txt → a copy.txt']));
    });
});

/** Press a key where the browser would: on the element holding focus. */
async function pressKey(key: string, mods: { ctrl?: boolean } = {}) {
    return fireEvent.keyDown(document.activeElement as HTMLElement, { key, ctrlKey: mods.ctrl === true });
}

describe('the file list keyboard, wherever the panel holds focus', () => {
    beforeEach(() => {
        LISTING = NAV_LISTING;
    });

    /** Press a row, having focused it first the way a mouse press does. */
    async function clickRow(container: HTMLElement, path: string) {
        const row = rowEl(container, path)!;
        row.focus();
        await fireEvent.click(row);
    }

    it('cuts and pastes while the panel header holds focus', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await clickRow(container, `${ROOT}/a.txt`);
        const upload = container.querySelector<HTMLElement>('.file-actions .new-file-btn')!;
        upload.focus();
        expect(document.activeElement).toBe(upload);

        await pressKey('x', { ctrl: true });
        expect(rowEl(container, `${ROOT}/a.txt`)?.className).toContain('is-cut');

        await pressKey('v', { ctrl: true });
        await waitFor(() => expect(postedTo('/api/fs/move').length).toBe(1));
        expect(postedTo('/api/fs/move')[0]).toEqual({ paths: [`${ROOT}/a.txt`], dest: ROOT });
    });

    it('keeps the clipboard keys when navigating into a folder removes the focused row', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await clickRow(container, `${ROOT}/a.txt`);
        await pressKey('x', { ctrl: true });
        expect(rowEl(container, `${ROOT}/a.txt`)?.className).toContain('is-cut');

        // Directories are listed first, so this row is inside a folder that will hold nothing but the
        // folder above: the focused row is gone.
        await clickRow(container, `${ROOT}/empty`);
        await waitFor(() => expect(container.querySelectorAll('.file-browser-item').length).toBe(1));
        expect(document.activeElement).toBe(listEl(container));

        await pressKey('v', { ctrl: true });
        await waitFor(() => expect(postedTo('/api/fs/move').length).toBe(1));
        expect(postedTo('/api/fs/move')[0]).toEqual({ paths: [`${ROOT}/a.txt`], dest: `${ROOT}/empty` });
    });

    // With nothing selected, a key aimed at a row targets that row: the row the key arrived on is the
    // row that is cut, copied, or opened for a rename.
    it.each([
        { key: 'x', ctrl: true, path: `${ROOT}/a.txt`, cut: true, paste: '/api/fs/move' },
        { key: 'c', ctrl: true, path: `${ROOT}/b.txt`, cut: false, paste: '/api/fs/copy' },
    ])('carries $key to the row it arrived on and pastes it as $paste', async ({ key, ctrl, path, cut, paste }) => {
        const { container } = openBrowser();
        await loadRoot(container);

        rowEl(container, path)!.focus();
        await pressKey(key, { ctrl });
        expect(rowEl(container, path)?.className.includes('is-cut')).toBe(cut);

        await pressKey('v', { ctrl: true });
        await waitFor(() => expect(postedTo(paste).length).toBe(1));
        expect(postedTo(paste)[0]).toEqual({ paths: [path], dest: ROOT });
    });

    it('renames the row the key arrived on when nothing is selected', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        rowEl(container, `${ROOT}/a.txt`)!.focus();
        await pressKey('F2');

        const input = container.querySelector<HTMLInputElement>('.file-rename-input');
        expect(input?.value).toBe('a.txt');
        expect(posts).toEqual([]);
    });

    it('ignores a clipboard key aimed at the folder above', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await clickRow(container, `${ROOT}/docs`);
        await waitFor(() => expect(container.querySelectorAll('.file-browser-item').length).toBe(2));

        // The folder above is titled with the folder it leads to.
        rowEl(container, ROOT)!.focus();
        await pressKey('x', { ctrl: true });
        await pressKey('v', { ctrl: true });

        expect(container.querySelector('.is-cut')).toBeNull();
        expect(postedTo('/api/fs/move')).toEqual([]);
    });

    it('leaves the clipboard keys to the browser while the path field holds focus', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await clickRow(container, `${ROOT}/a.txt`);
        const pathField = container.querySelector<HTMLElement>('.file-browser-path-input')!;
        pathField.focus();
        await pressKey('x', { ctrl: true });
        await pressKey('v', { ctrl: true });

        expect(rowEl(container, `${ROOT}/a.txt`)?.className).not.toContain('is-cut');
        expect(posts).toEqual([]);
    });

    it('leaves the clipboard keys to the browser while a name is being typed', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        rowEl(container, `${ROOT}/a.txt`)!.focus();
        await pressKey('F2');
        const input = container.querySelector<HTMLInputElement>('.file-rename-input')!;
        expect(input.value).toBe('a.txt');
        await pressKey('x', { ctrl: true });
        await pressKey('v', { ctrl: true });

        expect(input.isConnected).toBe(true);
        expect(container.querySelector('.is-cut')).toBeNull();
        expect(posts).toEqual([]);
    });

    it('leaves the keys to the context menu while it is open', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        const row = rowEl(container, `${ROOT}/a.txt`)!;
        await fireEvent.contextMenu(row, { clientX: 60, clientY: 120 });
        const item = container.querySelector<HTMLElement>('.file-context-menu .menu-item')!;
        item.focus();
        await pressKey('Delete');

        expect(dialogStore.confirmationSlot.pending).toBeNull();
        expect(posts).toEqual([]);
    });
});

describe('the clipboard says what it took', () => {
    // The keyboard describe above leaves the module's listing as its own, so this one names the
    // listing it needs rather than inheriting whichever ran last.
    beforeEach(() => {
        LISTING = {
            [ROOT]: [
                { name: 'a.txt', isDir: false, path: `${ROOT}/a.txt` },
                { name: 'b.txt', isDir: false, path: `${ROOT}/b.txt` },
            ],
        };
    });

    const menuNamed = (container: HTMLElement, label: string) =>
        [...container.querySelectorAll<HTMLElement>('.file-context-menu .menu-item')]
            .find(el => el.textContent?.trim() === label)!;
    const barButton = (container: HTMLElement, label: string) =>
        container.querySelector<HTMLElement>(`.file-selection-bar .selection-btn[aria-label="${label}"]`)!;

    it.each([
        { key: 'c', toast: 'Copied 1 item' },
        { key: 'x', toast: 'Cut 1 item' },
    ])('announces a Ctrl+$key over one row as $toast', async ({ key, toast }) => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key, ctrlKey: true });

        expect(dialogStore.toast?.type).toBe('success');
        expect(dialogStore.toast?.message).toBe(toast);
    });

    it('counts every row a Ctrl+C took', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.click(rowEl(container, `${ROOT}/b.txt`)!, { ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'x', ctrlKey: true });

        expect(dialogStore.toast?.message).toBe(t('explorer.shared.cutCount', { count: 2 }));
    });

    it.each([
        { label: 'Copy', toast: 'Copied 2 items' },
        { label: 'Cut', toast: 'Cut 2 items' },
    ])('announces the action bar\'s $label button', async ({ label, toast }) => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.click(rowEl(container, `${ROOT}/b.txt`)!, { ctrlKey: true });
        await fireEvent.click(barButton(container, label));

        expect(dialogStore.toast?.message).toBe(toast);
    });

    it.each([
        { label: 'Copy', toast: 'Copied 1 item' },
        { label: 'Cut', toast: 'Cut 1 item' },
    ])('announces the context menu\'s $label item', async ({ label, toast }) => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.contextMenu(rowEl(container, `${ROOT}/a.txt`)!, { clientX: 60, clientY: 120 });
        await fireEvent.click(menuNamed(container, label));

        expect(dialogStore.toast?.message).toBe(toast);
    });

    // The key belongs to the browser's own copy whenever no row is held, so nothing was taken and
    // there is nothing to announce.
    it('announces nothing when a Ctrl+C holds no row', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.keyDown(listEl(container), { key: 'c', ctrlKey: true });

        expect(dialogStore.toast).toBeNull();
    });

    // Both announcements share one toast, so the operation's own answer outranks the claim that
    // started it.
    it('leaves the paste\'s toast up over the copy that preceded it', async () => {
        const { container } = openBrowser();
        await loadRoot(container);

        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key: 'c', ctrlKey: true });
        expect(dialogStore.toast?.message).toBe(t('explorer.shared.copiedCount', { count: 1 }));

        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await waitFor(() => expect(dialogStore.toast?.message).toBe(t('explorer.shared.pastedCount', { count: 1 })));
        await new Promise(r => setTimeout(r, 100));
        expect(dialogStore.toast?.message).toBe(t('explorer.shared.pastedCount', { count: 1 }));
    });
});

// The two listings a person copies between are never on screen together, so these tests mount one, tear
// it down, and mount the other: the panel is gone and the rows it copied are not.
describe('a paste that crosses trees', () => {
    const OTHER = '/srv/other';

    beforeEach(() => {
        LISTING = {
            [ROOT]: [{ name: 'a.txt', isDir: false, path: `${ROOT}/a.txt` }],
            [OTHER]: [{ name: 'inhere.txt', isDir: false, path: `${OTHER}/inhere.txt` }],
        };
    });

    async function enter(container: HTMLElement, dir: string) {
        const rows = LISTING[dir].length;
        const input = container.querySelector('.file-browser-path-input') as HTMLInputElement;
        input.value = dir;
        input.dispatchEvent(new Event('input', { bubbles: true }));
        await fireEvent.keyDown(input, { key: 'Enter' });
        await waitFor(() => expect(container.querySelectorAll('.file-browser-item').length).toBe(rows));
    }

    /** Take the one row of Alpha's listing with Ctrl+C or Ctrl+X, then close that panel. */
    async function takeFromAlpha(key: 'c' | 'x'): Promise<void> {
        const { container } = openBrowser({ projectId: 'proj-a' });
        await enter(container, ROOT);
        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key, ctrlKey: true });
        cleanup();
    }

    /** Open Beta's listing of the other folder and press Ctrl+V there. */
    async function pasteIntoBeta(): Promise<void> {
        const { container } = openBrowser({ projectId: 'proj-b', rootPath: OTHER });
        await enter(container, OTHER);
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
    }

    it('copies a row into another project, posting the project it came from', async () => {
        await takeFromAlpha('c');

        await pasteIntoBeta();

        await waitFor(() => expect(postedTo('/api/fs/copy').length).toBe(1));
        expect(postedTo('/api/fs/copy')[0]).toEqual({ paths: [`${ROOT}/a.txt`], dest: OTHER, fromProject: 'proj-a' });
        await waitFor(() => expect(dialogStore.toast?.message).toBe(t('explorer.shared.pastedCount', { count: 1 })));
    });

    it('cuts a row out of another project, posting the project it leaves', async () => {
        await takeFromAlpha('x');

        await pasteIntoBeta();

        await waitFor(() => expect(postedTo('/api/fs/move').length).toBe(1));
        expect(postedTo('/api/fs/move')[0]).toEqual({ paths: [`${ROOT}/a.txt`], dest: OTHER, fromProject: 'proj-a' });
    });

    it('dims nothing here for a cut whose rows live in another project', async () => {
        await takeFromAlpha('x');

        // Same path, other project: a row is greyed only in the tree its rows were cut from.
        const { container } = openBrowser({ projectId: 'proj-b' });
        await enter(container, ROOT);
        expect(rowEl(container, `${ROOT}/a.txt`)?.className).not.toContain('is-cut');
    });

    it('forgets the rows a paste could not land at all', async () => {
        responders = {
            '/api/fs/copy': (body) => ({
                status: 200,
                body: { done: [], failed: [{ from: body.paths[0], reason: 'it no longer exists' }] },
            }),
        };
        const { container } = openBrowser();
        await enter(container, ROOT);
        await fireEvent.click(rowEl(container, `${ROOT}/a.txt`)!);
        await fireEvent.keyDown(listEl(container), { key: 'c', ctrlKey: true });
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await waitFor(() => expect(postedTo('/api/fs/copy').length).toBe(1));

        await new Promise(r => setTimeout(r, 100));
        await fireEvent.keyDown(listEl(container), { key: 'v', ctrlKey: true });
        await new Promise(r => setTimeout(r, 30));
        expect(postedTo('/api/fs/copy').length).toBe(1);
    });
});
