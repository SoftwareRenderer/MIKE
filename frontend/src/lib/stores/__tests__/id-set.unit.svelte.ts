import { describe, it, expect, beforeEach } from 'vitest';
import { IdSet } from '$lib/stores/id-set.svelte';

describe('IdSet', () => {
    let ids: IdSet;

    beforeEach(() => {
        ids = new IdSet();
    });

    it('holds nothing at boot, so a reload shows what the server said alone', () => {
        expect(ids.has('t1')).toBe(false);
        expect([...ids.all]).toEqual([]);
    });

    it('adds and removes one id', () => {
        ids.add('t1');
        expect(ids.has('t1')).toBe(true);
        ids.delete('t1');
        expect(ids.has('t1')).toBe(false);
    });

    it('keeps the other ids while one goes', () => {
        ids.add('t1');
        ids.add('t2');
        ids.delete('t1');
        expect(ids.has('t2')).toBe(true);
    });

    it('wakes a reader only when membership actually changes', async () => {
        let runs = 0;
        const unsub = $effect.root(() => {
            $effect(() => {
                [...ids.all];
                runs += 1;
            });
        });
        await Promise.resolve();
        expect(runs).toBe(1);

        ids.add('t1');
        await Promise.resolve();
        expect(runs).toBe(2);

        ids.add('t1');
        ids.delete('absent');
        await Promise.resolve();
        expect(runs).toBe(2);

        ids.delete('t1');
        await Promise.resolve();
        expect(runs).toBe(3);

        unsub();
    });

    it('wakes the reader of one id for no other id', async () => {
        let seen = 0;
        ids.add('t2');
        const unsub = $effect.root(() => {
            $effect(() => {
                seen = ids.has('t1') ? 1 : 0;
            });
        });
        await Promise.resolve();
        expect(seen).toBe(0);

        ids.add('t2');
        await Promise.resolve();
        expect(seen).toBe(0);

        ids.add('t1');
        await Promise.resolve();
        expect(seen).toBe(1);

        unsub();
    });
});
