/**
 * note-links.ts splits a note the server wrote into the text the reader reads and the addresses they may
 * follow. A note is not markup and none of it is honoured — the only thing that becomes a link is an http(s)
 * address spelled out in full, so a note carrying text from a remote server (GitHub's own refusal sentence)
 * cannot choose a format or a scheme.
 */

/** One run of a note: prose, or the address it is. */
export interface NoteSegment {
    text: string;
    /** The address this segment is. Absent for prose, so the card never re-derives the split. */
    url?: string;
}

/**
 * An address runs to the next space; what trails it is decided by `trimAddress`. `javascript:` and every
 * other scheme is prose here, and stays prose at the anchor, where `safeUrl` is the second refusal.
 */
const ADDRESS = /https?:\/\/\S+/g;

/** A trailing sentence mark or quote belongs to the note, not to the address. */
const TRAILING_MARKS = /[.,;:!?'"]+$/;

/** Pairs whose unmatched closer ends outside the address: "(see https://x.test/a)" links without the ")". */
const BRACKET_PAIRS: readonly [string, string][] = [['(', ')'], ['[', ']'], ['{', '}'], ['<', '>']];

function countOf(haystack: string, needle: string): number {
    let n = 0;
    for (let i = haystack.indexOf(needle); i >= 0; i = haystack.indexOf(needle, i + 1)) n++;
    return n;
}

/** trimAddress returns the address itself, dropping what a sentence put after it. */
function trimAddress(raw: string): string {
    let url = raw;
    let changed = true;
    while (changed) {
        changed = false;
        const withoutMarks = url.replace(TRAILING_MARKS, '');
        if (withoutMarks !== url) {
            url = withoutMarks;
            changed = true;
        }
        for (const [open, close] of BRACKET_PAIRS) {
            if (url.endsWith(close) && countOf(url, close) > countOf(url, open)) {
                url = url.slice(0, -1);
                changed = true;
            }
        }
    }
    // Nothing but the scheme is not an address, and an anchor to one is a dead link.
    return url.length > 'https://'.length ? url : '';
}

/**
 * noteLinkSegments returns the segments in reading order; their `text`s concatenate back to `content`, which
 * is what keeps a note's spacing and line breaks intact under `white-space: pre-wrap`.
 */
export function noteLinkSegments(content: string): NoteSegment[] {
    if (!content) return [];
    const segments: NoteSegment[] = [];
    let rest = 0;
    ADDRESS.lastIndex = 0;
    let found: RegExpExecArray | null;
    while ((found = ADDRESS.exec(content)) !== null) {
        const url = trimAddress(found[0]);
        if (!url) continue;
        // Whatever the address does not reach — the sentence around it, and the marks trimmed off its tail —
        // stays prose, so nothing the server wrote is lost.
        const head = content.slice(rest, found.index);
        if (head) segments.push({ text: head });
        segments.push({ text: url, url });
        rest = found.index + url.length;
        ADDRESS.lastIndex = rest;
    }
    const tail = content.slice(rest);
    if (tail) segments.push({ text: tail });
    return segments;
}
