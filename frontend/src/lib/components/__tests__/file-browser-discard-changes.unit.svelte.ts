import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import BranchFileBrowser from '$lib/components/BranchFileBrowser.svelte';
import DiscardSign from '$lib/components/DiscardSign.svelte';
import { dialogStore } from '$lib/stores';
import { t } from '$lib/i18n';

/**
 * The project explorer offers a discard the host decides on: the listing knows the rows, only the host knows
 * git. These cases read the menu of a row whose letter the host put there, and of the rows whose letter says
 * the same write would be a deletion.
 */

const PROJECT = 'proj-9';
const ROOT = '/srv/git/bear';

/** Porcelain, as git answers it. `src` carries a letter only through its child, and `A` and `?` name paths no
 *  commit holds — the rows that must never be offered the write. */
const STATUS = ' M tracked.txt\n M other.txt\n?? scratch.txt\nA  added.txt\n M src/nested.txt';

const LISTING: Record<string, { name: string; isDir: boolean; path: string }[]> = {
    [ROOT]: [
        { name: 'src', isDir: true, path: `${ROOT}/src` },
        { name: 'tracked.txt', isDir: false, path: `${ROOT}/tracked.txt` },
        { name: 'other.txt', isDir: false, path: `${ROOT}/other.txt` },
        { name: 'scratch.txt', isDir: false, path: `${ROOT}/scratch.txt` },
        { name: 'added.txt', isDir: false, path: `${ROOT}/added.txt` },
    ],
};

// What git reports now; a discard rewrites it, and the reload after the write must show the letter going.
let status = STATUS;
// Every POST the explorer made, so a refusal can be held to having asked for nothing.
let posts: { pathname: string; body: any }[] = [];
// What the discard answers; unset means it took every path it was given.
let discardAnswer: ((paths: string[]) => { applied: string[]; failed: { path: string; error: string }[] }) | null = null;

beforeEach(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false, media: query, onchange: null,
        addEventListener: () => {}, removeEventListener: () => {},
        addListener: () => {}, removeListener: () => {},
        dispatchEvent: () => false,
    }));
    status = STATUS;
    posts = [];
    discardAnswer = null;
    dialogStore.confirmationSlot.clear();
    dialogStore.toast = null;
    vi.stubGlobal('fetch', vi.fn(async (input: string, init?: RequestInit) => {
        const url = new URL(String(input), 'http://localhost');
        const json = (body: unknown, respStatus = 200) =>
            new Response(JSON.stringify(body), { status: respStatus, headers: { 'Content-Type': 'application/json' } });
        if (url.pathname === '/api/auth/session') return json({ authenticated: true, csrf_token: 'tok' });
        if (url.pathname.endsWith('/git/status')) return json({ clean: false, status, head: 'abc', authorName: '', authorEmail: '' });
        if (url.pathname === '/api/fs') return json({ entries: LISTING[url.searchParams.get('path') || ''] || [] });
        if (url.pathname.endsWith('/git/discard') && init?.method === 'POST') {
            const paths = JSON.parse(String(init.body)).paths as string[];
            posts.push({ pathname: url.pathname, body: { paths } });
            const outcome = discardAnswer?.(paths) ?? { applied: [...paths], failed: [] };
            // What git reports after the write: an applied path has lost its letter.
            status = status.split('\n').filter(l => !outcome.applied.some(p => l.endsWith(p))).join('\n');
            return json({ status: 'ok', action: 'discarded', ...outcome });
        }
        return json({ error: 'unexpected request' }, 404);
    }));
});

afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    dialogStore.confirmationSlot.clear();
    dialogStore.toast = null;
});

// The listing's own onMount is a no-op in this suite, so a watcher event is what pulls the first listing
// and, with it, the git status the host reads to badge its rows.
function openExplorer() {
    return render(BranchFileBrowser, {
        props: {
            projectId: PROJECT,
            projectPath: ROOT,
            sandboxEnabled: false,
            unsavedFiles: [] as string[],
            pendingFsEvent: { op: 'delete' as const, path: 'removed-by-the-task.txt' },
            onFileSelected: () => {},
            onPathChange: () => {},
        },
    });
}

const rowEl = (container: HTMLElement, name: string) =>
    container.querySelector<HTMLElement>(`.file-browser-item[title="${ROOT}/${name}"]`);
const menuEl = () => document.querySelector<HTMLElement>('.file-context-menu');
const menuLabels = () => [...(menuEl()?.querySelectorAll('.menu-label') ?? [])].map(e => e.textContent);
const menuItem = (label: string) =>
    [...(menuEl()?.querySelectorAll<HTMLButtonElement>('button') ?? [])]
        .find(b => b.querySelector('.menu-label')?.textContent === label);
const badgeOf = (container: HTMLElement, name: string) =>
    rowEl(container, name)?.querySelector('.git-status-badge')?.textContent ?? null;
const barButton = (container: HTMLElement, label: string) =>
    container.querySelector<HTMLElement>(`.file-selection-bar .selection-btn[aria-label="${label}"]`);

/** selectRows puts rows in the selection: one click, then ctrl for every row after it. */
async function selectRows(container: HTMLElement, ...names: string[]) {
    await fireEvent.click(rowEl(container, names[0])!);
    for (const name of names.slice(1)) await fireEvent.click(rowEl(container, name)!, { ctrlKey: true });
    await waitFor(() => expect(container.querySelector('.file-selection-bar')).toBeTruthy());
}

async function openRowMenu(container: HTMLElement, name: string) {
    await fireEvent.contextMenu(rowEl(container, name)!, { clientX: 30, clientY: 30 });
    await waitFor(() => expect(menuEl()).toBeTruthy());
}

async function loadExplorer() {
    const { container } = openExplorer();
    await waitFor(() => expect(container.querySelectorAll('.file-browser-item').length).toBe(5));
    // A badge is the proof both the listing and the status arrived.
    await waitFor(() => expect(badgeOf(container, 'tracked.txt')).toBe('M'));
    return container;
}

async function answerDialog(answer: boolean) {
    await waitFor(() => expect(dialogStore.confirmationSlot.pending).toBeTruthy());
    dialogStore.confirmationSlot.pending?._resolve?.(answer);
    dialogStore.confirmationSlot.clear();
}

describe('the project explorer asks before it throws a file away', () => {
    it('offers a modified row the write, between Rename and Delete', async () => {
        const container = await loadExplorer();

        await openRowMenu(container, 'tracked.txt');

        expect(menuLabels()).toEqual([
            t('explorer.shared.menuOpen'), t('explorer.shared.menuOpenWindow'), t('explorer.shared.menuDownload'), t('explorer.shared.menuInfo'),
            t('explorer.shared.menuCut'), t('explorer.shared.menuCopy'), t('explorer.shared.menuRename'), t('explorer.shared.menuDiscard'), t('explorer.shared.menuDelete'),
        ]);
    });

    it('offers it to nobody whose discard would be a deletion, nor to a folder', async () => {
        const container = await loadExplorer();

        for (const name of ['scratch.txt', 'added.txt', 'src']) {
            await openRowMenu(container, name);
            expect(menuLabels(), name).not.toContain(t('explorer.shared.menuDiscard'));
            await fireEvent.keyDown(menuEl()!, { key: 'Escape' });
        }
        // The folder row does carry a letter, from its child — the row's shape is what refuses it.
        expect(badgeOf(container, 'src')).toBe('M');
    });

    it('takes the whole selection in one request, after one confirmation', async () => {
        const container = await loadExplorer();

        await fireEvent.click(rowEl(container, 'tracked.txt')!);
        await fireEvent.click(rowEl(container, 'other.txt')!, { ctrlKey: true });
        await openRowMenu(container, 'other.txt');

        menuItem('Discard changes')!.click();

        await waitFor(() => expect(dialogStore.confirmationSlot.pending).toBeTruthy());
        // git.discardTitle, not settings.discardTitle: this is the branch browser's discard.
        expect(dialogStore.confirmationSlot.pending?.title).toBe(t('git.discardTitle'));
        expect(dialogStore.confirmationSlot.pending?.message)
            .toBe(t('git.discardTrackedMessage'));
        expect(dialogStore.confirmationSlot.pending?.items).toEqual(['tracked.txt', 'other.txt']);
        expect(dialogStore.confirmationSlot.pending?.variant).toBe('destructive');
        expect(posts, 'nothing is written before the answer').toEqual([]);

        await answerDialog(true);

        await waitFor(() => expect(posts.length).toBe(1));
        expect(posts[0].pathname).toBe(`/api/projects/${PROJECT}/git/discard`);
        expect(posts[0].body.paths).toEqual(['tracked.txt', 'other.txt']);
        await waitFor(() => expect(dialogStore.toast?.message).toBe(t('git.discardedCount', { count: 2 })));
    });

    it('loses the letter of a row whose changes went back to HEAD', async () => {
        const container = await loadExplorer();

        await openRowMenu(container, 'tracked.txt');
        menuItem('Discard changes')!.click();
        await answerDialog(true);

        await waitFor(() => expect(badgeOf(container, 'tracked.txt')).toBeNull());
        expect(badgeOf(container, 'scratch.txt')).toBe('?');
    });

    it('sends nothing when the confirmation is refused', async () => {
        const container = await loadExplorer();

        await openRowMenu(container, 'tracked.txt');
        menuItem('Discard changes')!.click();
        await answerDialog(false);

        await new Promise((resolve) => setTimeout(resolve, 30));
        expect(posts).toEqual([]);
        expect(badgeOf(container, 'tracked.txt')).toBe('M');
    });

    it('reports the path it refused and keeps that letter on its row', async () => {
        discardAnswer = (paths) => ({
            applied: paths.filter(p => p === 'tracked.txt'),
            failed: paths.filter(p => p !== 'tracked.txt').map(p => ({ path: p, error: 'path is in a submodule' })),
        });
        const container = await loadExplorer();

        await fireEvent.click(rowEl(container, 'tracked.txt')!);
        await fireEvent.click(rowEl(container, 'other.txt')!, { ctrlKey: true });
        await openRowMenu(container, 'tracked.txt');
        menuItem('Discard changes')!.click();
        await answerDialog(true);

        await waitFor(() => expect(dialogStore.toast?.type).toBe('error'));
        expect(dialogStore.toast?.message).toBe(t('git.discardFailedCount', { count: 1, error: 'path is in a submodule' }));
        await waitFor(() => expect(badgeOf(container, 'tracked.txt')).toBeNull());
        expect(badgeOf(container, 'other.txt')).toBe('M');
    });

    it('reports git\'s own sentence when it refused every path', async () => {
        discardAnswer = () => ({ applied: [], failed: [{ path: 'tracked.txt', error: 'index.lock exists' }] });
        const container = await loadExplorer();

        await openRowMenu(container, 'tracked.txt');
        menuItem('Discard changes')!.click();
        await answerDialog(true);

        await waitFor(() => expect(dialogStore.toast?.type).toBe('error'));
        expect(dialogStore.toast?.message).toBe('index.lock exists');
    });

    it('offers nothing when the selection holds a file no commit holds', async () => {
        const container = await loadExplorer();

        await fireEvent.click(rowEl(container, 'tracked.txt')!);
        await fireEvent.click(rowEl(container, 'scratch.txt')!, { ctrlKey: true });
        await openRowMenu(container, 'tracked.txt');

        expect(menuLabels()).not.toContain(t('explorer.shared.menuDiscard'));
        expect(menuLabels()).toContain(t('explorer.shared.menuDelete'));
    });
});

/**
 * The bar is the row menu's touch equivalent: a phone has no right button, so a control the bar lacks is one
 * nobody can reach. The menu cases above keep what both surfaces share — the confirmation's wording, the
 * refusal that sends nothing. These cases cover only what is the bar's own: which rows open the control, and
 * what its click sends.
 */
describe('the explorer\'s selection bar reaches the same discard as its menu', () => {
    it('takes the whole bar selection in one request, after one confirmation', async () => {
        const container = await loadExplorer();

        await selectRows(container, 'tracked.txt', 'other.txt');
        const discard = barButton(container, t('explorer.shared.menuDiscard'));
        expect(discard, 'an all-changed selection opens the control').toBeTruthy();

        discard!.click();

        // This wait is the proof the click asked first: a write with no confirmation leaves nothing to answer.
        await waitFor(() => expect(dialogStore.confirmationSlot.pending).toBeTruthy());
        expect(dialogStore.confirmationSlot.pending?.items).toEqual(['tracked.txt', 'other.txt']);

        await answerDialog(true);

        await waitFor(() => expect(posts.length).toBe(1));
        expect(posts[0].pathname).toBe(`/api/projects/${PROJECT}/git/discard`);
        expect(posts[0].body.paths).toEqual(['tracked.txt', 'other.txt']);
    });

    it('offers no control when the selection holds an untracked file or a folder', async () => {
        const container = await loadExplorer();

        for (const others of [['scratch.txt'], ['added.txt'], ['src']] as string[][]) {
            await selectRows(container, 'tracked.txt', ...others);
            // Delete proves the bar is up, so a missing discard is a refusal and not a missing bar.
            expect(barButton(container, t('explorer.shared.menuDelete')), 'the bar is up').toBeTruthy();
            expect(barButton(container, t('explorer.shared.menuDiscard')), others.join('+')).toBeNull();
            await fireEvent.click(barButton(container, t('explorer.shared.selectionClear'))!);
        }
    });

    it('draws the control with the discard shape, never the delete shape', async () => {
        const { container } = render(DiscardSign, { props: { size: 14 } });
        const shape = container.querySelector('svg path')?.getAttribute('d');
        expect(shape, 'the discard shape exists').toBeTruthy();

        const explorer = await loadExplorer();

        await selectRows(explorer, 'tracked.txt', 'other.txt');

        expect(barButton(explorer, t('explorer.shared.menuDiscard'))!.querySelector('svg path')?.getAttribute('d'))
            .toBe(shape);
    });
});
