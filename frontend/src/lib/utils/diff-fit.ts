import type { DiffFile, DiffRow } from '$lib/types/diff';

// Height model for the commit diff panel. That panel collapses every file of a commit that is too tall to
// read, and it must decide before it builds any rows, so the prices here come from row counts rather
// than from a render. Each constant is a slight over-estimate, so a commit called small is small.

/** TRUNCATE_AFTER is the number of change lines a file shows before it is truncated. */
const TRUNCATE_AFTER = 60;

/** ROW_PX is one diff row: the shared diff stylesheet sets its line-height to 1.75rem. */
const ROW_PX = 28;

/** FILE_CHROME_PX is a file's own height: its header, the card border, and its section margins. */
const FILE_CHROME_PX = 70;

/** SPLIT_HEADER_PX is the Old/New column header. The unified view has none. */
const SPLIT_HEADER_PX = 24;

/** EXPAND_ROW_PX is the "Show all changes" row a truncated file adds below its rows. */
const EXPAND_ROW_PX = 36;

/** SCREEN_BUDGET is how many screens of the reading area an open commit may fill. */
const SCREEN_BUDGET = 2;

/** truncateIndex returns the number of rows a file shows unasked. It stops after the TRUNCATE_AFTER-th
 *  change line, and returns every row when the file holds fewer changes than that. */
export function truncateIndex(rows: readonly DiffRow[]): number {
    let changes = 0;
    for (let i = 0; i < rows.length; i++) {
        const variant = rows[i]!.variant;
        if (variant !== 'added' && variant !== 'removed') continue;
        changes++;
        if (changes > TRUNCATE_AFTER) return i;
    }
    return rows.length;
}

/** truncatedRows returns the rows a file shows before the reader asks for the rest. */
export function truncatedRows(rows: readonly DiffRow[]): DiffRow[] {
    return rows.slice(0, truncateIndex(rows));
}

/** isTruncated reports whether a file holds more change lines than the panel shows unasked. */
export function isTruncated(rows: readonly DiffRow[]): boolean {
    return truncateIndex(rows) < rows.length;
}

// sideBySideRowCount counts the lines a file's two columns draw, following buildSideBySideRows: a
// context row is one line, and a removed run beside an added run is as tall as its taller side.
function sideBySideRowCount(rows: readonly DiffRow[]): number {
    let count = 0;
    let i = 0;
    while (i < rows.length) {
        if (rows[i]!.variant === 'context') {
            count++;
            i++;
            continue;
        }
        let removed = 0;
        while (i < rows.length && rows[i]!.variant === 'removed') { removed++; i++; }
        let added = 0;
        while (i < rows.length && rows[i]!.variant === 'added') { added++; i++; }
        count += Math.max(removed, added);
    }
    return count;
}

/** visibleLineCount returns the lines a file draws unasked in the view the panel is in. */
function visibleLineCount(rows: readonly DiffRow[], split: boolean): number {
    if (!split) return truncateIndex(rows);
    return sideBySideRowCount(truncatedRows(rows));
}

// estimatedHeightPx prices every file as the panel would draw it, collapsed ones included. A file with
// no rows — binary, deleted, empty — costs its chrome alone.
function estimatedHeightPx(files: readonly DiffFile[], split: boolean): number {
    let height = 0;
    for (const file of files) {
        height += FILE_CHROME_PX + (split ? SPLIT_HEADER_PX : 0) + visibleLineCount(file.rows, split) * ROW_PX;
        if (isTruncated(file.rows)) height += EXPAND_ROW_PX;
    }
    return height;
}

/**
 * diffOpensExpanded decides the commit panel's starting state: true opens every file's diff, false
 * starts every file collapsed, with the header's bulk control as the way in.
 *
 * A height of 0 means the panel was never laid out — a hidden tab, a detached render. That is no
 * measurement, so the commit opens instead of hiding behind a click nobody asked for.
 */
export function diffOpensExpanded(files: readonly DiffFile[], viewportHeightPx: number, split: boolean): boolean {
    if (viewportHeightPx <= 0) return true;
    return estimatedHeightPx(files, split) <= SCREEN_BUDGET * viewportHeightPx;
}
