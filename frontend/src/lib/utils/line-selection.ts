/** Pure helpers for the "select lines in the editor gutter → create task" flow. */

/** Inclusive 1-based document line range. */
export interface LineRange {
    start: number;
    end: number;
}

/**
 * resolveGutterClickRange answers the inclusive line range a gutter click selects: a multi-line
 * selection containing the clicked line, otherwise that line alone.
 */
export function resolveGutterClickRange(
    clickedLine: number,
    highlighted: LineRange | null,
): LineRange {
    if (
        highlighted &&
        highlighted.end > highlighted.start &&
        clickedLine >= highlighted.start &&
        clickedLine <= highlighted.end
    ) {
        return { start: highlighted.start, end: highlighted.end };
    }
    return { start: clickedLine, end: clickedLine };
}

/**
 * The path this file's tree knows it by — what `GET /api/fs/read` reads and what a task description
 * header names. The editor holds the path its listing handed over: the host path for a plain project,
 * the container mount for a sandboxed one, so both roots are offered. Neither root is guessed from a
 * folder name; an unrecognized path is returned as-is so the description still carries a usable path.
 */
export function toProjectRelative(filePath: string, hostRoot: string, containerRoot = ''): string {
    if (!filePath) return '';
    for (const root of [hostRoot, containerRoot]) {
        const cut = (root || '').replace(/\/+$/, '');
        if (cut && filePath.startsWith(cut + '/')) return filePath.slice(cut.length + 1);
    }
    return filePath;
}

/**
 * The prefilled description for a gutter line selection — a header line, then one numbered line per
 * selected line:
 *
 *     src/main.go:10-12
 *     10: func main() {
 *     11: \tfmt.Println("hi")
 *     12: }
 *
 * `startLine` is the 1-based first selected line; `lines` holds the line texts in order (length ≥ 1).
 * One selected line gets a `path:N` header without a range.
 */
function formatLineSelection(relativePath: string, startLine: number, lines: string[]): string {
    const path = relativePath || 'unknown-file';
    const header = lines.length > 1
        ? `${path}:${startLine}-${startLine + lines.length - 1}`
        : `${path}:${startLine}`;
    const body = lines.map((text, i) => `${startLine + i}: ${text}`).join('\n');
    return `${header}\n${body}`;
}

/**
 * The full prefilled description: two leading newlines, so the caret starts above the reference block
 * and the operator types the description, not the code.
 */
export function buildLineSelectionPrompt(sel: { relativePath: string; startLine: number; lines: string[] }): string {
    return '\n\n' + formatLineSelection(sel.relativePath, sel.startLine, sel.lines);
}
