import { describe, it, expect } from 'vitest';
import { MODE_DESCRIPTIONS, modeTip } from '$lib/constants/modes';

/**
 * The operating-mode copy renders in the mode selector and in the chat toggle, in components
 * this module does not own — so what is contracted here is the `Record<string, string>` shape
 * and `modeTip`'s unknown-mode fallback. The sentences live in the catalog: no locator selects
 * on them, and a translation pack rewrites them.
 */
describe('MODE_DESCRIPTIONS', () => {
    it('reads only the modes that exist (the catalog has no orphan key)', () => {
        expect(Object.keys(MODE_DESCRIPTIONS).sort()).toEqual(['act', 'explore', 'plan']);
    });
});

/** The toggle's tooltip, read by both chat surfaces. */
describe('modeTip', () => {
    it('answers a mode it does not know with the explore tip', () => {
        expect(modeTip('no-such-mode')).toBe(modeTip('explore'));
    });
});
