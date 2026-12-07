import { describe, it, expect, beforeEach } from 'vitest';
import { t, resetToEnglish } from '$lib/i18n';
import { en, type MessageKey, type PluralTable } from '$lib/i18n/en';

/**
 * The board and the task view's keys, asserted at the catalog boundary:
 *
 *  - every key the two screens render resolves to text rather than to its own key — a rename that
 *    drops a key prints the key on the board, and `t()`'s typed argument cannot catch a cast or a
 *    pack template;
 *  - a count selects the arm the catalog declares for it, so no component has to keep a
 *    `count === 1 ? 's' : ''` of its own.
 *
 * The words are catalog data, not behaviour, so nothing here retypes a sentence: the arm a count
 * picks is compared against `en` itself. The suites that pinned the sentences were deleted with the
 * class, and `copy-literals.py` fails the build when one comes back.
 *
 * What this file cannot claim: that the arm comes from `Intl.PluralRules` rather than a
 * `count === 1` branch. English answers those two questions identically for 1, 2, 0 and a fraction,
 * so the distinction is only observable through a pack whose rules differ, and
 * `runtime.unit.svelte.ts` asserts it there against a many-form table (verified: the naive branch
 * leaves this file green). Interpolation and the missing-placeholder case are the runtime's as well.
 */

/** Every board and task-view key, as the catalog of record holds it. */
function batchKeys(): MessageKey[] {
    return (Object.keys(en) as MessageKey[]).filter(k => k.startsWith('board.') || k.startsWith('task.'));
}

/** The keys whose text depends on a count. */
function pluralKeys(): MessageKey[] {
    return batchKeys().filter(k => typeof en[k] !== 'string');
}

/**
 * Rendered text with its number struck out. Two renderings of one table differ in two ways — the
 * number and the wording — and only the wording one is the claim about which arm was selected.
 */
function wording(text: string): string {
    return text.replace(/\d+(?:[.,]\d+)?/g, 'N');
}

describe('board + task view catalog', () => {
    beforeEach(() => resetToEnglish());

    it('owns a section of the catalog', () => {
        // A rename that drops one of these keys must fail here rather than print the
        // key on screen.
        expect(batchKeys().length).toBeGreaterThan(60);
    });

    it('answers every key with text instead of the key itself', () => {
        for (const key of batchKeys()) {
            const value = t(key, { count: 2 });
            expect(value, key).not.toBe(key);
            expect(value.length, key).toBeGreaterThan(0);
        }
    });

    it('selects the arm the catalog declares for the count', () => {
        for (const key of pluralKeys()) {
            const table = en[key] as PluralTable;
            expect(table.other, key).toBeTruthy();
            expect(table.one, key).toBeTruthy();
            // Derived from `en` rather than retyped, so the claim is which arm the count selected:
            // a table whose arms were swapped, or one that answers every count with `other`, fails
            // here. Both were verified by breaking the runtime and watching this fail.
            expect(t(key, { count: 1 }), key).toBe(table.one!.replace('{count}', '1'));
            expect(t(key, { count: 2 }), key).toBe(table.other.replace('{count}', '2'));
            // A table that ships `one` as a copy of `other` would make both lines above pass
            // whatever the runtime selects, so the two arms have to say different things.
            expect(wording(t(key, { count: 1 })), key).not.toBe(wording(t(key, { count: 2 })));
        }
    });

    it('interpolates the count into every arm', () => {
        for (const key of pluralKeys()) {
            const text = t(key, { count: 12 });
            expect(text, key).toContain('12');
            expect(text, key).not.toContain('{count}');
        }
    });
});
