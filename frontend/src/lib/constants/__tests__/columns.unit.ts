/**
 * One table now feeds the board, the task view's section headers and the bulk-move menu. What breaks
 * when it drifts is a card that shows on no column, or a column header painted in another column's
 * colour. The ids are the wire format `types.ParseStatus` accepts in Go, so they are asserted exactly;
 * the labels are catalog keys, so only their presence is asserted — a translation pack rewrites the
 * sentences.
 */
import { describe, it, expect } from 'vitest';
import { BOARD_COLUMNS } from '$lib/constants/columns';
import { createStatusLabel } from '$lib/utils/subtask-status';

describe('BOARD_COLUMNS', () => {
    it('holds the four wire ids in board order', () => {
        expect(BOARD_COLUMNS.map(c => c.id)).toEqual(['backlog', 'in_progress', 'review', 'done']);
    });

    it('names each column the colour token named after it', () => {
        for (const col of BOARD_COLUMNS) {
            expect(col.color).toBe(`var(--color-column-${col.id.replace('_', '-')})`);
        }
    });

    it('gives every column a catalog key, so no header renders the raw id', () => {
        const labelOf = createStatusLabel(BOARD_COLUMNS);
        for (const col of BOARD_COLUMNS) {
            expect(labelOf(col.id)).not.toBe(col.id);
        }
    });

    it('echoes a status the table does not name, rather than calling it a known column', () => {
        expect(createStatusLabel(BOARD_COLUMNS)('parking_lot')).toBe('parking_lot');
    });
});
