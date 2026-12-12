import { describe, it, expect } from 'vitest';
import { toDiffFiles } from '$lib/api/git';
import type { ApiDiffRow } from '$lib/types/diff';

/**
 * The four numbers are how a browser points at one change, so they have to arrive. `toDiffFiles` is the one
 * place the server's parse becomes the client's rows, and it also runs the word-level pairing that rebuilds
 * a changed row's object — which is where a `block` would quietly stop reaching the panel.
 */

const RUN = { oldStart: 3, oldLines: 1, newStart: 3, newLines: 2 };

function file(rows: ApiDiffRow[]) {
    return { path: 'a.ts', added: 2, removed: 1, rows };
}

describe('the spans a block revert is named by', () => {
    it('ride through the mapping onto the row that opens the run', () => {
        const rows: ApiDiffRow[] = [
            { lineNumber: 2, variant: 'context', text: 'const a = 1;' },
            { lineNumber: 3, variant: 'removed', text: 'const b = 2;', block: RUN },
            { lineNumber: 3, variant: 'added', text: 'const b = 3;' },
            { lineNumber: 4, variant: 'added', text: 'const c = 4;' },
            { lineNumber: 5, variant: 'context', text: 'const d = 5;' },
        ];

        const [mapped] = toDiffFiles([file(rows)]);
        expect(mapped?.rows[1]?.block).toEqual(RUN);
        // The rows the run continues over are not controls, and neither is a row outside it.
        expect(mapped?.rows[0]?.block).toBeUndefined();
        expect(mapped?.rows[2]?.block).toBeUndefined();
        expect(mapped?.rows[3]?.block).toBeUndefined();
    });

    it('survive the word-level pairing that rebuilds a modified pair', () => {
        const rows: ApiDiffRow[] = [
            { lineNumber: 1, variant: 'removed', text: 'let value = old;', block: RUN },
            { lineNumber: 1, variant: 'added', text: 'let value = newer;' },
        ];

        const [mapped] = toDiffFiles([file(rows)]);
        expect(mapped?.rows[0]?.segments?.length).toBeGreaterThan(0);
        expect(mapped?.rows[0]?.block).toEqual(RUN);
    });

    it('travel with the committed half, whose rows arrive with the entry', () => {
        const rows: ApiDiffRow[] = [{ lineNumber: 7, variant: 'added', text: 'shipped();', block: RUN }];
        const working: ApiDiffRow[] = [{ lineNumber: 1, variant: 'context', text: 'const a = 1;' }];

        const [mapped] = toDiffFiles([{ ...file(working), committedRows: rows }]);
        expect(mapped?.committedRows?.[0]?.block).toEqual(RUN);
    });
});
