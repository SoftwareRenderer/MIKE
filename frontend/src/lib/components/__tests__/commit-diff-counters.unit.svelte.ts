// @vitest-environment jsdom
// The commit panel's `+a -d` numbers: the summary over the file list and the pair beside each file are the
// same git counts, whatever the change-line budget left in the patch.
import { describe, it, expect, afterEach, vi } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import CommitDiffOverlay from '$lib/components/CommitDiffOverlay.svelte';
import type { DiffFile, DiffRow } from '$lib/types/diff';
import type { GitCommit } from '$lib/types';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/highlighter', () => ({
    highlightLinesAsync: async (lines: string[]) => lines.map(() => ''),
}));

afterEach(cleanup);

const commit: GitCommit = { hash: 'ccc333', short: 'ccc333', subject: 's', author: 'a', date: '2026-01-01', parents: ['bbb222'] };

function lineStats(el: Element | null | undefined): string {
    const added = el?.querySelector('.diff-stat-added')?.textContent ?? '+0';
    const removed = el?.querySelector('.diff-stat-removed')?.textContent ?? '-0';
    return `${added} ${removed}`;
}

function addedRows(count: number): DiffRow[] {
    return Array.from({ length: count }, (_, i) => ({ variant: 'added', lineNumber: i, text: `line ${i}` }));
}

describe('the commit panel counts', () => {
    it('says how many lines a file changed past the rows it was sent', () => {
        const cut: DiffFile = {
            path: 'big.go',
            rows: addedRows(60),
            added: 59,
            removed: 1,
            origAdded: 200,
            origRemoved: 4,
            truncated: true,
        };
        const { container } = render(CommitDiffOverlay, {
            props: {
                commit, files: [cut], loading: false, projectId: 'p1',
                onClose: () => {}, onNavigate: () => {}, onFileSelected: () => {},
                hasPrev: false, hasNext: false, isMobile: false,
            },
        });

        expect(lineStats(container.querySelector('button.diff-summary'))).toBe('+200 -4');
        expect([...container.querySelectorAll('.diff-file-header')].map(lineStats)).toEqual(['+200 -4']);
    });
});
