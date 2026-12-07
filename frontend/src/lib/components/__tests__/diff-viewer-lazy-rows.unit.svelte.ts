// @vitest-environment jsdom
// What the panel draws for a file it has listed but not read. The working-tree manifest answers every
// changed path, and rows arrive only for the files the reader reaches, so a file with no rows yet is a
// file still being read — never an empty file, which is a claim about the repository.
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import DiffViewer from '$lib/components/DiffViewer.svelte';
import type { DiffFile, DiffRow } from '$lib/types/diff';
import { t } from '$lib/i18n';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/highlighter', () => ({
    highlightLinesAsync: vi.fn(async (lines: string[]) => lines.map(l => `<span class="hl">${l}</span>`)),
}));

function tracked(path: string, rows: DiffRow[], extra: Partial<DiffFile> = {}): DiffFile {
    return {
        path,
        rows,
        added: rows.filter(r => r.variant === 'added').length,
        removed: rows.filter(r => r.variant === 'removed').length,
        hasWorking: true,
        ...extra,
    };
}

afterEach(cleanup);

describe('a listed file whose rows have not arrived', () => {
    it('is drawn as still being read and asks for its rows once', async () => {
        const onEnsureRows = vi.fn();
        const file = tracked('a.ts', [], { rowsState: 'pending' });
        const { container } = render(DiffViewer, { props: { stagedFiles: [], unstagedFiles: [file], onEnsureRows } });

        expect(container.querySelector('.diff-empty-file-notice')).toBeNull();
        expect(container.querySelector('.diff-loading')).not.toBeNull();
        await waitFor(() => expect(onEnsureRows).toHaveBeenCalledWith('a.ts'));
    });

    // The rows that are here are the answer: a file the server says is empty is reported as empty, and
    // nothing is asked for it. `rowsState` absent is the same answer, which is how every producer that
    // hands rows over with the entry — a done task's snapshot, a ref comparison — keeps its behaviour.
    it('is reported as empty only once its rows have been read', async () => {
        const onEnsureRows = vi.fn();
        const loaded = tracked('empty.ts', [], { rowsState: 'loaded' });
        const whole = tracked('arrived-whole.ts', []);
        const { container } = render(DiffViewer, { props: { stagedFiles: [], unstagedFiles: [loaded, whole], onEnsureRows } });

        expect(container.querySelectorAll('.diff-empty-file-notice').length).toBe(2);
        expect(container.querySelector('.diff-loading')).toBeNull();
        expect(onEnsureRows).not.toHaveBeenCalled();
    });

    // A file whose rows are on screen keeps them while a re-read is under way: the agent's edit arriving
    // must not blank the lines the reader is looking at.
    it('keeps the rows it has while it is being re-read', async () => {
        const rows: DiffRow[] = [{ lineNumber: 1, variant: 'added', text: 'the line on screen' }];
        const { container } = render(DiffViewer, {
            props: { stagedFiles: [], unstagedFiles: [tracked('a.ts', rows, { rowsState: 'pending' })], onEnsureRows: vi.fn() },
        });

        expect(container.textContent).toContain('the line on screen');
        expect(container.querySelector('.diff-loading')).toBeNull();
    });

    // A read that failed stops asking on its own: the panel's effect asks again whenever the state
    // settles, so a route that keeps refusing would be driven by a file the reader never left. The reader
    // is the one who asks a second time.
    it('hands the next attempt to the reader after a read failed', async () => {
        const onEnsureRows = vi.fn();
        const file = tracked('a.ts', [], { rowsState: 'failed' });
        const { container } = render(DiffViewer, { props: { stagedFiles: [], unstagedFiles: [file], onEnsureRows } });

        expect(container.querySelector('.diff-empty-file-notice')).toBeNull();
        expect(container.querySelector('.diff-loading')).toBeNull();
        const button = container.querySelector('.diff-expand-btn');
        expect(button?.textContent).toContain(t('diff.shared.retry'));

        await fireEvent.click(button!);
        expect(onEnsureRows).toHaveBeenCalledWith('a.ts', true);
    });
});
