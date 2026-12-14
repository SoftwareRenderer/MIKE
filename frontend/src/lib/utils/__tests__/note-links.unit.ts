import { describe, it, expect } from 'vitest';
import { noteLinkSegments } from '$lib/utils/note-links';

const PR_NOTE = 'Draft pull request opened: https://github.com/acme/widgets/pull/1';

/** What the card renders verbatim: the segments must give the note back, spacing and line breaks included. */
function joined(content: string): string {
    return noteLinkSegments(content).map(s => s.text).join('');
}

function urls(content: string): (string | undefined)[] {
    return noteLinkSegments(content).filter(s => s.url).map(s => s.url);
}

describe('noteLinkSegments', () => {
    it('keeps a note with no address one prose segment', () => {
        expect(noteLinkSegments('Branch feature/x pushed to origin')).toEqual([
            { text: 'Branch feature/x pushed to origin' },
        ]);
    });

    it('links the address the Done click wrote, and keeps its sentence', () => {
        expect(noteLinkSegments(PR_NOTE)).toEqual([
            { text: 'Draft pull request opened: ' },
            { text: 'https://github.com/acme/widgets/pull/1', url: 'https://github.com/acme/widgets/pull/1' },
        ]);
    });

    it('keeps an address in the middle of a sentence in the middle of the segments', () => {
        expect(noteLinkSegments('see https://x.test/a for the review')).toEqual([
            { text: 'see ' },
            { text: 'https://x.test/a', url: 'https://x.test/a' },
            { text: ' for the review' },
        ]);
    });

    it('leaves a sentence mark out of the address it follows', () => {
        expect(urls('No draft pull request was opened: https://x.test/a.')).toEqual(['https://x.test/a']);
        expect(joined('No draft pull request was opened: https://x.test/a.'))
            .toBe('No draft pull request was opened: https://x.test/a.');
    });

    it('leaves an unmatched closer out of a bracketed address', () => {
        expect(urls('the draft (https://x.test/a) is waiting')).toEqual(['https://x.test/a']);
    });

    it('keeps a closer that the address itself opened', () => {
        expect(urls('compare at https://x.test/a?q=(1')).toEqual(['https://x.test/a?q=(1']);
    });

    it('links both addresses in one note', () => {
        expect(urls('https://x.test/a and https://y.test/b')).toEqual(['https://x.test/a', 'https://y.test/b']);
    });

    it('refuses to link a scheme the browser would follow somewhere else', () => {
        expect(urls('click javascript:alert(1) now')).toEqual([]);
        expect(joined('click javascript:alert(1) now')).toBe('click javascript:alert(1) now');
    });

    it('keeps a bare scheme as prose rather than a dead link', () => {
        expect(urls('a half-written https:// in the note')).toEqual([]);
    });

    it('gives nothing for a note that has no text', () => {
        expect(noteLinkSegments('')).toEqual([]);
    });

    it('gives the note back when its segments are concatenated', () => {
        for (const note of [PR_NOTE, 'plain', 'a https://x.test/1 b https://x.test/2.', '(https://x.test/3)']) {
            expect(joined(note)).toBe(note);
        }
    });
});
