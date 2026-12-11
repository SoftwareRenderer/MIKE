// @vitest-environment jsdom
// What the panel draws for a file git moved without changing a line. The move has no hunk, and "Empty
// file" would be a claim about the file that git never made.
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import DiffViewer from '$lib/components/DiffViewer.svelte';
import type { DiffFile, DiffRow } from '$lib/types/diff';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/highlighter', () => ({
    highlightLinesAsync: vi.fn(async (lines: string[]) => lines.map(l => `<span class="hl">${l}</span>`)),
}));

const FROM = 'src/notes.md';
const TO = 'docs/notes.md';

function moved(path: string, rows: DiffRow[], extra: Partial<DiffFile> = {}): DiffFile {
    return {
        path,
        origPath: FROM,
        rows,
        added: rows.filter(r => r.variant === 'added').length,
        removed: rows.filter(r => r.variant === 'removed').length,
        hasWorking: true,
        rowsState: 'loaded',
        ...extra,
    };
}

function props(...files: DiffFile[]) {
    return { props: { stagedFiles: files, unstagedFiles: [], onEnsureRows: vi.fn() } };
}

afterEach(cleanup);

describe('a file the diff moved', () => {
    it('draws its own notice, naming both sides, and is never called empty', () => {
        const { container } = render(DiffViewer, props(moved(TO, [])));

        const notice = container.querySelector('.diff-renamed-notice');
        expect(notice).not.toBeNull();
        expect(container.querySelector('.diff-empty-file-notice')).toBeNull();
        expect(notice?.textContent).toContain(FROM);
        expect(notice?.textContent).toContain(TO);
    });

    it('wears the rename badge and names both sides of the move', () => {
        const { container } = render(DiffViewer, props(moved(TO, [])));

        expect(container.querySelector('.diff-status-badge')?.textContent).toBe('R');
        expect(container.querySelector('.diff-file-path')?.textContent).toContain(`${FROM} → ${TO}`);
    });

    it('draws the rows a moved file has, and no notice beside them', () => {
        const rows: DiffRow[] = [{ lineNumber: 1, variant: 'added', text: 'a line after the move' }];
        const { container } = render(DiffViewer, props(moved(TO, rows)));

        expect(container.textContent).toContain('a line after the move');
        expect(container.querySelector('.diff-empty-file-notice')).toBeNull();
        expect(container.querySelector('.diff-renamed-notice')).toBeNull();
    });
});
