import { describe, it, expect } from 'vitest';
import { readFileSync } from 'fs';
import { join } from 'path';
import { gitStatusLabel, gitStatusClass, gitStatusColor, gitStatusPriority, gitStatusAbsentFromHead } from '../git-status';
import { t } from '$lib/i18n';

/** vitest runs with cwd=frontend. The palette this module hands out is declared there. */
const APP_CSS = join(process.cwd(), 'src', 'app.css');

/** Every `--color-git-*` name app.css declares. */
function declaredGitTokens(): Set<string> {
    return new Set(Array.from(readFileSync(APP_CSS, 'utf8').matchAll(/(--color-git-[a-z]+):/g), (m) => m[1]));
}

describe('gitStatusLabel', () => {
    it('names every letter git reports for a changed path', () => {
        expect(gitStatusLabel('M')).toBe(t('git.status.modified'));
        expect(gitStatusLabel('A')).toBe(t('git.status.added'));
        expect(gitStatusLabel('D')).toBe(t('git.status.deleted'));
        expect(gitStatusLabel('?')).toBe(t('git.status.untracked'));
        expect(gitStatusLabel('R')).toBe(t('git.status.renamed'));
        expect(gitStatusLabel('U')).toBe(t('git.status.unmerged'));
        expect(gitStatusLabel('C')).toBe(t('git.status.copied'));
    });

    it('falls back to the letter itself for anything else', () => {
        // A status letter the app does not know is still worth reading aloud, not a blank title.
        expect(gitStatusLabel('T')).toBe('T');
        expect(gitStatusLabel('')).toBe('');
    });
});

describe('gitStatusClass', () => {
    it('maps every known letter to its badge class', () => {
        expect(gitStatusClass('M')).toBe('git-status-modified');
        expect(gitStatusClass('A')).toBe('git-status-added');
        expect(gitStatusClass('D')).toBe('git-status-deleted');
        expect(gitStatusClass('?')).toBe('git-status-untracked');
        expect(gitStatusClass('R')).toBe('git-status-renamed');
        expect(gitStatusClass('U')).toBe('git-status-unmerged');
        expect(gitStatusClass('C')).toBe('git-status-copied');
    });

    it('returns no class for an unknown letter so the badge keeps its default color', () => {
        expect(gitStatusClass('T')).toBe('');
    });

    it('names and classes the same set of letters', () => {
        // A letter with a label but no class renders as an unstyled badge, which is how a
        // newly-handled status slips in unnoticed.
        const known = ['M', 'A', 'D', '?', 'R', 'U', 'C'];
        for (const c of known) {
            expect(gitStatusClass(c), c).not.toBe('');
            expect(gitStatusLabel(c), c).not.toBe(c);
        }
    });
});

describe('gitStatusColor', () => {
    it('colours every letter its class map styles, each differently', () => {
        // A letter with a class but no colour renders as an unstyled badge, which is how a
        // newly-handled status slips in unnoticed; two letters sharing a colour is the other half of
        // the same accident — the panel cannot tell an added path from a modified one.
        const classed = ['M', 'A', 'D', 'R', 'U', 'C'];
        for (const c of classed) {
            expect(gitStatusColor(c), c).toMatch(/^var\(--color-git-[a-z]+\)$/);
            expect(gitStatusClass(c), c).not.toBe('');
        }
        expect(new Set(classed.map(gitStatusColor)).size).toBe(classed.length);
    });

    it('colors an unknown letter the quiet way, so an unexpected status does not shout', () => {
        expect(gitStatusColor('?')).toBe(gitStatusColor('T'));
    });

    it('names only tokens app.css declares, since an undeclared one paints nothing', () => {
        const declared = declaredGitTokens();
        for (const c of ['M', 'A', 'D', '?', 'R', 'U', 'C']) {
            const token = gitStatusColor(c).slice(4, -1);
            expect(declared.has(token), `${c} → ${token} has no declaration in app.css`).toBe(true);
        }
    });
});

describe('gitStatusPriority', () => {
    it('ranks a conflict above every other status', () => {
        for (const c of ['D', 'R', 'M', 'C', 'A', '?']) {
            expect(gitStatusPriority('U')).toBeGreaterThan(gitStatusPriority(c));
        }
    });

    it('ranks a deletion above the statuses it can accompany', () => {
        expect(gitStatusPriority('D')).toBeGreaterThan(gitStatusPriority('M'));
        expect(gitStatusPriority('M')).toBeGreaterThan(gitStatusPriority('A'));
    });

    it('ranks nothing for an unknown letter', () => {
        expect(gitStatusPriority('T')).toBe(0);
        expect(gitStatusPriority('')).toBe(0);
    });
});

describe('gitStatusAbsentFromHead', () => {
    it('calls the letters naming a path no commit holds absent from HEAD', () => {
        for (const c of ['?', 'A', 'C', 'R']) {
            expect(gitStatusAbsentFromHead(c)).toBe(true);
        }
    });

    it('keeps a deletion restorable, because HEAD holds the path it removed', () => {
        for (const c of ['D', 'M', 'U']) {
            expect(gitStatusAbsentFromHead(c)).toBe(false);
        }
        expect(gitStatusAbsentFromHead('T')).toBe(false);
    });
});
