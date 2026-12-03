import { diffLines } from 'diff';

/** DiffMarker is what the editor gutter paints on one line. */
export type DiffMarker =
    | { type: 'context' }
    | { type: 'added' }
    | { type: 'removed'; text: string }
    | { type: 'modified'; removedText: string };

/**
 * mergeMarkers puts the server's markers and the working-tree delta markers on one line map.
 *
 * The server markers are the diff between HEAD and the file on disk at load time. The delta markers
 * are what a person changed in the editor after that. mergeMarkers shifts the server markers onto the
 * current document before it merges the two, because an insertion or a deletion moves them.
 *
 * @param serverMarkers - Markers from the server (diff vs HEAD), keyed by baseline line number (1-based)
 * @param baselineContent - File content as read from disk, before the person's edits
 * @param currentContent - Editor content after those edits
 * @return Map of current-document line number to marker types
 */
export function mergeMarkers(
    serverMarkers: Map<number, string[]> | null,
    baselineContent: string,
    currentContent: string,
): Map<number, string[]> {
    if (baselineContent === currentContent) {
        // Without an edit the server markers already describe the current document.
        return serverMarkers ?? new Map();
    }

    const baselineToCurrent = new Map<number, number>();
    const diffs = diffLines(baselineContent, currentContent);
    let baselinePos = 0; // 0-based index into baseline lines
    let currentLine = 1; // 1-based current document line
    let addedCount = 0;  // total added lines so far
    let removedCount = 0; // total removed lines so far

    for (const part of diffs) {
        if (part.value === '') continue;
        const lines = splitLines(part.value);

        if (part.removed && !part.added) {
            removedCount += lines.length;
            baselinePos += lines.length;
        } else if (part.added && !part.removed) {
            addedCount += lines.length;
            for (let i = 0; i < lines.length; i++) {
                currentLine++;
            }
        } else {
            for (let i = 0; i < lines.length; i++) {
                baselineToCurrent.set(baselinePos + 1, currentLine);
                baselinePos++;
                currentLine++;
            }
        }
    }

    // An added line exists only in the current document, so it can carry a delta marker and no server
    // marker.

    const shifted = new Map<number, string[]>();
    if (serverMarkers) {
        for (const [baselineLn, types] of serverMarkers) {
            const currentLn = baselineToCurrent.get(baselineLn);
            if (currentLn !== undefined) {
                shifted.set(currentLn, types);
            }
            // The mapping omits a baseline line the change deleted, so nothing marks it.
        }
    }

    const deltaMarkers = computeDiffMarkers(baselineContent, currentContent);

    const merged = new Map<number, string[]>();

    for (const [ln, types] of shifted) {
        const existing = merged.get(ln);
        if (existing) {
            merged.set(ln, [...existing, ...types]);
        } else {
            merged.set(ln, [...types]);
        }
    }

    for (let i = 1; i < deltaMarkers.length; i++) {
        const markers = deltaMarkers[i];
        if (!markers) continue;
        const types: string[] = [];
        for (const m of markers) {
            if (m && m.type !== 'context') {
                types.push(m.type);
            }
        }
        if (types.length > 0) {
            const existing = merged.get(i);
            if (existing) {
                merged.set(i, [...existing, ...types]);
            } else {
                merged.set(i, types);
            }
        }
    }

    return merged;
}

/** splitLines splits a diff value's text and drops the empty entry a final newline leaves. */
function splitLines(value: string): string[] {
    const lines = value.split('\n');
    if (value.endsWith('\n') && lines.length > 0 && lines[lines.length - 1] === '') {
        lines.pop();
    }
    return lines;
}

/** Compute per-line diff markers comparing original (git HEAD) content against current (editor) content.
 *
 * Returns an array indexed by current document line number (1-based).
 * Each entry is an array of markers (a line can have both 'removed' and another marker).
 * - 'context': unchanged line
 * - 'added': new line not in original
 * - 'removed': line was deleted (appears on the line before the gap)
 * - 'modified': line was changed (consecutive removed+added pair); includes the original text for display
 *
 * @knipignore The marker vocabulary is asserted on two texts; `mergeMarkers` shifts them through a line map.
 */
export function computeDiffMarkers(
    originalContent: string,
    currentContent: string,
): DiffMarker[][] {
    const diffs = diffLines(originalContent, currentContent);

    const markers: DiffMarker[][] = [];
    let currentLine = 1;

    function getMarkers(line: number): DiffMarker[] {
        if (!markers[line]) markers[line] = [];
        return markers[line];
    }

    // A removal waits for the added block that may pair with it.
    let pendingRemovals: string[] = [];

    function flushRemovals(): void {
        pendingRemovals = [];
    }

    for (const part of diffs) {
        if (part.value === '') continue;
        const lines = splitLines(part.value);

        if (part.removed && !part.added) {
            for (const line of lines) {
                pendingRemovals.push(line);
            }
            continue;
        }

        if (part.added && !part.removed) {
            let startIdx = 0;
            if (pendingRemovals.length > 0) {
                const paired = Math.min(pendingRemovals.length, lines.length);
                for (let i = 0; i < paired; i++) {
                    getMarkers(currentLine).push({ type: 'modified', removedText: pendingRemovals[i] });
                    currentLine++;
                }
                // computeDiffMarkers draws a removal with nothing left to pair with on the line before
                // the gap.
                if (pendingRemovals.length > paired && currentLine > 1) {
                    getMarkers(currentLine - 1).push({ type: 'removed', text: pendingRemovals[paired] });
                }
                startIdx = paired;
                pendingRemovals = [];
            }
            for (let i = startIdx; i < lines.length; i++) {
                getMarkers(currentLine).push({ type: 'added' });
                currentLine++;
            }
            continue;
        }

        // A deletion that meets context has no pair, so its marker sits on the line before the gap.
        if (pendingRemovals.length > 0 && lines.length > 0) {
            getMarkers(currentLine - 1).push({ type: 'removed', text: pendingRemovals[0] });
        }
        flushRemovals();
        for (const _line of lines) {
            getMarkers(currentLine).push({ type: 'context' });
            currentLine++;
        }
    }

    // A removal left over at the end of the document marks its last line.
    if (pendingRemovals.length > 0 && currentLine > 1) {
        getMarkers(currentLine - 1).push({ type: 'removed', text: pendingRemovals[0] });
    }

    return markers;
}
