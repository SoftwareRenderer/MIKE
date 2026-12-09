import { describe, it, expect } from 'vitest';
import { diffOpensExpanded, isTruncated, truncatedRows, truncateIndex } from '../diff-fit';
import { buildSideBySideRows } from '../diff-parser';
import type { DiffFile, DiffRow } from '$lib/types/diff';

/* The heights below come from the model in `diff-fit.ts` — 28px a row, 70px a file's chrome, 24px the
   split column header, 36px the "Show all changes" row, two screens of budget — and each case names its
   own sum, so a constant moved on its own fails the case whose arithmetic it breaks. */

function rows(spec: Array<[DiffRow['variant'], number]>): DiffRow[] {
    const out: DiffRow[] = [];
    for (const [variant, count] of spec) {
        for (let i = 0; i < count; i++) out.push({ variant, lineNumber: i, text: `${variant}-${i}` });
    }
    return out;
}

function file(path: string, rowList: DiffRow[]): DiffFile {
    return {
        path,
        rows: rowList,
        added: rowList.filter((r) => r.variant === 'added').length,
        removed: rowList.filter((r) => r.variant === 'removed').length,
    };
}

/** The panel's verdict at one reading-area height. */
function opensAt(heightPx: number, files: DiffFile[], split = false): boolean {
    return diffOpensExpanded(files, heightPx, split);
}

describe('the commit panel opens a commit it can read', () => {
    it('collapses a commit that grows past two screens', () => {
        const threeFiles = [
            file('a/one.go', rows([['context', 10]])),
            file('a/two.go', rows([['context', 10]])),
            file('a/three.go', rows([['context', 10]])),
        ];
        // 3 × (70 + 10 × 28) = 1050px of diff.
        expect(opensAt(525, threeFiles)).toBe(true);
        expect(opensAt(524, threeFiles)).toBe(false);
    });

    it('leaves the diff open when nobody has measured the reading area', () => {
        const huge = [file('a/big.go', rows([['added', 400]]))];
        expect(opensAt(0, huge)).toBe(true);
        expect(opensAt(-1, huge)).toBe(true);
    });

    it('opens a commit whose files draw no rows at all', () => {
        const binaries = Array.from({ length: 5 }, (_, i) => file(`a/img${i}.png`, []));
        expect(opensAt(200, binaries)).toBe(true);
        // 5 × 70 = 350px of headers.
        expect(opensAt(170, binaries)).toBe(false);
    });

    it('opens nothing when the commit holds nothing', () => {
        expect(opensAt(0, [])).toBe(true);
        expect(opensAt(200, [])).toBe(true);
    });

    it('prices a truncated file at the rows it shows before it is asked for more', () => {
        const big = [file('a/big.go', rows([['added', 100]]))];
        // 70 + 60 × 28 + 36 = 1786px: the kept rows and the button that reveals the rest, not the
        // 100 rows the file really holds.
        expect(opensAt(893, big)).toBe(true);
        expect(opensAt(892, big)).toBe(false);
    });

    it('pairs a truncated file in the split view before it prices it', () => {
        // 30 removals and 31 additions: truncation keeps 60 change rows, which pair into 30 lines.
        // 70 + 24 + 30 × 28 + 36 = 970px.
        const mixed = [file('a/mix.go', rows([['removed', 30], ['added', 31]]))];
        expect(opensAt(485, mixed, true)).toBe(true);
        expect(opensAt(484, mixed, true)).toBe(false);
    });

    it('prices the split view by its paired columns and the unified view by its rows', () => {
        // Four removals beside two additions: six rows unified, four lines split.
        const unbalanced = [file('a/mix.go', rows([['removed', 4], ['added', 2]]))];
        expect(opensAt(110, unbalanced, true)).toBe(true);   // 70 + 24 + 4 × 28 = 206 ≤ 220
        expect(opensAt(110, unbalanced, false)).toBe(false); // 70 + 6 × 28 = 238 > 220
    });

    it('counts a split file the way the renderer pairs it', () => {
        const unbalanced = rows([['removed', 4], ['added', 2]]);
        const fourContexts = rows([['context', 4]]);
        expect(buildSideBySideRows(unbalanced)).toHaveLength(buildSideBySideRows(fourContexts).length);
        // The same height, so the same verdict at the boundary: 70 + 24 + 4 × 28 = 206.
        expect(opensAt(103, [file('a/mix.go', unbalanced)], true)).toBe(true);
        expect(opensAt(102, [file('a/mix.go', unbalanced)], true)).toBe(false);
        expect(opensAt(103, [file('a/ctx.go', fourContexts)], true)).toBe(true);
        expect(opensAt(102, [file('a/ctx.go', fourContexts)], true)).toBe(false);
    });

    it('charges every file its own header and margins', () => {
        const twoFiles = [file('a/one.go', rows([['context', 1]])), file('a/two.go', rows([['context', 1]]))];
        const oneFile = [file('a/one.go', rows([['context', 2]]))];
        // 2 × 98 against one file's 98, with a 136px budget.
        expect(opensAt(68, twoFiles, false)).toBe(false);
        expect(opensAt(68, oneFile, false)).toBe(true);
    });
});

describe('truncation counts change lines, not rows', () => {
    it('leaves a long file with few changes alone', () => {
        const mostlyContext = [...rows([['context', 500]]), ...rows([['added', 5]])];
        expect(isTruncated(mostlyContext)).toBe(false);
        expect(truncateIndex(mostlyContext)).toBe(505);
    });

    it('slices at the last change line it can show', () => {
        const many = rows([['context', 3], ['added', 65]]);
        expect(isTruncated(many)).toBe(true);
        expect(truncateIndex(many)).toBe(63);
        expect(truncatedRows(many).at(-1)!.text).toBe('added-59');
    });

    it('leaves a file at the threshold alone', () => {
        const exact = rows([['added', 60]]);
        expect(isTruncated(exact)).toBe(false);
        expect(truncateIndex(exact)).toBe(60);
    });
});
