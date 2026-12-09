// @vitest-environment jsdom
// The commit panel of the File Explorer collapses whole files. Whether it starts collapsed is the
// commit's size against its reading area, so each case sets that area and reads the panel back. The
// highlight pass is watched too: a panel that starts collapsed but still parsed every hidden row
// collapsed nothing.
import { describe, it, expect, vi, beforeAll, afterAll, beforeEach, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import CommitDiffOverlay from '$lib/components/CommitDiffOverlay.svelte';
import type { DiffFile, DiffRow } from '$lib/types/diff';
import type { GitCommit } from '$lib/types';
import { t } from '$lib/i18n';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));

/** Paths the highlighter was asked for, so a collapsed commit can be shown to have asked for none. */
const { highlightedPaths } = vi.hoisted(() => ({ highlightedPaths: [] as string[] }));
vi.mock('$lib/highlighter', () => ({
    highlightLinesAsync: async (lines: string[], path: string) => {
        highlightedPaths.push(path);
        return lines.map(() => '');
    },
}));

const commit: GitCommit = { hash: 'ccc333', short: 'ccc333', subject: 's', author: 'a', date: '2026-01-01', parents: ['bbb222'] };

/** The height the panel's reading area reports. The model prices a row at 28px: 4000px fits a small
 *  commit, 200px makes an ordinary one too tall. */
let readingArea = 0;

// jsdom measures every element at 0px. The getter shadows jsdom's own on Element.prototype for the run,
// and is deleted afterwards so it cannot leak into another file.
beforeAll(() => {
    Object.defineProperty(HTMLElement.prototype, 'clientHeight', { configurable: true, get: () => readingArea });
});
afterAll(() => {
    delete (HTMLElement.prototype as unknown as { clientHeight?: number }).clientHeight;
});

function rowsOf(variant: DiffRow['variant'], count: number): DiffRow[] {
    return Array.from({ length: count }, (_, i) => ({ variant, lineNumber: i, text: `${variant}-${i}` }));
}

function changedFile(path: string, addedCount: number): DiffFile {
    return { path, rows: rowsOf('added', addedCount), added: addedCount, removed: 0 };
}

function openPanel(files: DiffFile[], props: Record<string, unknown> = {}) {
    return render(CommitDiffOverlay, {
        props: {
            commit,
            files,
            loading: false,
            projectId: 'p1',
            onClose: () => {},
            onNavigate: () => {},
            onFileSelected: () => {},
            hasPrev: false,
            hasNext: false,
            isMobile: false,
            ...props,
        },
    });
}

const headers = (c: HTMLElement) => [...c.querySelectorAll<HTMLButtonElement>('button.diff-file-header')];
const bulk = (c: HTMLElement) => c.querySelector<HTMLButtonElement>('button.diff-summary')!;
/** The body a file section draws when it is open; absent when the file is collapsed. */
const bodies = (c: HTMLElement) => [...c.querySelectorAll('.diff-sbs-body, .diff-unified-body, .diff-binary-notice')];
/** The new column's lines: what a file's body really draws. */
const rightLines = (c: HTMLElement) => c.querySelectorAll('.diff-sbs-right .diff-sbs-line').length;
const revealButton = (c: HTMLElement) => c.querySelector<HTMLButtonElement>('.diff-expand-btn');

beforeEach(() => {
    highlightedPaths.length = 0;
    readingArea = 4000;
});
afterEach(() => {
    cleanup();
});

describe('the panel opens a commit the reader can read at once', () => {
    it('collapses every file of a commit taller than two screens of the reading area', async () => {
        readingArea = 200;
        const { container } = openPanel([changedFile('a/one.go', 40), changedFile('a/two.go', 40)]);
        await tick();
        expect(headers(container)).toHaveLength(2);
        expect(bodies(container)).toHaveLength(0);
        expect(bulk(container).getAttribute('aria-expanded')).toBe('false');
    });

    it('opens every file of a commit that fits the reading area', async () => {
        const { container } = openPanel([changedFile('a/one.go', 4), changedFile('a/two.go', 4)]);
        await tick();
        expect(bodies(container)).toHaveLength(2);
        expect(bulk(container).getAttribute('aria-expanded')).toBe('true');
    });

    it('parses no row of a commit it collapsed, and only what it opens', async () => {
        readingArea = 200;
        const { container } = openPanel([changedFile('a/one.go', 40), changedFile('a/two.go', 40)]);
        await tick();
        expect(highlightedPaths).toHaveLength(0);

        await fireEvent.click(headers(container)[0]!);
        await waitFor(() => expect(highlightedPaths).toContain('one.go'));
        expect(highlightedPaths).not.toContain('two.go');
    });

    it('collapses a new commit even after the reader collapsed the last one', async () => {
        const { container, rerender } = openPanel([changedFile('a/small.go', 2)]);
        await tick();
        await fireEvent.click(headers(container)[0]!);
        await waitFor(() => expect(bodies(container)).toHaveLength(0));

        readingArea = 200;
        rerender({ commit: { ...commit, hash: 'ddd444', short: 'ddd444' }, files: [changedFile('a/big.go', 200)] });
        await waitFor(() => expect(bulk(container).getAttribute('aria-expanded')).toBe('false'));
        expect(bodies(container)).toHaveLength(0);
    });

    it('does not carry the reader’s collapse onto the next commit', async () => {
        const { container, rerender } = openPanel([changedFile('a/small.go', 2)]);
        await tick();
        await fireEvent.click(headers(container)[0]!);
        await waitFor(() => expect(bodies(container)).toHaveLength(0));

        rerender({ commit: { ...commit, hash: 'ddd444', short: 'ddd444' }, files: [changedFile('a/other.go', 2)] });
        await waitFor(() => expect(bodies(container)).toHaveLength(1));
    });
});

describe('the bulk control', () => {
    it('collapses every file and opens them again', async () => {
        const { container } = openPanel([changedFile('a/one.go', 4), changedFile('a/two.go', 4), changedFile('a/three.go', 4)]);
        await tick();

        await fireEvent.click(bulk(container));
        await waitFor(() => expect(bodies(container)).toHaveLength(0));
        expect(bulk(container).getAttribute('aria-expanded')).toBe('false');
        expect(bulk(container).getAttribute('title')).toBe(t('diff.expandAllFiles'));

        await fireEvent.click(bulk(container));
        await waitFor(() => expect(bodies(container)).toHaveLength(3));
        expect(bulk(container).getAttribute('aria-expanded')).toBe('true');
        expect(bulk(container).getAttribute('title')).toBe(t('diff.collapseAllFiles'));
    });

    it('collapses what the reader left open when only some files are collapsed', async () => {
        const { container } = openPanel([changedFile('a/one.go', 4), changedFile('a/two.go', 4)]);
        await tick();
        await fireEvent.click(headers(container)[1]!);
        await waitFor(() => expect(bodies(container)).toHaveLength(1));

        await fireEvent.click(bulk(container));
        await waitFor(() => expect(bodies(container)).toHaveLength(0));
    });

    it('leaves each file header a control of its own', async () => {
        const { container } = openPanel([changedFile('a/one.go', 4), changedFile('a/two.go', 4)]);
        await tick();
        await fireEvent.click(headers(container)[0]!);
        await waitFor(() => expect(bodies(container)).toHaveLength(1));
        expect(headers(container)[0]!.getAttribute('aria-expanded')).toBe('false');
        expect(headers(container)[1]!.getAttribute('aria-expanded')).toBe('true');
    });
});

describe('the row that reveals the rest of a long file', () => {
    it('is still the reader’s once the whole commit has been collapsed and opened again', async () => {
        const { container } = openPanel([changedFile('a/long.go', 100)]);
        await tick();
        await waitFor(() => expect(revealButton(container)).toBeTruthy());
        expect(rightLines(container)).toBe(60);

        await fireEvent.click(bulk(container));
        await waitFor(() => expect(bodies(container)).toHaveLength(0));
        await fireEvent.click(bulk(container));
        await waitFor(() => expect(revealButton(container)).toBeTruthy());
        expect(rightLines(container)).toBe(60);

        await fireEvent.click(revealButton(container)!);
        await waitFor(() => expect(rightLines(container)).toBe(100));
        expect(revealButton(container)).toBeNull();
    });
});
